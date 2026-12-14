package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
)

const fakeOperatorKey = "hy_FAKEKEYfakekeyFAKEKEYfakekey0123456789abc"

// fakeUpCluster replaces upDeps with fakes and records what was called.
type fakeUpCluster struct {
	calls []string

	k3sPath      string
	connectPath  string
	connectErr   error
	traefikErr   error
	exists       bool
	key          string
	created      bool
	gatewayErr   error
	healthErr    error
	gatewayOpts  cluster.GatewayOpts
	connectedTo  string
	waitedForURL string
	k3sErr       error
	existsErr    error
	hash         string // the bootstrap Secret's hash; "" when absent
	goos         string
	// installIDURL and installIDKey are what GET /api/install was asked with.
	installIDURL, installIDKey string
	installIDErr               error
	// agentRotations records the rotate argument of each agent key call;
	// agentInactive makes the gateway say the saved agent key is not live.
	agentRotations []bool
	agentInactive  bool
	// loopbackErr is what the 127.0.0.1 guard check says (IP mode).
	loopbackErr error
	// dns is the DNS-01 setting Traefik was given (nil: off).
	dns *cluster.DNSChallenge
	// guard is the cookie guard of the cookie-filter step (nil: off).
	guard *cluster.CookieGuard
	// privateNet records each private network step's turnOn.
	privateNet []bool
	guardErr   error
}

func (f *fakeUpCluster) called(name string) bool {
	for _, c := range f.calls {
		if c == name {
			return true
		}
	}
	return false
}

func (f *fakeUpCluster) clusterCalls() []string {
	var out []string
	for _, c := range f.calls {
		if c != "euid" {
			out = append(out, c)
		}
	}
	return out
}

func installFakeUp(t *testing.T) *fakeUpCluster {
	t.Helper()
	f := &fakeUpCluster{
		k3sPath:     "/etc/rancher/k3s/k3s.yaml",
		connectPath: "/home/me/.kube/config",
		key:         fakeOperatorKey,
		created:     true,
		hash:        sha256Hex(fakeOperatorKey),
		goos:        "linux",
	}
	saved := upDeps
	t.Cleanup(func() { upDeps = saved })
	upDeps.host = goodHost().info()
	upDeps.ensureK3s = func(ctx context.Context, log func(string)) (string, error) {
		f.calls = append(f.calls, "ensureK3s")
		if f.k3sErr != nil {
			return "", f.k3sErr
		}
		log("k3s is running")
		return f.k3sPath, nil
	}
	upDeps.connect = func(kubeconfig string) (*cluster.Kube, string, error) {
		f.calls = append(f.calls, "connect")
		f.connectedTo = kubeconfig
		if kubeconfig != "" {
			return nil, kubeconfig, f.connectErr
		}
		return nil, f.connectPath, f.connectErr
	}
	upDeps.applyTraefikACME = func(ctx context.Context, k *cluster.Kube, email string, dns *cluster.DNSChallenge, log func(string)) error {
		f.calls = append(f.calls, "applyTraefikACME")
		f.dns = dns
		return f.traefikErr
	}
	upDeps.ensurePrivateNetwork = func(ctx context.Context, k *cluster.Kube, o cluster.PrivateNetworkOpts, turnOn bool, log func(string)) error {
		f.privateNet = append(f.privateNet, turnOn)
		return nil
	}
	upDeps.applyCookieGuard = func(ctx context.Context, k *cluster.Kube, email string, dns *cluster.DNSChallenge, guard *cluster.CookieGuard, routes func(context.Context) error, log func(string)) error {
		f.calls = append(f.calls, "applyCookieGuard")
		f.guard = guard
		return f.guardErr
	}
	upDeps.applyTraefikIPMode = func(ctx context.Context, k *cluster.Kube, log func(string)) error {
		f.calls = append(f.calls, "applyTraefikIPMode")
		return f.traefikErr
	}
	upDeps.checkLoopback = func(ctx context.Context) error {
		f.calls = append(f.calls, "checkLoopback")
		return f.loopbackErr
	}
	upDeps.gatewayExists = func(ctx context.Context, k *cluster.Kube) (bool, error) {
		f.calls = append(f.calls, "gatewayExists")
		return f.exists, f.existsErr
	}
	upDeps.bootstrapHash = func(ctx context.Context, k *cluster.Kube) (string, error) {
		f.calls = append(f.calls, "bootstrapHash")
		return f.hash, nil
	}
	upDeps.goos = func() string { return f.goos }
	upDeps.ensureGateway = func(ctx context.Context, k *cluster.Kube, o cluster.GatewayOpts) (string, bool, error) {
		f.calls = append(f.calls, "ensureGateway")
		f.gatewayOpts = o
		return f.key, f.created, f.gatewayErr
	}
	upDeps.waitHealthy = func(ctx context.Context, url string, timeout time.Duration) error {
		f.calls = append(f.calls, "waitHealthy")
		f.waitedForURL = url
		return f.healthErr
	}
	upDeps.euid = func() int {
		f.calls = append(f.calls, "euid")
		return 0
	}
	upDeps.installID = func(ctx context.Context, url, key string) (string, error) {
		f.installIDURL, f.installIDKey = url, key
		if f.installIDErr != nil {
			return "", f.installIDErr
		}
		return "inst-from-up", nil
	}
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
	return f
}

func upArgs(dir string, extra ...string) []string {
	return append([]string{"up", "--domain", "example.com", "--email", "me@example.com",
		"--gateway-image", "ghcr.io/hatch-work/hatchyard:v9.9.9", "--config-dir", dir}, extra...)
}

func assertNoKeyOnStderr(t *testing.T, errOut string) {
	t.Helper()
	if strings.Contains(errOut, fakeOperatorKey) {
		t.Fatalf("the operator key appeared on stderr: %q", errOut)
	}
}

func readKeyFile(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "operator.key"))
	if err != nil {
		t.Fatalf("operator.key: %v", err)
	}
	return strings.TrimSpace(string(b))
}

func TestUpRejectsBadDomain(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	code, out, errOut := run(t, "up", "--domain", "not a domain", "--email", "me@example.com",
		"--gateway-image", "img:1", "--config-dir", dir)
	if code != 2 {
		t.Fatalf("exit %d, want 2; stderr %q", code, errOut)
	}
	if !strings.Contains(errOut, "not a domain") {
		t.Fatalf("stderr does not name the bad domain: %q", errOut)
	}
	if calls := f.clusterCalls(); len(calls) != 0 {
		t.Fatalf("cluster was touched: %v", calls)
	}
	if out != "" {
		t.Fatalf("stdout = %q", out)
	}
	assertNoKeyOnStderr(t, errOut)
}

func TestUpRejectsBadEmailAndMissingFlags(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	code, _, errOut := run(t, "up", "--domain", "example.com", "--email", "nope", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 2 || !strings.Contains(errOut, "nope") {
		t.Fatalf("bad email: exit %d stderr %q", code, errOut)
	}
	code, _, errOut = run(t, "up", "--config-dir", dir)
	if code != 2 || !strings.Contains(errOut, "--domain") || !strings.Contains(errOut, "--email") {
		t.Fatalf("missing flags: exit %d stderr %q", code, errOut)
	}
	if calls := f.clusterCalls(); len(calls) != 0 {
		t.Fatalf("cluster was touched: %v", calls)
	}
}

func TestUpAlreadyInstalledPointsToUpgrade(t *testing.T) {
	installFakeUp(t)
	dir := t.TempDir()
	if err := config.SaveInstall(dir, &config.Install{Domain: "example.com"}); err != nil {
		t.Fatal(err)
	}
	code, out, _ := run(t, upArgs(dir)...)
	want := "To bring in a newer version's settings, run: hatchyard upgrade"
	if code != 0 || !strings.Contains(out, want) {
		t.Fatalf("exit %d, stdout = %q, want %q", code, out, want)
	}
}

func TestUpAlreadyInstalled(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	if err := config.SaveInstall(dir, &config.Install{Domain: "example.com"}); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := run(t, upArgs(dir)...)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	want := "Hatchyard is already installed for example.com. Building blocks are installed when a setup that needs them is deployed; to add one yourself, run: hatchyard add gitea"
	if !strings.Contains(out, want) {
		t.Fatalf("stdout = %q, want %q", out, want)
	}
	if calls := f.clusterCalls(); len(calls) != 0 {
		t.Fatalf("cluster was touched: %v", calls)
	}
	assertNoKeyOnStderr(t, errOut)
}

func TestUpLogsGatewayImage(t *testing.T) {
	installFakeUp(t)
	code, _, errOut := run(t, upArgs(t.TempDir())...)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if !strings.Contains(errOut, "Gateway image: ghcr.io/hatch-work/hatchyard:v9.9.9\n") {
		t.Fatalf("stderr does not name the gateway image: %q", errOut)
	}
}

func TestUpPrintsKeyOnce(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	code, out, errOut := run(t, upArgs(dir)...)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if n := strings.Count(out, fakeOperatorKey); n != 1 {
		t.Fatalf("key appears %d times on stdout, want 1: %q", n, out)
	}
	assertNoKeyOnStderr(t, errOut)
	if got := readKeyFile(t, dir); got != fakeOperatorKey {
		t.Fatalf("operator.key holds %q", got)
	}
	if fi, err := os.Stat(filepath.Join(dir, "operator.key")); err != nil {
		t.Fatal(err)
	} else if isUnixPerm() && fi.Mode().Perm() != 0o600 {
		t.Fatalf("operator.key mode %v, want 0600", fi.Mode().Perm())
	}
	keyPath := filepath.Join(dir, "operator.key")
	for _, want := range []string{
		"https://yard.example.com",
		"This key is shown once. It is also saved, readable only by root, at " + keyPath + ".",
		"export HATCHYARD_OPERATOR_KEY_FILE=" + keyPath,
		"export HATCHYARD_GATEWAY=https://yard.example.com",
		"No building blocks are installed: a setup that needs them installs them when it is deployed. To add one yourself, run: hatchyard add gitea",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout lacks %q:\n%s", want, out)
		}
	}
	in, err := config.LoadInstall(dir)
	if err != nil {
		t.Fatalf("install config not saved: %v", err)
	}
	if in.Domain != "example.com" || in.Email != "me@example.com" || in.Kubeconfig != "/etc/rancher/k3s/k3s.yaml" ||
		in.Gateway.URL != "https://yard.example.com" || in.Gateway.Namespace != "hatchyard" || len(in.Bundles) != 0 {
		t.Fatalf("install config = %+v", in)
	}
	pol, err := config.LoadPolicy(filepath.Join(dir, "policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(pol.Scans.Notify) != 1 || pol.Scans.Notify[0] != "me@example.com" {
		t.Fatalf("policy = %+v", pol)
	}
	o := f.gatewayOpts
	if o.Domain != "example.com" || o.Image != "ghcr.io/hatch-work/hatchyard:v9.9.9" || o.IngressClass != "traefik" ||
		!strings.Contains(string(o.Policy), "me@example.com") {
		t.Fatalf("gateway opts = %+v", o)
	}
	if f.waitedForURL != "https://yard.example.com" {
		t.Fatalf("waited for %q", f.waitedForURL)
	}
	// The config is saved before the long wait, so a rerun says "already installed".
	order := strings.Join(f.clusterCalls(), ",")
	if order != "ensureK3s,connect,gatewayExists,applyTraefikACME,ensureGateway,waitHealthy" {
		t.Fatalf("calls = %s", order)
	}
}

func TestUpConfigDirFromEnvironment(t *testing.T) {
	// Without --config-dir, HATCHYARD_CONFIG_DIR (config.Dir) is used.
	installFakeUp(t)
	dir := t.TempDir()
	t.Setenv("HATCHYARD_CONFIG_DIR", dir)
	code, out, errOut := run(t, "up", "--domain", "example.com", "--email", "me@example.com", "--gateway-image", "img:1")
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if strings.Count(out, fakeOperatorKey) != 1 {
		t.Fatalf("stdout = %q", out)
	}
	if got := readKeyFile(t, dir); got != fakeOperatorKey {
		t.Fatalf("operator.key holds %q", got)
	}
}

func TestUpExistingClusterSkipsK3s(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	code, out, errOut := run(t, upArgs(dir, "--kubeconfig", "/srv/kube.yaml", "--ingress-class", "nginx")...)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if f.called("ensureK3s") {
		t.Fatal("k3s was installed although --kubeconfig was given")
	}
	if f.connectedTo != "/srv/kube.yaml" {
		t.Fatalf("connected to %q", f.connectedTo)
	}
	if f.gatewayOpts.IngressClass != "nginx" {
		t.Fatalf("ingress class %q", f.gatewayOpts.IngressClass)
	}
	in, err := config.LoadInstall(dir)
	if err != nil || in.Kubeconfig != "/srv/kube.yaml" || in.IngressClass != "nginx" {
		t.Fatalf("config %+v err %v", in, err)
	}
	if strings.Count(out, fakeOperatorKey) != 1 {
		t.Fatalf("stdout = %q", out)
	}
	assertNoKeyOnStderr(t, errOut)
}

func TestUpOnK3sAppliesTraefik(t *testing.T) {
	f := installFakeUp(t)
	code, _, errOut := run(t, upArgs(t.TempDir())...)
	if code != 0 || !f.called("ensureK3s") || !f.called("applyTraefikACME") {
		t.Fatalf("exit %d calls %v stderr %q", code, f.calls, errOut)
	}
	if f.connectedTo != "/etc/rancher/k3s/k3s.yaml" {
		t.Fatalf("connected to %q", f.connectedTo)
	}
	assertNoKeyOnStderr(t, errOut)
}

func TestUpExistingClusterSkipsTraefik(t *testing.T) {
	f := installFakeUp(t)
	code, _, errOut := run(t, upArgs(t.TempDir(), "--kubeconfig", "/srv/kube.yaml")...)
	if code != 0 || f.called("applyTraefikACME") {
		t.Fatalf("exit %d calls %v stderr %q", code, f.calls, errOut)
	}
	assertNoKeyOnStderr(t, errOut)
}

func TestUpTraefikFailureStopsBeforeGateway(t *testing.T) {
	f := installFakeUp(t)
	f.traefikErr = errors.New("could not apply HelmChartConfig/traefik")
	dir := t.TempDir()
	code, out, errOut := run(t, upArgs(dir)...)
	if code != 1 || f.called("ensureGateway") {
		t.Fatalf("exit %d calls %v", code, f.calls)
	}
	if !strings.Contains(errOut, "HelmChartConfig/traefik") || !strings.Contains(errOut, "hatchyard up") {
		t.Fatalf("stderr = %q", errOut)
	}
	if strings.Contains(out, fakeOperatorKey) {
		t.Fatal("key printed")
	}
}

func TestUpKeyPrintedEvenWhenApplyFails(t *testing.T) {
	f := installFakeUp(t)
	f.gatewayErr = errors.New("could not apply Deployment/hatchyard-gateway: forbidden")
	dir := t.TempDir()
	code, out, errOut := run(t, upArgs(dir)...)
	if code != 1 {
		t.Fatalf("exit %d", code)
	}
	if strings.Count(out, fakeOperatorKey) != 1 {
		t.Fatalf("key should be printed once on stdout: %q", out)
	}
	assertNoKeyOnStderr(t, errOut)
	if got := readKeyFile(t, dir); got != fakeOperatorKey {
		t.Fatalf("operator.key holds %q", got)
	}
	if !strings.Contains(errOut, "forbidden") || !strings.Contains(errOut, "hatchyard up") {
		t.Fatalf("stderr = %q", errOut)
	}
	if _, err := config.LoadInstall(dir); !errors.Is(err, config.ErrNotInstalled) {
		t.Fatalf("install config saved after a failed apply: %v", err)
	}
	if f.called("waitHealthy") {
		t.Fatal("waited although the apply failed")
	}

	// The rerun finishes with the saved key and does not print a key.
	f.gatewayErr = nil
	f.key, f.created = "", false
	code, out, errOut = run(t, upArgs(dir)...)
	if code != 0 {
		t.Fatalf("rerun exit %d; stderr %q", code, errOut)
	}
	if strings.Contains(out, "hy_") || !strings.Contains(out, filepath.Join(dir, "operator.key")) {
		t.Fatalf("rerun stdout = %q", out)
	}
	if got := readKeyFile(t, dir); got != fakeOperatorKey {
		t.Fatalf("operator.key changed to %q", got)
	}
	if _, err := config.LoadInstall(dir); err != nil {
		t.Fatalf("rerun did not save the config: %v", err)
	}
}

func TestUpExistingGatewayWithoutConfig(t *testing.T) {
	for _, created := range []bool{true, false} {
		f := installFakeUp(t)
		f.exists = true
		f.created = created
		if !created {
			f.key = ""
		}
		dir := t.TempDir()
		code, out, errOut := run(t, upArgs(dir)...)
		if code != 1 {
			t.Fatalf("created=%v: exit %d", created, code)
		}
		want := "This cluster already runs a Hatchyard gateway, but this machine has no record of it. The operator key cannot be recovered; on a machine that has one, create another with: hatchyard keys create --name operator2 --grant operator"
		if !strings.Contains(errOut, want) {
			t.Fatalf("created=%v: stderr = %q", created, errOut)
		}
		if strings.Contains(out, fakeOperatorKey) {
			t.Fatalf("created=%v: a key that will not work was printed: %q", created, out)
		}
		assertNoKeyOnStderr(t, errOut)
		for _, name := range []string{"operator.key", "hatchyard.yaml", "policy.yaml"} {
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
				t.Fatalf("created=%v: %s was written", created, name)
			}
		}
		// A gateway this machine cannot manage is never reconfigured.
		if f.called("ensureGateway") {
			t.Fatalf("created=%v: the existing gateway was reconfigured", created)
		}
	}
}

func TestUpRefusesOverwriteOperatorKey(t *testing.T) {
	f := installFakeUp(t)
	f.hash = "" // a fresh cluster: no bootstrap Secret yet
	f.gatewayErr = errors.New("could not apply Ingress/hatchyard: denied")
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "operator.key")
	if err := os.WriteFile(keyPath, []byte("hy_old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := run(t, upArgs(dir)...)
	if code != 1 {
		t.Fatalf("exit %d", code)
	}
	if got := readKeyFile(t, dir); got != "hy_old" {
		t.Fatalf("operator.key was overwritten: %q", got)
	}
	// The new key is the only one the gateway accepts, so it is shown once
	// rather than lost.
	if strings.Count(out, fakeOperatorKey) != 1 {
		t.Fatalf("stdout = %q", out)
	}
	assertNoKeyOnStderr(t, errOut)
	if !strings.Contains(errOut, keyPath) {
		t.Fatalf("stderr does not name the file: %q", errOut)
	}
	if !strings.Contains(errOut, "Ingress/hatchyard: denied") {
		t.Fatalf("stderr does not report the apply error: %q", errOut)
	}
	if _, err := config.LoadInstall(dir); !errors.Is(err, config.ErrNotInstalled) {
		t.Fatalf("config saved: %v", err)
	}
}

func TestUpDevVersionNeedsImage(t *testing.T) {
	f := installFakeUp(t)
	saved := Version
	t.Cleanup(func() { Version = saved })
	Version = "dev"
	code, _, errOut := run(t, "up", "--domain", "example.com", "--email", "me@example.com", "--config-dir", t.TempDir())
	if code != 2 || !strings.Contains(errOut, "--gateway-image") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if calls := f.clusterCalls(); len(calls) != 0 {
		t.Fatalf("cluster was touched: %v", calls)
	}

	Version = "v1.2.3"
	code, _, errOut = run(t, "up", "--domain", "example.com", "--email", "me@example.com", "--config-dir", t.TempDir())
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if f.gatewayOpts.Image != "ghcr.io/hatch-work/hatchyard:v1.2.3" {
		t.Fatalf("image %q", f.gatewayOpts.Image)
	}
	assertNoKeyOnStderr(t, errOut)
}

func TestUpDNSHintOnHealthTimeout(t *testing.T) {
	f := installFakeUp(t)
	f.healthErr = errors.New("The gateway at https://yard.example.com did not answer within 10m0s.")
	dir := t.TempDir()
	code, out, errOut := run(t, upArgs(dir)...)
	if code != 1 {
		t.Fatalf("exit %d", code)
	}
	want := "Point yard.example.com at this machine's public IP address, wait a few minutes, then check with: hatchyard status"
	if !strings.Contains(errOut, want) || !strings.Contains(errOut, "did not answer") {
		t.Fatalf("stderr = %q", errOut)
	}
	if strings.Count(out, fakeOperatorKey) != 1 {
		t.Fatalf("key not printed once before the wait: %q", out)
	}
	assertNoKeyOnStderr(t, errOut)
	if _, err := config.LoadInstall(dir); err != nil {
		t.Fatalf("config not saved before the wait: %v", err)
	}
}

func TestUpConfigDirNotWritableStopsBeforeCluster(t *testing.T) {
	f := installFakeUp(t)
	file := filepath.Join(t.TempDir(), "plain-file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := run(t, upArgs(filepath.Join(file, "sub"))...)
	if code != 1 || !strings.Contains(errOut, "--config-dir") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if calls := f.clusterCalls(); len(calls) != 0 {
		t.Fatalf("cluster was touched: %v", calls)
	}
}

// isUnixPerm reports whether file modes mean anything on this OS.
func isUnixPerm() bool { return runtime.GOOS != "windows" }

func TestUpResumeWithMatchingSavedKey(t *testing.T) {
	f := installFakeUp(t)
	f.exists = true
	f.key, f.created = "", false
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "operator.key"), []byte(fakeOperatorKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := run(t, upArgs(dir)...)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if strings.Contains(out, fakeOperatorKey) || strings.Contains(errOut, fakeOperatorKey) {
		t.Fatalf("the saved key was shown: stdout %q stderr %q", out, errOut)
	}
	if !f.called("ensureGateway") || !f.called("bootstrapHash") {
		t.Fatalf("calls %v", f.calls)
	}
	if _, err := config.LoadInstall(dir); err != nil {
		t.Fatalf("config not saved: %v", err)
	}
}

func TestUpRefusesSavedKeyFromAnotherInstall(t *testing.T) {
	for _, existed := range []bool{true, false} {
		f := installFakeUp(t)
		f.exists = existed
		f.key, f.created = "", false
		f.hash = sha256Hex("hy_someone_elses_key")
		dir := t.TempDir()
		keyPath := filepath.Join(dir, "operator.key")
		if err := os.WriteFile(keyPath, []byte(fakeOperatorKey+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		code, out, errOut := run(t, upArgs(dir)...)
		if code != 1 {
			t.Fatalf("existed=%v: exit %d", existed, code)
		}
		want := keyPath + " holds an operator key for a different Hatchyard install, so it was left alone. The operator key cannot be recovered; on a machine that has one, create another with: hatchyard keys create --name operator2 --grant operator"
		if !strings.Contains(errOut, want) {
			t.Fatalf("existed=%v: stderr = %q", existed, errOut)
		}
		if strings.Contains(out, fakeOperatorKey) || strings.Contains(errOut, fakeOperatorKey) {
			t.Fatalf("existed=%v: the saved key was shown", existed)
		}
		if existed && f.called("ensureGateway") {
			t.Fatal("the existing gateway was reconfigured")
		}
		if got := readKeyFile(t, dir); got != fakeOperatorKey {
			t.Fatalf("operator.key changed: %q", got)
		}
		if _, err := config.LoadInstall(dir); !errors.Is(err, config.ErrNotInstalled) {
			t.Fatalf("existed=%v: config saved: %v", existed, err)
		}
	}
}

func TestUpNonLinuxNeedsKubeconfig(t *testing.T) {
	f := installFakeUp(t)
	f.goos = "windows"
	dir := filepath.Join(t.TempDir(), "a", "b")
	code, out, errOut := run(t, upArgs(dir)...)
	if code != 2 {
		t.Fatalf("exit %d", code)
	}
	want := "Installing Kubernetes needs Linux. On this machine, pass --kubeconfig for an existing cluster."
	if !strings.Contains(errOut, want) || out != "" {
		t.Fatalf("stdout %q stderr %q", out, errOut)
	}
	if _, err := os.Stat(filepath.Dir(dir)); !os.IsNotExist(err) {
		t.Fatalf("something was written: %v", err)
	}
	if calls := f.clusterCalls(); len(calls) != 0 {
		t.Fatalf("cluster was touched: %v", calls)
	}
	// With --kubeconfig, any OS works.
	code, _, errOut = run(t, upArgs(dir, "--kubeconfig", "/srv/kube.yaml")...)
	if code != 0 {
		t.Fatalf("with --kubeconfig: exit %d stderr %q", code, errOut)
	}
}

func TestUpGatewayExistsErrorStops(t *testing.T) {
	f := installFakeUp(t)
	f.existsErr = errors.New("could not check whether the cluster already runs a Hatchyard gateway: forbidden")
	dir := t.TempDir()
	code, out, errOut := run(t, upArgs(dir, "--kubeconfig", "/srv/kube.yaml")...)
	if code != 1 || f.called("ensureGateway") {
		t.Fatalf("exit %d calls %v", code, f.calls)
	}
	want := "Check that this kubeconfig can read Deployments in namespace hatchyard, then run again: hatchyard up --domain example.com --email me@example.com"
	if !strings.Contains(errOut, "forbidden") || !strings.Contains(errOut, want) {
		t.Fatalf("stderr = %q", errOut)
	}
	if !strings.Contains(errOut, "--kubeconfig /srv/kube.yaml") {
		t.Fatalf("the rerun command drops --kubeconfig: %q", errOut)
	}
	if strings.Contains(out, fakeOperatorKey) {
		t.Fatal("key printed")
	}
}

func TestUpClusterErrorsEndWithNextStep(t *testing.T) {
	f := installFakeUp(t)
	f.connectErr = errors.New("Found /srv/kube.yaml, but Hatchyard could not read it as a kubeconfig file: bad yaml")
	code, _, errOut := run(t, upArgs(t.TempDir(), "--kubeconfig", "/srv/kube.yaml")...)
	if code != 1 || !strings.Contains(errOut, "bad yaml. Fix this, then run again: hatchyard up --domain example.com --email me@example.com") {
		t.Fatalf("connect: exit %d stderr %q", code, errOut)
	}

	f = installFakeUp(t)
	f.k3sErr = errors.New("The k3s installer did not match the expected checksum, so it was not run.")
	code, _, errOut = run(t, upArgs(t.TempDir())...)
	if code != 1 || !strings.Contains(errOut, "so it was not run. Fix this, then run again: hatchyard up --domain") {
		t.Fatalf("k3s: exit %d stderr %q", code, errOut)
	}

	// A message that already says what to run is kept as it is.
	f = installFakeUp(t)
	keep := "k3s is installed on this machine but is not answering. Check it with: systemctl status k3s. If this machine is a k3s agent, pass --kubeconfig for the server."
	f.k3sErr = errors.New(keep)
	code, _, errOut = run(t, upArgs(t.TempDir())...)
	if code != 1 || strings.TrimSpace(errOut[strings.LastIndex(errOut, "hatchyard: "):]) != "hatchyard: "+keep {
		t.Fatalf("k3s not answering: exit %d stderr %q", code, errOut)
	}
}

func TestPrepareConfigDirRemovesWhatItCreated(t *testing.T) {
	saved := configDirProbe
	t.Cleanup(func() { configDirProbe = saved })
	configDirProbe = func(string) error { return errors.New("read-only") }
	root := t.TempDir()
	dir := filepath.Join(root, "a", "b")
	if err := prepareConfigDir(dir); err == nil {
		t.Fatal("no error")
	}
	if _, err := os.Stat(filepath.Join(root, "a")); !os.IsNotExist(err) {
		t.Fatalf("created folders were left behind: %v", err)
	}
	// A folder that was there before is kept.
	if err := prepareConfigDir(root); err == nil {
		t.Fatal("no error")
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("existing folder removed: %v", err)
	}
}

func TestShellWord(t *testing.T) {
	for in, want := range map[string]string{
		"example.com":      "example.com",
		"/srv/kube.yaml":   "/srv/kube.yaml",
		"my dir":           "'my dir'",
		"it's":             `'it'\''s'`,
		"":                 "''",
		`C:\hatchyard`:     `'C:\hatchyard'`,
		"me+tag@x.example": "me+tag@x.example",
	} {
		if got := shellWord(in); got != want {
			t.Errorf("shellWord(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUpRefusalOnK3sChangesNothing(t *testing.T) {
	// An existing gateway with no local key: Traefik is not touched either.
	f := installFakeUp(t)
	f.exists = true
	code, _, errOut := run(t, upArgs(t.TempDir())...)
	if code != 1 || !strings.Contains(errOut, "no record of it") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if f.called("applyTraefikACME") || f.called("ensureGateway") {
		t.Fatalf("the cluster was changed: %v", f.calls)
	}

	// A saved key from another install: the same.
	f = installFakeUp(t)
	f.exists = true
	f.hash = sha256Hex("hy_someone_elses_key")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "operator.key"), []byte(fakeOperatorKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut = run(t, upArgs(dir)...)
	if code != 1 || !strings.Contains(errOut, "different Hatchyard install") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if f.called("applyTraefikACME") || f.called("ensureGateway") {
		t.Fatalf("the cluster was changed: %v", f.calls)
	}
}

// up on k3s gives the email to Let's Encrypt, so one it refuses is
// refused before anything is installed. On another cluster (--kubeconfig)
// the email is only for scan alerts, and any valid address will do.
func TestUpRefusesEmailLetsEncryptRefuses(t *testing.T) {
	acmeEmailCheck = realACMEEmailCheck
	t.Cleanup(func() { acmeEmailCheck = config.ValidateEmail })
	for _, email := range []string{"ops@example.com", "ops@yard.test", "ops@localhost"} {
		f := installFakeUp(t)
		dir := t.TempDir()
		code, _, errOut := run(t, "up", "--domain", "example.com", "--email", email,
			"--gateway-image", "ghcr.io/hatch-work/hatchyard:v9.9.9", "--config-dir", dir)
		if code != 2 || !strings.Contains(errOut, "--email: ") || !strings.Contains(errOut, "Let's Encrypt refuses") {
			t.Fatalf("%s: exit %d stderr %q", email, code, errOut)
		}
		if len(f.calls) != 0 {
			t.Fatalf("%s: up went on: %v", email, f.calls)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Fatalf("%s: up wrote %v", email, entries)
		}
	}

	installFakeUp(t)
	code, _, errOut := run(t, upArgs(t.TempDir(), "--kubeconfig", "/home/me/.kube/config")...)
	if strings.Contains(errOut, "Let's Encrypt refuses") {
		t.Fatalf("--kubeconfig: exit %d stderr %q", code, errOut)
	}
}
