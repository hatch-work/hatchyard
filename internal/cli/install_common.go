package cli

// Helpers shared by the verbs that install and look after the stack: up,
// add, remove, status and upgrade.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"time"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

const (
	// systemConfigDir is where the other verbs look for the operator key
	// unless told otherwise (see gatewayFlags).
	systemConfigDir = "/etc/hatchyard"
	// operatorKeyFile is the operator key's file name in the config dir.
	operatorKeyFile = "operator.key"
	// agentKeyFile is the installer agent's own key: it reads the values
	// the console pushes for apps, and nothing else.
	agentKeyFile = "agent.key"
	// policyFile is the policy's file name in the config dir.
	policyFile = "policy.yaml"
	// gatewayNamespace is the namespace the gateway runs in.
	gatewayNamespace = "hatchyard"
)

// gatewayURL is the gateway's public address for a domain.
func gatewayURL(domain string) string { return "https://yard." + domain }

// notifyContext is a context cancelled by Ctrl-C, and the function that
// stops listening for it. Tests replace it.
var notifyContext = func() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt)
}

// installContext is cancelled when the person presses Ctrl-C. After that
// first Ctrl-C it stops listening, so a second one ends the process at once
// if the clean-up takes too long.
func installContext() (context.Context, context.CancelFunc) {
	ctx, stop := notifyContext()
	go func() {
		<-ctx.Done()
		stop()
	}()
	return ctx, stop
}

// stepLogger writes progress lines to w (stderr). It must never be handed a
// secret.
func stepLogger(w io.Writer) func(string) {
	return func(s string) { fmt.Fprintln(w, s) }
}

// prepareConfigDir creates dir (0700) and checks that files can be written
// there, so a permission problem shows up before anything is installed.
// When the check fails, the folders it just created are removed again.
func prepareConfigDir(dir string) error {
	help := fmt.Sprintf("Hatchyard cannot save its files in %s. Run it as root (sudo hatchyard …) or choose another folder with --config-dir.", dir)
	created := missingDirs(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		removeEmptyDirs(created)
		return errors.New(help)
	}
	if err := configDirProbe(dir); err != nil {
		removeEmptyDirs(created)
		return errors.New(help)
	}
	return nil
}

// configDirProbe checks that a file can be created in dir. Tests replace it.
var configDirProbe = func(dir string) error {
	f, err := os.CreateTemp(dir, ".hatchyard-check-*")
	if err != nil {
		return err
	}
	name := f.Name()
	f.Close()
	return os.Remove(name)
}

// missingDirs lists dir and those of its parents that do not exist yet,
// deepest first.
func missingDirs(dir string) []string {
	var out []string
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		if _, err := os.Lstat(d); err == nil || !errors.Is(err, os.ErrNotExist) {
			return out
		}
		out = append(out, d)
		if filepath.Dir(d) == d {
			return out
		}
	}
}

// removeEmptyDirs removes each folder in dirs (deepest first) while it is
// empty; os.Remove leaves a folder with anything in it alone.
func removeEmptyDirs(dirs []string) {
	for _, d := range dirs {
		if os.Remove(d) != nil {
			return
		}
	}
}

// withNextStep makes sure an error ends by telling the person what to do.
// Messages that already name a command or a flag are kept as they are.
func withNextStep(err error, rerun string) error {
	msg := sentence(err)
	for _, hint := range []string{"hatchyard ", "--kubeconfig", "systemctl", "sudo"} {
		if strings.Contains(msg, hint) {
			return errors.New(msg)
		}
	}
	return fmt.Errorf("%s Fix this, then run again: %s", msg, rerun)
}

// writeSecretFile writes content to a new file readable only by its owner.
// It never replaces an existing file: that returns an error matching
// os.ErrExist. The error never contains content.
func writeSecretFile(path, content string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%s already exists: %w", path, os.ErrExist)
		}
		return fmt.Errorf("could not create %s: %v", path, err)
	}
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		os.Remove(path)
		return fmt.Errorf("could not write %s: %v", path, err)
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return fmt.Errorf("could not write %s: %v", path, err)
	}
	return nil
}

// writeFile0600 replaces path with content, readable only by its owner.
func writeFile0600(path string, content []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".hatchyard-*.tmp")
	if err != nil {
		return fmt.Errorf("could not write %s: %v", path, err)
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil && !errors.Is(err, os.ErrPermission) {
		tmp.Close()
		return fmt.Errorf("could not secure %s: %v", path, err)
	}
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return fmt.Errorf("could not write %s: %v", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("could not write %s: %v", path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("could not save %s: %v", path, err)
	}
	return nil
}

// fileExists reports whether path exists.
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// sentence is err's text ending with a full stop (or ? or !), so more
// sentences can follow it.
func sentence(err error) string {
	s := strings.TrimSpace(err.Error())
	if s == "" || strings.HasSuffix(s, ".") || strings.HasSuffix(s, "?") || strings.HasSuffix(s, "!") {
		return s
	}
	return s + "."
}

// bundleOps is what the verbs need from *bundles.Installer.
type bundleOps interface {
	Add(ctx context.Context, name string, t bundles.Target, installed []string) error
	Remove(ctx context.Context, name string, purge bool, installed []string) error
	Health(ctx context.Context, name string, t bundles.Target) error
	Restart(ctx context.Context, name string) error
	// RenderHash is the hash of what the bundle's templates render to.
	RenderHash(ctx context.Context, name string, t bundles.Target) (string, error)
}

// gatewayAPI is what the verbs need from *client.Client.
type gatewayAPI interface {
	bundles.Gateway
	Health(ctx context.Context) error
	ListBundles(ctx context.Context) ([]gateway.Bundle, error)
	Calls(ctx context.Context, f gateway.CallFilter) ([]gateway.Call, error)
}

// installDeps is everything add, remove, status and upgrade do to the
// outside world. Tests replace it.
var installDeps = struct {
	connect       func(kubeconfig string) (*cluster.Kube, string, error)
	newHelm       func(kubeconfig string) (bundles.Helm, error)
	newGateway    func(url, key string) gatewayAPI
	newInstaller  func(in *bundles.Installer) bundleOps
	ensureGateway func(ctx context.Context, k *cluster.Kube, o cluster.GatewayOpts) (string, bool, error)
	// gatewaySentryDSN is the HATCHYARD_SENTRY_DSN the running gateway has;
	// upgrade keeps it when the variable is not set.
	gatewaySentryDSN func(ctx context.Context, k *cluster.Kube) (string, error)
	waitHealthy      func(ctx context.Context, url string, timeout time.Duration) error
	// applyTraefikACME refreshes Traefik's certificate settings on k3s.
	applyTraefikACME func(ctx context.Context, k *cluster.Kube, email string, dns *cluster.DNSChallenge, log func(string)) error
	// applyTraefikIPMode keeps k3s's Traefik off ports 80 and 443 (IP mode).
	applyTraefikIPMode func(ctx context.Context, k *cluster.Kube, log func(string)) error
	// applyCookieGuard turns the cookie filter on or off, checked
	// (cluster.ApplyCookieGuard).
	applyCookieGuard cookieGuardFunc
	// ensurePrivateNetwork is cluster.EnsurePrivateNetwork.
	ensurePrivateNetwork privateNetworkFunc
	// cookieZoneInForce is the zone the cookie filter runs with in the
	// cluster, "" when off (cluster.CookieZoneInForce).
	cookieZoneInForce func(ctx context.Context, k *cluster.Kube) (string, error)
	// checkLoopback is cluster.CheckLoopbackGuard (IP mode, listen local).
	checkLoopback func(ctx context.Context) error
	isTerminal    func() bool
	stdin         func() io.Reader
	// nodeRegistry points this machine's k3s at the in-cluster registry
	// (cluster.NodeRegistry); it runs after hatchyard add registry.
	nodeRegistry func(ctx context.Context, k *cluster.Kube, pullPassword string, log func(string)) error
	// fenceArgo moves ArgoCD applications out of the default project, then
	// closes it (cluster.FenceArgoDefault); it runs after every add and
	// upgrade of argocd.
	fenceArgo func(ctx context.Context, k *cluster.Kube, domain string, log func(string)) error
	// setUpDemo is cluster.SetUpDemo (hatchyard demo).
	setUpDemo func(ctx context.Context, k *cluster.Kube, domain string) error
}{
	connect:              cluster.Connect,
	newHelm:              func(kubeconfig string) (bundles.Helm, error) { return cluster.NewHelm(kubeconfig) },
	newGateway:           func(url, key string) gatewayAPI { return client.New(url, key, client.AsOperator()) },
	newInstaller:         func(in *bundles.Installer) bundleOps { return in },
	ensureGateway:        ensureGatewayAndBuilds,
	gatewaySentryDSN:     func(ctx context.Context, k *cluster.Kube) (string, error) { return k.GatewaySentryDSN(ctx) },
	waitHealthy:          cluster.WaitHealthy,
	applyTraefikACME:     cluster.ApplyTraefikACME,
	applyTraefikIPMode:   cluster.ApplyTraefikIPMode,
	applyCookieGuard:     cluster.ApplyCookieGuard,
	ensurePrivateNetwork: cluster.EnsurePrivateNetwork,
	cookieZoneInForce:    cluster.CookieZoneInForce,
	checkLoopback:        cluster.CheckLoopbackGuard,
	isTerminal:           stdinIsTerminal,
	stdin:                func() io.Reader { return os.Stdin },
	nodeRegistry:         configureNodeRegistry,
	fenceArgo: func(ctx context.Context, k *cluster.Kube, domain string, log func(string)) error {
		return k.FenceArgoDefault(ctx, domain, log)
	},
	setUpDemo: func(ctx context.Context, k *cluster.Kube, domain string) error { return k.SetUpDemo(ctx, domain) },
}

// configureNodeRegistry writes the registry mirror into k3s's
// registries.yaml and restarts k3s when it changed.
func configureNodeRegistry(ctx context.Context, k *cluster.Kube, pullPassword string, log func(string)) error {
	ip, err := k.RegistryClusterIP(ctx)
	if err != nil {
		return err
	}
	n := &cluster.NodeRegistry{Ready: cluster.WaitK3sReady, Log: log}
	return n.Configure(ctx, ip, pullPassword)
}

// lockFile is the installer lock's file name in the config dir.
const lockFile = "hatchyard.lock"

// lockBusyError is a lock someone else holds. It is bundles.ErrLocked, so
// the installer gives its own busy message; path says which file to delete
// if that someone is gone, and holder says who it is, as the holder wrote it.
type lockBusyError struct{ path, holder string }

func (e *lockBusyError) Error() string {
	return "another hatchyard command is already running; wait for it to finish. " + holderSentence(e.holder) + lockAdvice(e.path)
}

func (e *lockBusyError) Unwrap() error { return bundles.ErrLocked }

func lockAdvice(path string) string {
	return "If no other hatchyard command is running, delete " + path + " and try again."
}

// holderSentence names the command holding the lock, or is empty when the
// lock file did not say.
func holderSentence(holder string) string {
	if holder == "" {
		return ""
	}
	return "It is " + holder + ". "
}

// fileLock is an Installer.Lock backed by <dir>/hatchyard.lock. The file
// holds the pid and start time of the command that holds the lock. Where the
// system has file locks (Linux and the other unix systems), the lock is the
// kernel's and ends with the process, so a command that is killed, or a
// reboot, does not leave the box stuck; elsewhere the file itself is the
// lock. Either way unlock removes the file.
func fileLock(dir string) func(name string) (func(), error) {
	return func(string) (func(), error) {
		return lockPath(filepath.Join(dir, lockFile))
	}
}

// writeLockOwner writes this process's pid and start time into the lock
// file f, from the start.
func writeLockOwner(f *os.File) error {
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	_, err := fmt.Fprintf(f, "pid %d\nstarted %s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339))
	return err
}

// lockHolder reads who holds the lock from the lock file, in plain words
// ("pid 123, started 2026-12-04T10:00:00Z"), or "" when it cannot tell.
func lockHolder(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var pid, started string
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		switch k {
		case "pid":
			pid = strings.TrimSpace(v)
		case "started":
			started = strings.TrimSpace(v)
		}
	}
	switch {
	case pid != "" && started != "":
		return "pid " + pid + ", started " + started
	case pid != "":
		return "pid " + pid
	}
	return ""
}

// stdinIsTerminal reports whether a person can type answers on stdin.
func stdinIsTerminal() bool {
	st, err := os.Stdin.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// errNoKey is what the verbs say when there is no operator key to use.
var errNoKey = errors.New("No operator key found. Set HATCHYARD_KEY or run this as the user who ran hatchyard up.")

// installEnv is what add, remove, status and upgrade work with: the saved
// install, the gateway client and the catalog.
type installEnv struct {
	dir     string
	cfg     *config.Install
	gw      gatewayAPI
	catalog *bundles.Catalog
	policy  *config.Policy
	// busyPath is set when the lock was found taken, and busyHolder to who
	// held it, when the lock file said.
	busyPath   string
	busyHolder string
	// out is where the installer writes, set by installer.
	out io.Writer
	// held is set while this command holds the installer lock itself; the
	// installer then takes it as already held.
	held bool
}

// installFlags are the flags the four verbs share. The ingress class is
// not one of them: it is the one up saved.
type installFlags struct {
	dir string
}

func (f *installFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.dir, "config-dir", config.Dir(), "where Hatchyard keeps its settings and the operator key")
}

// catalogFS is the tool catalog the verbs use: the one built into hatchyard.
// Tests replace it.
var catalogFS fs.FS = bundlesfs.FS

// openInstall loads the install config, the operator key, the catalog and
// the policy. It does not touch the cluster.
func openInstall(dir string) (*installEnv, error) {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	cfg, err := config.LoadInstall(dir)
	if err != nil {
		return nil, err
	}
	key, err := operatorKey(dir)
	if err != nil {
		return nil, err
	}
	cat, err := bundles.NewCatalog(catalogFS)
	if err != nil {
		return nil, fmt.Errorf("the tool catalog built into hatchyard is broken (%v); this is a bug in hatchyard", err)
	}
	policy, err := config.LoadPolicy(filepath.Join(dir, policyFile))
	if err != nil {
		return nil, fmt.Errorf("%s Fix %s, then run again.", sentence(err), filepath.Join(dir, policyFile))
	}
	return &installEnv{dir: dir, cfg: cfg, gw: installDeps.newGateway(cfg.Gateway.URL, key), catalog: cat, policy: policy}, nil
}

// operatorKey is HATCHYARD_KEY, or the key saved in dir. The error never
// contains the key.
func operatorKey(dir string) (string, error) {
	if k := strings.TrimSpace(os.Getenv("HATCHYARD_KEY")); k != "" {
		return k, nil
	}
	path := filepath.Join(dir, operatorKeyFile)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", errNoKey
	}
	if err != nil {
		return "", fmt.Errorf("Hatchyard could not read the operator key in %s. Run this as the user who ran hatchyard up (or with sudo), or set HATCHYARD_KEY.", path)
	}
	k := strings.TrimSpace(string(raw))
	if k == "" {
		return "", errNoKey
	}
	return k, nil
}

// installer builds the bundle installer. With the cluster, it connects to
// the install's kubeconfig; without, only Health may be used.
func (e *installEnv) installer(io IO, withCluster bool) (bundleOps, error) {
	e.out = io.Stdout
	in := &bundles.Installer{
		GW:      e.gw,
		Catalog: e.catalog,
		HTTP:    &http.Client{Timeout: 60 * time.Second},
		Policy:  e.policy,
		Log:     func(step, msg string) { fmt.Fprintf(io.Stdout, "%s %s\n", step, msg) },
		Lock:    e.lock(),
	}
	if withCluster {
		kube, _, err := installDeps.connect(e.cfg.Kubeconfig)
		if err != nil {
			return nil, err
		}
		helm, err := installDeps.newHelm(e.cfg.Kubeconfig)
		if err != nil {
			return nil, err
		}
		in.Kube, in.Helm = kube, helm
	}
	return installDeps.newInstaller(in), nil
}

// lock is fileLock for the config dir, remembering when it was busy.
func (e *installEnv) lock() func(name string) (func(), error) {
	lock := fileLock(e.dir)
	return func(name string) (func(), error) {
		if e.held {
			return func() {}, nil
		}
		unlock, err := lock(name)
		var busy *lockBusyError
		if errors.As(err, &busy) {
			e.busyPath, e.busyHolder = busy.path, busy.holder
		}
		return unlock, err
	}
}

// hold takes the installer lock for the rest of the command, so a decision
// made from the saved install (is it up to date?) cannot go stale before the
// apply. The installer's own lock calls then pass. The error is already
// explained.
func (e *installEnv) hold() (func(), error) {
	unlock, err := e.lock()(bundles.InstallLock)
	if err != nil {
		return nil, e.explain(err)
	}
	e.held = true
	return func() { e.held = false; unlock() }, nil
}

// reload reads the saved install again, for use after hold: what another
// command recorded while this one waited must not be written over.
func (e *installEnv) reload() error {
	fresh, err := config.LoadInstall(e.dir)
	if err != nil {
		return fmt.Errorf("%s Nothing was changed.", sentence(err))
	}
	e.cfg = fresh
	return nil
}

// explain adds what to do about a stuck lock to an installer error. An
// error from a busy lock matches errInstallerBusy, so the agent can tell it
// apart.
func (e *installEnv) explain(err error) error {
	if e.busyPath == "" {
		return err
	}
	msg := err.Error()
	if !strings.Contains(msg, e.busyPath) {
		msg = sentence(err) + " " + holderSentence(e.busyHolder) + lockAdvice(e.busyPath)
	}
	return &busyError{msg: msg}
}

// errInstallerBusy is matched by an install that stopped because another
// hatchyard command held the installer lock.
var errInstallerBusy = errors.New("another hatchyard command holds the installer lock")

// busyError is an installer error caused by a busy lock.
type busyError struct{ msg string }

func (e *busyError) Error() string        { return e.msg }
func (e *busyError) Is(target error) bool { return target == errInstallerBusy }

// ctxFunc starts the context an install runs under and returns the
// function that releases it: installContext for a person at the terminal,
// the agent's own context for the agent.
type ctxFunc func() (context.Context, context.CancelFunc)

// usageError is an error the verbs report with exit code 2, as fail2 does.
type usageError string

func (e usageError) Error() string { return string(e) }

// exitCode prints err the way the verbs always have and returns the exit
// code: 0 for nil, 2 for a usageError, 1 otherwise.
func exitCode(io IO, err error) int {
	if err == nil {
		return 0
	}
	var u usageError
	if errors.As(err, &u) {
		return fail2(io, string(u))
	}
	return fail(io, err)
}

// ingressClass is the class up saved, or the default for a config written
// before it was saved.
func (e *installEnv) ingressClass() string {
	if e.cfg.IngressClass == "" {
		return bundles.DefaultIngressClass
	}
	return e.cfg.IngressClass
}

// target is where bundles go, from the install config and the --set values.
func (e *installEnv) target(set map[string]string) bundles.Target {
	return bundles.Target{Domain: e.cfg.Domain, Email: e.cfg.Email, IngressClass: e.ingressClass(), Wildcard: e.cfg.WildcardZone(), Set: set}
}

// installed lists the recorded bundles, sorted.
func (e *installEnv) installed() []string {
	out := make([]string, 0, len(e.cfg.Bundles))
	for n := range e.cfg.Bundles {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// hosts are a bundle's public host names under the domain; none for a
// cluster-only bundle.
func hosts(m *bundles.Manifest, domain string) []string {
	if m.Internal() {
		return nil
	}
	var out []string
	for _, h := range m.Hosts {
		if h.Name != "" {
			out = append(out, h.Name+"."+domain)
		}
	}
	if len(out) == 0 {
		out = append(out, m.Name+"."+domain)
	}
	return out
}

// savedSet is the bundle's saved --set values with set laid over them, or
// nil when there are none.
func (e *installEnv) savedSet(name string, set map[string]string) map[string]string {
	out := map[string]string{}
	maps.Copy(out, e.cfg.Bundles[name].Set)
	maps.Copy(out, set)
	if len(out) == 0 {
		return nil
	}
	return out
}

// addAndRecord runs Add and records the bundle's version, revision and
// --set values (those of t). A
// bundle that installed but does not answer yet is recorded too, so status
// shows it and remove can take it away; its error is still returned.
func (e *installEnv) addAndRecord(ctx context.Context, ops bundleOps, m *bundles.Manifest, t bundles.Target) error {
	err := ops.Add(ctx, m.Name, t, e.installed())
	var notAnswering *bundles.NotAnsweringError
	if err != nil && !errors.As(err, &notAnswering) {
		return e.explain(err)
	}
	// A render that fails here leaves the hash empty, so the next upgrade
	// applies again and stores it.
	rendered, _ := ops.RenderHash(ctx, m.Name, t)
	var fenceErr error
	if m.Name == argoBundle {
		if fenceErr = e.fenceArgo(ctx); fenceErr != nil {
			// No hash: the next upgrade applies again, and fences again.
			rendered = ""
		}
	}
	e.cfg.Bundles[m.Name] = config.Installed{Version: m.Version, Revision: m.Revision, Set: t.Set, Rendered: rendered}
	if serr := config.SaveInstall(e.dir, e.cfg); serr != nil {
		return fmt.Errorf("%s was installed, but %s Run the same command again to record it.", m.Name, sentence(serr))
	}
	if fenceErr != nil {
		return fmt.Errorf("%s was installed, but %s Then run: hatchyard upgrade %s", m.Name, sentence(fenceErr), m.Name)
	}
	return err
}

// parseInterspersed parses flags that may come before or after the
// positional arguments, which it returns. Everything after "--" is
// positional.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		// flag stops at "--" and drops it; what is left is all positional.
		if used := len(args) - fs.NArg(); used > 0 && args[used-1] == "--" {
			return append(pos, fs.Args()...), nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// defaultGatewayImage is the --gateway-image flag, or this binary's own
// image. A development build has no image of its own, so it needs the flag.
func defaultGatewayImage(flag string) (string, error) {
	if flag != "" {
		return flag, nil
	}
	if GatewayImage != "" {
		return GatewayImage, nil
	}
	if Version == "dev" {
		return "", errors.New("This is a development build of hatchyard, so it does not know which gateway image to install. Name one with --gateway-image, for example: --gateway-image " + gatewayImageRepo + ":v0.2.0")
	}
	return gatewayImageRepo + ":" + Version, nil
}
