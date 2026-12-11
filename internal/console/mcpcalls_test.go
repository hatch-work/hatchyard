package console

import (
	"fmt"
	"html"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// daysWith is callDays days ending "Today", with the calls of m by index.
func daysWith(m map[int]int) []lineDay {
	return daysOf(callDays, m)
}

func daysOf(n int, m map[int]int) []lineDay {
	start := time.Date(2026, 12, 10-n+1, 0, 0, 0, 0, time.UTC)
	out := make([]lineDay, n)
	for i := range out {
		at := start.AddDate(0, 0, i)
		out[i] = lineDay{Label: at.Format("Jan 2"), Day: at.Format(time.DateOnly), Calls: m[i]}
	}
	out[n-1].Label = "Today"
	return out
}

var xLabelRe = regexp.MustCompile(`<text class="chart-tick chart-x"[^>]*>([^<]+)</text>`)

var pointsRe = regexp.MustCompile(`<polyline class="chart-line" points="([^"]+)"`)

func TestCallsLineAxesAndPeak(t *testing.T) {
	u := mcpUsage{Days: daysWith(map[int]int{4: 31, 9: 12, 13: 5}), Total: 48, Keys: 2, Peak: 31, PeakDay: "Dec 1", ShownDays: 90}
	svg := string(callsLine(u))
	noBadNumbers(t, svg)
	for _, want := range []string{"Calls per day", ">0<", ">10<", ">20<", ">30<", ">40<", "Today", ">31<", "<table", `role="img"`,
		`aria-label="MCP tool calls per day, last 14 days: 48 in all, peak 31 on Dec 1, 5 today."`,
		"<title>Dec 1: 31 MCP tool calls</title>", "<td>Dec 1</td><td>31</td>"} {
		if !strings.Contains(svg, want) {
			t.Errorf("chart lacks %q", want)
		}
	}
	if strings.Contains(svg, "style=") || strings.Contains(svg, "<script") {
		t.Error("inline style breaks the CSP")
	}
	m := pointsRe.FindStringSubmatch(svg)
	if m == nil || len(strings.Fields(m[1])) != 14 {
		t.Fatalf("the line has not 14 points: %v", m)
	}
	// Every other day is labelled, ending with Today.
	var xs []string
	for _, m := range xLabelRe.FindAllStringSubmatch(svg, -1) {
		xs = append(xs, m[1])
	}
	if got := strings.Join(xs, ","); got != "Nov 28,Nov 30,Dec 2,Dec 4,Dec 6,Dec 8,Today" {
		t.Errorf("x labels %s", got)
	}
	for _, gone := range []string{"Not kept", "hatch"} {
		if strings.Contains(svg, gone) {
			t.Errorf("chart has %q", gone)
		}
	}
}

// The chart spans the days the plan keeps, at most 14.
func TestCallsLineSpan(t *testing.T) {
	svg := string(callsLine(mcpUsage{Days: daysOf(7, map[int]int{2: 3}), Total: 3, Keys: 1, Peak: 3, PeakDay: "Dec 6", ShownDays: 7}))
	m := pointsRe.FindStringSubmatch(svg)
	if m == nil || len(strings.Fields(m[1])) != 7 {
		t.Fatalf("the line has not 7 points: %v", m)
	}
	// Small numbers still get an axis up to at least 4.
	for _, want := range []string{"last 7 days", ">4<", ">3<"} {
		if !strings.Contains(svg, want) {
			t.Errorf("chart lacks %q", want)
		}
	}
}

// No calls: one sentence, and the axes are still drawn.
func TestCallsLineZero(t *testing.T) {
	for _, n := range []int{7, 14} {
		svg := string(callsLine(mcpUsage{Days: daysOf(n, nil), ShownDays: n}))
		noBadNumbers(t, svg)
		want := fmt.Sprintf("No MCP tool calls in the last %d days.", n)
		if !strings.Contains(svg, want) || !strings.Contains(svg, "Calls per day") || !strings.Contains(svg, `class="chart-base"`) {
			t.Errorf("zero calls over %d days: %s", n, svg)
		}
		if strings.Contains(svg, "<polyline") {
			t.Error("a line is drawn with no calls")
		}
	}
}

func TestNiceTop(t *testing.T) {
	for in, want := range map[int][2]int{0: {4, 1}, 2: {4, 1}, 4: {4, 1}, 5: {5, 1}, 7: {8, 2}, 31: {40, 10}, 220: {250, 50}, 1000: {1000, 200}} {
		if top, step := niceTop(in); top != want[0] || step != want[1] {
			t.Errorf("niceTop(%d) = %d, %d, want %v", in, top, step, want)
		}
	}
}

// mcpFixture is a workspace with an app named crm, two API keys and three
// calls, one of them the operator's.
func mcpFixture(t *testing.T) *appTeam {
	f := newAppTeam(t)
	now := f.e.clock.Now()
	f.g.apps = []gateway.App{{ID: hex32("1"), Name: "crm", Recipe: "twenty", State: "running", Hosts: []string{"crm.example.com"}}}
	f.g.keys = []gateway.Key{{Name: "anas-laptop", LastUsedAt: now.Add(-time.Minute)}, {Name: "ci", LastUsedAt: now.Add(-2 * time.Minute)}}
	f.g.calls = []gateway.Call{
		{ID: 3, At: now.Add(-time.Minute), KeyName: "anas-laptop", Tool: "crm.add_contact", Status: "ok", DurationMS: 240},
		{ID: 2, At: now.Add(-2 * time.Minute), KeyName: "ci", Tool: "crm.find_people", Status: "refused"},
		{ID: 1, At: now.Add(-3 * time.Minute), KeyName: gateway.OperatorGrant, Tool: "apps.list", Status: "ok"},
	}
	// The admin made the laptop's key.
	if err := f.e.store.Audit(f.adminID, "key_created", "install "+f.adminIn+" key anas-laptop", now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestOverviewMCPCalls(t *testing.T) {
	f := mcpFixture(t)
	body := f.admin.do("GET", "/installs/"+f.adminIn, nil).Body.String()
	assertCustomerPage(t, "overview", body, "MCP tool calls · last 7 days", "2 calls · 2 API keys · peak 2 on",
		"Recent tool calls", "Time", "Tool", "App", "API key", "Member", "Result", "Duration",
		"crm.add_contact", "240 ms", "Done", "Refused", "View all calls", "Shown for 7 days on this plan.")
	calls := between(body, `id="h-calls"`, `</table>`)
	if strings.Contains(calls, "apps.list") {
		t.Error("the operator's call is listed")
	}
	if strings.Contains(body, "Builds · last 14 days") {
		t.Error("builds chart on a workspace that does not build code")
	}
	if strings.Contains(body, "Not kept") || strings.Contains(body, "last 14 days") {
		t.Error("the chart reaches past what the plan keeps")
	}
	if m := pointsRe.FindStringSubmatch(body); m == nil || len(strings.Fields(m[1])) != 7 {
		t.Errorf("the 7-day chart: %v", m)
	}
	row := func(id string) string {
		return html.UnescapeString(regexp.MustCompile(`(?s)<tr[^>]*data-key="` + id + `".*?</tr>`).FindString(calls))
	}
	laptop := row("3")
	for _, want := range []string{"<code>crm.add_contact</code>", `<td class="c-app">crm</td>`, `<td class="c-key">anas-laptop</td>`, "Boss", "Done", `<td class="c-dur">240 ms</td>`} {
		if !strings.Contains(laptop, want) {
			t.Errorf("the laptop's row lacks %q: %s", want, laptop)
		}
	}
	ci := row("2")
	for _, want := range []string{`<td class="c-key">ci</td>`, "Not known", "Refused", `title="` + callReason("refused") + `"`} {
		if !strings.Contains(ci, want) {
			t.Errorf("the ci row lacks %q: %s", want, ci)
		}
	}
	for _, want := range []string{`data-live id="mcp"`, `href="/installs/` + f.adminIn + `/calls"`, `id="h-mcp"`} {
		if !strings.Contains(body, want) {
			t.Errorf("overview lacks %s", want)
		}
	}
	// Recent tool calls come from the page's one read of the call log.
	f.g.mu.Lock()
	limit := f.g.callsLimit
	f.g.mu.Unlock()
	if limit != "60" {
		t.Errorf("the calls read asked for %q", limit)
	}
}

// Enterprise keeps 90 days: the chart still shows 14.
func TestOverviewMCPCallsLongRetention(t *testing.T) {
	f := mcpFixture(t)
	f.g.retainDays = 90
	body := f.admin.do("GET", "/installs/"+f.adminIn, nil).Body.String()
	assertCustomerPage(t, "overview", body, "MCP tool calls · last 14 days", "Shown for 90 days on this plan.")
	if m := pointsRe.FindStringSubmatch(body); m == nil || len(strings.Fields(m[1])) != 14 {
		t.Errorf("the 14-day chart: %v", m)
	}
}

// No calls and no keys: a line instead of the chart, its title still from
// the plan's days.
func TestOverviewMCPCallsNone(t *testing.T) {
	f := newAppTeam(t)
	f.g.apps = []gateway.App{{ID: hex32("1"), Name: "crm", Recipe: "twenty", State: "running"}}
	body := f.admin.do("GET", "/installs/"+f.adminIn, nil).Body.String()
	assertCustomerPage(t, "overview", body, "MCP tool calls · last 7 days",
		"No requests yet. Calls show here as soon as an MCP client uses an API key.", "View all calls")
	for _, bad := range []string{"calls-line", "Recent tool calls", "No tool calls yet"} {
		if strings.Contains(body, bad) {
			t.Errorf("the quiet overview has %q", bad)
		}
	}
}

// Numbers that cannot be read say so calmly; the table still draws.
func TestOverviewMCPStatsUnknown(t *testing.T) {
	f := mcpFixture(t)
	f.g.statsFail = 500
	body := f.admin.do("GET", "/installs/"+f.adminIn, nil).Body.String()
	assertCustomerPage(t, "overview", body, "MCP tool calls · last 14 days", "Not known right now.", "crm.add_contact")
	if strings.Contains(body, "<polyline") {
		t.Error("a line is drawn from numbers not read")
	}
}

func TestOverviewBuildsChartOnCodeWorkspace(t *testing.T) {
	f := mcpFixture(t)
	today := f.e.clock.Now().UTC().Format(time.DateOnly)
	snap := `{"bundles":["gitea","jenkins"],"repos":[{"name":"acme/site"}],"daily":[{"day":"` + today + `","repo":"acme/site","passed":3,"failed":1}]}`
	if err := f.e.srv.store.PutOverviewRead(f.adminIn, snap, f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	body := f.admin.do("GET", "/installs/"+f.adminIn, nil).Body.String()
	assertCustomerPage(t, "overview", body, "Builds · last 14 days", "3 passed · 1 stopped by a check · 1 repository",
		"Passed", "Stopped by a check", "Builds per day", "MCP tool calls · last 7 days")
	if strings.Contains(strings.ToLower(body), "failed") {
		t.Error("the builds chart says failed")
	}
	if !strings.Contains(body, `class="charts two"`) {
		t.Error("the two charts are not side by side")
	}
	assertOrder(t, body, `id="h-mcp"`, `id="h-builds"`, `id="h-calls"`)
}

// Members of one team see each other's API key names and names, as admins
// do, but never an email address.
func TestContributorSeesKeysAndMembers(t *testing.T) {
	f := mcpFixture(t)
	body := f.con.do("GET", "/installs/"+f.conIn, nil).Body.String()
	assertCustomerPage(t, "overview", body, "Recent tool calls", "crm.add_contact")
	calls := between(body, `id="h-calls"`, `</table>`)
	for _, want := range []string{`<td class="c-key">anas-laptop</td>`, `<td class="c-key">ci</td>`, "Boss", "Not known", `class="av `} {
		if !strings.Contains(calls, want) {
			t.Errorf("a contributor does not see %q", want)
		}
	}
	for _, never := range []string{"boss@example.test", "teammate"} {
		if strings.Contains(calls, never) {
			t.Errorf("a contributor sees %q", never)
		}
	}
}

// The Overview reads more calls than the poll, but its version looks at
// the same newest ones: an MCP tool call further down does not make the
// page and the poll disagree for ever.
func TestOverviewVersionMatchesPoll(t *testing.T) {
	f := mcpFixture(t)
	now := f.e.clock.Now()
	var calls []gateway.Call
	for i := range freshCalls + 5 {
		calls = append(calls, gateway.Call{ID: int64(100 - i), At: now, KeyName: gateway.OperatorGrant, Tool: "apps.list", Status: "ok"})
	}
	f.g.calls = append(calls, f.g.calls...)
	body := f.admin.do("GET", "/installs/"+f.adminIn, nil).Body.String()
	want := freshHash(f.g.apps, f.g.calls[:freshCalls])
	if !strings.Contains(body, `data-v="`+want+`"`) {
		t.Errorf("the overview's version is not the poll's %q", want)
	}
	// The MCP tool calls further down are still listed.
	if !strings.Contains(between(body, `id="h-calls"`, `</table>`), "crm.add_contact") {
		t.Error("Recent tool calls lost a call past the poll's window")
	}
}

// statsReads counts the gateway's call-number reads so far.
func statsReads(g *fakeGateway) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, p := range g.paths {
		if p == "/api/calls/stats" {
			n++
		}
	}
	return n
}

// The numbers are read at most once a minute per workspace, and again on a
// new day; Recent tool calls stays live.
func TestOverviewMCPUsageCached(t *testing.T) {
	f := mcpFixture(t)
	// Start at 23:58:29 UTC, keeping the session alive on the way there.
	y, m, d := f.e.clock.Now().UTC().Date()
	start := time.Date(y, m, d, 23, 58, 29, 0, time.UTC)
	for f.e.clock.Now().Before(start) {
		f.e.clock.Advance(min(6*time.Hour, start.Sub(f.e.clock.Now())))
		f.admin.do("GET", "/account", nil)
	}
	now := f.e.clock.Now()
	for i := range f.g.calls {
		f.g.calls[i].At = now.Add(-time.Duration(i+1) * time.Minute)
	}
	for i := range f.g.keys {
		f.g.keys[i].LastUsedAt = now.Add(-time.Minute)
	}
	f.admin.do("GET", "/installs/"+f.adminIn, nil)
	// An older gateway: the daily read it does not know, then one read
	// for each of the two API keys.
	first := statsReads(f.g)
	if first != 3 {
		t.Fatalf("%d reads for two API keys, want 3", first)
	}
	f.e.clock.Advance(30 * time.Second)
	f.g.calls = append([]gateway.Call{{ID: 9, At: f.e.clock.Now(), KeyName: "ci", Tool: "crm.new_deal", Status: "ok"}}, f.g.calls...)
	body := f.admin.do("GET", "/installs/"+f.adminIn, nil).Body.String()
	if n := statsReads(f.g); n != first {
		t.Errorf("a second render within a minute read the numbers again (%d reads)", n-first)
	}
	if !strings.Contains(between(body, `id="h-calls"`, `</table>`), "crm.new_deal") {
		t.Error("Recent tool calls is cached too")
	}
	f.e.clock.Advance(31 * time.Second) // 23:59:30
	f.admin.do("GET", "/installs/"+f.adminIn, nil)
	if n := statsReads(f.g); n != 2*first {
		t.Errorf("after a minute: %d reads, want %d", n, 2*first)
	}
	// A new UTC day reads again at once, within the minute.
	f.e.clock.Advance(35 * time.Second) // 00:00:05
	f.admin.do("GET", "/installs/"+f.adminIn, nil)
	f.e.clock.Advance(10 * time.Second)
	f.admin.do("GET", "/installs/"+f.adminIn, nil)
	if n := statsReads(f.g); n != 3*first {
		t.Errorf("on a new day: %d reads, want %d", n, 3*first)
	}
}

// A key not used since the chart's first day is not read; a revoked key's
// calls still count, as they are still listed.
func TestOverviewMCPUsageKeys(t *testing.T) {
	f := mcpFixture(t)
	now := f.e.clock.Now()
	f.g.keys = []gateway.Key{
		{Name: "anas-laptop", LastUsedAt: now.Add(-time.Minute)},
		{Name: "ci", LastUsedAt: now.Add(-2 * time.Minute), Revoked: true},
		{Name: "never-used"},
		{Name: "old", LastUsedAt: now.AddDate(0, 0, -20)},
		{Name: "ops", Grants: []string{gateway.OperatorGrant}, LastUsedAt: now},
		{Name: gateway.AgentKeyName, LastUsedAt: now},
		{Name: overviewKeyPrefix + "-1", Grants: []string{gateway.ObserverGrant}, LastUsedAt: now},
	}
	body := f.admin.do("GET", "/installs/"+f.adminIn, nil).Body.String()
	assertCustomerPage(t, "overview", body, "2 calls · 2 API keys · peak 2 on")
	if n := statsReads(f.g); n != 3 {
		t.Errorf("%d reads of the numbers, want 3 (the daily read an older gateway does not know, anas-laptop and the revoked ci)", n)
	}
}

func TestCallWordsKeys(t *testing.T) {
	if callWords("revoked") != "Key revoked" || callWords("unauthenticated") != "Not signed in" {
		t.Errorf("revoked %q, unauthenticated %q", callWords("revoked"), callWords("unauthenticated"))
	}
}
