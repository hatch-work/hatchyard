package gateway

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// internalKeysGateway has one key of each kind, a revoked member key and
// a call from each, plus a call refused before it had a key.
func internalKeysGateway(t *testing.T, g *Gateway, at time.Time) {
	t.Helper()
	ctx := context.Background()
	for _, k := range []struct {
		name   string
		grants []string
	}{
		{"claude", []string{"fake:read"}},
		{"cursor", []string{"fake:write"}},
		{"old-laptop", []string{"fake:read"}},
		{"console-overview-1a2b", []string{ObserverGrant, "fake:read"}},
		{"ci-token", []string{"fake:write"}},
	} {
		if _, _, err := g.CreateKey(ctx, k.name, k.grants); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.store.InsertKey("operator", HashKey("op-plain"), []string{OperatorGrant}); err != nil {
		t.Fatal(err)
	}
	if err := g.BootstrapAgentKey(ctx, HashKey("agent-plain")); err != nil {
		t.Fatal(err)
	}
	if err := g.RevokeKey(ctx, "old-laptop"); err != nil {
		t.Fatal(err)
	}
	// ci-token is the key made for the installed bundle "ci": its value is
	// kept as that bundle's secret "token".
	if err := g.store.PutSecret("ci", "token", []byte("sealed")); err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{"claude": 3, "cursor": 2, "old-laptop": 1, "console-overview-1a2b": 5, "ci-token": 4, "operator": 6, AgentKeyName: 7, "": 1}
	for name, n := range calls {
		for i := range n {
			st := StatusOK
			if name == "" {
				st = StatusUnauthenticated
			}
			if err := g.Record(ctx, Call{At: at.Add(time.Duration(i) * time.Minute), KeyName: name, Tool: "fake.echo", Status: st, DurationMS: 10}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// Leaving out internal keys counts only members' keys, revoked ones
// included; grouping by key names each key's kind.
func TestCallStatsLeaveOutInternalKeys(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	if err := g.RegisterBundle(ctx, fakeBundle()); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Add(-2 * time.Hour)
	internalKeysGateway(t, g, at)

	kinds, err := g.KeyKinds(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"claude": KeyKindMember, "cursor": KeyKindMember, "old-laptop": KeyKindMember,
		"console-overview-1a2b": KeyKindObserver, "ci-token": KeyKindTool, "operator": KeyKindOperator, AgentKeyName: KeyKindAgent}
	for name, kind := range want {
		if kinds[name] != kind {
			t.Errorf("%s is %q, want %q", name, kinds[name], kind)
		}
	}

	all, err := g.CallStats(ctx, CallFilter{})
	if err != nil || all.Totals.Calls != 29 || all.Keys != nil {
		t.Fatalf("everything: %d calls, keys %v, %v", all.Totals.Calls, all.Keys, err)
	}
	members, err := g.CallStats(ctx, CallFilter{ExcludeInternal: true, GroupByKey: true})
	if err != nil || members.Totals.Calls != 6 {
		t.Fatalf("members only: %+v, %v", members.Totals, err)
	}
	var got []string
	for _, k := range members.Keys {
		got = append(got, k.Key+":"+k.Kind)
	}
	if strings.Join(got, ",") != "claude:member,cursor:member,old-laptop:member" {
		t.Fatalf("keys %v", got)
	}
	if len(members.KeyDays) == 0 || members.KeyDays[0].Key != "claude" || members.KeyDays[0].Day != at.Format(time.DateOnly) {
		t.Fatalf("key days %+v", members.KeyDays)
	}

	// Grouped without leaving anything out: every key, with its kind; the
	// refused call has no key and no kind.
	grouped, _ := g.CallStats(ctx, CallFilter{GroupByKey: true})
	byKey := map[string]KeyCounts{}
	for _, k := range grouped.Keys {
		byKey[k.Key] = k
	}
	if len(grouped.Keys) != 8 || byKey["ci-token"].Kind != KeyKindTool || byKey["ci-token"].Calls != 4 || byKey[""].Kind != KeyKindUnknown || byKey[AgentKeyName].Kind != KeyKindAgent {
		t.Fatalf("grouped %+v", grouped.Keys)
	}

	// A list of keys, narrowed to members; and an empty list matches none.
	some, _ := g.CallStats(ctx, CallFilter{Keys: []string{"claude", "operator"}, ExcludeInternal: true})
	if some.Totals.Calls != 3 {
		t.Fatalf("claude and operator, members only: %d", some.Totals.Calls)
	}
	both, _ := g.CallStats(ctx, CallFilter{Keys: []string{"claude", "operator"}})
	if both.Totals.Calls != 9 {
		t.Fatalf("claude and operator: %d", both.Totals.Calls)
	}
	none, _ := g.CallStats(ctx, CallFilter{Keys: []string{}})
	if none.Totals.Calls != 0 {
		t.Fatalf("no keys: %d", none.Totals.Calls)
	}

	// The list of calls leaves them out the same way.
	page, err := g.CallPage(ctx, CallFilter{ExcludeInternal: true})
	if err != nil || len(page.Calls) != 6 {
		t.Fatalf("page: %d, %v", len(page.Calls), err)
	}
	for _, c := range page.Calls {
		if kinds[c.KeyName] != KeyKindMember {
			t.Fatalf("an internal call in the page: %+v", c)
		}
	}
	if _, err := g.CallPage(ctx, CallFilter{GroupByKey: true}); err == nil {
		t.Fatal("the list took group")
	}
}

// The query parameters: keys, exclude=internal, group=key and days; bad
// values are a 400 with the reason, and the rights are unchanged.
func TestCallStatsKeyOptionsThroughTheAPI(t *testing.T) {
	h := newAPIHarness(t)
	internalKeysGateway(t, h.g, time.Now().UTC().Add(-time.Hour))
	code, m, raw := h.do(t, h.operator, "GET", "/api/calls/stats?exclude=internal&group=key", nil)
	if code != http.StatusOK {
		t.Fatalf("stats: %d %s", code, raw)
	}
	if m["totals"].(map[string]any)["calls"] != 6.0 || !strings.Contains(raw, `"keys":[{"key":"claude","kind":"member"`) || !strings.Contains(raw, `"key_days":[{"day":`) {
		t.Fatalf("stats = %s", raw)
	}
	if _, m, _ := h.do(t, h.operator, "GET", "/api/calls/stats?keys=claude,cursor", nil); m["totals"].(map[string]any)["calls"] != 5.0 {
		t.Fatalf("keys=claude,cursor: %v", m["totals"])
	}
	if _, m, raw := h.do(t, h.operator, "GET", "/api/calls/stats?days=14&exclude=internal", nil); m["daily"] != true || m["totals"].(map[string]any)["calls"] != 6.0 {
		t.Fatalf("days=14: %s", raw)
	}
	if _, m, _ := h.do(t, h.operator, "GET", "/api/calls/page?exclude=internal", nil); len(m["calls"].([]any)) != 6 {
		t.Fatalf("page, members only: %d", len(m["calls"].([]any)))
	}
	// Without the new parameters, the answer has no keys and no daily.
	if _, _, raw := h.do(t, h.operator, "GET", "/api/calls/stats", nil); strings.Contains(raw, `"keys"`) || strings.Contains(raw, `"daily"`) {
		t.Fatalf("plain stats: %s", raw)
	}
	for _, bad := range []string{
		"/api/calls/stats?exclude=members",
		"/api/calls/stats?group=tool",
		"/api/calls/stats?days=0",
		"/api/calls/stats?days=31",
		"/api/calls/stats?days=week",
		"/api/calls/stats?days=7&since=2026-12-01T00:00:00Z",
		"/api/calls/stats?days=7&result=ok",
		"/api/calls/page?days=7",
		"/api/calls/page?group=key",
	} {
		code, m, raw := h.do(t, h.operator, "GET", bad, nil)
		if code != http.StatusBadRequest || m["error"] == "" {
			t.Errorf("%s: %d %s, want 400 with a reason", bad, code, raw)
		}
	}
	observer, _, _ := h.g.CreateKey(context.Background(), "console-overview-2", []string{ObserverGrant})
	for _, p := range []string{"/api/calls/stats?exclude=internal&group=key&days=30", "/api/calls/page?exclude=internal"} {
		if code, _, raw := h.do(t, observer, "GET", p, nil); code != http.StatusOK {
			t.Errorf("observer %s: %d %s", p, code, raw)
		}
		if code, _, _ := h.do(t, h.reader, "GET", p, nil); code != http.StatusForbidden {
			t.Errorf("client key %s: %d, want 403", p, code)
		}
	}
}

// rollupGateway is a gateway on a test clock keeping retain days of rows.
func rollupGateway(t *testing.T, retain int, clock *testClock) *Gateway {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g, err := New(s, Options{AuditRetainDays: retain, Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.RegisterBundle(context.Background(), fakeBundle()); err != nil {
		t.Fatal(err)
	}
	return g
}

// The daily roll-up: Prune counts finished days into it before it deletes
// rows, the rows are still kept only as long as before, days=1..30 reads
// it, and days older than 30 leave it.
func TestCallDaysRollUpAndPrune(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	g := rollupGateway(t, 7, clock)
	ctx := context.Background()
	if _, _, err := g.CreateKey(ctx, "claude", []string{"fake:read"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.CreateKey(ctx, "console-overview-9", []string{ObserverGrant}); err != nil {
		t.Fatal(err)
	}
	day := func(back int) time.Time { return time.Date(2026, 12, 20-back, 9, 0, 0, 0, time.UTC) }
	rec := func(at time.Time, key, tool string, st Status) {
		if err := g.Record(ctx, Call{At: at, KeyName: key, Tool: tool, Status: st, DurationMS: 25}); err != nil {
			t.Fatal(err)
		}
	}
	rec(day(35), "claude", "gitea.repo_get", StatusOK) // before the 30 days
	for _, st := range []Status{StatusOK, StatusOK, StatusUpstreamError, StatusRefused, StatusStarted} {
		rec(day(20), "claude", "gitea.repo_get", st)
	}
	rec(day(20), "console-overview-9", "gitea.repo_get", StatusOK)
	rec(day(10), "claude", "argocd.app_sync", StatusHandlerError)
	rec(day(1), "claude", "gitea.repo_get", StatusOK)
	rec(day(0), "claude", "gitea.repo_get", StatusOK)

	n, err := g.Prune(ctx, 0)
	if err != nil || n != 8 {
		t.Fatalf("pruned %d, %v; want the 8 rows older than 7 days", n, err)
	}
	// The rows themselves: 7 days, as before.
	rows, _ := g.Calls(ctx, CallFilter{})
	if len(rows) != 2 {
		t.Fatalf("%d rows kept, want 2", len(rows))
	}
	if g.RetainDays() != 7 {
		t.Fatalf("retain days %d", g.RetainDays())
	}
	// Reads stop at the days shown, here the 7 kept: the older days are
	// in the roll-up but not shown.
	if st, err := g.CallStats(ctx, CallFilter{Days: 30}); err != nil || st.Totals.Calls != 2 || st.RetainDays != 7 {
		t.Fatalf("7 days shown: %+v, %v", st, err)
	}
	// With 30 days kept and shown, the roll-up answers for the days whose
	// rows are gone.
	g.opts.AuditRetainDays = 30

	st, err := g.CallStats(ctx, CallFilter{Days: 30})
	if err != nil {
		t.Fatal(err)
	}
	if !st.Daily || !st.Since.Equal(time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)) || !st.Until.Equal(now) || st.RetainDays != 30 {
		t.Fatalf("daily %v, since %v, until %v, retain %d", st.Daily, st.Since, st.Until, st.RetainDays)
	}
	tot := st.Totals
	if tot.Calls != 9 || tot.OK != 5 || tot.Errors != 2 || tot.Denied != 1 || tot.Running != 1 || tot.P50MS != 0 || tot.P95MS != 0 {
		t.Fatalf("totals over 30 days %+v", tot)
	}
	var days []string
	for _, d := range st.Days {
		days = append(days, d.Day+" "+d.Tool)
	}
	if strings.Join(days, ",") != "2026-11-30 gitea.repo_get,2026-12-10 argocd.app_sync,2026-12-19 gitea.repo_get,2026-12-20 gitea.repo_get" {
		t.Fatalf("days %v", days)
	}
	if d := st.Days[0]; d.Calls != 6 || d.Errors != 1 || d.Bundle != "gitea" || d.ErrorRate != 0.25 {
		t.Fatalf("2026-11-30: %+v", d)
	}
	// Members only, grouped, from the roll-up.
	mem, err := g.CallStats(ctx, CallFilter{Days: 30, ExcludeInternal: true, GroupByKey: true})
	if err != nil || mem.Totals.Calls != 8 || len(mem.Keys) != 1 || mem.Keys[0].Key != "claude" || mem.Keys[0].Kind != KeyKindMember {
		t.Fatalf("members only: %+v %+v, %v", mem.Totals, mem.Keys, err)
	}
	if len(mem.KeyDays) != 4 || mem.KeyDays[0].Day != "2026-11-30" || mem.KeyDays[0].Calls != 5 {
		t.Fatalf("key days %+v", mem.KeyDays)
	}
	// Fewer days, and the tool filter.
	if st, _ := g.CallStats(ctx, CallFilter{Days: 2}); st.Totals.Calls != 2 || len(st.Days) != 2 {
		t.Fatalf("2 days: %+v", st.Days)
	}
	if st, _ := g.CallStats(ctx, CallFilter{Days: 30, Tool: "argocd.app_sync"}); st.Totals.Calls != 1 || st.Totals.Errors != 1 {
		t.Fatalf("one tool: %+v", st.Totals)
	}

	// Running again changes nothing: a day is rolled up once.
	if n, err := g.Prune(ctx, 0); err != nil || n != 0 {
		t.Fatalf("second prune %d, %v", n, err)
	}
	if st, _ := g.CallStats(ctx, CallFilter{Days: 30}); st.Totals.Calls != 9 {
		t.Fatalf("after a second prune: %d", st.Totals.Calls)
	}

	// 15 days on, the days older than 30 leave the roll-up.
	clock.add(15 * 24 * time.Hour)
	if _, err := g.Prune(ctx, 0); err != nil {
		t.Fatal(err)
	}
	st, _ = g.CallStats(ctx, CallFilter{Days: 30})
	days = days[:0]
	for _, d := range st.Days {
		days = append(days, d.Day)
	}
	if strings.Join(days, ",") != "2026-12-10,2026-12-19,2026-12-20" {
		t.Fatalf("days after 15 more: %v", days)
	}
	rolled, err := g.store.CallDaysRolled("2000-01-01")
	if err != nil || rolled["2026-11-30"] || !rolled["2026-12-10"] || len(rolled) != 29 {
		t.Fatalf("%d days rolled up (2026-11-30 %v), %v", len(rolled), rolled["2026-11-30"], err)
	}
}

// A day is rolled up 15 minutes after it ends; until then its rows stay,
// even past a short retention, so the daily counts never miss them.
func TestCallDaysKeepRowsUntilRolledUp(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 12, 20, 0, 5, 0, 0, time.UTC)}
	// Rows are kept 1 day; 30 days are shown, so the counts can be read.
	g := rollupGateway(t, 30, clock)
	ctx := context.Background()
	g.Record(ctx, Call{At: time.Date(2026, 12, 19, 0, 1, 0, 0, time.UTC), KeyName: "claude", Tool: "fake.echo", Status: StatusOK})
	if n, err := g.Prune(ctx, 1); err != nil || n != 0 {
		t.Fatalf("pruned %d, %v, before the day was rolled up", n, err)
	}
	if rolled, _ := g.store.CallDaysRolled("2026-12-19"); rolled["2026-12-19"] {
		t.Fatal("yesterday was rolled up within its grace")
	}
	// Read before it is rolled up, it comes from the rows.
	if st, _ := g.CallStats(ctx, CallFilter{Days: 2}); st.Totals.Calls != 1 {
		t.Fatalf("from the rows: %d", st.Totals.Calls)
	}
	clock.add(15 * time.Minute)
	if n, err := g.Prune(ctx, 1); err != nil || n != 1 {
		t.Fatalf("pruned %d, %v, after the roll-up", n, err)
	}
	if st, _ := g.CallStats(ctx, CallFilter{Days: 2}); st.Totals.Calls != 1 || st.Days[0].Day != "2026-12-19" {
		t.Fatalf("from the roll-up: %+v", st.Days)
	}
}
