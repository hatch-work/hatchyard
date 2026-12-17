package console

// Report a problem (GET and POST /report): any signed-in account tells us
// what went wrong. The console attaches what we need to find it: the
// workspace and page they came from, the request ID of the error page
// that sent them (?req=), their team's open problems and the browser
// line. Each report is a row in problem_reports and one email per site
// admin through the outbox (as suggest.go), and an Error log line, so it
// reaches Sentry even while mail is down. The recipients are the site
// admin accounts: no address is configured anywhere.
// Design: docs/superpowers/specs/2026-12-16-solo-ops-design.md, item 4.

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	reportTitle   = "Report a problem"
	reportTextMin = 10
	reportTextMax = 2000
	// reportPerDay is how many reports an account may send in any 24
	// hours; reportPerIPDay how many may come from one address, whichever
	// accounts send them.
	reportPerDay   = 5
	reportPerIPDay = 20
	// reportPageMax and reportAgentMax cap the attached page path and
	// browser line.
	reportPageMax  = 200
	reportAgentMax = 300

	reportTextRule  = "Write between 10 and 2,000 characters about what went wrong."
	reportLimitText = "You have sent the most reports for today. If it is urgent, reply to any email from us."
	// reportIntro is the page's first line; reportPageText says the page
	// the person came from goes with the report, when it does, and
	// reportReplyText where we answer (the account's address follows).
	reportIntro     = "Tell us what went wrong. It goes to the people who run Hatchyard, by email."
	reportPageText  = "The address of the page you came from goes with it, so we can find the problem. "
	reportReplyText = "We reply by email to "
)

// reportMigration keeps each report: who sent it, from where, and what
// they wrote. ip is for the per-address limit only.
const reportMigration = `
CREATE TABLE problem_reports (
  id          INTEGER PRIMARY KEY,
  account_id  INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  team_id     INTEGER,
  install_row TEXT NOT NULL DEFAULT '',
  page        TEXT NOT NULL DEFAULT '',
  request_id  TEXT NOT NULL DEFAULT '',
  text        TEXT NOT NULL,
  ip          TEXT NOT NULL,
  created_at  TEXT NOT NULL
);
CREATE INDEX problem_reports_account ON problem_reports(account_id, created_at);
CREATE INDEX problem_reports_ip ON problem_reports(ip, created_at);
`

// reportForm is what the report page's form holds. Page, Install and Req
// are carried from the GET to the POST in hidden fields, and checked again
// there.
type reportForm struct {
	Text, Page, Install, Req string
	TextMax                  int
	// Sent is the notice after a report: where we will reply.
	Sent string
	// Intro and Sends are the lines above the form: what the report
	// carries and where we reply.
	Intro, Sends string
}

// problemReport is one report to store.
type problemReport struct {
	AccountID, TeamID       int64
	InstallRow, Page, ReqID string
	Text, IP                string
	At                      time.Time
}

// AddProblemReport stores r and queues one email per recipient, in one
// transaction, unless the account sent reportPerDay or its address
// reportPerIPDay since since: then it stores nothing and ok is false.
func (s *Store) AddProblemReport(r problemReport, since time.Time, to []suggestRecipient, subject, body string) (id int64, ok bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	team := sql.NullInt64{Int64: r.TeamID, Valid: r.TeamID != 0}
	res, err := tx.Exec(`INSERT INTO problem_reports (account_id, team_id, install_row, page, request_id, text, ip, created_at)
SELECT ?, ?, ?, ?, ?, ?, ?, ?
WHERE (SELECT count(*) FROM problem_reports WHERE account_id = ? AND created_at > ?) < ?
  AND (SELECT count(*) FROM problem_reports WHERE ip = ? AND created_at > ?) < ?`,
		r.AccountID, team, r.InstallRow, r.Page, r.ReqID, r.Text, r.IP, ts(r.At),
		r.AccountID, ts(since), reportPerDay, r.IP, ts(since), reportPerIPDay)
	if err != nil {
		return 0, false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return 0, false, err
	}
	if id, err = res.LastInsertId(); err != nil {
		return 0, false, err
	}
	for _, a := range to {
		key := "problem-report:" + strconv.FormatInt(id, 10) + ":" + strconv.FormatInt(a.AccountID, 10)
		if _, err := tx.Exec(`INSERT INTO mail_outbox (key, to_addr, subject, body, created_at) VALUES (?, ?, ?, ?, ?)
ON CONFLICT(key) DO NOTHING`, key, a.Email, subject, body, ts(r.At)); err != nil {
			return 0, false, err
		}
	}
	return id, true, tx.Commit()
}

// cleanReportText trims the report and checks it: 10 to 2,000 characters
// of valid text, line breaks and tabs allowed.
func cleanReportText(v string) (string, bool) {
	v = strings.TrimSpace(strings.ReplaceAll(v, "\r\n", "\n"))
	n := utf8.RuneCountInString(v)
	if !utf8.ValidString(v) || n < reportTextMin || n > reportTextMax {
		return "", false
	}
	for _, c := range v {
		if c != '\n' && c != '\t' && unicode.IsControl(c) {
			return "", false
		}
	}
	return v, true
}

// oneLine is v with control characters dropped, trimmed, and cut to max
// characters: safe for a mail line.
func oneLine(v string, max int) string {
	v = strings.TrimSpace(strings.Join(strings.FieldsFunc(v, unicode.IsControl), " "))
	if !utf8.ValidString(v) {
		return ""
	}
	if r := []rune(v); len(r) > max {
		v = string(r[:max])
	}
	return v
}

// reportTokenPaths are the console paths whose rest is a token (an
// invite, a password reset): a report keeps only the prefix.
var reportTokenPaths = []string{"/invite/", "/password/"}

// reportPageOf is the console page a report was started from: the path of
// a Referer on this console, without its query (which may hold a token),
// or "".
func (s *Server) reportPageOf(referer string) string {
	u, err := url.Parse(referer)
	if err != nil {
		return ""
	}
	if base, err := url.Parse(s.publicURL); err != nil || !strings.EqualFold(u.Host, base.Host) {
		return ""
	}
	return cleanReportPage(u.Path)
}

// cleanReportPage is p as a report keeps it: a path on this console ("/…",
// not "//…"), one line of at most reportPageMax, with a token path cut to
// its prefix; "" for anything else or the report page itself.
func cleanReportPage(p string) string {
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || p == "/report" {
		return ""
	}
	for _, t := range reportTokenPaths {
		if strings.HasPrefix(p, t) {
			return strings.TrimSuffix(t, "/")
		}
	}
	return oneLine(p, reportPageMax)
}

// reportInstallOf is the workspace a page path is about (/installs/<id>/…).
func reportInstallOf(page string) string {
	rest, ok := strings.CutPrefix(page, "/installs/")
	if !ok {
		return ""
	}
	id, _, _ := strings.Cut(rest, "/")
	if !isInstallID(id) {
		return ""
	}
	return id
}

// renderReport draws the report page.
func (s *Server) renderReport(w http.ResponseWriter, r *http.Request, status int, f reportForm, errMsg string) {
	st := stateOf(r)
	f.TextMax = reportTextMax
	f.Intro, f.Sends = reportIntro, reportReplyText+st.account.Email+"."
	if f.Page != "" {
		f.Sends = reportPageText + f.Sends
	}
	s.render(w, status, "report", page{Title: reportTitle, Account: st.account, CSRF: st.session.CSRF, Report: &f, Error: errMsg})
}

// reportPage is GET /report: the form, with the page the person came from
// and the request ID an error page passed.
func (s *Server) reportPage(w http.ResponseWriter, r *http.Request) {
	f := reportForm{Page: s.reportPageOf(r.Referer())}
	f.Install = reportInstallOf(f.Page)
	if req := r.URL.Query().Get("req"); validRequestID(req) {
		f.Req = req
	}
	s.renderReport(w, r, http.StatusOK, f, "")
}

// reportSubmit is POST /report: it stores the report and mails it to every
// site admin, at most reportPerDay a day for each account and
// reportPerIPDay for each address.
func (s *Server) reportSubmit(w http.ResponseWriter, r *http.Request) {
	acct := stateOf(r).account
	f := reportForm{Text: r.PostForm.Get("text"), Install: r.PostForm.Get("install"), Req: r.PostForm.Get("req")}
	// What the hidden fields carry is checked again: a path's shape (the
	// sender could write any), a request ID's shape, a workspace of the
	// sender's team.
	f.Page = cleanReportPage(r.PostForm.Get("page"))
	if !validRequestID(f.Req) {
		f.Req = ""
	}
	text, ok := cleanReportText(f.Text)
	if !ok {
		s.renderReport(w, r, http.StatusBadRequest, f, reportTextRule)
		return
	}
	var teamID int64
	var team, workspace string
	if acct.TeamRole != "" {
		teamID, team = acct.TeamID, acct.TeamName
	}
	if f.Install != "" {
		in, err := s.store.Install(teamID, f.Install)
		if teamID == 0 || err != nil {
			f.Install = "" // not a workspace of the sender's team
		} else {
			workspace = in.Name
		}
	}
	admins, err := s.store.SiteAdmins()
	if err != nil {
		panic(err)
	}
	now := s.now()
	rep := problemReport{AccountID: acct.ID, TeamID: teamID, InstallRow: f.Install, Page: f.Page, ReqID: f.Req,
		Text: text, IP: clientIP(r, s.proxyHops), At: now}
	body := reportBody(rep, acct.Name, acct.Email, team, workspace, oneLine(r.UserAgent(), reportAgentMax), s.teamProblemLines(teamID))
	id, ok, err := s.store.AddProblemReport(rep, now.Add(-24*time.Hour), admins, reportSubject(team), body)
	if err != nil {
		panic(err)
	}
	if !ok {
		s.renderReport(w, r, http.StatusTooManyRequests, f, reportLimitText)
		return
	}
	// An Error, so it reaches Sentry at once, mail or not. No text and no
	// address of the sender: the email and the row have those.
	s.log.ErrorContext(r.Context(), "a customer reported a problem", "report_id", id, "team_id", teamID,
		"install", f.Install, "reported_request_id", f.Req)
	s.audit(acct.ID, "problem_reported", "report "+strconv.FormatInt(id, 10))
	s.renderReport(w, r, http.StatusOK, reportForm{Sent: "Thanks. We got it and will reply to " + acct.Email + "."}, "")
}

// teamProblemLines are the open console problems about teamID, one line
// each, for the report's email.
func (s *Server) teamProblemLines(teamID int64) []string {
	if teamID == 0 {
		return nil
	}
	ps, err := s.store.OpenProblems()
	if err != nil {
		return []string{"(the open problems could not be read)"}
	}
	var out []string
	for _, p := range ps {
		if p.TeamID == teamID {
			out = append(out, problemLabel(p.Kind)+": "+oneLine(p.Detail, 300))
		}
	}
	return out
}

// reportSubject is the email's subject: the sender's team, or "a member".
func reportSubject(team string) string {
	team = oneLine(team, 100)
	if team == "" {
		team = "a member"
	}
	return "Problem reported by " + team
}

// reportBody is the email's text.
func reportBody(r problemReport, name, email, team, workspace, agent string, problems []string) string {
	or := func(v, none string) string {
		if v == "" {
			return none
		}
		return v
	}
	ws := or(oneLine(workspace, 100), "(none)")
	if r.InstallRow != "" {
		ws += " (" + r.InstallRow + ")"
	}
	open := "(none)"
	if len(problems) > 0 {
		open = "\n  - " + strings.Join(problems, "\n  - ")
	}
	return fmt.Sprintf("%s\n\nFrom: %s <%s>\nTeam: %s\nWorkspace: %s\nPage: %s\nRequest ID: %s\nBrowser: %s\nSent: %s\nTheir team's open problems: %s\n",
		r.Text, or(oneLine(name, 100), "(no name given)"), email, or(oneLine(team, 100), "(no team)"), ws,
		or(r.Page, "(not known)"), or(r.ReqID, "(none)"), or(agent, "(not given)"),
		r.At.UTC().Format("2 January 2006, 15:04 UTC"), open)
}
