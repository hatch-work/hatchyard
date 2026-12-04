package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// A domain of the app's own gets an Ingress of its own, to the app's first
// public port, through websecure with the letsencrypt resolver, and is
// reported as one of the app's hosts.
func TestDeployAddsTheAppsOwnDomain(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	app.ExtraHosts = []string{"status.acme.org"}
	h := newHarness(t, app)
	// Its setup was done and published.
	h.g.secrets.Generated["status."+recipes.SetupConfirmed] = "2026-12-04T00:00:00Z"
	res, err := h.e.Run(context.Background(), request("upgrade", app))
	if err != nil {
		t.Fatalf("run: %v\nlogs:\n%s", err, h.logs)
	}
	if strings.Join(res.Hosts, ",") != "status.example.com,status.acme.org" {
		t.Fatalf("hosts %v", res.Hosts)
	}
	var found bool
	for _, a := range h.c.applies {
		for _, d := range a.docs {
			if d["kind"] != "Ingress" {
				continue
			}
			s := toString(d)
			if !strings.Contains(s, "status.acme.org;") {
				continue
			}
			found = true
			md := d["metadata"].(map[string]any)
			if name := md["name"].(string); !strings.HasPrefix(name, "status-x-") {
				t.Fatalf("the domain's Ingress is named %s", name)
			}
			ann := md["annotations"].(map[string]any)
			if ann["traefik.ingress.kubernetes.io/router.tls.certresolver"] != "letsencrypt" || ann["traefik.ingress.kubernetes.io/router.entrypoints"] != "websecure" {
				t.Fatalf("annotations %v", ann)
			}
			spec := d["spec"].(map[string]any)
			tls := spec["tls"].([]any)[0].(map[string]any)
			if tls["hosts"].([]any)[0] != "status.acme.org" {
				t.Fatalf("tls %v", tls)
			}
		}
	}
	if !found {
		t.Fatal("no Ingress for the app's own domain")
	}
	if last := h.g.reports[len(h.g.reports)-1]; last.State != "running" || len(last.Hosts) != 2 {
		t.Fatalf("last report %+v", last)
	}
}

func TestDeployRefusesADomainServedElsewhere(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	app.ExtraHosts = []string{"www.acme.org"}
	h := newHarness(t, app)
	h.c.hosts = []cluster.IngressHost{{Namespace: "app-site", Name: "site-x-1", Host: "www.acme.org"}}
	_, err := h.e.Run(context.Background(), request("upgrade", app))
	if err == nil || !strings.Contains(err.Error(), "www.acme.org is already served") {
		t.Fatalf("err %v", err)
	}
	if len(h.c.applies) != 0 {
		t.Fatal("something was applied")
	}
}

// The record comes from the gateway, which does not know the stack's
// domain: the engine refuses a name under it, and other names no app may
// have, before anything is applied.
func TestDeployRefusesAPlatformDomain(t *testing.T) {
	for _, host := range []string{"yard.example.com", "x.status.example.com", "example.com", "hatchyard.acme.org", "10.0.0.1.sslip.io", "box.internal", "*.acme.org"} {
		app := testApp(t, "status", "uptime-kuma")
		app.ExtraHosts = []string{host}
		h := newHarness(t, app)
		if _, err := h.e.Run(context.Background(), request("upgrade", app)); err == nil {
			t.Errorf("%s: deployed", host)
		}
		if len(h.c.applies) != 0 {
			t.Errorf("%s: something was applied", host)
		}
	}
}
