package cluster

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/hatch-work/hatchyard/internal/config"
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

// k3sReadyTimeout bounds the wait for a freshly installed k3s to answer.
const k3sReadyTimeout = 3 * time.Minute

var errK3sChecksum = errors.New("The k3s installer did not match the expected checksum, so it was not run.")

var errNeedRoot = errors.New("hatchyard up needs to run as root to install Kubernetes (try: sudo hatchyard up …)")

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
	cmd.Env = []string{
		"INSTALL_K3S_VERSION=" + K3sVersion,
		"PATH=" + k3sPath,
	}
	return cmd
}

func runK3sScript(ctx context.Context, path string, log func(string)) error {
	return streamCommand(k3sCommand(ctx, path), log)
}

// streamCommand runs cmd and sends each line of its stdout and stderr to
// log as it arrives.
func streamCommand(cmd *exec.Cmd, log func(string)) error {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	pump := func(r io.Reader) {
		defer wg.Done()
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 1<<20)
		for sc.Scan() {
			mu.Lock()
			log(sc.Text())
			mu.Unlock()
		}
		// Keep draining after an over-long line so the process never blocks.
		_, _ = io.Copy(io.Discard, r)
	}
	wg.Add(2)
	go pump(stdout)
	go pump(stderr)
	wg.Wait()
	return cmd.Wait()
}

// k3sSetup decides whether k3s must be installed, installs it, and waits
// for it. Its fields are the machine it runs on.
type k3sSetup struct {
	kubeconfig string
	exists     func(string) bool
	// connect reports whether the API in the kubeconfig answers.
	connect      func(kubeconfig string) error
	geteuid      func() int
	install      func(ctx context.Context, log func(string)) error
	readyTimeout time.Duration
	poll         time.Duration
}

func newK3sSetup() *k3sSetup {
	return &k3sSetup{
		kubeconfig: k3sKubeconfig,
		exists:     fileExists,
		connect: func(p string) error {
			_, _, err := Connect(p)
			return err
		},
		geteuid:      os.Geteuid,
		install:      newK3sInstaller().install,
		readyTimeout: k3sReadyTimeout,
		poll:         2 * time.Second,
	}
}

func (s *k3sSetup) running() bool {
	return s.exists(s.kubeconfig) && s.connect(s.kubeconfig) == nil
}

// ensure returns the k3s kubeconfig, installing k3s first unless it is
// already running.
func (s *k3sSetup) ensure(ctx context.Context, log func(string)) (string, error) {
	if log == nil {
		log = func(string) {}
	}
	if s.running() {
		log("Kubernetes (k3s) is already running on this machine.")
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
		return "", err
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
			return fmt.Errorf("k3s was installed, but it did not start answering within %s. Check it with: systemctl status k3s", s.readyTimeout)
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
}

type traefikResolver struct {
	ACME traefikACMEValues `json:"acme"`
}

type traefikACMEValues struct {
	Email         string               `json:"email"`
	Storage       string               `json:"storage"`
	HTTPChallenge traefikHTTPChallenge `json:"httpChallenge"`
}

type traefikHTTPChallenge struct {
	EntryPoint string `json:"entryPoint"`
}

type traefikPersistence struct {
	Enabled bool   `json:"enabled"`
	Path    string `json:"path"`
	Size    string `json:"size"`
}

type traefikPorts struct {
	Web traefikWebPort `json:"web"`
}

type traefikWebPort struct {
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
// k3s's bundled Traefik get Let's Encrypt certificates over HTTP-01 and
// redirect http to https.
func TraefikACME(email string) ([]byte, error) {
	if err := config.ValidateEmail(email); err != nil {
		return nil, err
	}
	values := traefikValues{
		CertificatesResolvers: map[string]traefikResolver{
			"letsencrypt": {ACME: traefikACMEValues{
				Email:         email,
				Storage:       "/data/acme.json",
				HTTPChallenge: traefikHTTPChallenge{EntryPoint: "web"},
			}},
		},
		Persistence: traefikPersistence{Enabled: true, Path: "/data", Size: "128Mi"},
		Ports: traefikPorts{Web: traefikWebPort{Redirections: traefikRedirections{
			EntryPoint: traefikRedirect{To: "websecure", Scheme: "https", Permanent: true},
		}}},
		// fsGroup makes the volume writable for Traefik's user. Only fixing
		// ownership when the volume root does not match keeps Kubernetes
		// from re-opening acme.json's mode on every restart, which Traefik
		// refuses (it needs 600).
		PodSecurityContext: traefikPodSecurity{FSGroup: 65532, FSGroupChangePolicy: "OnRootMismatch"},
	}
	vc, err := sigsyaml.Marshal(values)
	if err != nil {
		return nil, fmt.Errorf("could not build the Traefik settings: %v", err)
	}
	out, err := sigsyaml.Marshal(helmChartConfig{
		APIVersion: "helm.cattle.io/v1",
		Kind:       "HelmChartConfig",
		Metadata:   helmChartConfigMeta{Name: "traefik", Namespace: "kube-system"},
		Spec:       helmChartConfigValues{ValuesContent: string(vc)},
	})
	if err != nil {
		return nil, fmt.Errorf("could not build the Traefik settings: %v", err)
	}
	return out, nil
}

// ApplyTraefikACME applies TraefikACME(email) to the cluster.
func ApplyTraefikACME(ctx context.Context, k *Kube, email string) error {
	data, err := TraefikACME(email)
	if err != nil {
		return err
	}
	obj := map[string]any{}
	if err := sigsyaml.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("could not read the Traefik settings: %v", err)
	}
	return k.applySystemObject(ctx, &unstructured.Unstructured{Object: obj})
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
