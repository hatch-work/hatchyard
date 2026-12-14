package gateway

// The routes of the apps reached only through the private network
// (model.AllowTunnel). The engine routes such an app on Traefik's tunnel
// entry point, behind its workspace's block, only when the app's read
// carries the workspace and the block (fillTunnel); without them it
// renders the app reachable by nobody (generate.Reach).
//
// So an app saved in tunnel mode before the network existed was deployed
// closed. NetworkRoutesTick deploys every tunnel-only app again once the
// gateway first learns the block, and again whenever it changes: once per
// change, recorded in the store, never on every tick or every start.

import (
	"context"
	"log/slog"
	"sync"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// The key name and the words on the install requests of a new route.
const (
	NetworkKeyName    = "hatchyard-network"
	routesRequestedBy = "the private network, to route the app through it"
)

// networkRoutes is what NetworkRoutesTick keeps between ticks: for the
// block not yet recorded, the apps already deployed again for it, so a
// failure of one does not deploy the others again.
type networkRoutes struct {
	mu   sync.Mutex
	key  string
	done map[string]bool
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

// NetworkRoutesTick deploys the tunnel-only apps again when the block they
// are routed for is not the one recorded, and records it once every one
// of them is on its way. It reports how many apps it queued.
func (g *Gateway) NetworkRoutesTick(ctx context.Context) int {
	key := g.tunnelRoutedKey(ctx)
	if key == "" {
		return 0
	}
	have, err := g.store.NetworkRouted()
	if err != nil {
		g.networkLog().WarnContext(ctx, "network: could not read which block the apps are routed for", "err", err.Error())
		return 0
	}
	if have == key {
		return 0
	}
	apps, err := g.store.ListApps()
	if err != nil {
		g.networkLog().WarnContext(ctx, "network: the apps could not be read to route them through the private network", "err", err.Error())
		return 0
	}
	r := &g.net.routes
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.key != key {
		r.key, r.done = key, map[string]bool{}
	}
	queued, failed := 0, false
	for _, a := range apps {
		if a.AllowMode != model.AllowTunnel || r.done[a.ID] {
			continue
		}
		ok, sent := g.routeTunnelApp(ctx, a)
		if !ok {
			failed = true
			continue
		}
		r.done[a.ID] = true
		if sent {
			queued++
		}
	}
	if failed {
		return queued // the rest are tried again next tick
	}
	if err := g.store.SetNetworkRouted(key); err != nil {
		g.networkLog().WarnContext(ctx, "network: could not record which block the apps are routed for", "err", err.Error())
		return queued
	}
	r.key, r.done = "", nil
	return queued
}

// routeTunnelApp deploys a tunnel-only app again so it takes its route.
// ok is false when it should be tried again; sent says a deploy was
// queued. An app not installed takes the route at its install; a stopped
// one at its start (queueRecipe marks the deploy waiting).
func (g *Gateway) routeTunnelApp(ctx context.Context, a App) (ok, sent bool) {
	log := g.appLog(slog.Default(), "network", a)
	switch {
	case a.State == "removing", a.State == "removed", a.State == "new", a.State == "failed" && !a.Placed:
		return true, false
	case a.Template != "" && a.State == "stopped":
		log.WarnContext(ctx, "network: a stopped template app is routed through the private network once it is set up again")
		return true, false
	}
	in := InstallInput{Kind: "recipe", Action: "upgrade", App: a.ID, RequestedBy: routesRequestedBy}
	if a.Template != "" {
		work := g.lastTemplateWork(a.ID)
		if work == nil {
			log.WarnContext(ctx, "network: the app has no plan to deploy again; set it up again to route it through the private network")
			return true, false
		}
		in = InstallInput{Kind: "template", Action: "add", App: a.ID, Template: work, RequestedBy: routesRequestedBy}
	}
	_, err := g.QueueInstall(ctx, NetworkKeyName, in)
	switch {
	case err == nil:
		log.InfoContext(ctx, "network: deploying the app again to route it through the private network")
		return true, true
	case RefusalReason(err) == ReasonAppStopped:
		return true, false
	}
	log.WarnContext(ctx, "network: the app could not be deployed again to route it through the private network; trying again next minute", "err", err.Error())
	return false, false
}
