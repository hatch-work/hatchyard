package gateway

// The routes of the apps reached only through the private network
// (model.AllowTunnel). The engine routes such an app on Traefik's tunnel
// entry point, behind its workspace's block, only when the app's read
// carries the workspace and the block (fillTunnel); without them it
// renders the app reachable by nobody (generate.Reach).
//
// So an app deployed while the block was not known (before the network
// existed, or during a short outage of the tunnel) is closed to everyone.
// NetworkRoutesTick sends such an app a routes request (RoutesAction): the
// agent renders the app as usual and applies only its Ingresses and
// Middlewares. Workloads, Services, volumes and Secrets are not touched,
// nothing is backed up or woken, and the app's state does not change, so
// nothing restarts and the customer sees nothing.
//
// The gateway keeps in memory which apps have had their routes applied
// for the block it knows. Any other deploy of an app, a routes request
// that failed, a new block or a restart of the gateway sends the app's
// routes again. A routes request is cheap and changes nothing when the
// routes are already right.

import (
	"context"
	"log/slog"
	"net/http"
	"sync"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// RoutesAction is the action of a request that applies an app's routes
// again and nothing else.
const RoutesAction = "routes"

// The key name and the words on the routes requests.
const (
	NetworkKeyName    = "hatchyard-network"
	routesRequestedBy = "the private network, to route the app through it"
)

// networkRoutes is what NetworkRoutesTick keeps: for each app, the block
// ("<workspace> <block>") its routes were last sent for.
type networkRoutes struct {
	mu   sync.Mutex
	sent map[string]string
}

// routesStale forgets that app id's routes were sent, so the next tick
// sends them again.
func (g *Gateway) routesStale(id string) {
	r := &g.net.routes
	r.mu.Lock()
	delete(r.sent, id)
	r.mu.Unlock()
}

// routable refuses a routes request for an app with nothing deployed to
// route: only a placed app that runs, sleeps or is stopped has routes.
// One waiting for its setup keeps its address held back.
func routable(a App) error {
	switch a.State {
	case "running", "sleeping", "stopped":
		if a.Placed {
			return nil
		}
	}
	return refuse(http.StatusConflict, "app %s is %s, so it has no routes to apply; its next deploy applies them", a.Name, a.State)
}

// fillTunnel sets the app's TunnelWorkspace and TunnelBlock when it is
// reached only through the private network and the tunnel has said the
// workspace's block; it clears them otherwise.
func (g *Gateway) fillTunnel(ctx context.Context, a *App) {
	a.TunnelWorkspace, a.TunnelBlock = "", ""
	if a.AllowMode != model.AllowTunnel {
		return
	}
	t := g.net.tunnel.Load()
	if t == nil {
		return
	}
	block, ok := g.workspaceBlock(ctx)
	if !ok {
		return
	}
	a.TunnelWorkspace, a.TunnelBlock = t.ws, block.String()
}

// tunnelWorkspace is this gateway's workspace key in the tunnel; "" when
// it has no tunnel.
func (g *Gateway) tunnelWorkspace() string {
	if t := g.net.tunnel.Load(); t != nil {
		return t.ws
	}
	return ""
}

// tunnelRoutedKey is what the tunnel-only apps are routed for: the
// workspace and its block; "" while the block is not known.
func (g *Gateway) tunnelRoutedKey(ctx context.Context) string {
	t := g.net.tunnel.Load()
	if t == nil {
		return ""
	}
	block, ok := g.workspaceBlock(ctx)
	if !ok {
		return ""
	}
	return t.ws + " " + block.String()
}

// NetworkRoutesTick sends a routes request for every tunnel-only app whose
// routes were not sent for the block known now. It reports how many it
// queued.
func (g *Gateway) NetworkRoutesTick(ctx context.Context) int {
	key := g.tunnelRoutedKey(ctx)
	if key == "" {
		return 0
	}
	apps, err := g.store.ListApps()
	if err != nil {
		g.networkLog().WarnContext(ctx, "network: the apps could not be read to route them through the private network", "err", err.Error())
		return 0
	}
	r := &g.net.routes
	queued := 0
	for _, a := range apps {
		if a.AllowMode != model.AllowTunnel || routable(a) != nil {
			continue
		}
		r.mu.Lock()
		done := r.sent[a.ID] == key
		r.mu.Unlock()
		if done {
			continue
		}
		sent, settled := g.sendRoutes(ctx, a)
		if !settled {
			continue
		}
		r.mu.Lock()
		if r.sent == nil {
			r.sent = map[string]string{}
		}
		r.sent[a.ID] = key
		r.mu.Unlock()
		if sent {
			queued++
		}
	}
	return queued
}

// sendRoutes queues app a's routes request. settled is false when it
// could not be queued now (another request for the app waits or runs,
// say), so the next tick tries again; a template install without a plan
// is settled unsent, with a warning, until something else changes it.
func (g *Gateway) sendRoutes(ctx context.Context, a App) (sent, settled bool) {
	log := g.appLog(slog.Default(), "network", a)
	in := InstallInput{Kind: "recipe", Action: RoutesAction, App: a.ID, RequestedBy: routesRequestedBy}
	if a.Template != "" {
		work := g.lastTemplateWork(a.ID)
		if work == nil {
			log.WarnContext(ctx, "network: the app has no plan to route it through the private network; set it up again")
			return false, true
		}
		in = InstallInput{Kind: "template", Action: RoutesAction, App: a.ID, Template: work, RequestedBy: routesRequestedBy}
	}
	if _, err := g.QueueInstall(ctx, NetworkKeyName, in); err != nil {
		log.InfoContext(ctx, "network: the app's routes could not be queued yet; trying again next minute", "err", err.Error())
		return false, false
	}
	return true, true
}
