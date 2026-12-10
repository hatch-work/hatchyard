package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/config"
)

// cliTestToken looks like a DigitalOcean token and is not one.
const cliTestToken = "dop_v1_1111111111111111111111111111111111111111111111111111111111111111"

// writeTokenFile writes the test token in a private file and returns its path.
func writeTokenFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "dns-token")
	if err := os.WriteFile(p, []byte(cliTestToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// assertNoToken fails when the token shows anywhere in what the user sees
// or in hatchyard.yaml.
func assertNoToken(t *testing.T, dir string, outs ...string) {
	t.Helper()
	for _, s := range outs {
		if strings.Contains(s, cliTestToken) {
			t.Fatalf("the DNS token was printed: %q", s)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "hatchyard.yaml")); err == nil && strings.Contains(string(b), cliTestToken) {
		t.Fatal("the DNS token is in hatchyard.yaml")
	}
}

func TestUpWildcardCertificates(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	tok := writeTokenFile(t)
	code, out, errOut := run(t, upArgs(dir, "--dns-provider", "digitalocean", "--dns-token-file", tok)...)
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if f.dns == nil || f.dns.Provider != "digitalocean" || string(f.dns.Token) != cliTestToken {
		t.Fatalf("Traefik was given %+v", f.dns)
	}
	if f.gatewayOpts.Wildcard != "example.com" {
		t.Fatalf("gateway wildcard %q", f.gatewayOpts.Wildcard)
	}
	in, err := config.LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	if in.Certificates == nil || in.Certificates.DNSProvider != "digitalocean" || in.Certificates.TokenFile != tok || in.WildcardZone() != "example.com" {
		t.Fatalf("saved %+v", in.Certificates)
	}
	assertNoToken(t, dir, out, errOut)
}

// Without the flags nothing changes: HTTP-01 only, as before.
func TestUpWildcardOffByDefault(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	if code, _, errOut := run(t, upArgs(dir)...); code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if f.dns != nil || f.gatewayOpts.Wildcard != "" {
		t.Fatalf("dns %+v wildcard %q", f.dns, f.gatewayOpts.Wildcard)
	}
	in, err := config.LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	if in.Certificates != nil || in.WildcardZone() != "" {
		t.Fatalf("saved %+v", in.Certificates)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "hatchyard.yaml"))
	if strings.Contains(string(b), "certificates") {
		t.Fatalf("hatchyard.yaml has a certificates block:\n%s", b)
	}
}

func TestUpWildcardRefusals(t *testing.T) {
	tok := writeTokenFile(t)
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"provider only", []string{"--dns-provider", "digitalocean"}, "both --dns-provider and --dns-token-file"},
		{"file only", []string{"--dns-token-file", tok}, "both --dns-provider and --dns-token-file"},
		{"unknown provider", []string{"--dns-provider", "elsewhere", "--dns-token-file", tok}, "not a DNS provider"},
		{"none at up", []string{"--dns-provider", "none"}, "for hatchyard upgrade"},
		{"missing file", []string{"--dns-provider", "digitalocean", "--dns-token-file", filepath.Join(t.TempDir(), "nope")}, "does not exist"},
		{"other cluster", []string{"--dns-provider", "digitalocean", "--dns-token-file", tok, "--kubeconfig", "/tmp/kc"}, "comes with k3s"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := installFakeUp(t)
			dir := t.TempDir()
			code, out, errOut := run(t, upArgs(dir, c.args...)...)
			if code != 2 || !strings.Contains(errOut, c.want) {
				t.Fatalf("exit %d stderr %q, want it to say %q", code, errOut, c.want)
			}
			if calls := f.clusterCalls(); len(calls) != 0 {
				t.Fatalf("the cluster was touched: %v", calls)
			}
			assertNoToken(t, dir, out, errOut)
		})
	}

	// IP mode has no names.
	f := installFakeUp(t)
	code, _, errOut := run(t, "up", "--ip", "203.0.113.10", "--gateway-image", "img:1", "--config-dir", t.TempDir(),
		"--dns-provider", "digitalocean", "--dns-token-file", tok)
	if code != 2 || !strings.Contains(errOut, "IP mode") || len(f.clusterCalls()) != 0 {
		t.Fatalf("exit %d stderr %q calls %v", code, errOut, f.clusterCalls())
	}
}

func TestUpgradeTurnsWildcardOnAndOff(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstallK3s(t, dir)
	tok := writeTokenFile(t)

	code, out, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir, "--dns-provider", "digitalocean", "--dns-token-file", tok)
	if code != 0 {
		t.Fatalf("on: exit %d stderr %q", code, errOut)
	}
	if len(f.traefikDNS) != 1 || f.traefikDNS[0] == nil || string(f.traefikDNS[0].Token) != cliTestToken {
		t.Fatalf("on: Traefik was given %+v", f.traefikDNS)
	}
	if f.gatewayOpts.Wildcard != "example.com" {
		t.Fatalf("on: gateway wildcard %q", f.gatewayOpts.Wildcard)
	}
	if in, _ := config.LoadInstall(dir); in.Certificates == nil || in.Certificates.TokenFile != tok {
		t.Fatalf("on: not saved: %+v", in.Certificates)
	}
	assertNoToken(t, dir, out, errOut)

	// A plain upgrade keeps it on, reading the token again.
	code, out, errOut = run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 0 || len(f.traefikDNS) != 2 || f.traefikDNS[1] == nil {
		t.Fatalf("again: exit %d stderr %q dns %+v", code, errOut, f.traefikDNS)
	}
	assertNoToken(t, dir, out, errOut)

	// none turns it off.
	code, _, errOut = run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir, "--dns-provider", "none")
	if code != 0 || len(f.traefikDNS) != 3 || f.traefikDNS[2] != nil || f.gatewayOpts.Wildcard != "" {
		t.Fatalf("off: exit %d stderr %q dns %+v wildcard %q", code, errOut, f.traefikDNS, f.gatewayOpts.Wildcard)
	}
	if in, _ := config.LoadInstall(dir); in.Certificates != nil {
		t.Fatalf("off: still saved: %+v", in.Certificates)
	}
}

// The saved token file is gone: upgrade stops before changing anything,
// and says how to fix it or turn wildcard certificates off.
func TestUpgradeWildcardTokenFileGone(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstallK3s(t, dir)
	in, err := config.LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	in.Certificates = &config.Certificates{DNSProvider: "digitalocean", TokenFile: "/nonexistent/dns-token"}
	if err := config.SaveInstall(dir, in); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "/nonexistent/dns-token") || !strings.Contains(errOut, "--dns-provider none") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if len(f.traefikDNS) != 0 || f.ensureCalls != 0 {
		t.Fatal("changed the cluster anyway")
	}
}

func TestUpgradeWildcardFlagsNeedNoToolName(t *testing.T) {
	installFakes(t)
	dir := t.TempDir()
	writeInstallK3s(t, dir)
	code, _, errOut := run(t, "upgrade", "gitea", "--config-dir", dir, "--dns-provider", "digitalocean", "--dns-token-file", writeTokenFile(t))
	if code != 2 || !strings.Contains(errOut, "without a tool name") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
}

// The agent's engine and the bundles get the zone from the saved settings.
func TestWildcardReachesEngineAndBundles(t *testing.T) {
	in := &config.Install{Domain: "example.com", Certificates: &config.Certificates{DNSProvider: "digitalocean", TokenFile: "/etc/hatchyard/dns-token"}}
	env := &installEnv{cfg: in}
	if got := env.target(nil).Wildcard; got != "example.com" {
		t.Fatalf("bundles target wildcard %q", got)
	}
	in.Certificates = nil
	if got := env.target(nil).Wildcard; got != "" {
		t.Fatalf("off: bundles target wildcard %q", got)
	}
}
