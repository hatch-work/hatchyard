package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"
	sigsyaml "sigs.k8s.io/yaml"
)

// dig walks nested maps along path.
func dig(t *testing.T, m map[string]any, path ...string) any {
	t.Helper()
	var cur any = m
	for i, p := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("%s is not a map", strings.Join(path[:i], "."))
		}
		cur, ok = mm[p]
		if !ok {
			t.Fatalf("%s is missing", strings.Join(path[:i+1], "."))
		}
	}
	return cur
}

func TestTraefikACMEIsStructured(t *testing.T) {
	out, err := TraefikACME("a@b.com", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := sigsyaml.Unmarshal(out, &obj); err != nil {
		t.Fatalf("output is not YAML: %v\n%s", err, out)
	}
	if obj["apiVersion"] != "helm.cattle.io/v1" || obj["kind"] != "HelmChartConfig" {
		t.Fatalf("wrong kind: %v %v", obj["apiVersion"], obj["kind"])
	}
	if dig(t, obj, "metadata", "name") != "traefik" || dig(t, obj, "metadata", "namespace") != "kube-system" {
		t.Fatalf("wrong name or namespace: %v", obj["metadata"])
	}
	vc, ok := dig(t, obj, "spec", "valuesContent").(string)
	if !ok {
		t.Fatal("spec.valuesContent is not a string")
	}
	var v map[string]any
	if err := sigsyaml.Unmarshal([]byte(vc), &v); err != nil {
		t.Fatalf("valuesContent is not YAML: %v\n%s", err, vc)
	}
	checks := []struct {
		path []string
		want any
	}{
		{[]string{"certificatesResolvers", "letsencrypt", "acme", "email"}, "a@b.com"},
		{[]string{"certificatesResolvers", "letsencrypt", "acme", "storage"}, "/data/acme.json"},
		{[]string{"certificatesResolvers", "letsencrypt", "acme", "httpChallenge", "entryPoint"}, "web"},
		{[]string{"persistence", "enabled"}, true},
		{[]string{"persistence", "path"}, "/data"},
		{[]string{"persistence", "size"}, "128Mi"},
		{[]string{"ports", "web", "http", "redirections", "entryPoint", "to"}, "websecure"},
		{[]string{"ports", "web", "http", "redirections", "entryPoint", "scheme"}, "https"},
		{[]string{"ports", "web", "http", "redirections", "entryPoint", "permanent"}, true},
		{[]string{"podSecurityContext", "fsGroup"}, float64(65532)},
		{[]string{"metrics", "prometheus", "entryPoint"}, "metrics"},
		{[]string{"metrics", "prometheus", "addServicesLabels"}, true},
		{[]string{"metrics", "prometheus", "service", "enabled"}, true},
		{[]string{"metrics", "prometheus", "buckets"}, "0.005,0.01,0.025,0.05,0.1,0.25,0.5,1,2.5,5,10"},
		// The client's own address reaches Traefik, for apps' allow lists.
		{[]string{"service", "spec", "externalTrafficPolicy"}, "Local"},
	}
	for _, c := range checks {
		if got := dig(t, v, c.path...); got != c.want {
			t.Errorf("%s = %v, want %v", strings.Join(c.path, "."), got, c.want)
		}
	}
}

func TestTraefikACMERejectsBadEmail(t *testing.T) {
	for _, e := range []string{"", "not-an-email", "a@b.com\n  storage: /tmp/x", "Me <a@b.com>"} {
		if _, err := TraefikACME(e, nil, nil); err == nil {
			t.Errorf("TraefikACME(%q) gave no error", e)
		}
	}
}

// scriptServer serves body at /install.sh over TLS.
func scriptServer(t *testing.T, body []byte) (string, *http.Client) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/install.sh" {
			http.NotFound(w, r)
			return
		}
		w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/install.sh", srv.Client()
}

// recordingRun is an installer runner that records what it was asked to run.
type recordingRun struct {
	calls   int
	path    string
	content []byte
	mode    os.FileMode
}

func (r *recordingRun) run(ctx context.Context, path string, log func(string)) error {
	r.calls++
	r.path = path
	r.content, _ = os.ReadFile(path)
	if st, err := os.Stat(path); err == nil {
		r.mode = st.Mode().Perm()
	}
	return nil
}

func emptyDir(t *testing.T, dir string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		t.Fatalf("temp folder is not empty afterwards: %v", ents)
	}
}

func TestEnsureK3sScriptChecksum(t *testing.T) {
	good := []byte("#!/bin/sh\necho the real installer\n")
	u, client := scriptServer(t, []byte("#!/bin/sh\necho something else\n"))
	rec := &recordingRun{}
	dir := t.TempDir()
	in := &k3sInstaller{url: u, sha256: sha256Hex(good), client: client, run: rec.run, tmpDir: dir}
	err := in.install(context.Background(), func(string) {})
	if err == nil || err.Error() != "The k3s installer did not match the expected checksum, so it was not run." {
		t.Fatalf("err = %v", err)
	}
	if rec.calls != 0 {
		t.Fatalf("the script ran %d times", rec.calls)
	}
	emptyDir(t, dir)
}

func TestK3sInstallerRunsVerifiedScript(t *testing.T) {
	good := []byte("#!/bin/sh\necho the real installer\n")
	u, client := scriptServer(t, good)
	rec := &recordingRun{}
	dir := t.TempDir()
	in := &k3sInstaller{url: u, sha256: sha256Hex(good), client: client, run: rec.run, tmpDir: dir}
	if err := in.install(context.Background(), func(string) {}); err != nil {
		t.Fatal(err)
	}
	if rec.calls != 1 {
		t.Fatalf("the script ran %d times, want 1", rec.calls)
	}
	if !bytes.Equal(rec.content, good) {
		t.Fatalf("ran %q, want %q", rec.content, good)
	}
	if runtime.GOOS != "windows" && rec.mode != 0o700 {
		t.Fatalf("script mode = %o, want 700", rec.mode)
	}
	emptyDir(t, dir)
}

func TestK3sInstallerRunFailureRemovesScript(t *testing.T) {
	good := []byte("#!/bin/sh\nexit 1\n")
	u, client := scriptServer(t, good)
	dir := t.TempDir()
	in := &k3sInstaller{url: u, sha256: sha256Hex(good), client: client, tmpDir: dir,
		run: func(context.Context, string, func(string)) error { return errors.New("exit status 1") }}
	err := in.install(context.Background(), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "exit status 1") {
		t.Fatalf("err = %v", err)
	}
	emptyDir(t, dir)
}

func TestK3sInstallerRefusesNonHTTPS(t *testing.T) {
	rec := &recordingRun{}
	in := &k3sInstaller{url: "http://example.com/install.sh", sha256: "00", run: rec.run, tmpDir: t.TempDir()}
	err := in.install(context.Background(), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "not an https address") {
		t.Fatalf("err = %v", err)
	}
	if rec.calls != 0 {
		t.Fatal("the script ran")
	}
}

func TestK3sInstallerSizeCap(t *testing.T) {
	big := bytes.Repeat([]byte("#"), 100)
	u, client := scriptServer(t, big)
	rec := &recordingRun{}
	in := &k3sInstaller{url: u, sha256: sha256Hex(big), client: client, run: rec.run, tmpDir: t.TempDir(), maxBytes: 50}
	err := in.install(context.Background(), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("err = %v", err)
	}
	if rec.calls != 0 {
		t.Fatal("the script ran")
	}
}

func TestK3sDefaults(t *testing.T) {
	if K3sVersion != "v1.37.2+k3s1" {
		t.Fatalf("K3sVersion = %s", K3sVersion)
	}
	in := newK3sInstaller()
	if in.url != "https://raw.githubusercontent.com/k3s-io/k3s/v1.37.2%2Bk3s1/install.sh" {
		t.Fatalf("url = %s", in.url)
	}
	if len(in.sha256) != 64 || in.sha256 != k3sScriptSHA256 {
		t.Fatalf("sha256 = %s", in.sha256)
	}
	if in.run == nil {
		t.Fatal("no runner")
	}
}

func TestK3sCommandIsFixed(t *testing.T) {
	cmd := k3sCommand(context.Background(), "/tmp/k3s-install-1.sh")
	if !reflect.DeepEqual(cmd.Args, []string{"/bin/sh", "/tmp/k3s-install-1.sh"}) {
		t.Fatalf("args = %v", cmd.Args)
	}
	if cmd.WaitDelay != 10*time.Second {
		t.Fatalf("WaitDelay = %s, want 10s", cmd.WaitDelay)
	}
	if len(cmd.Env) < 2 || cmd.Env[0] != "INSTALL_K3S_VERSION=v1.37.2+k3s1" ||
		cmd.Env[1] != "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" {
		t.Fatalf("env = %v", cmd.Env)
	}
	// Whatever the parent has, only the proxy settings may follow.
	allowed := map[string]bool{
		"HTTPS_PROXY": true, "HTTP_PROXY": true, "NO_PROXY": true,
		"https_proxy": true, "http_proxy": true, "no_proxy": true,
	}
	for _, kv := range cmd.Env[2:] {
		k, _, _ := strings.Cut(kv, "=")
		if !allowed[k] {
			t.Fatalf("env passes through %s: %v", k, cmd.Env)
		}
	}
}

func TestK3sEnvPassesOnlyProxies(t *testing.T) {
	parent := map[string]string{
		"HTTPS_PROXY":      "http://proxy:3128",
		"no_proxy":         "localhost,10.0.0.0/8",
		"HOME":             "/root",
		"KUBECONFIG":       "/tmp/evil",
		"INSTALL_K3S_EXEC": "--disable traefik",
		"PATH":             "/tmp/evil",
	}
	lookup := func(k string) (string, bool) { v, ok := parent[k]; return v, ok }
	want := []string{
		"INSTALL_K3S_VERSION=v1.37.2+k3s1",
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HTTPS_PROXY=http://proxy:3128",
		"no_proxy=localhost,10.0.0.0/8",
	}
	if got := k3sEnv(lookup); !reflect.DeepEqual(got, want) {
		t.Fatalf("env = %v, want %v", got, want)
	}
}

// TestStreamHelper is not a real test: streamCommand's test runs the test
// binary with HATCHYARD_STREAM_HELPER set, and this prints known lines.
func TestStreamHelper(t *testing.T) {
	if os.Getenv("HATCHYARD_STREAM_HELPER") != "1" {
		return
	}
	fmt.Fprintln(os.Stdout, "out one")
	fmt.Fprintln(os.Stderr, "err one")
	fmt.Fprintln(os.Stdout, "out two")
	os.Exit(0)
}

func TestStreamCommandLogsBothStreams(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestStreamHelper$")
	cmd.Env = append(os.Environ(), "HATCHYARD_STREAM_HELPER=1")
	var mu sync.Mutex
	var lines []string
	err := streamCommand(cmd, func(s string) {
		mu.Lock()
		lines = append(lines, s)
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(lines, "|")
	for _, w := range []string{"out one", "err one", "out two"} {
		if !strings.Contains(got, w) {
			t.Fatalf("logged %q, missing %q", got, w)
		}
	}
}

// fakeSetup returns a k3sSetup whose machine is described by the fields.
type fakeMachine struct {
	// installed: the k3s binary or a k3s systemd unit is present.
	installed bool
	// unreadable: the kubeconfig exists but this user cannot read it.
	unreadable bool
	exists     bool
	answers    bool
	euid       int
	installs   int
	installErr error
	// installMakesCluster makes the kubeconfig appear and the API answer
	// after install.
	installMakesCluster bool
}

func (m *fakeMachine) setup() *k3sSetup {
	return &k3sSetup{
		kubeconfig: "/etc/rancher/k3s/k3s.yaml",
		exists:     func(string) bool { return m.exists },
		connect: func(string) error {
			if m.answers {
				return nil
			}
			return errors.New("connection refused")
		},
		geteuid:   func() int { return m.euid },
		installed: func() bool { return m.installed },
		readable:  func(string) bool { return !m.unreadable },
		install: func(context.Context, func(string)) error {
			m.installs++
			if m.installErr != nil {
				return m.installErr
			}
			if m.installMakesCluster {
				m.exists, m.answers = true, true
			}
			return nil
		},
		readyTimeout: 50 * time.Millisecond,
		poll:         time.Millisecond,
	}
}

func TestEnsureK3sAlreadyRunning(t *testing.T) {
	m := &fakeMachine{exists: true, answers: true, euid: 1000}
	var logs []string
	path, err := m.setup().ensure(context.Background(), func(s string) { logs = append(logs, s) })
	if err != nil {
		t.Fatal(err)
	}
	if path != "/etc/rancher/k3s/k3s.yaml" {
		t.Fatalf("path = %s", path)
	}
	if m.installs != 0 {
		t.Fatal("installed although k3s was running")
	}
	if len(logs) != 1 || logs[0] != "Kubernetes (k3s) is already running on this machine." {
		t.Fatalf("logs = %q", logs)
	}
}

func TestEnsureK3sNeedsRoot(t *testing.T) {
	m := &fakeMachine{euid: 1000}
	_, err := m.setup().ensure(context.Background(), func(string) {})
	if err == nil || err.Error() != "hatchyard up needs to run as root to install Kubernetes (try: sudo hatchyard up …)" {
		t.Fatalf("err = %v", err)
	}
	if m.installs != 0 {
		t.Fatal("installed without root")
	}
}

func TestEnsureK3sInstallsAndWaits(t *testing.T) {
	m := &fakeMachine{euid: 0, installMakesCluster: true}
	path, err := m.setup().ensure(context.Background(), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if path != "/etc/rancher/k3s/k3s.yaml" || m.installs != 1 {
		t.Fatalf("path = %s, installs = %d", path, m.installs)
	}
}

func TestEnsureK3sInstallFails(t *testing.T) {
	m := &fakeMachine{euid: 0, installErr: errors.New("The k3s installer did not match the expected checksum, so it was not run.")}
	_, err := m.setup().ensure(context.Background(), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("err = %v", err)
	}
}

const notAnswering = "k3s is installed on this machine but is not answering. Check it with: systemctl status k3s. If this machine is a k3s agent, pass --kubeconfig for the server."

func TestEnsureK3sInstalledNotAnsweringIsNotReinstalled(t *testing.T) {
	m := &fakeMachine{installed: true, exists: true, euid: 0}
	var logs []string
	_, err := m.setup().ensure(context.Background(), func(s string) { logs = append(logs, s) })
	if err == nil || err.Error() != notAnswering {
		t.Fatalf("err = %v", err)
	}
	if m.installs != 0 {
		t.Fatalf("reinstalled an existing k3s (%d installs)", m.installs)
	}
	if len(logs) == 0 || logs[0] != "Kubernetes (k3s) is installed; waiting for it to answer..." {
		t.Fatalf("logs = %q", logs)
	}
}

func TestEnsureK3sInstalledStartsAnswering(t *testing.T) {
	m := &fakeMachine{installed: true, exists: true, euid: 0}
	s := m.setup()
	calls := 0
	s.connect = func(string) error {
		calls++
		if calls < 3 {
			return errors.New("connection refused")
		}
		return nil
	}
	path, err := s.ensure(context.Background(), func(string) {})
	if err != nil || path != "/etc/rancher/k3s/k3s.yaml" {
		t.Fatalf("path = %q, err = %v", path, err)
	}
	if m.installs != 0 {
		t.Fatal("reinstalled an existing k3s")
	}
}

func TestEnsureK3sInstalledWithoutKubeconfig(t *testing.T) {
	m := &fakeMachine{installed: true, exists: false, euid: 0}
	_, err := m.setup().ensure(context.Background(), func(string) {})
	if err == nil || err.Error() != notAnswering {
		t.Fatalf("err = %v", err)
	}
	if m.installs != 0 {
		t.Fatal("reinstalled an existing k3s (agent node)")
	}
}

func TestEnsureK3sKubeconfigOnlyRoot(t *testing.T) {
	m := &fakeMachine{installed: true, exists: true, unreadable: true, euid: 1000}
	_, err := m.setup().ensure(context.Background(), func(string) {})
	want := "Kubernetes (k3s) is installed, but its settings file /etc/rancher/k3s/k3s.yaml can only be read by root (try: sudo hatchyard up ...)."
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v", err)
	}
	if m.installs != 0 {
		t.Fatal("installed")
	}
}

func TestK3sInstalledDetection(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "k3s")
	units := filepath.Join(dir, "systemd")
	if err := os.MkdirAll(units, 0o755); err != nil {
		t.Fatal(err)
	}
	if k3sInstalled(bin, units) {
		t.Fatal("nothing there, but reported installed")
	}
	if err := os.WriteFile(filepath.Join(units, "k3s-agent.service"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !k3sInstalled(bin, units) {
		t.Fatal("k3s-agent.service not seen")
	}
	if err := os.Remove(filepath.Join(units, "k3s-agent.service")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if !k3sInstalled(bin, units) {
		t.Fatal("k3s binary not seen")
	}
}

func TestEnsureK3sNeverAnswers(t *testing.T) {
	m := &fakeMachine{euid: 0}
	_, err := m.setup().ensure(context.Background(), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "did not start answering") {
		t.Fatalf("err = %v", err)
	}
}

func traefikHarness(t *testing.T, withKind bool) *harness {
	h := newHarness(t)
	m := testMapper().(*meta.DefaultRESTMapper)
	if withKind {
		m.Add(schema.GroupVersionKind{Group: "helm.cattle.io", Version: "v1", Kind: "HelmChartConfig"}, meta.RESTScopeNamespace)
		m.Add(schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"}, meta.RESTScopeNamespace)
	}
	h.kube.mapper = m
	return h
}

func TestApplyTraefikACME(t *testing.T) {
	h := traefikHarness(t, true)
	var logs []string
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	for _, l := range logs {
		if strings.Contains(l, "own Traefik settings") {
			t.Fatalf("logged %q for a fresh cluster", logs)
		}
	}
	got := h.applies()
	if len(got) != 1 {
		t.Fatalf("applied %d objects, want 1", len(got))
	}
	a := got[0]
	if a.Resource != "helmchartconfigs" || a.Namespace != "kube-system" || a.Name != "traefik" {
		t.Fatalf("applied %s %s/%s", a.Resource, a.Namespace, a.Name)
	}
	if a.PatchType != types.ApplyPatchType || a.Opts.FieldManager != "hatchyard" || a.Opts.Force == nil || !*a.Opts.Force {
		t.Fatalf("patch type %s, opts %+v", a.PatchType, a.Opts)
	}
	vc, _ := dig(t, a.Body, "spec", "valuesContent").(string)
	if !strings.Contains(vc, "a@b.com") {
		t.Fatalf("valuesContent has no email: %s", vc)
	}
}

func TestApplyTraefikACMEBadEmail(t *testing.T) {
	h := traefikHarness(t, true)
	if err := ApplyTraefikACME(context.Background(), h.kube, "nope", nil, func(string) {}); err == nil {
		t.Fatal("no error")
	}
	if len(h.applies()) != 0 {
		t.Fatal("applied something")
	}
}

func TestApplyTraefikACMENotK3s(t *testing.T) {
	h := traefikHarness(t, false)
	h.kube.poll = time.Millisecond
	h.kube.kindWait = 5 * time.Millisecond
	var logs []string
	err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, func(s string) { logs = append(logs, s) })
	if err == nil || !strings.Contains(err.Error(), "k3s") {
		t.Fatalf("err = %v", err)
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "Waiting") {
		t.Fatalf("logs = %q, want one waiting line", logs)
	}
}

// existingTraefikConfig makes the fake cluster answer a get of
// kube-system/traefik with an object managed by managers, or with err.
func existingTraefikConfig(h *harness, err error, managers ...string) {
	h.dyn.PrependReactor("get", "helmchartconfigs", func(a k8stesting.Action) (bool, k8sruntime.Object, error) {
		if err != nil {
			return true, nil, err
		}
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("helm.cattle.io/v1")
		u.SetKind("HelmChartConfig")
		u.SetNamespace("kube-system")
		u.SetName("traefik")
		var mf []metav1.ManagedFieldsEntry
		for _, m := range managers {
			mf = append(mf, metav1.ManagedFieldsEntry{Manager: m, Operation: metav1.ManagedFieldsOperationApply})
		}
		u.SetManagedFields(mf)
		return true, u, nil
	})
}

// Settings that cannot be read would look changed and restart Traefik:
// every step that applies them stops first, in plain words, and changes
// nothing, not even the DNS Secret.
func TestTraefikStepsStopWhenSettingsUnread(t *testing.T) {
	ctx := context.Background()
	want := "couldn't read Traefik's current settings (forbidden), so nothing was changed; run the upgrade again"
	steps := map[string]func(h *harness) error{
		"ApplyTraefikACME": func(h *harness) error {
			return ApplyTraefikACME(ctx, h.kube, "a@b.com", testDNS(), nil)
		},
		"ApplyCookieGuard": func(h *harness) error {
			return ApplyCookieGuard(ctx, h.kube, "a@b.com", nil, &CookieGuard{Zone: "example.com"}, nil, nil)
		},
	}
	for name, step := range steps {
		t.Run(name, func(t *testing.T) {
			h := dnsHarness(t)
			existingTraefikConfig(h, errors.New("forbidden"))
			if err := step(h); err == nil || err.Error() != want {
				t.Fatalf("err %v", err)
			}
			if n := len(h.allApplies()); n != 0 {
				t.Fatalf("applied %d objects", n)
			}
			if _, err := h.typed.CoreV1().Secrets("kube-system").Get(ctx, "traefik-dns-token", metav1.GetOptions{}); err == nil {
				t.Fatal("saved the DNS token anyway")
			}
		})
	}
}

func TestApplyTraefikACMENotesCustomSettings(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		managers []string
		note     bool
	}{
		{"not there", apierrors.NewNotFound(schema.GroupResource{Group: "helm.cattle.io", Resource: "helmchartconfigs"}, "traefik"), nil, false},
		{"ours", nil, []string{"hatchyard"}, false},
		{"k3s deploy controller", nil, []string{"deploy@server-1"}, true},
		{"edited by hand", nil, []string{"hatchyard", "kubectl-edit"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := traefikHarness(t, true)
			existingTraefikConfig(h, c.err, c.managers...)
			var logs []string
			if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, func(s string) { logs = append(logs, s) }); err != nil {
				t.Fatal(err)
			}
			if len(h.applies()) != 1 {
				t.Fatal("did not apply")
			}
			noted := false
			for _, l := range logs {
				if l == customTraefikNote {
					noted = true
				}
			}
			if noted != c.note {
				t.Fatalf("logs = %q, want note %v", logs, c.note)
			}
		})
	}
}

// lateMapper is a fresh k3s whose Helm controller has not registered the
// helm.cattle.io kinds yet: it learns them only after Reset has been called
// missesLeft times.
type lateMapper struct {
	*meta.DefaultRESTMapper
	missesLeft int
	resets     int
}

func (m *lateMapper) Reset() {
	m.resets++
	if m.missesLeft > 0 {
		m.missesLeft--
	}
	if m.missesLeft == 0 {
		m.DefaultRESTMapper.Add(schema.GroupVersionKind{Group: "helm.cattle.io", Version: "v1", Kind: "HelmChartConfig"}, meta.RESTScopeNamespace)
		m.DefaultRESTMapper.Add(schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"}, meta.RESTScopeNamespace)
	}
}

func TestApplyTraefikACMEWaitsForK3sHelmKind(t *testing.T) {
	h := newHarness(t)
	m := &lateMapper{DefaultRESTMapper: testMapper().(*meta.DefaultRESTMapper), missesLeft: 3}
	h.kube.mapper = m
	h.kube.poll = time.Millisecond
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, func(string) {}); err != nil {
		t.Fatalf("a k3s whose Helm kinds arrive a moment late: %v", err)
	}
	if m.resets < 3 {
		t.Fatalf("mapper reset %d times, want at least 3", m.resets)
	}
	if got := h.applies(); len(got) != 1 {
		t.Fatalf("applied %d objects, want 1", len(got))
	}
}

// traefikDeployment is kube-system/traefik as the Deployment reports it.
func traefikDeployment(gen, observed int64, replicas, updated, available int32) *appsv1.Deployment {
	one := int32(1)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "traefik", Namespace: "kube-system", Generation: gen},
		Spec:       appsv1.DeploymentSpec{Replicas: &one},
		Status:     appsv1.DeploymentStatus{ObservedGeneration: observed, Replicas: replicas, UpdatedReplicas: updated, AvailableReplicas: available},
	}
}

// traefikRestarts answers each look at the Traefik Deployment with the next
// of states, then keeps answering the last one. It returns the look counter.
func traefikRestarts(h *harness, states ...*appsv1.Deployment) *int32 {
	var n int32
	h.typed.PrependReactor("get", "deployments", func(a k8stesting.Action) (bool, k8sruntime.Object, error) {
		i := int(atomic.AddInt32(&n, 1)) - 1
		if i >= len(states) {
			i = len(states) - 1
		}
		return true, states[i], nil
	})
	return &n
}

// existingTraefikValues makes the fake cluster answer a get of
// kube-system/traefik with Hatchyard's own object holding valuesContent.
func existingTraefikValues(h *harness, valuesContent string) {
	h.dyn.PrependReactor("get", "helmchartconfigs", func(a k8stesting.Action) (bool, k8sruntime.Object, error) {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("helm.cattle.io/v1")
		u.SetKind("HelmChartConfig")
		u.SetNamespace("kube-system")
		u.SetName("traefik")
		u.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: fieldManager, Operation: metav1.ManagedFieldsOperationApply}})
		u.Object["spec"] = map[string]any{"valuesContent": valuesContent}
		return true, u, nil
	})
}

// Seen live: Traefik asks Let's Encrypt for a certificate the moment it
// starts, before traffic reaches the new pod, so an Ingress made while
// Traefik restarts gets no certificate. ApplyTraefikACME must not return
// until the restart it caused is over and the old pod is gone.
func TestApplyTraefikACMEWaitsForTraefikRestart(t *testing.T) {
	h := traefikHarness(t, true)
	n := traefikRestarts(h,
		traefikDeployment(1, 1, 1, 1, 1), // before the apply: settled on the old settings
		traefikDeployment(1, 1, 1, 1, 1), // the Helm job has not run yet
		traefikDeployment(2, 1, 1, 1, 1), // new settings, not observed yet
		traefikDeployment(2, 2, 2, 1, 1), // new pod up, old pod still there
		traefikDeployment(2, 2, 1, 1, 1), // settled
	)
	var logs []string
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(n); got < 5 {
		t.Fatalf("looked at the Deployment %d times, want at least 5: it must wait until the old pod is gone", got)
	}
	if len(logs) != 2 || !strings.Contains(logs[0], "Traefik") || !strings.Contains(logs[1], "door strip") {
		t.Fatalf("logs = %q, want a line about waiting for Traefik, then the strip's check", logs)
	}
	if len(h.applies()) != 1 {
		t.Fatalf("applied %d objects, want 1", len(h.applies()))
	}
}

func TestApplyTraefikACMESkipsWaitWhenUnchanged(t *testing.T) {
	h := traefikHarness(t, true)
	data, err := TraefikACME("a@b.com", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := sigsyaml.Unmarshal(data, &obj); err != nil {
		t.Fatal(err)
	}
	existingTraefikValues(h, obj["spec"].(map[string]any)["valuesContent"].(string))
	n := traefikRestarts(h, traefikDeployment(1, 1, 1, 1, 1))
	var logs []string
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(n); got != 1 {
		t.Fatalf("looked at the Deployment %d times for settings already in effect, want one look at a settled Deployment", got)
	}
	if len(logs) != 1 || logs[0] != "HTTPS settings in Traefik are unchanged." {
		t.Fatalf("logs = %q for a rerun with the same settings", logs)
	}
}

func TestApplyTraefikACMERolloutTimeout(t *testing.T) {
	h := traefikHarness(t, true)
	traefikRestarts(h, traefikDeployment(1, 1, 1, 1, 1), traefikDeployment(2, 2, 2, 1, 1))
	err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "rollout status") {
		t.Fatalf("err = %v", err)
	}
}

func TestApplyTraefikACMENoRestartHappens(t *testing.T) {
	// The settings changed on paper but Traefik never restarts (the chart
	// rendered the same): carry on after restartWait, without an error.
	h := traefikHarness(t, true)
	traefikRestarts(h, traefikDeployment(1, 1, 1, 1, 1))
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, func(string) {}); err != nil {
		t.Fatal(err)
	}
}

// sameTraefikValues makes the fake cluster hold the settings ApplyTraefikACME
// would apply for a@b.com.
func sameTraefikValues(t *testing.T, h *harness) {
	t.Helper()
	data, err := TraefikACME("a@b.com", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := sigsyaml.Unmarshal(data, &obj); err != nil {
		t.Fatal(err)
	}
	existingTraefikValues(h, obj["spec"].(map[string]any)["valuesContent"].(string))
}

// A run cut off mid-restart leaves the values in place and Traefik
// unsettled; the rerun must wait for it.
func TestApplyTraefikACMESameValuesWaitsForUnsettledRollout(t *testing.T) {
	h := traefikHarness(t, true)
	sameTraefikValues(t, h)
	n := traefikRestarts(h,
		traefikDeployment(2, 2, 2, 1, 1), // new pod up, old pod still there
		traefikDeployment(2, 2, 1, 1, 1), // settled
	)
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(n); got < 2 {
		t.Fatalf("looked at the Deployment %d times, want at least 2: it must wait until settled", got)
	}
	if len(h.applies()) != 1 {
		t.Fatalf("applied %d objects, want 1", len(h.applies()))
	}
}

func TestApplyTraefikACMESameValuesSettledReturnsAtOnce(t *testing.T) {
	h := traefikHarness(t, true)
	sameTraefikValues(t, h)
	n := traefikRestarts(h, traefikDeployment(1, 1, 1, 1, 1))
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(n); got != 1 {
		t.Fatalf("looked at the Deployment %d times, want 1", got)
	}
}
