package cli

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
)

func upZoneArgs(dir string, extra ...string) []string {
	return append([]string{"up", "--domain", "acme.example.com", "--email", "me@example.com",
		"--gateway-image", "ghcr.io/hatch-work/hatchyard:v9.9.9", "--config-dir", dir}, extra...)
}

func TestUpTurnsTheCookieFilterOnWhenAsked(t *testing.T) {
	f := installFakeUp(t)
	// As the cluster does: the operator key is made once; applying the
	// gateway again finds its record.
	ensure := upDeps.ensureGateway
	upDeps.ensureGateway = func(ctx context.Context, k *cluster.Kube, o cluster.GatewayOpts) (string, bool, error) {
		key, created, err := ensure(ctx, k, o)
		f.key, f.created = "", false
		return key, created, err
	}
	dir := t.TempDir()
	code, _, errOut := run(t, upZoneArgs(dir, "--cookie-zone", "example.com")...)
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	want := &cluster.CookieGuard{Zone: "example.com", Domains: []string{"acme.example.com"}}
	if !reflect.DeepEqual(f.guard, want) {
		t.Fatalf("guard = %+v, want %+v", f.guard, want)
	}
	// After the gateway answers: that request is the routing check.
	calls := strings.Join(f.calls, ",")
	if !strings.Contains(calls, "waitHealthy,applyCookieGuard") {
		t.Fatalf("calls %s: the filter must follow the gateway's health check", calls)
	}
	in, err := config.LoadInstall(dir)
	if err != nil || in.CookieZone != "example.com" {
		t.Fatalf("saved %+v, %v", in, err)
	}
	// Once the filter is on, the gateway is given its zone to report.
	if !strings.HasSuffix(calls, "applyCookieGuard,ensureGateway,waitHealthy") || f.gatewayOpts.CookieZone != "example.com" {
		t.Fatalf("calls %s, gateway zone %q", calls, f.gatewayOpts.CookieZone)
	}
}

func TestUpLeavesTheCookieFilterOffUnasked(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	code, _, errOut := run(t, upZoneArgs(dir)...)
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if f.called("applyCookieGuard") {
		t.Fatal("the filter was turned on without --cookie-zone")
	}
	if in, _ := config.LoadInstall(dir); in.CookieZone != "" {
		t.Fatalf("saved zone %q", in.CookieZone)
	}
}

func TestUpRefusesABadCookieZone(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"not a parent", upZoneArgs(t.TempDir(), "--cookie-zone", "example.org"), "not under example.org"},
		{"the domain itself", upZoneArgs(t.TempDir(), "--cookie-zone", "acme.example.com"), "not under"},
		{"a top-level domain", upZoneArgs(t.TempDir(), "--cookie-zone", "com"), "two parts"},
		{"IP mode", []string{"up", "--ip", "203.0.113.10", "--gateway-image", "img:1", "--config-dir", t.TempDir(), "--cookie-zone", "example.com"}, "IP mode"},
		{"other cluster", upZoneArgs(t.TempDir(), "--kubeconfig", "/home/me/.kube/config", "--cookie-zone", "example.com"), "k3s"},
		{"sslip.io", []string{"up", "--domain", "203.0.113.10.sslip.io", "--email", "me@example.com", "--gateway-image", "img:1", "--config-dir", t.TempDir(), "--cookie-zone", "sslip.io"}, "IP address"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := installFakeUp(t)
			code, _, errOut := run(t, c.args...)
			if code != 2 || !strings.Contains(errOut, c.want) {
				t.Fatalf("exit %d stderr %q, want it to say %q", code, errOut, c.want)
			}
			if calls := f.clusterCalls(); len(calls) != 0 {
				t.Fatalf("the cluster was touched: %v", calls)
			}
		})
	}
}

func TestUpSaysWhenTheCookieFilterFails(t *testing.T) {
	f := installFakeUp(t)
	f.guardErr = errors.New("The cookie filter could not be turned on; Traefik is back as it was. Traefik's log reports: plugin error.")
	code, _, errOut := run(t, upZoneArgs(t.TempDir(), "--cookie-zone", "example.com")...)
	if code == 0 || !strings.Contains(errOut, "Traefik is back as it was") || !strings.Contains(errOut, "hatchyard upgrade") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
}

// writeZoneInstall writes a k3s install on acme.example.com with zone.
func writeZoneInstall(t *testing.T, dir, zone string) {
	t.Helper()
	writeInstallK3s(t, dir)
	in, err := config.LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	in.Domain, in.Gateway.URL, in.CookieZone = "acme.example.com", "https://yard.acme.example.com", zone
	if err := config.SaveInstall(dir, in); err != nil {
		t.Fatal(err)
	}
}

func TestUpgradeTurnsTheCookieFilterOnKeepsItAndTurnsItOff(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeZoneInstall(t, dir, "")
	want := &cluster.CookieGuard{Zone: "example.com", Domains: []string{"acme.example.com"}}

	code, _, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir, "--cookie-zone", "example.com")
	if code != 0 || len(f.guards) != 1 || !reflect.DeepEqual(f.guards[0], want) {
		t.Fatalf("on: exit %d stderr %q guards %+v", code, errOut, f.guards)
	}
	// The gateway is given the zone in force once the filter is on.
	if got := strings.Join(f.order, ","); got != "traefik,ensureGateway,cookieGuard,ensureGateway" {
		t.Fatalf("order %s: the filter must come once the gateway answers, then the gateway its zone", got)
	}
	if f.gatewayOpts.CookieZone != "example.com" {
		t.Fatalf("gateway zone %q", f.gatewayOpts.CookieZone)
	}
	if in, _ := config.LoadInstall(dir); in.CookieZone != "example.com" {
		t.Fatalf("on: saved %q", in.CookieZone)
	}

	f.order = nil
	code, _, errOut = run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 0 || len(f.guards) != 2 || !reflect.DeepEqual(f.guards[1], want) {
		t.Fatalf("again: exit %d stderr %q guards %+v", code, errOut, f.guards)
	}
	// The zone in force is given from the start: no second restart.
	if got := strings.Join(f.order, ","); got != "traefik,ensureGateway,cookieGuard" || f.gatewayOpts.CookieZone != "example.com" {
		t.Fatalf("again: order %s, gateway zone %q", got, f.gatewayOpts.CookieZone)
	}

	code, _, errOut = run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir, "--cookie-zone", "none")
	if code != 0 || len(f.guards) != 3 || f.guards[2] != nil {
		t.Fatalf("off: exit %d stderr %q guards %+v", code, errOut, f.guards)
	}
	if in, _ := config.LoadInstall(dir); in.CookieZone != "" {
		t.Fatalf("off: saved %q", in.CookieZone)
	}
	if f.gatewayOpts.CookieZone != "" {
		t.Fatalf("off: gateway zone %q", f.gatewayOpts.CookieZone)
	}
}

func TestUpgradeWithoutAZoneHasNoFilter(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstallK3s(t, dir)
	code, _, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 0 || len(f.guards) != 1 || f.guards[0] != nil {
		t.Fatalf("exit %d stderr %q guards %+v", code, errOut, f.guards)
	}
}

func TestUpgradeCookieFilterFailure(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeZoneInstall(t, dir, "example.com")
	f.guardErr = errors.New("The cookie filter could not be turned on; Traefik is back as it was. The gateway did not answer.")
	code, _, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code == 0 || !strings.Contains(errOut, "Traefik is back as it was") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	// The rollback leaves the filter off, and so does the gateway's report.
	if f.gatewayOpts.CookieZone != "" || f.ensureCalls != 1 {
		t.Fatalf("gateway zone %q after %d applies", f.gatewayOpts.CookieZone, f.ensureCalls)
	}
}

func TestUpgradeRefusesACookieZoneWithAToolName(t *testing.T) {
	installFakes(t)
	dir := t.TempDir()
	writeZoneInstall(t, dir, "")
	code, _, errOut := run(t, "upgrade", "gitea", "--config-dir", dir, "--cookie-zone", "example.com")
	if code != 2 || !strings.Contains(errOut, "without a tool name") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
}

func TestCookieZone(t *testing.T) {
	cases := []struct {
		name, flag    string
		given         bool
		saved, domain string
		want          string
		bad           bool
	}{
		{"nothing", "", false, "", "acme.example.com", "", false},
		{"saved kept", "", false, "example.com", "acme.example.com", "example.com", false},
		{"flag", "example.com", true, "", "acme.example.com", "example.com", false},
		{"none", "none", true, "example.com", "acme.example.com", "", false},
		{"saved does not fit a moved domain", "", false, "example.com", "acme.example.org", "", true},
		{"flag does not fit", "example.org", true, "", "acme.example.com", "", true},
		{"move with a new zone", "example.org", true, "example.com", "acme.example.org", "example.org", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := cookieZone(c.flag, c.given, c.saved, c.domain)
			if (err != nil) != c.bad || got != c.want {
				t.Fatalf("cookieZone = %q, %v", got, err)
			}
		})
	}
}

func TestMoveRefusesASavedZoneThatDoesNotFit(t *testing.T) {
	f, m := moveFakes(t)
	dir := moveInstall(t, f, m)
	in, err := config.LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	in.Domain, in.Gateway.URL, in.CookieZone = "old.example.com", "https://yard.old.example.com", "example.com"
	if err := config.SaveInstall(dir, in); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := run(t, "move", "--domain", "new.example.org", "--config-dir", dir)
	if code != 2 || !strings.Contains(errOut, "--cookie-zone") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if after, _ := config.LoadInstall(dir); after.Domain != "old.example.com" || f.ensureCalls != 0 {
		t.Fatalf("something changed: %+v, %d gateway calls", after, f.ensureCalls)
	}
}
