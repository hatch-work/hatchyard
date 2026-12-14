package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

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

// apiApp reads app id through the API, as the agent's engine does.
func apiApp(t *testing.T, h *netHarness, id string) model.App {
	t.Helper()
	code, _, body := h.call(t, "", "GET", "/api/apps/"+id, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	var a model.App
	if err := json.Unmarshal([]byte(body), &a); err != nil {
		t.Fatal(err)
	}
	return a
}

// The API read of a tunnel-only app carries the workspace and its block
// once the tunnel says them; any other app's, a read while the tunnel
// can't be read, and every read inside the gateway (lists, MCP) carry
// neither.
func TestAPIAppCarriesTheTunnel(t *testing.T) {
	h := newNetHarness(t)
	wiki := insertRoutesApp(t, h, 'a', "wiki", model.AllowTunnel, "running")
	blog := insertRoutesApp(t, h, 'b', "blog", model.AllowAnyone, "running")
	if got := apiApp(t, h, wiki.ID); got.TunnelWorkspace != "team-a" || got.TunnelBlock != "100.96.5.0/24" {
		t.Fatalf("%q %q", got.TunnelWorkspace, got.TunnelBlock)
	}
	if got, _ := h.g.GetApp(context.Background(), wiki.ID); got.TunnelWorkspace != "" || got.TunnelBlock != "" {
		t.Fatalf("an inside read carries the block: %q %q", got.TunnelWorkspace, got.TunnelBlock)
	}
	if list, _ := h.g.ListApps(context.Background()); len(list) != 2 || list[0].TunnelBlock != "" || list[1].TunnelBlock != "" {
		t.Fatalf("the list carries the block: %+v", list)
	}
	if got := apiApp(t, h, blog.ID); got.TunnelWorkspace != "" || got.TunnelBlock != "" {
		t.Fatalf("anyone: %q %q", got.TunnelWorkspace, got.TunnelBlock)
	}
	h.g.SetNetworkTunnel(h.tun, "team-a") // forgets the block
	h.tun.infoErr = errors.New("down")
	if got := apiApp(t, h, wiki.ID); got.TunnelWorkspace != "" || got.TunnelBlock != "" {
		t.Fatalf("tunnel down: %q %q", got.TunnelWorkspace, got.TunnelBlock)
	}
	h.g.SetNetworkTunnel(nil, "")
	if got := apiApp(t, h, wiki.ID); got.TunnelBlock != "" {
		t.Fatalf("no tunnel: %q", got.TunnelBlock)
	}
}

// routesReqs are the routes requests queued, by app id.
func routesReqs(t *testing.T, h *netHarness) map[string]int {
	t.Helper()
	reqs, err := h.g.store.ListInstallRequests(100)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, r := range reqs {
		if r.Action == RoutesAction {
			if r.KeyName != NetworkKeyName || r.Kind != "recipe" {
				t.Fatalf("routes request %+v", r)
			}
			out[r.App]++
		}
		if r.KeyName == NetworkKeyName && r.Action != RoutesAction {
			t.Fatalf("the network queued a %s request: a deploy, not routes", r.Action)
		}
	}
	return out
}

// Tunnel-only apps get a routes request (never a deploy) once the block is
// known: again after a restart, after a new block, after another deploy
// of the app, and after a routes request that failed; never twice for the
// same block otherwise. The app's state never moves.
func TestNetworkRoutesTick(t *testing.T) {
	h := newNetHarness(t)
	wiki := insertRoutesApp(t, h, 'a', "wiki", model.AllowTunnel, "running")
	insertRoutesApp(t, h, 'b', "blog", model.AllowAnyone, "running")
	insertRoutesApp(t, h, 'c', "notes", model.AllowTunnel, "new")
	sleepy := insertRoutesApp(t, h, 'd', "docs", model.AllowTunnel, "sleeping")
	ctx := context.Background()
	tick := func(want int, why string) {
		t.Helper()
		if n := h.g.NetworkRoutesTick(ctx); n != want {
			t.Fatalf("%s: queued %d, want %d (%v)", why, n, want, routesReqs(t, h))
		}
	}

	h.tun.infoErr = errors.New("down")
	tick(0, "block unknown")
	h.tun.infoErr = nil
	h.advance(tunnelRangeFailTTL)
	tick(2, "block learned")
	if got := routesReqs(t, h); got[wiki.ID] != 1 || got[sleepy.ID] != 1 || len(got) != 2 {
		t.Fatalf("requests %v", got)
	}
	tick(0, "again")
	tick(0, "and again")
	for _, id := range []string{wiki.ID, sleepy.ID} {
		if a, _ := h.g.GetApp(ctx, id); a.State != map[string]string{wiki.ID: "running", sleepy.ID: "sleeping"}[id] {
			t.Fatalf("%s moved to %s", a.Name, a.State)
		}
	}
	finishRouteRequests(t, h, "done")

	// A deploy of the app (say, during a short outage of the tunnel):
	// its routes go again once it has run.
	if _, err := h.g.QueueInstall(ctx, "op", InstallInput{Kind: "recipe", Action: "upgrade", App: wiki.ID}); err != nil {
		t.Fatal(err)
	}
	tick(0, "while the deploy waits")
	finishRouteRequests(t, h, "done")
	tick(1, "after the deploy")

	// A routes request that failed is sent again.
	finishRouteRequests(t, h, "failed")
	tick(1, "after a failure")
	finishRouteRequests(t, h, "done")
	tick(0, "settled")

	// A restart: nothing in memory, so every app's routes go once.
	h.g.SetNetworkTunnel(h.tun, "team-a")
	h.g.net.routes = networkRoutes{}
	tick(2, "after a restart")
	finishRouteRequests(t, h, "done")

	// A new block.
	h.tun.mu.Lock()
	h.tun.info.Range = netip.MustParsePrefix("100.96.6.0/24")
	h.tun.mu.Unlock()
	h.advance(tunnelRangeTTL)
	tick(2, "new block")
	tick(0, "new block again")
}

// A routes request is refused for an app with nothing to route.
func TestRoutesRequestNeedsADeployedApp(t *testing.T) {
	h := newNetHarness(t)
	for i, state := range []string{"new", "failed", "needs-setup", "installing", "removing"} {
		a := insertRoutesApp(t, h, byte('a'+i), "app"+state[:3], model.AllowTunnel, state)
		if _, err := h.g.QueueInstall(context.Background(), NetworkKeyName, InstallInput{Kind: "recipe", Action: RoutesAction, App: a.ID}); err == nil {
			t.Fatalf("%s: routes queued", state)
		}
	}
	if _, err := h.g.QueueInstall(context.Background(), NetworkKeyName, InstallInput{Kind: "backup", Action: RoutesAction}); err == nil {
		t.Fatal("routes for a backup")
	}
}

// finishRouteRequests ends every open request with state.
func finishRouteRequests(t *testing.T, h *netHarness, state string) {
	t.Helper()
	reqs, err := h.g.store.ListInstallRequests(100)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range reqs {
		if r.State == "done" || r.State == "failed" {
			continue
		}
		if _, err := h.g.store.UpdateInstallRequest(r.ID, func(x *model.InstallRequest) error { x.State = "running"; return nil }); err != nil {
			t.Fatal(err)
		}
		if _, err := h.g.ReportInstall(context.Background(), "agent", r.ID, InstallUpdate{State: state}); err != nil {
			t.Fatal(err)
		}
	}
}

// The door's hosts are split from one table: with none, no host goes
// anywhere; a tunnel-only app's host is never public.
func TestPrivateHostsOfFailsClosed(t *testing.T) {
	if all, public, tunnel := privateHostsOf(nil); all != nil || public != nil || tunnel != nil {
		t.Fatalf("nil table: %v %v %v", all, public, tunnel)
	}
	tb := &doorTable{hosts: map[string]doorEntry{
		"wiki.example.com": {App: App{AllowMode: model.AllowTunnel, Access: model.AccessMembers}},
		"blog.example.com": {App: App{AllowMode: model.AllowAnyone, Access: model.AccessMembers}},
		"open.example.com": {App: App{AllowMode: model.AllowTunnel, Access: model.AccessAnyone}},
	}}
	all, public, tunnel := privateHostsOf(tb)
	if strings.Join(all, ",") != "blog.example.com,wiki.example.com" || strings.Join(public, ",") != "blog.example.com" || strings.Join(tunnel, ",") != "wiki.example.com" {
		t.Fatalf("%v %v %v", all, public, tunnel)
	}
}

// A tunnel Ingress routing the right hosts for another workspace (or with
// its middleware changed) is written again.
func TestApplyTunnelHostsComparesTheWorkspace(t *testing.T) {
	var sets []string
	have, haveWS := []string{"wiki.example.com"}, "old"
	get := func(context.Context) ([]string, string, error) { return have, haveWS, nil }
	set := func(_ context.Context, ws string, hosts []string) error {
		sets = append(sets, ws+":"+strings.Join(hosts, ","))
		have, haveWS = hosts, ws
		return nil
	}
	ctx := context.Background()
	if err := applyTunnelHosts(ctx, "team-a", []string{"wiki.example.com"}, get, set); err != nil || len(sets) != 1 || sets[0] != "team-a:wiki.example.com" {
		t.Fatalf("%v %v", sets, err)
	}
	if err := applyTunnelHosts(ctx, "team-a", []string{"wiki.example.com"}, get, set); err != nil || len(sets) != 1 {
		t.Fatalf("written again: %v", sets)
	}
	if err := applyTunnelHosts(ctx, "", []string{"wiki.example.com"}, get, set); err != nil || len(sets) != 2 || sets[1] != ":" {
		t.Fatalf("no workspace: %v", sets)
	}
}

// A template install's plan is found behind any number of routes
// requests: each carries the plan it was given.
func TestLastTemplateWorkSeesRoutesRequests(t *testing.T) {
	h := newNetHarness(t)
	id := strings.Repeat("e", 32)
	put := func(i int, action, install, state string) {
		t.Helper()
		at := h.now.Add(time.Duration(i) * time.Second)
		if err := h.g.store.InsertInstallRequest(model.InstallRequest{ID: fmt.Sprintf("r%04d", i), Kind: "template", Action: action, App: id,
			Template: &model.TemplateWork{Template: "web-app-postgres", Install: install}, State: state, CreatedAt: at, UpdatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	put(0, "add", "first", "done")
	if w := h.g.lastTemplateWork(id); w == nil || w.Install != "first" {
		t.Fatalf("add: %+v", w)
	}
	for i := 1; i <= templateWorkLookback+20; i++ {
		put(i, RoutesAction, "routed", "done")
	}
	if w := h.g.lastTemplateWork(id); w == nil || w.Install != "routed" {
		t.Fatalf("behind routes requests: %+v", w)
	}
	put(templateWorkLookback+21, RoutesAction, "failed-one", "failed")
	if w := h.g.lastTemplateWork(id); w == nil || w.Install != "routed" {
		t.Fatalf("a failed routes request's plan was taken: %+v", w)
	}
}
