package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

const (
	testIssuer = "https://console.example.test"
	// testACMEPass looks like a console ACME password and is not one.
	testACMEPass = "aCmEpAsSwOrD00000000000000000000000000000x0"
)

// fakeConsoleACME stands in for the cluster's Secret, the gateway's door
// client and the console behind it.
type fakeConsoleACME struct {
	state                cluster.ConsoleACMEState
	door                 gateway.DoorClientView
	doorErr, credErr     error
	doorCalls, credCalls int
	puts                 []*cluster.ConsoleACME
	zone                 string
}

func installFakeConsoleACME(t *testing.T) *fakeConsoleACME {
	t.Helper()
	t.Setenv("HATCHYARD_KEY", "hy_operatorkeyfortests")
	f := &fakeConsoleACME{door: gateway.DoorClientView{Set: true, ClientID: "gw-7", Issuer: testIssuer, TeamID: "3", InstallID: 7}, zone: "example.com"}
	saved := consoleACMEDeps
	t.Cleanup(func() { consoleACMEDeps = saved })
	consoleACMEDeps.state = func(ctx context.Context, k *cluster.Kube) (cluster.ConsoleACMEState, error) { return f.state, nil }
	consoleACMEDeps.put = func(ctx context.Context, k *cluster.Kube, c *cluster.ConsoleACME) error {
		f.puts = append(f.puts, c)
		f.state = cluster.ConsoleACMEState{Present: true, Endpoint: c.Endpoint, Zone: c.Zone}
		return nil
	}
	consoleACMEDeps.doorClient = func(ctx context.Context, url, key string) (gateway.DoorClientView, error) {
		f.doorCalls++
		return f.door, f.doorErr
	}
	consoleACMEDeps.credential = func(ctx context.Context, url, key string) (gateway.ACMECredential, error) {
		f.credCalls++
		if f.credErr != nil {
			return gateway.ACMECredential{}, f.credErr
		}
		return gateway.ACMECredential{Username: "acme-" + strings.Repeat("0f", 16), Password: testACMEPass, Endpoint: testIssuer + "/api/acme", Zone: f.zone}, nil
	}
	return f
}

func upgradeConsole(t *testing.T, dir string, extra ...string) (int, string, string) {
	t.Helper()
	return run(t, append([]string{"upgrade", "--gateway-image", "img:1", "--config-dir", dir}, extra...)...)
}

func assertNoACMEPass(t *testing.T, dir string, outs ...string) {
	t.Helper()
	for _, s := range outs {
		if strings.Contains(s, testACMEPass) {
			t.Fatalf("the ACME password was printed: %q", s)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "hatchyard.yaml")); err == nil && strings.Contains(string(b), testACMEPass) {
		t.Fatal("the ACME password is in hatchyard.yaml")
	}
}

// --dns-provider console on a linked server: the credential is got once,
// saved in the cluster before Traefik changes, given to Traefik, and the
// gateway and saved settings use the wildcard. Later upgrades keep it.
func TestUpgradeConsoleWildcard(t *testing.T) {
	f := installFakes(t)
	c := installFakeConsoleACME(t)
	dir := t.TempDir()
	writeInstallK3s(t, dir)

	code, out, errOut := upgradeConsole(t, dir, "--dns-provider", "console")
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if c.doorCalls != 1 || c.credCalls != 1 || len(c.puts) != 1 {
		t.Fatalf("door %d, credential %d, saved %d", c.doorCalls, c.credCalls, len(c.puts))
	}
	if len(f.traefikDNS) != 1 || f.traefikDNS[0] == nil || f.traefikDNS[0].Provider != config.DNSProviderConsole ||
		f.traefikDNS[0].Console == nil || string(f.traefikDNS[0].Console.Password) != testACMEPass || f.traefikDNS[0].Console.Endpoint != testIssuer+"/api/acme" {
		t.Fatalf("Traefik was given %+v", f.traefikDNS)
	}
	if f.gatewayOpts.Wildcard != "example.com" {
		t.Fatalf("gateway wildcard %q", f.gatewayOpts.Wildcard)
	}
	in, err := config.LoadInstall(dir)
	if err != nil || in.Certificates == nil || in.Certificates.DNSProvider != "console" || in.Certificates.TokenFile != "" || in.WildcardZone() != "example.com" {
		t.Fatalf("saved %+v (%v)", in.Certificates, err)
	}
	if !strings.Contains(errOut, "Traefik restarts once") {
		t.Fatalf("the output does not say Traefik restarts: %q", errOut)
	}
	assertNoACMEPass(t, dir, out, errOut)

	// A plain upgrade keeps the credential the cluster has: no gateway or
	// console call, and nothing new for Traefik to restart for.
	code, out, errOut = upgradeConsole(t, dir)
	if code != 0 || c.doorCalls != 1 || c.credCalls != 1 || len(f.traefikDNS) != 2 || f.traefikDNS[1] == nil || f.traefikDNS[1].Console != nil {
		t.Fatalf("again: exit %d stderr %q door %d credential %d dns %+v", code, errOut, c.doorCalls, c.credCalls, f.traefikDNS)
	}
	assertNoACMEPass(t, dir, out, errOut)

	// --dns-provider console again checks the link, and keeps the
	// credential for the same console.
	code, _, errOut = upgradeConsole(t, dir, "--dns-provider", "console")
	if code != 0 || c.doorCalls != 2 || c.credCalls != 1 || f.traefikDNS[2].Console != nil || !strings.Contains(errOut, "keeping it") {
		t.Fatalf("given again: exit %d stderr %q door %d credential %d", code, errOut, c.doorCalls, c.credCalls)
	}

	// --renew-acme-credential gets a new one.
	code, _, errOut = upgradeConsole(t, dir, "--renew-acme-credential")
	if code != 0 || c.credCalls != 2 || len(c.puts) != 2 || f.traefikDNS[3].Console == nil {
		t.Fatalf("renew: exit %d stderr %q credential %d", code, errOut, c.credCalls)
	}

	// A credential for another console address is replaced.
	c.state.Endpoint = "https://old-console.example.test/api/acme"
	code, _, errOut = upgradeConsole(t, dir, "--dns-provider", "console")
	if code != 0 || c.credCalls != 3 || !strings.Contains(errOut, "another console address") {
		t.Fatalf("moved console: exit %d stderr %q credential %d", code, errOut, c.credCalls)
	}

	// The Secret went missing: a plain upgrade gets a new one.
	c.state = cluster.ConsoleACMEState{}
	code, _, errOut = upgradeConsole(t, dir)
	if code != 0 || c.credCalls != 4 || f.traefikDNS[len(f.traefikDNS)-1].Console == nil {
		t.Fatalf("missing: exit %d stderr %q credential %d", code, errOut, c.credCalls)
	}
}

// A server not linked to a console is refused in plain words, before
// anything changes, and nothing is asked of the console.
func TestUpgradeConsoleRefusedWhenNotLinked(t *testing.T) {
	for name, set := range map[string]func(*fakeConsoleACME){
		"no door client":    func(c *fakeConsoleACME) { c.door = gateway.DoorClientView{} },
		"gateway unreached": func(c *fakeConsoleACME) { c.doorErr = errors.New("connection refused") },
	} {
		t.Run(name, func(t *testing.T) {
			f := installFakes(t)
			c := installFakeConsoleACME(t)
			set(c)
			dir := t.TempDir()
			writeInstallK3s(t, dir)
			code, _, errOut := upgradeConsole(t, dir, "--dns-provider", "console")
			if code != 1 || !strings.Contains(errOut, "Nothing was changed") {
				t.Fatalf("exit %d stderr %q", code, errOut)
			}
			if c.doorErr == nil {
				if !strings.Contains(errOut, "not linked to a console") || !strings.Contains(errOut, "Turn on sign-in") {
					t.Fatalf("stderr %q does not say what to do", errOut)
				}
			}
			if c.credCalls != 0 || len(c.puts) != 0 || len(f.traefikDNS) != 0 || f.ensureCalls != 0 {
				t.Fatalf("changed things anyway: credential %d saved %d traefik %d gateway %d", c.credCalls, len(c.puts), len(f.traefikDNS), f.ensureCalls)
			}
			if in, _ := config.LoadInstall(dir); in.Certificates != nil {
				t.Fatalf("saved %+v", in.Certificates)
			}
		})
	}
}

// A gateway older than the credential route, or older still than the
// door-client route (M4): this run updates it with the certificates as
// they were, and says to run again.
func TestUpgradeConsoleWaitsForAnOldGateway(t *testing.T) {
	for name, set := range map[string]func(*fakeConsoleACME){
		"no credential route":  func(c *fakeConsoleACME) { c.credErr = client.ErrNotFound },
		"no door-client route": func(c *fakeConsoleACME) { c.doorErr = client.ErrNotFound },
	} {
		t.Run(name, func(t *testing.T) {
			f := installFakes(t)
			c := installFakeConsoleACME(t)
			set(c)
			dir := t.TempDir()
			writeInstallK3s(t, dir)
			code, _, errOut := upgradeConsole(t, dir, "--dns-provider", "console")
			if code != 0 || !strings.Contains(errOut, "sudo hatchyard upgrade --dns-provider console") || strings.Contains(errOut, "not linked") {
				t.Fatalf("exit %d stderr %q", code, errOut)
			}
			if len(f.traefikDNS) != 1 || f.traefikDNS[0] != nil || f.gatewayOpts.Wildcard != "" || f.ensureCalls != 1 || len(c.puts) != 0 {
				t.Fatalf("dns %+v wildcard %q gateway %d saved %d", f.traefikDNS, f.gatewayOpts.Wildcard, f.ensureCalls, len(c.puts))
			}
			if in, _ := config.LoadInstall(dir); in.Certificates != nil {
				t.Fatalf("saved %+v", in.Certificates)
			}
		})
	}
}

// I2: the console answers only for the server's workspace address. A
// credential for another zone is refused before anything changes, and a
// kept one for another zone is replaced, not used.
func TestUpgradeConsoleChecksTheZone(t *testing.T) {
	f := installFakes(t)
	c := installFakeConsoleACME(t)
	c.zone = "other.example.com"
	dir := t.TempDir()
	writeInstallK3s(t, dir)
	code, out, errOut := upgradeConsole(t, dir, "--dns-provider", "console")
	if code != 1 || !strings.Contains(errOut, "only for this server's workspace address other.example.com, but the server's domain is example.com") ||
		!strings.Contains(errOut, "--dns-provider digitalocean") || len(c.puts) != 0 || len(f.traefikDNS) != 0 || f.ensureCalls != 0 {
		t.Fatalf("exit %d stderr %q saved %d", code, errOut, len(c.puts))
	}
	assertNoACMEPass(t, dir, out, errOut)

	// The cluster holds a credential for another zone: a plain upgrade
	// with console saved replaces it.
	c.zone = "example.com"
	if code, _, errOut := upgradeConsole(t, dir, "--dns-provider", "console"); code != 0 {
		t.Fatalf("switch: exit %d stderr %q", code, errOut)
	}
	c.state.Zone = "other.example.com"
	code, _, errOut = upgradeConsole(t, dir)
	if code != 0 || c.credCalls != 3 || !strings.Contains(errOut, "not for example.com") || f.traefikDNS[len(f.traefikDNS)-1].Console == nil {
		t.Fatalf("kept for another zone: exit %d stderr %q credential %d", code, errOut, c.credCalls)
	}
}

func TestConsoleProviderRefusals(t *testing.T) {
	installFakes(t)
	installFakeConsoleACME(t)
	dir := t.TempDir()
	writeInstallK3s(t, dir)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--dns-provider", "console", "--dns-token-file", "/etc/hatchyard/dns-token"}, "takes no --dns-token-file"},
		{[]string{"--renew-acme-credential"}, "--renew-acme-credential is for wildcard certificates through the console"},
		{[]string{"gitea", "--dns-provider", "console"}, "without a tool name"},
	} {
		if code, _, errOut := upgradeConsole(t, dir, c.args...); code != 2 || !strings.Contains(errOut, c.want) {
			t.Errorf("%v: exit %d stderr %q", c.args, code, errOut)
		}
	}
	f := installFakeUp(t)
	code, _, errOut := run(t, upArgs(t.TempDir(), "--dns-provider", "console")...)
	if code != 2 || !strings.Contains(errOut, "for hatchyard upgrade") || len(f.clusterCalls()) != 0 {
		t.Fatalf("up: exit %d stderr %q", code, errOut)
	}
}

// A credential that is not the console's shape, or not for its address,
// is never kept.
func TestUpgradeConsoleChecksTheCredential(t *testing.T) {
	f := installFakes(t)
	c := installFakeConsoleACME(t)
	consoleACMEDeps.credential = func(ctx context.Context, url, key string) (gateway.ACMECredential, error) {
		c.credCalls++
		return gateway.ACMECredential{Username: "acme-" + strings.Repeat("0f", 16), Password: testACMEPass, Endpoint: "https://elsewhere.example.test/api/acme"}, nil
	}
	dir := t.TempDir()
	writeInstallK3s(t, dir)
	code, out, errOut := upgradeConsole(t, dir, "--dns-provider", "console")
	if code != 1 || !strings.Contains(errOut, "not under its own address") || len(c.puts) != 0 || len(f.traefikDNS) != 0 {
		t.Fatalf("exit %d stderr %q saved %d", code, errOut, len(c.puts))
	}
	assertNoACMEPass(t, dir, out, errOut)
}
