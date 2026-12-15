package bundles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// ---- test bundles ----

const gitManifest = `name: git
version: 1.0.0
revision: 3
summary: Test git.
requires: []
install:
  helm:
    repo: https://charts.example.com/
    chart: git
    version: 1.0.0
    values: values.yaml
  manifests: [ingress.yaml]
  ingressClass: traefik
secrets:
  - name: admin-password
    length: 32
shares: [ci-token]
setup:
  job: setup.yaml
  outputs: [api-token, ci-token]
health:
  http: https://{{ .Host }}/healthz
  timeout: 2s
hosts:
  - name: git
    service: git-http
    port: 3000
tools:
  openapi:
    url: https://{{ .Host }}/swagger.json
    auth: { header: Authorization, prefix: "token ", secret: api-token }
    include: [repoGet, repoDelete, repoList]
  custom: tools.yaml
scopes:
  read: [repo_get, repo_stats]
  admin: [repo_delete]
`

const gitValues = `admin:
  password: {{ .Secret "admin-password" | quote }}
ingressClass: {{ .IngressClass }}
blockOn: {{ .Policy "scans.block_on" | quote }}
title: {{ .Set "title" "Git" | quote }}
`

const gitIngress = `apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: git
spec:
  ingressClassName: {{ .IngressClass }}
  rules:
    - host: {{ .Host }}
`

const gitSetup = `apiVersion: v1
kind: ServiceAccount
metadata:
  name: hatchyard-setup
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: hatchyard-setup
rules:
  - apiGroups: [""]
    resources: [secrets]
    verbs: [create]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: hatchyard-setup
---
apiVersion: v1
kind: Secret
metadata:
  name: hatchyard-setup-admin
stringData:
  admin-password: {{ .Secret "admin-password" | quote }}
---
apiVersion: batch/v1
kind: Job
metadata:
  name: hatchyard-setup
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: setup
          image: example.com/setup@sha256:0000
`

const gitTools = `- name: repo_stats
  description: Counts the repositories.
  upstream:
    kind: http
    method: GET
    url: "https://{{ .Host }}/stats"
`

const ciManifest = `name: ci
version: 2.0.0
revision: 1
summary: Test ci.
requires: [git]
install:
  helm:
    repo: https://charts.example.com/
    chart: ci
    version: 2.0.0
    values: values.yaml
secrets:
  - name: admin-password
    length: 16
  - name: scans-key
    grants: [git:read, scans:report]
health:
  http: https://{{ .Host }}/login
  timeout: 2s
hosts:
  - name: ci
    service: ci
    port: 8080
tools:
  custom: tools.yaml
scopes:
  read: [job_list]
`

const ciValues = `gitToken: {{ .Shared "git" "ci-token" | quote }}
scansKey: {{ .Secret "scans-key" | quote }}
password: {{ .Secret "admin-password" | quote }}
`

const ciTools = `- name: job_list
  description: Lists the jobs.
  upstream:
    kind: http
    method: GET
    url: "https://{{ .Host }}/api/json"
`

const swaggerDoc = `{"swagger":"2.0","info":{"title":"t","version":"1"},"basePath":"/api/v1","paths":{
 "/repos/{id}":{
  "get":{"operationId":"repoGet","summary":"Get a repository","parameters":[{"name":"id","in":"path","required":true,"type":"string"}],"responses":{"200":{"description":"ok"}}},
  "delete":{"operationId":"repoDelete","summary":"Delete a repository","parameters":[{"name":"id","in":"path","required":true,"type":"string"}],"responses":{"204":{"description":"gone"}}}},
 "/repos":{"get":{"operationId":"repoList","summary":"List repositories","responses":{"200":{"description":"ok"}}}}}}`

// testFS is the git and ci bundles. edit, when given, changes a file first.
func testFS(edit func(files map[string]string)) fstest.MapFS {
	files := map[string]string{
		"git/hatchyard.yaml": gitManifest,
		"git/values.yaml":    gitValues,
		"git/ingress.yaml":   gitIngress,
		"git/setup.yaml":     gitSetup,
		"git/tools.yaml":     gitTools,
		"ci/hatchyard.yaml":  ciManifest,
		"ci/values.yaml":     ciValues,
		"ci/tools.yaml":      ciTools,
	}
	if edit != nil {
		edit(files)
	}
	fsys := fstest.MapFS{}
	for k, v := range files {
		fsys[k] = &fstest.MapFile{Data: []byte(v)}
	}
	return fsys
}

// ---- fakes ----

type recorder struct {
	mu    sync.Mutex
	calls []string
}

func (r *recorder) add(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, fmt.Sprintf(format, args...))
}

func (r *recorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

func (r *recorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = nil
}

func (r *recorder) has(prefix string) bool {
	for _, c := range r.all() {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

// objects lists "Kind/name" for every document in a multi-document YAML.
func objects(t *testing.T, b []byte) string {
	t.Helper()
	var out []string
	dec := yaml.NewDecoder(bytes.NewReader(b))
	for {
		var doc struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
		}
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("not YAML: %v", err)
		}
		if doc.Kind != "" {
			out = append(out, doc.Kind+"/"+doc.Metadata.Name)
		}
	}
	return strings.Join(out, ",")
}

type fakeKube struct {
	t       *testing.T
	rec     *recorder
	runs    int
	runErr  error
	deleted []string
	// outputs are the values TakeSecret hands over, per call.
	outputs []map[string]string
	// outputSecret is the Secret hatchyard-setup-output in the cluster; nil
	// when there is none. A successful RunJob writes it.
	outputSecret map[string]string
	// takeDeleteFails makes TakeSecret read the Secret but fail to delete it.
	takeDeleteFails bool
	// applied is every multi-document YAML given to Apply.
	applied []string
	// clusterAccessErr, when set, is what ApplyClusterAccess returns.
	clusterAccessErr error
	// existing is HATCHYARD_EXISTING_OUTPUTS of each job run ("" when unset).
	existing []string
}

func (k *fakeKube) EnsureNamespace(_ context.Context, ns string) error {
	k.rec.add("kube.EnsureNamespace %s", ns)
	return nil
}

func (k *fakeKube) Apply(_ context.Context, ns string, m []byte) error {
	k.applied = append(k.applied, string(m))
	k.rec.add("kube.Apply %s %s", ns, objects(k.t, m))
	return nil
}

func (k *fakeKube) Delete(_ context.Context, ns string, m []byte) error {
	o := objects(k.t, m)
	if strings.Contains(o, "Secret/"+setupOutputSecret) {
		k.outputSecret = nil
	}
	k.deleted = append(k.deleted, o)
	k.rec.add("kube.Delete %s %s", ns, o)
	return nil
}

func (k *fakeKube) RunJob(_ context.Context, ns string, job []byte, _ time.Duration) error {
	k.rec.add("kube.RunJob %s %s", ns, objects(k.t, job))
	if k.runErr != nil {
		return k.runErr
	}
	k.runs++
	// Like the real setup scripts, the job makes only the outputs not named
	// in HATCHYARD_EXISTING_OUTPUTS.
	existing := ""
	if m := existingEnvRe.FindSubmatch(job); m != nil {
		if err := json.Unmarshal(m[1], &existing); err != nil {
			k.t.Fatalf("HATCHYARD_EXISTING_OUTPUTS is not a quoted string: %s", m[1])
		}
	}
	k.existing = append(k.existing, existing)
	k.outputSecret = map[string]string{}
	for _, key := range []string{"api-token", "ci-token"} {
		if slices.Contains(strings.Split(existing, ","), key) {
			continue
		}
		k.outputSecret[key] = fmt.Sprintf("Tok%sRun%dAbCdEf0123", strings.ReplaceAll(key, "-", ""), k.runs)
	}
	return nil
}

// existingEnvRe finds the value of HATCHYARD_EXISTING_OUTPUTS in a Job.
var existingEnvRe = regexp.MustCompile(`name: HATCHYARD_EXISTING_OUTPUTS\s*\n\s*value: (".*")`)

// TakeSecret behaves like cluster.Kube.TakeSecret: ErrSecretNotFound when
// there is no Secret, an error naming a missing key, and the values with
// ErrSecretNotDeleted when the delete fails.
func (k *fakeKube) TakeSecret(_ context.Context, ns, name string, keys []string) (map[string]string, error) {
	k.rec.add("kube.TakeSecret %s %s %s", ns, name, strings.Join(keys, ","))
	if k.outputSecret == nil {
		return nil, fmt.Errorf("there is no secret %s: %w", name, ErrSecretNotFound)
	}
	out := map[string]string{}
	for _, key := range keys {
		v, ok := k.outputSecret[key]
		if !ok {
			return nil, fmt.Errorf("the setup job did not write %s into secret %s", key, name)
		}
		out[key] = v
	}
	k.outputs = append(k.outputs, out)
	if k.takeDeleteFails {
		return out, fmt.Errorf("read secret %s but could not delete it: %w", name, ErrSecretNotDeleted)
	}
	k.outputSecret = nil
	return out, nil
}

func (k *fakeKube) DeleteNamespace(_ context.Context, ns string) error {
	k.rec.add("kube.DeleteNamespace %s", ns)
	return nil
}

func (k *fakeKube) DeletePVCs(_ context.Context, ns string) error {
	k.rec.add("kube.DeletePVCs %s", ns)
	return nil
}

func (k *fakeKube) ApplyClusterAccess(_ context.Context, bundle string, caps, protected []string) error {
	k.rec.add("kube.ApplyClusterAccess %s %s protected=%s", bundle, strings.Join(caps, ","), strings.Join(protected, ","))
	return k.clusterAccessErr
}

func (k *fakeKube) RestartWorkloads(_ context.Context, ns string) error {
	k.rec.add("kube.RestartWorkloads %s", ns)
	return nil
}

func (k *fakeKube) DeleteClusterAccess(_ context.Context, bundle string) error {
	k.rec.add("kube.DeleteClusterAccess %s", bundle)
	return nil
}

type fakeHelm struct {
	rec    *recorder
	values map[string][]byte
	// fail, when set, makes UpgradeInstall fail with what it returns.
	fail func(values []byte) error
}

func (h *fakeHelm) UpgradeInstall(_ context.Context, release, ns string, spec HelmSpec, values []byte, _ time.Duration) error {
	h.rec.add("helm.UpgradeInstall %s/%s chart=%s", release, ns, spec.Chart)
	h.values[release] = values
	if h.fail != nil {
		return h.fail(values)
	}
	return nil
}

func (h *fakeHelm) Uninstall(_ context.Context, release, ns string) error {
	h.rec.add("helm.Uninstall %s/%s", release, ns)
	return nil
}

func (h *fakeHelm) Status(_ context.Context, release, ns string) (string, bool, error) {
	h.rec.add("helm.Status %s/%s", release, ns)
	return "1.0.0", true, nil
}

type fakeGW struct {
	rec     *recorder
	mu      sync.Mutex
	secrets map[string][]byte
	keys    map[string]string // name -> "active" | "revoked"
	grants  map[string][]string
	bundles map[string]model.Bundle
	// values is every secret value the gateway was ever given or made.
	values []string
	n      int
	// putErr, when set, is what PutSecret answers.
	putErr error
}

func (g *fakeGW) GetSecret(_ context.Context, bundle, name string) ([]byte, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	v, ok := g.secrets[bundle+"/"+name]
	if !ok {
		return nil, fmt.Errorf("%w: secret %s/%s", client.ErrNotFound, bundle, name)
	}
	return append([]byte(nil), v...), nil
}

func (g *fakeGW) PutSecret(_ context.Context, bundle, name string, value []byte) error {
	g.rec.add("gw.PutSecret %s/%s", bundle, name)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.putErr != nil {
		return g.putErr
	}
	g.secrets[bundle+"/"+name] = append([]byte(nil), value...)
	g.values = append(g.values, string(value))
	return nil
}

func (g *fakeGW) DeleteSecret(_ context.Context, bundle, name string) error {
	g.rec.add("gw.DeleteSecret %s/%s", bundle, name)
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.secrets[bundle+"/"+name]; !ok {
		return fmt.Errorf("%w: secret %s/%s", client.ErrNotFound, bundle, name)
	}
	delete(g.secrets, bundle+"/"+name)
	return nil
}

func (g *fakeGW) CreateKey(_ context.Context, name string, grants []string) (string, model.Key, error) {
	g.rec.add("gw.CreateKey %s %s", name, strings.Join(grants, ","))
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.keys[name] == "active" {
		return "", model.Key{}, fmt.Errorf("a key called %s already exists", name)
	}
	// Like the real gateway: every grant names a registered bundle and one
	// of its scopes. The built-in scans bundle (scopes read and report) is
	// always registered; operator needs no bundle.
	for _, gr := range grants {
		if gr == "operator" || gr == "scans:read" || gr == "scans:report" {
			continue
		}
		b, scope, _ := strings.Cut(gr, ":")
		reg, ok := g.bundles[b]
		if !ok {
			return "", model.Key{}, fmt.Errorf("no building block named %q is installed", b)
		}
		if _, ok := reg.Scopes[scope]; !ok {
			return "", model.Key{}, fmt.Errorf("bundle %s has no scope %q", b, scope)
		}
	}
	g.n++
	plain := fmt.Sprintf("hyk_PlainKey%dZz9", g.n)
	g.keys[name] = "active"
	if g.grants == nil {
		g.grants = map[string][]string{}
	}
	g.grants[name] = slices.Clone(grants)
	g.values = append(g.values, plain)
	return plain, model.Key{Name: name, Grants: grants}, nil
}

func (g *fakeGW) ListKeys(_ context.Context) ([]model.Key, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []model.Key
	for name, state := range g.keys {
		out = append(out, model.Key{Name: name, Grants: slices.Clone(g.grants[name]), Revoked: state != "active"})
	}
	return out, nil
}

func (g *fakeGW) RevokeKey(_ context.Context, name string) error {
	g.rec.add("gw.RevokeKey %s", name)
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.keys[name]; !ok {
		return fmt.Errorf("%w: key %s", client.ErrNotFound, name)
	}
	g.keys[name] = "revoked"
	return nil
}

func (g *fakeGW) RegisterBundle(_ context.Context, b model.Bundle) error {
	g.rec.add("gw.RegisterBundle %s", b.Name)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.bundles[b.Name] = b
	return nil
}

func (g *fakeGW) DeleteBundle(_ context.Context, name string) error {
	g.rec.add("gw.DeleteBundle %s", name)
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.bundles[name]; !ok {
		return fmt.Errorf("%w: bundle %s", client.ErrNotFound, name)
	}
	delete(g.bundles, name)
	return nil
}

func (g *fakeGW) secret(bundle, name string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return string(g.secrets[bundle+"/"+name])
}

type fakeLocks struct {
	rec  *recorder
	held map[string]bool
}

func (l *fakeLocks) lock(b string) (func(), error) {
	if l.held[b] {
		return nil, fmt.Errorf("lock file busy: %w", ErrLocked)
	}
	l.held[b] = true
	l.rec.add("lock %s", b)
	return func() {
		delete(l.held, b)
		l.rec.add("unlock %s", b)
	}, nil
}

// ---- environment ----

type env struct {
	t     *testing.T
	rec   *recorder
	kube  *fakeKube
	helm  *fakeHelm
	gw    *fakeGW
	locks *fakeLocks
	in    *Installer
	srv   *httptest.Server
	spec  string
	logs  []string
	errs  []error
}

func newEnv(t *testing.T, fsys fstest.MapFS) *env {
	t.Helper()
	c, err := NewCatalog(fsys)
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}
	return newEnvCatalog(t, c)
}

func newEnvCatalog(t *testing.T, c *Catalog) *env {
	t.Helper()
	rec := &recorder{}
	e := &env{
		t: t, rec: rec, spec: swaggerDoc,
		kube:  &fakeKube{t: t, rec: rec},
		helm:  &fakeHelm{rec: rec, values: map[string][]byte{}},
		gw:    &fakeGW{rec: rec, secrets: map[string][]byte{}, keys: map[string]string{}, bundles: map[string]model.Bundle{}},
		locks: &fakeLocks{rec: rec, held: map[string]bool{}},
	}
	e.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add("http GET %s%s", r.Host, r.URL.Path)
		switch r.URL.Path {
		case "/healthz", "/login":
			io.WriteString(w, "ok")
		case "/swagger.json":
			if want := "token " + e.gw.secret("git", "api-token"); r.Header.Get("Authorization") != want {
				http.Error(w, "no", http.StatusUnauthorized)
				return
			}
			io.WriteString(w, e.spec)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(e.srv.Close)
	// Every host name reaches the test server, which presents a certificate
	// for example.com.
	tr := e.srv.Client().Transport.(*http.Transport).Clone()
	addr := e.srv.Listener.Addr().String()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	tr.TLSClientConfig.ServerName = "example.com"
	pol := config.DefaultPolicy("")
	pol.Scans.BlockOn = "high"
	e.in = &Installer{
		Kube: e.kube, Helm: e.helm, GW: e.gw, Catalog: c,
		HTTP:       &http.Client{Transport: tr},
		Policy:     pol,
		Log:        func(step, msg string) { e.logs = append(e.logs, step+" "+msg) },
		Lock:       e.locks.lock,
		healthPoll: 10 * time.Millisecond,
	}
	return e
}

var target = Target{Domain: "example.com", Email: "me@example.com", Set: map[string]string{"title": "My Git"}}

// add runs Add and keeps the error for the secret scan.
func (e *env) add(name string, installed ...string) error {
	err := e.in.Add(context.Background(), name, target, installed)
	e.noLeak(err)
	return err
}

func (e *env) remove(name string, purge bool, installed ...string) error {
	err := e.in.Remove(context.Background(), name, purge, installed)
	e.noLeak(err)
	return err
}

// noLeak fails the test when err contains any secret the gateway holds or
// was ever given, or any value a setup job handed over.
func (e *env) noLeak(err error) {
	e.t.Helper()
	if err == nil {
		return
	}
	e.errs = append(e.errs, err)
	for _, s := range e.secretValues() {
		if strings.Contains(err.Error(), s) {
			e.t.Errorf("the error contains a secret value: %v", err)
		}
	}
}

func (e *env) secretValues() []string {
	vals := append([]string(nil), e.gw.values...)
	for _, o := range e.kube.outputs {
		for _, v := range o {
			vals = append(vals, v)
		}
	}
	return vals
}

func (e *env) mustAdd(name string, installed ...string) {
	e.t.Helper()
	if err := e.add(name, installed...); err != nil {
		e.t.Fatalf("Add %s: %v", name, err)
	}
}

func wantErr(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || err.Error() != want {
		t.Fatalf("got error %v\nwant          %s", err, want)
	}
}

func wantErrContains(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("got no error, want one containing %q", parts)
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("error %q does not contain %q", err, p)
		}
	}
}

// ---- tests ----

var _ Gateway = (*client.Client)(nil)

func TestAddOrder(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.mustAdd("git")
	setupObjs := "ServiceAccount/hatchyard-setup,Role/hatchyard-setup,RoleBinding/hatchyard-setup,Secret/hatchyard-setup-admin"
	want := []string{
		"lock install",
		"kube.EnsureNamespace git",
		"gw.PutSecret git/admin-password",
		// git asks for no cluster-wide access, so any left from an
		// earlier revision goes.
		"kube.DeleteClusterAccess git",
		// The bundle's own manifests go first: the chart's pods may need
		// them (a Secret they read) before they can become ready.
		"kube.Apply git Ingress/git",
		"helm.UpgradeInstall git/git chart=git",
		"kube.Apply git Ingress/git-git",
		"helm.Status git/git",
		"kube.TakeSecret git hatchyard-setup-output api-token,ci-token",
		"kube.Apply git " + setupObjs,
		"kube.RunJob git Job/hatchyard-setup",
		"kube.TakeSecret git hatchyard-setup-output api-token,ci-token",
		"gw.PutSecret git/api-token",
		"gw.PutSecret git/ci-token",
		"kube.Delete git " + setupObjs + ",Job/hatchyard-setup,Secret/hatchyard-setup-output",
		"http GET git.example.com/healthz",
		"http GET git.example.com/swagger.json",
		"gw.RegisterBundle git",
		"unlock install",
	}
	if got := e.rec.all(); !slices.Equal(got, want) {
		t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(e.logs) < 7 {
		t.Fatalf("logs = %q", e.logs)
	}
	n := 1
	for _, l := range e.logs {
		if strings.HasPrefix(l, fmt.Sprintf("[%d/7] ", n)) {
			n++
		}
	}
	if n != 8 {
		t.Errorf("the log does not show steps 1 to 7 in order:\n%s", strings.Join(e.logs, "\n"))
	}
	// The rendered values carry the settings and the policy.
	v := string(e.helm.values["git"])
	for _, s := range []string{"ingressClass: traefik", `blockOn: "high"`, `title: "My Git"`} {
		if !strings.Contains(v, s) {
			t.Errorf("values do not contain %q:\n%s", s, v)
		}
	}
}

func TestAddRerunKeepsSecrets(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.mustAdd("git")
	pw := e.gw.secret("git", "admin-password")
	tok := e.gw.secret("git", "api-token")
	if len(pw) != 32 {
		t.Fatalf("admin-password has %d characters, want 32", len(pw))
	}
	e.mustAdd("git")
	if got := e.gw.secret("git", "admin-password"); got != pw {
		t.Error("admin-password changed on the second run")
	}
	if got := e.gw.secret("git", "api-token"); got != tok {
		t.Error("api-token changed on the second run")
	}
	n := 0
	for _, c := range e.rec.all() {
		if c == "gw.PutSecret git/admin-password" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("admin-password was stored %d times, want 1", n)
	}
}

func TestGeneratedSecretAlphabet(t *testing.T) {
	seen := map[rune]bool{}
	for i := 0; i < 200; i++ {
		s, err := generateSecret(64)
		if err != nil {
			t.Fatal(err)
		}
		if len(s) != 64 {
			t.Fatalf("length %d", len(s))
		}
		for _, r := range s {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
				t.Fatalf("%q is outside [A-Za-z0-9]", r)
			}
			seen[r] = true
		}
	}
	if len(seen) != 62 {
		t.Errorf("only %d of the 62 characters appeared", len(seen))
	}
}

func TestAddSkipsSetupWhenOutputsStored(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.gw.secrets["git/api-token"] = []byte("StoredApiToken123")
	e.gw.secrets["git/ci-token"] = []byte("StoredCiToken123")
	e.gw.values = append(e.gw.values, "StoredApiToken123", "StoredCiToken123")
	e.mustAdd("git")
	if e.rec.has("kube.RunJob") || e.rec.has("gw.PutSecret git/api-token") || e.rec.has("gw.PutSecret git/ci-token") {
		t.Errorf("the setup job ran although its outputs are stored:\n%s", strings.Join(e.rec.all(), "\n"))
	}
	if e.gw.secret("git", "api-token") != "StoredApiToken123" {
		t.Error("the stored api-token changed")
	}
	found := false
	for _, l := range e.logs {
		if strings.HasPrefix(l, "[5/7]") && strings.Contains(l, "skipped") {
			found = true
		}
	}
	if !found {
		t.Errorf("the log does not say step 5 was skipped:\n%s", strings.Join(e.logs, "\n"))
	}

	// One output missing: the job runs.
	e2 := newEnv(t, testFS(nil))
	e2.gw.secrets["git/api-token"] = []byte("StoredApiToken123")
	e2.mustAdd("git")
	if !e2.rec.has("kube.RunJob") {
		t.Error("the setup job did not run although ci-token is missing")
	}
}

func TestAddDNSHint(t *testing.T) {
	e := newEnv(t, testFS(func(f map[string]string) {
		f["git/hatchyard.yaml"] = strings.Replace(f["git/hatchyard.yaml"], "timeout: 2s", "timeout: 200ms", 1)
	}))
	e.in.HTTP = &http.Client{Transport: &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("no such host")
		},
	}}
	start := time.Now()
	err := e.add("git")
	wantErr(t, err, "git is installed but https://git.example.com does not answer yet. Point git.example.com at this machine's public IP address, wait a few minutes, then run: hatchyard add git")
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Add took %s; the health timeout is 200ms", d)
	}
	if e.rec.has("gw.RegisterBundle") {
		t.Error("tools were registered although the bundle does not answer")
	}
	var na *NotAnsweringError
	if !errors.As(err, &na) {
		t.Errorf("error is %T, want *NotAnsweringError", err)
	}
	// Health says the same.
	err = e.in.Health(context.Background(), "git", target)
	e.noLeak(err)
	wantErr(t, err, "git is installed but https://git.example.com does not answer yet. Point git.example.com at this machine's public IP address, wait a few minutes, then run: hatchyard add git")
}

func TestHealthOK(t *testing.T) {
	e := newEnv(t, testFS(nil))
	if err := e.in.Health(context.Background(), "git", target); err != nil {
		t.Fatal(err)
	}
}

func TestAddUnscopedToolNotRegistered(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.mustAdd("git")
	b := e.gw.bundles["git"]
	for _, tool := range b.Tools {
		if tool.Name == "git.repo_list" {
			t.Error("git.repo_list is in no scope but was registered")
		}
	}
	if len(b.Tools) != 3 {
		t.Errorf("registered %d tools, want 3", len(b.Tools))
	}
}

func TestAddRegistersCustomAndOpenAPITools(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.mustAdd("git")
	b, ok := e.gw.bundles["git"]
	if !ok {
		t.Fatal("git was not registered")
	}
	if b.Name != "git" || b.Revision != 3 || len(b.GrantOnly) != 0 {
		t.Errorf("bundle = %s revision %d grant-only %v", b.Name, b.Revision, b.GrantOnly)
	}
	byName := map[string]model.Tool{}
	var names []string
	for _, tool := range b.Tools {
		byName[tool.Name] = tool
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	if want := []string{"git.repo_delete", "git.repo_get", "git.repo_stats"}; !slices.Equal(names, want) {
		t.Errorf("tools = %v, want %v", names, want)
	}
	wantScopes := map[string][]string{"read": {"git.repo_get", "git.repo_stats"}, "admin": {"git.repo_delete"}}
	if len(b.Scopes) != len(wantScopes) {
		t.Errorf("scopes = %v", b.Scopes)
	}
	for s, want := range wantScopes {
		if !slices.Equal(b.Scopes[s], want) {
			t.Errorf("scope %s = %v, want %v", s, b.Scopes[s], want)
		}
	}
	var up struct {
		Kind    string `json:"kind"`
		BaseURL string `json:"base_url"`
		Method  string `json:"method"`
		Path    string `json:"path"`
		Auth    struct {
			Header, Prefix, Secret string
		} `json:"auth"`
	}
	get := byName["git.repo_get"]
	if err := json.Unmarshal(get.Upstream, &up); err != nil {
		t.Fatal(err)
	}
	if up.Kind != "openapi" || up.BaseURL != "https://git.example.com/api/v1" || up.Method != "GET" || up.Path != "/repos/{id}" {
		t.Errorf("repo_get upstream = %+v", up)
	}
	if up.Auth.Header != "Authorization" || up.Auth.Prefix != "token " || up.Auth.Secret != "api-token" {
		t.Errorf("repo_get auth = %+v", up.Auth)
	}
	if get.Description == "" || len(get.InputSchema) == 0 {
		t.Errorf("repo_get has no description or schema: %+v", get)
	}
	var custom struct {
		Kind string `json:"kind"`
		URL  string `json:"url"`
	}
	if err := json.Unmarshal(byName["git.repo_stats"].Upstream, &custom); err != nil {
		t.Fatal(err)
	}
	if custom.Kind != "http" || custom.URL != "https://git.example.com/stats" {
		t.Errorf("repo_stats upstream = %+v", custom)
	}
	if byName["git.repo_stats"].Description != "Counts the repositories." {
		t.Errorf("repo_stats description = %q", byName["git.repo_stats"].Description)
	}
}

func TestAddRejectsHTTPBaseURL(t *testing.T) {
	e := newEnv(t, testFS(func(f map[string]string) {
		f["git/hatchyard.yaml"] = strings.Replace(f["git/hatchyard.yaml"], "url: https://{{ .Host }}/swagger.json", "url: http://{{ .Host }}/swagger.json", 1)
	}))
	err := e.add("git")
	wantErrContains(t, err, "step 7", "https", "It is safe to run hatchyard add git again.")
	if e.rec.has("gw.RegisterBundle") || e.rec.has("http GET git.example.com/swagger.json") {
		t.Error("the API description was fetched or registered over http")
	}

	// A base path with a query is refused too.
	e = newEnv(t, testFS(nil))
	e.spec = strings.Replace(swaggerDoc, `"basePath":"/api/v1"`, `"basePath":"/api/v1?x=1"`, 1)
	wantErrContains(t, e.add("git"), "step 7", "query")
	if e.rec.has("gw.RegisterBundle") {
		t.Error("registered with a base URL that has a query")
	}
}

func TestValidateBaseURL(t *testing.T) {
	for _, ok := range []string{
		"https://git.example.com/api/v1", "https://git.example.com",
	} {
		if err := validateBaseURL(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"http://git.example.com/api", "ftp://git.example.com", "https://git.example.com/api?x=1",
		"https://git.example.com/api#f", "https://u:p@git.example.com/api", "https:///api",
		"http://svc.example.com", "https://git.example.com/api?",
		"http://git-http.git.svc:3000/api/v1", "http://git-http.git.svc.cluster.local/api",
	} {
		if err := validateBaseURL(bad); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

func TestAddRequiresMissing(t *testing.T) {
	e := newEnv(t, testFS(nil))
	wantErr(t, e.add("ci"), "ci needs git installed first. Run: hatchyard add git")
	for _, c := range e.rec.all() {
		if !strings.HasPrefix(c, "lock") && !strings.HasPrefix(c, "unlock") {
			t.Errorf("unexpected call %s", c)
		}
	}
}

func TestAddLockBusy(t *testing.T) {
	e := newEnv(t, testFS(nil))
	// One lock covers every bundle, so adding ci cannot race removing git.
	e.locks.held["install"] = true
	const busy = "another hatchyard command is already running; wait for it to finish"
	wantErr(t, e.add("git"), busy)
	wantErr(t, e.add("ci", "git"), busy)
	wantErr(t, e.remove("git", false, "git"), busy)
	if calls := e.rec.all(); len(calls) != 0 {
		t.Errorf("calls made without the lock: %v", calls)
	}
	// Once released, Add takes the lock and gives it back.
	delete(e.locks.held, "install")
	e.mustAdd("git")
	if e.locks.held["install"] {
		t.Error("Add did not release the lock")
	}
	// A failed Add releases it too.
	e.kube.runErr = errors.New("setup job hatchyard-setup failed")
	delete(e.gw.secrets, "git/api-token")
	if err := e.add("git"); err == nil {
		t.Fatal("want an error")
	}
	if e.locks.held["install"] {
		t.Error("a failed Add did not release the lock")
	}
}

func TestAddSharedAllowed(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.mustAdd("git")
	e.mustAdd("ci", "git")
	tok := e.gw.secret("git", "ci-token")
	if tok == "" {
		t.Fatal("git stored no ci-token")
	}
	v := string(e.helm.values["ci"])
	if !strings.Contains(v, fmt.Sprintf("gitToken: %q", tok)) {
		t.Errorf("ci values do not carry git's ci-token:\n%s", v)
	}
}

// sharedCatalog builds a catalog by hand, without NewCatalog's static
// checks, so only the installer's own check stands between a consumer and
// a secret its provider does not share.
func sharedCatalog(t *testing.T, ciReq, ciRead string) *Catalog {
	t.Helper()
	fsys := testFS(func(f map[string]string) {
		f["ci/hatchyard.yaml"] = strings.Replace(f["ci/hatchyard.yaml"], "requires: [git]", "requires: "+ciReq, 1)
		f["ci/values.yaml"] = "gitToken: {{ .Shared " + ciRead + " | quote }}\n"
	})
	c := &Catalog{fsys: fsys, manifests: map[string]*Manifest{}}
	for _, n := range []string{"ci", "git", "other"} {
		data, ok := fsys[n+"/hatchyard.yaml"]
		if !ok {
			continue
		}
		m, err := Parse(n+"/hatchyard.yaml", data.Data)
		if err != nil {
			t.Fatalf("%s: %v", n, err)
		}
		c.manifests[n] = m
		c.names = append(c.names, n)
	}
	return c
}

func TestAddSharedRefusedAtRender(t *testing.T) {
	cases := []struct {
		name, req, read, want string
	}{
		{"not shared", "[git]", `"git" "admin-password"`, "ci may not read git/admin-password"},
		{"not required", "[]", `"git" "ci-token"`, "ci may not read git/ci-token"},
		{"unknown bundle", "[]", `"nope" "ci-token"`, "ci may not read nope/ci-token"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cat := sharedCatalog(t, c.req, c.read)
			// The static check would have refused this catalog.
			if _, err := NewCatalog(cat.fsys); err == nil {
				t.Fatal("NewCatalog accepted the catalog; the test needs one it refuses")
			}
			e := newEnvCatalog(t, cat)
			e.gw.bundles["git"] = model.Bundle{Name: "git", Scopes: map[string][]string{"read": {"git.repo_get"}}}
			e.gw.secrets["git/admin-password"] = []byte("GitAdminPw0123456789")
			e.gw.secrets["git/ci-token"] = []byte("GitCiToken0123456789")
			e.gw.values = append(e.gw.values, "GitAdminPw0123456789", "GitCiToken0123456789")
			err := e.add("ci", "git", "nope")
			wantErrContains(t, err, "step 3", c.want)
			if e.rec.has("helm.UpgradeInstall") {
				t.Error("the chart was installed with a refused shared secret")
			}
		})
	}
}

func TestAddGrantsSecretCreatesKeyOnce(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.mustAdd("git")
	e.mustAdd("ci", "git")
	e.mustAdd("ci", "git")
	var keyCalls []string
	for _, c := range e.rec.all() {
		if strings.HasPrefix(c, "gw.CreateKey") || strings.HasPrefix(c, "gw.RevokeKey") || c == "gw.PutSecret ci/scans-key" {
			keyCalls = append(keyCalls, c)
		}
	}
	want := []string{"gw.RevokeKey ci-scans-key", "gw.CreateKey ci-scans-key git:read,scans:report", "gw.PutSecret ci/scans-key"}
	if !slices.Equal(keyCalls, want) {
		t.Errorf("key calls = %q, want %q", keyCalls, want)
	}
	plain := e.gw.secret("ci", "scans-key")
	if !strings.HasPrefix(plain, "hyk_") {
		t.Errorf("ci/scans-key = %q, want the plain key", plain)
	}
	if v := string(e.helm.values["ci"]); !strings.Contains(v, fmt.Sprintf("scansKey: %q", plain)) {
		t.Errorf("ci values do not carry the key:\n%s", v)
	}
	for _, l := range e.logs {
		if strings.Contains(l, plain) {
			t.Errorf("the log shows the plain key: %s", l)
		}
	}
}

// A newer revision that declares other grants for a stored key makes the
// key again with them, stores the new value and restarts the pods; the
// next run with the same grants leaves it alone.
func TestAddGrantsSecretReissuedWhenGrantsChange(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.mustAdd("git")
	e.mustAdd("ci", "git")
	old := e.gw.secret("ci", "scans-key")
	// The key as an older revision made it: fewer grants.
	e.gw.grants["ci-scans-key"] = []string{"scans:report"}
	e.rec.reset()
	e.mustAdd("ci", "git")
	var keyCalls []string
	for _, c := range e.rec.all() {
		if strings.HasPrefix(c, "gw.CreateKey") || strings.HasPrefix(c, "gw.RevokeKey") || c == "gw.PutSecret ci/scans-key" {
			keyCalls = append(keyCalls, c)
		}
	}
	want := []string{"gw.RevokeKey ci-scans-key", "gw.CreateKey ci-scans-key git:read,scans:report", "gw.PutSecret ci/scans-key"}
	if !slices.Equal(keyCalls, want) {
		t.Errorf("key calls = %q, want %q", keyCalls, want)
	}
	plain := e.gw.secret("ci", "scans-key")
	if plain == old || !strings.Contains(string(e.helm.values["ci"]), plain) {
		t.Error("the chart does not carry the new key")
	}
	if !e.rec.has("kube.RestartWorkloads ci") {
		t.Error("the pods were not restarted to read the new key")
	}
	for _, l := range e.logs {
		if strings.Contains(l, plain) || strings.Contains(l, old) {
			t.Errorf("the log shows a key: %s", l)
		}
	}
	// Same grants, in another order: nothing is made again.
	e.gw.grants["ci-scans-key"] = []string{"scans:report", "git:read"}
	e.rec.reset()
	e.mustAdd("ci", "git")
	if e.rec.has("gw.CreateKey ci-scans-key git:read,scans:report") || e.rec.has("kube.RestartWorkloads ci") {
		t.Errorf("a current key was made again: %q", e.rec.all())
	}
}

func TestAddGrantsSecretRecoversStaleKey(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.mustAdd("git")
	// A run that made the key and died before storing it.
	e.gw.keys["ci-scans-key"] = "active"
	e.mustAdd("ci", "git")
	if e.gw.keys["ci-scans-key"] != "active" || e.gw.secret("ci", "scans-key") == "" {
		t.Fatal("no working key after the rerun")
	}
	var order []string
	for _, c := range e.rec.all() {
		if strings.HasPrefix(c, "gw.RevokeKey") || strings.HasPrefix(c, "gw.CreateKey") {
			order = append(order, c)
		}
	}
	if want := []string{"gw.RevokeKey ci-scans-key", "gw.CreateKey ci-scans-key git:read,scans:report"}; !slices.Equal(order, want) {
		t.Errorf("key calls = %q, want %q", order, want)
	}
}

func TestAddSetupCleanupDeletesObjects(t *testing.T) {
	want := "ServiceAccount/hatchyard-setup,Role/hatchyard-setup,RoleBinding/hatchyard-setup,Secret/hatchyard-setup-admin,Job/hatchyard-setup"
	e := newEnv(t, testFS(nil))
	e.mustAdd("git")
	if !slices.Equal(e.kube.deleted, []string{want + ",Secret/hatchyard-setup-output"}) {
		t.Errorf("deleted %q, want %q", e.kube.deleted, want)
	}

	// The objects are deleted when the job fails too, and the error says
	// which step failed.
	e = newEnv(t, testFS(nil))
	e.kube.runErr = errors.New("setup job hatchyard-setup failed. Last lines of its log:\nboom")
	err := e.add("git")
	wantErrContains(t, err, "step 5 (", "boom", "It is safe to run hatchyard add git again.")
	// The output Secret is kept after a failure, for the next run.
	if !slices.Equal(e.kube.deleted, []string{want}) {
		t.Errorf("after a failed job deleted %q, want %q", e.kube.deleted, want)
	}
	if e.rec.has("gw.PutSecret git/api-token") || e.rec.has("gw.RegisterBundle") {
		t.Error("the install went on after the setup job failed")
	}
}

func TestAddErrorWording(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.kube.runErr = errors.New("setup job hatchyard-setup did not finish within 15m0s")
	err := e.add("git")
	if err == nil || !strings.HasPrefix(err.Error(), "step 5 (") || !strings.HasSuffix(err.Error(), "It is safe to run hatchyard add git again.") {
		t.Fatalf("got %v", err)
	}
}

func TestInstallerPolicy(t *testing.T) {
	in := &Installer{Policy: config.DefaultPolicy("")}
	for path, want := range map[string]string{
		"scans.block_on": "none", "audit.retain_days": "90", "limits.calls_per_minute": "600", "apps.max_size": "large",
	} {
		got, err := in.policyValue(path)
		if err != nil || got != want {
			t.Errorf("%s = %q, %v; want %q", path, got, err, want)
		}
	}
	if _, err := in.policyValue("scans.notify"); err == nil || !strings.Contains(err.Error(), "scans.notify") {
		t.Errorf("unknown path: %v", err)
	}
	// Without a policy the defaults apply.
	if got, err := (&Installer{}).policyValue("scans.block_on"); err != nil || got != "none" {
		t.Errorf("nil policy: %q, %v", got, err)
	}
}

func TestAddIngressClassFromTarget(t *testing.T) {
	e := newEnv(t, testFS(nil))
	tg := target
	tg.IngressClass = "nginx"
	if err := e.in.Add(context.Background(), "git", tg, nil); err != nil {
		t.Fatal(err)
	}
	if v := string(e.helm.values["git"]); !strings.Contains(v, "ingressClass: nginx") {
		t.Errorf("values:\n%s", v)
	}
	tg.IngressClass = "Bad Class"
	e = newEnv(t, testFS(nil))
	err := e.in.Add(context.Background(), "git", tg, nil)
	e.noLeak(err)
	wantErrContains(t, err, "ingress class")
}

func TestRemoveKeepsData(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.mustAdd("git")
	e.rec.calls = nil
	if err := e.remove("git", false, "git"); err != nil {
		t.Fatal(err)
	}
	if !e.rec.has("helm.Uninstall git/git") || !e.rec.has("gw.DeleteBundle git") {
		t.Errorf("calls = %q", e.rec.all())
	}
	for _, c := range []string{"kube.DeletePVCs", "kube.DeleteNamespace", "gw.DeleteSecret", "gw.RevokeKey"} {
		if e.rec.has(c) {
			t.Errorf("%s was called without purge", c)
		}
	}
	if e.gw.secret("git", "admin-password") == "" {
		t.Error("the admin password is gone")
	}
	if !e.rec.has("kube.Delete git Ingress/git") {
		t.Errorf("the bundle's own manifests were not removed: %q", e.rec.all())
	}
	if _, ok := e.gw.bundles["git"]; ok {
		t.Error("git is still registered")
	}
	// Removing again is fine: nothing is registered any more.
	if err := e.remove("git", false, "git"); err != nil {
		t.Fatalf("second remove: %v", err)
	}
}

func TestRemovePurge(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.mustAdd("git")
	e.mustAdd("ci", "git")
	e.rec.calls = nil
	if err := e.remove("ci", true, "git", "ci"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{
		"helm.Uninstall ci/ci", "gw.DeleteBundle ci", "kube.DeletePVCs ci", "kube.DeleteNamespace ci",
		"gw.DeleteSecret ci/admin-password", "gw.DeleteSecret ci/scans-key", "gw.RevokeKey ci-scans-key",
	} {
		if !e.rec.has(c) {
			t.Errorf("%s was not called: %q", c, e.rec.all())
		}
	}
	if e.gw.keys["ci-scans-key"] != "revoked" {
		t.Error("the scans key is still active")
	}
	if err := e.remove("git", true, "git"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"gw.DeleteSecret git/admin-password", "gw.DeleteSecret git/api-token", "gw.DeleteSecret git/ci-token"} {
		if !e.rec.has(c) {
			t.Errorf("%s was not called", c)
		}
	}
	if len(e.gw.secrets) != 0 {
		t.Errorf("secrets left: %v", e.gw.secrets)
	}
}

func TestRemoveRefusedWhileDependent(t *testing.T) {
	e := newEnv(t, testFS(nil))
	wantErr(t, e.remove("git", true, "git", "ci"), "ci uses git. Remove ci first.")
	for _, c := range e.rec.all() {
		if !strings.HasPrefix(c, "lock") && !strings.HasPrefix(c, "unlock") {
			t.Errorf("unexpected call %s", c)
		}
	}
}

func TestStepLogNeverContainsSecret(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.mustAdd("git")
	e.mustAdd("ci", "git")
	e.mustAdd("git")
	if err := e.remove("ci", true, "git", "ci"); err != nil {
		t.Fatal(err)
	}
	// A failing run logs too.
	e.kube.runErr = errors.New("setup job failed")
	delete(e.gw.secrets, "git/ci-token")
	_ = e.add("git")

	vals := e.secretValues()
	if len(vals) < 6 {
		t.Fatalf("only %d secret values seen; the test is not exercising the installer", len(vals))
	}
	for _, l := range e.logs {
		for _, v := range vals {
			if strings.Contains(l, v) {
				t.Errorf("log line %q contains a secret value", l)
			}
		}
	}
	for _, err := range e.errs {
		for _, v := range vals {
			if strings.Contains(err.Error(), v) {
				t.Errorf("error %q contains a secret value", err)
			}
		}
	}
}

func TestSplitSetup(t *testing.T) {
	pre, job, err := splitSetup([]byte(gitSetup))
	if err != nil {
		t.Fatal(err)
	}
	if got := objects(t, pre); got != "ServiceAccount/hatchyard-setup,Role/hatchyard-setup,RoleBinding/hatchyard-setup,Secret/hatchyard-setup-admin" {
		t.Errorf("before the job: %s", got)
	}
	if got := objects(t, job); got != "Job/hatchyard-setup" {
		t.Errorf("job: %s", got)
	}
	if _, _, err := splitSetup([]byte("apiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: a\n")); err == nil {
		t.Error("a setup file without a Job was accepted")
	}
	two := gitSetup + "---\napiVersion: batch/v1\nkind: Job\nmetadata:\n  name: second\n"
	if _, _, err := splitSetup([]byte(two)); err == nil {
		t.Error("a setup file with two Jobs was accepted")
	}
}

// A lower layer that quotes a value (here a Helm error echoing the rendered
// values) does not get it into Add's error.
func TestAddScrubsSecretsFromErrors(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.helm.fail = func(values []byte) error {
		return fmt.Errorf("chart rejected values: %s", values)
	}
	err := e.add("git")
	wantErrContains(t, err, "step 3 (", "chart rejected values", "[secret]")
	if pw := e.gw.secret("git", "admin-password"); pw == "" || strings.Contains(err.Error(), pw) {
		t.Fatalf("the admin password is in the error: %v", err)
	}
}

func TestAddUsesLeftoverSetupResults(t *testing.T) {
	e := newEnv(t, testFS(nil))
	// An earlier run's job wrote its results, then the run stopped.
	e.kube.outputSecret = map[string]string{"api-token": "LeftApiToken0123", "ci-token": "LeftCiToken0123"}
	e.mustAdd("git")
	if e.rec.has("kube.RunJob") {
		t.Error("the setup job ran although an earlier run's results were waiting")
	}
	if e.gw.secret("git", "api-token") != "LeftApiToken0123" || e.gw.secret("git", "ci-token") != "LeftCiToken0123" {
		t.Error("the leftover results were not stored")
	}
	if e.kube.outputSecret != nil {
		t.Error("the leftover Secret is still there")
	}
	found := false
	for _, l := range e.logs {
		if l == "[5/7] found the results of an earlier setup run; using them" {
			found = true
		}
	}
	if !found {
		t.Errorf("log:\n%s", strings.Join(e.logs, "\n"))
	}
	if !e.rec.has("kube.Delete git ServiceAccount/hatchyard-setup") {
		t.Error("the earlier run's setup objects were not removed")
	}
}

func TestAddDeletesIncompleteSetupResults(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.kube.outputSecret = map[string]string{"api-token": "HalfApiToken0123"}
	e.mustAdd("git")
	calls := e.rec.all()
	del := slices.Index(calls, "kube.Delete git Secret/hatchyard-setup-output")
	run := slices.Index(calls, "kube.RunJob git Job/hatchyard-setup")
	if del < 0 || run < 0 || del > run {
		t.Fatalf("want the incomplete Secret deleted before the job runs:\n%s", strings.Join(calls, "\n"))
	}
	if got := e.gw.secret("git", "api-token"); got == "HalfApiToken0123" || got == "" {
		t.Errorf("api-token = %q, want the new run's token", got)
	}
}

func TestAddStoresResultsWhenTakeSecretCannotDelete(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.kube.takeDeleteFails = true
	e.mustAdd("git")
	if e.gw.secret("git", "api-token") == "" || e.gw.secret("git", "ci-token") == "" {
		t.Fatal("the job's results were not stored")
	}
	warned := false
	for _, l := range e.logs {
		if strings.HasPrefix(l, "[5/7] warning:") && strings.Contains(l, "hatchyard-setup-output") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("no warning in the log:\n%s", strings.Join(e.logs, "\n"))
	}
	// The next run finds the outputs stored and skips the job.
	e.rec.calls = nil
	e.mustAdd("git")
	if e.rec.has("kube.RunJob") {
		t.Error("the job ran again")
	}
}

var errTestSentinel = errors.New("chart sentinel")

// The cause Add wraps is scrubbed too, and errors.Is still finds sentinels.
func TestAddErrorChainIsScrubbed(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.helm.fail = func(values []byte) error {
		return fmt.Errorf("%w: %s", errTestSentinel, values)
	}
	err := e.add("git")
	if err == nil {
		t.Fatal("want an error")
	}
	if !errors.Is(err, errTestSentinel) {
		t.Error("errors.Is lost the sentinel")
	}
	pw := e.gw.secret("git", "admin-password")
	for u := err; u != nil; u = errors.Unwrap(u) {
		if strings.Contains(u.Error(), pw) {
			t.Fatalf("a wrapped error contains the admin password: %v", u)
		}
	}
}

func TestAddGrantForUnregisteredBundleFails(t *testing.T) {
	// The fake refuses like the real gateway: git is not registered yet.
	e := newEnv(t, testFS(nil))
	e.gw.bundles = map[string]model.Bundle{}
	err := e.add("ci", "git")
	wantErrContains(t, err, "step 2 (", "no building block named")
}

// withClusterAccess gives the git bundle clusterAccess: [app-pull-secrets].
func withClusterAccess(files map[string]string) {
	files["git/hatchyard.yaml"] = strings.Replace(files["git/hatchyard.yaml"], "requires: []\n", "requires: []\nclusterAccess: [app-pull-secrets]\n", 1)
}

func TestAddAppliesClusterAccessBeforeManifests(t *testing.T) {
	e := newEnv(t, testFS(withClusterAccess))
	e.mustAdd("git")
	calls := e.rec.all()
	ns := slices.Index(calls, "kube.EnsureNamespace git")
	// The protected list: Hatchyard's and Kubernetes' namespaces and every
	// bundle in the catalog, sorted.
	ca := slices.Index(calls, "kube.ApplyClusterAccess git app-pull-secrets protected=ci,default,git,hatchyard,kube-node-lease,kube-public,kube-system")
	man := slices.Index(calls, "kube.Apply git Ingress/git")
	if ns < 0 || ca < 0 || man < 0 || !(ns < ca && ca < man) {
		t.Fatalf("want namespace, then cluster access, then manifests:\n%s", strings.Join(calls, "\n"))
	}
	if e.rec.has("kube.DeleteClusterAccess") {
		t.Errorf("cluster access deleted during add:\n%s", strings.Join(calls, "\n"))
	}
}

func TestAddClusterAccessFailureStops(t *testing.T) {
	e := newEnv(t, testFS(withClusterAccess))
	e.kube.clusterAccessErr = errors.New("git needs Kubernetes 1.30 or newer (it uses a ValidatingAdmissionPolicy); this cluster does not have it.")
	err := e.add("git")
	wantErrContains(t, err, "git needs Kubernetes 1.30 or newer", "It is safe to run hatchyard add git again.")
	if e.rec.has("kube.Apply git") || e.rec.has("helm.UpgradeInstall") {
		t.Errorf("went on after the cluster access failed:\n%s", strings.Join(e.rec.all(), "\n"))
	}
}

func TestAddNoClusterAccessAppliesNothing(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.mustAdd("git")
	if e.rec.has("kube.ApplyClusterAccess") {
		t.Errorf("cluster access applied for a bundle that asks for none:\n%s", strings.Join(e.rec.all(), "\n"))
	}
}

func TestRemoveDeletesClusterAccess(t *testing.T) {
	for _, purge := range []bool{false, true} {
		// Always, even when the current revision asks for none: an earlier
		// one may have.
		for _, edit := range []func(map[string]string){nil, withClusterAccess} {
			e := newEnv(t, testFS(edit))
			e.mustAdd("git")
			e.rec.calls = nil
			if err := e.remove("git", purge, "git"); err != nil {
				t.Fatal(err)
			}
			calls := e.rec.all()
			del := slices.Index(calls, "kube.DeleteClusterAccess git")
			un := slices.Index(calls, "helm.Uninstall git/git")
			// The grant goes first, before anything else is taken down.
			if del < 0 || un < 0 || del > un {
				t.Errorf("purge=%v: want cluster access deleted before the chart:\n%s", purge, strings.Join(calls, "\n"))
			}
		}
	}
}

// withExistingEnv gives the git setup Job the env the real setup scripts
// read: the names of the outputs Hatchyard holds already.
func withExistingEnv(files map[string]string) {
	files["git/setup.yaml"] += `          env:
            - name: HATCHYARD_EXISTING_OUTPUTS
              value: {{ .ExistingOutputs | quote }}
`
}

func TestSetupPassesExistingOutputs(t *testing.T) {
	e := newEnv(t, testFS(withExistingEnv))
	e.gw.secrets["git/api-token"] = []byte("StoredApiToken123")
	e.gw.values = append(e.gw.values, "StoredApiToken123")
	e.mustAdd("git")
	if !slices.Equal(e.kube.existing, []string{"api-token"}) {
		t.Fatalf("the job got HATCHYARD_EXISTING_OUTPUTS %q, want [api-token]", e.kube.existing)
	}
	if !e.rec.has("kube.TakeSecret git hatchyard-setup-output ci-token") || e.rec.has("kube.TakeSecret git hatchyard-setup-output api-token") {
		t.Errorf("want the installer to read only ci-token from the job:\n%s", strings.Join(e.rec.all(), "\n"))
	}

	// Nothing stored: the list is empty and every output is read.
	e = newEnv(t, testFS(withExistingEnv))
	e.mustAdd("git")
	if !slices.Equal(e.kube.existing, []string{""}) || !e.rec.has("kube.TakeSecret git hatchyard-setup-output api-token,ci-token") {
		t.Errorf("existing %q, calls:\n%s", e.kube.existing, strings.Join(e.rec.all(), "\n"))
	}
}

func TestSetupMergesKeepsStoredOutputs(t *testing.T) {
	e := newEnv(t, testFS(withExistingEnv))
	e.gw.secrets["git/api-token"] = []byte("StoredApiToken123")
	e.gw.values = append(e.gw.values, "StoredApiToken123")
	e.mustAdd("git")
	if got := e.gw.secret("git", "api-token"); got != "StoredApiToken123" {
		t.Errorf("api-token = %q, want the stored value kept", got)
	}
	if got := e.gw.secret("git", "ci-token"); got != "TokcitokenRun1AbCdEf0123" {
		t.Errorf("ci-token = %q, want the job's new value", got)
	}
	if e.rec.has("gw.PutSecret git/api-token") {
		t.Error("the stored api-token was written again")
	}

	// An earlier run handed over only the missing output, then stopped:
	// with the stored one it is complete, so it is used and the job does
	// not run.
	e = newEnv(t, testFS(withExistingEnv))
	e.gw.secrets["git/api-token"] = []byte("StoredApiToken123")
	e.gw.values = append(e.gw.values, "StoredApiToken123")
	e.kube.outputSecret = map[string]string{"ci-token": "LeftCiToken0123"}
	e.mustAdd("git")
	if e.rec.has("kube.RunJob") {
		t.Error("the job ran although the leftover and the stored outputs are complete")
	}
	if e.gw.secret("git", "api-token") != "StoredApiToken123" || e.gw.secret("git", "ci-token") != "LeftCiToken0123" {
		t.Errorf("api-token %q ci-token %q", e.gw.secret("git", "api-token"), e.gw.secret("git", "ci-token"))
	}
}

func TestSetupRotateReissuesAll(t *testing.T) {
	e := newEnv(t, testFS(withExistingEnv))
	e.gw.secrets["git/api-token"] = []byte("StoredApiToken123")
	e.gw.secrets["git/ci-token"] = []byte("StoredCiToken123")
	e.gw.values = append(e.gw.values, "StoredApiToken123", "StoredCiToken123")
	// A leftover Secret would make the job's own check fail: it goes first.
	e.kube.outputSecret = map[string]string{"ci-token": "LeftCiToken0123"}
	rot := target
	rot.Rotate = true
	if err := e.in.Add(context.Background(), "git", rot, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(e.kube.existing, []string{""}) {
		t.Fatalf("the job got HATCHYARD_EXISTING_OUTPUTS %q, want empty", e.kube.existing)
	}
	if e.gw.secret("git", "api-token") != "TokapitokenRun1AbCdEf0123" || e.gw.secret("git", "ci-token") != "TokcitokenRun1AbCdEf0123" {
		t.Errorf("api-token %q ci-token %q, want both re-issued", e.gw.secret("git", "api-token"), e.gw.secret("git", "ci-token"))
	}
	calls := e.rec.all()
	del := slices.Index(calls, "kube.Delete git Secret/hatchyard-setup-output")
	run := slices.Index(calls, "kube.RunJob git Job/hatchyard-setup")
	if del < 0 || del > run {
		t.Errorf("want the leftover Secret deleted before the job runs:\n%s", strings.Join(calls, "\n"))
	}
}

// ExistingOutputs must be quoted like the other values.
func TestExistingOutputsMustBeQuoted(t *testing.T) {
	vs := CheckTemplateQuoting("setup.yaml", []byte("value: {{ .ExistingOutputs }}\n"))
	if len(vs) != 1 {
		t.Fatalf("violations %v, want one for the unquoted .ExistingOutputs", vs)
	}
}

// A --rotate whose results were not read leaves a complete output Secret,
// and the job has revoked the stored tokens: the next plain Add uses the
// leftover rather than keeping the stored values.
func TestSetupCompleteLeftoverBeatsStored(t *testing.T) {
	e := newEnv(t, testFS(withExistingEnv))
	e.gw.secrets["git/api-token"] = []byte("StoredApiToken123")
	e.gw.secrets["git/ci-token"] = []byte("StoredCiToken123")
	e.gw.values = append(e.gw.values, "StoredApiToken123", "StoredCiToken123")
	e.kube.outputSecret = map[string]string{"api-token": "RotApiToken0123", "ci-token": "RotCiToken0123"}
	e.mustAdd("git")
	if e.rec.has("kube.RunJob") {
		t.Error("the job ran")
	}
	if e.gw.secret("git", "api-token") != "RotApiToken0123" || e.gw.secret("git", "ci-token") != "RotCiToken0123" {
		t.Errorf("api-token %q ci-token %q, want the leftover values", e.gw.secret("git", "api-token"), e.gw.secret("git", "ci-token"))
	}
	if e.kube.outputSecret != nil {
		t.Error("the leftover Secret is still there")
	}
}

// PastSetup tells a rotate whether the new outputs were stored before Add
// failed.
func TestPastSetup(t *testing.T) {
	// The setup job fails: nothing was stored.
	e := newEnv(t, testFS(nil))
	e.kube.runErr = errors.New("the job failed")
	if err := e.add("git"); err == nil || PastSetup(err) {
		t.Errorf("setup failed: PastSetup(%v) = true", err)
	}
	// A later step fails: the outputs are stored.
	e = newEnv(t, testFS(nil))
	e.spec = "not a swagger document"
	err := e.add("git")
	if err == nil || !PastSetup(err) || e.gw.secret("git", "api-token") == "" {
		t.Errorf("tools step failed: PastSetup(%v) = false, or nothing stored", err)
	}
	if !PastSetup(&NotAnsweringError{Bundle: "git", Host: "git.example.com"}) || PastSetup(errors.New("x")) {
		t.Error("PastSetup is wrong for NotAnsweringError or a plain error")
	}
}

func TestRestart(t *testing.T) {
	e := newEnv(t, testFS(nil))
	if err := e.in.Restart(context.Background(), "ci"); err != nil {
		t.Fatal(err)
	}
	if !e.rec.has("kube.RestartWorkloads ci") {
		t.Errorf("calls:\n%s", strings.Join(e.rec.all(), "\n"))
	}
	if err := e.in.Restart(context.Background(), "nope"); err == nil {
		t.Error("restarted a bundle that is not in the catalog")
	}
}

func TestRenderHashFollowsThePolicyAndSettings(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.mustAdd("git")
	ctx := context.Background()
	h1, err := e.in.RenderHash(ctx, "git", target)
	if err != nil || len(h1) != 64 {
		t.Fatalf("hash %q, %v", h1, err)
	}
	if h2, _ := e.in.RenderHash(ctx, "git", target); h2 != h1 {
		t.Fatalf("same inputs gave %q then %q", h1, h2)
	}
	e.in.Policy.Scans.BlockOn = "none"
	hPolicy, _ := e.in.RenderHash(ctx, "git", target)
	if hPolicy == h1 {
		t.Fatal("a changed policy value did not change the hash")
	}
	other := target
	other.Set = map[string]string{"title": "Other"}
	if hSet, _ := e.in.RenderHash(ctx, "git", other); hSet == hPolicy {
		t.Fatal("a changed --set value did not change the hash")
	}
}

// A gateway key without the declared grants changes the hash, so
// hatchyard upgrade applies and the secrets step makes the key again.
func TestRenderHashFollowsKeyGrants(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.mustAdd("git")
	e.mustAdd("ci", "git")
	ctx := context.Background()
	h1, err := e.in.RenderHash(ctx, "ci", target)
	if err != nil {
		t.Fatal(err)
	}
	e.gw.grants["ci-scans-key"] = []string{"scans:report"}
	h2, err := e.in.RenderHash(ctx, "ci", target)
	if err != nil || h2 == h1 {
		t.Fatalf("a key with old grants did not change the hash (%v)", err)
	}
	// Once made again (a new value, so a new hash), the hash holds still.
	e.mustAdd("ci", "git")
	h3, _ := e.in.RenderHash(ctx, "ci", target)
	if h4, _ := e.in.RenderHash(ctx, "ci", target); h3 == h2 || h4 != h3 {
		t.Fatal("the hash does not settle once the key was made again")
	}
}

const ctlManifest = `name: ctl
version: 1.0.0
revision: 1
summary: Test controller.
requires: []
install:
  helm:
    repo: https://charts.example.com/
    chart: ctl
    version: 1.0.0
    values: values.yaml
secrets: []
internal: true
`

// An internal bundle with no tools (a controller such as rollouts) names no
// host and tries no web address; it is registered with no tools, so the
// gateway lists it as installed.
func TestAddInternalWithoutTools(t *testing.T) {
	e := newEnv(t, testFS(func(f map[string]string) {
		f["ctl/hatchyard.yaml"] = ctlManifest
		f["ctl/values.yaml"] = "replicas: 1\n"
	}))
	e.mustAdd("ctl")
	for _, c := range e.rec.all() {
		if strings.HasPrefix(c, "http ") {
			t.Errorf("unexpected call %s", c)
		}
	}
	b, ok := e.gw.bundles["ctl"]
	if !ok || len(b.Tools) != 0 || len(b.Scopes) != 0 || b.Revision != 1 {
		t.Errorf("registered %+v (%v), want ctl revision 1 with no tools", b, ok)
	}
	logs := strings.Join(e.logs, "\n")
	if strings.Contains(logs, "https://") {
		t.Errorf("an internal bundle's log names a web address:\n%s", logs)
	}
	if !strings.Contains(logs, "[6/7] skipped: ctl is reached only inside the cluster") {
		t.Errorf("the log does not say the web check was skipped:\n%s", logs)
	}
}

// A run that makes a key again but cannot store it revokes the new key, so
// the stored value (the old, revoked key) is not taken as current next
// time: the next run makes the key again and stores it.
func TestAddGrantsSecretStoreFailsKeyNotLeftActive(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.mustAdd("git")
	e.mustAdd("ci", "git")
	old := e.gw.secret("ci", "scans-key")
	e.gw.grants["ci-scans-key"] = []string{"scans:report"}
	e.gw.putErr = errors.New("acting_required")
	if err := e.add("ci", "git"); err == nil {
		t.Fatal("the add passed though the secret could not be stored")
	}
	if got := e.gw.keys["ci-scans-key"]; got != "revoked" {
		t.Fatalf("the key made in the failed run is %q, want revoked", got)
	}
	e.gw.putErr = nil
	e.rec.reset()
	e.mustAdd("ci", "git")
	plain := e.gw.secret("ci", "scans-key")
	if plain == old {
		t.Fatal("the next run kept the old stored value")
	}
	if e.gw.keys["ci-scans-key"] != "active" {
		t.Fatal("the next run left no active key")
	}
}
