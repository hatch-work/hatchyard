package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSleepCluster keeps workloads and the waker in memory.
type fakeSleepCluster struct {
	mu        sync.Mutex
	workloads map[string][]Workload // by namespace
	services  map[string][]string   // by namespace
	waker     []string
	// tunnelWaker and tunnelWS are the waker's tunnel Ingress.
	tunnelWaker []string
	tunnelWS    string
	// autoReady makes a workload ready as soon as it is scaled up.
	autoReady bool
	wakerErr  error
	// servicesErr makes IngressServices fail.
	servicesErr error
	scales      []string
	restarts    []string
	// onRestart runs after each restart, outside the lock.
	onRestart func()
}

func newFakeSleepCluster() *fakeSleepCluster {
	return &fakeSleepCluster{workloads: map[string][]Workload{}, services: map[string][]string{}}
}

func (f *fakeSleepCluster) Workloads(_ context.Context, ns, _ string) ([]Workload, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.workloads[ns]), nil
}

func (f *fakeSleepCluster) Scale(_ context.Context, ns, _, kind, name string, n int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, w := range f.workloads[ns] {
		if w.Kind == kind && w.Name == name {
			f.workloads[ns][i].Replicas = n
			f.workloads[ns][i].Ready = n == 0 || f.autoReady
			f.scales = append(f.scales, fmt.Sprintf("%s/%s/%s=%d", ns, kind, name, n))
			return nil
		}
	}
	return errors.New("no such workload")
}

func (f *fakeSleepCluster) Restart(_ context.Context, ns, _, kind, name string) error {
	f.mu.Lock()
	found := false
	for _, w := range f.workloads[ns] {
		if w.Kind == kind && w.Name == name {
			f.restarts = append(f.restarts, fmt.Sprintf("%s/%s/%s", ns, kind, name))
			found = true
			break
		}
	}
	hook := f.onRestart
	f.mu.Unlock()
	if !found {
		return errors.New("no such workload")
	}
	if hook != nil {
		hook()
	}
	return nil
}

func (f *fakeSleepCluster) IngressServices(_ context.Context, ns, _ string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.servicesErr != nil {
		return nil, f.servicesErr
	}
	return slices.Clone(f.services[ns]), nil
}

func (f *fakeSleepCluster) WakerHosts(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.waker), nil
}

func (f *fakeSleepCluster) SetWakerHosts(_ context.Context, hosts []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.wakerErr != nil {
		return f.wakerErr
	}
	f.waker = slices.Clone(hosts)
	return nil
}

func (f *fakeSleepCluster) TunnelWakerHosts(context.Context) ([]string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.tunnelWaker), f.tunnelWS, nil
}

func (f *fakeSleepCluster) SetTunnelWakerHosts(_ context.Context, ws string, hosts []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.wakerErr != nil {
		return f.wakerErr
	}
	f.tunnelWaker, f.tunnelWS = slices.Clone(hosts), ws
	return nil
}

func (f *fakeSleepCluster) replicas(ns string) []int32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int32
	for _, w := range f.workloads[ns] {
		out = append(out, w.Replicas)
	}
	return out
}

func (f *fakeSleepCluster) setReady(ns string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.workloads[ns] {
		f.workloads[ns][i].Ready = true
	}
}

func (f *fakeSleepCluster) wakerHosts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.waker)
}

// fakeCounts is a RequestCounter tests move by hand.
type fakeCounts struct {
	mu     sync.Mutex
	counts map[string]float64
	err    error
}

func (c *fakeCounts) read(context.Context) (map[string]float64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return nil, c.err
	}
	out := map[string]float64{}
	for k, v := range c.counts {
		out[k] = v
	}
	return out, nil
}

func (c *fakeCounts) add(svc string, n float64) {
	c.mu.Lock()
	c.counts[svc] += n
	c.mu.Unlock()
}

func (c *fakeCounts) fail(err error) {
	c.mu.Lock()
	c.err = err
	c.mu.Unlock()
}

// sleepHarness is the apps harness with a clock, a fake cluster and
// fake counters, and one app "chat" (open-webui: sleeps after 30m)
// running at chat.example.com.
type sleepHarness struct {
	appsHarness
	cluster *fakeSleepCluster
	counts  *fakeCounts
	clock   *testClock
	id      string
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

const chatSvc = "app-chat-chat-8080"

func newSleepHarness(t *testing.T) *sleepHarness {
	t.Helper()
	h := &sleepHarness{appsHarness: newAppsHarness(t), cluster: newFakeSleepCluster(),
		counts: &fakeCounts{counts: map[string]float64{chatSvc: 10, "hatchyard-hatchyard-gateway-80": 5}},
		clock:  &testClock{now: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}}
	h.g.opts.Now = h.clock.Now
	h.id = h.createApp(t, "chat", "open-webui")
	h.report(t, h.id, "running", "chat.example.com")
	h.cluster.workloads["app-chat"] = []Workload{
		{Kind: "Deployment", Name: "chat", Replicas: 1, Ready: true},
		{Kind: "StatefulSet", Name: "chat-d-cache", Replicas: 1, Ready: true},
	}
	h.cluster.services["app-chat"] = []string{chatSvc}
	h.g.SetSleep(SleepOptions{Cluster: h.cluster, Requests: h.counts.read, WakeTimeout: 10 * time.Minute, WakePoll: 5 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.g.sleep.mu.Lock()
	h.g.sleep.ctx, h.g.sleep.started = ctx, h.clock.Now()
	h.g.sleep.mu.Unlock()
	return h
}

func (h *sleepHarness) report(t *testing.T, id, state string, hosts ...string) {
	t.Helper()
	body := map[string]any{"state": state, "placed": true}
	if hosts != nil {
		body["hosts"] = hosts
	}
	if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", body); code != http.StatusOK {
		t.Fatalf("report %s: %d %s", state, code, raw)
	}
}

func (h *sleepHarness) app(t *testing.T) App {
	t.Helper()
	a, _, err := h.g.store.GetApp(h.id)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// idle runs ticks a minute apart, with no traffic, for d.
func (h *sleepHarness) idle(d time.Duration) {
	for end := h.clock.Now().Add(d); h.clock.Now().Before(end); {
		h.clock.add(time.Minute)
		h.g.SleepTick(context.Background())
	}
}

// visit sends one request for host to the gateway.
func (h *sleepHarness) visit(t *testing.T, method, host, accept string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, h.srv.URL+"/some/page?x=1", nil)
	req.Host = host
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

func (h *sleepHarness) waitState(t *testing.T, want string) App {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		a := h.app(t)
		if a.State == want {
			return a
		}
		if time.Now().After(deadline) {
			t.Fatalf("state %s (%+v), want %s", a.State, a.Asleep, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitWakerEmpty waits for the waker to let go: an app is marked running
// first, and the waker follows.
func (h *sleepHarness) waitWakerEmpty(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(h.cluster.wakerHosts()) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the waker kept %v", h.cluster.wakerHosts())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSleepRuleInAnswers(t *testing.T) {
	h := newSleepHarness(t)
	kuma := h.createApp(t, "status", "uptime-kuma")
	blog := h.createApp(t, "blog", "ghost")
	for id, want := range map[string]string{h.id: "30m recipe", kuma: "never recipe", blog: "never recipe"} {
		_, m, raw := h.do(t, h.operator, "GET", "/api/apps/"+id, nil)
		if got := fmt.Sprint(m["sleep"], " ", m["sleep_source"]); got != want {
			t.Errorf("%s: sleep %q, want %q: %s", id, got, want, raw)
		}
	}
	a, _ := h.g.GetApp(context.Background(), h.id)
	a.Template = "website"
	if _, never, v, src := h.g.sleepRule(a); !never || v != "never" || src != "template" {
		t.Errorf("template: %v %s %s", never, v, src)
	}
	a.Template, a.ReachedBy = "", []AppPeer{{App: kuma, Port: 3001}}
	if _, never, _, src := h.g.sleepRule(a); !never || src != "stack" {
		t.Errorf("reached by another app: %v %s", never, src)
	}
	a.ReachedBy, a.SleepOverride = nil, "2h"
	if d, never, v, src := h.g.sleepRule(a); never || d != 2*time.Hour || v != "2h" || src != "app" {
		t.Errorf("own value: %v %v %s %s", d, never, v, src)
	}
}

func TestSetAppSleepThroughTheAPI(t *testing.T) {
	h := newSleepHarness(t)
	kuma := h.createApp(t, "status", "uptime-kuma")
	path := "/api/apps/" + h.id
	code, m, raw := h.do(t, h.operator, "PATCH", path, map[string]any{"sleep": "120m"})
	if code != http.StatusOK || m["sleep"] != "2h" || m["sleep_source"] != "app" {
		t.Fatalf("set 2h: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "PATCH", path, map[string]any{"sleep": "soon"}); code != http.StatusBadRequest {
		t.Fatalf("bad value: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "PATCH", path, map[string]any{"size": "large"}); code != http.StatusBadRequest {
		t.Fatalf("no sleep: %d %s", code, raw)
	}
	if code, _, _ := h.do(t, h.reader, "PATCH", path, map[string]any{"sleep": "1h"}); code != http.StatusForbidden {
		t.Fatalf("a reader set the sleep: %d", code)
	}
	// An app that works in the background stays on; never is always fine.
	code, _, raw = h.do(t, h.operator, "PATCH", "/api/apps/"+kuma, map[string]any{"sleep": "1h"})
	if code != http.StatusConflict || !strings.Contains(raw, "stays on") {
		t.Fatalf("uptime-kuma set to sleep: %d %s", code, raw)
	}
	if code, m, raw := h.do(t, h.operator, "PATCH", path, map[string]any{"sleep": "never"}); code != http.StatusOK || m["sleep"] != "never" {
		t.Fatalf("set never: %d %s", code, raw)
	}
	if code, m, raw := h.do(t, h.operator, "PATCH", path, map[string]any{"sleep": ""}); code != http.StatusOK || m["sleep"] != "30m" || m["sleep_source"] != "recipe" {
		t.Fatalf("back to the recipe's: %d %s", code, raw)
	}
}

func TestIdleAppSleepsAndAVisitWakesIt(t *testing.T) {
	h := newSleepHarness(t)
	ctx := context.Background()
	h.g.SleepTick(ctx) // the first read is a baseline only
	h.idle(20 * time.Minute)
	h.counts.add(chatSvc, 3) // a visit at 20m
	h.idle(29 * time.Minute)
	if a := h.app(t); a.State != "running" {
		t.Fatalf("slept 29m after a visit: %s", a.State)
	}
	// HEAD requests are not visits: the counter reader leaves them out.
	h.idle(2 * time.Minute)
	a := h.app(t)
	if a.State != "sleeping" || a.Asleep == nil || a.Asleep.Phase != "sleeping" || a.Asleep.Replicas["Deployment/chat"] != 1 || a.Asleep.Replicas["StatefulSet/chat-d-cache"] != 1 {
		t.Fatalf("after 31m idle: %s %+v", a.State, a.Asleep)
	}
	if got := h.cluster.replicas("app-chat"); !slices.Equal(got, []int32{0, 0}) {
		t.Fatalf("workloads after sleep: %v", got)
	}
	if got := h.cluster.wakerHosts(); !slices.Equal(got, []string{"chat.example.com"}) {
		t.Fatalf("waker after sleep: %v", got)
	}
	_, m, _ := h.do(t, h.operator, "GET", "/api/apps/"+h.id, nil)
	if m["state"] != "sleeping" || m["sleep"] != "30m" {
		t.Fatalf("answer while asleep: %v", m)
	}

	// A browser's visit: the starting page, and the wake begins.
	resp, body := h.visit(t, "GET", "chat.example.com", "text/html,application/xhtml+xml")
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "5" ||
		!strings.Contains(body, "Starting chat") || !strings.Contains(body, `http-equiv="refresh"`) ||
		!strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("waker page: %d %v %s", resp.StatusCode, resp.Header, body)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Equal(h.cluster.replicas("app-chat"), []int32{1, 1}) {
		if time.Now().After(deadline) {
			t.Fatalf("not started: %v %+v", h.cluster.replicas("app-chat"), h.app(t).Asleep)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if a := h.app(t); a.State != "sleeping" || a.Asleep == nil || a.Asleep.Phase != "waking" {
		t.Fatalf("while starting: %s %+v", a.State, a.Asleep)
	}
	if got := h.cluster.wakerHosts(); len(got) != 1 {
		t.Fatalf("the waker let go before the app was ready: %v", got)
	}
	h.cluster.setReady("app-chat")
	a = h.waitState(t, "running")
	if a.Asleep != nil || a.Message != "" {
		t.Fatalf("after waking: %+v %q", a.Asleep, a.Message)
	}
	h.waitWakerEmpty(t)
	// It does not fall asleep again at once: the wake was a visit.
	h.idle(10 * time.Minute)
	if a := h.app(t); a.State != "running" {
		t.Fatalf("asleep again 10m after a wake: %s", a.State)
	}
}

func TestNoSleepWithoutTraffic(t *testing.T) {
	h := newSleepHarness(t)
	h.counts.fail(errors.New("connection refused"))
	h.idle(3 * time.Hour)
	if a := h.app(t); a.State != "running" {
		t.Fatalf("slept with no counters: %s", a.State)
	}
	// Back: the first read is a baseline, and the idle time starts again.
	h.counts.fail(nil)
	h.idle(20 * time.Minute)
	if a := h.app(t); a.State != "running" {
		t.Fatalf("slept 20m after the counters came back: %s", a.State)
	}
	h.idle(15 * time.Minute)
	if a := h.app(t); a.State != "sleeping" {
		t.Fatalf("did not sleep once the counters were back: %s", a.State)
	}
}

func TestNoSleepWhileTheAgentWorks(t *testing.T) {
	h := newSleepHarness(t)
	h.do(t, h.operator, "PUT", "/api/apps/"+h.id+"/secrets/openai.key", map[string]string{"value": openAIValue})
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "add", "app": h.id}); code != http.StatusCreated && code != http.StatusAccepted && code != http.StatusOK {
		t.Fatalf("queue: %d %s", code, raw)
	}
	h.idle(2 * time.Hour)
	if a := h.app(t); a.State != "running" {
		t.Fatalf("slept with a request queued: %s", a.State)
	}
}

func TestNoSleepWhenTheWakerCannotBeSet(t *testing.T) {
	h := newSleepHarness(t)
	h.cluster.wakerErr = errors.New("forbidden")
	h.idle(time.Hour)
	if a := h.app(t); a.State != "running" || a.Asleep != nil {
		t.Fatalf("asleep with no waker: %s %+v", a.State, a.Asleep)
	}
	if got := h.cluster.replicas("app-chat"); !slices.Equal(got, []int32{1, 1}) {
		t.Fatalf("stopped with no waker: %v", got)
	}
}

func TestAlwaysOnAppsNeverSleep(t *testing.T) {
	h := newSleepHarness(t)
	if _, err := h.g.SetAppSleep(context.Background(), "ops", h.id, "never"); err != nil {
		t.Fatal(err)
	}
	h.idle(25 * time.Hour)
	if a := h.app(t); a.State != "running" {
		t.Fatalf("an app set to never slept: %s", a.State)
	}
}

func TestWakerAnswers(t *testing.T) {
	h := newSleepHarness(t)
	h.idle(32 * time.Minute)
	if a := h.app(t); a.State != "sleeping" {
		t.Fatalf("not asleep: %s", a.State)
	}
	// HEAD and OPTIONS do not wake it.
	for _, m := range []string{"HEAD", "OPTIONS"} {
		resp, _ := h.visit(t, m, "chat.example.com", "text/html")
		if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
			t.Fatalf("%s: %d", m, resp.StatusCode)
		}
	}
	time.Sleep(20 * time.Millisecond)
	if a := h.app(t); a.Asleep.Phase != "sleeping" {
		t.Fatalf("HEAD woke it: %+v", a.Asleep)
	}
	// An API client and a POST: plain words, 503, and the wake starts.
	resp, body := h.visit(t, "POST", "Chat.Example.com:443", "application/json")
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "5" || strings.Contains(body, "<") || !strings.Contains(body, "chat is starting") {
		t.Fatalf("POST: %d %s", resp.StatusCode, body)
	}
	deadline := time.Now().Add(5 * time.Second)
	for h.app(t).Asleep == nil || h.app(t).Asleep.Phase != "waking" {
		if time.Now().After(deadline) {
			t.Fatal("a POST did not wake it")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Another host is not the waker's, and the API on an app host is never reached.
	resp, body = h.visit(t, "GET", "other.example.com", "text/html")
	if resp.StatusCode == http.StatusServiceUnavailable || strings.Contains(body, "chat") {
		t.Fatalf("another host: %d %s", resp.StatusCode, body)
	}
	req, _ := http.NewRequest("GET", h.srv.URL+"/api/apps", nil)
	req.Host = "chat.example.com"
	req.Header.Set("Authorization", "Bearer "+h.operator)
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := io.ReadAll(r2.Body)
	r2.Body.Close()
	if r2.StatusCode != http.StatusServiceUnavailable || strings.Contains(string(b2), h.id) {
		t.Fatalf("the API answered on an app's host: %d %s", r2.StatusCode, b2)
	}
	// Too many answers to one address: 429.
	var last int
	for range wakerVisitsPerMin + 5 {
		resp, _ := h.visit(t, "GET", "chat.example.com", "text/html")
		last = resp.StatusCode
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("no limit per address: %d", last)
	}
}

func TestWakeThroughTheAPI(t *testing.T) {
	h := newSleepHarness(t)
	h.cluster.autoReady = true
	// Running: a no-op.
	if code, m, raw := h.do(t, h.operator, "POST", "/api/apps/"+h.id+"/wake", nil); code != http.StatusOK || m["state"] != "running" {
		t.Fatalf("wake a running app: %d %s", code, raw)
	}
	h.idle(31 * time.Minute)
	if code, _, raw := h.do(t, h.operator, "POST", "/api/apps/"+h.id+"/wake", nil); code != http.StatusOK {
		t.Fatalf("wake: %d %s", code, raw)
	}
	h.waitState(t, "running")
	// A removed app is never woken.
	h.report(t, h.id, "removed")
	if code, _, raw := h.do(t, h.operator, "POST", "/api/apps/"+h.id+"/wake", nil); code != http.StatusConflict {
		t.Fatalf("wake a removed app: %d %s", code, raw)
	}
	if code, _, _ := h.do(t, h.reader, "POST", "/api/apps/"+h.id+"/wake", nil); code != http.StatusForbidden {
		t.Fatalf("a reader woke an app: %d", code)
	}
}

func TestWakeThatNeverEndsFails(t *testing.T) {
	h := newSleepHarness(t)
	h.idle(31 * time.Minute)
	if _, err := h.g.WakeApp(context.Background(), "ops", h.id); err != nil {
		t.Fatal(err)
	}
	h.clock.add(11 * time.Minute)
	a := h.waitState(t, "failed")
	if a.Asleep != nil || !strings.Contains(a.Message, "did not start again") {
		t.Fatalf("after the wake timed out: %+v %q", a.Asleep, a.Message)
	}
	h.g.SleepTick(context.Background())
	if got := h.cluster.wakerHosts(); len(got) != 0 {
		t.Fatalf("the waker kept a failed app: %v", got)
	}
}

// After a restart the records say what must be true: a sleeping app is
// stopped and on the waker, a waking one finishes waking.
func TestReconcileAfterRestart(t *testing.T) {
	h := newSleepHarness(t)
	since := h.clock.Now()
	if _, err := h.g.store.UpdateApp(h.id, func(a *App) error {
		a.State = "sleeping"
		a.Asleep = &AppAsleep{Phase: "sleeping", Since: since, Replicas: map[string]int32{"Deployment/chat": 1, "StatefulSet/chat-d-cache": 1}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// It crashed before the waker was set and the workloads stopped.
	h.g.SleepTick(context.Background())
	if got := h.cluster.replicas("app-chat"); !slices.Equal(got, []int32{0, 0}) {
		t.Fatalf("workloads: %v", got)
	}
	if got := h.cluster.wakerHosts(); !slices.Equal(got, []string{"chat.example.com"}) {
		t.Fatalf("waker: %v", got)
	}
	// Half woken: scaled to 1 but not ready, then the gateway restarted.
	if _, err := h.g.store.UpdateApp(h.id, func(a *App) error {
		a.Asleep.Phase, a.Asleep.WakeStarted = "waking", h.clock.Now()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	g2 := h.g // the same store; a new sleeper memory
	g2.sleep.mu.Lock()
	g2.sleep.watching, g2.sleep.counts, g2.sleep.baseline = map[string]bool{}, map[string]float64{}, false
	g2.sleep.mu.Unlock()
	h.cluster.autoReady = true
	g2.SleepTick(context.Background())
	h.waitState(t, "running")
	if got := h.cluster.replicas("app-chat"); !slices.Equal(got, []int32{1, 1}) {
		t.Fatalf("workloads after the wake finished: %v", got)
	}
	h.waitWakerEmpty(t)
}

// When the agent works on a sleeping app (an upgrade, a remove), its run
// owns the workloads: the sleep record goes and the waker lets go.
func TestAgentReportEndsSleep(t *testing.T) {
	h := newSleepHarness(t)
	h.idle(31 * time.Minute)
	if a := h.app(t); a.State != "sleeping" {
		t.Fatalf("not asleep: %s", a.State)
	}
	h.report(t, h.id, "installing")
	if a := h.app(t); a.Asleep != nil {
		t.Fatalf("still asleep after the agent reported: %+v", a.Asleep)
	}
	h.g.sleepReconcile(context.Background())
	if got := h.cluster.wakerHosts(); len(got) != 0 {
		t.Fatalf("waker after the agent took over: %v", got)
	}
	h.report(t, h.id, "running", "chat.example.com")
	if a := h.app(t); !a.LastRequest.Equal(h.clock.Now()) {
		t.Fatalf("a start is a visit: %v", a.LastRequest)
	}
	h.idle(20 * time.Minute)
	if a := h.app(t); a.State != "running" {
		t.Fatalf("asleep 20m after an upgrade: %s", a.State)
	}
}

func TestSleepIsOffInIPMode(t *testing.T) {
	g := newTestGateway(t)
	g.opts.IP = "192.0.2.10"
	g.SetSleep(SleepOptions{Cluster: newFakeSleepCluster(), Requests: (&fakeCounts{}).read})
	if g.sleepOn() {
		t.Fatal("sleep is on in IP mode")
	}
	g.SleepTick(context.Background()) // no-op, no panic
}

func TestParseServiceRequests(t *testing.T) {
	body := `# HELP traefik_service_requests_total How many HTTP requests processed on a service, partitioned by status code, protocol, and method.
# TYPE traefik_service_requests_total counter
traefik_service_requests_total{code="200",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes"} 40
traefik_service_requests_total{code="304",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes"} 2
traefik_service_requests_total{code="200",method="HEAD",protocol="http",service="app-chat-chat-8080@kubernetes"} 900
traefik_service_requests_total{code="204",method="OPTIONS",protocol="http",service="app-chat-chat-8080@kubernetes"} 7
traefik_service_requests_total{code="201",method="POST",protocol="http",service="app-a-b-80@kubernetes"} 1e3
traefik_service_requests_total{code="200",method="GET",protocol="http",service="we\"ird}\\x@kubernetes"} 3 1733740000000
traefik_service_requests_total{code="200",method="GET",protocol="http"} 9
traefik_service_requests_total{service="bad} NaN
traefik_service_requests_total{code="200",method="GET",service="app-chat-chat-8080@kubernetes"} -4
traefik_service_requests_total_other{service="app-chat-chat-8080@kubernetes"} 100
traefik_entrypoint_requests_total{code="200",entrypoint="websecure",method="GET",protocol="http"} 5000
`
	got, err := ParseServiceRequests(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]float64{"app-chat-chat-8080": 42, "app-a-b-80": 1000, `we"ird}\x`: 3}
	var keys []string
	for k := range got {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %v, want %v (all: %v)", k, got[k], v, keys)
		}
	}
	// No per-service counters at all: traffic cannot be seen.
	if _, err := ParseServiceRequests(strings.NewReader("traefik_entrypoint_requests_total{code=\"200\"} 5\n")); err == nil {
		t.Fatal("a body with no per-service counter was accepted")
	}
}

func TestTraefikRequestsReadsTheMetricsPort(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `traefik_service_requests_total{method="GET",service="s-a-80@kubernetes"} 4`+"\n")
	})
	mux.HandleFunc("/broken", func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", http.StatusInternalServerError) })
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	srv := ts.URL
	got, err := TraefikRequests(srv+"/metrics", nil)(context.Background())
	if err != nil || got["s-a-80"] != 4 {
		t.Fatalf("got %v %v", got, err)
	}
	if _, err := TraefikRequests(srv+"/broken", nil)(context.Background()); err == nil {
		t.Fatal("a 500 was read as counters")
	}
}
