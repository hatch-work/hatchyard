package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// fakeClock is an injectable clock for lease tests.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// queueHarness is the API harness with a fake clock and a short poll interval.
func queueHarness(t *testing.T) (apiHarness, *fakeClock) {
	t.Helper()
	h := newAPIHarness(t)
	clk := &fakeClock{t: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)}
	h.g.opts.Now = clk.Now
	h.g.opts.InstallPollInterval = 10 * time.Millisecond
	return h, clk
}

func queue(t *testing.T, h apiHarness, action, bundle string) map[string]any {
	t.Helper()
	code, m, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"action": action, "bundle": bundle, "requested_by": "ana@example.com"})
	if code != http.StatusCreated {
		t.Fatalf("queue %s %s: %d %s", action, bundle, code, raw)
	}
	return m
}

func installRows(t *testing.T, h apiHarness) []Call {
	t.Helper()
	calls, err := h.g.Calls(context.Background(), CallFilter{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	var out []Call
	for _, c := range calls {
		if strings.HasPrefix(c.Tool, "installs.") {
			out = append(out, c)
		}
	}
	// oldest first reads easier in the assertions
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

func TestInstallIDStable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.db")
	open := func() string {
		s, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		g, err := New(s, Options{})
		if err != nil {
			t.Fatal(err)
		}
		return g.InstallID()
	}
	first := open()
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(first) {
		t.Fatalf("install id = %q, want 32 hex characters", first)
	}
	if again := open(); again != first {
		t.Fatalf("install id changed across starts: %q then %q", first, again)
	}
	other := filepath.Join(t.TempDir(), "other.db")
	s, _ := store.Open(other)
	defer s.Close()
	g, _ := New(s, Options{})
	if g.InstallID() == first {
		t.Fatal("two installs got the same id")
	}

	h := newAPIHarness(t)
	code, m, _ := h.do(t, h.operator, "GET", "/api/install", nil)
	if code != 200 || m["id"] != h.g.InstallID() {
		t.Fatalf("GET /api/install: %d %v", code, m)
	}
}

func TestQueueCreateUnknownBundle(t *testing.T) {
	h, _ := queueHarness(t)
	code, m, _ := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"action": "add", "bundle": "nope"})
	if code != 400 || m["error"] != "there is no tool named nope in this gateway's catalog" {
		t.Fatalf("unknown bundle: %d %v", code, m)
	}
	code, m, _ = h.do(t, h.operator, "POST", "/api/installs", map[string]any{"action": "explode", "bundle": "gitea"})
	if code != 400 || m["error"] != "action must be add, upgrade, remove, publish or routes; now or restore for a backup; set for a policy request; run for an upgrade of Hatchyard or a park" {
		t.Fatalf("bad action: %d %v", code, m)
	}
	code, m, _ = h.do(t, h.operator, "POST", "/api/installs", map[string]any{"action": "add", "bundle": "gitea", "requested_by": strings.Repeat("a", 201)})
	if code != 400 || !strings.Contains(m["error"].(string), "200") {
		t.Fatalf("long requested_by: %d %v", code, m)
	}
	m = queue(t, h, "add", "gitea")
	if m["state"] != "pending" || m["install_id"] != h.g.InstallID() || m["bundle"] != "gitea" || m["action"] != "add" ||
		m["id"] == "" || m["nonce"] == "" || m["nonce"] == m["id"] || m["created_at"] == nil {
		t.Fatalf("created request: %v", m)
	}
}

func TestQueuePurgeOnlyWithRemove(t *testing.T) {
	h, _ := queueHarness(t)
	for _, action := range []string{"add", "upgrade"} {
		code, m, _ := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"action": action, "bundle": "gitea", "purge": true})
		if code != 400 || m["error"] != "purge is only allowed with remove" {
			t.Fatalf("purge with %s: %d %v", action, code, m)
		}
	}
	code, m, _ := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"action": "remove", "bundle": "gitea", "purge": true})
	if code != 201 || m["purge"] != true {
		t.Fatalf("purge with remove: %d %v", code, m)
	}
}

func TestQueueCreateConflict409(t *testing.T) {
	h, _ := queueHarness(t)
	queue(t, h, "add", "gitea")
	code, m, _ := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"action": "upgrade", "bundle": "gitea"})
	if code != 409 || m["error"] != "a request for gitea is already waiting or running" {
		t.Fatalf("second pending: %d %v", code, m)
	}
	// running counts as open too
	if code, _, raw := h.do(t, h.operator, "GET", "/api/installs/next", nil); code != 200 {
		t.Fatalf("next: %d %s", code, raw)
	}
	if code, _, _ := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"action": "upgrade", "bundle": "gitea"}); code != 409 {
		t.Fatalf("while running: %d", code)
	}
	// another bundle is fine
	queue(t, h, "add", "argocd")
}

func TestQueueNextHandsOutOldestAndLeases(t *testing.T) {
	h, clk := queueHarness(t)
	first := queue(t, h, "add", "gitea")
	clk.Add(time.Second)
	queue(t, h, "add", "argocd")
	code, m, raw := h.do(t, h.operator, "GET", "/api/installs/next?wait=1s", nil)
	if code != 200 || m["id"] != first["id"] || m["state"] != "running" {
		t.Fatalf("next: %d %s", code, raw)
	}
	lease, err := time.Parse(time.RFC3339Nano, m["lease_until"].(string))
	if err != nil || !lease.Equal(clk.Now().Add(5*time.Minute)) {
		t.Fatalf("lease_until = %v (%v), want now+5m", m["lease_until"], err)
	}
	code, m, _ = h.do(t, h.operator, "GET", "/api/installs/next", nil)
	if code != 200 || m["bundle"] != "argocd" {
		t.Fatalf("second next: %d %v", code, m)
	}
	code, _, _ = h.do(t, h.operator, "GET", "/api/installs/next", nil)
	if code != http.StatusNoContent {
		t.Fatalf("empty queue: %d", code)
	}
	code, m, _ = h.do(t, h.operator, "GET", "/api/installs/next?wait=61s", nil)
	if code != 400 || !strings.Contains(m["error"].(string), "60") {
		t.Fatalf("wait over 60s: %d %v", code, m)
	}
}

func TestQueueNextConcurrentNeverSharesARow(t *testing.T) {
	h, _ := queueHarness(t)
	bundles := []string{"gitea", "argocd", "jenkins"}
	for _, b := range bundles {
		queue(t, h, "add", b)
	}
	var mu sync.Mutex
	seen := map[string]int{}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, m, _ := h.do(t, h.operator, "GET", "/api/installs/next", nil)
			if code == 200 {
				mu.Lock()
				seen[m["id"].(string)]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(seen) != len(bundles) {
		t.Fatalf("handed out %d distinct requests, want %d: %v", len(seen), len(bundles), seen)
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("request %s handed out %d times", id, n)
		}
	}
}

func TestQueueNextLongPollTimesOut204(t *testing.T) {
	h, _ := queueHarness(t)
	start := time.Now()
	code, _, _ := h.do(t, h.operator, "GET", "/api/installs/next?wait=300ms", nil)
	if code != http.StatusNoContent {
		t.Fatalf("empty long-poll: %d", code)
	}
	if took := time.Since(start); took < 250*time.Millisecond {
		t.Fatalf("long-poll answered after %v, want it to wait", took)
	}
	// a request queued while someone waits is handed out before the wait ends
	done := make(chan map[string]any, 1)
	go func() {
		code, m, _ := h.do(t, h.operator, "GET", "/api/installs/next?wait=10s", nil)
		if code != 200 {
			m = nil
		}
		done <- m
	}()
	time.Sleep(100 * time.Millisecond)
	queue(t, h, "add", "gitea")
	select {
	case m := <-done:
		if m == nil || m["bundle"] != "gitea" {
			t.Fatalf("waiting next got %v", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting next was not woken by a new request")
	}
}

func TestQueueHeartbeatExtendsLease(t *testing.T) {
	h, clk := queueHarness(t)
	req := queue(t, h, "add", "gitea")
	id := req["id"].(string)
	code, _, _ := h.do(t, h.operator, "PATCH", "/api/installs/"+id, map[string]any{"state": "running", "progress": "x"})
	if code != 409 {
		t.Fatalf("heartbeat on a pending request: %d", code)
	}
	h.do(t, h.operator, "GET", "/api/installs/next", nil)
	clk.Add(4 * time.Minute)
	code, m, raw := h.do(t, h.operator, "PATCH", "/api/installs/"+id, map[string]any{"state": "running", "progress": "rendering the chart"})
	if code != 200 || m["progress"] != "rendering the chart" {
		t.Fatalf("heartbeat: %d %s", code, raw)
	}
	lease, _ := time.Parse(time.RFC3339Nano, m["lease_until"].(string))
	if !lease.Equal(clk.Now().Add(5 * time.Minute)) {
		t.Fatalf("lease_until = %v, want %v", lease, clk.Now().Add(5*time.Minute))
	}
	// 4 more minutes: past the first lease, inside the extended one
	clk.Add(4 * time.Minute)
	queue(t, h, "add", "argocd")
	code, m, _ = h.do(t, h.operator, "GET", "/api/installs/next", nil)
	if code != 200 || m["bundle"] != "argocd" {
		t.Fatalf("a heartbeated request must not go back to pending: %d %v", code, m)
	}
	code, m, _ = h.do(t, h.operator, "PATCH", "/api/installs/nosuch", map[string]any{"state": "running"})
	if code != 404 {
		t.Fatalf("unknown id: %d %v", code, m)
	}
	code, m, _ = h.do(t, h.operator, "PATCH", "/api/installs/"+id, map[string]any{"state": "pending"})
	if code != 400 {
		t.Fatalf("bad state: %d %v", code, m)
	}
}

func TestQueueLeaseExpiryReturnsToPending(t *testing.T) {
	h, clk := queueHarness(t)
	req := queue(t, h, "add", "gitea")
	h.do(t, h.operator, "GET", "/api/installs/next", nil)
	clk.Add(5 * time.Minute)
	if code, _, _ := h.do(t, h.operator, "GET", "/api/installs/next", nil); code != 204 {
		t.Fatalf("exactly at the lease end the request is still leased: %d", code)
	}
	clk.Add(time.Second)
	code, m, _ := h.do(t, h.operator, "GET", "/api/installs/next", nil)
	if code != 200 || m["id"] != req["id"] || m["state"] != "running" {
		t.Fatalf("expired lease handed out again: %d %v", code, m)
	}
	rows := installRows(t, h)
	var expired bool
	for _, r := range rows {
		if r.Tool == "installs.expire" && strings.Contains(r.ArgsSummary, req["id"].(string)) {
			expired = true
		}
	}
	if !expired {
		t.Fatalf("no audit row for the lease expiry: %+v", rows)
	}
}

func TestQueueFinalStatesAreFinal(t *testing.T) {
	h, _ := queueHarness(t)
	for _, final := range []string{"done", "failed"} {
		req := queue(t, h, "add", "gitea")
		id := req["id"].(string)
		h.do(t, h.operator, "GET", "/api/installs/next", nil)
		code, m, _ := h.do(t, h.operator, "PATCH", "/api/installs/"+id, map[string]any{"state": final, "message": "finished"})
		if code != 200 || m["state"] != final || m["message"] != "finished" {
			t.Fatalf("finish %s: %d %v", final, code, m)
		}
		for _, again := range []string{"running", "done", "failed"} {
			code, m, _ = h.do(t, h.operator, "PATCH", "/api/installs/"+id, map[string]any{"state": again})
			if code != 409 || !strings.Contains(m["error"].(string), "finished") {
				t.Fatalf("%s after %s: %d %v", again, final, code, m)
			}
		}
	}
	code, _, raw := h.do(t, h.operator, "GET", "/api/installs?limit=1", nil)
	var list []map[string]any
	json.Unmarshal([]byte(raw), &list)
	if code != 200 || len(list) != 1 || list[0]["state"] != "failed" {
		t.Fatalf("newest first: %d %s", code, raw)
	}
	code, _, raw = h.do(t, h.operator, "GET", "/api/installs", nil)
	json.Unmarshal([]byte(raw), &list)
	if code != 200 || len(list) != 2 {
		t.Fatalf("list: %d %s", code, raw)
	}
	if code, _, _ := h.do(t, h.operator, "GET", "/api/installs?limit=101", nil); code != 400 {
		t.Fatalf("limit over 100: %d", code)
	}
}

func TestQueueMessageScrubbedAndCapped(t *testing.T) {
	h, _ := queueHarness(t)
	id := queue(t, h, "add", "gitea")["id"].(string)
	h.do(t, h.operator, "GET", "/api/installs/next", nil)
	code, m, _ := h.do(t, h.operator, "PATCH", "/api/installs/"+id, map[string]any{"state": "running", "progress": "using hy_abcdef123456 " + strings.Repeat("p", 600)})
	if code != 200 {
		t.Fatalf("heartbeat: %d %v", code, m)
	}
	p := m["progress"].(string)
	if strings.Contains(p, "hy_abcdef") || !strings.Contains(p, "[redacted]") || len(p) > 500 {
		t.Fatalf("progress not scrubbed and capped (%d bytes): %q", len(p), p)
	}
	msg := "helm said: token ghp_secretsecretsecret failed\n" + strings.Repeat("ü", 5000)
	code, m, _ = h.do(t, h.operator, "PATCH", "/api/installs/"+id, map[string]any{"state": "failed", "message": msg})
	if code != 200 {
		t.Fatalf("fail: %d %v", code, m)
	}
	got := m["message"].(string)
	if strings.Contains(got, "ghp_secret") || !strings.Contains(got, "[redacted]") || len(got) > 4096 {
		t.Fatalf("message not scrubbed and capped (%d bytes)", len(got))
	}
	_, _, raw := h.do(t, h.operator, "GET", "/api/installs", nil)
	if strings.Contains(raw, "ghp_secret") || strings.Contains(raw, "hy_abcdef") {
		t.Fatal("the stored request still holds the token")
	}
}

func TestQueueNotOperator403(t *testing.T) {
	h, _ := queueHarness(t)
	for _, r := range []struct{ method, path string }{
		{"GET", "/api/install"},
		{"POST", "/api/installs"},
		{"GET", "/api/installs"},
		{"GET", "/api/installs/next"},
		{"PATCH", "/api/installs/abc"},
	} {
		code, _, _ := h.do(t, h.reader, r.method, r.path, map[string]any{"action": "add", "bundle": "gitea"})
		if code != http.StatusForbidden {
			t.Fatalf("%s %s with a reader key: %d", r.method, r.path, code)
		}
		code, _, _ = h.do(t, "hy_nope", r.method, r.path, nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("%s %s with no valid key: %d", r.method, r.path, code)
		}
	}
	_, _, raw := h.do(t, h.operator, "GET", "/api/installs", nil)
	if raw != "[]\n" {
		t.Fatalf("a refused POST must queue nothing: %s", raw)
	}
}

func TestQueueAuditRows(t *testing.T) {
	h, clk := queueHarness(t)
	code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"action": "add", "bundle": "gitea", "requested_by": "ana@example.com",
		"set": map[string]string{"admin_password": "hunter2-very-secret", "domain": "plain-value-xyz"}})
	if code != 201 {
		t.Fatalf("queue: %d %s", code, raw)
	}
	var req map[string]any
	json.Unmarshal([]byte(raw), &req)
	id := req["id"].(string)
	if set, _ := req["set"].(map[string]any); set["admin_password"] != "hunter2-very-secret" {
		t.Fatalf("the agent needs set back: %v", req["set"])
	}
	h.do(t, h.operator, "GET", "/api/installs/next", nil)
	for i := 0; i < 20; i++ {
		clk.Add(time.Minute)
		if code, _, _ := h.do(t, h.operator, "PATCH", "/api/installs/"+id, map[string]any{"state": "running", "progress": "step"}); code != 200 {
			t.Fatalf("heartbeat %d: %d", i, code)
		}
	}
	h.do(t, h.operator, "PATCH", "/api/installs/"+id, map[string]any{"state": "done", "message": "installed"})

	rows := installRows(t, h)
	count := map[string]int{}
	for _, r := range rows {
		count[r.Tool]++
		if r.KeyName != "ops" {
			t.Fatalf("row without the key name: %+v", r)
		}
		for _, want := range []string{id, `"bundle":"gitea"`, `"action":"add"`, `"state":`} {
			if !strings.Contains(r.ArgsSummary, want) {
				t.Fatalf("row %s misses %s: %s", r.Tool, want, r.ArgsSummary)
			}
		}
		if strings.Contains(r.ArgsSummary, "hunter2") || strings.Contains(r.ArgsSummary, "plain-value-xyz") || strings.Contains(r.Error, "hunter2") {
			t.Fatalf("a set value reached the audit log: %+v", r)
		}
	}
	// heartbeats 1, 10 and 20 of 20
	want := map[string]int{"installs.create": 1, "installs.next": 1, "installs.heartbeat": 3, "installs.finish": 1}
	for tool, n := range want {
		if count[tool] != n {
			t.Fatalf("%s rows = %d, want %d (all: %v)", tool, count[tool], n, count)
		}
	}
	if !strings.Contains(rows[0].ArgsSummary, "ana@example.com") {
		t.Fatalf("the create row must say who asked: %s", rows[0].ArgsSummary)
	}
}

func TestQueueHandOutSetsStartedAt(t *testing.T) {
	h, clk := queueHarness(t)
	req := queue(t, h, "add", "gitea")
	id := req["id"].(string)
	if _, ok := req["started_at"]; ok {
		t.Fatalf("a pending request has started_at: %v", req)
	}
	clk.Add(7 * time.Minute)
	code, m, raw := h.do(t, h.operator, "GET", "/api/installs/next", nil)
	if code != 200 {
		t.Fatalf("next: %d %s", code, raw)
	}
	started, err := time.Parse(time.RFC3339Nano, m["started_at"].(string))
	if err != nil || !started.Equal(clk.Now()) {
		t.Fatalf("started_at = %v (%v), want the claim time %v", m["started_at"], err, clk.Now())
	}
	if _, ok := m["heartbeat_at"]; ok {
		t.Fatalf("heartbeat_at before any heartbeat: %v", m)
	}
	clk.Add(time.Minute)
	code, m, raw = h.do(t, h.operator, "PATCH", "/api/installs/"+id, map[string]any{"state": "running", "progress": "x"})
	if code != 200 {
		t.Fatalf("heartbeat: %d %s", code, raw)
	}
	beat, _ := time.Parse(time.RFC3339Nano, m["heartbeat_at"].(string))
	if !beat.Equal(clk.Now()) || !started.Equal(clk.Now().Add(-time.Minute)) {
		t.Fatalf("heartbeat_at %v, started_at %v", beat, started)
	}
	// the list shows both
	_, _, raw = h.do(t, h.operator, "GET", "/api/installs", nil)
	if !strings.Contains(raw, `"started_at"`) || !strings.Contains(raw, `"heartbeat_at"`) {
		t.Fatalf("list lacks started_at or heartbeat_at: %s", raw)
	}
}
