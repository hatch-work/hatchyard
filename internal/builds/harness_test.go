package builds

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/hatch-work/hatchyard/internal/engine/build"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

const (
	testCommit = "0123456789abcdef0123456789abcdef01234567"
	newer      = "fedcba9876543210fedcba9876543210fedcba98"
	testDigest = "sha256:" + "ab" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcd"
	gitToken   = "gitea-read-token-value"
)

// fakeGateway holds secrets in memory and mints fake registry tokens.
type fakeGateway struct {
	mu      sync.Mutex
	secrets map[string]string
	bundles map[string]bool
	minted  []string
	calls   []gateway.Call
	// settings are the app settings BuildSettings answers, for any repo.
	settings []gateway.BuildSetting
	// real is a gateway on the harness's store: scan results go through
	// its RecordScan, into the store the console's scans page reads.
	real *gateway.Gateway
}

func newFakeGateway() *fakeGateway {
	return &fakeGateway{
		secrets: map[string]string{"gitea/argocd-token": gitToken, "gitea/ci-token": "gitea-ci-token-value",
			"gitea/api-token": "gitea-admin-token-value", "argocd/ci-token": "argo-ci-token-value"},
		bundles: map[string]bool{"gitea": true, "argocd": true, "registry": true},
	}
}

func (f *fakeGateway) BundleSecret(_ context.Context, b, n string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.secrets[b+"/"+n]
	if !ok {
		return nil, store.ErrNotFound
	}
	return []byte(v), nil
}

func (f *fakeGateway) PutBundleSecret(_ context.Context, b, n string, v []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.secrets[b+"/"+n] = string(v)
	return nil
}

func (f *fakeGateway) MintRegistryToken(_ context.Context, repo string, actions []string, _ time.Duration) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.minted = append(f.minted, repo+":"+strings.Join(actions, ","))
	return "eyJhbGciOiJFUzI1NiJ9.eyJzdWIiOiJxdWV1ZSJ9.c2lnbmF0dXJlLXZhbHVl", nil
}

func (f *fakeGateway) HasBundle(n string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bundles[n]
}

func (f *fakeGateway) RecordScan(ctx context.Context, sc gateway.Scan) (gateway.Scan, error) {
	return f.real.RecordScan(ctx, sc)
}

func (f *fakeGateway) OpenCodeChange(ctx context.Context, p gateway.CodePush) (model.Change, error) {
	return f.real.OpenCodeChange(ctx, p)
}

func (f *fakeGateway) BuildEnded(ctx context.Context, repo, commit string) error {
	return f.real.BuildEnded(ctx, repo, commit)
}

func (f *fakeGateway) BuildSettings(_ context.Context, _, _ string) ([]gateway.BuildSetting, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.settings, nil
}

func (f *fakeGateway) Record(_ context.Context, c gateway.Call) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, c)
	return nil
}

// fakeAPIs is the stack's Gitea and ArgoCD.
type fakeAPIs struct {
	mu       sync.Mutex
	pipeline string // .hatchyard/pipeline.yaml, "" for none
	// dockerfile is the commit's Dockerfile, "" for none.
	dockerfile string
	// branchHead is what branches/main points at; "" for testCommit.
	branchHead string
	statuses   []map[string]string
	app        map[string]any
	patches    []map[string]any
	// refuse is how many patches ArgoCD refuses next, with refusal as
	// its error; patchTries counts every patch asked for.
	refuse     int
	refusal    string
	patchTries int
	syncs      int
	hooks      []map[string]any
	// listEmpty makes the organisation's list call yard/site empty, as
	// Gitea lists a repository made a moment before its first push.
	listEmpty bool
	// listDescription is yard/site's description in the list.
	listDescription string
	ahead           map[string]int
	auth            []string
	// requestIDs are the X-Request-ID headers the requests came with.
	requestIDs []string
}

func (f *fakeAPIs) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.auth = append(f.auth, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		f.requestIDs = append(f.requestIDs, r.Header.Get("X-Request-ID"))
		body, _ := io.ReadAll(r.Body)
		p := r.URL.Path
		reply := func(v any) { json.NewEncoder(w).Encode(v) }
		switch {
		case p == "/api/v1/repos/yard/site/raw/.hatchyard/pipeline.yaml":
			if f.pipeline == "" {
				http.NotFound(w, r)
				return
			}
			io.WriteString(w, f.pipeline)
		case p == "/api/v1/repos/yard/site/raw/Dockerfile":
			if f.dockerfile == "" || r.URL.Query().Get("ref") != testCommit {
				http.NotFound(w, r)
				return
			}
			io.WriteString(w, f.dockerfile)
		case strings.HasPrefix(p, "/api/v1/repos/yard/site/statuses/"):
			var st map[string]string
			json.Unmarshal(body, &st)
			st["sha"] = strings.TrimPrefix(p, "/api/v1/repos/yard/site/statuses/")
			f.statuses = append(f.statuses, st)
			w.WriteHeader(201)
		case p == "/api/v1/repos/yard/site":
			reply(map[string]any{"full_name": "yard/site", "default_branch": "main"})
		case p == "/api/v1/repos/yard/site/branches/main":
			head := testCommit
			if f.branchHead != "" {
				head = f.branchHead
			}
			reply(map[string]any{"commit": map[string]string{"id": head}})
		case p == "/api/v1/orgs/yard/repos":
			reply([]map[string]any{{"full_name": "yard/site", "default_branch": "main", "empty": f.listEmpty, "description": f.listDescription}})
		case p == "/api/v1/repos/yard/site/hooks" && r.Method == "GET":
			reply(f.hooks)
		case p == "/api/v1/repos/yard/site/hooks" && r.Method == "POST":
			var h map[string]any
			json.Unmarshal(body, &h)
			f.hooks = append(f.hooks, h)
			w.WriteHeader(201)
		case strings.HasPrefix(p, "/api/v1/repos/yard/site/compare/"):
			reply(map[string]int{"total_commits": f.ahead[strings.TrimPrefix(p, "/api/v1/repos/yard/site/compare/")]})
		case p == "/api/v1/applications/yard-site" && r.Method == "GET":
			if f.app == nil {
				http.NotFound(w, r)
				return
			}
			reply(f.app)
		case p == "/api/v1/applications/yard-site" && r.Method == "PATCH":
			var in struct {
				Patch     string `json:"patch"`
				PatchType string `json:"patchType"`
			}
			json.Unmarshal(body, &in)
			var patch map[string]any
			json.Unmarshal([]byte(in.Patch), &patch)
			if in.PatchType != "merge" {
				t.Errorf("patch type %q", in.PatchType)
			}
			f.patchTries++
			if f.refuse > 0 {
				f.refuse--
				w.WriteHeader(400)
				reply(map[string]any{"error": f.refusal, "code": 3, "message": f.refusal})
				return
			}
			f.patches = append(f.patches, patch)
		case p == "/api/v1/applications/yard-site/sync":
			f.syncs++
		case strings.HasPrefix(p, "/api/v1/applications/") && r.Method == "GET":
			http.NotFound(w, r)
		case p == "/api/v1/applications" && r.Method == "GET":
			// The first start's baseline reads the applications: none.
			w.Write([]byte(`{"items":[]}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, p)
			http.NotFound(w, r)
		}
	})
}

func siteApp(deployed string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"name": "yard-site", "annotations": map[string]string{
			"hatchyard.dev/source-repo": "yard/site", "hatchyard.dev/deployed-sha": deployed}},
		"spec": map[string]any{"destination": map[string]any{"namespace": "site"},
			"source": map[string]any{"kustomize": map[string]any{"images": []string{"other=other@sha256:1", "registry.registry.svc.cluster.local:5000/yard/site=old"}}}},
	}
}

// jobEnd is how the fake cluster ends a Job of a role.
type jobEnd struct {
	fail   bool
	reason string
	hold   bool // never ends
	// podReason is the pod's status reason, such as Evicted.
	podReason string
	// summary is a scan pod's termination message (the counts); empty
	// is a clean image, noSummary a scan that wrote none.
	summary   string
	noSummary bool
}

// Scan counts as the scan container writes them.
const (
	cleanScan    = "hatchyard-scan v1 C=0 F=0 H=0 M=0 L=0 U=0 sC=0 sH=0 sO=0\n"
	criticalScan = "hatchyard-scan v1 C=1 F=1 H=1 M=2 L=0 U=0 sC=1 sH=0 sO=0\n"
)

// fakeCluster plays the cluster: each started Job gets a pod (kaniko
// stopped with the digest as its message) and the end its role is told.
type fakeCluster struct {
	c    *fake.Clientset
	mu   sync.Mutex
	ends map[string]jobEnd // by role: image-build, image-scan
	seen map[string]*batchv1.Job
}

func newFakeCluster(t *testing.T) *fakeCluster {
	c := fake.NewClientset(&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "registry", Namespace: "registry"}, Status: appsv1.StatefulSetStatus{ReadyReplicas: 1}})
	if err := build.Prepare(context.Background(), c, []string{"203.0.113.7"}); err != nil {
		t.Fatal(err)
	}
	return &fakeCluster{c: c, ends: map[string]jobEnd{}, seen: map[string]*batchv1.Job{}}
}

func (f *fakeCluster) play(ctx context.Context) {
	for ctx.Err() == nil {
		jobs, _ := f.c.BatchV1().Jobs(build.Namespace).List(ctx, metav1.ListOptions{})
		for i := range jobs.Items {
			j := jobs.Items[i]
			if (j.Spec.Suspend != nil && *j.Spec.Suspend) || len(j.Status.Conditions) > 0 {
				continue
			}
			f.mu.Lock()
			_, done := f.seen[j.Name]
			end := f.ends[j.Labels["hatchyard.dev/role"]]
			if !done {
				f.seen[j.Name] = j.DeepCopy()
			}
			f.mu.Unlock()
			if done || end.hold {
				continue
			}
			name, msg := "kaniko", testDigest+"\n"
			if j.Labels["hatchyard.dev/role"] == "image-scan" {
				name, msg = "trivy", end.summary
				if msg == "" && !end.noSummary {
					msg = cleanScan
				}
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: j.Name + "-pod", Namespace: build.Namespace,
				Labels: map[string]string{"hatchyard.dev/build": j.Name}},
				Status: corev1.PodStatus{Reason: end.podReason, ContainerStatuses: []corev1.ContainerStatus{{Name: name,
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: msg}}}}}}
			f.c.CoreV1().Pods(build.Namespace).Create(ctx, pod, metav1.CreateOptions{})
			cond := batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}
			if end.fail {
				cond = batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: end.reason}
			}
			j.Status.Conditions = []batchv1.JobCondition{cond}
			f.c.BatchV1().Jobs(build.Namespace).UpdateStatus(ctx, &j, metav1.UpdateOptions{})
		}
		time.Sleep(3 * time.Millisecond)
	}
}

func (f *fakeCluster) job(name string) *batchv1.Job {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seen[name]
}

func (f *fakeCluster) jobsOfRole(role string) []*batchv1.Job {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*batchv1.Job
	for _, j := range f.seen {
		if j.Labels["hatchyard.dev/role"] == role {
			out = append(out, j)
		}
	}
	return out
}

type harness struct {
	t   *testing.T
	gw  *fakeGateway
	api *fakeAPIs
	kc  *fakeCluster
	st  *store.Store
	svc *Service
	srv *httptest.Server
	// ended records what OnEnd was told.
	ended endRecorder
}

// endRecorder keeps each build's end as OnEnd tells it: whether a failure
// was the platform's.
type endRecorder struct {
	mu       sync.Mutex
	platform map[int64]bool
}

func (e *endRecorder) note(b model.Build, platform bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.platform == nil {
		e.platform = map[int64]bool{}
	}
	e.platform[b.ID] = platform
}

func (e *endRecorder) of(id int64) (platform, told bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	platform, told = e.platform[id]
	return platform, told
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, gw: newFakeGateway(), api: &fakeAPIs{app: siteApp(""), ahead: map[string]int{}}, kc: newFakeCluster(t)}
	st, err := store.Open(filepath.Join(t.TempDir(), "gw.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h.st = st
	if h.gw.real, err = gateway.New(st, gateway.Options{}); err != nil {
		t.Fatal(err)
	}
	h.srv = httptest.NewServer(h.api.handler(t)) // 127.0.0.1
	t.Cleanup(h.srv.Close)
	h.svc = h.newService()
	return h
}

func (h *harness) newService() *Service {
	svc, err := New(h.gw, h.st, h.kc.c, Config{Domain: "example.com", GiteaURL: h.srv.URL, ArgoURL: h.srv.URL,
		HookURL: "http://hatchyard.hatchyard.svc.cluster.local/hooks/builds", HTTP: h.srv.Client(),
		Poll: 5 * time.Millisecond, LogEvery: 5 * time.Millisecond, HookEvery: time.Hour, Idle: 10 * time.Millisecond,
		HandoverWait: 300 * time.Millisecond, OnEnd: h.ended.note})
	if err != nil {
		h.t.Fatal(err)
	}
	// The hook keeper leaves yard/site alone unless a test asks for it:
	// its first build would race the test's own.
	svc.hooked["yard/site"] = time.Now()
	return svc
}

// start runs the cluster and the queue until the test ends; the returned
// func stops the queue alone (a gateway restart).
func (h *harness) start(svc *Service) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go h.kc.play(ctx)
	qctx, qcancel := context.WithCancel(ctx)
	go func() { svc.Run(qctx); close(done) }()
	h.t.Cleanup(func() { cancel(); <-done })
	return func() { qcancel(); <-done }
}

// deliver posts a push webhook for yard/site signed with secret.
func (h *harness) deliver(handler http.Handler, path, secret, event string, payload any) *httptest.ResponseRecorder {
	body, _ := json.Marshal(payload)
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	mux := http.NewServeMux()
	mux.Handle(gateway.BuildHookPattern, handler)
	req := httptest.NewRequest("POST", path, strings.NewReader(string(body)))
	req.Header.Set("X-Gitea-Signature", hex.EncodeToString(m.Sum(nil)))
	req.Header.Set("X-Gitea-Event", event)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func push(ref, after string) map[string]any {
	return map[string]any{"ref": ref, "after": after, "repository": map[string]any{"full_name": "yard/site"}}
}

// secretFor is the repository's webhook secret, making the key.
func (h *harness) secretFor(repo string) string {
	key, err := h.svc.webhookKey(context.Background(), true)
	if err != nil {
		h.t.Fatal(err)
	}
	return repoSecret(key, repo)
}

// waitFinal waits for a build to end.
func (h *harness) waitFinal(id int64) string {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		b, err := h.st.GetBuild(id)
		if err == nil && b.Final() {
			return b.State
		}
		time.Sleep(5 * time.Millisecond)
	}
	b, _ := h.st.GetBuild(id)
	h.t.Fatalf("build %d did not end: %+v", id, b)
	return ""
}

// waitChange waits until the one change the gateway has is past building:
// a build is stored as ended before the change queue hears of it, since
// each component's end must be visible to the others' (BuildEnded).
func (h *harness) waitChange() model.Change {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		list, err := h.gw.real.ListChanges(context.Background(), gateway.ChangeQuery{All: true})
		if err == nil && len(list.Changes) == 1 && list.Changes[0].State != model.ChangeBuilding {
			return h.onlyChange()
		}
		time.Sleep(5 * time.Millisecond)
	}
	return h.onlyChange()
}

// waitSummary waits until the last commit status set is hatchyard/build
// in state: the summary is set again after each component's end is stored.
func (h *harness) waitSummary(state string) {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if st := h.statuses(); len(st) > 0 && st[len(st)-1]["context"] == "hatchyard/build" && st[len(st)-1]["state"] == state {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatalf("summary not %s: %v", state, h.statuses())
}

// onlyChange is the one change the gateway has.
func (h *harness) onlyChange() model.Change {
	h.t.Helper()
	list, err := h.gw.real.ListChanges(context.Background(), gateway.ChangeQuery{All: true})
	if err != nil || len(list.Changes) != 1 {
		h.t.Fatalf("changes %+v %v", list.Changes, err)
	}
	v, err := h.gw.real.GetChange(context.Background(), list.Changes[0].Number)
	if err != nil {
		h.t.Fatal(err)
	}
	return v.Change
}

// goLive approves change n as the operator and runs the change queue, with
// this build queue as what puts images live, until n is live.
func (h *harness) goLive(n int64) {
	h.t.Helper()
	h.gw.real.SetImageReleaser(h.svc)
	if _, err := h.gw.real.ApproveChange(context.Background(), model.ChangeActor{Operator: true}, n, "ok"); err != nil {
		h.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.gw.real.RunChanges(ctx)
	for range 2000 {
		v, err := h.gw.real.GetChange(context.Background(), n)
		if err == nil && v.Change.State == model.ChangeLive {
			return
		}
		if err == nil && !v.Change.State.Open() && v.Change.State != model.ChangeGoingLive {
			h.t.Fatalf("change %d ended %s: %s", n, v.Change.State, v.Change.StateReason)
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatalf("change %d did not go live", n)
}

func (h *harness) statuses() []map[string]string {
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	return append([]map[string]string(nil), h.api.statuses...)
}
