package gateway

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/obs"
)

// Only an operator key reads the recent log lines: not a client key, an
// observer key (the console's overview) or the agent key.
func TestRecentLogsIsForOperatorsOnly(t *testing.T) {
	captureLogs(t)
	h := newAppsHarness(t)
	observer, _, err := h.g.CreateKey(context.Background(), "console-overview", []string{ObserverGrant})
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]string{"client": h.reader, "observer": observer, "agent": h.agent} {
		if code, _, raw := h.do(t, key, "GET", "/api/logs/recent", nil); code != http.StatusForbidden {
			t.Errorf("%s key: %d %s", name, code, raw)
		}
	}
	if code, _, _ := h.do(t, "", "GET", "/api/logs/recent", nil); code != http.StatusUnauthorized {
		t.Errorf("no key: %d", code)
	}
	if code, _, raw := h.do(t, h.operator, "GET", "/api/logs/recent", nil); code != http.StatusOK || !strings.HasPrefix(strings.TrimSpace(raw), "[") {
		t.Errorf("operator: %d %s", code, raw)
	}
	for _, q := range []string{"level=info", "level=ERROR", "limit=0", "limit=501", "limit=ten"} {
		if code, _, raw := h.do(t, h.operator, "GET", "/api/logs/recent?"+q, nil); code != http.StatusBadRequest {
			t.Errorf("?%s: %d %s", q, code, raw)
		}
	}
}

// The answer: newest first, errors only unless level=warn, at most limit,
// the known fields lifted out of attrs, and secrets, email and IP
// addresses hidden.
func TestRecentLogsShape(t *testing.T) {
	captureLogs(t)
	h := newAPIHarness(t)
	ctx := obs.WithRequestID(context.Background(), goodRequestID)
	slog.WarnContext(ctx, "a warning", "app", "app-1", "kind", "sleep")
	slog.ErrorContext(ctx, "a deploy failed for ops@example.com at 203.0.113.9",
		"app", "0123456789abcdef0123456789abcdef", "recipe", "uptime-kuma@2.0.2", "kind", "deploy",
		"err", "connection refused by 203.0.113.9", "password", "hunter2-hunter2", "step", "apply")

	get := func(q string) []LogEntry {
		t.Helper()
		code, _, raw := h.do(t, h.operator, "GET", "/api/logs/recent"+q, nil)
		if code != http.StatusOK {
			t.Fatalf("%s: %d %s", q, code, raw)
		}
		for _, leak := range []string{"hunter2", "203.0.113.9", "ops@example.com"} {
			if strings.Contains(raw, leak) {
				t.Fatalf("%s holds %q: %s", q, leak, raw)
			}
		}
		var out []LogEntry
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	errs := get("")
	if len(errs) != 1 {
		t.Fatalf("default level: %+v", errs)
	}
	e := errs[0]
	if e.Level != "error" || !strings.HasPrefix(e.Msg, "a deploy failed for") || e.RequestID != goodRequestID ||
		e.App != "0123456789abcdef0123456789abcdef" || e.Recipe != "uptime-kuma@2.0.2" || e.Kind != "deploy" ||
		!strings.HasPrefix(e.Err, "connection refused by") || e.Time.IsZero() {
		t.Fatalf("entry %+v", e)
	}
	if e.Attrs["step"] != "apply" || e.Attrs["password"] != "[hidden]" {
		t.Fatalf("attrs %v", e.Attrs)
	}
	for _, k := range []string{"app", "recipe", "kind", "err", "request_id"} {
		if _, ok := e.Attrs[k]; ok {
			t.Fatalf("attrs repeat %s: %v", k, e.Attrs)
		}
	}
	all := get("?level=warn")
	if len(all) != 2 || all[0].Level != "error" || all[1].Level != "warn" || all[1].Msg != "a warning" || all[1].Kind != "sleep" {
		t.Fatalf("level=warn: %+v", all)
	}
	if one := get("?level=warn&limit=1"); len(one) != 1 || one[0].Level != "error" {
		t.Fatalf("limit=1: %+v", one)
	}
}
