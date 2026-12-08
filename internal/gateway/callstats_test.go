package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// traceTransport sends a key and a fixed traceparent, so the audit row's
// trace ID can be checked.
type traceTransport struct{ key, traceparent string }

func (tt traceTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+tt.key)
	r.Header.Set("traceparent", tt.traceparent)
	return http.DefaultTransport.RoundTrip(r)
}

// Every call through /mcp is tracked with its key, tool, bundle, whether it
// was allowed, its result, duration, scrubbed arguments, error, the HTTP
// status a failing tool's API gave, its trace ID and the install.
func TestEveryMCPCallIsTrackedWithAllItsFields(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	b := fakeBundle()
	b.Tools = append(b.Tools, Tool{Name: "fake.fail", Description: "fails", InputSchema: json.RawMessage(`{"type":"object"}`),
		Handler: func(HandlerContext, json.RawMessage) (json.RawMessage, error) {
			return nil, &UpstreamError{Status: 503, Body: "the upstream is down"}
		}})
	b.Scopes["read"] = append(b.Scopes["read"], "fake.fail")
	if err := g.RegisterBundle(ctx, b); err != nil {
		t.Fatal(err)
	}
	key, _, err := g.CreateKey(ctx, "claude", []string{"fake:read"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: traceTransport{key, "00-" + traceID + "-00f067aa0ba902b7-01"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{"fake.echo", map[string]any{"owner": "yard", "token": "hy_should_not_be_kept_0123456789"}},
		{"fake.fail", map[string]any{}},
		{"fake.upper", map[string]any{}},
	} {
		if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: call.tool, Arguments: call.args}); err != nil {
			t.Fatalf("%s: %v", call.tool, err)
		}
	}
	page, err := g.CallPage(ctx, CallFilter{KeyName: "claude"})
	if err != nil || len(page.Calls) != 3 {
		t.Fatalf("page = %+v, %v", page, err)
	}
	if page.InstallID == "" || page.InstallID != g.InstallID() {
		t.Fatalf("install id %q, gateway's %q", page.InstallID, g.InstallID())
	}
	rows := map[string]Call{}
	for _, c := range page.Calls {
		rows[c.Tool] = c
		if c.KeyName != "claude" || c.Bundle != "fake" || c.TraceID != traceID || c.InstallID != g.InstallID() {
			t.Errorf("%s: key %q, bundle %q, trace %q, install %q", c.Tool, c.KeyName, c.Bundle, c.TraceID, c.InstallID)
		}
	}
	echo := rows["fake.echo"]
	if echo.Result != ResultOK || !echo.Allowed || echo.Status != StatusOK || !strings.Contains(echo.ArgsSummary, `"owner":"yard"`) ||
		strings.Contains(echo.ArgsSummary, "hy_should") || echo.Error != "" {
		t.Errorf("echo row = %+v", echo)
	}
	fail := rows["fake.fail"]
	if fail.Result != ResultError || !fail.Allowed || fail.Status != StatusUpstreamError || fail.UpstreamStatus != 503 || !strings.Contains(fail.Error, "down") {
		t.Errorf("fail row = %+v", fail)
	}
	upper := rows["fake.upper"]
	if upper.Result != ResultDenied || upper.Allowed || upper.Status != StatusRefused || upper.Error == "" {
		t.Errorf("refused row = %+v", upper)
	}
}

// The numbers: per tool and per day, the error rate over the calls that
// reached the tool, and nearest-rank p50 and p95 of their durations.
func TestCallStatsCountsAndPercentiles(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	day1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	day2 := day1.Add(24 * time.Hour)
	// Day 1: gitea.repo_get, ten ok calls of 10..100 ms.
	for i := 1; i <= 10; i++ {
		g.Record(ctx, Call{At: day1.Add(time.Duration(i) * time.Minute), KeyName: "claude", Tool: "gitea.repo_get", Status: StatusOK, DurationMS: int64(10 * i)})
	}
	// Day 2: gitea.repo_get, three ok and one timeout; one refusal; one
	// still running; argocd.app_sync, one upstream error.
	for i, ms := range []int64{5, 7, 9} {
		g.Record(ctx, Call{At: day2.Add(time.Duration(i) * time.Minute), KeyName: "claude", Tool: "gitea.repo_get", Status: StatusOK, DurationMS: ms})
	}
	g.Record(ctx, Call{At: day2.Add(5 * time.Minute), KeyName: "claude", Tool: "gitea.repo_get", Status: StatusUpstreamTimeout, DurationMS: 60000})
	g.Record(ctx, Call{At: day2.Add(6 * time.Minute), KeyName: "claude", Tool: "gitea.repo_get", Status: StatusRefused})
	g.Record(ctx, Call{At: day2.Add(7 * time.Minute), KeyName: "claude", Tool: "gitea.repo_get", Status: StatusStarted})
	g.Record(ctx, Call{At: day2.Add(8 * time.Minute), KeyName: "ci", Tool: "argocd.app_sync", Status: StatusUpstreamError, DurationMS: 40, UpstreamStatus: 500})
	// Outside the range.
	g.Record(ctx, Call{At: day1.Add(-48 * time.Hour), KeyName: "claude", Tool: "gitea.repo_get", Status: StatusOK, DurationMS: 1})

	st, err := g.CallStats(ctx, CallFilter{Since: day1.Add(-time.Hour), Until: day2.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	tot := st.Totals
	if tot.Calls != 17 || tot.OK != 13 || tot.Errors != 2 || tot.Denied != 1 || tot.Running != 1 {
		t.Fatalf("totals = %+v", tot)
	}
	if want := 2.0 / 15.0; tot.ErrorRate != want {
		t.Errorf("error rate %v, want %v", tot.ErrorRate, want)
	}
	if len(st.Tools) != 2 || st.Tools[0].Tool != "argocd.app_sync" || st.Tools[1].Tool != "gitea.repo_get" || st.Tools[1].Bundle != "gitea" {
		t.Fatalf("tools = %+v", st.Tools)
	}
	sync := st.Tools[0]
	if sync.ErrorRate != 1 || sync.P50MS != 40 || sync.P95MS != 40 {
		t.Errorf("argocd.app_sync = %+v", sync)
	}
	// gitea.repo_get durations: 5 7 9 10 20 ... 100 60000 (14 of them).
	get := st.Tools[1]
	if get.Calls != 16 || get.P50MS != 40 || get.P95MS != 60000 {
		t.Errorf("gitea.repo_get = %+v", get)
	}
	if len(st.Days) != 3 {
		t.Fatalf("days = %+v", st.Days)
	}
	d1 := st.Days[0]
	if d1.Day != "2026-12-01" || d1.Tool != "gitea.repo_get" || d1.Calls != 10 || d1.P50MS != 50 || d1.P95MS != 100 || d1.ErrorRate != 0 {
		t.Errorf("day 1 = %+v", d1)
	}
	if d := st.Days[1]; d.Day != "2026-12-02" || d.Tool != "argocd.app_sync" || d.Errors != 1 {
		t.Errorf("day 2, first = %+v", d)
	}
	if d := st.Days[2]; d.Day != "2026-12-02" || d.Tool != "gitea.repo_get" || d.Calls != 6 || d.ErrorRate != 0.25 || d.P50MS != 7 || d.P95MS != 60000 {
		t.Errorf("day 2, gitea = %+v", d)
	}
	if st.RetainDays != DefaultRetainDays || st.InstallID != g.InstallID() {
		t.Errorf("retain %d, install %q", st.RetainDays, st.InstallID)
	}

	// The same filter as the list: one key, one result.
	st, _ = g.CallStats(ctx, CallFilter{KeyName: "ci", Since: day1, Until: day2.Add(time.Hour)})
	if st.Totals.Calls != 1 || len(st.Tools) != 1 {
		t.Errorf("key filter = %+v", st)
	}
	st, _ = g.CallStats(ctx, CallFilter{Result: ResultError, Since: day1, Until: day2.Add(time.Hour)})
	if st.Totals.Calls != 2 || st.Totals.Errors != 2 {
		t.Errorf("result filter = %+v", st.Totals)
	}
	// An empty range has empty lists, not null.
	st, _ = g.CallStats(ctx, CallFilter{Since: day1.Add(-10 * 24 * time.Hour), Until: day1.Add(-9 * 24 * time.Hour)})
	if st.Totals.Calls != 0 || st.Tools == nil || st.Days == nil {
		t.Errorf("empty range = %+v", st)
	}
	if _, err := g.CallStats(ctx, CallFilter{Since: day2, Until: day1}); err == nil {
		t.Error("since after until was accepted")
	}
	if _, err := g.CallStats(ctx, CallFilter{Since: day1.Add(-400 * 24 * time.Hour), Until: day1}); err == nil {
		t.Error("a range over 366 days was accepted")
	}
}

// The HTTP routes: operator and observer keys read them, a client key does
// not, and a bad filter is a 400 with the reason.
func TestCallPageAndStatsAPI(t *testing.T) {
	h := newAPIHarness(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	for i := range 5 {
		h.g.Record(ctx, Call{At: at.Add(time.Duration(i) * time.Second), KeyName: "claude", Tool: "fake.echo", Status: StatusOK, DurationMS: int64(i)})
	}
	h.g.Record(ctx, Call{At: at, KeyName: "claude", Tool: "fake.upper", Status: StatusRefused})

	var all []float64
	path := "/api/calls/page?" + url.Values{"tool": {"fake.echo"}, "limit": {"2"}, "since": {at.Format(time.RFC3339)}}.Encode()
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("the pages never end")
		}
		code, m, raw := h.do(t, h.operator, "GET", path, nil)
		if code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, code, raw)
		}
		if m["install_id"] != h.g.InstallID() {
			t.Fatalf("install id in %s", raw)
		}
		for _, c := range m["calls"].([]any) {
			all = append(all, c.(map[string]any)["duration_ms"].(float64))
		}
		next, _ := m["next"].(string)
		if next == "" {
			break
		}
		path = "/api/calls/page?" + url.Values{"tool": {"fake.echo"}, "limit": {"2"}, "since": {at.Format(time.RFC3339)}, "before": {next}}.Encode()
	}
	if len(all) != 5 || all[0] != 4 || all[4] != 0 {
		t.Fatalf("paged durations %v", all)
	}

	code, m, raw := h.do(t, h.operator, "GET", "/api/calls/stats?bundle=fake&since="+url.QueryEscape(at.Add(-time.Minute).Format(time.RFC3339)), nil)
	if code != http.StatusOK {
		t.Fatalf("stats: %d %s", code, raw)
	}
	totals := m["totals"].(map[string]any)
	if totals["calls"] != 6.0 || totals["denied"] != 1.0 || totals["p95_ms"] != 4.0 || m["retain_days"] != 90.0 {
		t.Fatalf("stats = %s", raw)
	}

	observer, _, err := h.g.CreateKey(ctx, "console-overview", []string{ObserverGrant})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/api/calls/page", "/api/calls/stats"} {
		if code, _, raw := h.do(t, observer, "GET", p, nil); code != http.StatusOK {
			t.Errorf("observer %s: %d %s", p, code, raw)
		}
		if code, _, _ := h.do(t, h.reader, "GET", p, nil); code != http.StatusForbidden {
			t.Errorf("client key %s: %d, want 403", p, code)
		}
	}

	for _, bad := range []string{
		"/api/calls/page?result=fine",
		"/api/calls/page?limit=0",
		"/api/calls/page?limit=1001",
		"/api/calls/page?since=yesterday",
		"/api/calls/page?before=not-a-cursor",
		"/api/calls/stats?until=2026-01-01",
		"/api/calls/stats?since=2026-02-01T00:00:00Z&until=2026-01-01T00:00:00Z",
	} {
		code, m, raw := h.do(t, h.operator, "GET", bad, nil)
		if code != http.StatusBadRequest || m["error"] == "" {
			t.Errorf("%s: %d %s, want 400 with a reason", bad, code, raw)
		}
	}
}

// Retention: the gateway keeps AuditRetainDays (default 90) of audit log,
// says so in the numbers, and Prune(0) deletes what is older.
func TestAuditRetentionIsConfigurableAndPrunes(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g, err := New(s, Options{AuditRetainDays: 30})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now()
	g.Record(ctx, Call{At: now.Add(-40 * 24 * time.Hour), KeyName: "k", Tool: "fake.echo", Status: StatusOK})
	g.Record(ctx, Call{At: now.Add(-10 * 24 * time.Hour), KeyName: "k", Tool: "fake.echo", Status: StatusOK})
	if g.RetainDays() != 30 {
		t.Fatalf("retain days %d", g.RetainDays())
	}
	n, err := g.Prune(ctx, 0)
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, %v; want 1", n, err)
	}
	st, err := g.CallStats(ctx, CallFilter{Since: now.Add(-60 * 24 * time.Hour)})
	if err != nil || st.Totals.Calls != 1 || st.RetainDays != 30 {
		t.Fatalf("stats after prune = %+v, %v", st, err)
	}
	if newTestGateway(t).RetainDays() != DefaultRetainDays {
		t.Fatal("the default retention is not 90 days")
	}
}
