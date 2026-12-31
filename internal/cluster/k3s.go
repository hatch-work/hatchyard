package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/hatch-work/hatchyard/internal/cluster/doorstrip"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/ingress"
)

// K3sVersion is the k3s release Hatchyard installs.
const K3sVersion = "v1.37.2+k3s1"

// k3sScriptURL is the k3s install script of K3sVersion, from the release
// tag in the k3s repository ("+" is escaped as %2B).
const k3sScriptURL = "https://raw.githubusercontent.com/k3s-io/k3s/v1.37.2%2Bk3s1/install.sh"

// k3sScriptSHA256 is the SHA-256 of the script at k3sScriptURL. The script
// is never run unless it matches.
const k3sScriptSHA256 = "ed01f89fd977bf20ac1516bbebf8370bf3ddbaa55dac8aba610956a4c78cc00b"

// maxK3sScriptBytes caps the install script download.
const maxK3sScriptBytes = 1 << 20

// k3sPath is the PATH the install script runs with.
const k3sPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// k3sReadyTimeout bounds the wait for k3s to answer.
const k3sReadyTimeout = 3 * time.Minute

// k3sWaitDelay bounds how long the installer's output is still read after
// it exits or is cancelled, so child processes that keep its output open
// cannot hang Hatchyard.
const k3sWaitDelay = 10 * time.Second

// k3sBinary and k3sUnitDir are where an installed k3s leaves its binary and
// its systemd units (k3s.service on a server, k3s-agent.service on an
// agent).
const (
	k3sBinary  = "/usr/local/bin/k3s"
	k3sUnitDir = "/etc/systemd/system"
)

// proxyVars are the only parent environment variables the installer gets,
// so it can download k3s through a proxy.
var proxyVars = []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy"}

var errK3sChecksum = errors.New("The k3s installer did not match the expected checksum, so it was not run.")

var errNeedRoot = errors.New("hatchyard up needs to run as root to install Kubernetes (try: sudo hatchyard up …)")

var errK3sNotAnswering = errors.New("k3s is installed on this machine but is not answering. Check it with: systemctl status k3s. If this machine is a k3s agent, pass --kubeconfig for the server.")

// k3sInstaller downloads the k3s install script, checks it, and runs it.
type k3sInstaller struct {
	url    string
	sha256 string
	// client fetches the script; nil means a default client.
	client *http.Client
	// run runs the verified script at path.
	run func(ctx context.Context, path string, log func(string)) error
	// tmpDir holds the script while it runs; "" means the system default.
	tmpDir string
	// maxBytes caps the download; 0 means maxK3sScriptBytes.
	maxBytes int64
}

func newK3sInstaller() *k3sInstaller {
	return &k3sInstaller{url: k3sScriptURL, sha256: k3sScriptSHA256, run: runK3sScript}
}

// install fetches the script over https, checks its SHA-256 before it is
// written anywhere, writes it to a private temporary file, runs it, and
// removes the file.
func (in *k3sInstaller) install(ctx context.Context, log func(string)) error {
	if !isHTTPS(in.url) {
		return fmt.Errorf("The k3s installer address is not an https address (%s), so it was not downloaded", in.url)
	}
	limit := in.maxBytes
	if limit <= 0 {
		limit = maxK3sScriptBytes
	}
	data, err := httpsGet(ctx, in.client, in.url, limit, "the k3s installer")
	if err != nil {
		return fmt.Errorf("Could not download the k3s installer. Check this machine can reach the internet. %w", err)
	}
	if sha256Hex(data) != in.sha256 {
		return errK3sChecksum
	}

	f, err := os.CreateTemp(in.tmpDir, "hatchyard-k3s-install-*.sh")
	if err != nil {
		return fmt.Errorf("could not save the k3s installer to a temporary file: %w", err)
	}
	path := f.Name()
	defer os.Remove(path)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("could not save the k3s installer to a temporary file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("could not save the k3s installer to a temporary file: %w", err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		return fmt.Errorf("could not make the k3s installer runnable: %w", err)
	}
	if err := in.run(ctx, path, log); err != nil {
		return fmt.Errorf("The k3s installer failed (%v). Its output is shown above.", err)
	}
	return nil
}

// k3sCommand is the one process Hatchyard starts: the verified install
// script, run by /bin/sh with a fixed environment and no user input.
func k3sCommand(ctx context.Context, path string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/bin/sh", path)
	cmd.Env = k3sEnv(os.LookupEnv)
	cmd.WaitDelay = k3sWaitDelay
	return cmd
}

// k3sEnv is the installer's whole environment: the pinned version, a fixed
// PATH, and the proxy settings of the parent when they are set.
func k3sEnv(lookup func(string) (string, bool)) []string {
	env := []string{
		"INSTALL_K3S_VERSION=" + K3sVersion,
		"PATH=" + k3sPath,
	}
	for _, k := range proxyVars {
		if v, ok := lookup(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func runK3sScript(ctx context.Context, path string, log func(string)) error {
	return streamCommand(k3sCommand(ctx, path), log)
}

// streamCommand runs cmd and sends each line of its stdout and stderr to
// log as it arrives. The output is copied by os/exec itself, so
// cmd.WaitDelay bounds how long Wait waits on output a leftover child
// process keeps open.
func streamCommand(cmd *exec.Cmd, log func(string)) error {
	var mu sync.Mutex
	out := &lineWriter{mu: &mu, log: log}
	errw := &lineWriter{mu: &mu, log: log}
	cmd.Stdout, cmd.Stderr = out, errw
	err := cmd.Run()
	out.flush()
	errw.flush()
	return err
}

// maxLogLine is the longest line passed to log; longer output is split.
const maxLogLine = 64 * 1024

// lineWriter sends each complete line written to it to log. Writers that
// share mu never log at the same time.
type lineWriter struct {
	mu  *sync.Mutex
	log func(string)
	buf []byte
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.log(strings.TrimRight(string(w.buf[:i]), "\r"))
		w.buf = w.buf[i+1:]
	}
	for len(w.buf) > maxLogLine {
		w.log(string(w.buf[:maxLogLine]))
		w.buf = w.buf[maxLogLine:]
	}
	return len(p), nil
}

// flush logs a last line that did not end in a newline.
func (w *lineWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 {
		w.log(strings.TrimRight(string(w.buf), "\r"))
		w.buf = nil
	}
}

// k3sSetup decides whether k3s must be installed, installs it, and waits
// for it. Its fields are the machine it runs on.
type k3sSetup struct {
	kubeconfig string
	exists     func(string) bool
	// connect reports whether the API in the kubeconfig answers.
	connect func(kubeconfig string) error
	// readable reports whether this user can read the kubeconfig.
	readable func(kubeconfig string) bool
	// installed reports whether k3s is installed (server or agent), even
	// when it is not running.
	installed    func() bool
	geteuid      func() int
	install      func(ctx context.Context, log func(string)) error
	readyTimeout time.Duration
	poll         time.Duration
}

func newK3sSetup() *k3sSetup {
	return &k3sSetup{
		kubeconfig: K3sKubeconfig,
		exists:     fileExists,
		connect: func(p string) error {
			_, _, err := Connect(p)
			return err
		},
		readable:     fileReadable,
		installed:    func() bool { return k3sInstalled(k3sBinary, k3sUnitDir) },
		geteuid:      os.Geteuid,
		install:      newK3sInstaller().install,
		readyTimeout: k3sReadyTimeout,
		poll:         2 * time.Second,
	}
}

// K3sInstalled reports whether k3s is installed on this machine.
func K3sInstalled() bool { return k3sInstalled(k3sBinary, k3sUnitDir) }

// k3sInstalled reports whether the k3s binary exists or systemd has a k3s
// unit (k3s.service, k3s-agent.service, ...) in unitDir.
func k3sInstalled(binary, unitDir string) bool {
	if fileExists(binary) {
		return true
	}
	units, _ := filepath.Glob(filepath.Join(unitDir, "k3s*.service"))
	return len(units) > 0
}

func fileReadable(p string) bool {
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	f.Close()
	return true
}

func (s *k3sSetup) running() bool {
	return s.exists(s.kubeconfig) && s.connect(s.kubeconfig) == nil
}

// ensure returns the k3s kubeconfig, installing k3s first unless it is
// already running. An installed k3s is never installed again, even when it
// does not answer: the installer would rewrite its service settings.
func (s *k3sSetup) ensure(ctx context.Context, log func(string)) (string, error) {
	if log == nil {
		log = func(string) {}
	}
	if s.running() {
		log("Kubernetes (k3s) is already running on this machine.")
		return s.kubeconfig, nil
	}
	hasKubeconfig := s.exists(s.kubeconfig)
	if hasKubeconfig && s.geteuid() != 0 && !s.readable(s.kubeconfig) {
		return "", fmt.Errorf("Kubernetes (k3s) is installed, but its settings file %s can only be read by root (try: sudo hatchyard up ...).", s.kubeconfig)
	}
	if s.installed() {
		if !hasKubeconfig {
			return "", errK3sNotAnswering
		}
		log("Kubernetes (k3s) is installed; waiting for it to answer...")
		if err := s.waitReady(ctx); err != nil {
			return "", errK3sNotAnswering
		}
		log("Kubernetes (k3s) is running.")
		return s.kubeconfig, nil
	}
	if s.geteuid() != 0 {
		return "", errNeedRoot
	}
	log(fmt.Sprintf("Installing Kubernetes (k3s %s). This takes a few minutes.", K3sVersion))
	if err := s.install(ctx, log); err != nil {
		return "", err
	}
	log("Waiting for Kubernetes to start.")
	if err := s.waitReady(ctx); err != nil {
		return "", fmt.Errorf("k3s was installed, but it did not start answering within %s. Check it with: systemctl status k3s", s.readyTimeout)
	}
	log("Kubernetes (k3s) is running.")
	return s.kubeconfig, nil
}

// waitReady polls until the kubeconfig exists and the API answers.
func (s *k3sSetup) waitReady(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, s.readyTimeout)
	defer cancel()
	t := time.NewTicker(s.poll)
	defer t.Stop()
	for {
		if s.running() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Traefik values, written as structs so the HelmChartConfig is built by
// yaml.Marshal and never by joining strings.
type traefikValues struct {
	CertificatesResolvers map[string]traefikResolver `json:"certificatesResolvers"`
	Persistence           traefikPersistence         `json:"persistence"`
	Ports                 traefikPorts               `json:"ports"`
	PodSecurityContext    traefikPodSecurity         `json:"podSecurityContext"`
	Metrics               traefikMetrics             `json:"metrics"`
	// Env is set only with wildcard certificates on: the DNS provider's
	// token, as a reference to its Secret.
	Env []corev1.EnvVar `json:"env,omitempty"`
	// The cookie guard (cookieguard.go), set only when the server has a
	// zone: the plugin's mount, its static settings and the entry points'
	// middleware, and its hash on the pods.
	Volumes             []traefikVolume          `json:"volumes,omitempty"`
	AdditionalArguments []string                 `json:"additionalArguments,omitempty"`
	Deployment          *traefikDeploymentValues `json:"deployment,omitempty"`
	// Service keeps the client's own address on every request: with the
	// default policy (Cluster), servicelb's forward replaces it with an
	// address inside the cluster, so Traefik could not tell one client
	// from another, and an app's allow list (generate.AllowList) would
	// refuse everyone. Local keeps it; on a single server Traefik always
	// runs on the machine the request reached. Changing it on a running
	// server drops traffic for a moment, so it changes only here, on
	// install and upgrade, which restart Traefik anyway.
	Service traefikService `json:"service"`
}

// traefikMetrics turns on Traefik's request counts per service, on its
// metrics port behind a Service of its own (traefik-metrics, port 9100,
// inside the cluster only). The gateway reads them to tell which apps
// nobody uses (internal/gateway/sleep_metrics.go), and to show each app's
// traffic: requests per minute, errors and the median response time
// (internal/gateway/traffic.go).
type traefikMetrics struct {
	Prometheus traefikPrometheus `json:"prometheus"`
}

// TraefikDurationBuckets are the bounds, in seconds, of Traefik's
// request-duration histogram: 5ms to 10s, finer than Traefik's default
// (0.1,0.3,1.2,5), so a median of a few milliseconds can be told apart
// from one of 90.
const TraefikDurationBuckets = "0.005,0.01,0.025,0.05,0.1,0.25,0.5,1,2.5,5,10"

type traefikPrometheus struct {
	EntryPoint        string                   `json:"entryPoint"`
	AddServicesLabels bool                     `json:"addServicesLabels"`
	Buckets           string                   `json:"buckets"`
	Service           traefikMetricsServiceOpt `json:"service"`
}

type traefikMetricsServiceOpt struct {
	Enabled bool `json:"enabled"`
}

type traefikResolver struct {
	ACME traefikACMEValues `json:"acme"`
}

type traefikACMEValues struct {
	Email         string                `json:"email"`
	Storage       string                `json:"storage"`
	HTTPChallenge *traefikHTTPChallenge `json:"httpChallenge,omitempty"`
	DNSChallenge  *traefikDNSChallenge  `json:"dnsChallenge,omitempty"`
}

type traefikHTTPChallenge struct {
	EntryPoint string `json:"entryPoint"`
}

type traefikDNSChallenge struct {
	Provider string `json:"provider"`
}

type traefikPersistence struct {
	Enabled bool   `json:"enabled"`
	Path    string `json:"path"`
	Size    string `json:"size"`
}

type traefikPorts struct {
	Web traefikWebPort `json:"web"`
	// Tunnel is the private network's entry point (tunnel.go), set only
	// once the private network is turned on.
	Tunnel *traefikEntryPort `json:"tunnel,omitempty"`
}

type traefikWebPort struct {
	HTTP traefikWebHTTP `json:"http"`
}

// traefikWebHTTP is the ports.<name>.http block of the Traefik chart, where
// the redirect lives since chart 34 (k3s 1.37 ships 41.x).
type traefikWebHTTP struct {
	Redirections traefikRedirections `json:"redirections"`
}

type traefikRedirections struct {
	EntryPoint traefikRedirect `json:"entryPoint"`
}

type traefikRedirect struct {
	To        string `json:"to"`
	Scheme    string `json:"scheme"`
	Permanent bool   `json:"permanent"`
}

type traefikPodSecurity struct {
	FSGroup             int64  `json:"fsGroup"`
	FSGroupChangePolicy string `json:"fsGroupChangePolicy"`
}

type helmChartConfig struct {
	APIVersion string                `json:"apiVersion"`
	Kind       string                `json:"kind"`
	Metadata   helmChartConfigMeta   `json:"metadata"`
	Spec       helmChartConfigValues `json:"spec"`
}

type helmChartConfigMeta struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

type helmChartConfigValues struct {
	ValuesContent string `json:"valuesContent"`
}

// TraefikACME returns the HelmChartConfig kube-system/traefik that makes
// k3s's bundled Traefik get Let's Encrypt certificates over HTTP-01,
// redirect http to https, and count requests per service for the gateway
// (sleeping apps). With dns (wildcard certificates on) it also defines the
// letsencrypt-dns resolver, which gets wildcard certificates over DNS-01,
// and gives Traefik the provider's token from its Secret. Only the
// Secret's name is in these settings, never the token. With guard it also
// runs the cookie guard on every route (cookieguard.go).
func TraefikACME(email string, dns *DNSChallenge, guard *CookieGuard) ([]byte, error) {
	return traefikACME(email, dns, guard, true, nil)
}

// traefikACME is TraefikACME, with the door strip only when strip is
// set: without it is the rollback when Traefik cannot load the strip.
// With tun it also has the private network's tunnel entry point
// (tunnel.go), with the same entry middlewares as websecure.
func traefikACME(email string, dns *DNSChallenge, guard *CookieGuard, strip bool, tun *traefikTunnel) ([]byte, error) {
	if err := config.ValidateEmail(email); err != nil {
		return nil, err
	}
	values := traefikValues{
		CertificatesResolvers: map[string]traefikResolver{
			ingress.Resolver: {ACME: traefikACMEValues{
				Email:         email,
				Storage:       "/data/acme.json",
				HTTPChallenge: &traefikHTTPChallenge{EntryPoint: "web"},
			}},
		},
		Persistence: traefikPersistence{Enabled: true, Path: "/data", Size: "128Mi"},
		Ports: traefikPorts{Web: traefikWebPort{HTTP: traefikWebHTTP{Redirections: traefikRedirections{
			EntryPoint: traefikRedirect{To: "websecure", Scheme: "https", Permanent: true},
		}}}},
		// fsGroup makes the volume writable for Traefik's user. Only fixing
		// ownership when the volume root does not match keeps Kubernetes
		// from re-opening acme.json's mode on every restart, which Traefik
		// refuses (it needs 600).
		PodSecurityContext: traefikPodSecurity{FSGroup: 65532, FSGroupChangePolicy: "OnRootMismatch"},
		Metrics: traefikMetrics{Prometheus: traefikPrometheus{
			EntryPoint: "metrics", AddServicesLabels: true, Buckets: TraefikDurationBuckets, Service: traefikMetricsServiceOpt{Enabled: true},
		}},
		Service: traefikService{Spec: traefikServiceSpec{ExternalTrafficPolicy: string(corev1.ServiceExternalTrafficPolicyLocal)}},
	}
	if dns != nil {
		p, err := providerOf(dns.Provider)
		if err != nil {
			return nil, err
		}
		values.CertificatesResolvers[ingress.WildcardResolver] = dnsResolver(email, p)
		addDNSStamp(&values, dns.stamp)
		values.Env = dnsEnvVars(p)
	}
	// The door strip is always on (doorstrip.go); the cookie guard with a
	// zone. Both run on the websecure entry point, the strip first.
	var entry []string
	if strip {
		addDoorStrip(&values)
		entry = append(entry, doorStripRef)
	}
	if guard != nil {
		addCookieGuard(&values)
		entry = append(entry, cookieGuardRef)
	}
	if len(entry) > 0 {
		values.AdditionalArguments = append(values.AdditionalArguments, "--entryPoints.websecure.http.middlewares="+strings.Join(entry, ","))
	}
	if tun != nil {
		addTraefikTunnel(&values, tun, entry)
	}
	return traefikHelmChartConfig(values)
}

// customTraefikNote is logged when someone else already set Traefik
// settings, which Hatchyard's apply takes over.
const customTraefikNote = "Note: Traefik already had custom settings on this machine; Hatchyard replaces the certificate settings. If you keep a traefik-config.yaml under /var/lib/rancher/k3s/server/manifests, remove it or k3s will undo this."

// ApplyTraefikACME applies TraefikACME(email) to the cluster. When the
// HelmChartConfig was already set by anyone but Hatchyard (by hand, or by
// k3s from a file in its manifests folder), log gets a note first. k3s
// itself ships no HelmChartConfig for Traefik, so any other manager means
// custom settings.
//
// With dns, the token (or the console's credential) is saved in its
// Secret first, so Traefik finds it when it restarts; when only that
// changed, Traefik is restarted to read it. The Secrets of the other
// providers, and all of them without dns, are removed.
//
// The cookie guard stays as it is when Traefik already runs this version
// of it, and is left out otherwise: turning it on, or onto a new version,
// is ApplyCookieGuard's, which checks that Traefik still routes and undoes
// it when not.
func ApplyTraefikACME(ctx context.Context, k *Kube, email string, dns *DNSChallenge, log func(string)) error {
	if log == nil {
		log = func(string) {}
	}
	data, err := TraefikACME(email, dns, nil)
	if err != nil {
		return err
	}
	// A fresh k3s answers on its API a few seconds before its Helm
	// controller registers the helm.cattle.io kinds. Give it time; when
	// the kind never comes, applySystemObject says what is missing.
	if err := k.waitForKind(ctx, schema.GroupVersion{Group: "helm.cattle.io", Version: "v1"}, "HelmChartConfig", log); err != nil {
		return err
	}
	obj := map[string]any{}
	if err := sigsyaml.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("could not read the Traefik settings: %v", err)
	}
	u := &unstructured.Unstructured{Object: obj}
	// Unread settings would look changed and restart Traefik: stop before
	// anything changes, the Secret included.
	live, err := k.readTraefikConfig(ctx, u)
	if err != nil {
		return err
	}
	tokenChanged := false
	if dns != nil {
		if tokenChanged, err = k.putDNSCredential(ctx, dns); err != nil {
			return err
		}
	}
	if managedByOthers(live) {
		log(customTraefikNote)
	}
	// The private network's entry point stays exactly as the cluster has
	// it: adding or dropping it restarts Traefik, which only
	// EnsurePrivateNetwork's turn-on may do (tunnel.go).
	tun := liveTunnel(live)
	if tun != nil {
		if u, err = traefikObject(email, dns, nil, true, tun); err != nil {
			return err
		}
	}
	// The door strip's plugin files and entry Middleware first: the
	// settings name them. Without the Helm kinds this is no k3s, which
	// the settings' own apply says.
	if _, err := k.mapper.RESTMapping(schema.GroupKind{Group: "helm.cattle.io", Kind: "HelmChartConfig"}, "v1"); err == nil {
		if err := k.applyDoorStrip(ctx); err != nil {
			return err
		}
	}
	var guard *CookieGuard
	if runsCookieGuard(live) {
		guard = &CookieGuard{}
		if u, err = traefikObject(email, dns, guard, true, tun); err != nil {
			return err
		}
	}
	// The credential's stamp on Traefik's pods: the hash of the Secret
	// they must have read. Whenever the Secret differs from what Traefik
	// last started with, the settings differ and Traefik restarts, also
	// after a run cut off between saving a credential and restarting.
	if dns != nil {
		force := tokenChanged || !sameValues(live, u)
		if dns, err = k.stampDNS(ctx, dns, live, force); err != nil {
			return err
		}
		if u, err = traefikObject(email, dns, guard, true, tun); err != nil {
			return err
		}
	}
	if sameValues(live, u) {
		// Already in effect: applying again restarts nothing. A run that was
		// cut off mid-restart may have left Traefik unsettled, so wait that
		// out too.
		if err := k.applySystemObject(ctx, u); err != nil {
			return err
		}
		if err := k.dropUnusedDNSSecrets(ctx, dns); err != nil {
			return err
		}
		log("HTTPS settings in Traefik are unchanged.")
		return k.waitTraefikSettled(ctx, log)
	}
	before := k.traefikGeneration(ctx)
	if err := k.applySystemObject(ctx, u); err != nil {
		return err
	}
	// New settings restart Traefik, and a starting Traefik asks Let's
	// Encrypt for certificates before traffic reaches it. Nothing that
	// needs a certificate may be created until the restart is over.
	log("Waiting for Traefik to restart with the new settings…")
	if err := k.waitTraefikRollout(ctx, before); err != nil {
		return err
	}
	// A provider's Secret goes once the Traefik that read it is gone.
	if err := k.dropUnusedDNSSecrets(ctx, dns); err != nil {
		return err
	}
	// A door strip Traefik cannot load takes down every route on the
	// websecure entry point, so a new or changed one is checked, and put
	// back out when it fails (doorstrip.go).
	if stripAnnotation(live) == doorstrip.Hash() {
		return nil
	}
	log("Checking that Traefik loaded the door strip…")
	err = k.waitDoorStripLoaded(ctx)
	if err == nil {
		return nil
	}
	log("Traefik did not load the door strip (" + guardSentence(err) + "); taking it out again…")
	return k.undoDoorStrip(ctx, u, email, dns, runsCookieGuard(live), tun, err)
}

const (
	traefikNamespace = "kube-system"
	traefikName      = "traefik"
	// traefikRestartWait is how long new settings get to start a restart.
	// k3s runs its Helm job within seconds; past this, the rendered chart
	// did not change and there is nothing to wait for.
	traefikRestartWait = 2 * time.Minute
	// traefikRolloutWait is how long a started restart gets to finish.
	traefikRolloutWait = 5 * time.Minute
)

// liveTraefikConfig is the cluster's copy of Hatchyard's Traefik settings,
// or nil when there is none or it cannot be read.
func (k *Kube) liveTraefikConfig(ctx context.Context, obj *unstructured.Unstructured) *unstructured.Unstructured {
	live, _ := k.readTraefikConfig(ctx, obj)
	return live
}

// readTraefikConfig is the cluster's copy of Hatchyard's Traefik
// settings: nil when there is none (or no such kind, off k3s), and an
// error when the cluster did not answer. Applying without them could
// restart Traefik for nothing, so callers stop there.
func (k *Kube) readTraefikConfig(ctx context.Context, obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	gv, err := schema.ParseGroupVersion(obj.GetAPIVersion())
	if err != nil {
		return nil, nil
	}
	mapping, err := k.mapper.RESTMapping(schema.GroupKind{Group: gv.Group, Kind: obj.GetKind()}, gv.Version)
	if err != nil {
		return nil, nil
	}
	live, err := k.dyn.Resource(mapping.Resource).Namespace(obj.GetNamespace()).Get(ctx, obj.GetName(), metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("couldn't read Traefik's current settings (%s), so nothing was changed; run the upgrade again", apiReason(err))
	}
	return live, nil
}

// sameValues reports whether live already carries obj's valuesContent.
func sameValues(live, obj *unstructured.Unstructured) bool {
	if live == nil {
		return false
	}
	have, _, _ := unstructured.NestedString(live.Object, "spec", "valuesContent")
	want, _, _ := unstructured.NestedString(obj.Object, "spec", "valuesContent")
	return have != "" && have == want
}

// traefikGeneration is the Traefik Deployment's generation, 0 when there
// is no Deployment yet.
func (k *Kube) traefikGeneration(ctx context.Context) int64 {
	d, err := k.typed.AppsV1().Deployments(traefikNamespace).Get(ctx, traefikName, metav1.GetOptions{})
	if err != nil {
		return 0
	}
	return d.Generation
}

// waitTraefikRollout waits for the Traefik Deployment to move past
// generation before and settle: every pod on the new settings, available,
// and no old pod left. When no restart starts within k.restartWait, the
// settings were already in effect and it returns nil.
func (k *Kube) waitTraefikRollout(ctx context.Context, before int64) error {
	restart := time.NewTimer(k.restartWait)
	defer restart.Stop()
	rollout := time.NewTimer(k.rolloutWait)
	defer rollout.Stop()
	t := time.NewTicker(k.poll)
	defer t.Stop()
	restarted := false
	for {
		d, err := k.typed.AppsV1().Deployments(traefikNamespace).Get(ctx, traefikName, metav1.GetOptions{})
		if err == nil {
			if d.Generation > before {
				restarted = true
			}
			if restarted && rolledOut(d) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-restart.C:
			if !restarted {
				return nil
			}
		case <-rollout.C:
			return fmt.Errorf("Traefik did not finish restarting within %s. Check it with: kubectl -n kube-system rollout status deployment/traefik", k.rolloutWait)
		case <-t.C:
		}
	}
}

// waitTraefikSettled returns at once when there is no Traefik Deployment or
// it has settled; otherwise it waits up to k.rolloutWait for it to settle.
func (k *Kube) waitTraefikSettled(ctx context.Context, log func(string)) error {
	get := func() (*appsv1.Deployment, bool) {
		d, err := k.typed.AppsV1().Deployments(traefikNamespace).Get(ctx, traefikName, metav1.GetOptions{})
		return d, err == nil
	}
	if d, ok := get(); !ok || rolledOut(d) {
		return nil
	}
	log("Waiting for Traefik to finish restarting…")
	rollout := time.NewTimer(k.rolloutWait)
	defer rollout.Stop()
	t := time.NewTicker(k.poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-rollout.C:
			return fmt.Errorf("Traefik did not finish restarting within %s. Check it with: kubectl -n kube-system rollout status deployment/traefik", k.rolloutWait)
		case <-t.C:
		}
		if d, ok := get(); ok && rolledOut(d) {
			return nil
		}
	}
}

// rolledOut reports whether d has settled on its current generation.
func rolledOut(d *appsv1.Deployment) bool {
	want := int32(1)
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	return d.Status.ObservedGeneration >= d.Generation &&
		d.Status.UpdatedReplicas == want &&
		d.Status.AvailableReplicas == want &&
		d.Status.Replicas == want
}

// helmKindWait is how long a fresh k3s gets to register the helm.cattle.io
// kinds after its API starts answering. On a quiet machine it is seconds.
const helmKindWait = 2 * time.Minute

// waitForKind polls until the cluster knows kind, resetting the mapper's
// discovery cache between looks, for up to k.kindWait. Running out of time
// is not an error here: the caller's own lookup then reports the missing
// kind. A cancelled ctx is returned as is.
func (k *Kube) waitForKind(ctx context.Context, gv schema.GroupVersion, kind string, log func(string)) error {
	gk := schema.GroupKind{Group: gv.Group, Kind: kind}
	if _, err := k.mapper.RESTMapping(gk, gv.Version); err == nil {
		return nil
	}
	log("Waiting for Kubernetes to finish starting…")
	deadline := time.NewTimer(k.kindWait)
	defer deadline.Stop()
	t := time.NewTicker(k.poll)
	defer t.Stop()
	for {
		if r, ok := k.mapper.(interface{ Reset() }); ok {
			r.Reset()
		}
		if _, err := k.mapper.RESTMapping(gk, gv.Version); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return nil
		case <-t.C:
		}
	}
}

// managedByOthers reports whether live has a field manager other than
// Hatchyard. A missing object reports false: this only decides whether to
// print a note.
func managedByOthers(live *unstructured.Unstructured) bool {
	if live == nil {
		return false
	}
	for _, m := range live.GetManagedFields() {
		if m.Manager != fieldManager {
			return true
		}
	}
	return false
}

// applySystemObject applies one fixed object that Hatchyard itself builds,
// such as the Traefik settings in kube-system. It skips the bundle
// namespace allow-list on purpose, so it must never be given anything that
// came from a bundle or from the user.
func (k *Kube) applySystemObject(ctx context.Context, obj *unstructured.Unstructured) error {
	gv, err := schema.ParseGroupVersion(obj.GetAPIVersion())
	if err != nil {
		return fmt.Errorf("%s/%s has an apiVersion Hatchyard cannot read: %q", obj.GetKind(), obj.GetName(), obj.GetAPIVersion())
	}
	mapping, err := k.mapper.RESTMapping(schema.GroupKind{Group: gv.Group, Kind: obj.GetKind()}, gv.Version)
	if err != nil {
		if gv.Group == "helm.cattle.io" {
			return fmt.Errorf("This cluster has no %s kind, which k3s provides. Hatchyard sets up HTTPS through the Traefik that comes with k3s, so it needs a k3s cluster.", obj.GetKind())
		}
		return fmt.Errorf("this cluster does not know the kind %s (apiVersion %s), needed for %s", obj.GetKind(), obj.GetAPIVersion(), obj.GetName())
	}
	if mapping.Scope.Name() != meta.RESTScopeNameNamespace && obj.GetNamespace() != "" {
		obj.SetNamespace("")
	}
	return k.applyOne(ctx, planned{obj: obj, mapping: mapping})
}
