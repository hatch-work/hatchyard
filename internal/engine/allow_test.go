package engine

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

// An app only some networks may reach: the Middleware is applied before
// any Ingress names it, and every Ingress (its own address and its domain)
// names it. Its kept objects include it, so a later render without it
// prunes it.
func TestDeployPutsTheAllowListOnEveryAddress(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	app.ExtraHosts = []string{"status.acme.org"}
	app.AllowMode = gateway.AllowNetworks
	app.AllowFrom = []gateway.AllowEntry{{CIDR: "203.0.113.0/24", Label: "Head office"}, {CIDR: "2001:db8::/48"}}
	h := newHarness(t, app)
	h.g.secrets.Generated["status."+recipes.SetupConfirmed] = "2026-12-04T00:00:00Z"
	if _, err := h.e.Run(context.Background(), request("upgrade", app)); err != nil {
		t.Fatalf("run: %v\nlogs:\n%s", err, h.logs)
	}
	ref := "app-status-hatchyard-allow@kubernetescrd"
	var mwAt, firstIngress = -1, -1
	var ingresses int
	i := 0
	for _, a := range h.c.applies {
		for _, d := range a.docs {
			switch d["kind"] {
			case "Middleware":
				mwAt = i
				spec := d["spec"].(map[string]any)["ipAllowList"].(map[string]any)
				got := []string{}
				for _, r := range spec["sourceRange"].([]any) {
					got = append(got, r.(string))
				}
				if !slices.Equal(got, []string{"203.0.113.0/24", "2001:db8::/48"}) {
					t.Fatalf("sourceRange %v", got)
				}
				if d["metadata"].(map[string]any)["namespace"] != "app-status" {
					t.Fatalf("middleware in %v", d["metadata"])
				}
			case "Ingress":
				ingresses++
				if firstIngress < 0 {
					firstIngress = i
				}
				ann := d["metadata"].(map[string]any)["annotations"].(map[string]any)
				if ann[generate.MiddlewaresAnnotation] != ref {
					t.Fatalf("ingress %v: middlewares %v", d["metadata"].(map[string]any)["name"], ann[generate.MiddlewaresAnnotation])
				}
			}
			i++
		}
	}
	if mwAt < 0 || ingresses != 2 || mwAt > firstIngress {
		t.Fatalf("middleware at %d, %d ingresses from %d", mwAt, ingresses, firstIngress)
	}
	if !h.c.kept["Middleware/hatchyard-allow"] {
		t.Fatalf("kept %v", h.c.kept)
	}

	// Open to anyone again: no Middleware, no annotation, and it is not
	// kept, so the prune deletes it.
	app.AllowMode, app.AllowFrom = gateway.AllowAnyone, nil
	h = newHarness(t, app)
	h.g.secrets.Generated["status."+recipes.SetupConfirmed] = "2026-12-04T00:00:00Z"
	if _, err := h.e.Run(context.Background(), request("upgrade", app)); err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, a := range h.c.applies {
		for _, d := range a.docs {
			if d["kind"] == "Middleware" || strings.Contains(toString(d), "router.middlewares") {
				t.Fatalf("anyone still carries the allow list: %v", d["metadata"])
			}
		}
	}
	if h.c.kept["Middleware/hatchyard-allow"] {
		t.Fatal("the allow list is kept for an app open to anyone")
	}
}

// A record with a list the gateway would never keep stops the deploy:
// a bad record never opens the app.
func TestDeployRefusesABadAllowList(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	app.AllowMode = gateway.AllowNetworks
	app.AllowFrom = []gateway.AllowEntry{{CIDR: "0.0.0.0/0"}}
	h := newHarness(t, app)
	_, err := h.e.Run(context.Background(), request("upgrade", app))
	if err == nil || !strings.Contains(err.Error(), "0.0.0.0/0") {
		t.Fatalf("err %v", err)
	}
	if len(h.c.applies) != 0 {
		t.Fatal("something was applied")
	}
}

// A template install: the Middleware goes with the namespace's guards,
// first, and every published host's Ingress names it.
func TestTemplatePutsTheAllowListOnEveryAddress(t *testing.T) {
	h, _, req := templateHarness(t, "web-app-postgres", "guests")
	a := h.g.apps[appID]
	a.AllowMode, a.AllowFrom = gateway.AllowNetworks, nil // locked: nobody yet
	h.g.apps[appID] = a
	if _, err := h.e.RunTemplate(context.Background(), req, templatesfs.FS); err != nil {
		t.Fatalf("run: %v\nlogs:\n%s", err, h.logs)
	}
	ref := "app-guests-hatchyard-allow@kubernetescrd"
	var seenMW bool
	var ingresses int
	for _, ap := range h.c.applies {
		for _, d := range ap.docs {
			switch d["kind"] {
			case "Middleware":
				seenMW = true
				ranges := d["spec"].(map[string]any)["ipAllowList"].(map[string]any)["sourceRange"].([]any)
				if len(ranges) != 1 || ranges[0] != generate.NobodyRange {
					t.Fatalf("locked sourceRange %v", ranges)
				}
			case "Ingress":
				if !seenMW {
					t.Fatal("an Ingress was applied before the Middleware")
				}
				ingresses++
				ann := d["metadata"].(map[string]any)["annotations"].(map[string]any)
				if ann[generate.MiddlewaresAnnotation] != ref {
					t.Fatalf("middlewares %v", ann[generate.MiddlewaresAnnotation])
				}
			}
		}
	}
	if !seenMW || ingresses == 0 {
		t.Fatalf("middleware %v, %d ingresses", seenMW, ingresses)
	}
	if !h.c.kept["Middleware/hatchyard-allow"] {
		t.Fatalf("kept %v", h.c.kept)
	}
}

// tunnelDocs checks the applied objects of a tunnel-only app with its
// block known: the tunnel allow list in the app's namespace before any
// Ingress, every Ingress on the tunnel entry point alone and naming it
// first, and no public allow list.
func tunnelDocs(t *testing.T, applies []applyCall, ns string) {
	t.Helper()
	ref := ns + "-tunnel-only-hatchyard@kubernetescrd"
	var seenMW bool
	var ingresses int
	for _, a := range applies {
		for _, d := range a.docs {
			md := d["metadata"].(map[string]any)
			switch d["kind"] {
			case "Middleware":
				if md["name"] == generate.AllowListName {
					t.Fatal("the public allow list was applied for a tunnel app")
				}
				if md["name"] != "tunnel-only-hatchyard" {
					continue
				}
				seenMW = true
				ranges := d["spec"].(map[string]any)["ipAllowList"].(map[string]any)["sourceRange"].([]any)
				if len(ranges) != 1 || ranges[0] != "100.96.7.0/24" || md["namespace"] != ns {
					t.Fatalf("tunnel allow list %v in %v", ranges, md["namespace"])
				}
			case "Ingress":
				ingresses++
				if !seenMW {
					t.Fatal("an Ingress was applied before the tunnel allow list")
				}
				ann := md["annotations"].(map[string]any)
				if ann["traefik.ingress.kubernetes.io/router.entrypoints"] != "tunnel" {
					t.Fatalf("%v on %v", md["name"], ann["traefik.ingress.kubernetes.io/router.entrypoints"])
				}
				if mws, _ := ann[generate.MiddlewaresAnnotation].(string); !strings.HasPrefix(mws, ref) {
					t.Fatalf("%v: middlewares %q", md["name"], mws)
				}
			}
		}
	}
	if !seenMW || ingresses == 0 {
		t.Fatalf("middleware %v, %d ingresses", seenMW, ingresses)
	}
}

// A tunnel-only app whose read carries the workspace's block is routed on
// the tunnel entry point, on a recipe deploy and a template install alike.
func TestDeployRoutesATunnelAppOnTheTunnel(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	app.AllowMode = gateway.AllowTunnel
	app.TunnelWorkspace, app.TunnelBlock = "hatchyard", "100.96.7.0/24"
	h := newHarness(t, app)
	h.g.secrets.Generated["status."+recipes.SetupConfirmed] = "2026-12-04T00:00:00Z"
	if _, err := h.e.Run(context.Background(), request("upgrade", app)); err != nil {
		t.Fatalf("run: %v\nlogs:\n%s", err, h.logs)
	}
	tunnelDocs(t, h.c.applies, "app-status")

	th, _, req := templateHarness(t, "web-app-postgres", "guests")
	a := th.g.apps[appID]
	a.AllowMode, a.TunnelWorkspace, a.TunnelBlock = gateway.AllowTunnel, "hatchyard", "100.96.7.0/24"
	th.g.apps[appID] = a
	if _, err := th.e.RunTemplate(context.Background(), req, templatesfs.FS); err != nil {
		t.Fatalf("run: %v\nlogs:\n%s", err, th.logs)
	}
	tunnelDocs(t, th.c.applies, "app-guests")
}
