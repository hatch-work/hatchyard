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
)

func ipUpArgs(dir string, extra ...string) []string {
	return append([]string{"up", "--gateway-image", "ghcr.io/hatch-work/hatchyard:v9.9.9", "--config-dir", dir}, extra...)
}

func loadInstall(t *testing.T, dir string) *config.Install {
	t.Helper()
	in, err := config.LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

// IP mode, the default listen choice: ports on 127.0.0.1, no certificates,
// the loopback guard checked, and no email needed.
func TestUpIPModeLocal(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	code, out, errOut := run(t, ipUpArgs(dir, "--ip", "203.0.113.10")...)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if !f.called("checkLoopback") || f.called("applyTraefikACME") || !f.called("applyTraefikIPMode") {
		t.Fatalf("calls %v: want the loopback check and no certificate settings", f.calls)
	}
	o := f.gatewayOpts
	if o.IP != "203.0.113.10" || o.Listen != config.ListenLocal || o.Domain != "" {
		t.Fatalf("gateway opts %+v", o)
	}
	if f.waitedForURL != "http://127.0.0.1:8080" {
		t.Fatalf("waited for %q, want the gateway's local door", f.waitedForURL)
	}
	in := loadInstall(t, dir)
	if in.Mode != config.ModeIP || in.IP != "203.0.113.10" || in.Listen != config.ListenLocal || in.Domain != "" || in.Gateway.URL != "http://127.0.0.1:8080" {
		t.Fatalf("saved %+v", in)
	}
	for _, want := range []string{"ssh -L 8080:127.0.0.1:8080 -L 8081:127.0.0.1:8081 <you>@203.0.113.10", "not yet in IP mode", "export HATCHYARD_GATEWAY=http://127.0.0.1:8080"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "WARNING") || strings.Contains(out, "sslip") {
		t.Fatalf("stdout:\n%s", out)
	}
	assertNoKeyOnStderr(t, errOut)
}

// --domain with a bare IP address means --ip, and says so.
func TestUpDomainIPMeansIPMode(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	code, out, errOut := run(t, upArgs(dir, "--domain", "203.0.113.10")...)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if !strings.Contains(out, "203.0.113.10 is an IP address, so Hatchyard runs in IP mode, the same as --ip 203.0.113.10") {
		t.Fatalf("stdout:\n%s", out)
	}
	if f.gatewayOpts.IP != "203.0.113.10" || f.gatewayOpts.Domain != "" {
		t.Fatalf("gateway opts %+v", f.gatewayOpts)
	}
	if in := loadInstall(t, dir); !in.IPMode() || in.Email != "me@example.com" {
		t.Fatalf("saved %+v", in)
	}
}

// --listen public: the ports open on the IP itself, with a loud warning;
// the loopback guard does not matter then.
func TestUpIPModePublicWarns(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	code, out, errOut := run(t, ipUpArgs(dir, "--ip", "203.0.113.10", "--listen", "public")...)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if f.called("checkLoopback") || f.called("applyTraefikACME") || !f.called("applyTraefikIPMode") {
		t.Fatalf("calls %v", f.calls)
	}
	if f.waitedForURL != "http://203.0.113.10:8080" || f.gatewayOpts.Listen != config.ListenPublic {
		t.Fatalf("waited for %q, opts %+v", f.waitedForURL, f.gatewayOpts)
	}
	if !strings.Contains(out, "WARNING: Hatchyard listens on 203.0.113.10 without TLS") || !strings.Contains(out, "hatchyard upgrade --listen local") {
		t.Fatalf("no warning:\n%s", out)
	}
	if in := loadInstall(t, dir); !in.ListenPublicly() || in.Gateway.URL != "http://203.0.113.10:8080" {
		t.Fatalf("saved %+v", in)
	}
}

func TestUpIPModeIPv6(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	code, _, errOut := run(t, ipUpArgs(dir, "--ip", "2001:db8::10", "--listen", "public")...)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if f.waitedForURL != "http://[2001:db8::10]:8080" {
		t.Fatalf("waited for %q", f.waitedForURL)
	}
}

func TestUpIPModeRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"both":           {[]string{"--ip", "203.0.113.10", "--domain", "example.com", "--email", "me@example.com"}, "--domain or --ip, not both"},
		"ip twice":       {[]string{"--ip", "203.0.113.10", "--domain", "203.0.113.11"}, "--domain or --ip, not both"},
		"listen domain":  {[]string{"--domain", "example.com", "--email", "me@example.com", "--listen", "public"}, "--listen is only for a server with no domain"},
		"kubeconfig":     {[]string{"--ip", "203.0.113.10", "--kubeconfig", "/home/me/.kube/config"}, "Leave out --kubeconfig"},
		"every address":  {[]string{"--ip", "0.0.0.0"}, "every address"},
		"not an ip":      {[]string{"--ip", "example.com"}, "not an IP address"},
		"bad listen":     {[]string{"--ip", "203.0.113.10", "--listen", "all"}, "listen must be local"},
		"bad email":      {[]string{"--ip", "203.0.113.10", "--email", "nope"}, "nope"},
		"nothing at all": {nil, "hatchyard up --ip 203.0.113.10"},
	} {
		t.Run(name, func(t *testing.T) {
			f := installFakeUp(t)
			dir := t.TempDir()
			code, _, errOut := run(t, ipUpArgs(dir, tc.args...)...)
			if code != 2 || !strings.Contains(errOut, tc.want) {
				t.Fatalf("exit %d; stderr %q; want %q", code, errOut, tc.want)
			}
			if calls := f.clusterCalls(); len(calls) != 0 {
				t.Fatalf("the cluster was touched: %v", calls)
			}
		})
	}
}

// Without the kernel/kube-proxy guard, 127.0.0.1 is not private: up stops
// before the gateway is installed and says why.
func TestUpIPModeRefusesWithoutTheLoopbackGuard(t *testing.T) {
	f := installFakeUp(t)
	f.loopbackErr = cluster.ErrNoLoopbackGuard
	dir := t.TempDir()
	code, _, errOut := run(t, ipUpArgs(dir, "--ip", "203.0.113.10")...)
	if code != 1 || !strings.Contains(errOut, "block incoming localnet connections") || !strings.Contains(errOut, "The gateway is not installed yet") {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if f.called("ensureGateway") {
		t.Fatalf("the gateway was installed: %v", f.calls)
	}
	if _, err := config.LoadInstall(dir); !errors.Is(err, config.ErrNotInstalled) {
		t.Fatalf("an install was saved: %v", err)
	}
}

// Domain mode is unchanged: certificates, no loopback check, https.
func TestUpDomainModeUnchanged(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	code, out, errOut := run(t, upArgs(dir)...)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if !f.called("applyTraefikACME") || f.called("checkLoopback") || f.called("applyTraefikIPMode") {
		t.Fatalf("calls %v", f.calls)
	}
	if f.gatewayOpts.IP != "" || f.gatewayOpts.Listen != "" || f.waitedForURL != "https://yard.example.com" {
		t.Fatalf("opts %+v, waited for %q", f.gatewayOpts, f.waitedForURL)
	}
	in := loadInstall(t, dir)
	if in.Mode != "" || in.IPMode() {
		t.Fatalf("saved %+v", in)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "hatchyard.yaml"))
	if strings.Contains(string(raw), "mode:") || strings.Contains(out, "IP mode") {
		t.Fatalf("domain mode mentions IP mode: %s\n%s", raw, out)
	}
}

// writeIPInstall saves an IP mode install with the operator key.
func writeIPInstall(t *testing.T, dir, listen string) {
	t.Helper()
	bind := "127.0.0.1"
	if listen == config.ListenPublic {
		bind = "203.0.113.10"
	}
	if err := config.SaveInstall(dir, &config.Install{
		Mode: config.ModeIP, IP: "203.0.113.10", Listen: listen, Kubeconfig: cluster.K3sKubeconfig,
		Gateway: config.GatewayConf{URL: "http://" + bind + ":8080", Namespace: "hatchyard"},
		Bundles: map[string]config.Installed{},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "operator.key"), []byte(fakeOperatorKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestStatusIPModeWarnsWhenPublic(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeIPInstall(t, dir, config.ListenPublic)
	code, out, _ := run(t, "status", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stdout %q", code, out)
	}
	if !strings.HasPrefix(out, "WARNING: Hatchyard listens on 203.0.113.10 without TLS") {
		t.Fatalf("the warning is not first:\n%s", out)
	}
	if f.gw.url != "http://203.0.113.10:8080" || !strings.Contains(out, "Gateway: http://203.0.113.10:8080 healthy") || !strings.Contains(out, "not yet in IP mode") {
		t.Fatalf("gateway %q, stdout:\n%s", f.gw.url, out)
	}

	writeIPInstall(t, dir, config.ListenLocal)
	f.gw.healthErr = errors.New("connection refused")
	code, out, _ = run(t, "status", "--config-dir", dir)
	if code != 1 || strings.Contains(out, "WARNING") || !strings.Contains(out, "kubectl -n hatchyard-ports get pods") || strings.Contains(out, "yard.") {
		t.Fatalf("exit %d stdout:\n%s", code, out)
	}
}

func TestIPModeRefusesBuildingBlocksAndTheDemo(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeIPInstall(t, dir, config.ListenLocal)
	code, _, errOut := run(t, "add", "gitea", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "Adding a building block (gitea) is not yet in IP mode; it is coming next") {
		t.Fatalf("add: exit %d stderr %q", code, errOut)
	}
	code, _, errOut = run(t, "demo", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "not yet in IP mode") {
		t.Fatalf("demo: exit %d stderr %q", code, errOut)
	}
	if f.connected || len(f.ops.calls) != 0 {
		t.Fatal("the cluster was touched")
	}
	for _, s := range []string{errOut} {
		if strings.Contains(strings.ToLower(s), "bundle") {
			t.Fatalf("user text says bundle: %q", s)
		}
	}
}

func TestUpgradeIPModeKeepsAndChangesListen(t *testing.T) {
	f := installFakes(t)
	checked := 0
	installDeps.checkLoopback = func(ctx context.Context) error { checked++; return nil }
	dir := t.TempDir()
	writeIPInstall(t, dir, config.ListenLocal)

	code, out, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if f.gatewayOpts.IP != "203.0.113.10" || f.gatewayOpts.Listen != config.ListenLocal || f.gatewayOpts.Domain != "" {
		t.Fatalf("opts %+v", f.gatewayOpts)
	}
	if checked != 1 || len(f.traefikMail) != 0 || f.traefikIP != 1 || f.waitedFor != "http://127.0.0.1:8080" || strings.Contains(out, "WARNING") {
		t.Fatalf("checked %d, traefik %v, waited %q, out %q", checked, f.traefikMail, f.waitedFor, out)
	}

	code, out, errOut = run(t, "upgrade", "--listen", "public", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if f.gatewayOpts.Listen != config.ListenPublic || f.waitedFor != "http://203.0.113.10:8080" || checked != 1 || f.traefikIP != 2 {
		t.Fatalf("opts %+v waited %q checked %d", f.gatewayOpts, f.waitedFor, checked)
	}
	if !strings.Contains(out, "WARNING: Hatchyard listens on 203.0.113.10") {
		t.Fatalf("no warning: %q", out)
	}
	if in := loadInstall(t, dir); !in.ListenPublicly() || in.Gateway.URL != "http://203.0.113.10:8080" {
		t.Fatalf("saved %+v", in)
	}

	// Back to local: the loopback guard is checked first.
	installDeps.checkLoopback = func(ctx context.Context) error { return cluster.ErrNoLoopbackGuard }
	code, _, errOut = run(t, "upgrade", "--listen", "local", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "The gateway was not changed") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if in := loadInstall(t, dir); !in.ListenPublicly() {
		t.Fatalf("the listen choice changed though the upgrade stopped: %+v", in)
	}
}

func TestUpgradeListenRefusedInDomainMode(t *testing.T) {
	installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	code, _, errOut := run(t, "upgrade", "--listen", "public", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 2 || !strings.Contains(errOut, "only for a server in IP mode") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	code, _, errOut = run(t, "upgrade", "gitea", "--listen", "public", "--config-dir", dir)
	if code != 2 || !strings.Contains(errOut, "--listen is for the gateway") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
}

func TestPortsServeRefusesEveryAddress(t *testing.T) {
	for _, bind := range []string{"0.0.0.0", "::", "example.com"} {
		code, _, errOut := run(t, "ports", "serve", "--bind", bind, "--table", filepath.Join(t.TempDir(), "ports"))
		if code != 2 || !strings.Contains(errOut, "--bind") {
			t.Fatalf("%s: exit %d stderr %q", bind, code, errOut)
		}
	}
	if code, _, errOut := run(t, "ports"); code != 2 || !strings.Contains(errOut, "ports serve") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
}

func TestPortsServeRunsUntilStopped(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out, errOut strings.Builder
	code := runPortsServe(ctx, []string{"--bind", "127.0.0.1", "--table", filepath.Join(t.TempDir(), "ports"), "--poll", "100ms"}, IO{Stdout: &out, Stderr: &errOut})
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut.String())
	}
}
