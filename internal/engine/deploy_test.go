package engine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	k8syaml "k8s.io/apimachinery/pkg/util/yaml"

	recipesfs "github.com/hatch-work/hatchyard/recipes"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

const (
	credValue    = "sk-test-the-bound-openai-key-0123456789"
	sessionValue = "jwt-session-of-the-new-admin-0123456789"
	apiKeyValue  = "sk-the-new-api-key-of-the-admin-0123456789"
)

type applyCall struct {
	ns   string
	docs []map[string]any
}

type fakeCluster struct {
	mu           sync.Mutex
	calls        []string
	nsLabels     map[string]map[string]string
	applies      []applyCall
	hosts        []cluster.IngressHost
	ready        bool
	logTail      string
	removed      []string
	purged       bool
	ensureErr    error
	nsHeld       string
	nsAppID      string
	nothingThere bool
	kept         map[string]bool
	// answers are the app's answers to bootstrap requests, by "METHOD
	// path"; requests records them.
	answers  map[string]cluster.AppAnswer
	app      func(cluster.HTTPCall) cluster.AppAnswer
	reqErr   error
	requests []cluster.HTTPCall
	// failKind makes an apply holding an object of that kind fail.
	failKind string
	// The shared database instances (shared_test.go).
	admin         shareddb.Admin
	execs         []execCall
	execErr       error
	accessRemoved []string
}

func (c *fakeCluster) AppRequest(ctx context.Context, ns, appID, app string, port int, call cluster.HTTPCall, maxBody int64) (cluster.AppAnswer, error) {
	c.note("request " + call.Method + " " + call.Path)
	c.mu.Lock()
	c.requests = append(c.requests, call)
	c.mu.Unlock()
	if c.reqErr != nil {
		return cluster.AppAnswer{}, c.reqErr
	}
	if c.app != nil {
		return c.app(call), nil
	}
	a, ok := c.answers[call.Method+" "+call.Path]
	if !ok {
		return cluster.AppAnswer{Status: 404, Body: []byte(`{"detail":"not found"}`)}, nil
	}
	return a, nil
}

func (c *fakeCluster) note(s string) {
	c.mu.Lock()
	c.calls = append(c.calls, s)
	c.mu.Unlock()
}

func (c *fakeCluster) EnsureAppNamespace(ctx context.Context, ns, appID string, labels map[string]string) (string, error) {
	c.note("namespace " + ns)
	c.nsAppID = appID
	if c.nsLabels == nil {
		c.nsLabels = map[string]map[string]string{}
	}
	c.nsLabels[ns] = labels
	return c.nsHeld, c.ensureErr
}

func (c *fakeCluster) Apply(ctx context.Context, ns string, manifests []byte) error {
	var docs []map[string]any
	dec := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifests), 4096)
	for {
		var d map[string]any
		if err := dec.Decode(&d); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
		if len(d) > 0 {
			docs = append(docs, d)
		}
	}
	for _, d := range docs {
		if c.failKind != "" && d["kind"] == c.failKind {
			return errors.New("the cluster refused the " + c.failKind)
		}
	}
	c.mu.Lock()
	c.applies = append(c.applies, applyCall{ns: ns, docs: docs})
	c.mu.Unlock()
	c.note("apply " + ns)
	return nil
}

func (c *fakeCluster) IngressHosts(ctx context.Context) ([]cluster.IngressHost, error) {
	return c.hosts, nil
}

func (c *fakeCluster) NodeIPs(ctx context.Context) ([]string, error) {
	return []string{"203.0.113.10"}, nil
}

func (c *fakeCluster) AppReady(ctx context.Context, ns, name, kind string) (bool, string, error) {
	c.note("ready? " + kind + "/" + name)
	return c.ready, "0 of 1 ready", nil
}

func (c *fakeCluster) AppLogTail(ctx context.Context, ns, app string, lines int) string {
	return c.logTail
}

func (c *fakeCluster) RemoveApp(ctx context.Context, ns, appID string, purge bool) (bool, error) {
	c.removed = append(c.removed, ns+"/"+appID)
	c.purged = purge
	return !purge && !c.nothingThere, nil
}

func (c *fakeCluster) PruneApp(ctx context.Context, ns, appID string, keep map[string]bool) ([]string, error) {
	c.kept = keep
	return nil, nil
}

func (c *fakeCluster) KeepAppData(ctx context.Context, ns, appID string) error {
	c.note("keep " + ns)
	return nil
}

type fakeGateway struct {
	mu          sync.Mutex
	apps        map[string]gateway.App
	secrets     gateway.AppSecrets
	generated   map[string]string
	outputs     map[string]string
	reports     []gateway.AppStatus
	failReports int
}

func (g *fakeGateway) PutAppOutput(ctx context.Context, id, name string, value []byte) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.outputs == nil {
		g.outputs = map[string]string{}
	}
	g.outputs[name] = string(value)
	return nil
}

func (g *fakeGateway) App(ctx context.Context, id string) (gateway.App, error) {
	a, ok := g.apps[id]
	if !ok {
		return a, errors.New("not found")
	}
	return a, nil
}

func (g *fakeGateway) AppSecrets(ctx context.Context, id string) (gateway.AppSecrets, error) {
	return g.secrets, nil
}

func (g *fakeGateway) PutAppGenerated(ctx context.Context, id, name string, value []byte) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.generated == nil {
		g.generated = map[string]string{}
	}
	g.generated[name] = string(value)
	return nil
}

func (g *fakeGateway) ReportApp(ctx context.Context, id string, st gateway.AppStatus) (gateway.App, error) {
	g.mu.Lock()
	if g.failReports > 0 {
		g.failReports--
		g.mu.Unlock()
		return gateway.App{}, errors.New("the gateway could not be reached")
	}
	g.reports = append(g.reports, st)
	g.mu.Unlock()
	return g.apps[id], nil
}

const appID = "0123456789abcdef0123456789abcdef"

func testApp(t *testing.T, name, recipe string) gateway.App {
	t.Helper()
	digest, err := recipes.Digest(recipesfs.FS, recipe)
	if err != nil {
		t.Fatal(err)
	}
	all, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	return gateway.App{ID: appID, Name: name, Recipe: recipe, RecipeVersion: all[recipe].Version, RecipeSHA256: digest,
		Namespace: "app-" + name, Size: "small", Config: map[string]string{}, State: "new"}
}

type harness struct {
	e    *Engine
	c    *fakeCluster
	g    *fakeGateway
	logs *strings.Builder
}

func newHarness(t *testing.T, app gateway.App) harness {
	t.Helper()
	c := &fakeCluster{ready: true, answers: map[string]cluster.AppAnswer{
		"POST /api/v1/auths/signup":  {Status: 200, Body: []byte(`{"id":"u1","token":"` + sessionValue + `","role":"admin"}`)},
		"POST /api/v1/auths/api_key": {Status: 200, Body: []byte(`{"api_key":"` + apiKeyValue + `"}`)},
	}}
	g := &fakeGateway{apps: map[string]gateway.App{app.ID: app}, secrets: gateway.AppSecrets{
		HashKey: "private-hash-key-of-the-app", Creds: map[string]map[string]string{"openai": {"key": credValue}}, Generated: map[string]string{},
	}}
	logs := &strings.Builder{}
	var mu sync.Mutex
	e := &Engine{Cluster: c, Gateway: g, Recipes: recipesfs.FS, Domain: "example.com",
		Log:  func(s string) { mu.Lock(); logs.WriteString(s + "\n"); mu.Unlock() },
		Poll: time.Millisecond, Progress: time.Millisecond, MaxWait: 200 * time.Millisecond}
	return harness{e: e, c: c, g: g, logs: logs}
}

func request(action string, app gateway.App) gateway.InstallRequest {
	return gateway.InstallRequest{ID: "r1", Kind: "recipe", Action: action, App: app.ID, Recipe: app.Recipe + "@" + app.RecipeVersion}
}

func TestDeployAppWithDependencyAndCredential(t *testing.T) {
	app := testApp(t, "chat", "open-webui")
	h := newHarness(t, app)
	h.c.hosts = []cluster.IngressHost{{Namespace: "gitea", Name: "gitea", Host: "gitea.example.com"}, {Namespace: "app-chat", Name: "chat-h-http", Host: "chat.example.com"}}
	res, err := h.e.Run(context.Background(), request("add", app))
	if err != nil {
		t.Fatalf("run: %v\nlogs:\n%s", err, h.logs)
	}
	if strings.Join(res.URLs, ",") != "https://chat.example.com" {
		t.Fatalf("urls %v", res.URLs)
	}

	// The namespace goes through its own path with the generator's labels.
	l := h.c.nsLabels["app-chat"]
	if l["pod-security.kubernetes.io/enforce"] != "baseline" || l["pod-security.kubernetes.io/warn"] != "restricted" ||
		l["pod-security.kubernetes.io/audit"] != "restricted" || l["hatchyard.dev/app"] != "chat" {
		t.Fatalf("namespace labels %v", l)
	}
	if h.c.calls[0] != "namespace app-chat" {
		t.Fatalf("first call %q, want the namespace", h.c.calls[0])
	}

	// Dependency first, then the app, then (after its bootstrap) its
	// Ingress; nothing cluster-wide through Apply.
	if len(h.c.applies) != 3 {
		t.Fatalf("%d applies", len(h.c.applies))
	}
	for i, want := range []string{"chat-d-db", "chat"} {
		found := false
		for _, d := range h.c.applies[i].docs {
			md := d["metadata"].(map[string]any)
			if d["kind"] == "Namespace" {
				t.Fatalf("apply %d holds a Namespace", i)
			}
			if md["namespace"] != "app-chat" {
				t.Fatalf("apply %d puts %s in %v", i, d["kind"], md["namespace"])
			}
			if (d["kind"] == "Deployment" || d["kind"] == "Rollout") && md["name"] == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("apply %d is not %s", i, want)
		}
	}

	// The credential is only in the Secret.
	var inSecret bool
	for _, a := range h.c.applies {
		for _, d := range a.docs {
			var buf bytes.Buffer
			buf.WriteString(toString(d))
			if strings.Contains(buf.String(), credValue) {
				if d["kind"] != "Secret" {
					t.Fatalf("the credential is in a %s", d["kind"])
				}
				inSecret = true
			}
		}
	}
	if !inSecret {
		t.Fatal("the credential is not in the app's Secret")
	}

	// Generated values are made once and kept in the gateway.
	if h.g.generated["chat.session_key"] == "" || h.g.generated["chat-d-db.password"] == "" {
		t.Fatalf("generated %v", keys(h.g.generated))
	}
	for _, v := range append([]string{credValue}, values(h.g.generated)...) {
		if strings.Contains(h.logs.String(), v) {
			t.Fatalf("logs show a value:\n%s", h.logs)
		}
	}
	// State reports: installing, then running with the host.
	n := len(h.g.reports)
	if n < 2 || h.g.reports[0].State != "installing" || h.g.reports[n-1].State != "running" || h.g.reports[n-1].Hosts[0] != "chat.example.com" {
		t.Fatalf("reports %+v", h.g.reports)
	}
}

func TestDeployKeepsGeneratedValues(t *testing.T) {
	app := testApp(t, "chat", "open-webui")
	h := newHarness(t, app)
	h.g.secrets.Generated = map[string]string{"chat.session_key": "kept-session-key-value", "chat-d-db.password": "kept-db-password-value"}
	h.g.secrets.Outputs = setUp("chat")
	if _, err := h.e.Run(context.Background(), request("upgrade", app)); err != nil {
		t.Fatal(err)
	}
	if len(h.g.generated) != 0 {
		t.Fatalf("made new values on upgrade: %v", keys(h.g.generated))
	}
	var sawKept bool
	for _, a := range h.c.applies {
		for _, d := range a.docs {
			sawKept = sawKept || (d["kind"] == "Secret" && strings.Contains(toString(d), "kept-db-password-value"))
		}
	}
	if !sawKept {
		t.Fatal("the kept password was not used")
	}
}

// With personal sign-in on, the gateway sends the app's sign-in client:
// its settings go to the app's Secret, the secret nowhere else (not the
// pod spec, not the run's log). Without it, none of them.
func TestDeployRendersPersonalSignin(t *testing.T) {
	const clientSecret = "app-sign-in-client-secret-value"
	for _, on := range []bool{true, false} {
		app := testApp(t, "chat", "open-webui")
		h := newHarness(t, app)
		h.g.secrets.Outputs = setUp("chat")
		if on {
			h.g.secrets.Login = map[string]string{"client_id": "a10", "client_secret": clientSecret, "issuer": "https://console.example.com"}
		}
		if _, err := h.e.Run(context.Background(), request("upgrade", app)); err != nil {
			t.Fatal(err)
		}
		inSecret, elsewhere, discovery := false, false, false
		for _, a := range h.c.applies {
			for _, d := range a.docs {
				s := toString(d)
				if d["kind"] == "Secret" {
					inSecret = inSecret || strings.Contains(s, clientSecret)
					discovery = discovery || strings.Contains(s, "https://console.example.com/.well-known/openid-configuration")
				} else if strings.Contains(s, clientSecret) || strings.Contains(s, "OAUTH_CLIENT_SECRET") && !strings.Contains(s, "secretKeyRef") {
					elsewhere = true
				}
			}
		}
		if inSecret != on || discovery != on || elsewhere || strings.Contains(h.logs.String(), clientSecret) {
			t.Fatalf("on=%v: in the Secret %v, discovery %v, elsewhere %v\nlogs:\n%s", on, inSecret, discovery, elsewhere, h.logs)
		}
	}
}

func TestDeployRefusesATakenHost(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	h := newHarness(t, app)
	h.c.hosts = []cluster.IngressHost{{Namespace: "app-other", Name: "other-h-http", Host: "status.example.com"}}
	_, err := h.e.Run(context.Background(), request("add", app))
	if err == nil || !strings.Contains(err.Error(), "status.example.com is already served") {
		t.Fatalf("err %v", err)
	}
	if len(h.c.applies) != 0 || len(h.c.nsLabels) != 0 {
		t.Fatal("something was applied")
	}
	if last := h.g.reports[len(h.g.reports)-1]; last.State != "failed" {
		t.Fatalf("last report %+v", last)
	}
}

func TestDeployRefusesNamesThatDoNotFit(t *testing.T) {
	app := testApp(t, strings.Repeat("a", 56), "open-webui")
	h := newHarness(t, app)
	_, err := h.e.Run(context.Background(), request("add", app))
	if err == nil || !strings.Contains(err.Error(), "longer than 63") {
		t.Fatalf("err %v", err)
	}
	if len(h.c.applies) != 0 {
		t.Fatal("something was applied")
	}
}

func TestDeployRefusesARecipeThatDiffers(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	app.RecipeSHA256 = strings.Repeat("0", 64)
	h := newHarness(t, app)
	_, err := h.e.Run(context.Background(), request("add", app))
	if err == nil || !strings.Contains(err.Error(), "not the one") {
		t.Fatalf("err %v", err)
	}
	app2 := testApp(t, "x", "uptime-kuma")
	app2.Recipe = "not-built-in"
	h2 := newHarness(t, app2)
	if _, err := h2.e.Run(context.Background(), gateway.InstallRequest{Kind: "recipe", Action: "add", App: app2.ID}); err == nil || !strings.Contains(err.Error(), "not built into hatchyard") {
		t.Fatalf("unknown recipe: %v", err)
	}
}

func TestDeployFailedStartReportsAScrubbedLog(t *testing.T) {
	app := testApp(t, "chat", "open-webui")
	h := newHarness(t, app)
	h.c.ready = false
	h.c.logTail = "starting\nusing key " + credValue + "\ncrashed"
	_, err := h.e.Run(context.Background(), request("add", app))
	if err == nil || !strings.Contains(err.Error(), "did not become ready") || !strings.Contains(err.Error(), "crashed") {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(err.Error(), credValue) {
		t.Fatalf("the error shows the credential: %v", err)
	}
	last := h.g.reports[len(h.g.reports)-1]
	if last.State != "failed" || strings.Contains(last.Message, credValue) {
		t.Fatalf("last report %+v", last)
	}
	// It stopped at the dependency: the app itself was never applied.
	if len(h.c.applies) != 1 {
		t.Fatalf("%d applies after the dependency failed", len(h.c.applies))
	}
}

func TestRemoveKeepsDataUnlessPurged(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	h := newHarness(t, app)
	if _, err := h.e.Run(context.Background(), request("remove", app)); err != nil {
		t.Fatal(err)
	}
	if len(h.c.removed) != 1 || h.c.removed[0] != "app-status/"+app.ID || h.c.purged {
		t.Fatalf("removed %v purge %v", h.c.removed, h.c.purged)
	}
	last := h.g.reports[len(h.g.reports)-1]
	if last.State != "removed" || last.Purged || !last.DataKept || last.Message != "removed; its data is kept until you delete it" {
		t.Fatalf("last report %+v", last)
	}
	req := request("remove", app)
	req.Purge = true
	if _, err := h.e.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if last := h.g.reports[len(h.g.reports)-1]; !h.c.purged || !last.Purged {
		t.Fatalf("purge: %+v", last)
	}
}

func TestDeployRefusesAStaleRequest(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	h := newHarness(t, app)
	req := request("add", app)
	req.Recipe = "uptime-kuma@0.0.1"
	if _, err := h.e.Run(context.Background(), req); err == nil || !strings.Contains(err.Error(), "queue it again") {
		t.Fatalf("err %v", err)
	}
}

func toString(d map[string]any) string {
	var b strings.Builder
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			// Sorted, so tests that look for a run of keys pass every time.
			ks := make([]string, 0, len(x))
			for k := range x {
				ks = append(ks, k)
			}
			sort.Strings(ks)
			for _, k := range ks {
				b.WriteString(k + "=")
				walk(x[k])
			}
		case []any:
			for _, y := range x {
				walk(y)
			}
		case string:
			b.WriteString(x + ";")
		}
	}
	walk(d)
	return b.String()
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func values(m map[string]string) []string {
	var out []string
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// An install reads its apps' readiness every second unless told otherwise:
// a five-second poll left each app of a stack up to five seconds longer in
// installing after it was ready.
func TestReadyPollDefaultsToOneSecond(t *testing.T) {
	if got := (&Engine{}).readyPoll(); got != time.Second {
		t.Fatalf("default ready poll %s, want %s", got, time.Second)
	}
	if got := (&Engine{Poll: 3 * time.Millisecond}).readyPoll(); got != 3*time.Millisecond {
		t.Fatalf("ready poll with Poll set: %s", got)
	}
}
