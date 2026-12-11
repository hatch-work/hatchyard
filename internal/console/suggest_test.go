package console

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

const suggestIdea = "Let me restart one app from the apps list."

// suggestRows is how many suggestions the account has stored.
func (e *testEnv) suggestRows(acct int64) int {
	e.t.Helper()
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM feature_suggestions WHERE account_id = ?`, acct).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// suggestMails is every queued suggestion email, by recipient.
func (e *testEnv) suggestMails() map[string][2]string {
	e.t.Helper()
	rows, err := e.store.db.Query(`SELECT to_addr, subject, body FROM mail_outbox WHERE key LIKE 'feature-suggestion:%'`)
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
		if _, dup := out[to]; dup {
			e.t.Errorf("%s got the suggestion twice", to)
		}
		out[to] = [2]string{subject, body}
	}
	return out
}

func (b *browser) suggest(text, about string) *httptest.ResponseRecorder {
	b.e.t.Helper()
	return b.do("POST", "/suggest", url.Values{"csrf": {b.csrf("/suggest")}, "text": {text}, "about": {about}})
}

func TestSuggestSignedOutGoesToSignIn(t *testing.T) {
	e := newEnv(t, "")
	anon := e.browser("192.0.2.201")
	rec := anon.do("GET", "/suggest", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/signin?next=%2Fsuggest" {
		t.Fatalf("GET /suggest signed out: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if rec := anon.do("POST", "/suggest", url.Values{"text": {suggestIdea}}); rec.Code != http.StatusForbidden {
		t.Errorf("POST /suggest signed out without a token: %d, want 403", rec.Code)
	}
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM feature_suggestions`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("stored %d (%v)", n, err)
	}
}

func TestSuggestStoresAndMailsEverySiteAdmin(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("owner@example.com", "a long test password", true)
	e.addAccount("second@example.com", "a long test password", true)
	off := e.addAccount("gone@example.com", "a long test password", true)
	if err := e.store.SetDisabled(off, true, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	b, acct := e.signedInBrowser("ada@example.com", "192.0.2.202")
	if err := e.store.SetName(acct, "Ada Example"); err != nil {
		t.Fatal(err)
	}
	page := b.do("GET", "/suggest", nil)
	if page.Code != http.StatusOK {
		t.Fatalf("GET /suggest: %d", page.Code)
	}
	for _, want := range []string{"What would you like Hatchyard to do?", "Which app or page is this about?", `name="text"`, `name="about"`, `action="/suggest"`} {
		if !strings.Contains(page.Body.String(), want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	rec := b.suggest(suggestIdea, "Apps list")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), suggestSentText) {
		t.Fatalf("POST /suggest: %d %s", rec.Code, rec.Body.String())
	}
	var text, about string
	var team sql.NullInt64
	if err := e.store.db.QueryRow(`SELECT text, about, team_id FROM feature_suggestions WHERE account_id = ?`, acct).Scan(&text, &about, &team); err != nil {
		t.Fatal(err)
	}
	if text != suggestIdea || about != "Apps list" {
		t.Errorf("stored %q, %q", text, about)
	}
	m, err := e.store.TeamMember(team.Int64, acct)
	if !team.Valid || err != nil {
		t.Fatalf("team %v: %v", team, err)
	}
	mails := e.suggestMails()
	if len(mails) != 2 {
		t.Fatalf("queued %d emails, want one per turned-on site admin: %v", len(mails), mails)
	}
	for _, to := range []string{"owner@example.com", "second@example.com"} {
		got, ok := mails[to]
		if !ok {
			t.Errorf("no email to %s", to)
			continue
		}
		if got[0] != "Feature suggestion from "+m.TeamName {
			t.Errorf("subject %q", got[0])
		}
		for _, want := range []string{suggestIdea, "About: Apps list", "From: Ada Example <ada@example.com>", "Sent: 4 December 2026, 09:00 UTC"} {
			if !strings.Contains(got[1], want) {
				t.Errorf("the email to %s lacks %q:\n%s", to, want, got[1])
			}
		}
	}
	// The outbox holds them while mail is not set up.
	if n, err := e.store.WaitingMail(); err != nil || n != 2 {
		t.Errorf("waiting %d (%v)", n, err)
	}
}

func TestSuggestWithoutTeamSaysAMember(t *testing.T) {
	if got := suggestSubject(""); got != "Feature suggestion from a member" {
		t.Errorf("no team: %q", got)
	}
	if got := suggestSubject("Acme\r\nBcc: x@example.com"); strings.ContainsAny(got, "\r\n") {
		t.Errorf("line breaks kept: %q", got)
	}
	body := suggestBody(suggestIdea, "", "", "a@example.com", "", time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC))
	for _, want := range []string{"About: (not given)", "From: (no name given) <a@example.com>", "Team: (no team)"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
}

func TestSuggestNeedsCSRF(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("owner@example.com", "a long test password", true)
	b, acct := e.signedInBrowser("ada@example.com", "192.0.2.203")
	for _, form := range []url.Values{
		{"text": {suggestIdea}},
		{"text": {suggestIdea}, "csrf": {"not-the-token"}},
	} {
		if rec := b.do("POST", "/suggest", form); rec.Code != http.StatusForbidden {
			t.Errorf("%v: %d, want 403", form, rec.Code)
		}
	}
	if n := e.suggestRows(acct); n != 0 || len(e.suggestMails()) != 0 {
		t.Fatalf("a post without a good token stored %d", n)
	}
}

func TestSuggestLengthLimits(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("owner@example.com", "a long test password", true)
	b, acct := e.signedInBrowser("ada@example.com", "192.0.2.204")
	for _, c := range []struct {
		name, text, about, want string
	}{
		{"empty", "", "", suggestTextRule},
		{"9 characters", "123456789", "", suggestTextRule},
		{"spaces around 9", "   123456789   ", "", suggestTextRule},
		{"4001 characters", strings.Repeat("a", 4001), "", suggestTextRule},
		{"control character", "Please add\x00 this", "", suggestTextRule},
		{"201-character about", suggestIdea, strings.Repeat("b", 201), suggestAboutRule},
		{"about with a line break", suggestIdea, "Apps\nlist", suggestAboutRule},
	} {
		rec := b.suggest(c.text, c.about)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), escText(c.want)) {
			t.Errorf("%s: %d", c.name, rec.Code)
		}
	}
	if n := e.suggestRows(acct); n != 0 {
		t.Fatalf("refused suggestions stored %d rows", n)
	}
	// The edges are allowed, counted in characters, not bytes.
	for _, c := range []struct{ text, about string }{
		{"0123456789", ""},
		{strings.Repeat("é", 4000), strings.Repeat("ü", 200)},
		{"Line one\r\nLine two", ""},
	} {
		if rec := b.suggest(c.text, c.about); rec.Code != http.StatusOK {
			t.Errorf("%.20q: %d %s", c.text, rec.Code, rec.Body.String())
		}
	}
	if n := e.suggestRows(acct); n != 3 {
		t.Fatalf("stored %d, want 3", n)
	}
}

// escText is s as html/template writes it in text.
func escText(s string) string {
	return strings.NewReplacer(`"`, "&#34;", "'", "&#39;").Replace(s)
}

func TestSuggestFivePerDay(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("owner@example.com", "a long test password", true)
	b, acct := e.signedInBrowser("ada@example.com", "192.0.2.205")
	other, _ := e.signedInBrowser("bo@example.com", "192.0.2.206")
	for i := range 5 {
		if rec := b.suggest(suggestIdea, ""); rec.Code != http.StatusOK {
			t.Fatalf("suggestion %d: %d", i+1, rec.Code)
		}
		e.clock.Advance(time.Hour)
	}
	rec := b.suggest(suggestIdea, "")
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), suggestLimitText) {
		t.Fatalf("the 6th: %d", rec.Code)
	}
	if n := e.suggestRows(acct); n != 5 {
		t.Fatalf("stored %d, want 5", n)
	}
	// The text stays in the form, so nothing is lost.
	if !strings.Contains(rec.Body.String(), suggestIdea) {
		t.Error("the refused text is not kept in the form")
	}
	// Another account has its own five.
	if rec := other.suggest(suggestIdea, ""); rec.Code != http.StatusOK {
		t.Errorf("another account: %d", rec.Code)
	}
	// A day after the first, one more may be sent.
	e.clock.Advance(20 * time.Hour)
	b.mustSignIn("ada@example.com", "a long test password") // the session has idled out
	if rec := b.suggest(suggestIdea, ""); rec.Code != http.StatusOK {
		t.Errorf("a day later: %d", rec.Code)
	}
}

func TestFooterContactLine(t *testing.T) {
	e := newEnv(t, "")
	anon := e.browser("192.0.2.207")
	body := anon.do("GET", "/", nil).Body.String()
	if !strings.Contains(body, `<a href="/suggest">Suggest a feature</a>`) {
		t.Error("the footer lacks Suggest a feature")
	}
	if strings.Contains(body, "Contact:") || strings.Contains(body, "mailto:") {
		t.Error("the footer has a contact line with no address set")
	}
	if !strings.Contains(body, `<a class="btn btn-secondary" href="/suggest">Talk to us</a>`) {
		t.Error("Talk to us does not go to /suggest with no address set")
	}

	e.srv.contactEmail = "hello@example.com"
	for _, path := range []string{"/", "/abuse", "/marketplace"} {
		body := anon.do("GET", path, nil).Body.String()
		if !strings.Contains(body, `<span>Contact: <a href="mailto:hello@example.com">hello@example.com</a></span>`) {
			t.Errorf("%s: no contact line", path)
		}
	}
	body = anon.do("GET", "/", nil).Body.String()
	if !strings.Contains(body, `<a class="btn btn-secondary" href="mailto:hello@example.com?subject=Enterprise">Talk to us</a>`) {
		t.Error("Talk to us is not a mailto with the address set")
	}
	if !strings.Contains(body, `<span class="site-price-n">Talk to us</span>`) {
		t.Error("the Enterprise price text changed")
	}
}

func TestSignedInMenuLinksSuggest(t *testing.T) {
	e := newEnv(t, "")
	b, _ := e.signedInBrowser("ada@example.com", "192.0.2.208")
	if body := b.do("GET", "/account", nil).Body.String(); !regexp.MustCompile(`<a href="/suggest"><svg[^>]*><use href="#i-flag"/></svg>Suggest a feature</a>`).MatchString(body) {
		t.Error("the account menu lacks Suggest a feature")
	}
	if body := b.do("GET", "/suggest", nil).Body.String(); !regexp.MustCompile(`<a href="/suggest" aria-current="page"><svg[^>]*><use href="#i-flag"/></svg>Suggest a feature</a>`).MatchString(body) {
		t.Error("the menu does not mark the suggestion page current")
	}
}

func TestSuggestMigrationIsTheLast(t *testing.T) {
	e := newEnv(t, "")
	var version int
	if err := e.store.db.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != len(migrations) {
		t.Fatalf("version %d (%v), want %d", version, err, len(migrations))
	}
	if len(migrations) != 41 || !strings.Contains(migrations[40], "CREATE TABLE feature_suggestions") {
		t.Errorf("feature_suggestions is not migration 41 of %d", len(migrations))
	}
}
