package gateway

// The door's routing: the door Ingress, one Ingress in the gateway's own
// namespace (hatchyard/hatchyard-door) that routes /.hatchyard/door/ on
// every private app's addresses to the gateway, with no forwardAuth; and
// the private apps' addresses the console registers as the door client's
// callback addresses. RunDoor keeps both up to date every minute, and at
// once after a change to who may open an app.

import (
	"context"
	"slices"
	"sort"
	"time"

	"github.com/hatch-work/hatchyard/internal/obs"
)

// DoorCluster writes the door Ingress. tools/kube implements it; the
// gateway's service account may write only that Ingress, with routes to
// the gateway only (internal/cluster/gateway.go).
type DoorCluster interface {
	// DoorHosts lists the hosts the door Ingress routes; SetDoorHosts
	// makes it route exactly these (none: no door Ingress).
	DoorHosts(ctx context.Context) ([]string, error)
	SetDoorHosts(ctx context.Context, hosts []string) error
	// TunnelDoorHosts and SetTunnelDoorHosts are the same for the door's
	// second Ingress, on the tunnel entry point behind the tunnel allow
	// list of workspace: the hosts of apps reached only through the
	// private network, which the public one never routes.
	TunnelDoorHosts(ctx context.Context) ([]string, error)
	SetTunnelDoorHosts(ctx context.Context, workspace string, hosts []string) error
}

type doorClusterBox struct{ c DoorCluster }

// doorTick is how often RunDoor looks.
const doorTick = time.Minute

// SetDoorCluster gives the door its cluster. Without one (tests, a gateway
// outside the cluster) no door Ingress is written; the check still
// answers.
func (g *Gateway) SetDoorCluster(c DoorCluster) {
	if c == nil {
		g.door.cluster.Store(nil)
		return
	}
	g.door.cluster.Store(&doorClusterBox{c: c})
}

// kickDoor asks RunDoor to look now.
func (g *Gateway) kickDoor() {
	g.invalidateDoorTable()
	g.door.mu.Lock()
	k := g.door.kick
	g.door.mu.Unlock()
	if k == nil {
		return
	}
	select {
	case k <- struct{}{}:
	default:
	}
}

// RunDoor keeps the door's routes up to date until ctx ends.
func (g *Gateway) RunDoor(ctx context.Context) {
	k := make(chan struct{}, 1)
	g.door.mu.Lock()
	g.door.kick = k
	g.door.mu.Unlock()
	// The people list goes to the console once at start (appaccounts.go),
	// then after each change.
	g.accts.dirtyMu.Lock()
	g.accts.ctx, g.accts.dirty = ctx, true
	g.accts.dirtyMu.Unlock()
	defer g.stopPeoplePush()
	t := time.NewTicker(doorTick)
	defer t.Stop()
	for {
		obs.Safely(ctx, "the door's routes", func() { g.DoorTick(ctx) })
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-k:
		}
	}
}

// DoorTick brings the door Ingress and the console's list of private
// addresses up to date, and drops ended sessions.
func (g *Gateway) DoorTick(ctx context.Context) {
	want := g.privateHosts()
	if g.doorClientNow() == nil {
		// No sign-in: the door Ingress would only route to "not set up".
		want = nil
	}
	if b := g.door.cluster.Load(); b != nil {
		public, tunnel := g.splitTunnelHosts(want)
		err := applyDoorHosts(ctx, b.c, public)
		if err == nil {
			err = applyTunnelHosts(ctx, g.tunnelWorkspace(), tunnel, b.c.TunnelDoorHosts, b.c.SetTunnelDoorHosts)
		}
		if err != nil {
			g.doorLog().WarnContext(ctx, "door: could not route the private apps' sign-in pages; trying again next minute", "kind", "door", "install", g.installID, "err", err.Error())
		}
	}
	g.pushDoorHosts(ctx, want)
	if _, err := g.store.PruneDoorSessions(g.now()); err == nil {
		g.door.mu.Lock()
		g.prunePendingLocked()
		g.door.mu.Unlock()
	}
	g.appAccountsTick(ctx)
}

// applyDoorHosts makes c route exactly want.
func applyDoorHosts(ctx context.Context, c DoorCluster, want []string) error {
	have, err := c.DoorHosts(ctx)
	if err != nil {
		return err
	}
	sort.Strings(have)
	if slices.Equal(have, want) || (len(have) == 0 && len(want) == 0) {
		return nil
	}
	return c.SetDoorHosts(ctx, want)
}

// splitTunnelHosts parts hosts into those of apps reached only through the
// private network and the rest, each sorted, by the door's table.
func (g *Gateway) splitTunnelHosts(hosts []string) (public, tunnel []string) {
	t := g.buildDoorTable()
	for _, h := range hosts {
		if t != nil && t.hosts[h].App.AllowMode == AllowTunnel {
			tunnel = append(tunnel, h)
		} else {
			public = append(public, h)
		}
	}
	return public, tunnel
}
