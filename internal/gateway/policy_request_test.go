package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// postRaw sends body as it is, so a test can send fields InstallInput does
// not have.
func postRaw(t *testing.T, h apiHarness, key, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("POST", h.srv.URL+"/api/installs", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

// A policy request is queued with retain_days only, under its own target,
// one at a time, and audited with the number.
func TestQueuePolicyRequest(t *testing.T) {
	h, _ := queueHarness(t)
	code, m, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "policy", "action": "set",
		"set": map[string]string{"retain_days": "7"}, "requested_by": "console:billing"})
	if code != http.StatusCreated {
		t.Fatalf("queue: %d %s", code, raw)
	}
	set, _ := m["set"].(map[string]any)
	if m["kind"] != "policy" || m["action"] != "set" || m["bundle"] != PolicyBundle || set["retain_days"] != "7" || m["state"] != "pending" || m["install_id"] != h.g.InstallID() {
		t.Fatalf("created %v", m)
	}
	code, m, _ = h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "policy", "action": "set", "set": map[string]string{"retain_days": "30"}})
	if code != http.StatusConflict || m["error"] != "a request for the policy is already waiting or running" {
		t.Fatalf("second: %d %v", code, m)
	}
	// Other kinds are not held up by it.
	queue(t, h, "add", "gitea")
	rows := installRows(t, h)
	if len(rows) == 0 || !strings.Contains(rows[0].ArgsSummary, `"kind":"policy","action":"set","retain_days":"7"`) || !strings.Contains(rows[0].ArgsSummary, "console:billing") {
		t.Fatalf("audit rows %+v", rows)
	}
	code, _, raw = h.do(t, h.operator, "GET", "/api/installs/next", nil)
	var got InstallRequest
	json.Unmarshal([]byte(raw), &got)
	if code != 200 || got.Kind != "policy" || got.Set[PolicyRetainDays] != "7" || InstallKind(got) != "policy" {
		t.Fatalf("next: %d %s", code, raw)
	}
}

// Everything but a whole number of days from 1 to 3650 in retain_days,
// and anything else in the request, is refused and queues nothing.
func TestQueuePolicyRequestRefused(t *testing.T) {
	h, _ := queueHarness(t)
	for name, body := range map[string]map[string]any{
		"zero":          {"kind": "policy", "action": "set", "set": map[string]string{"retain_days": "0"}},
		"too many":      {"kind": "policy", "action": "set", "set": map[string]string{"retain_days": "3651"}},
		"negative":      {"kind": "policy", "action": "set", "set": map[string]string{"retain_days": "-7"}},
		"leading zero":  {"kind": "policy", "action": "set", "set": map[string]string{"retain_days": "07"}},
		"plus":          {"kind": "policy", "action": "set", "set": map[string]string{"retain_days": "+7"}},
		"spaces":        {"kind": "policy", "action": "set", "set": map[string]string{"retain_days": " 7"}},
		"words":         {"kind": "policy", "action": "set", "set": map[string]string{"retain_days": "seven"}},
		"huge":          {"kind": "policy", "action": "set", "set": map[string]string{"retain_days": "99999999999999999999"}},
		"empty":         {"kind": "policy", "action": "set", "set": map[string]string{"retain_days": ""}},
		"no set":        {"kind": "policy", "action": "set"},
		"other key":     {"kind": "policy", "action": "set", "set": map[string]string{"calls_per_minute": "7"}},
		"extra key":     {"kind": "policy", "action": "set", "set": map[string]string{"retain_days": "7", "block_on": "low"}},
		"add":           {"kind": "policy", "action": "add", "set": map[string]string{"retain_days": "7"}},
		"remove":        {"kind": "policy", "action": "remove", "set": map[string]string{"retain_days": "7"}},
		"restore":       {"kind": "policy", "action": "restore", "set": map[string]string{"retain_days": "7"}},
		"app":           {"kind": "policy", "action": "set", "app": "0123456789abcdef0123456789abcdef", "set": map[string]string{"retain_days": "7"}},
		"purge":         {"kind": "policy", "action": "set", "purge": true, "set": map[string]string{"retain_days": "7"}},
		"other target":  {"kind": "policy", "action": "set", "bundle": "gitea", "set": map[string]string{"retain_days": "7"}},
		"template":      {"kind": "policy", "action": "set", "template": map[string]any{"template": "x"}, "set": map[string]string{"retain_days": "7"}},
		"set on bundle": {"action": "set", "bundle": "gitea"},
		"set on backup": {"kind": "backup", "action": "set"},
	} {
		code, m, raw := h.do(t, h.operator, "POST", "/api/installs", body)
		if code != http.StatusBadRequest || m["error"] == "" {
			t.Fatalf("%s: %d %s", name, code, raw)
		}
	}
	// Fields the request does not have.
	for _, body := range []string{
		`{"kind":"policy","action":"set","set":{"retain_days":"7"},"retain_days":7}`,
		`{"kind":"policy","action":"set","set":{"retain_days":"7"},"audit":{"retain_days":7}}`,
	} {
		code, m := postRaw(t, h, h.operator, body)
		if code != http.StatusBadRequest || !strings.Contains(m["error"].(string), "unknown field") {
			t.Fatalf("%s: %d %v", body, code, m)
		}
	}
	// A number instead of text is not valid either.
	if code, _ := postRaw(t, h, h.operator, `{"kind":"policy","action":"set","set":{"retain_days":7}}`); code != http.StatusBadRequest {
		t.Fatalf("number: %d", code)
	}
	_, _, raw := h.do(t, h.operator, "GET", "/api/installs", nil)
	if raw != "[]\n" {
		t.Fatalf("a refused request queued something: %s", raw)
	}
	// The edges are fine.
	for _, v := range []string{"1", "3650"} {
		code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "policy", "action": "set", "set": map[string]string{"retain_days": v}})
		if code != http.StatusCreated {
			t.Fatalf("%s: %d %s", v, code, raw)
		}
		h.do(t, h.operator, "GET", "/api/installs/next", nil)
		var list []InstallRequest
		_, _, raw = h.do(t, h.operator, "GET", "/api/installs?limit=1", nil)
		json.Unmarshal([]byte(raw), &list)
		h.do(t, h.operator, "PATCH", "/api/installs/"+list[0].ID, map[string]any{"state": "done"})
	}
}

// Only an operator key queues a policy request: the same keys that queue
// every other install request.
func TestQueuePolicyRequestNeedsOperator(t *testing.T) {
	h, _ := queueHarness(t)
	observer, _, err := h.g.CreateKey(context.Background(), "console-overview", []string{ObserverGrant})
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"kind": "policy", "action": "set", "set": map[string]string{"retain_days": "7"}}
	for name, key := range map[string]string{"reader": h.reader, "observer": observer} {
		if code, _, _ := h.do(t, key, "POST", "/api/installs", body); code != http.StatusForbidden {
			t.Fatalf("%s: %d", name, code)
		}
	}
	if code, _, _ := h.do(t, "hy_nope", "POST", "/api/installs", body); code != http.StatusUnauthorized {
		t.Fatalf("no key: %d", code)
	}
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", body); code != http.StatusCreated {
		t.Fatalf("operator: %d %s", code, raw)
	}
}

// The gateway restarts while the request runs: the request is still
// running in the new gateway, the agent's report lands there, and the new
// gateway's numbers say the new retention.
func TestPolicyRequestAcrossGatewayRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.db")
	ctx := context.Background()
	s1, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	g1, err := New(s1, Options{AuditRetainDays: 90})
	if err != nil {
		t.Fatal(err)
	}
	r, err := g1.QueueInstall(ctx, "ops", InstallInput{Kind: "policy", Action: PolicyAction, Set: map[string]string{PolicyRetainDays: "7"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := g1.NextInstall(ctx, "ops", 0); !ok || err != nil {
		t.Fatalf("next: %v %v", ok, err)
	}
	if st, err := g1.CallStats(ctx, CallFilter{}); err != nil || st.RetainDays != 90 {
		t.Fatalf("before: %d, %v", st.RetainDays, err)
	}
	s1.Close()

	// The new pod reads the new policy (serve passes audit.retain_days).
	s2, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	g2, err := New(s2, Options{AuditRetainDays: 7})
	if err != nil {
		t.Fatal(err)
	}
	msg := "Tool call records are now kept 7 days; records older than 7 days will be moved to the call archive, as usage metadata only."
	done, err := g2.ReportInstall(ctx, "ops", r.ID, InstallUpdate{State: "done", Message: msg})
	if err != nil || done.State != "done" || done.Message != msg {
		t.Fatalf("report after restart: %+v, %v", done, err)
	}
	if st, err := g2.CallStats(ctx, CallFilter{}); err != nil || st.RetainDays != 7 {
		t.Fatalf("after: %d, %v", st.RetainDays, err)
	}
}

// A policy request may set max_size, alone or with retain_days; it is
// audited with both.
func TestQueuePolicyRequestMaxSize(t *testing.T) {
	h, _ := queueHarness(t)
	finish := func() {
		t.Helper()
		_, _, raw := h.do(t, h.operator, "GET", "/api/installs/next", nil)
		var got InstallRequest
		json.Unmarshal([]byte(raw), &got)
		if got.Kind != "policy" {
			t.Fatalf("next: %s", raw)
		}
		h.do(t, h.operator, "PATCH", "/api/installs/"+got.ID, map[string]any{"state": "done"})
	}
	for _, set := range []map[string]string{
		{"max_size": "small"},
		{"max_size": "large"},
		{"retain_days": "7", "max_size": "medium"},
	} {
		code, m, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "policy", "action": "set", "set": set})
		if code != http.StatusCreated {
			t.Fatalf("%v: %d %s", set, code, raw)
		}
		got, _ := m["set"].(map[string]any)
		if got["max_size"] != set["max_size"] || len(got) != len(set) {
			t.Fatalf("%v: created %v", set, m)
		}
		finish()
	}
	rows := installRows(t, h)
	found := false
	for _, r := range rows {
		found = found || strings.Contains(r.ArgsSummary, `"retain_days":"7","visible_days":"","max_size":"medium"`)
	}
	if !found {
		t.Fatalf("audit rows %+v", rows)
	}
	for name, set := range map[string]map[string]string{
		"empty":      {"max_size": ""},
		"unknown":    {"max_size": "huge"},
		"upper case": {"max_size": "Small"},
		"spaces":     {"max_size": "small "},
		"bad days":   {"max_size": "small", "retain_days": "0"},
		"extra key":  {"max_size": "small", "block_on": "low"},
	} {
		code, m, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "policy", "action": "set", "set": set})
		if code != http.StatusBadRequest || m["error"] == "" {
			t.Fatalf("%s: %d %s", name, code, raw)
		}
	}
	var list []InstallRequest
	_, _, raw := h.do(t, h.operator, "GET", "/api/installs", nil)
	json.Unmarshal([]byte(raw), &list)
	if len(list) != 3 {
		t.Fatalf("a refused request queued something: %s", raw)
	}
}
