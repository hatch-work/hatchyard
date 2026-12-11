package gateway

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// --- the tracker, on a fake clock ---

func TestProblemTrackerStartsLastsAlertsOnceAndClears(t *testing.T) {
	tr := problemTracker{open: map[string]*openProblem{}}
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	f := finding{base: "app:a1", kind: model.ProblemAppFailed, app: "a1", recipe: "open-webui", detail: "chat is failed."}
	after := 15 * time.Minute

	tr.observe(t0, "inst", []finding{f}, unknownSet{})
	ps := tr.list()
	if len(ps) != 1 || ps[0].Since != t0 || ps[0].ClearedAt != nil || ps[0].Install != "inst" || ps[0].App != "a1" || ps[0].Recipe != "open-webui" {
		t.Fatalf("started: %+v", ps)
	}
	id := ps[0].ID
	if due, _ := tr.due(t0.Add(14*time.Minute), after); len(due) != 0 {
		t.Fatalf("alerted before it lasted: %+v", due)
	}
	tr.observe(t0.Add(15*time.Minute), "inst", []finding{f}, unknownSet{})
	due, bases := tr.due(t0.Add(15*time.Minute), after)
	if len(due) != 1 || due[0].ID != id || bases[0] != "app:a1" {
		t.Fatalf("not alerted once it lasted: %+v", due)
	}
	tr.observe(t0.Add(16*time.Minute), "inst", []finding{f}, unknownSet{})
	if due, _ := tr.due(t0.Add(30*time.Minute), after); len(due) != 0 {
		t.Fatalf("alerted twice: %+v", due)
	}
	// Unknown this time: neither cleared nor started again.
	var u unknownSet
	u.prefix("app:")
	tr.observe(t0.Add(17*time.Minute), "inst", nil, u)
	if ps := tr.list(); len(ps) != 1 || ps[0].ID != id || ps[0].ClearedAt != nil {
		t.Fatalf("an unknown problem changed: %+v", ps)
	}
	// Gone: cleared, kept with cleared_at.
	clearAt := t0.Add(18 * time.Minute)
	tr.observe(clearAt, "inst", nil, unknownSet{})
	ps = tr.list()
	if len(ps) != 1 || ps[0].ID != id || ps[0].ClearedAt == nil || !ps[0].ClearedAt.Equal(clearAt) {
		t.Fatalf("not cleared: %+v", ps)
	}
	// Back again: a new problem with a new id, and a new alert later.
	back := t0.Add(20 * time.Minute)
	tr.observe(back, "inst", []finding{f}, unknownSet{})
	ps = tr.list()
	if len(ps) != 2 || ps[0].ClearedAt != nil || ps[0].ID == id || ps[0].Since != back || ps[1].ID != id {
		t.Fatalf("came back: %+v", ps)
	}
	if due, _ := tr.due(back.Add(15*time.Minute), after); len(due) != 1 {
		t.Fatalf("a problem that came back was not alerted: %+v", due)
	}
	// A day after it cleared, the cleared one is gone from the list.
	tr.observe(clearAt.Add(24*time.Hour), "inst", []finding{f}, unknownSet{})
	if ps := tr.list(); len(ps) != 1 || ps[0].ClearedAt != nil {
		t.Fatalf("kept past a day: %+v", ps)
	}
}

func TestProblemTrackerTriesTheFixOnceAfterItsWait(t *testing.T) {
	tr := problemTracker{open: map[string]*openProblem{}}
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	tries := 0
	f := finding{base: "app:a1", kind: model.ProblemAppNotReady, detail: "not ready.", fixAfter: 5 * time.Minute,
		fix: func(context.Context) string { tries++; return "Tried." }}
	for m := 0; m <= 10; m++ {
		for _, fx := range tr.observe(t0.Add(time.Duration(m)*time.Minute), "", []finding{f}, unknownSet{}) {
			if m < 5 {
				t.Fatalf("fix due at minute %d", m)
			}
			tr.note(fx.base, fx.fix(context.Background()))
		}
	}
	if tries != 1 {
		t.Fatalf("the fix ran %d times", tries)
	}
	if ps := tr.list(); !strings.HasSuffix(ps[0].Detail, "not ready. Tried.") {
		t.Fatalf("detail %q", ps[0].Detail)
	}
}

// --- the detectors ---

// fakeHealth is a HealthCluster: the sleep harness's workloads, and nodes
// and shared instances set by hand.
type fakeHealth struct {
	*fakeSleepCluster
	mu      sync.Mutex
	nodes   []NodeHealth
	data    []Workload
	nodeErr error
}

func (f *fakeHealth) Nodes(context.Context) ([]NodeHealth, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nodes, f.nodeErr
}

func (f *fakeHealth) DataInstances(context.Context) ([]Workload, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.data, nil
}

type captured struct {
	msg, key string
	tags     map[string]string
}

type healthHarness struct {
	*sleepHarness
	health *fakeHealth
	mu     sync.Mutex
	alerts []captured
}

func newHealthHarness(t *testing.T) *healthHarness {
	t.Helper()
	h := &healthHarness{sleepHarness: newSleepHarness(t)}
	h.health = &fakeHealth{fakeSleepCluster: h.cluster}
	h.g.SetHealthCluster(h.health)
	// The app's credential is bound, so it can be applied again.
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/apps/"+h.id+"/secrets/openai.key", map[string]string{"value": openAIValue}); code != http.StatusNoContent {
		t.Fatalf("bind: %d %s", code, raw)
	}
	h.g.health.capture = func(_ context.Context, msg, key string, tags map[string]string) {
		h.mu.Lock()
		h.alerts = append(h.alerts, captured{msg, key, tags})
		h.mu.Unlock()
	}
	return h
}

// tick moves the clock d and runs the health check.
func (h *healthHarness) tick(d time.Duration) []Problem {
	h.clock.add(d)
	h.g.HealthTick(context.Background())
	return h.g.Problems()
}

func (h *healthHarness) alertCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.alerts)
}

func openOnly(ps []Problem) []Problem {
	var out []Problem
	for _, p := range ps {
		if p.ClearedAt == nil {
			out = append(out, p)
		}
	}
	return out
}

func (h *healthHarness) openRequests(t *testing.T) []InstallRequest {
	t.Helper()
	rs, err := h.g.store.OpenInstallRequests()
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

func TestHealthFailedAppIsAppliedAgainThenAlerted(t *testing.T) {
	h := newHealthHarness(t)
	h.report(t, h.id, "failed")
	ps := openOnly(h.tick(0))
	if len(ps) != 1 || ps[0].Kind != model.ProblemAppFailed || ps[0].App != h.id || ps[0].Recipe != "open-webui" || ps[0].Install != h.g.InstallID() {
		t.Fatalf("problems %+v", ps)
	}
	// The fix: one upgrade request to the revision it runs, by the health check.
	rs := h.openRequests(t)
	if len(rs) != 1 || rs[0].KeyName != HealthKeyName || rs[0].Action != "upgrade" || rs[0].App != h.id || rs[0].RecipeSHA256 != "" {
		t.Fatalf("requests %+v", rs)
	}
	if !strings.Contains(ps[0].Detail, "asked the agent to apply it again") {
		t.Fatalf("detail %q", ps[0].Detail)
	}
	id := ps[0].ID
	// Its own request does not end the problem, and nothing is asked twice.
	for i := 0; i < 14; i++ {
		ps = openOnly(h.tick(time.Minute))
		if len(ps) != 1 || ps[0].ID != id {
			t.Fatalf("minute %d: %+v", i+1, ps)
		}
	}
	if n := len(h.openRequests(t)); n != 1 || h.alertCount() != 0 {
		t.Fatalf("requests %d, alerts %d before 15 minutes", n, h.alertCount())
	}
	h.tick(time.Minute)
	h.tick(time.Minute)
	if h.alertCount() != 1 {
		t.Fatalf("alerts %d, want 1", h.alertCount())
	}
	a := h.alerts[0]
	if a.tags["install_id"] != h.g.InstallID() || a.tags["app_id"] != h.id || a.tags["recipe"] != "open-webui" || a.tags["kind"] != model.ProblemAppFailed {
		t.Fatalf("tags %v", a.tags)
	}
	if strings.Contains(a.msg, "chat") || a.key == "" || strings.Contains(a.key, h.id) {
		t.Fatalf("the alert names the app: %q %q", a.msg, a.key)
	}
	// It runs again: cleared.
	h.report(t, h.id, "running", "chat.example.com")
	ps = h.tick(time.Minute)
	if len(ps) != 1 || ps[0].ID != id || ps[0].ClearedAt == nil {
		t.Fatalf("not cleared: %+v", ps)
	}
}

func TestHealthLeavesAPersonsRequestAlone(t *testing.T) {
	h := newHealthHarness(t)
	h.report(t, h.id, "failed")
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "upgrade", "app": h.id}); code != http.StatusCreated {
		t.Fatalf("queue: %d %s", code, raw)
	}
	for i := 0; i < 20; i++ {
		if ps := h.tick(time.Minute); len(ps) != 0 {
			t.Fatalf("a problem while a person's request waits: %+v", ps)
		}
	}
	if rs := h.openRequests(t); len(rs) != 1 || rs[0].KeyName == HealthKeyName {
		t.Fatalf("requests %+v", rs)
	}
}

func TestHealthTemplateInstallsAreLeftOut(t *testing.T) {
	h := newHealthHarness(t)
	now := h.clock.Now()
	site := App{ID: randomHex(16), Name: "site", Template: "static-site", Namespace: AppNamespace("site"), Size: "small",
		State: "failed", Message: "the image could not be pulled", Placed: true, CreatedAt: now, UpdatedAt: now}
	if err := h.g.store.InsertApp(site, randomHex(16)); err != nil {
		t.Fatal(err)
	}
	if a, _, err := h.g.store.GetApp(site.ID); err != nil || a.Template != "static-site" || a.State != "failed" {
		t.Fatalf("stored %+v %v", a, err)
	}
	if ps := h.tick(time.Minute); len(ps) != 0 {
		t.Fatalf("a template install's failure is the customer's code: %+v", ps)
	}
}

func TestHealthNotReadyAppIsAppliedAgainOnceAnHour(t *testing.T) {
	h := newHealthHarness(t)
	h.cluster.workloads["app-chat"][0].Ready = false
	ps := openOnly(h.tick(0))
	if len(ps) != 1 || ps[0].Kind != model.ProblemAppNotReady || !strings.Contains(ps[0].Detail, "Deployment/chat") {
		t.Fatalf("problems %+v", ps)
	}
	h.tick(4 * time.Minute)
	if len(h.openRequests(t)) != 0 {
		t.Fatal("applied again before five minutes")
	}
	h.tick(time.Minute)
	rs := h.openRequests(t)
	if len(rs) != 1 || rs[0].KeyName != HealthKeyName {
		t.Fatalf("requests %+v", rs)
	}
	// The agent does it, and the app is still not ready.
	if _, err := h.g.store.UpdateInstallRequest(rs[0].ID, func(r *InstallRequest) error { r.State = "done"; return nil }); err != nil {
		t.Fatal(err)
	}
	h.report(t, h.id, "running", "chat.example.com")
	h.tick(time.Minute)
	if len(h.openRequests(t)) != 0 {
		t.Fatal("applied again in the same problem")
	}
	// Ready: cleared. Not ready again soon after: a new problem, but no
	// second request within the hour.
	h.cluster.setReady("app-chat")
	h.tick(time.Minute)
	h.cluster.workloads["app-chat"][0].Ready = false
	h.tick(time.Minute)
	ps = h.tick(10 * time.Minute)
	if len(h.openRequests(t)) != 0 {
		t.Fatal("applied again within the hour")
	}
	if open := openOnly(ps); len(open) != 1 || !strings.Contains(open[0].Detail, "less than an hour ago") {
		t.Fatalf("problems %+v", open)
	}
}

func TestHealthWakeTimeoutIsWokenAgain(t *testing.T) {
	h := newHealthHarness(t)
	h.idle(31 * time.Minute)
	if _, err := h.g.WakeApp(context.Background(), "ops", h.id); err != nil {
		t.Fatal(err)
	}
	h.clock.add(11 * time.Minute)
	h.waitState(t, "failed")
	ps := openOnly(h.tick(0))
	if len(ps) != 1 || ps[0].Kind != model.ProblemWakeTimeout || !strings.Contains(ps[0].Detail, "started it again") {
		t.Fatalf("problems %+v", ps)
	}
	// The fix put it back to waking, its addresses on the waker.
	a := h.app(t)
	if a.State != "sleeping" || a.Asleep == nil || a.Asleep.Phase != phaseWaking {
		t.Fatalf("not waking again: %s %+v", a.State, a.Asleep)
	}
	if len(h.cluster.wakerHosts()) == 0 {
		t.Fatal("the waker does not answer for it")
	}
	if len(h.openRequests(t)) != 0 {
		t.Fatal("a wake timeout is not applied again")
	}
	// It comes up: cleared.
	h.cluster.setReady("app-chat")
	h.waitState(t, "running")
	ps = h.tick(time.Minute)
	if len(ps) != 1 || ps[0].ClearedAt == nil {
		t.Fatalf("not cleared: %+v", ps)
	}
}

func TestHealthBackupRetriedOnceThenAProblem(t *testing.T) {
	h := newHealthHarness(t)
	ctx := context.Background()
	item := "app:" + h.id
	t0 := h.clock.Now()
	report := func(try time.Time, errText string, good time.Time) {
		t.Helper()
		st := BackupStatus{Configured: true, Items: []BackupItem{{ID: item, Title: "chat", How: "files", LastTry: try, LastError: errText, LastGood: good}}}
		if err := h.g.ReportBackups(ctx, st); err != nil {
			t.Fatal(err)
		}
	}
	report(t0, "the bucket refused the upload", time.Time{})
	if ps := h.tick(time.Minute); len(ps) != 0 {
		t.Fatalf("one failure is not a problem yet: %+v", ps)
	}
	rs := h.openRequests(t)
	if len(rs) != 1 || rs[0].Kind != "backup" || rs[0].Action != "now" || rs[0].Set["item"] != item || rs[0].KeyName != HealthKeyName {
		t.Fatalf("no retry: %+v", rs)
	}
	if _, err := h.g.store.UpdateInstallRequest(rs[0].ID, func(r *InstallRequest) error { r.State = "failed"; return nil }); err != nil {
		t.Fatal(err)
	}
	report(t0.Add(2*time.Minute), "the bucket refused the upload", time.Time{})
	ps := openOnly(h.tick(time.Minute))
	if len(ps) != 1 || ps[0].Kind != model.ProblemBackupFailed || ps[0].App != h.id || ps[0].Recipe != "open-webui" ||
		!strings.Contains(ps[0].Detail, "2 times in a row") || !strings.Contains(ps[0].Detail, "one more try") {
		t.Fatalf("problems %+v", ps)
	}
	if len(h.openRequests(t)) != 0 {
		t.Fatal("retried twice")
	}
	// A good backup clears it.
	report(t0.Add(time.Hour), "", t0.Add(time.Hour))
	if ps := h.tick(time.Minute); len(openOnly(ps)) != 0 {
		t.Fatalf("not cleared: %+v", ps)
	}
}

func TestHealthNodesAndSharedDatabases(t *testing.T) {
	h := newHealthHarness(t)
	h.health.nodes = []NodeHealth{{Name: "node-a", Ready: true, DiskPressure: true}, {Name: "node-b", MemoryPressure: true}}
	h.health.data = []Workload{{Kind: "StatefulSet", Name: "postgres", Replicas: 1}, {Kind: "StatefulSet", Name: "mysql", Replicas: 1, Ready: true}}
	ps := openOnly(h.tick(0))
	kinds := map[string]int{}
	for _, p := range ps {
		kinds[p.Kind]++
		if p.App != "" || p.Install != h.g.InstallID() {
			t.Fatalf("problem %+v", p)
		}
	}
	if kinds[model.ProblemNodeDisk] != 1 || kinds[model.ProblemNodeMemory] != 1 || kinds[model.ProblemNodeNotReady] != 1 || kinds[model.ProblemDataNotReady] != 1 || len(ps) != 4 {
		t.Fatalf("problems %+v", ps)
	}
	// The nodes cannot be read: their problems neither clear nor start.
	h.health.mu.Lock()
	h.health.nodes, h.health.nodeErr = nil, errors.New("forbidden")
	h.health.mu.Unlock()
	if ps := openOnly(h.tick(time.Minute)); len(ps) != 4 {
		t.Fatalf("an unread node cleared: %+v", ps)
	}
	h.tick(15 * time.Minute)
	if h.alertCount() != 4 {
		t.Fatalf("alerts %d", h.alertCount())
	}
	for _, a := range h.alerts {
		if strings.Contains(a.msg, "node-") || strings.Contains(a.key, "node-") {
			t.Fatalf("a node's name went to Sentry: %+v", a)
		}
	}
	h.health.mu.Lock()
	h.health.nodes, h.health.nodeErr = []NodeHealth{{Name: "node-a", Ready: true}, {Name: "node-b", Ready: true}}, nil
	h.health.data = nil
	h.health.mu.Unlock()
	if ps := openOnly(h.tick(time.Minute)); len(ps) != 0 {
		t.Fatalf("not cleared: %+v", ps)
	}
}

func TestHealthBuildsFailedByThePlatform(t *testing.T) {
	h := newHealthHarness(t)
	h.g.NoteBuildEnd(model.Build{ID: 3, Repo: "yard/site", State: model.BuildFailed, Message: "the build failed (BackoffLimitExceeded)"}, false)
	if ps := h.tick(0); len(ps) != 0 {
		t.Fatalf("the code's own failure is not a problem: %+v", ps)
	}
	h.g.NoteBuildEnd(model.Build{ID: 4, Repo: "yard/site", State: model.BuildFailed, Message: "the build ran longer than 20m0s"}, true)
	ps := openOnly(h.tick(time.Minute))
	if len(ps) != 1 || ps[0].Kind != model.ProblemBuildPlatform || !strings.Contains(ps[0].Detail, "Build 4 of yard/site") {
		t.Fatalf("problems %+v", ps)
	}
	h.g.NoteBuildEnd(model.Build{ID: 5, Repo: "yard/site", State: model.BuildSucceeded}, false)
	if ps := openOnly(h.tick(time.Minute)); len(ps) != 0 {
		t.Fatalf("not cleared by a build that worked: %+v", ps)
	}
	// One nobody builds again goes after a day.
	h.g.NoteBuildEnd(model.Build{ID: 6, Repo: "yard/other", State: model.BuildFailed, Message: "the build Job disappeared"}, true)
	h.tick(time.Minute)
	if ps := openOnly(h.tick(25 * time.Hour)); len(ps) != 0 {
		t.Fatalf("kept past a day: %+v", ps)
	}
}

// --- the route ---

func TestProblemsRouteIsForOperatorsOnly(t *testing.T) {
	h := newHealthHarness(t)
	h.report(t, h.id, "failed")
	h.tick(0)
	code, _, raw := h.do(t, h.operator, "GET", "/api/health/problems", nil)
	if code != http.StatusOK || !strings.HasPrefix(raw, "[") || !strings.Contains(raw, `"kind":"app_failed"`) || !strings.Contains(raw, `"cleared_at":null`) {
		t.Fatalf("operator: %d %s", code, raw)
	}
	for _, f := range []string{`"id"`, `"install"`, `"app"`, `"recipe"`, `"since"`, `"detail"`} {
		if !strings.Contains(raw, f) {
			t.Fatalf("no %s in %s", f, raw)
		}
	}
	observer, _, err := h.g.CreateKey(context.Background(), "console-overview", []string{ObserverGrant})
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]string{"observer": observer, "agent": h.agent, "reader": h.reader} {
		if code, _, raw := h.do(t, key, "GET", "/api/health/problems", nil); code != http.StatusForbidden {
			t.Fatalf("%s key: %d %s", name, code, raw)
		}
	}
	if code, _, _ := h.do(t, "hy_nope", "GET", "/api/health/problems", nil); code != http.StatusUnauthorized {
		t.Fatalf("unknown key: %d", code)
	}
	// Nothing yet: an empty list, not null.
	g := newTestGateway(t)
	if ps := g.Problems(); ps == nil || len(ps) != 0 {
		t.Fatalf("empty list %v", ps)
	}
}

// A wake watch that ends lets go of the app in the same hold of the lock
// as its last look, so a new wake right after it starts a watch of its
// own instead of finding the app still watched.
func TestWakeWatchLetsGoWithItsLastLook(t *testing.T) {
	h := newHealthHarness(t)
	s := &h.g.sleep
	s.mu.Lock()
	s.watching["gone"] = true
	s.mu.Unlock()
	if !h.g.advanceWake(context.Background(), "gone") {
		t.Fatal("the watch of an app that is gone did not end")
	}
	s.mu.Lock()
	still := s.watching["gone"]
	s.mu.Unlock()
	if still {
		t.Fatal("an ended watch still marks the app watched")
	}
}
