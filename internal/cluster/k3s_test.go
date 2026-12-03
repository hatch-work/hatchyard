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
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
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
	out, err := TraefikACME("a@b.com")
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
		{[]string{"ports", "web", "redirections", "entryPoint", "to"}, "websecure"},
		{[]string{"ports", "web", "redirections", "entryPoint", "scheme"}, "https"},
		{[]string{"ports", "web", "redirections", "entryPoint", "permanent"}, true},
		{[]string{"podSecurityContext", "fsGroup"}, float64(65532)},
	}
	for _, c := range checks {
		if got := dig(t, v, c.path...); got != c.want {
			t.Errorf("%s = %v, want %v", strings.Join(c.path, "."), got, c.want)
		}
	}
}

func TestTraefikACMERejectsBadEmail(t *testing.T) {
	for _, e := range []string{"", "not-an-email", "a@b.com\n  storage: /tmp/x", "Me <a@b.com>"} {
		if _, err := TraefikACME(e); err == nil {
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
	want := []string{
		"INSTALL_K3S_VERSION=v1.37.2+k3s1",
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	}
	if !reflect.DeepEqual(cmd.Env, want) {
		t.Fatalf("env = %v", cmd.Env)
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
		geteuid: func() int { return m.euid },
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
	}
	h.kube.mapper = m
	return h
}

func TestApplyTraefikACME(t *testing.T) {
	h := traefikHarness(t, true)
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com"); err != nil {
		t.Fatal(err)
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
	if err := ApplyTraefikACME(context.Background(), h.kube, "nope"); err == nil {
		t.Fatal("no error")
	}
	if len(h.applies()) != 0 {
		t.Fatal("applied something")
	}
}

func TestApplyTraefikACMENotK3s(t *testing.T) {
	h := traefikHarness(t, false)
	err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com")
	if err == nil || !strings.Contains(err.Error(), "k3s") {
		t.Fatalf("err = %v", err)
	}
}
