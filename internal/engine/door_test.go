package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// A private app: the door's Middlewares are applied before any Ingress
// names them, every Ingress (its own address and its domain) names the
// allow list, then forwardAuth, then the strip, and they are kept, so a
// render as anyone prunes them.
func TestDeployPutsTheDoorOnEveryAddress(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	app.ExtraHosts = []string{"status.acme.org"}
	app.AllowMode = gateway.AllowNetworks
	app.AllowFrom = []gateway.AllowEntry{{CIDR: "203.0.113.0/24"}}
	app.Access = gateway.AccessMembers
	h := newHarness(t, app)
	h.g.secrets.Generated["status."+recipes.SetupConfirmed] = "2026-12-04T00:00:00Z"
	if _, err := h.e.Run(context.Background(), request("upgrade", app)); err != nil {
		t.Fatalf("run: %v\nlogs:\n%s", err, h.logs)
	}
	want := "app-status-hatchyard-allow@kubernetescrd,app-status-hatchyard-door@kubernetescrd,app-status-hatchyard-door-strip@kubernetescrd"
	mws, ingresses, firstIngress, lastMW, i := 0, 0, -1, -1, 0
	for _, a := range h.c.applies {
		for _, d := range a.docs {
			switch d["kind"] {
			case "Middleware":
				mws++
				lastMW = i
			case "Ingress":
				ingresses++
				if firstIngress < 0 {
					firstIngress = i
				}
				ann := d["metadata"].(map[string]any)["annotations"].(map[string]any)
				if ann[generate.MiddlewaresAnnotation] != want {
					t.Fatalf("ingress %v: middlewares %v", d["metadata"].(map[string]any)["name"], ann[generate.MiddlewaresAnnotation])
				}
			}
			i++
		}
	}
	if mws != 3 || ingresses != 2 || lastMW > firstIngress {
		t.Fatalf("%d middlewares (last at %d), %d ingresses from %d", mws, lastMW, ingresses, firstIngress)
	}
	for _, k := range []string{"Middleware/hatchyard-door", "Middleware/hatchyard-door-strip"} {
		if !h.c.kept[k] {
			t.Fatalf("%s not kept: %v", k, h.c.kept)
		}
	}
	app.AllowMode, app.AllowFrom, app.Access = gateway.AllowAnyone, nil, gateway.AccessAnyone
	h = newHarness(t, app)
	h.g.secrets.Generated["status."+recipes.SetupConfirmed] = "2026-12-04T00:00:00Z"
	if _, err := h.e.Run(context.Background(), request("upgrade", app)); err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, a := range h.c.applies {
		for _, d := range a.docs {
			if d["kind"] == "Middleware" || strings.Contains(toString(d), "hatchyard-door") {
				t.Fatalf("anyone still carries the door: %v", d["metadata"])
			}
		}
	}
	if h.c.kept["Middleware/hatchyard-door"] {
		t.Fatal("the door is kept for an app open to anyone")
	}
}
