package console

import (
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// contactEmail is the address the public footer and the Enterprise plan's
// "Talk to us" name. Empty leaves the contact line out and sends "Talk to
// us" to /suggest. It is set here and nowhere else.
const contactEmail = ""

// Feature suggestions (GET and POST /suggest): any signed-in account sends
// a few lines about what Hatchyard should do. Each is a row in
// feature_suggestions and one email per site admin through the outbox.
// There is no page that lists them.
const (
	suggestTitle    = "Suggest a feature"
	suggestTextMin  = 10
	suggestTextMax  = 4000
	suggestAboutMax = 200
	// suggestPerDay is how many suggestions an account may send in any 24
	// hours.
	suggestPerDay = 5

	suggestTextRule  = "Write between 10 and 4,000 characters about what you would like Hatchyard to do."
	suggestAboutRule = "Keep \"Which app or page is this about?\" to one line of at most 200 characters."
	suggestLimitText = "You have sent the most suggestions for today. You can send more tomorrow."
	suggestSentText  = "Thanks. Your suggestion was sent to the Hatchyard team."
)

// suggestForm is what the suggestion page's form holds.
type suggestForm struct {
	Text, About string
	TextMax     int
	AboutMax    int
}

// suggestRecipient is a site admin the suggestion is mailed to.
type suggestRecipient struct {
	AccountID int64
	Email     string
}

// SiteAdmins lists the turned-on site admins, oldest first.
func (s *Store) SiteAdmins() ([]suggestRecipient, error) {
	rows, err := s.db.Query(`SELECT id, email FROM accounts WHERE admin = 1 AND disabled = 0 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []suggestRecipient
	for rows.Next() {
		var r suggestRecipient
		if err := rows.Scan(&r.AccountID, &r.Email); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// AddFeatureSuggestion stores a suggestion from accountID and queues one
// email per recipient, in one transaction, unless the account already sent
// limit suggestions after since: then it stores nothing and ok is false.
// subject and body make each email.
func (s *Store) AddFeatureSuggestion(accountID int64, teamID int64, text, about string, at, since time.Time, limit int,
	to []suggestRecipient, subject, body string) (ok bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	team := sql.NullInt64{Int64: teamID, Valid: teamID != 0}
	res, err := tx.Exec(`INSERT INTO feature_suggestions (account_id, team_id, text, about, created_at)
SELECT ?, ?, ?, ?, ? WHERE (SELECT count(*) FROM feature_suggestions WHERE account_id = ? AND created_at > ?) < ?`,
		accountID, team, text, about, ts(at), accountID, ts(since), limit)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return false, err
	}
	for _, r := range to {
		key := "feature-suggestion:" + strconv.FormatInt(id, 10) + ":" + strconv.FormatInt(r.AccountID, 10)
		if _, err := tx.Exec(`INSERT INTO mail_outbox (key, to_addr, subject, body, created_at) VALUES (?, ?, ?, ?, ?)
ON CONFLICT(key) DO NOTHING`, key, r.Email, subject, body, ts(at)); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// cleanSuggestText trims the suggestion and checks it: 10 to 4,000
// characters of valid text, line breaks and tabs allowed.
func cleanSuggestText(v string) (string, bool) {
	v = strings.TrimSpace(strings.ReplaceAll(v, "\r\n", "\n"))
	n := utf8.RuneCountInString(v)
	if !utf8.ValidString(v) || n < suggestTextMin || n > suggestTextMax {
		return "", false
	}
	for _, c := range v {
		if c != '\n' && c != '\t' && unicode.IsControl(c) {
			return "", false
		}
	}
	return v, true
}

// cleanSuggestAbout trims the optional "about" line and checks it: one line
// of at most 200 characters.
func cleanSuggestAbout(v string) (string, bool) {
	v = strings.TrimSpace(v)
	if !utf8.ValidString(v) || utf8.RuneCountInString(v) > suggestAboutMax {
		return "", false
	}
	for _, c := range v {
		if unicode.IsControl(c) {
			return "", false
		}
	}
	return v, true
}

// suggestSubject is the email's subject: the sender's team, or "a member".
func suggestSubject(team string) string {
	team = strings.Join(strings.FieldsFunc(team, unicode.IsControl), " ")
	if r := []rune(team); len(r) > 100 {
		team = string(r[:100])
	}
	if strings.TrimSpace(team) == "" {
		team = "a member"
	}
	return "Feature suggestion from " + team
}

// suggestBody is the email's text.
func suggestBody(text, about, name, email, team string, at time.Time) string {
	if about == "" {
		about = "(not given)"
	}
	if name == "" {
		name = "(no name given)"
	}
	if team == "" {
		team = "(no team)"
	}
	return fmt.Sprintf("%s\n\nAbout: %s\nFrom: %s <%s>\nTeam: %s\nSent: %s\n",
		text, about, name, email, team, at.UTC().Format("2 January 2006, 15:04 UTC"))
}

// renderSuggest draws the suggestion page.
func (s *Server) renderSuggest(w http.ResponseWriter, r *http.Request, status int, f suggestForm, errMsg, notice string) {
	st := stateOf(r)
	f.TextMax, f.AboutMax = suggestTextMax, suggestAboutMax
	s.render(w, status, "suggest", page{Title: suggestTitle, Account: st.account, CSRF: st.session.CSRF,
		Suggest: &f, Error: errMsg, Notice: notice})
}

// suggestPage is GET /suggest.
func (s *Server) suggestPage(w http.ResponseWriter, r *http.Request) {
	s.renderSuggest(w, r, http.StatusOK, suggestForm{}, "", "")
}

// suggestSubmit is POST /suggest: it stores the suggestion and mails it to
// every site admin, at most suggestPerDay a day for each account.
func (s *Server) suggestSubmit(w http.ResponseWriter, r *http.Request) {
	acct := stateOf(r).account
	f := suggestForm{Text: r.PostForm.Get("text"), About: r.PostForm.Get("about")}
	text, ok := cleanSuggestText(f.Text)
	if !ok {
		s.renderSuggest(w, r, http.StatusBadRequest, f, suggestTextRule, "")
		return
	}
	about, ok := cleanSuggestAbout(f.About)
	if !ok {
		s.renderSuggest(w, r, http.StatusBadRequest, f, suggestAboutRule, "")
		return
	}
	var teamID int64
	var team string
	if acct.TeamRole != "" {
		teamID, team = acct.TeamID, acct.TeamName
	}
	admins, err := s.store.SiteAdmins()
	if err != nil {
		panic(err)
	}
	now := s.now()
	ok, err = s.store.AddFeatureSuggestion(acct.ID, teamID, text, about, now, now.Add(-24*time.Hour), suggestPerDay,
		admins, suggestSubject(team), suggestBody(text, about, acct.Name, acct.Email, team, now))
	if err != nil {
		panic(err)
	}
	if !ok {
		s.renderSuggest(w, r, http.StatusTooManyRequests, f, suggestLimitText, "")
		return
	}
	if len(admins) == 0 {
		s.log.WarnContext(r.Context(), "a feature suggestion was stored, but there is no site admin to mail it to")
	}
	s.audit(acct.ID, "feature_suggested", "")
	s.renderSuggest(w, r, http.StatusOK, suggestForm{}, "", suggestSentText)
}
