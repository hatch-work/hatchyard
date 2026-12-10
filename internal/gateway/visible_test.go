package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// visibleHarness keeps 90 days of rows and shows 7, at 2026-12-20 12:00
// UTC, with rows of the reader key 20 days back, just over and just under
// 7 days back, and yesterday.
func visibleHarness(t *testing.T) (apiHarness, *testClock) {
	t.Helper()
	h := newAPIHarness(t)
	clock := &testClock{now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	h.g.opts.Now = clock.Now
	h.g.opts.AuditRetainDays, h.g.opts.AuditVisibleDays = 90, 7
	ctx := context.Background()
	for _, at := range []time.Time{
		time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC), // 7 days and an hour back
		time.Date(2026, 12, 13, 13, 0, 0, 0, time.UTC), // an hour under 7 days back
		time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC),
	} {
		if err := h.g.Record(ctx, Call{At: at, KeyName: "reader", Tool: "fake.echo", Status: StatusOK, DurationMS: 5}); err != nil {
			t.Fatal(err)
		}
	}
	return h, clock
}

func getJSON(t *testing.T, h apiHarness, path string, out any) {
	t.Helper()
	code, _, raw := h.do(t, h.operator, "GET", path, nil)
	if code != http.StatusOK {
		t.Fatalf("%s: %d %s", path, code, raw)
	}
	if err := json.Unmarshal([]byte(raw), out); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// Every read of call rows stops at visible_days, whatever it asks for,
// and a request for older rows only gets none, without an error.
func TestVisibleDaysLimitCallLists(t *testing.T) {
	h, _ := visibleHarness(t)
	old := url.QueryEscape("2026-11-01T00:00:00Z")
	before := url.QueryEscape("2026-12-10T00:00:00Z")

	var list []Call
	getJSON(t, h, "/api/calls?client=reader", &list)
	if len(list) != 2 || !list[1].At.Equal(time.Date(2026, 12, 13, 13, 0, 0, 0, time.UTC)) {
		t.Fatalf("/api/calls: %+v", list)
	}
	getJSON(t, h, "/api/calls?client=reader&since="+old, &list)
	if len(list) != 2 {
		t.Fatalf("/api/calls since 11-01: %d rows", len(list))
	}

	var page CallPage
	getJSON(t, h, "/api/calls/page?key=reader&since="+old, &page)
	if len(page.Calls) != 2 {
		t.Fatalf("/api/calls/page: %+v", page.Calls)
	}
	var none CallPage
	getJSON(t, h, "/api/calls/page?key=reader&since="+old+"&until="+before, &none)
	if len(none.Calls) != 0 || none.Next != "" {
		t.Fatalf("older only: %+v", none)
	}
	// Paging stops there too.
	page = CallPage{}
	getJSON(t, h, "/api/calls/page?key=reader&limit=1", &page)
	if len(page.Calls) != 1 || page.Next == "" {
		t.Fatalf("first page %+v", page)
	}
	// The second page is the last: the older rows are not shown.
	var page2 CallPage
	getJSON(t, h, "/api/calls/page?key=reader&limit=1&before="+page.Next, &page2)
	if len(page2.Calls) != 1 || page2.Next != "" {
		t.Fatalf("second page %+v", page2)
	}
	// In process, as the CLI's status and logs read them.
	rows, err := h.g.Calls(context.Background(), CallFilter{KeyName: "reader"})
	if err != nil || len(rows) != 2 {
		t.Fatalf("Calls: %d, %v", len(rows), err)
	}
}

// Every form of /api/calls/stats stops at visible_days: a range, the
// daily counts (from rows and from the roll-up) and the numbers per key.
func TestVisibleDaysLimitCallStats(t *testing.T) {
	h, _ := visibleHarness(t)
	old := url.QueryEscape("2026-11-01T00:00:00Z")
	before := url.QueryEscape("2026-12-10T00:00:00Z")

	var st CallStats
	getJSON(t, h, "/api/calls/stats?key=reader&since="+old, &st)
	if st.Totals.Calls != 2 || st.RetainDays != 7 || !st.Since.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("range: %+v", st)
	}
	getJSON(t, h, "/api/calls/stats?key=reader&since="+old+"&until="+before, &st)
	if st.Totals.Calls != 0 || len(st.Days) != 0 {
		t.Fatalf("older only: %+v", st)
	}
	getJSON(t, h, "/api/calls/stats?key=reader&since="+old+"&group=key", &st)
	if st.Totals.Calls != 2 || len(st.Keys) != 1 || st.Keys[0].Calls != 2 || len(st.KeyDays) != 2 {
		t.Fatalf("by key: %+v", st)
	}
	daily := func(when string) {
		t.Helper()
		for _, q := range []string{"days=30", "days=8", "days=30&group=key&exclude=internal"} {
			getJSON(t, h, "/api/calls/stats?key=reader&"+q, &st)
			var days []string
			for _, d := range st.Days {
				days = append(days, d.Day)
			}
			if st.Totals.Calls != 2 || strings.Join(days, ",") != "2026-12-13,2026-12-19" || st.RetainDays != 7 || !st.Daily {
				t.Fatalf("%s, %s: %+v", when, q, st)
			}
		}
	}
	daily("from the rows")
	if err := h.g.RollUpCalls(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rolled, _ := h.g.store.CallDaysRolled("2026-11-30"); !rolled["2026-11-30"] || !rolled["2026-12-13"] {
		t.Fatalf("not rolled up: %v", rolled)
	}
	daily("from the roll-up")
	getJSON(t, h, "/api/calls/stats?key=reader&days=1", &st)
	if st.Totals.Calls != 0 {
		t.Fatalf("today: %+v", st)
	}
}

// With visible_days not set, everything kept is shown, as before.
func TestVisibleDaysDefaultIsRetain(t *testing.T) {
	h, _ := visibleHarness(t)
	h.g.opts.AuditVisibleDays = 0
	var list []Call
	getJSON(t, h, "/api/calls?client=reader", &list)
	if len(list) != 4 || h.g.VisibleDays() != 90 {
		t.Fatalf("%d rows, %d days", len(list), h.g.VisibleDays())
	}
}

// GET /api/install says the days kept and shown next to max_size.
func TestInstallInfoDays(t *testing.T) {
	h, _ := visibleHarness(t)
	var info InstallInfo
	getJSON(t, h, "/api/install", &info)
	if info.ID != h.g.InstallID() || info.RetainDays != 90 || info.VisibleDays != 7 || info.MaxSize != "large" {
		t.Fatalf("%+v", info)
	}
	h.g.opts.AuditVisibleDays = 0
	getJSON(t, h, "/api/install", &info)
	if info.VisibleDays != 90 {
		t.Fatalf("not set: %+v", info)
	}
}

// New refuses more days shown than kept.
func TestNewRefusesVisibleOverRetain(t *testing.T) {
	if _, err := New(nil, Options{AuditRetainDays: 7, AuditVisibleDays: 8}); err == nil || !strings.Contains(err.Error(), "from 1 to 7") {
		t.Fatalf("%v", err)
	}
	if _, err := New(nil, Options{AuditVisibleDays: 91}); err == nil {
		t.Fatal("91 of the default 90 days was taken")
	}
}

// A policy request may set visible_days alone or with the other keys; it
// must not be more than the days kept once the request is done.
func TestQueuePolicyRequestVisibleDays(t *testing.T) {
	h, _ := queueHarness(t)
	h.g.opts.AuditRetainDays = 30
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
		{"visible_days": "7"},
		{"visible_days": "30"},
		{"retain_days": "90", "visible_days": "7", "max_size": "small"},
		{"retain_days": "7", "visible_days": "7"},
		{"retain_days": "60"},
	} {
		code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "policy", "action": "set", "set": set})
		if code != http.StatusCreated {
			t.Fatalf("%v: %d %s", set, code, raw)
		}
		finish()
	}
	rows := installRows(t, h)
	found := false
	for _, r := range rows {
		found = found || strings.Contains(r.ArgsSummary, `"retain_days":"90","visible_days":"7","max_size":"small"`)
	}
	if !found {
		t.Fatalf("audit rows %+v", rows)
	}
	for name, set := range map[string]map[string]string{
		"over the days kept":       {"visible_days": "31"},
		"over the new days kept":   {"retain_days": "10", "visible_days": "11"},
		"zero":                     {"visible_days": "0"},
		"words":                    {"visible_days": "seven"},
		"leading zero":             {"visible_days": "07"},
		"over the most":            {"visible_days": "3651", "retain_days": "3650"},
		"other key with it":        {"visible_days": "7", "notify": "x"},
		"visible set, retain less": {"retain_days": "5", "visible_days": "6"},
	} {
		code, m, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "policy", "action": "set", "set": set})
		if code != http.StatusBadRequest || m["error"] == "" {
			t.Fatalf("%s: %d %s", name, code, raw)
		}
		if strings.Contains(name, "days kept") && !strings.Contains(m["error"].(string), "cannot be shown longer than they are kept") {
			t.Fatalf("%s: %v", name, m["error"])
		}
	}
	// With visible_days set to 20, lowering retain_days under it alone is
	// refused; with visible_days not set it follows.
	h.g.opts.AuditVisibleDays = 20
	code, m, _ := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "policy", "action": "set", "set": map[string]string{"retain_days": "10"}})
	if code != http.StatusBadRequest || !strings.Contains(m["error"].(string), "visible_days (20)") {
		t.Fatalf("lowering under visible: %d %v", code, m)
	}
	h.g.opts.AuditVisibleDays = 0
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "policy", "action": "set", "set": map[string]string{"retain_days": "10"}}); code != http.StatusCreated {
		t.Fatalf("lowering with visible not set: %d %s", code, raw)
	}
}
