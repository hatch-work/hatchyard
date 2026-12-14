package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

// onlyRoutes checks that a run applied nothing but Ingresses and
// Middlewares, touched no namespace, reported no state and pruned nothing.
func onlyRoutes(t *testing.T, h harness) {
	t.Helper()
	for _, a := range h.c.applies {
		for _, d := range a.docs {
			if k := d["kind"]; k != "Ingress" && k != "Middleware" {
				t.Fatalf("a routes run applied a %v", k)
			}
		}
	}
	for _, c := range h.c.calls {
		if strings.HasPrefix(c, "namespace ") || strings.HasPrefix(c, "prune") || strings.HasPrefix(c, "scale") {
			t.Fatalf("a routes run did %q", c)
		}
	}
	if len(h.g.reports) != 0 {
		t.Fatalf("a routes run reported %+v", h.g.reports)
	}
}

// A routes request applies a tunnel-only app's routes, behind its block,
// and nothing else, whether it runs or sleeps.
func TestRoutesAppliesOnlyRoutes(t *testing.T) {
	for _, state := range []string{"running", "sleeping", "stopped"} {
		app := testApp(t, "status", "uptime-kuma")
		app.State, app.Placed = state, true
		app.AllowMode = gateway.AllowTunnel
		app.TunnelWorkspace, app.TunnelBlock = "hatchyard", "100.96.7.0/24"
		h := newHarness(t, app)
		h.g.secrets.Generated["status."+recipes.SetupConfirmed] = "2026-12-04T00:00:00Z"
		if _, err := h.e.Run(context.Background(), request(gateway.RoutesAction, app)); err != nil {
			t.Fatalf("%s: %v\nlogs:\n%s", state, err, h.logs)
		}
		onlyRoutes(t, h)
		tunnelDocs(t, h.c.applies, "app-status")
	}

	th, _, req := templateHarness(t, "web-app-postgres", "guests")
	a := th.g.apps[appID]
	a.State, a.Placed = "running", true
	a.AllowMode, a.TunnelWorkspace, a.TunnelBlock = gateway.AllowTunnel, "hatchyard", "100.96.7.0/24"
	th.g.apps[appID] = a
	req.Action = gateway.RoutesAction
	if _, err := th.e.RunTemplate(context.Background(), req, templatesfs.FS); err != nil {
		t.Fatalf("template: %v\nlogs:\n%s", err, th.logs)
	}
	onlyRoutes(t, th)
	tunnelDocs(t, th.c.applies, "app-guests")
}

// A routes request for an app with nothing deployed, or waiting for its
// setup, applies nothing.
func TestRoutesRefusedWithoutRoutes(t *testing.T) {
	for _, c := range []struct {
		state  string
		placed bool
		setup  bool
	}{{"new", false, true}, {"failed", true, true}, {"installing", true, true}, {"running", false, true}, {"running", true, false}} {
		app := testApp(t, "status", "uptime-kuma")
		app.State, app.Placed = c.state, c.placed
		app.AllowMode, app.TunnelWorkspace, app.TunnelBlock = gateway.AllowTunnel, "hatchyard", "100.96.7.0/24"
		h := newHarness(t, app)
		if c.setup {
			h.g.secrets.Generated["status."+recipes.SetupConfirmed] = "2026-12-04T00:00:00Z"
		}
		if _, err := h.e.Run(context.Background(), request(gateway.RoutesAction, app)); err == nil {
			t.Fatalf("%+v: routes applied", c)
		}
		if len(h.c.applies) != 0 || len(h.g.reports) != 0 {
			t.Fatalf("%+v: applied %+v, reported %d", c, h.c.applies, len(h.g.reports))
		}
	}
}

// A routes run for a tunnel-only app whose block could not be read fails
// and applies nothing: rendered, it would lock in the closed routes, and
// only a failed run is sent again (gateway/network_routes.go).
func TestRoutesWithoutBlockFails(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	app.State, app.Placed = "running", true
	app.AllowMode, app.TunnelWorkspace = gateway.AllowTunnel, "hatchyard"
	h := newHarness(t, app)
	h.g.secrets.Generated["status."+recipes.SetupConfirmed] = "2026-12-04T00:00:00Z"
	_, err := h.e.Run(context.Background(), request(gateway.RoutesAction, app))
	if err == nil || !strings.Contains(err.Error(), "tries again") {
		t.Fatalf("%v", err)
	}
	if len(h.c.applies) != 0 || len(h.g.reports) != 0 {
		t.Fatalf("applied %d, reported %d", len(h.c.applies), len(h.g.reports))
	}
	// Any other mode needs no block.
	app.AllowMode, app.TunnelWorkspace = gateway.AllowAnyone, ""
	h = newHarness(t, app)
	h.g.secrets.Generated["status."+recipes.SetupConfirmed] = "2026-12-04T00:00:00Z"
	if _, err := h.e.Run(context.Background(), request(gateway.RoutesAction, app)); err != nil {
		t.Fatal(err)
	}
}
