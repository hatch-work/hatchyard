package gateway

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// probeHarness is an apps harness whose probe asks one httptest server
// (127.0.0.1) for every app, on a clock the test moves.
type probeHarness struct {
	appsHarness
	mu  sync.Mutex
	now time.Time
}

func newProbeHarness(t *testing.T, srvURL string) *probeHarness {
	t.Helper()
	h := &probeHarness{appsHarness: newAppsHarness(t), now: time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)}
	h.g.opts.Domain = "example.test"
	h.g.opts.Now = h.clock
	h.g.probe.urlFor = func(_, path string) string { return srvURL + path }
	return h
}

func (h *probeHarness) clock() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.now
}

// round moves the clock a minute and runs one probe round.
func (h *probeHarness) round(t *testing.T) {
	t.Helper()
	h.mu.Lock()
	h.now = h.now.Add(model.ProbeInterval)
	h.mu.Unlock()
	h.g.ProbeRound(context.Background())
}

// runningApp records an app and makes it run at <name>.example.test.
func (h *probeHarness) runningApp(t *testing.T, name string) string {
	t.Helper()
	id := h.createApp(t, name, "uptime-kuma")
	h.setState(t, id, "running")
	return id
}

func (h *probeHarness) setState(t *testing.T, id, state string) {
	t.Helper()
	if _, err := h.g.store.UpdateApp(id, func(a *App) error {
		a.State, a.Placed = state, true
		a.Hosts = []string{a.Name + ".example.test"}
		a.UpdatedAt = h.clock().Add(-model.ProbeUnknownGrace) // the grace is over
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func (h *probeHarness) health(t *testing.T, id string) AppHealth {
	t.Helper()
	code, _, raw := h.do(t, h.operator, "GET", "/api/apps/"+id+"/health", nil)
	if code != http.StatusOK {
		t.Fatalf("health: %d %s", code, raw)
	}
	var out AppHealth
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (h *probeHarness) incidents(t *testing.T, query string) []Incident {
	t.Helper()
	code, _, raw := h.do(t, h.operator, "GET", "/api/incidents"+query, nil)
	if code != http.StatusOK {
		t.Fatalf("incidents: %d %s", code, raw)
	}
	var out []Incident
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// statusServer answers every request with the status it holds.
type statusServer struct {
	*httptest.Server
	status atomic.Int32
	hits   atomic.Int32
	agents sync.Map
}

func newStatusServer(t *testing.T, status int) *statusServer {
	s := &statusServer{}
	s.status.Store(int32(status))
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		s.agents.Store(r.UserAgent(), true)
		w.WriteHeader(int(s.status.Load()))
	}))
	t.Cleanup(s.Close)
	return s
}

func TestProbeOpensAnIncidentAfterThreeFailuresAndClosesAfterTwoOks(t *testing.T) {
	srv := newStatusServer(t, http.StatusOK)
	h := newProbeHarness(t, srv.URL)
	id := h.runningApp(t, "status")

	if got := h.health(t, id); got.State != model.HealthUnknown || got.UnknownUntil == nil || got.CheckedAt != nil {
		t.Fatalf("before any probe: %+v", got)
	}
	h.round(t)
	if got := h.health(t, id); got.State != model.HealthUnknown || got.Status != 200 || got.UnknownUntil == nil {
		t.Fatalf("after one ok: %+v", got)
	}
	h.round(t)
	up := h.health(t, id)
	if up.State != model.HealthUp || up.Since == nil || up.UnknownUntil != nil || up.Cause != "" {
		t.Fatalf("after two oks: %+v", up)
	}
	if _, ok := srv.agents.Load(model.ProbeUserAgent); !ok {
		t.Fatal("the probe does not name itself")
	}

	srv.status.Store(http.StatusInternalServerError)
	h.round(t)
	firstFail := h.clock()
	h.round(t)
	if got := h.health(t, id); got.State != model.HealthUp || got.Cause != model.ProbeCauseServerError {
		t.Fatalf("two failures are not yet down: %+v", got)
	}
	if inc := h.incidents(t, ""); len(inc) != 0 {
		t.Fatalf("an incident after two failures: %+v", inc)
	}
	h.round(t)
	down := h.health(t, id)
	if down.State != model.HealthDown || down.Cause != model.ProbeCauseServerError || down.Status != 500 || !down.Since.Equal(firstFail) {
		t.Fatalf("after three failures: %+v", down)
	}
	inc := h.incidents(t, "?open=true")
	if len(inc) != 1 || inc[0].EndedAt != nil || !inc[0].StartedAt.Equal(firstFail) || inc[0].ChecksFailed != 3 ||
		inc[0].Cause != model.ProbeCauseServerError || inc[0].LastStatus != 500 || inc[0].App.Name != "status" || inc[0].App.URL != "https://status.example.test" ||
		!strings.Contains(inc[0].Detail, "500") || strings.Contains(strings.ToLower(inc[0].Detail), "down") {
		t.Fatalf("open incident: %+v", inc)
	}
	// The apps list and the app read carry it.
	_, _, raw := h.do(t, h.operator, "GET", "/api/apps", nil)
	if !strings.Contains(raw, `"health":{"state":"not_answering"`) {
		t.Fatalf("list: %s", raw)
	}
	h.round(t) // a fourth failure is counted on the same incident
	srv.status.Store(http.StatusOK)
	h.round(t)
	firstOk := h.clock()
	if got := h.health(t, id); got.State != model.HealthDown || got.Cause != model.ProbeCauseServerError {
		t.Fatalf("one ok is still down, with its cause: %+v", got)
	}
	h.round(t)
	if got := h.health(t, id); got.State != model.HealthUp || !got.Since.Equal(firstOk) {
		t.Fatalf("after two oks: %+v", got)
	}
	inc = h.incidents(t, "?app="+id)
	if len(inc) != 1 || inc[0].EndedAt == nil || !inc[0].EndedAt.Equal(firstOk) || inc[0].ChecksFailed != 4 {
		t.Fatalf("closed incident: %+v", inc)
	}
	if open := h.incidents(t, "?open=true"); len(open) != 0 {
		t.Fatalf("still open: %+v", open)
	}
	if code, _, _ := h.do(t, h.operator, "GET", "/api/incidents?app=nope", nil); code != http.StatusBadRequest {
		t.Fatalf("a bad app id: %d", code)
	}
}

func TestProbe404IsNotAnsweringAndNoDeployWhenNothingRuns(t *testing.T) {
	srv := newStatusServer(t, http.StatusNotFound)
	h := newProbeHarness(t, srv.URL)
	id := h.runningApp(t, "status")
	var workloads atomic.Int32
	workloads.Store(1)
	h.g.probe.workloads = func(context.Context, string, string) ([]Workload, error) {
		return make([]Workload, workloads.Load()), nil
	}
	for range model.ProbeFailsDown {
		h.round(t)
	}
	if got := h.health(t, id); got.State != model.HealthDown || got.Cause != model.ProbeCauseNotFound || got.Status != 404 {
		t.Fatalf("404: %+v", got)
	}
	// Nothing deployed in its namespace: the cause says so.
	workloads.Store(0)
	h.round(t)
	got := h.health(t, id)
	inc := h.incidents(t, "")
	if got.State != model.HealthDown || got.Cause != model.ProbeCauseNoDeploy || len(inc) != 1 || inc[0].Cause != model.ProbeCauseNoDeploy {
		t.Fatalf("no workloads: %+v %+v", got, inc)
	}
}

func TestProbeNeverAsksAppsThatAreNotRunning(t *testing.T) {
	srv := newStatusServer(t, http.StatusOK)
	h := newProbeHarness(t, srv.URL)
	var ids []string
	for _, state := range []string{"sleeping", "stopped", "installing", "needs-setup", "removed", "new", "failed"} {
		id := h.createApp(t, "app-"+strings.ReplaceAll(state, "-", ""), "uptime-kuma")
		h.setState(t, id, state)
		ids = append(ids, id)
	}
	h.round(t)
	h.round(t)
	if n := srv.hits.Load(); n != 0 {
		t.Fatalf("%d probes of apps that are not running", n)
	}
	for _, id := range ids {
		if got := h.health(t, id); got.State != model.HealthUnknown || got.UnknownUntil != nil || got.CheckedAt != nil {
			t.Fatalf("health of an app not probed: %+v", got)
		}
	}
	// An app that answered, then went to sleep: its record goes, so it
	// starts from unknown when it runs again, and the probe never wakes it.
	id := h.runningApp(t, "awake")
	h.round(t)
	h.round(t)
	if got := h.health(t, id); got.State != model.HealthUp {
		t.Fatalf("running: %+v", got)
	}
	h.setState(t, id, "sleeping")
	before := srv.hits.Load()
	h.round(t)
	if srv.hits.Load() != before {
		t.Fatal("a sleeping app was probed")
	}
	if rows, _ := h.g.store.ProbeRows(); len(rows) != 0 {
		t.Fatalf("records of apps not probed: %+v", rows)
	}
}

func TestProbeAlwaysSendsHeadAndNeverAsksADomainOfTheAppsOwn(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	h := newProbeHarness(t, srv.URL)
	var hosts []string
	h.g.probe.urlFor = func(host, path string) string {
		mu.Lock()
		hosts = append(hosts, host)
		mu.Unlock()
		return srv.URL + path
	}
	// uptime-kuma never sleeps; one that may sleep is asked the same way.
	never := h.runningApp(t, "watch")
	sleepy := h.runningApp(t, "status")
	if _, err := h.g.store.UpdateApp(sleepy, func(a *App) error {
		a.Hosts = []string{"www.customer.example.com", "status.example.test"}
		a.SleepOverride = "30m"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.round(t)
	h.round(t)
	mu.Lock()
	defer mu.Unlock()
	slices.Sort(hosts)
	if !slices.Equal(methods, []string{"HEAD", "HEAD", "HEAD", "HEAD"}) || !slices.Equal(hosts, []string{"status.example.test", "status.example.test", "watch.example.test", "watch.example.test"}) {
		t.Fatalf("methods %v hosts %v", methods, hosts)
	}
	for _, id := range []string{never, sleepy} {
		if got := h.health(t, id); got.State != model.HealthUp || got.Status != http.StatusMethodNotAllowed {
			t.Fatalf("a HEAD answered 405 answers: %+v", got)
		}
	}
}

// The front door's own answers count as answering, by its header; a 401
// without it is the app's, a client_error.
func TestProbeCountsTheFrontDoorsAnswersAsAnswering(t *testing.T) {
	var status atomic.Int32
	var door atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if door.Load() {
			w.Header().Set(model.DoorHeader, model.DoorHeaderValue)
		}
		w.WriteHeader(int(status.Load()))
	}))
	t.Cleanup(srv.Close)
	h := newProbeHarness(t, srv.URL)
	id := h.runningApp(t, "wiki")
	door.Store(true)
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusServiceUnavailable, http.StatusFound} {
		status.Store(int32(code))
		h.round(t)
		h.round(t)
		if got := h.health(t, id); got.State != model.HealthUp || got.Cause != "" || got.Status != code {
			t.Fatalf("the door's %d: %+v", code, got)
		}
	}
	// The door's answers never reached the app: nothing to take out of
	// its traffic.
	h.g.traffic.mu.Lock()
	waiting := len(h.g.traffic.probes[id])
	h.g.traffic.mu.Unlock()
	if waiting != 0 {
		t.Fatalf("%d door answers counted as the app's requests", waiting)
	}
	door.Store(false)
	status.Store(http.StatusUnauthorized)
	h.round(t)
	if got := h.health(t, id); got.Cause != model.ProbeCauseClientError {
		t.Fatalf("the app's own 401: %+v", got)
	}
	// The door marks its answers.
	rec := httptest.NewRecorder()
	h.g.writeDoorVerdict(rec, doorRequest{host: "wiki.example.test"}, doorVerdict{kind: doorSignIn})
	if rec.Code != http.StatusUnauthorized || rec.Header().Get(model.DoorHeader) != model.DoorHeaderValue {
		t.Fatalf("door sign-in: %d %v", rec.Code, rec.Header())
	}
	rec = httptest.NewRecorder()
	h.g.writeDoorVerdict(rec, doorRequest{host: "wiki.example.test"}, doorVerdict{kind: doorPass})
	if rec.Header().Get(model.DoorHeader) != "" {
		t.Fatal("a pass carries the door's mark")
	}
}

// No incident opens within the grace after an app's last change.
func TestProbeOpensNoIncidentWithinTheGrace(t *testing.T) {
	srv := newStatusServer(t, http.StatusInternalServerError)
	h := newProbeHarness(t, srv.URL)
	id := h.runningApp(t, "status")
	changed := h.clock()
	if _, err := h.g.store.UpdateApp(id, func(a *App) error { a.UpdatedAt = changed; return nil }); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		h.round(t)
	}
	got := h.health(t, id)
	if got.State != model.HealthUnknown || got.UnknownUntil == nil || !got.UnknownUntil.Equal(changed.Add(model.ProbeUnknownGrace)) || got.Cause != model.ProbeCauseServerError {
		t.Fatalf("in the grace: %+v", got)
	}
	if inc := h.incidents(t, ""); len(inc) != 0 {
		t.Fatalf("an incident in the grace: %+v", inc)
	}
	h.round(t) // the grace ends
	if got := h.health(t, id); got.State != model.HealthDown {
		t.Fatalf("after the grace: %+v", got)
	}
	if inc := h.incidents(t, ""); len(inc) != 1 || inc[0].ChecksFailed != 5 || !inc[0].StartedAt.Equal(changed.Add(model.ProbeInterval)) {
		t.Fatalf("incident %+v", inc)
	}
}

func TestProbeNeverFollowsARedirectToAnotherHost(t *testing.T) {
	var other atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		other.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(elsewhere.Close)
	var same atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			http.Redirect(w, r, "/inside", http.StatusFound)
		case "/inside":
			same.Add(1)
			http.Redirect(w, r, elsewhere.URL+"/away", http.StatusFound)
		}
	}))
	t.Cleanup(srv.Close)
	h := newProbeHarness(t, srv.URL)
	id := h.runningApp(t, "status")
	h.round(t)
	h.round(t)
	if other.Load() != 0 {
		t.Fatal("the probe followed a redirect to another host")
	}
	if same.Load() != 2 {
		t.Fatalf("a redirect on the same host was followed %d times, want 2", same.Load())
	}
	if got := h.health(t, id); got.State != model.HealthUp || got.Status != http.StatusFound {
		t.Fatalf("the redirect answers: %+v", got)
	}
}

func TestProbeCapsConcurrencyAndProbesPerRound(t *testing.T) {
	var inFlight, most, hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		hits.Add(1)
		time.Sleep(20 * time.Millisecond)
	}))
	t.Cleanup(srv.Close)
	h := newProbeHarness(t, srv.URL)
	h.g.probe.concurrency, h.g.probe.perRound = 2, 3
	var ids []string
	for _, n := range []string{"a1", "a2", "a3", "a4", "a5"} {
		ids = append(ids, h.runningApp(t, n))
	}
	h.round(t)
	if hits.Load() != 3 {
		t.Fatalf("first round: %d probes, want 3", hits.Load())
	}
	h.round(t)
	if hits.Load() != 6 {
		t.Fatalf("second round: %d probes, want 6", hits.Load())
	}
	if most.Load() > 2 || most.Load() < 1 {
		t.Fatalf("%d probes at once, want at most 2", most.Load())
	}
	// The apps not reached in the first round went first in the second.
	rows, _ := h.g.store.ProbeRows()
	for _, id := range ids {
		if rows[id].Last.At.IsZero() {
			t.Fatalf("app %s was never probed in two rounds", id)
		}
	}
}

func TestProbeJudge(t *testing.T) {
	for _, tc := range []struct {
		status int
		door   bool
		ok     bool
		cause  string
	}{
		{200, false, true, ""},
		{302, false, true, ""},
		{401, true, true, ""},
		{403, true, true, ""},
		{503, true, true, ""},
		{401, false, false, model.ProbeCauseClientError},
		{403, false, false, model.ProbeCauseClientError},
		{404, false, false, model.ProbeCauseNotFound},
		{410, false, false, model.ProbeCauseNotFound},
		{405, false, true, ""},
		{501, false, true, ""},
		{502, false, false, model.ProbeCauseServerError},
	} {
		ok, cause := probeJudge(tc.status, tc.door)
		if ok != tc.ok || cause != tc.cause {
			t.Errorf("%d door=%v: %v %q, want %v %q", tc.status, tc.door, ok, cause, tc.ok, tc.cause)
		}
	}
}

func TestProbeCausesOfNoAnswer(t *testing.T) {
	ln := httptest.NewUnstartedServer(nil)
	addr := ln.Listener.Addr().String()
	ln.Listener.Close() // nothing listens there now
	client := probeClient()
	for _, tc := range []struct {
		url, cause string
	}{
		{"http://" + addr + "/", model.ProbeCauseRefused},
		{"http://name.invalid/", model.ProbeCauseDNS},
	} {
		c, _ := probeOnce(context.Background(), client, probeTarget{url: tc.url}, time.Now)
		if c.OK || c.Cause != tc.cause {
			t.Errorf("%s: %+v, want %s", tc.url, c, tc.cause)
		}
	}
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(tlsSrv.Close)
	if c, _ := probeOnce(context.Background(), client, probeTarget{url: tlsSrv.URL}, time.Now); c.OK || c.Cause != model.ProbeCauseTLS {
		t.Errorf("an untrusted certificate: %+v", c)
	}
	block := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
	t.Cleanup(func() { close(block); slow.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if c, _ := probeOnce(ctx, client, probeTarget{url: slow.URL}, time.Now); c.OK || c.Cause != model.ProbeCauseTimeout {
		t.Errorf("no answer in time: %+v", c)
	}
}

func TestAppsIncidentsToolShape(t *testing.T) {
	srv := newStatusServer(t, http.StatusBadGateway)
	h := newProbeHarness(t, srv.URL)
	h.runningApp(t, "status")
	for range model.ProbeFailsDown {
		h.round(t)
	}
	read := appsSession(t, h.appsHarness, "apps:read")
	text, isErr := callText(t, read, "apps.incidents", map[string]any{"app": "status", "open_only": true})
	if isErr {
		t.Fatalf("apps.incidents: %s", text)
	}
	var out struct {
		Incidents []map[string]json.RawMessage `json:"incidents"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil || len(out.Incidents) != 1 {
		t.Fatalf("answer %s: %v", text, err)
	}
	var keys []string
	for k := range out.Incidents[0] {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if want := []string{"app", "cause", "checks_failed", "detail", "id", "last_status", "started_at"}; !slices.Equal(keys, want) {
		t.Fatalf("an open incident's keys %v, want %v", keys, want)
	}
	var app map[string]string
	if err := json.Unmarshal(out.Incidents[0]["app"], &app); err != nil || len(app) != 2 || app["name"] != "status" || app["url"] != "https://status.example.test" {
		t.Fatalf("app %s", out.Incidents[0]["app"])
	}
	if string(out.Incidents[0]["cause"]) != `"server_error"` || string(out.Incidents[0]["last_status"]) != "502" || string(out.Incidents[0]["checks_failed"]) != "3" {
		t.Fatalf("incident %s", text)
	}
	// Closed, it carries ended_at.
	srv.status.Store(http.StatusOK)
	h.round(t)
	h.round(t)
	text, _ = callText(t, read, "apps.incidents", map[string]any{})
	if !strings.Contains(text, `"ended_at":`) {
		t.Fatalf("closed incident: %s", text)
	}
	if text, _ = callText(t, read, "apps.incidents", map[string]any{"open_only": true}); text != `{"incidents":[]}` {
		t.Fatalf("no open incident: %s", text)
	}
	if text, isErr = callText(t, read, "apps.incidents", map[string]any{"app": "nope"}); !isErr {
		t.Fatalf("an unknown app: %s", text)
	}
}

func TestObserversReadHealthAndIncidents(t *testing.T) {
	srv := newStatusServer(t, http.StatusOK)
	h := newProbeHarness(t, srv.URL)
	id := h.runningApp(t, "status")
	observer, _, err := h.g.CreateKey(context.Background(), "watch", []string{ObserverGrant})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/apps/" + id + "/health", "/api/incidents", "/api/incidents?open=true&app=" + id} {
		if code, _, raw := h.do(t, observer, "GET", path, nil); code != http.StatusOK {
			t.Fatalf("observer %s: %d %s", path, code, raw)
		}
	}
}

func TestProberStopsOnCancel(t *testing.T) {
	srv := newStatusServer(t, http.StatusOK)
	h := newProbeHarness(t, srv.URL)
	h.runningApp(t, "status")
	ctx, cancel := context.WithCancel(context.Background())
	h.g.StartProber(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for srv.hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.hits.Load() == 0 {
		t.Fatal("the prober never probed")
	}
	cancel()
	wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wcancel()
	if !h.g.WaitBackground(wctx) {
		t.Fatal("the prober did not stop on cancel")
	}
}

func TestPruneDropsOldEndedIncidents(t *testing.T) {
	srv := newStatusServer(t, http.StatusInternalServerError)
	h := newProbeHarness(t, srv.URL)
	h.runningApp(t, "status")
	for range model.ProbeFailsDown {
		h.round(t)
	}
	srv.status.Store(http.StatusOK)
	h.round(t)
	h.round(t)
	h.mu.Lock()
	h.now = h.now.Add((model.ProbeIncidentKeepDays - 1) * 24 * time.Hour)
	h.mu.Unlock()
	if _, err := h.g.Prune(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if inc := h.incidents(t, ""); len(inc) != 1 {
		t.Fatalf("a young incident was pruned: %+v", inc)
	}
	h.mu.Lock()
	h.now = h.now.Add(2 * 24 * time.Hour)
	h.mu.Unlock()
	if _, err := h.g.Prune(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if inc := h.incidents(t, ""); len(inc) != 0 {
		t.Fatalf("an old incident was kept: %+v", inc)
	}
}

// An app that gets only probes shows no request and no byte, in the chart
// and in its days; a customer's requests in the same minutes still count.
func TestProbesAreNotTheAppsTraffic(t *testing.T) {
	h := newSleepHarness(t)
	h.g.opts.Domain = "example.com"
	var heads, gets atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			heads.Add(1)
		}
	}))
	t.Cleanup(srv.Close)
	h.g.probe.urlFor = func(_, path string) string { return srv.URL + path }
	inf := math.Inf(1)
	reader := func(context.Context) (TraefikRead, error) {
		hd, all := float64(heads.Load()), float64(heads.Load()+gets.Load())
		return TraefikRead{Services: TraefikMetrics{chatSvc: {
			Requests: all, Visits: float64(gets.Load()), Heads: hd, Bytes: true,
			BytesIn: float64(gets.Load() * 100), BytesOut: float64(gets.Load() * 1000),
			Buckets: map[float64]float64{0.1: all, inf: all}, HeadBuckets: map[float64]float64{0.1: hd, inf: hd},
		}}}, nil
	}
	h.g.SetSleep(SleepOptions{Cluster: h.cluster, Requests: h.g.CountingRequests(reader), WakeTimeout: 10 * time.Minute, WakePoll: 5 * time.Millisecond})
	ctx := context.Background()
	minute := func() {
		h.g.ProbeRound(ctx)
		h.clock.add(time.Minute)
		h.g.SleepTick(ctx)
	}
	for range 10 {
		minute()
	}
	if heads.Load() < 9 {
		t.Fatalf("only %d probes", heads.Load())
	}
	read := func() AppTraffic {
		t.Helper()
		code, _, raw := h.do(t, h.operator, "GET", "/api/apps/"+h.id+"/traffic", nil)
		var out AppTraffic
		if err := json.Unmarshal([]byte(raw), &out); err != nil || code != http.StatusOK {
			t.Fatalf("traffic: %d %s", code, raw)
		}
		return out
	}
	out := read()
	if out.RPM != 0 || out.BytesIn != 0 || out.BytesOut != 0 || out.Errors != 0 {
		t.Fatalf("probes counted as traffic: %+v", out)
	}
	for _, p := range out.Series {
		if p.RPM != 0 || p.BytesIn != 0 || p.BytesOut != 0 {
			t.Fatalf("a point holds probes: %+v", out.Series)
		}
	}
	days := func() int64 {
		t.Helper()
		h.g.trafficDays.flushNow(h.g.store.AddAppTrafficDays, h.g.sleepLog())
		sum, err := h.g.store.AppTrafficMonth(ctx, h.id, "")
		if err != nil {
			t.Fatal(err)
		}
		if sum.BytesIn != 0 && gets.Load() == 0 || sum.BytesOut != 0 && gets.Load() == 0 {
			t.Fatalf("the days hold probe bytes: %+v", sum)
		}
		return sum.Requests
	}
	if n := days(); n != 0 {
		t.Fatalf("the days hold %d probe requests", n)
	}
	// A customer's three requests in a minute with a probe: three.
	gets.Store(3)
	minute()
	out = read()
	if last := out.Series[len(out.Series)-1]; last.RPM != 3 || last.BytesIn != 300 || last.BytesOut != 3000 {
		t.Fatalf("the customer's requests: %+v", out.Series)
	}
	if n := days(); n != 3 {
		t.Fatalf("the days hold %d requests, want the customer's 3", n)
	}
}

// The MCP view of an app (apps.list, apps.get) carries the same health
// object the console reads, so an AI sees what a person sees.
func TestMCPAppViewCarriesHealth(t *testing.T) {
	srv := newStatusServer(t, http.StatusOK)
	h := newProbeHarness(t, srv.URL)
	h.runningApp(t, "status")
	h.round(t)
	a, err := h.g.AppByName(context.Background(), "status")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(h.g.viewOf(a))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"health":{"state":`) {
		t.Fatalf("no health in the MCP view: %s", raw)
	}
}
