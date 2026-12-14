package gateway

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

func insertRoutesApp(t *testing.T, h *netHarness, id byte, name, mode, state string) model.App {
	t.Helper()
	a := model.App{ID: strings.Repeat(string(id), 32), Name: name, Recipe: "uptime-kuma", RecipeVersion: "2.0.2", Namespace: "app-" + name, State: state,
		Placed: state != "new", Hosts: []string{name + ".team-a.example.test"}, AllowMode: mode, Access: model.AccessAnyone, CreatedAt: h.now, UpdatedAt: h.now}
	if err := h.g.store.InsertApp(a, ""); err != nil {
		t.Fatal(err)
	}
	return a
}

// routeRequests are the queued install requests of the private network's
// routes, by app id.
func routeRequests(t *testing.T, h *netHarness) map[string]int {
	t.Helper()
	reqs, err := h.g.store.ListInstallRequests(100)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, r := range reqs {
		if r.KeyName == NetworkKeyName {
			out[r.App]++
		}
	}
	return out
}

// A read of a tunnel-only app carries the workspace and its block once the
// tunnel says them; any other app's, or one while the tunnel can't be
// read, carries neither.
func TestGetAppFillsTheTunnel(t *testing.T) {
	h := newNetHarness(t)
	wiki := insertRoutesApp(t, h, 'a', "wiki", model.AllowTunnel, "running")
	blog := insertRoutesApp(t, h, 'b', "blog", model.AllowAnyone, "running")
	got, err := h.g.GetApp(context.Background(), wiki.ID)
	if err != nil || got.TunnelWorkspace != "team-a" || got.TunnelBlock != "100.96.5.0/24" {
		t.Fatalf("%q %q %v", got.TunnelWorkspace, got.TunnelBlock, err)
	}
	if got, _ := h.g.GetApp(context.Background(), blog.ID); got.TunnelWorkspace != "" || got.TunnelBlock != "" {
		t.Fatalf("anyone: %q %q", got.TunnelWorkspace, got.TunnelBlock)
	}
	h.g.SetNetworkTunnel(h.tun, "team-a") // forgets the block
	h.tun.infoErr = errors.New("down")
	if got, _ := h.g.GetApp(context.Background(), wiki.ID); got.TunnelWorkspace != "" || got.TunnelBlock != "" {
		t.Fatalf("tunnel down: %q %q", got.TunnelWorkspace, got.TunnelBlock)
	}
	h.g.SetNetworkTunnel(nil, "")
	if got, _ := h.g.GetApp(context.Background(), wiki.ID); got.TunnelBlock != "" {
		t.Fatalf("no tunnel: %q", got.TunnelBlock)
	}
}

// Tunnel-only apps are deployed again once when the block is first
// learned, and once more when it changes; never on every tick, nor after a
// restart for a block already routed.
func TestNetworkRoutesTickOncePerBlock(t *testing.T) {
	h := newNetHarness(t)
	wiki := insertRoutesApp(t, h, 'a', "wiki", model.AllowTunnel, "running")
	insertRoutesApp(t, h, 'b', "blog", model.AllowAnyone, "running")
	insertRoutesApp(t, h, 'c', "notes", model.AllowTunnel, "new")
	ctx := context.Background()

	h.tun.infoErr = errors.New("down")
	if n := h.g.NetworkRoutesTick(ctx); n != 0 || len(routeRequests(t, h)) != 0 {
		t.Fatalf("block unknown: %d %v", n, routeRequests(t, h))
	}
	h.tun.infoErr = nil
	h.advance(tunnelRangeFailTTL)
	if n := h.g.NetworkRoutesTick(ctx); n != 1 {
		t.Fatalf("block learned: queued %d", n)
	}
	if got := routeRequests(t, h); len(got) != 1 || got[wiki.ID] != 1 {
		t.Fatalf("requests %v", got)
	}
	if v, _ := h.g.store.NetworkRouted(); v != "team-a 100.96.5.0/24" {
		t.Fatalf("recorded %q", v)
	}
	for range 3 {
		if n := h.g.NetworkRoutesTick(ctx); n != 0 {
			t.Fatalf("again: %d", n)
		}
	}
	// A restart: nothing in memory, the record stands.
	h.g.SetNetworkTunnel(h.tun, "team-a")
	h.g.net.routes = networkRoutes{}
	if n := h.g.NetworkRoutesTick(ctx); n != 0 {
		t.Fatalf("after a restart: %d", n)
	}
	// A request already waiting is not doubled: the route waits for it to
	// end, then follows.
	h.tun.mu.Lock()
	h.tun.info.Range = netip.MustParsePrefix("100.96.6.0/24")
	h.tun.mu.Unlock()
	h.advance(tunnelRangeTTL)
	if n := h.g.NetworkRoutesTick(ctx); n != 0 {
		t.Fatalf("while one waits: %d", n)
	}
	if v, _ := h.g.store.NetworkRouted(); v != "team-a 100.96.5.0/24" {
		t.Fatalf("recorded %q before every app was on its way", v)
	}
	finishRouteRequests(t, h)
	// The block changes.
	if n := h.g.NetworkRoutesTick(ctx); n != 1 || routeRequests(t, h)[wiki.ID] != 2 {
		t.Fatalf("new block: %d %v", n, routeRequests(t, h))
	}
	if n := h.g.NetworkRoutesTick(ctx); n != 0 {
		t.Fatalf("new block again: %d", n)
	}
}

// finishRouteRequests marks every request done.
func finishRouteRequests(t *testing.T, h *netHarness) {
	t.Helper()
	reqs, err := h.g.store.ListInstallRequests(100)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range reqs {
		if _, err := h.g.store.UpdateInstallRequest(r.ID, func(x *model.InstallRequest) error { x.State = "done"; return nil }); err != nil {
			t.Fatal(err)
		}
	}
}

// A sleeping tunnel-only app's hosts go on the waker's tunnel Ingress, for
// the gateway's workspace, never on the public waker; without the tunnel
// they are on neither.
func TestWakerKeepsTunnelHostsOffThePublicIngress(t *testing.T) {
	h := newNetHarness(t)
	c := newFakeSleepCluster()
	h.g.sleep.opts.Cluster = c
	for _, a := range []model.App{
		insertRoutesApp(t, h, 'a', "wiki", model.AllowTunnel, "running"),
		insertRoutesApp(t, h, 'b', "blog", model.AllowAnyone, "running"),
	} {
		if _, err := h.g.store.UpdateApp(a.ID, func(x *App) error {
			x.State, x.Asleep = "sleeping", &AppAsleep{Phase: "sleeping", Since: h.now, Replicas: map[string]int32{"Deployment/x": 1}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.g.applyWaker(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	public, tunnel, ws := c.waker, c.tunnelWaker, c.tunnelWS
	c.mu.Unlock()
	if len(public) != 1 || public[0] != "blog.team-a.example.test" {
		t.Fatalf("public waker %v", public)
	}
	if len(tunnel) != 1 || tunnel[0] != "wiki.team-a.example.test" || ws != "team-a" {
		t.Fatalf("tunnel waker %v for %q", tunnel, ws)
	}
	h.g.SetNetworkTunnel(nil, "")
	if err := h.g.applyWaker(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	public, tunnel = c.waker, c.tunnelWaker
	c.mu.Unlock()
	if len(tunnel) != 0 || len(public) != 1 || public[0] != "blog.team-a.example.test" {
		t.Fatalf("without the tunnel: public %v, tunnel %v", public, tunnel)
	}
}
