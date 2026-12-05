package console

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

const askTestKey = "sk-ant-api03-" + "TESTKEYabcdefghijklmnopqrstuvwxyz0123456789"

// askPage is a tiny valid report page: no script, an inline chart.
const askPage = `<!doctype html><html><head><title>Builds</title><style>h1{color:#222}</style></head><body><h1 id="top">Builds</h1><svg width="20" height="10"><rect width="5" height="10" style="fill:#333"/></svg><img src="data:image/png;base64,AAAA" alt="x"><a href="#top">Top</a></body></html>`

// askWorld is a team admin with one stack and the team's Claude key, Ask
// pointed at a fake Managed Agents server.
type askWorld struct {
	e     *testEnv
	admin *browser
	g     *fakeGateway
	ma    *fakeMA
	stack string
}

func newAskWorld(t *testing.T) *askWorld {
	t.Helper()
	e := newInstallEnv(t)
	now := e.clock.Now()
	g := newFakeGateway(t, gwKeyA, "a0000000000000000000000000000001")
	g.bundles = toolBundles()
	g.mcp = fakeToolsMCP(map[string]func(map[string]any) any{
		"gitea.org_list_repos": func(map[string]any) any {
			return []map[string]any{{"name": "alpha-web", "full_name": "yard/alpha-web", "updated_at": now, "owner": map[string]any{"login": "yard"},
				"clone_token": "ghp_" + strings.Repeat("Z", 36), "mirror_address": "203.0.113.44", "key": "web"}}
		},
		"gitea.repo_get_all_commits": func(map[string]any) any { return []map[string]any{} },
		"gitea.repo_create_file":     func(map[string]any) any { return map[string]any{"made": true} },
		"jenkins.builds_list":        func(map[string]any) any { return map[string]any{"builds": []any{}} },
		"argocd.app_list":            func(map[string]any) any { return map[string]any{"items": []any{}} },
	})
	e.addAccount("lead@example.test", "the lead's long password", false)
	a := e.browser("192.0.2.140")
	a.mustSignIn("lead@example.test", "the lead's long password")
	id := a.mustAddInstall("Alpha", g.URL(), gwKeyA)
	ma := newFakeMA(t)
	ma.use(e)
	return &askWorld{e: e, admin: a, g: g, ma: ma, stack: id}
}

func (w *askWorld) addKey() {
	w.admin.mustAddCredential(askKeyType, "Ask key", "team", url.Values{"f_key": {askTestKey}})
}

func (w *askWorld) setup(t *testing.T) {
	t.Helper()
	rec := w.admin.do("POST", "/ask/setup", url.Values{"csrf": {w.admin.csrf("/ask")}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("set up Ask: %d %s", rec.Code, rec.Body.String())
	}
	w.e.srv.waitAsk()
	if ag, err := w.e.store.AskAgent(1); err != nil || ag.CheckState != "ok" {
		t.Fatalf("the setup check: %+v %v", ag, err)
	}
}

// askSessions are the fake's answer sessions, not the setup checks.
func askSessions(w *askWorld) []string {
	w.ma.mu.Lock()
	defer w.ma.mu.Unlock()
	var out []string
	for sid, evs := range w.ma.events {
		raw, _ := json.Marshal(evs)
		if !strings.Contains(string(raw), askCheckMarker) {
			out = append(out, sid)
		}
	}
	return out
}

var convLink = regexp.MustCompile(`^/ask/c/([0-9a-f]{32})$`)

func ask(t *testing.T, b *browser, question, want string) string {
	t.Helper()
	rec := b.do("POST", "/ask", url.Values{"csrf": {b.csrf("/ask")}, "question": {question}, "want": {want}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("ask: %d %s", rec.Code, rec.Body.String())
	}
	m := convLink.FindStringSubmatch(rec.Header().Get("Location"))
	if m == nil {
		t.Fatalf("ask went to %q", rec.Header().Get("Location"))
	}
	b.e.srv.waitAsk()
	return m[1]
}

var artLink = regexp.MustCompile(`/ask/files/([0-9a-f]{32})"`)

func TestAskEndToEnd(t *testing.T) {
	w := newAskWorld(t)
	w.addKey()
	w.setup(t)
	if w.ma.envs != 1 || w.ma.agents != 1 {
		t.Fatalf("setup made %d environments and %d agents", w.ma.envs, w.ma.agents)
	}
	// Setting up again with the same key updates the agent in place.
	w.setup(t)
	if w.ma.envs != 1 || w.ma.agents != 1 {
		t.Fatalf("a second setup made %d environments and %d agents", w.ma.envs, w.ma.agents)
	}
	w.ma.script = []askStep{
		{events: []map[string]any{toolUse("tu_1", "list_stacks", nil), idle("requires_action")}},
		{events: []map[string]any{toolUse("tu_2", "call_read_tool", map[string]any{"stack": "Alpha", "tool": "gitea.org_list_repos"}), idle("requires_action")}},
		{events: []map[string]any{toolUse("tu_3", "call_read_tool", map[string]any{"stack": "Alpha", "tool": "gitea.repo_create_file", "arguments": map[string]any{"path": "x"}}), idle("requires_action")}},
		{events: []map[string]any{agentSays("Here is the page. One repository, alpha-web. The server 198.51.100.7 answered."), idle("end_turn")},
			files: map[string][]byte{"builds.html": []byte(askPage), "notes.txt": []byte("hello")}},
	}
	conv := ask(t, w.admin, "Which repositories do we have?", "html")

	// The key went only as the team's Claude key; no gateway key or
	// address ever went to Anthropic, and the write tool was refused.
	all := w.ma.allBodies()
	for _, never := range []string{gwKeyA, w.g.URL(), "ghp_" + strings.Repeat("Z", 36), "203.0.113.44"} {
		if strings.Contains(all, never) {
			t.Errorf("Anthropic was sent %q", never)
		}
	}
	for _, k := range w.ma.keys {
		if k != askTestKey {
			t.Fatalf("a request went with key %q: %v %v", k, w.ma.paths, w.ma.keys)
		}
	}
	if len(w.ma.results) != 3 {
		t.Fatalf("%d tool results sent", len(w.ma.results))
	}
	r2, _ := json.Marshal(w.ma.results[1])
	if !strings.Contains(string(r2), "alpha-web") || !strings.Contains(string(r2), "hidden") {
		t.Errorf("the read result is %s", r2)
	}
	r3, _ := json.Marshal(w.ma.results[2])
	if !strings.Contains(string(r3), "is_error\":true") || !strings.Contains(string(r3), "not a read tool") {
		t.Errorf("the write tool was not refused: %s", r3)
	}
	w.g.mu.Lock()
	for _, p := range w.g.paths {
		if strings.Contains(p, "create_file") {
			t.Error("the write tool reached the gateway")
		}
	}
	w.g.mu.Unlock()

	page := w.admin.do("GET", "/ask/c/"+conv, nil)
	body := page.Body.String()
	if page.Code != 200 || !strings.Contains(body, "One repository, alpha-web.") || !strings.Contains(body, "Answered") {
		t.Fatalf("conversation page: %d %s", page.Code, body)
	}
	if strings.Contains(body, "198.51.100.7") {
		t.Error("the answer shows a server address")
	}
	if !strings.Contains(body, "Ask did not keep notes.txt") {
		t.Error("the page does not say why notes.txt was not kept")
	}
	if strings.Contains(body, `http-equiv="refresh"`) {
		t.Error("a finished conversation still reloads")
	}
	m := artLink.FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no file link")
	}
	art := m[1]
	// The report is shown in a console page that says it was made by AI,
	// in a frame with no sandbox flags.
	wrap := w.admin.do("GET", "/ask/sites/"+art, nil)
	wb := wrap.Body.String()
	if wrap.Code != 200 || !strings.Contains(wb, "Report made by AI from your data") || !strings.Contains(wb, `<iframe class="ask-report" sandbox src="/ask/sites/`+art+`/raw"`) {
		t.Fatalf("site wrapper: %d %s", wrap.Code, wb)
	}
	// Opened directly, the page's own address goes back to the wrapper.
	if direct := w.admin.do("GET", "/ask/sites/"+art+"/raw", nil); direct.Code != http.StatusSeeOther || direct.Header().Get("Location") != "/ask/sites/"+art {
		t.Fatalf("raw page opened directly: %d %v", direct.Code, direct.Header())
	}
	w.admin.header = http.Header{"Sec-Fetch-Dest": {"iframe"}}
	site := w.admin.do("GET", "/ask/sites/"+art+"/raw", nil)
	w.admin.header = nil
	if site.Code != 200 || site.Body.String() != askPage {
		t.Fatalf("site: %d", site.Code)
	}
	if got := site.Header().Get("Content-Security-Policy"); got != reportCSP || !strings.HasPrefix(got, "sandbox; default-src 'none'; img-src data:;") || strings.Contains(got, "script") {
		t.Fatalf("site CSP %q", got)
	}
	if site.Header().Get("Referrer-Policy") != "no-referrer" || site.Header().Get("X-Content-Type-Options") != "nosniff" || site.Header().Get("X-Frame-Options") != "SAMEORIGIN" {
		t.Errorf("site headers %v", site.Header())
	}
	dl := w.admin.do("GET", "/ask/files/"+art, nil)
	if dl.Code != 200 || !strings.HasPrefix(dl.Header().Get("Content-Disposition"), "attachment;") || dl.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("download: %d %v", dl.Code, dl.Header())
	}
	// Cost and usage are recorded.
	turns, _ := w.e.store.AskTurns(conv)
	if len(turns) != 1 || turns[0].CostCents != 42 || turns[0].ToolCalls != 3 || turns[0].ToolErrors != 1 {
		t.Fatalf("turn %+v", turns)
	}

	// A follow-up in the same session.
	w.ma.mu.Lock()
	w.ma.mu.Unlock()
	sessions := askSessions(w)
	if len(sessions) != 1 {
		t.Fatalf("%d sessions for one conversation", len(sessions))
	}
	w.ma.mu.Lock()
	w.ma.scripts[sessions[0]] = []askStep{{events: []map[string]any{agentSays("Still one."), idle("end_turn")}}}
	w.ma.cost = "50"
	w.ma.mu.Unlock()
	rec := w.admin.do("POST", "/ask/c/"+conv+"/messages", url.Values{"csrf": {w.admin.csrf("/ask/c/" + conv)}, "question": {"And now?"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("follow-up: %d %s", rec.Code, rec.Body.String())
	}
	w.e.srv.waitAsk()
	turns, _ = w.e.store.AskTurns(conv)
	if len(turns) != 2 || turns[1].Answer != "Still one." || turns[1].CostCents != 8 {
		t.Fatalf("follow-up turn %+v", turns[1])
	}
	if n := len(askSessions(w)); n != 1 {
		t.Fatalf("%d sessions for one conversation", n)
	}

	// Feedback, keep, and the admin's metrics.
	tok := w.admin.csrf("/ask/c/" + conv)
	if rec := w.admin.do("POST", "/ask/c/"+conv+"/feedback", url.Values{"csrf": {tok}, "turn": {turns[0].ID}, "rating": {"up"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("feedback: %d", rec.Code)
	}
	if rec := w.admin.do("POST", "/ask/c/"+conv+"/feedback", url.Values{"csrf": {tok}, "turn": {turns[1].ID}, "rating": {"down"}, "reason": {"Missing the builds"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("feedback: %d", rec.Code)
	}
	if rec := w.admin.do("POST", "/ask/files/"+art+"/keep", url.Values{"csrf": {tok}, "keep": {"1"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("keep: %d", rec.Code)
	}
	met := w.admin.do("GET", "/ask/metrics", nil).Body.String()
	for _, want := range []string{"50%", "Which repositories do we have?", "Missing the builds", "$0.50"} {
		if !strings.Contains(met, want) {
			t.Errorf("metrics do not show %q", want)
		}
	}
	// Kept files outlive the 7 days; others go.
	w.e.clock.Advance(8 * 24 * time.Hour)
	w.e.srv.AdvanceAsk(context.Background())
	w.admin.mustSignIn("lead@example.test", "the lead's long password")
	tok = w.admin.csrf("/ask")
	if rec := w.admin.do("GET", "/ask/sites/"+art, nil); rec.Code != 200 {
		t.Fatalf("a kept file after 8 days: %d", rec.Code)
	}
	if !strings.Contains(w.admin.do("GET", "/ask", nil).Body.String(), "builds.html") {
		t.Error("the Ask page does not list the kept file")
	}
	if rec := w.admin.do("POST", "/ask/files/"+art+"/keep", url.Values{"csrf": {tok}, "keep": {"0"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("unkeep: %d", rec.Code)
	}
	w.e.clock.Advance(7*24*time.Hour + time.Minute)
	w.e.srv.AdvanceAsk(context.Background())
	w.admin.mustSignIn("lead@example.test", "the lead's long password")
	tok = w.admin.csrf("/ask")
	if rec := w.admin.do("GET", "/ask/sites/"+art, nil); rec.Code != http.StatusGone {
		t.Fatalf("an expired file: %d", rec.Code)
	}
}

func TestAskNoKeyAndSetupWords(t *testing.T) {
	w := newAskWorld(t)
	body := w.admin.do("GET", "/ask", nil).Body.String()
	if !strings.Contains(body, "Ask needs your team's Claude API key") || !strings.Contains(body, "/credentials/new?type=anthropic.ask_key") {
		t.Fatalf("no-key page: %s", body)
	}
	rec := w.admin.do("POST", "/ask", url.Values{"csrf": {w.admin.csrf("/ask")}, "question": {"hi"}, "want": {"any"}})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "no Claude API key for Ask yet") {
		t.Fatalf("asking without a key: %d", rec.Code)
	}
	// A developer cannot set up Ask, and is told who can.
	dev, _ := joinTeam(t, w.admin, "dev@example.test", "developer", "", "192.0.2.141")
	if !strings.Contains(dev.do("GET", "/ask", nil).Body.String(), "Only a team admin can add the key") {
		t.Error("the developer is not told who adds the key")
	}
	w.addKey()
	if rec := dev.do("POST", "/ask/setup", url.Values{"csrf": {dev.csrf("/ask")}}); rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
		t.Fatalf("a developer set Ask up: %d", rec.Code)
	}
	if !strings.Contains(dev.do("GET", "/ask", nil).Body.String(), "A team admin needs to do this") {
		t.Error("the developer is not told setup is for admins")
	}
	// A bad key: setup fails and says why.
	w.ma.fail = 401
	rec = w.admin.do("POST", "/ask/setup", url.Values{"csrf": {w.admin.csrf("/ask")}})
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "key") {
		t.Fatalf("setup with a bad key: %d %s", rec.Code, rec.Body.String())
	}
	w.ma.fail = 0
	w.setup(t)
	if !strings.Contains(w.admin.do("GET", "/ask", nil).Body.String(), "New question") {
		t.Fatal("Ask is not ready after setup")
	}
	// A new key needs a new setup, and says so.
	w.admin.mustAddCredential(askKeyType, "Second Ask key", "team", url.Values{"f_key": {askTestKey + "2"}})
	body = w.admin.do("GET", "/ask", nil).Body.String()
	if !strings.Contains(body, "more than one Claude API key") {
		t.Fatalf("two keys: %s", body)
	}
}

func TestAskRefusalAndBudget(t *testing.T) {
	w := newAskWorld(t)
	w.addKey()
	w.setup(t)
	w.ma.script = []askStep{{events: []map[string]any{idle("refusal", map[string]any{"stop_details": map[string]any{"category": "cyber"}})}}}
	conv := ask(t, w.admin, "Something Claude declines", "any")
	turns, _ := w.e.store.AskTurns(conv)
	if turns[0].State != "refused" || !strings.Contains(turns[0].Reason, "declined") || !strings.Contains(turns[0].Reason, "cyber") {
		t.Fatalf("refusal %+v", turns[0])
	}
	w.ma.script = []askStep{{events: []map[string]any{idle("budget_reached")}}}
	conv = ask(t, w.admin, "A long one", "any")
	turns, _ = w.e.store.AskTurns(conv)
	if turns[0].State != "failed" || !strings.Contains(turns[0].Reason, "spending cap of $3.00") {
		t.Fatalf("budget %+v", turns[0])
	}
	if !strings.Contains(w.admin.do("GET", "/ask/c/"+conv, nil).Body.String(), "spending cap") {
		t.Error("the page does not say why")
	}
}

func TestAskContributorAndRoleNow(t *testing.T) {
	w := newAskWorld(t)
	w.addKey()
	w.setup(t)
	con, conID := joinTeam(t, w.admin, "con@example.test", "contributor", "10", "192.0.2.142")
	w.ma.script = []askStep{
		{events: []map[string]any{toolUse("tu_1", "call_read_tool", map[string]any{"stack": "Alpha", "tool": "gitea.org_list_repos"}), idle("requires_action")}},
		{events: []map[string]any{agentSays("Only summaries."), idle("end_turn")}},
	}
	ask(t, con, "List the repositories", "any")
	r, _ := json.Marshal(w.ma.results[0])
	if !strings.Contains(string(r), "contributor") || !strings.Contains(string(r), "is_error\":true") {
		t.Fatalf("contributor's read: %s", r)
	}
	// Conversations are private: the admin cannot open the contributor's.
	var conv string
	w.e.store.db.QueryRow(`SELECT id FROM ask_conversations WHERE account_id = ?`, conID).Scan(&conv)
	if rec := w.admin.do("GET", "/ask/c/"+conv, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("the admin opened the contributor's conversation: %d", rec.Code)
	}
	// An answer stops when the asker leaves the team mid-answer.
	w.ma.script = []askStep{
		{events: []map[string]any{toolUse("tu_9", "list_stacks", nil), idle("requires_action")}},
	}
	w.e.store.db.Exec(`UPDATE memberships SET expires_at = ? WHERE account_id = ?`, ts(w.e.clock.Now().Add(-time.Hour)), conID)
	tid := "f0000000000000000000000000000009"
	if _, err := w.e.store.AddAskTurn(askTurn{ID: tid, ConvID: conv, Kind: "ask", Question: "more", StartedAt: w.e.clock.Now()}, nil, askLimits{Now: w.e.clock.Now(), CapCents: 1 << 40}); err != nil {
		t.Fatal(err)
	}
	w.e.srv.AdvanceAsk(context.Background())
	w.e.srv.waitAsk()
	tr, _ := w.e.store.askTurn(tid)
	if tr.State != "stopped" || !strings.Contains(tr.Reason, "no longer in this team") {
		t.Fatalf("turn after the asker left: %+v", tr)
	}
}

func TestAskGoals(t *testing.T) {
	w := newAskWorld(t)
	w.addKey()
	w.setup(t)
	w.ma.script = []askStep{{events: []map[string]any{agentSays("Made."), idle("end_turn")}, files: map[string][]byte{"failed.html": []byte(askPage)}}}
	conv := ask(t, w.admin, "Failed builds this week", "html")
	art := artLink.FindStringSubmatch(w.admin.do("GET", "/ask/c/"+conv, nil).Body.String())[1]
	tok := w.admin.csrf("/ask")
	rec := w.admin.do("POST", "/ask/goals", url.Values{"csrf": {tok}, "art": {art}, "title": {"Failed builds"}, "metric": {"failed builds"}, "comparator": {"<="}, "target": {"two"}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "must be a number") {
		t.Fatalf("a bad target: %d", rec.Code)
	}
	rec = w.admin.do("POST", "/ask/goals", url.Values{"csrf": {tok}, "art": {art}, "title": {"Failed builds"}, "metric": {"failed builds"}, "comparator": {"<="}, "target": {"2"}, "schedule": {"weekly"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("save goal: %d %s", rec.Code, rec.Body.String())
	}
	var goal string
	w.e.store.db.QueryRow(`SELECT id FROM ask_goals`).Scan(&goal)
	body := w.admin.do("GET", "/ask", nil).Body.String()
	if !strings.Contains(body, "Failed builds") || !strings.Contains(body, "No reading yet") && !strings.Contains(body, "None yet") {
		t.Fatalf("goal row: %s", body)
	}
	// A refresh asks again; the agent reports the number.
	w.ma.script = []askStep{
		{events: []map[string]any{toolUse("tu_m", "report_metric", map[string]any{"name": "failed builds", "value": 1}), idle("requires_action")}},
		{events: []map[string]any{agentSays("One failed."), idle("end_turn")}, files: map[string][]byte{"failed.html": []byte(askPage)}},
	}
	rec = w.admin.do("POST", "/ask/goals/"+goal+"/refresh", url.Values{"csrf": {tok}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("refresh: %d %s", rec.Code, rec.Body.String())
	}
	w.e.srv.waitAsk()
	body = w.admin.do("GET", "/ask", nil).Body.String()
	if !strings.Contains(body, "On target") || !strings.Contains(body, "&lt;= 2") {
		t.Fatalf("after refresh: %s", body)
	}
	// Only its maker refreshes; anyone else in the team cannot.
	dev, _ := joinTeam(t, w.admin, "dev@example.test", "developer", "", "192.0.2.143")
	if rec := dev.do("POST", "/ask/goals/"+goal+"/refresh", url.Values{"csrf": {dev.csrf("/ask")}}); rec.Code != http.StatusForbidden {
		t.Fatalf("someone else refreshed: %d", rec.Code)
	}
	if rec := dev.do("POST", "/ask/goals/"+goal+"/delete", url.Values{"csrf": {dev.csrf("/ask")}}); rec.Code != http.StatusForbidden {
		t.Fatalf("someone else deleted: %d", rec.Code)
	}
	if rec := w.admin.do("POST", "/ask/goals/"+goal+"/delete", url.Values{"csrf": {tok}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("delete: %d", rec.Code)
	}
}

func TestAskRedaction(t *testing.T) {
	in := map[string]any{
		"name": "web", "key": "app-key", "api_key": "abc", "accessToken": "x", "Authorization": "Bearer y",
		"note":  "deploy at 09:00:00 by DB_PASSWORD=hunter2 from 203.0.113.9 and 2001:db8::1 see https://bob:pw@example.org/x",
		"items": []any{map[string]any{"privateKey": "z", "count": 3.0}},
		"text":  "token ghp_" + strings.Repeat("A", 36) + " and sk-ant-" + strings.Repeat("b", 30),
	}
	out, _ := json.Marshal(askRedact(in, ""))
	s := string(out)
	for _, never := range []string{"abc", `"x"`, "Bearer y", "hunter2", "203.0.113.9", "2001:db8::1", "bob:pw", `"z"`, "ghp_AAAA", "sk-ant-bbbb"} {
		if strings.Contains(s, never) {
			t.Errorf("redacted output shows %q: %s", never, s)
		}
	}
	for _, keep := range []string{"app-key", "09:00:00", `"count":3`, "web"} {
		if !strings.Contains(s, keep) {
			t.Errorf("redacted output lost %q: %s", keep, s)
		}
	}
	// Big results are cut to fit.
	big := []any{}
	for i := 0; i < 5000; i++ {
		big = append(big, map[string]any{"i": float64(i), "s": strings.Repeat("y", 50)})
	}
	if r := askJSON(map[string]any{"rows": big}); len(r.Text) > askResultMax {
		t.Fatalf("result is %d bytes", len(r.Text))
	}
}

func officeZip(t *testing.T, names ...string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, n := range names {
		f, _ := zw.Create(n)
		f.Write([]byte("<x/>"))
	}
	zw.Close()
	return buf.Bytes()
}

func TestAskFileChecks(t *testing.T) {
	cases := []struct {
		kind string
		body []byte
		ok   bool
	}{
		{"html", []byte(askPage), true},
		{"html", []byte("\ufeff<!DOCTYPE html><p>x"), true},
		{"html", []byte("MZ binary"), false},
		{"html", []byte{0xff, 0xfe, 0x00}, false},
		{"xlsx", officeZip(t, "[Content_Types].xml", "xl/workbook.xml"), true},
		{"xlsx", officeZip(t, "[Content_Types].xml", "xl/workbook.xml", "xl/vbaProject.bin"), false},
		{"xlsx", officeZip(t, "[Content_Types].xml", "xl/workbook.xml", "xl/externalLinks/externalLink1.xml"), false},
		{"xlsx", officeZip(t, "[Content_Types].xml", "ppt/presentation.xml"), false},
		{"pptx", officeZip(t, "[Content_Types].xml", "ppt/presentation.xml"), true},
		{"pptx", []byte("not a zip"), false},
	}
	for i, c := range cases {
		if err := checkAskFile(c.kind, c.body); (err == nil) != c.ok {
			t.Errorf("case %d (%s): err %v", i, c.kind, err)
		}
	}
	for in, want := range map[string]string{"../../etc/passwd": "passwd", "My Report.xlsx": "My-Report.xlsx", `C:\x\"q".html`: "q.html", "...": "file"} {
		if got := safeFileName(in); got != want {
			t.Errorf("safeFileName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAskDailyLimitAndBusy(t *testing.T) {
	w := newAskWorld(t)
	w.addKey()
	w.setup(t)
	acct := mustAccount(t, w.e, "lead@example.test")
	var team int64
	w.e.store.db.QueryRow(`SELECT team_id FROM memberships WHERE account_id = ?`, acct).Scan(&team)
	conv, _, err := w.e.srv.newAskConv(team, acct, "x", "any", "", "ask", "x")
	if err != nil {
		t.Fatal(err)
	}
	// A turn is running (no worker started): a second one is refused.
	rec := w.admin.do("POST", "/ask/c/"+conv.ID+"/messages", url.Values{"csrf": {w.admin.csrf("/ask")}, "question": {"again"}})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "still answering") {
		t.Fatalf("a second turn while one runs: %d", rec.Code)
	}
	for i := 0; i < askDailyTurns; i++ {
		w.e.store.db.Exec(`INSERT INTO ask_turns (id, conversation_id, idx, question, state, started_at) VALUES (?, ?, ?, 'q', 'done', ?)`,
			strings.Repeat("0", 28)+itoa4(i), conv.ID, i+1, ts(w.e.clock.Now()))
	}
	rec = w.admin.do("POST", "/ask", url.Values{"csrf": {w.admin.csrf("/ask")}, "question": {"one more"}, "want": {"any"}})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "limit per person") {
		t.Fatalf("over the daily limit: %d", rec.Code)
	}
}

func itoa4(i int) string {
	s := "0000" + itoa(int64(i))
	return s[len(s)-4:]
}

// addAskFixture gives an account a finished conversation with an
// analytics page and a saved report, for the route sweep.
func addAskFixture(t *testing.T, e *testEnv, acct int64) (conv, art, goal string) {
	t.Helper()
	var team int64
	if err := e.store.db.QueryRow(`SELECT team_id FROM memberships WHERE account_id = ?`, acct).Scan(&team); err != nil {
		t.Fatal(err)
	}
	now := e.clock.Now()
	c, turn, err := e.srv.newAskConv(team, acct, "First's question", "html", "", "ask", "First's question")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.EndAskTurn(turn.ID, "done", "Done.", "", 0, 0, 0, now); err != nil {
		t.Fatal(err)
	}
	art = "a5c0000000000000000000000000000a"
	if err := e.store.PutAskArtifact(askArtifact{ID: art, TeamID: team, ConvID: c.ID, TurnID: turn.ID, AccountID: acct, Kind: "html", Name: "first.html",
		Size: int64(len(askPage)), SHA256: "x", FileID: "file_1", CreatedAt: now, ExpiresAt: now.Add(askKeepFor)}, []byte(askPage)); err != nil {
		t.Fatal(err)
	}
	goal = "90a1000000000000000000000000000b"
	if err := e.store.CreateAskGoal(askGoal{ID: goal, TeamID: team, AccountID: acct, Title: "First's report", Question: "q", Want: "html", Schedule: "manual", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	return c.ID, art, goal
}

var _ = gateway.Bundle{}
