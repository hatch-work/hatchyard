package console

import (
	"database/sql"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const reportText = "The apps page shows a blank card after I install an app."

// reportMails are the queued report emails, by address: subject and body.
func (e *testEnv) reportMails() map[string][2]string {
	e.t.Helper()
	rows, err := e.store.db.Query(`SELECT to_addr, subject, body FROM mail_outbox WHERE key LIKE 'problem-report:%'`)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string][2]string{}
	for rows.Next() {
		var to, subject, body string
		if err := rows.Scan(&to, &subject, &body); err != nil {
			e.t.Fatal(err)
		}
		out[to] = [2]string{subject, body}
	}
	return out
}

// report opens the form from page (as its Referer) and sends text.
func (b *browser) report(from, query, text string) *httptest.ResponseRecorder {
	b.e.t.Helper()
	b.header.Set("Referer", testPublicURL+from)
	form := b.do("GET", "/report"+query, nil)
	b.header.Del("Referer")
	if form.Code != http.StatusOK {
		b.e.t.Fatalf("GET /report: %d", form.Code)
	}
	body := form.Body.String()
	v := url.Values{"csrf": {b.csrf("/report")}, "text": {text}}
	for _, name := range []string{"page", "install", "req"} {
		v.Set(name, hiddenValue(body, name))
	}
	return b.do("POST", "/report", v)
}

// hiddenValue is the value of the hidden input name on page.
func hiddenValue(page, name string) string {
	marker := `name="` + name + `" value="`
	i := strings.Index(page, marker)
	if i < 0 {
		return ""
	}
	rest := page[i+len(marker):]
	return rest[:strings.Index(rest, `"`)]
}

func TestReportSignedOutGoesToSignIn(t *testing.T) {
	e := newEnv(t, "")
	anon := e.browser("192.0.2.210")
	if rec := anon.do("GET", "/report", nil); rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/signin") {
		t.Fatalf("GET /report signed out: %d %s", rec.Code, rec.Header().Get("Location"))
	}
}

func TestReportStoresAndMailsEverySiteAdmin(t *testing.T) {
	f := newAppTeam(t)
	e := f.e
	e.addAccount("owner@example.com", "a long test password", true)
	// An open problem about the team, and one about another team.
	acct := f.adminID
	m, err := e.store.TeamMember(teamOf(t, e, acct), acct)
	if err != nil {
		t.Fatal(err)
	}
	e.srv.raiseProblem(t.Context(), "k-mine", problemMailStuck, m.TeamID, "an email to the team is stuck")
	e.srv.raiseProblem(t.Context(), "k-other", problemMailStuck, m.TeamID+999, "another team's secret detail")

	from := "/installs/" + f.adminIn + "/apps"
	req := strings.Repeat("a", 16)
	rec := f.admin.report(from+"?token=hidden", "?req="+req, reportText)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "We got it and will reply to boss@example.test.") {
		t.Fatalf("POST /report: %d %s", rec.Code, rec.Body.String())
	}
	var page, install, reqID, text string
	var team sql.NullInt64
	if err := e.store.db.QueryRow(`SELECT page, install_row, request_id, text, team_id FROM problem_reports WHERE account_id = ?`, acct).
		Scan(&page, &install, &reqID, &text, &team); err != nil {
		t.Fatal(err)
	}
	if page != from || install != f.adminIn || reqID != req || text != reportText || team.Int64 != m.TeamID {
		t.Fatalf("stored page %q install %q req %q text %q team %v", page, install, reqID, text, team)
	}
	mails := e.reportMails()
	got, ok := mails["owner@example.com"]
	if !ok || len(mails) != 1 {
		t.Fatalf("mails: %v", mails)
	}
	if got[0] != "Problem reported by "+m.TeamName {
		t.Errorf("subject %q", got[0])
	}
	for _, want := range []string{reportText, "From: ", "<boss@example.test>", "Page: " + from + "\n", "Request ID: " + req,
		"Workspace: ", "(" + f.adminIn + ")", "an email to the team is stuck"} {
		if !strings.Contains(got[1], want) {
			t.Errorf("the email lacks %q:\n%s", want, got[1])
		}
	}
	for _, never := range []string{"token=hidden", "another team's secret detail"} {
		if strings.Contains(got[1], never) {
			t.Errorf("the email has %q", never)
		}
	}
}

// What the hidden fields carry is checked again on the POST.
func TestReportChecksTheHiddenFields(t *testing.T) {
	f := newAppTeam(t)
	v := url.Values{"csrf": {f.dev.csrf("/report")}, "text": {reportText},
		"page": {"https://elsewhere.example.com/x"}, "install": {f.adminIn}, "req": {"not a request id"}}
	// The developer's team is the admin's team: its workspace stays. A
	// workspace of no team of theirs is dropped.
	other := newAppTeam(t)
	v.Set("install", other.adminIn)
	if rec := f.dev.do("POST", "/report", v); rec.Code != http.StatusOK {
		t.Fatalf("POST: %d %s", rec.Code, rec.Body.String())
	}
	var page, install, reqID string
	if err := f.e.store.db.QueryRow(`SELECT page, install_row, request_id FROM problem_reports`).Scan(&page, &install, &reqID); err != nil {
		t.Fatal(err)
	}
	if page != "" || install != "" || reqID != "" {
		t.Fatalf("kept page %q install %q req %q", page, install, reqID)
	}
}

func TestReportTextRules(t *testing.T) {
	f := newAppTeam(t)
	for _, text := range []string{"short", strings.Repeat("x", reportTextMax+1), "bad \x00 byte in the text here"} {
		rec := f.admin.do("POST", "/report", url.Values{"csrf": {f.admin.csrf("/report")}, "text": {text}})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "between 10 and 2,000") {
			t.Errorf("text %.20q: %d", text, rec.Code)
		}
	}
}

// At most reportPerDay a day per account, and reportPerIPDay per address.
func TestReportLimits(t *testing.T) {
	f := newAppTeam(t)
	for i := 0; i < reportPerDay; i++ {
		if rec := f.admin.report("/", "", reportText); rec.Code != http.StatusOK {
			t.Fatalf("report %d: %d", i+1, rec.Code)
		}
	}
	if rec := f.admin.report("/", "", reportText); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("one too many: %d", rec.Code)
	}
	// A day later the account may again.
	f.e.clock.Advance(25 * time.Hour)
	f.admin.mustSignIn("boss@example.test", "a long test password")
	if rec := f.admin.report("/", "", reportText); rec.Code != http.StatusOK {
		t.Fatalf("a day later: %d", rec.Code)
	}

	// The address limit, whichever accounts send: reportPerIPDay rows
	// from one address, by other accounts.
	now := f.e.clock.Now()
	for i := 0; i < reportPerIPDay; i++ {
		if _, err := f.e.store.db.Exec(`INSERT INTO problem_reports (account_id, text, ip, created_at) VALUES (?, 'x', '198.51.100.9', ?)`,
			f.adminID, ts(now)); err != nil {
			t.Fatal(err)
		}
	}
	since := now.Add(-24 * time.Hour)
	if _, ok, err := f.e.store.AddProblemReport(problemReport{AccountID: f.devID, Text: "x", IP: "198.51.100.9", At: now}, since, nil, "", ""); err != nil || ok {
		t.Fatalf("over the address limit: ok %v, %v", ok, err)
	}
	if _, ok, err := f.e.store.AddProblemReport(problemReport{AccountID: f.devID, Text: "x", IP: "198.51.100.10", At: now}, since, nil, "", ""); err != nil || !ok {
		t.Fatalf("another address: ok %v, %v", ok, err)
	}
}

// An error page offers to report it, with its request ID.
func TestErrorPageLinksToReport(t *testing.T) {
	f := newAppTeam(t)
	rec := httptest.NewRecorder()
	rec.Header().Set(requestIDHeader, strings.Repeat("b", 16))
	f.e.srv.message(rec, http.StatusBadGateway, "The workspace could not be reached", "Try again.")
	if !strings.Contains(rec.Body.String(), `href="/report?req=`+strings.Repeat("b", 16)+`"`) {
		t.Fatalf("no report link:\n%s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	rec.Header().Set(requestIDHeader, strings.Repeat("b", 16))
	f.e.srv.message(rec, http.StatusNotFound, "Not found", "Nothing here.")
	if strings.Contains(rec.Body.String(), "/report?req=") {
		t.Fatal("a 404 offers to report it")
	}
}

func TestCleanReportPage(t *testing.T) {
	for in, want := range map[string]string{
		"/installs/x/apps":            "/installs/x/apps",
		"/invite/SECRETTOKEN":         "/invite",
		"/password/reset/SECRETTOKEN": "/password",
		"//elsewhere.example.com/x":   "",
		"https://elsewhere.example/":  "",
		"/report":                     "",
		"":                            "",
		"/a\nInjected: header":        "/a Injected: header",
		"/a\x00b":                     "/a b",
	} {
		if got := cleanReportPage(in); got != want {
			t.Errorf("cleanReportPage(%q) = %q, want %q", in, got, want)
		}
	}
}

// An account with no team keeps no workspace, whatever the form says.
func TestReportWithoutTeamKeepsNoWorkspace(t *testing.T) {
	f := newAppTeam(t)
	b, _ := f.e.signedInBrowser("solo@example.com", "192.0.2.220")
	v := url.Values{"csrf": {b.csrf("/report")}, "text": {reportText}, "install": {f.adminIn}}
	if rec := b.do("POST", "/report", v); rec.Code != http.StatusOK {
		t.Fatalf("POST: %d", rec.Code)
	}
	var install string
	if err := f.e.store.db.QueryRow(`SELECT install_row FROM problem_reports`).Scan(&install); err != nil || install != "" {
		t.Fatalf("kept install %q (%v)", install, err)
	}
}

// The form says what goes with a report as the code sends it: the page's
// address only when the person came from a console page, and the address
// we reply to.
func TestReportSaysWhatGoesWithIt(t *testing.T) {
	f := newAppTeam(t)
	reply := html.EscapeString(reportReplyText + "boss@example.test.")
	f.admin.header.Set("Referer", testPublicURL+"/installs/"+f.adminIn+"/apps")
	from := f.admin.do("GET", "/report", nil).Body.String()
	f.admin.header.Del("Referer")
	if !strings.Contains(from, html.EscapeString(reportPageText)+reply) {
		t.Errorf("from a page, the form lacks %q", reportPageText+reply)
	}
	direct := f.admin.do("GET", "/report", nil).Body.String()
	if !strings.Contains(direct, reply) || strings.Contains(direct, html.EscapeString(reportPageText)) {
		t.Error("opened directly, the form says a page address goes with it, or not where we reply")
	}
}
