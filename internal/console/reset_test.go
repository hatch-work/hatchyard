package console

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"mime/quotedprintable"
	"net/http"
	"net/http/httptest"
	netmail "net/mail"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/mail"
	"github.com/hatch-work/hatchyard/internal/mail/mailtest"
)

// resetLinkRE is the link a reset email holds.
var resetLinkRE = regexp.MustCompile(regexp.QuoteMeta(testPublicURL) + `/password/reset/([A-Za-z0-9_-]{43})\.`)

const (
	resetEmailText = "Someone asked to reset the password for your Hatchyard account. Open this link within an hour to choose a new one: "
	newPassword    = "a brand new password"
)

// newResetEnv is a console that sends mail to a recorder.
func newResetEnv(t *testing.T) (*testEnv, *mailtest.Recorder) {
	t.Helper()
	rec := &mailtest.Recorder{}
	e := newEnvWith(t, "", func(c *Config) { c.Mail = rec })
	return e, rec
}

// forgot asks for a reset link for email, then waits for the console's
// background work, so the mail (if any) has been sent.
func (b *browser) forgot(email string) *httptest.ResponseRecorder {
	b.e.t.Helper()
	tok := b.csrf("/password/forgot")
	rec := b.do("POST", "/password/forgot", url.Values{"csrf": {tok}, "email": {email}})
	b.e.srv.resets.wait()
	return rec
}

// resetToken is the token in the newest mail, checked against the wording.
func resetToken(t *testing.T, sent []mail.Message) string {
	t.Helper()
	if len(sent) == 0 {
		t.Fatal("no mail was sent")
	}
	m := sent[len(sent)-1]
	if m.Subject != "Reset your Hatchyard password" {
		t.Fatalf("subject %q", m.Subject)
	}
	link := resetLinkRE.FindStringSubmatch(m.Text)
	if link == nil {
		t.Fatalf("no reset link in the mail: %q", m.Text)
	}
	want := resetEmailText + testPublicURL + "/password/reset/" + link[1] + ". If it wasn't you, ignore this email."
	if m.Text != want {
		t.Fatalf("mail text %q, want %q", m.Text, want)
	}
	return link[1]
}

// openReset follows a mailed link in b and returns the form's CSRF token.
func (b *browser) openReset(tok string) string {
	b.e.t.Helper()
	rec := b.do("GET", "/password/reset/"+tok, nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/password/reset" {
		b.e.t.Fatalf("open link: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if rec.Header().Get("Referrer-Policy") != "no-referrer" {
		b.e.t.Fatalf("the link's answer has Referrer-Policy %q", rec.Header().Get("Referrer-Policy"))
	}
	return b.csrf("/password/reset")
}

func (b *browser) setNewPassword(csrf, password string) *httptest.ResponseRecorder {
	b.e.t.Helper()
	return b.do("POST", "/password/reset", url.Values{"csrf": {csrf}, "password": {password}})
}

const resetSentLine = "If that email has an account, we&#39;ve sent a link."

func TestForgotAlwaysSaysTheSame(t *testing.T) {
	e, sent := newResetEnv(t)
	e.addAccount("known@example.test", "a long test password", false)
	off := e.addAccount("off@example.test", "a long test password", false)
	e.addAccount("admin@example.test", "a long test password", true) // keeps a turned-on admin
	if err := e.store.SetDisabled(off, true, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	var first *httptest.ResponseRecorder
	for i, email := range []string{"known@example.test", "nobody@example.test", "off@example.test", " Known@Example.test "} {
		b := e.browser("192.0.2." + itoa(int64(70+i)))
		page := b.do("GET", "/password/forgot", nil)
		if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `action="/password/forgot"`) {
			t.Fatalf("the form: %d %s", page.Code, page.Body.String())
		}
		rec := b.forgot(email)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), resetSentLine) {
			t.Fatalf("%s: %d %s", email, rec.Code, rec.Body.String())
		}
		if first == nil {
			first = rec
		} else if rec.Body.String() != first.Body.String() {
			t.Fatalf("%s: the page differs from the known email's", email)
		}
	}
	got := sent.Sent()
	if len(got) != 2 || got[0].To != "known@example.test" || got[1].To != "known@example.test" {
		t.Fatalf("mails: %+v", got)
	}
	resetToken(t, got)
	if e.audited(t, "password_reset_sent") != 2 {
		t.Fatal("the sent mails were not audited")
	}
	// A malformed email is told so; that says nothing about accounts.
	b := e.browser("192.0.2.79")
	if rec := b.forgot("not an email"); rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed email: %d", rec.Code)
	}
}

// blockingSender holds every send until release is closed.
type blockingSender struct {
	started chan struct{}
	release chan struct{}
}

func (s *blockingSender) Send(ctx context.Context, _ mail.Message) error {
	s.started <- struct{}{}
	select {
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// The mail is sent after the answer, so a known email does not take longer
// than an unknown one.
func TestForgotDoesNotWaitForTheMail(t *testing.T) {
	bs := &blockingSender{started: make(chan struct{}, 1), release: make(chan struct{})}
	e := newEnvWith(t, "", func(c *Config) { c.Mail = bs })
	e.addAccount("known@example.test", "a long test password", false)
	b := e.browser("192.0.2.80")
	tok := b.csrf("/password/forgot")
	rec := b.do("POST", "/password/forgot", url.Values{"csrf": {tok}, "email": {"known@example.test"}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), resetSentLine) {
		t.Fatalf("answer: %d %s", rec.Code, rec.Body.String())
	}
	select {
	case <-bs.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the mail was never sent")
	}
	close(bs.release)
	e.srv.resets.wait()
}

func TestResetLinkOneUseOneHour(t *testing.T) {
	e, sent := newResetEnv(t)
	id := e.addAccount("known@example.test", "a long test password", false)
	b := e.browser("192.0.2.81")
	b.forgot("known@example.test")
	tok := resetToken(t, sent.Sent())

	// Only the hash is stored.
	var hash string
	var acct int64
	if err := e.store.db.QueryRow(`SELECT token_hash, account_id FROM password_resets`).Scan(&hash, &acct); err != nil {
		t.Fatal(err)
	}
	if hash != hashToken(tok) || acct != id {
		t.Fatal("the store does not hold the token's hash for the account")
	}

	// The link takes the token out of the address bar.
	csrf := b.openReset(tok)
	form := b.last.Body.String()
	if strings.Contains(form, tok) {
		t.Fatal("the reset form shows the token")
	}
	// The new password follows the console's rules; a refusal keeps the link.
	if rec := b.setNewPassword(csrf, "short"); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "at least 12 characters") {
		t.Fatalf("short password: %d %s", rec.Code, rec.Body.String())
	}
	rec := b.setNewPassword(csrf, newPassword)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Your password was changed") {
		t.Fatalf("reset: %d %s", rec.Code, rec.Body.String())
	}
	if b.cookies[resetCookie] != nil {
		t.Fatal("the reset cookie was kept")
	}
	if b.signedIn() {
		t.Fatal("a reset signed the browser in")
	}
	b.mustSignIn("known@example.test", newPassword)

	// Once only, through the link or the form.
	b2 := e.browser("192.0.2.82")
	for _, path := range []string{"/password/reset/" + tok, "/password/reset"} {
		rec := b2.do("GET", path, nil)
		if rec.Code != http.StatusGone || !strings.Contains(rec.Body.String(), "This link has expired or was already used. Ask for a new one.") {
			t.Fatalf("used link at %s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	b2.cookies[resetCookie] = &http.Cookie{Name: resetCookie, Value: tok}
	csrf2 := b2.csrf("/signin")
	if rec := b2.setNewPassword(csrf2, "yet another long password"); rec.Code != http.StatusGone {
		t.Fatalf("used token posted again: %d", rec.Code)
	}

	// A newer link ends the older one.
	e.clock.Advance(time.Hour + time.Second)
	b.forgot("known@example.test")
	older := resetToken(t, sent.Sent())
	b.forgot("known@example.test")
	newer := resetToken(t, sent.Sent())
	if older == newer {
		t.Fatal("two requests gave the same link")
	}
	b3 := e.browser("192.0.2.83")
	if rec := b3.do("GET", "/password/reset/"+older, nil); rec.Code != http.StatusGone {
		t.Fatalf("older link after a newer one: %d", rec.Code)
	}

	// One hour.
	e.clock.Advance(time.Hour + time.Second)
	if rec := b3.do("GET", "/password/reset/"+newer, nil); rec.Code != http.StatusGone ||
		!strings.Contains(rec.Body.String(), "This link has expired or was already used. Ask for a new one.") {
		t.Fatalf("expired link: %d %s", rec.Code, rec.Body.String())
	}

	// Opened in time, but posted after the hour.
	b.forgot("known@example.test")
	late := resetToken(t, sent.Sent())
	b4 := e.browser("192.0.2.84")
	csrf4 := b4.openReset(late)
	e.clock.Advance(time.Hour + time.Second)
	if rec := b4.setNewPassword(csrf4, "a password set too late"); rec.Code != http.StatusGone {
		t.Fatalf("posted after the hour: %d", rec.Code)
	}
	e.browser("192.0.2.94").mustSignIn("known@example.test", newPassword)

	// The hourly prune clears the dead rows.
	if err := e.srv.PruneSessions(); err != nil {
		t.Fatal(err)
	}
	if n := rowCount(t, e, "password_resets"); n != 0 {
		t.Fatalf("%d reset rows left after the prune", n)
	}
}

func TestResetSignsOutEverywhere(t *testing.T) {
	te := newTokenEnv(t)
	rec := &mailtest.Recorder{}
	te.srv.mail = rec
	te.signInTokens()
	other := te.browser("192.0.2.85")
	other.mustSignIn(memberEmail, memberPassword)

	b := te.browser("192.0.2.86")
	b.forgot(memberEmail)
	csrf := b.openReset(resetToken(t, rec.Sent()))
	if r := b.setNewPassword(csrf, newPassword); r.Code != http.StatusOK {
		t.Fatalf("reset: %d %s", r.Code, r.Body.String())
	}
	if te.b.signedIn() || other.signedIn() {
		t.Fatal("a session outlived the reset")
	}
	if n := te.count("sessions"); n != 0 {
		t.Fatalf("%d sessions left", n)
	}
	te.wantAllRevoked("after a reset")
	if te.audited(t, "password_reset_used") != 1 {
		t.Fatal("the reset was not audited once")
	}
}

// A reset started in a browser signed in to another account changes only
// the account the link was for, with that browser's session form token.
func TestResetFromASignedInBrowser(t *testing.T) {
	e, sent := newResetEnv(t)
	e.addAccount("known@example.test", "a long test password", false)
	b, _ := e.signedInBrowser("someone@example.test", "192.0.2.87")
	b.forgot("known@example.test")
	csrf := b.openReset(resetToken(t, sent.Sent()))
	if rec := b.setNewPassword(csrf, newPassword); rec.Code != http.StatusOK {
		t.Fatalf("reset: %d %s", rec.Code, rec.Body.String())
	}
	if !b.signedIn() {
		t.Fatal("another account's reset signed this browser out")
	}
	e.browser("192.0.2.88").mustSignIn("known@example.test", newPassword)
}

func TestForgotWithoutMail(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("known@example.test", "a long test password", false)
	b := e.browser("192.0.2.89")
	rec := b.do("GET", "/password/forgot", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Ask an admin of this console to reset it.") ||
		strings.Contains(rec.Body.String(), `name="email"`) {
		t.Fatalf("page: %d %s", rec.Code, rec.Body.String())
	}
	tok := b.csrf("/signin")
	rec = b.do("POST", "/password/forgot", url.Values{"csrf": {tok}, "email": {"known@example.test"}})
	e.srv.resets.wait()
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Ask an admin of this console to reset it.") {
		t.Fatalf("post: %d %s", rec.Code, rec.Body.String())
	}
	if n := rowCount(t, e, "password_resets"); n != 0 {
		t.Fatal("a reset was stored without mail")
	}
}

func TestForgotRateLimited(t *testing.T) {
	e, sent := newResetEnv(t)
	e.addAccount("known@example.test", "a long test password", false)

	// Per address: the 6th request in an hour sends nothing.
	b := e.browser("192.0.2.90")
	var first string
	for i := 0; i < 5; i++ {
		rec := b.forgot("someone" + itoa(int64(i)) + "@example.test")
		first = rec.Body.String()
	}
	rec := b.forgot("known@example.test")
	if rec.Code != http.StatusOK || rec.Body.String() != first {
		t.Fatalf("6th request: %d %s", rec.Code, rec.Body.String())
	}
	if len(sent.Sent()) != 0 {
		t.Fatal("the 6th request from one address sent a mail")
	}

	// Per email: the 4th request in an hour sends nothing, from anywhere.
	for i := 0; i < 4; i++ {
		rec := e.browser("192.0.2." + itoa(int64(100+i))).forgot("known@example.test")
		if rec.Code != http.StatusOK || rec.Body.String() != first {
			t.Fatalf("request %d for one email: %d %s", i+1, rec.Code, rec.Body.String())
		}
	}
	if n := len(sent.Sent()); n != 3 {
		t.Fatalf("%d mails for one email in an hour, want 3", n)
	}

	// An hour later both limits have lifted.
	e.clock.Advance(time.Hour + time.Second)
	b.forgot("known@example.test")
	if n := len(sent.Sent()); n != 4 {
		t.Fatalf("after an hour: %d mails, want 4", n)
	}
}

// A failed send is logged as an error, and the page says the same.
func TestForgotMailFailureLogged(t *testing.T) {
	e, sent := newResetEnv(t)
	e.addAccount("known@example.test", "a long test password", false)
	sent.FailWith(errors.New("mail not sent: the mail server did not answer in time (10s): context deadline exceeded"))
	rec := e.browser("192.0.2.91").forgot("known@example.test")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), resetSentLine) {
		t.Fatalf("answer: %d %s", rec.Code, rec.Body.String())
	}
	logged := e.log.String()
	if !strings.Contains(logged, "level=ERROR") || !strings.Contains(logged, "password reset email could not be sent") ||
		!strings.Contains(logged, "did not answer in time") {
		t.Fatalf("log: %s", logged)
	}
	if e.audited(t, "password_reset_mail_failed") != 1 || e.audited(t, "password_reset_sent") != 0 {
		t.Fatal("the failed send was not audited as failed")
	}
	if strings.Contains(logged, "/password/reset/") {
		t.Fatal("the log holds the reset link")
	}
}

// The whole way through a real SMTP conversation on 127.0.0.1.
func TestForgotThroughSMTP(t *testing.T) {
	srv := mailtest.Start(t, mailtest.Options{User: "console", Password: "smtp-test-password"})
	sender := mail.New(mail.Config{Host: srv.Host(), Port: srv.Port(), User: srv.User(), Password: mail.NewSecret(srv.Password()),
		From: "console@example.test", TLSConfig: &tls.Config{RootCAs: srv.RootCAs()}, Timeout: 5 * time.Second})
	e := newEnvWith(t, "", func(c *Config) { c.Mail = sender })
	e.addAccount("known@example.test", "a long test password", false)
	e.browser("192.0.2.92").forgot("known@example.test")
	msgs := srv.Messages()
	if len(msgs) != 1 || msgs[0].To[0] != "known@example.test" || msgs[0].From != "console@example.test" {
		t.Fatalf("messages: %+v", msgs)
	}
	m, err := netmail.ReadMessage(strings.NewReader(msgs[0].Data))
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(quotedprintable.NewReader(m.Body))
	if err != nil {
		t.Fatal(err)
	}
	tok := resetToken(t, []mail.Message{{Subject: m.Header.Get("Subject"), Text: strings.TrimRight(string(body), "\r\n")}})
	b := e.browser("192.0.2.93")
	if rec := b.setNewPassword(b.openReset(tok), newPassword); rec.Code != http.StatusOK {
		t.Fatalf("reset: %d %s", rec.Code, rec.Body.String())
	}
	b.mustSignIn("known@example.test", newPassword)
}

// rowCount is the number of rows in table.
func rowCount(t *testing.T, e *testEnv, table string) int {
	t.Helper()
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestLoggablePathHidesResetToken(t *testing.T) {
	tok, _ := randomToken()
	if got := loggablePath("/password/reset/" + tok); strings.Contains(got, tok) {
		t.Fatalf("loggablePath kept the token: %q", got)
	}
	if got := loggablePath("/password/reset"); got != "/password/reset" {
		t.Fatalf("loggablePath(/password/reset) = %q", got)
	}
}
