package console

// The console's use of what a v0.3.8 gateway adds: call numbers from the
// daily roll-up, by key and without internal keys; a 7 day traffic
// window; and log downloads of up to 10000 lines. Each falls back to what
// an older gateway answers.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// v038Fixture is mcpFixture on a v0.3.8 gateway, with a call of ci's ten
// days ago (past the 7 days the plan keeps rows, within the roll-up's 30)
// and one of a building block's own key, which counts as internal.
func v038Fixture(t *testing.T) *appTeam {
	f := mcpFixture(t)
	now := f.e.clock.Now()
	f.g.v038, f.g.now = true, f.e.clock.Now
	f.g.internalKeys = map[string]bool{"crm-tool": true}
	f.g.keys = append(f.g.keys, gateway.Key{Name: "crm-tool", LastUsedAt: now.Add(-30 * time.Second)})
	f.g.calls = append([]gateway.Call{{ID: 4, At: now.Add(-30 * time.Second), KeyName: "crm-tool", Tool: "crm.sync_all", Status: "ok"}}, f.g.calls...)
	f.g.calls = append(f.g.calls, gateway.Call{ID: 0, At: now.AddDate(0, 0, -10), KeyName: "ci", Tool: "crm.find_people", Status: "ok"})
	return f
}

// One read of the numbers: 14 days from the roll-up, members' keys only,
// by key. The title says 14 days though the plan keeps rows for 7.
func TestOverviewMCPCallsFromDailyNumbers(t *testing.T) {
	f := v038Fixture(t)
	body := f.admin.do("GET", "/installs/"+f.adminIn, nil).Body.String()
	assertCustomerPage(t, "overview", body, "MCP tool calls · last 14 days", "3 calls · 2 API keys · peak 2 on",
		"Shown for 7 days on this plan.")
	if m := pointsRe.FindStringSubmatch(body); m == nil || len(strings.Fields(m[1])) != 14 {
		t.Errorf("the 14-day chart: %v", m)
	}
	if n := statsReads(f.g); n != 1 {
		t.Fatalf("%d reads of the numbers, want 1", n)
	}
	f.g.mu.Lock()
	q := f.g.statsQs[0]
	f.g.mu.Unlock()
	if q.Get("days") != "14" || q.Get("exclude") != "internal" || q.Get("group") != "key" || q.Get("since") != "" || q.Get("key") != "" {
		t.Errorf("the numbers were asked with %v", q)
	}
}

// The per-key numbers come from the same one read.
func TestMCPUsagePerKeyFromOneRead(t *testing.T) {
	f := v038Fixture(t)
	c := f.e.srv.gatewayClient(f.g.URL(), gwKeyA)
	u, err := f.e.srv.mcpUsageOf(context.Background(), c, f.g.keys, f.e.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if u.PerKey["anas-laptop"] != 1 || u.PerKey["ci"] != 2 || u.PerKey["crm-tool"] != 0 || u.Keys != 2 || u.Total != 3 || len(u.Days) != callDays || u.RetainDays != 7 {
		t.Errorf("usage %+v", u)
	}
	if n := statsReads(f.g); n != 1 {
		t.Errorf("%d reads, want 1", n)
	}
}

// An older gateway ignores days and group: the chart falls back to one
// read per key over what the plan keeps.
func TestMCPUsageOlderGatewayFallsBack(t *testing.T) {
	f := mcpFixture(t)
	c := f.e.srv.gatewayClient(f.g.URL(), gwKeyA)
	u, err := f.e.srv.mcpUsageOf(context.Background(), c, f.g.keys, f.e.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if u.PerKey["anas-laptop"] != 1 || u.PerKey["ci"] != 1 || len(u.Days) != 7 || u.Total != 2 {
		t.Errorf("usage %+v", u)
	}
	f.g.mu.Lock()
	defer f.g.mu.Unlock()
	var perKey int
	for _, q := range f.g.statsQs {
		if q.Get("key") != "" {
			perKey++
		}
	}
	if perKey != 2 {
		t.Errorf("%d reads by key, want 2: %v", perKey, f.g.statsQs)
	}
}

// Recent tool calls and the app page's tool calls ask for members' calls
// only, so a building block's own key is not listed.
func TestRecentToolCallsLeaveOutInternalKeys(t *testing.T) {
	f := v038Fixture(t)
	f.g.bundles = append(f.g.bundles, gateway.Bundle{Name: "crm", Revision: 1})
	body := f.admin.do("GET", "/installs/"+f.adminIn, nil).Body.String()
	calls := between(body, `id="h-calls"`, `</table>`)
	if strings.Contains(calls, "crm.sync_all") || !strings.Contains(calls, "crm.add_contact") {
		t.Errorf("Recent tool calls: %s", calls)
	}
	f.admin.do("GET", "/installs/"+f.adminIn+"/apps/"+hex32("1"), nil)
	f.g.mu.Lock()
	defer f.g.mu.Unlock()
	byBundle := false
	for _, q := range f.g.pageQs {
		byBundle = byBundle || q.Get("bundle") == "crm"
	}
	if !byBundle {
		t.Fatalf("the app page did not read its tool calls: %v", f.g.pageQs)
	}
	for _, q := range f.g.pageQs {
		if q.Get("exclude") != "internal" {
			t.Errorf("a calls page was read with internal keys: %v", q)
		}
	}
}

// Requests has a 7 day range: the gateway's 7d window, a point an hour,
// labelled by day.
func TestAppRequestsSevenDays(t *testing.T) {
	f := newAppTeam(t)
	monitorApps(f)
	now := f.e.clock.Now()
	var week []gateway.AppTrafficPoint
	for i := range 168 {
		week = append(week, gateway.AppTrafficPoint{T: now.Add(time.Duration(i-168) * time.Hour), RPM: 4, P50ms: 80})
	}
	f.g.mu.Lock()
	f.g.traffic[hex32("1")+" 7d"] = gateway.AppTraffic{Since: now.AddDate(0, 0, -8), Series: week}
	f.g.mu.Unlock()
	body := f.con.do("GET", crmPath(f.conIn), nil).Body.String()
	req := between(body, `id="requests"`, `</section>`)
	if !strings.Contains(req, `href="/installs/`+f.conIn+`/apps/`+hex32("1")+`?window=7d#requests">7 d</a>`) {
		t.Errorf("Requests has no 7 d range: %s", req)
	}
	body = f.con.do("GET", crmPath(f.conIn)+"?window=7d", nil).Body.String()
	req = between(body, `id="requests"`, `</section>`)
	if !strings.Contains(req, `aria-current="page">7 d</a>`) || !strings.Contains(req, "the last 7 days") {
		t.Errorf("the 7 d range: %s", req)
	}
	f.g.mu.Lock()
	wins := strings.Join(f.g.trafficWindows, ",")
	f.g.mu.Unlock()
	if !strings.Contains(wins, "7d") {
		t.Errorf("windows asked: %s", wins)
	}
	// The x-axis names days, not times of day.
	ticks := xLabelRe.FindAllStringSubmatch(req, -1)
	if len(ticks) == 0 {
		t.Fatal("no x-axis labels")
	}
	for _, m := range ticks {
		if strings.Contains(m[1], ":") {
			t.Errorf("a 7 day x-axis label is a time: %q", m[1])
		}
	}
	if strings.Contains(req, "style=") {
		t.Error("Requests has a style attribute")
	}
}

// logs.txt on a v0.3.8 gateway: one download of up to 10000 lines,
// streamed through as plain text, with the pod names left out.
func TestAppLogsDownloadStreams(t *testing.T) {
	f := newAppTeam(t)
	monitorApps(f)
	f.g.v038 = true
	rec := f.dev.do("GET", crmPath(f.devIn)+"/logs.txt?since=24h&q=mail", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("logs.txt: %d %s", rec.Code, rec.Body)
	}
	h := rec.Header()
	if h.Get("Content-Disposition") != `attachment; filename="crm-logs.txt"` || h.Get("Content-Type") != "text/plain; charset=utf-8" ||
		h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != "no-store" || h.Get("X-Log-Truncated") != "" {
		t.Errorf("headers: %v", h)
	}
	want := "2026-12-04T08:10:00Z shutting down\n" +
		"2026-12-04T08:55:00Z server started on port 3000\n" +
		"2026-12-04T08:56:00Z slow query took 2s\n" +
		"2026-12-04T08:57:00Z could not send mail to [hidden]\n" +
		"2026-12-04T08:58:00Z <script>alert(1)</script> & done\n"
	if got := rec.Body.String(); got != want {
		t.Errorf("logs.txt:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(rec.Body.String(), "crm-7f9c4") {
		t.Error("logs.txt shows pod names")
	}
	f.g.mu.Lock()
	q := f.g.appLogQs[len(f.g.appLogQs)-1]
	n := len(f.g.appLogQs)
	f.g.logsTruncated = true
	f.g.mu.Unlock()
	if q.Get("download") != "1" || q.Get("tail") != "10000" || q.Get("since") != "24h0m0s" || q.Get("q") != "mail" || n != 1 {
		t.Errorf("logs.txt asked %v (%d reads)", q, n)
	}
	// More lines than were sent: the header says so, the text stays plain.
	rec = f.dev.do("GET", crmPath(f.devIn)+"/logs.txt", nil)
	if rec.Header().Get("X-Log-Truncated") != "1" || rec.Body.String() != want {
		t.Errorf("truncated: %v %q", rec.Header(), rec.Body.String())
	}
	// Only errors needs each line's level, which only the JSON tail has.
	if b := f.dev.do("GET", crmPath(f.devIn)+"/logs.txt?level=error", nil).Body.String(); b != "2026-12-04T08:57:00Z ERROR could not send mail to [hidden]\n" {
		t.Errorf("only errors: %q", b)
	}
	// The same rights: a contributor and a missing app get a 404.
	if rec := f.con.do("GET", crmPath(f.conIn)+"/logs.txt", nil); rec.Code != http.StatusNotFound {
		t.Errorf("a contributor's logs.txt: %d", rec.Code)
	}
	if rec := f.dev.do("GET", "/installs/"+f.devIn+"/apps/"+hex32("9")+"/logs.txt", nil); rec.Code != http.StatusNotFound {
		t.Errorf("a missing app's logs.txt: %d", rec.Code)
	}
}

// An older gateway refuses the download's 10000 lines (400): logs.txt
// falls back to the JSON tail of 1000. TestAppLogsDownload checks its
// text; this checks the two reads.
func TestAppLogsDownloadOlderGatewayFallsBack(t *testing.T) {
	f := newAppTeam(t)
	monitorApps(f)
	rec := f.dev.do("GET", crmPath(f.devIn)+"/logs.txt", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "INFO server started on port 3000") {
		t.Fatalf("logs.txt: %d %s", rec.Code, rec.Body)
	}
	f.g.mu.Lock()
	qs := f.g.appLogQs
	f.g.mu.Unlock()
	if len(qs) != 2 || qs[0].Get("download") != "1" || qs[1].Get("download") != "" || qs[1].Get("tail") != "1000" {
		t.Errorf("reads: %v", qs)
	}
}

// A 404 from the download means the app is gone: no JSON tail is read.
func TestAppLogsDownloadGoneApp(t *testing.T) {
	f := newAppTeam(t)
	monitorApps(f)
	f.g.v038, f.g.appLogsStatus = true, http.StatusNotFound
	rec := f.dev.do("GET", crmPath(f.devIn)+"/logs.txt", nil)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "App not found") {
		t.Errorf("logs.txt of a gone app: %d %s", rec.Code, rec.Body)
	}
	f.g.mu.Lock()
	n := len(f.g.appLogQs)
	f.g.mu.Unlock()
	if n != 1 {
		t.Errorf("%d log reads, want 1", n)
	}
}

// failingReader gives its text, then an error that is not the end.
type failingReader struct{ text string }

func (r *failingReader) Read(p []byte) (int, error) {
	if r.text == "" {
		return 0, errors.New("connection reset")
	}
	n := copy(p, r.text)
	r.text = r.text[n:]
	return n, nil
}

// A download whose read fails part way ends with one plain line saying
// so; one that ends normally does not.
func TestCopyWithoutPodsCutShort(t *testing.T) {
	var b strings.Builder
	copyWithoutPods(&b, &failingReader{text: "2026-12-04T08:10:00Z crm-1 one\n2026-12-04T08:11:00Z crm-1 tw"})
	want := "2026-12-04T08:10:00Z one\n2026-12-04T08:11:00Z tw\n(The download was cut short. Try again.)\n"
	if b.String() != want {
		t.Errorf("cut short:\n%q\nwant\n%q", b.String(), want)
	}
	b.Reset()
	copyWithoutPods(&b, strings.NewReader("2026-12-04T08:10:00Z crm-1 one\n"))
	if b.String() != "2026-12-04T08:10:00Z one\n" {
		t.Errorf("whole: %q", b.String())
	}
}
