package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

// zoneHarness is the policy harness on a k3s server named
// acme.example.com, with saved as its saved cookie zone and inForce as the
// one its cluster runs.
func zoneHarness(t *testing.T, saved, inForce string) *agentHarness {
	t.Helper()
	h := policyHarness(t, hostedPolicy)
	in, err := config.LoadInstall(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	in.Domain, in.Kubeconfig, in.CookieZone = "acme.example.com", cluster.K3sKubeconfig, saved
	if err := config.SaveInstall(h.dir, in); err != nil {
		t.Fatal(err)
	}
	h.f.inForce = inForce
	return h
}

func savedZone(t *testing.T, h *agentHarness) string {
	t.Helper()
	in, err := config.LoadInstall(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	return in.CookieZone
}

// runZone runs one cookie_zone request and returns its final report.
func runZone(t *testing.T, h *agentHarness, set map[string]string) queueUpdate {
	t.Helper()
	h.q.pending = []gateway.InstallRequest{policyRequest("z1", set)}
	h.q.wantFinals = 1
	if code, _, errOut := h.run(t); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	finals := h.q.finalUpdates()
	if len(finals) != 1 {
		t.Fatalf("finals %+v", finals)
	}
	return finals[0]
}

// The agent turns the filter on the way upgrade does, saves the zone once
// it is on, and gives the gateway the zone to report.
func TestAgentCookieZoneOn(t *testing.T) {
	h := zoneHarness(t, "", "")
	got := runZone(t, h, map[string]string{"cookie_zone": "example.com"})
	if got.State != "done" || got.Message != "The cookie filter is on: Traefik drops cookies apps set for example.com and for other workspaces under it." {
		t.Fatalf("final %+v", got)
	}
	if len(h.f.guards) != 1 || h.f.guards[0] == nil || h.f.guards[0].Zone != "example.com" || h.f.guards[0].Domains[0] != "acme.example.com" {
		t.Fatalf("guards %+v", h.f.guards)
	}
	if order := strings.Join(h.f.order, ","); order != "traefik,cookieGuard,ensureGateway" {
		t.Fatalf("order %s", order)
	}
	if z := savedZone(t, h); z != "example.com" {
		t.Fatalf("saved %q", z)
	}
	if h.f.gatewayOpts.CookieZone != "example.com" || h.f.gatewayOpts.Image != testRunningImage || h.f.gatewayOpts.Domain != "acme.example.com" {
		t.Fatalf("gateway opts %+v", h.f.gatewayOpts)
	}
}

// When Traefik does not work with the filter it is put back: the request
// fails with the guard's message, nothing is saved, and the gateway keeps
// reporting no zone.
func TestAgentCookieZoneRollback(t *testing.T) {
	h := zoneHarness(t, "", "")
	h.f.guardErr = errors.New("The cookie filter could not be turned on; Traefik is back as it was. the log of Traefik's pod traefik-abc reports: ERR Plugins are disabled because an error has occurred.\n\nWhat the cluster showed with the cookie filter on, before Traefik was put back:\n\nTraefik pod traefik-abc: Running")
	got := runZone(t, h, map[string]string{"cookie_zone": "example.com"})
	want := "The cookie filter could not be turned on; Traefik is back as it was. the log of Traefik's pod traefik-abc reports: ERR Plugins are disabled because an error has occurred."
	if got.State != "failed" || got.Message != want {
		t.Fatalf("final %+v, want message %q", got, want)
	}
	if z := savedZone(t, h); z != "" {
		t.Fatalf("saved %q after a rollback", z)
	}
	if h.f.ensureCalls != 0 {
		t.Fatalf("the gateway was re-applied %d times; it already reports no zone", h.f.ensureCalls)
	}
}

// A rollback while a zone was in force (a new plugin version that does
// not load, say) leaves the filter off, and the gateway is told so.
func TestAgentCookieZoneRollbackFromAZoneInForce(t *testing.T) {
	h := zoneHarness(t, "example.com", "example.com")
	h.f.guardErr = errors.New("The cookie filter could not be turned on; Traefik is back as it was. Traefik did not route requests with the filter on.")
	applyGuard := installDeps.applyCookieGuard
	installDeps.applyCookieGuard = func(ctx context.Context, k *cluster.Kube, email string, dns *cluster.DNSChallenge, guard *cluster.CookieGuard, routes func(context.Context) error, log func(string)) error {
		err := applyGuard(ctx, k, email, dns, guard, routes, log)
		h.f.inForce = "" // the rollback took the filter off
		return err
	}
	got := runZone(t, h, map[string]string{"cookie_zone": "example.com"})
	if got.State != "failed" || got.Message != "The cookie filter could not be turned on; Traefik is back as it was. Traefik did not route requests with the filter on." {
		t.Fatalf("final %+v", got)
	}
	if h.f.ensureCalls != 1 || h.f.gatewayOpts.CookieZone != "" {
		t.Fatalf("gateway applied %d times with zone %q, want once with none", h.f.ensureCalls, h.f.gatewayOpts.CookieZone)
	}
}

// none turns the filter off, saves that, and the gateway reports no zone.
func TestAgentCookieZoneNone(t *testing.T) {
	h := zoneHarness(t, "example.com", "example.com")
	got := runZone(t, h, map[string]string{"cookie_zone": "none"})
	if got.State != "done" || got.Message != "The cookie filter is off: cookies apps set pass unchanged." {
		t.Fatalf("final %+v", got)
	}
	if len(h.f.guards) != 1 || h.f.guards[0] != nil {
		t.Fatalf("guards %+v", h.f.guards)
	}
	if z := savedZone(t, h); z != "" {
		t.Fatalf("saved %q", z)
	}
	if h.f.ensureCalls != 1 || h.f.gatewayOpts.CookieZone != "" {
		t.Fatalf("gateway applied %d times with zone %q", h.f.ensureCalls, h.f.gatewayOpts.CookieZone)
	}
}

// The agent refuses what the gateway refuses, and a zone that does not fit
// this server's domain, changing nothing.
func TestAgentCookieZoneRefused(t *testing.T) {
	for name, c := range map[string]struct {
		set  map[string]string
		want string
	}{
		"with retain_days": {map[string]string{"cookie_zone": "example.com", "retain_days": "7"}, "cookie_zone must be alone in its request"},
		"not a domain":     {map[string]string{"cookie_zone": "exa mple"}, "cookie_zone must be a domain"},
		"not a parent":     {map[string]string{"cookie_zone": "example.org"}, "is not under example.org"},
	} {
		t.Run(name, func(t *testing.T) {
			h := zoneHarness(t, "", "")
			got := runZone(t, h, c.set)
			if got.State != "failed" || !strings.Contains(got.Message, c.want) {
				t.Fatalf("final %+v, want %q", got, c.want)
			}
			if len(h.f.guards) != 0 || h.f.ensureCalls != 0 || savedZone(t, h) != "" {
				t.Fatalf("something changed: guards %+v, %d applies", h.f.guards, h.f.ensureCalls)
			}
		})
	}
}
