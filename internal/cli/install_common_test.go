package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

// fakeOps stands in for the bundle installer.
type fakeOps struct {
	calls     []string
	target    bundles.Target
	installed []string
	purge     bool
	addErr    error
	removeErr error
	health    map[string]error
	in        *bundles.Installer
	// targets is the Target of every Add, in order.
	targets []bundles.Target
	// addErrs, when set for a name, is what Add returns for it.
	addErrs map[string]error
	// restartErrs, when set for a name, is what Restart returns for it.
	restartErrs map[string]error
	// rendered, when set for a name, is the RenderHash it returns.
	rendered  map[string]string
	renderErr error
	// healthChecks is each Health as "<name> after <the last call>".
	healthChecks []string
	// mu guards what Health touches: status asks every bundle's health at
	// once.
	mu sync.Mutex
}

func (f *fakeOps) Add(ctx context.Context, name string, t bundles.Target, installed []string) error {
	f.calls = append(f.calls, "add "+name)
	f.target, f.installed = t, append([]string(nil), installed...)
	f.targets = append(f.targets, t)
	if f.in != nil && f.in.Log != nil {
		f.in.Log("[1/7]", "create the namespace "+name)
	}
	if err, ok := f.addErrs[name]; ok {
		return err
	}
	return f.addErr
}

func (f *fakeOps) Remove(ctx context.Context, name string, purge bool, installed []string) error {
	f.calls = append(f.calls, "remove "+name)
	f.purge, f.installed = purge, append([]string(nil), installed...)
	return f.removeErr
}

// RenderHash is "render-" plus the --set values, so a changed --set changes
// it; rendered, when set for a name, is what it returns instead.
func (f *fakeOps) RenderHash(ctx context.Context, name string, t bundles.Target) (string, error) {
	if f.renderErr != nil {
		return "", f.renderErr
	}
	if h, ok := f.rendered[name]; ok {
		return h, nil
	}
	return fakeRender(t), nil
}

func fakeRender(t bundles.Target) string { return fmt.Sprintf("render-%v", t.Set) }

func (f *fakeOps) Restart(ctx context.Context, name string) error {
	f.calls = append(f.calls, "restart "+name)
	return f.restartErrs[name]
}

func (f *fakeOps) Health(ctx context.Context, name string, t bundles.Target) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	last := ""
	if len(f.calls) > 0 {
		last = f.calls[len(f.calls)-1]
	}
	f.healthChecks = append(f.healthChecks, name+" after "+last)
	return f.health[name]
}

// fakeGW stands in for the gateway's operator API.
type fakeGW struct {
	bundles.Gateway // unused by the verbs; nil
	url, key        string
	healthErr       error
	calls           []gateway.Call
	callsErr        error
	filter          gateway.CallFilter
	// registered names the bundles whose tools the gateway has; installFakes
	// starts with every bundle in the catalog.
	registered []string
	listErr    error
}

func (g *fakeGW) Health(ctx context.Context) error { return g.healthErr }

func (g *fakeGW) ListBundles(ctx context.Context) ([]gateway.Bundle, error) {
	out := make([]gateway.Bundle, 0, len(g.registered))
	for _, n := range g.registered {
		out = append(out, gateway.Bundle{Name: n})
	}
	return out, g.listErr
}

func (g *fakeGW) Calls(ctx context.Context, f gateway.CallFilter) ([]gateway.Call, error) {
	g.filter = f
	return g.calls, g.callsErr
}

// fakeInstall replaces installDeps with fakes.
type fakeInstall struct {
	agentRotations []bool
	agentInactive  bool
	ops            *fakeOps
	gw             *fakeGW
	connected      bool
	ensureCalls    int
	gatewayOpts    cluster.GatewayOpts
	ensureKey      string
	created        bool
	ensureErr      error
	waitedFor      string
	terminal       bool
	stdin          string
	// order records the cluster steps of upgrade in the order they ran.
	order       []string
	traefikMail []string
	// privateNet records each private network step's turnOn.
	privateNet    []bool
	privateNetErr error
	// traefikDNS is the DNS-01 setting of each Traefik apply (nil: off).
	traefikDNS []*cluster.DNSChallenge
	// guards is the cookie guard of each cookie-filter step (nil: off).
	guards   []*cluster.CookieGuard
	guardErr error
	// inForce is the cookie zone the fake cluster runs: set by a cookie
	// filter step that goes well, kept by one that fails (the rollback).
	inForce    string
	inForceErr error
	// traefikIP counts IP-mode Traefik applies.
	traefikIP  int
	traefikErr error
	// fenced lists the domains FenceArgoDefault ran for; fenceErr is its answer.
	fenced   []string
	fenceErr error
	demoFor  []string
	demoErr  error
}

func installFakes(t *testing.T) *fakeInstall {
	t.Helper()
	t.Setenv("HATCHYARD_KEY", "")
	f := &fakeInstall{ops: &fakeOps{health: map[string]error{}}, gw: &fakeGW{registered: []string{"argocd", "gitea", "jenkins"}}}
	saved := installDeps
	t.Cleanup(func() { installDeps = saved })
	installDeps.connect = func(kubeconfig string) (*cluster.Kube, string, error) {
		f.connected = true
		return nil, kubeconfig, nil
	}
	installDeps.newHelm = func(kubeconfig string) (bundles.Helm, error) { return nil, nil }
	installDeps.newGateway = func(url, key string) gatewayAPI {
		f.gw.url, f.gw.key = url, key
		return f.gw
	}
	installDeps.newInstaller = func(in *bundles.Installer) bundleOps {
		f.ops.in = in
		return f.ops
	}
	installDeps.ensureGateway = func(ctx context.Context, k *cluster.Kube, o cluster.GatewayOpts) (string, bool, error) {
		f.ensureCalls++
		f.order = append(f.order, "ensureGateway")
		f.gatewayOpts = o
		return f.ensureKey, f.created, f.ensureErr
	}
	installDeps.gatewaySentryDSN = func(ctx context.Context, k *cluster.Kube) (string, error) { return "", nil }
	installDeps.applyTraefikACME = func(ctx context.Context, k *cluster.Kube, email string, dns *cluster.DNSChallenge, log func(string)) error {
		f.order = append(f.order, "traefik")
		f.traefikMail = append(f.traefikMail, email)
		f.traefikDNS = append(f.traefikDNS, dns)
		return f.traefikErr
	}
	installDeps.ensurePrivateNetwork = func(ctx context.Context, k *cluster.Kube, o cluster.PrivateNetworkOpts, turnOn bool, log func(string)) error {
		f.privateNet = append(f.privateNet, turnOn)
		return f.privateNetErr
	}
	installDeps.applyCookieGuard = func(ctx context.Context, k *cluster.Kube, email string, dns *cluster.DNSChallenge, guard *cluster.CookieGuard, routes func(context.Context) error, log func(string)) error {
		f.order = append(f.order, "cookieGuard")
		f.guards = append(f.guards, guard)
		if f.guardErr == nil {
			f.inForce = ""
			if guard != nil {
				f.inForce = guard.Zone
			}
		}
		return f.guardErr
	}
	installDeps.cookieZoneInForce = func(ctx context.Context, k *cluster.Kube) (string, error) {
		return f.inForce, f.inForceErr
	}
	installDeps.applyTraefikIPMode = func(ctx context.Context, k *cluster.Kube, log func(string)) error {
		f.order = append(f.order, "traefikIP")
		f.traefikIP++
		return f.traefikErr
	}
	installDeps.waitHealthy = func(ctx context.Context, url string, timeout time.Duration) error {
		f.waitedFor = url
		return nil
	}
	savedUp := upDeps
	t.Cleanup(func() { upDeps = savedUp })
	upDeps.ensureAgentKey = func(ctx context.Context, k *cluster.Kube, haveKey, rotate bool) (string, error) {
		f.agentRotations = append(f.agentRotations, rotate)
		if rotate {
			return "hy_agentkeyrotated", nil
		}
		if haveKey {
			return "", nil
		}
		return "hy_agentkeyfortests", nil
	}
	upDeps.agentKeyActive = func(ctx context.Context, url, opKey, hash string) (bool, error) {
		return !f.agentInactive, nil
	}
	installDeps.fenceArgo = func(ctx context.Context, k *cluster.Kube, domain string, log func(string)) error {
		f.order = append(f.order, "fenceArgo")
		f.fenced = append(f.fenced, domain)
		log("fenced")
		return f.fenceErr
	}
	installDeps.setUpDemo = func(ctx context.Context, k *cluster.Kube, domain string) error {
		f.demoFor = append(f.demoFor, domain)
		return f.demoErr
	}
	installDeps.isTerminal = func() bool { return f.terminal }
	installDeps.stdin = func() io.Reader { return strings.NewReader(f.stdin) }
	return f
}

// writeInstall makes dir look like a finished hatchyard up, with the given
// bundles recorded.
func writeInstall(t *testing.T, dir string, installed map[string]config.Installed) {
	t.Helper()
	writeInstallClass(t, dir, "", installed)
}

// writeInstallClass is writeInstall with the ingress class up saved; ""
// is a config from before the class was saved.
func writeInstallClass(t *testing.T, dir, class string, installed map[string]config.Installed) {
	t.Helper()
	if installed == nil {
		installed = map[string]config.Installed{}
	}
	if err := config.SaveInstall(dir, &config.Install{
		Domain: "example.com", Email: "me@example.com", Kubeconfig: "/home/me/.kube/config", IngressClass: class,
		Gateway: config.GatewayConf{URL: "https://yard.example.com", Namespace: "hatchyard"},
		Bundles: installed,
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "operator.key"), []byte(fakeOperatorKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func loadBundles(t *testing.T, dir string) map[string]config.Installed {
	t.Helper()
	in, err := config.LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	return in.Bundles
}

func assertNoKey(t *testing.T, outs ...string) {
	t.Helper()
	for _, s := range outs {
		if strings.Contains(s, fakeOperatorKey) {
			t.Fatalf("the operator key was printed: %q", s)
		}
	}
}

func TestFileLockBusy(t *testing.T) {
	dir := t.TempDir()
	lock := fileLock(dir)
	unlock, err := lock(bundles.InstallLock)
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	path := filepath.Join(dir, "hatchyard.lock")
	b, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(b), "pid") {
		t.Fatalf("lock file %q, %v", b, err)
	}
	_, err = lock(bundles.InstallLock)
	if !errors.Is(err, bundles.ErrLocked) {
		t.Fatalf("second lock: %v, want ErrLocked", err)
	}
	for _, want := range []string{"another hatchyard command is already running", fmt.Sprintf("It is pid %d, started ", os.Getpid()), "If no other hatchyard command is running, delete " + path + " and try again."} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("busy message %q lacks %q", err, want)
		}
	}
	unlock()
	if fileExists(path) {
		t.Fatal("unlock left the lock file")
	}
	unlock2, err := lock(bundles.InstallLock)
	if err != nil {
		t.Fatalf("lock after unlock: %v", err)
	}
	unlock2()
}

func TestAddWhileLockedSaysWhatToDo(t *testing.T) {
	installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	// The real installer, so its own busy message comes through.
	installDeps.newInstaller = func(in *bundles.Installer) bundleOps { return in }
	// A live holder: this test takes the lock and keeps it.
	unlock, err := fileLock(dir)(bundles.InstallLock)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	code, _, errOut := run(t, "add", "gitea", "--config-dir", dir)
	if code != 1 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	for _, want := range []string{"another hatchyard command is already running", fmt.Sprintf("It is pid %d, started ", os.Getpid()), "delete " + filepath.Join(dir, "hatchyard.lock")} {
		if !strings.Contains(errOut, want) {
			t.Fatalf("stderr %q lacks %q", errOut, want)
		}
	}
}

func TestNoKeyMessage(t *testing.T) {
	for _, verb := range [][]string{{"add", "gitea"}, {"remove", "gitea"}, {"status"}, {"upgrade", "gitea"}} {
		t.Run(verb[0], func(t *testing.T) {
			f := installFakes(t)
			dir := t.TempDir()
			writeInstall(t, dir, map[string]config.Installed{"gitea": {Version: "1.22.6", Revision: 1}})
			os.Remove(filepath.Join(dir, "operator.key"))
			code, _, errOut := run(t, append(verb, "--config-dir", dir)...)
			if code != 1 {
				t.Fatalf("exit %d, stderr %q", code, errOut)
			}
			want := "No operator key found. Set HATCHYARD_KEY or run this as the user who ran hatchyard up."
			if !strings.Contains(errOut, want) {
				t.Fatalf("stderr %q lacks %q", errOut, want)
			}
			if len(f.ops.calls) != 0 {
				t.Fatalf("the installer ran: %v", f.ops.calls)
			}
		})
	}
}

func TestKeyFromEnvironmentWins(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	os.Remove(filepath.Join(dir, "operator.key"))
	t.Setenv("HATCHYARD_KEY", "hy_fromenv")
	code, _, errOut := run(t, "add", "gitea", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if f.gw.key != "hy_fromenv" || f.gw.url != "https://yard.example.com" {
		t.Fatalf("client made with %q at %q", f.gw.key, f.gw.url)
	}
}

func TestNotInstalledMessage(t *testing.T) {
	for _, verb := range [][]string{{"add", "gitea"}, {"remove", "gitea"}, {"status"}, {"upgrade"}} {
		t.Run(verb[0], func(t *testing.T) {
			installFakes(t)
			dir := t.TempDir()
			code, _, errOut := run(t, append(verb, "--config-dir", dir)...)
			if code != 1 || !strings.Contains(errOut, config.ErrNotInstalled.Error()) {
				t.Fatalf("exit %d, stderr %q", code, errOut)
			}
		})
	}
}

func sortedKeys(m map[string]config.Installed) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestParseInterspersedStopsAtDoubleDash(t *testing.T) {
	fs := newFlagSet("x", IO{Stdout: io.Discard, Stderr: io.Discard})
	yes := fs.Bool("yes", false, "")
	pos, err := parseInterspersed(fs, []string{"a", "--yes", "--", "-b", "--yes"})
	if err != nil || !*yes || strings.Join(pos, ",") != "a,-b,--yes" {
		t.Fatalf("pos %q yes %v err %v", pos, *yes, err)
	}
}

func TestDefaultGatewayImage(t *testing.T) {
	saved := Version
	t.Cleanup(func() { Version = saved })
	Version = "v1.2.3"
	if img, err := defaultGatewayImage(""); err != nil || img != "ghcr.io/hatch-work/hatchyard:v1.2.3" {
		t.Fatalf("%q %v", img, err)
	}
	if img, err := defaultGatewayImage("my/img:1"); err != nil || img != "my/img:1" {
		t.Fatalf("%q %v", img, err)
	}
	Version = "dev"
	if _, err := defaultGatewayImage(""); err == nil || !strings.Contains(err.Error(), "--gateway-image") {
		t.Fatalf("dev build: %v", err)
	}
}

func TestDefaultGatewayImageUsesPinnedDigest(t *testing.T) {
	savedV, savedG := Version, GatewayImage
	t.Cleanup(func() { Version, GatewayImage = savedV, savedG })
	Version = "v1.2.3"
	GatewayImage = "ghcr.io/hatch-work/hatchyard@sha256:" + strings.Repeat("ab", 32)
	if img, err := defaultGatewayImage(""); err != nil || img != GatewayImage {
		t.Fatalf("%q %v", img, err)
	}
}

func TestDefaultGatewayImageFlagWins(t *testing.T) {
	savedV, savedG := Version, GatewayImage
	t.Cleanup(func() { Version, GatewayImage = savedV, savedG })
	Version = "v1.2.3"
	GatewayImage = "ghcr.io/hatch-work/hatchyard@sha256:" + strings.Repeat("ab", 32)
	if img, err := defaultGatewayImage("my/img:1"); err != nil || img != "my/img:1" {
		t.Fatalf("%q %v", img, err)
	}
}

func TestIngressClassFlagIsGone(t *testing.T) {
	for _, verb := range [][]string{{"add", "gitea"}, {"status"}, {"upgrade"}} {
		f := installFakes(t)
		dir := t.TempDir()
		writeInstallClass(t, dir, "nginx", nil)
		code, _, errOut := run(t, append(verb, "--ingress-class", "traefik", "--config-dir", dir)...)
		if code != 2 || f.ensureCalls != 0 || len(f.ops.calls) != 0 {
			t.Fatalf("%v: exit %d stderr %q", verb, code, errOut)
		}
	}
}
