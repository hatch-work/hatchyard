package console

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

var inviteLinkRe = regexp.MustCompile(`<code>(https://[^<]+/invite/([A-Za-z0-9_-]+))</code>`)

// newInvite signs the admin in (if needed) and makes an invite through the
// admin page. It returns the invite's path and its token.
func newInvite(t *testing.T, admin *browser, lock string) (path, token string) {
	t.Helper()
	tok := admin.csrf("/admin")
	rec := admin.do("POST", "/admin/invites", url.Values{"csrf": {tok}, "email": {lock}})
	if rec.Code != http.StatusCreated {
		t.Fatalf("make invite: %d %s", rec.Code, rec.Body.String())
	}
	m := inviteLinkRe.FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatalf("no invite link in %s", rec.Body.String())
	}
	return "/invite/" + m[2], m[2]
}

func signUp(b *browser, path, email, password string) *httptest.ResponseRecorder {
	tok := b.csrf(path)
	return b.do("POST", path, url.Values{"csrf": {tok}, "email": {email}, "password": {password}})
}

func adminEnv(t *testing.T) (*testEnv, *browser) {
	e := newEnv(t, "")
	e.addAccount("admin@example.test", "admin-password-1", true)
	a := e.browser("192.0.2.10")
	a.mustSignIn("admin@example.test", "admin-password-1")
	return e, a
}

func TestInviteSingleUseAndExpiry(t *testing.T) {
	e, admin := adminEnv(t)
	path, token := newInvite(t, admin, "")

	// The store keeps only the hash.
	var n int
	e.store.db.QueryRow(`SELECT count(*) FROM invites WHERE token_hash = ?`, token).Scan(&n)
	if n != 0 {
		t.Fatal("the invite token itself is stored")
	}
	e.store.db.QueryRow(`SELECT count(*) FROM invites WHERE token_hash = ?`, hashToken(token)).Scan(&n)
	if n != 1 {
		t.Fatal("the invite's hash is not stored")
	}

	u1 := e.browser("192.0.2.11")
	rec := signUp(u1, path, "New@Example.test", "a-long-password-1")
	if rec.Code != http.StatusSeeOther || u1.cookies[sessionCookie] == nil {
		t.Fatalf("sign up: %d %s", rec.Code, rec.Body.String())
	}
	acct, err := e.store.AccountByEmail("new@example.test")
	if err != nil || acct.Admin {
		t.Fatalf("account: %+v %v", acct, err)
	}
	if !VerifyPassword(acct.PasswordHash, "a-long-password-1") {
		t.Fatal("the password was not stored hashed")
	}

	// Second use of the same link fails, on the page and on the form.
	u2 := e.browser("192.0.2.12")
	if rec := u2.do("GET", path, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("used invite page: %d", rec.Code)
	}
	rec = u2.do("POST", path, url.Values{"csrf": {"x"}, "email": {"two@example.test"}, "password": {"a-long-password-2"}})
	if rec.Code == http.StatusSeeOther || u2.cookies[sessionCookie] != nil {
		t.Fatalf("used invite signed someone up: %d", rec.Code)
	}
	if _, err := e.store.AccountByEmail("two@example.test"); err == nil {
		t.Fatal("a used invite made an account")
	}

	// A fresh invite expires after 7 days.
	path2, _ := newInvite(t, admin, "")
	e.clock.Advance(7*24*time.Hour - time.Minute)
	if rec := e.browser("192.0.2.13").do("GET", path2, nil); rec.Code != http.StatusOK {
		t.Fatalf("invite just before expiry: %d", rec.Code)
	}
	e.clock.Advance(2 * time.Minute)
	u3 := e.browser("192.0.2.13")
	if rec := u3.do("GET", path2, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expired invite page: %d", rec.Code)
	}
	if rec := signUpRaw(u3, path2, "late@example.test", "a-long-password-3"); rec.Code == http.StatusSeeOther {
		t.Fatal("an expired invite signed someone up")
	}
}

// signUpRaw posts without fetching the form first (the page is gone).
func signUpRaw(b *browser, path, email, password string) *httptest.ResponseRecorder {
	tok := b.csrf("/signin")
	return b.do("POST", path, url.Values{"csrf": {tok}, "email": {email}, "password": {password}})
}

func TestInviteEmailLock(t *testing.T) {
	e, admin := adminEnv(t)
	path, _ := newInvite(t, admin, "Locked@Example.test")
	b := e.browser("192.0.2.20")
	rec := signUp(b, path, "other@example.test", "a-long-password-1")
	if rec.Code != http.StatusForbidden || b.cookies[sessionCookie] != nil {
		t.Fatalf("wrong email: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := e.store.AccountByEmail("other@example.test"); err == nil {
		t.Fatal("a locked invite made an account for another email")
	}
	// The invite is still good for the right email, in any letter case.
	rec = signUp(b, path, "LOCKED@example.test", "a-long-password-1")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("right email: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := e.store.AccountByEmail("locked@example.test"); err != nil {
		t.Fatal(err)
	}
}

func TestInviteRejectsShortPasswordAndKeepsInvite(t *testing.T) {
	e, admin := adminEnv(t)
	path, _ := newInvite(t, admin, "")
	b := e.browser("192.0.2.21")
	if rec := signUp(b, path, "x@example.test", "short"); rec.Code != http.StatusBadRequest {
		t.Fatalf("short password: %d", rec.Code)
	}
	if rec := signUp(b, path, "not-an-email", "a-long-password-1"); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad email: %d", rec.Code)
	}
	if rec := signUp(b, path, "x@example.test", "a-long-password-1"); rec.Code != http.StatusSeeOther {
		t.Fatalf("good sign up after mistakes: %d", rec.Code)
	}
}

func TestSignupWithoutInviteImpossible(t *testing.T) {
	e := newEnv(t, "")
	b := e.browser("192.0.2.30")
	tok := b.csrf("/signin")
	form := url.Values{"csrf": {tok}, "email": {"x@example.test"}, "password": {"a-long-password-1"}, "token": {"nope"}}
	for _, p := range []string{"/signup", "/register", "/accounts", "/admin/accounts", "/setup", "/invite/", "/invite/" + strings.Repeat("A", 43), "/invite/x/../y", "/account/new"} {
		for _, m := range []string{"GET", "POST"} {
			rec := b.do(m, p, form)
			if rec.Code < 300 && m == "POST" || rec.Header().Get("Location") == "/" {
				t.Fatalf("%s %s: %d", m, p, rec.Code)
			}
		}
	}
	var n int
	e.store.db.QueryRow(`SELECT count(*) FROM accounts`).Scan(&n)
	if n != 0 || b.cookies[sessionCookie] != nil {
		t.Fatalf("an account was created without an invite (%d)", n)
	}
	// A signed-in non-admin cannot make invites either.
	e.addAccount("u@example.test", "user-password-12", false)
	u := e.browser("192.0.2.31")
	u.mustSignIn("u@example.test", "user-password-12")
	rec := u.do("POST", "/admin/invites", url.Values{"csrf": {u.csrf("/account")}})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin invite: %d", rec.Code)
	}
	e.store.db.QueryRow(`SELECT count(*) FROM invites`).Scan(&n)
	if n != 0 {
		t.Fatal("a non-admin made an invite")
	}
}

func TestDisableKillsSessions(t *testing.T) {
	e, admin := adminEnv(t)
	id := e.addAccount("v@example.test", "victim-password-1", false)
	v1, v2 := e.browser("192.0.2.40"), e.browser("192.0.2.41")
	v1.mustSignIn("v@example.test", "victim-password-1")
	v2.mustSignIn("v@example.test", "victim-password-1")
	other := e.addAccount("o@example.test", "other-password-1", false)
	o := e.browser("192.0.2.42")
	o.mustSignIn("o@example.test", "other-password-1")

	rec := admin.do("POST", "/admin/accounts/"+itoa(id)+"/disable", url.Values{"csrf": {admin.csrf("/admin")}})
	if rec.Code != http.StatusOK {
		t.Fatalf("disable: %d %s", rec.Code, rec.Body.String())
	}
	if n, _ := e.store.CountSessions(id); n != 0 {
		t.Fatalf("%d sessions left", n)
	}
	if v1.signedIn() || v2.signedIn() {
		t.Fatal("a disabled account is still signed in")
	}
	if !o.signedIn() {
		t.Fatal("another account lost its session")
	}
	if n, _ := e.store.CountSessions(other); n != 1 {
		t.Fatal("other account's sessions changed")
	}
	if rec := e.browser("192.0.2.43").signIn("v@example.test", "victim-password-1"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("disabled sign-in: %d", rec.Code)
	}
	// Admins cannot turn off themselves; unknown ids are 404.
	self, _ := e.store.AccountByEmail("admin@example.test")
	if rec := admin.do("POST", "/admin/accounts/"+itoa(self.ID)+"/disable", url.Values{"csrf": {admin.csrf("/admin")}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("self-disable: %d", rec.Code)
	}
	if rec := admin.do("POST", "/admin/accounts/9999/disable", url.Values{"csrf": {admin.csrf("/admin")}}); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown id: %d", rec.Code)
	}
	// Turning it back on lets the person sign in again.
	admin.do("POST", "/admin/accounts/"+itoa(id)+"/enable", url.Values{"csrf": {admin.csrf("/admin")}})
	e.browser("192.0.2.44").mustSignIn("v@example.test", "victim-password-1")
}

func TestNoAccountEnumeration(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("real@example.test", "real-password-123", false)
	id := e.addAccount("off@example.test", "off-password-1234", false)
	if err := e.store.SetDisabled(id, true, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	checks := 0
	e.srv.onVerify = func() { checks++ }
	type result struct {
		code int
		body string
	}
	try := func(ip, email, pw string) result {
		rec := e.browser(ip).signIn(email, pw)
		body := csrfField.ReplaceAllString(rec.Body.String(), "")
		body = strings.ReplaceAll(body, email, "EMAIL")
		return result{rec.Code, body}
	}
	unknown := try("192.0.2.50", "nobody@example.test", "whatever-password")
	wrong := try("192.0.2.51", "real@example.test", "whatever-password")
	disabledWrong := try("192.0.2.52", "off@example.test", "whatever-password")
	disabledRight := try("192.0.2.53", "off@example.test", "off-password-1234")
	for name, r := range map[string]result{"wrong": wrong, "disabled": disabledWrong, "disabled right": disabledRight} {
		if r != unknown {
			t.Fatalf("%s differs from unknown email:\n%+v\n%+v", name, r, unknown)
		}
	}
	if unknown.code != http.StatusUnauthorized || !strings.Contains(unknown.body, "That email or password is wrong.") {
		t.Fatalf("unexpected answer: %+v", unknown)
	}
	// Only the real account's wrong password ran a real check; the others ran
	// the dummy hash (same time spent, but not through onVerify).
	if checks != 1 {
		t.Fatalf("real password checks: %d", checks)
	}
}

func TestChangePasswordNeedsCurrent(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("p@example.test", "old-password-1234", false)
	b, other := e.browser("192.0.2.60"), e.browser("192.0.2.61")
	b.mustSignIn("p@example.test", "old-password-1234")
	other.mustSignIn("p@example.test", "old-password-1234")

	post := func(cur, next string) *httptest.ResponseRecorder {
		return b.do("POST", "/account/password", url.Values{"csrf": {b.csrf("/account")}, "current": {cur}, "new": {next}})
	}
	if rec := post("not the password", "brand-new-password"); rec.Code != http.StatusForbidden {
		t.Fatalf("wrong current: %d", rec.Code)
	}
	if rec := post("", "brand-new-password"); rec.Code != http.StatusForbidden {
		t.Fatalf("empty current: %d", rec.Code)
	}
	if rec := post("old-password-1234", "short"); rec.Code != http.StatusBadRequest {
		t.Fatalf("short new: %d", rec.Code)
	}
	acct, _ := e.store.AccountByEmail("p@example.test")
	if !VerifyPassword(acct.PasswordHash, "old-password-1234") || !other.signedIn() {
		t.Fatal("a refused change altered the password or sessions")
	}
	rec := post("old-password-1234", "brand-new-password")
	if rec.Code != http.StatusOK {
		t.Fatalf("change: %d %s", rec.Code, rec.Body.String())
	}
	acct, _ = e.store.AccountByEmail("p@example.test")
	if !VerifyPassword(acct.PasswordHash, "brand-new-password") {
		t.Fatal("new password not stored")
	}
	if !b.signedIn() {
		t.Fatal("this browser was signed out")
	}
	if other.signedIn() {
		t.Fatal("the other session survived a password change")
	}
	e.browser("192.0.2.62").mustSignIn("p@example.test", "brand-new-password")
	if rec := e.browser("192.0.2.63").signIn("p@example.test", "old-password-1234"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old password still works: %d", rec.Code)
	}
}

func TestChangePasswordWrongGuessesAreLimited(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("q@example.test", "old-password-1234", false)
	b := e.browser("192.0.2.64")
	b.mustSignIn("q@example.test", "old-password-1234")
	for i := 0; i < signInPerAccount; i++ {
		b.do("POST", "/account/password", url.Values{"csrf": {b.csrf("/account")}, "current": {"guess"}, "new": {"brand-new-password"}})
	}
	rec := b.do("POST", "/account/password", url.Values{"csrf": {b.csrf("/account")}, "current": {"old-password-1234"}, "new": {"brand-new-password"}})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("after many wrong guesses: %d", rec.Code)
	}
}

func TestNonAdmin403OnAdminPages(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("u@example.test", "user-password-12", false)
	vid := e.addAccount("w@example.test", "user-password-12", false)
	u := e.browser("192.0.2.70")
	u.mustSignIn("u@example.test", "user-password-12")
	tok := u.csrf("/account")
	for _, c := range []struct{ m, p string }{
		{"GET", "/admin"},
		{"POST", "/admin/invites"},
		{"POST", "/admin/accounts/" + itoa(vid) + "/disable"},
		{"POST", "/admin/accounts/" + itoa(vid) + "/enable"},
	} {
		rec := u.do(c.m, c.p, url.Values{"csrf": {tok}})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s: %d", c.m, c.p, rec.Code)
		}
	}
	if acct, _ := e.store.AccountByID(vid); acct.Disabled {
		t.Fatal("a non-admin disabled an account")
	}
	if strings.Contains(u.do("GET", "/account", nil).Body.String(), `href="/admin"`) {
		t.Fatal("non-admin sees an admin link")
	}
	// Signed out: redirected to sign in, not shown anything.
	anon := e.browser("192.0.2.71")
	if rec := anon.do("GET", "/admin", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/signin?next=%2Fadmin" {
		t.Fatalf("anon admin: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestAdminPageListsAccounts(t *testing.T) {
	e, admin := adminEnv(t)
	e.addAccount("z@example.test", "user-password-12", false)
	body := admin.do("GET", "/admin", nil).Body.String()
	for _, want := range []string{"admin@example.test", "z@example.test", "never", "2026-12-04 09:00 UTC"} {
		if !strings.Contains(body, want) {
			t.Fatalf("admin page missing %q: %s", want, body)
		}
	}
}

func TestInviteTokenNeverLogged(t *testing.T) {
	e, admin := adminEnv(t)
	_, token := newInvite(t, admin, "")
	if got := loggablePath("/invite/" + token); strings.Contains(got, token) {
		t.Fatalf("log path shows the token: %s", got)
	}
	// An invite page is self-contained and never sends the link elsewhere.
	path := "/invite/" + token
	rec := e.browser("192.0.2.80").do("GET", path, nil)
	body := rec.Body.String()
	if rec.Header().Get("Referrer-Policy") != "same-origin" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("headers: %v", rec.Header())
	}
	if regexp.MustCompile(`(?i)(src|href)="https?://`).MatchString(body) || strings.Contains(body, "<script") {
		t.Fatalf("invite page loads something external: %s", body)
	}
	if strings.Contains(e.log.String(), token) {
		t.Fatal("the invite token reached the log")
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestPanicOnInvitePathDoesNotLogToken(t *testing.T) {
	e := newEnv(t, "")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /invite/{token}", func(w http.ResponseWriter, r *http.Request) { panic("boom") })
	h := e.srv.wrap(mux)
	tok := strings.Repeat("Qz", 21) + "Q"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", testPublicURL+"/invite/"+tok, nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d", rec.Code)
	}
	if log := e.log.String(); strings.Contains(log, tok) || !strings.Contains(log, "(token hidden)") {
		t.Fatalf("log: %q", log)
	}
}

func TestEmbeddedFilesAreValidUTF8(t *testing.T) {
	entries, err := templateFS.ReadDir("templates")
	if err != nil || len(entries) == 0 {
		t.Fatal(err)
	}
	for _, en := range entries {
		b, err := templateFS.ReadFile("templates/" + en.Name())
		if err != nil {
			t.Fatal(err)
		}
		if !utf8.Valid(b) {
			t.Errorf("%s is not valid UTF-8", en.Name())
		}
	}
}

func TestConcurrentRedeemMakesOneAccount(t *testing.T) {
	e, admin := adminEnv(t)
	path, _ := newInvite(t, admin, "")
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			b := e.browser("192.0.2." + strconv.Itoa(100+i))
			tok := "tok" + strconv.Itoa(i)
			b.cookies[csrfCookie] = &http.Cookie{Name: csrfCookie, Value: strings.Repeat("a", 40) + strconv.Itoa(100+i)}
			_ = tok
			rec := b.do("POST", path, url.Values{"csrf": {b.cookies[csrfCookie].Value}, "email": {"r" + strconv.Itoa(i) + "@example.test"}, "password": {"a-long-password-1"}})
			if rec.Code == http.StatusSeeOther {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	var n int
	e.store.db.QueryRow(`SELECT count(*) FROM accounts WHERE email LIKE 'r%'`).Scan(&n)
	if ok != 1 || n != 1 {
		t.Fatalf("redeemed %d times, %d accounts", ok, n)
	}
}

func TestSignupWithExistingEmailLooksLikeAnyRefusal(t *testing.T) {
	e, admin := adminEnv(t)
	e.addAccount("have@example.test", "have-password-12", false)
	path, _ := newInvite(t, admin, "")
	b := e.browser("192.0.2.90")
	rec := signUp(b, path, "have@example.test", "a-long-password-1")
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "can&#39;t be used with this email") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if rec := signUp(b, path, "fresh@example.test", "a-long-password-1"); rec.Code != http.StatusSeeOther {
		t.Fatalf("invite was consumed: %d", rec.Code)
	}
}

func TestCannotDisableLastAdmin(t *testing.T) {
	e, admin := adminEnv(t)
	a2 := e.addAccount("admin2@example.test", "admin-password-2", true)
	a1, _ := e.store.AccountByEmail("admin@example.test")
	// admin turns off admin2 (allowed: admin stays on).
	if rec := admin.do("POST", "/admin/accounts/"+itoa(a2)+"/disable", url.Values{"csrf": {admin.csrf("/admin")}}); rec.Code != http.StatusOK {
		t.Fatalf("%d", rec.Code)
	}
	// Now the store refuses turning off the only turned-on admin.
	if err := e.store.SetDisabled(a1.ID, true, e.clock.Now()); err != ErrLastAdmin {
		t.Fatalf("got %v", err)
	}
	if acct, _ := e.store.AccountByID(a1.ID); acct.Disabled {
		t.Fatal("the last admin was turned off")
	}
	if n, _ := e.store.CountSessions(a1.ID); n != 1 {
		t.Fatalf("sessions %d", n)
	}
}

func TestSameOriginTable(t *testing.T) {
	s := &Server{origin: testPublicURL}
	cases := []struct {
		name, origin, site string
		want               bool
	}{
		{"configured origin, same-origin", testPublicURL, "same-origin", true},
		{"null origin, same-origin", "null", "same-origin", true},
		{"null origin, no fetch metadata", "null", "", false},
		{"null origin, cross-site", "null", "cross-site", false},
		{"null origin, same-site", "null", "same-site", false},
		{"foreign origin", "https://evil.example", "same-origin", false},
		{"foreign origin, no fetch metadata", "https://evil.example", "", false},
		{"no origin, same-origin", "", "same-origin", true},
		{"configured origin, cross-site", testPublicURL, "cross-site", false},
	}
	for _, c := range cases {
		r := httptest.NewRequest("POST", testPublicURL+"/signin", nil)
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if c.site != "" {
			r.Header.Set("Sec-Fetch-Site", c.site)
		}
		if got := s.sameOrigin(r); got != c.want {
			t.Errorf("%s: sameOrigin = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestSignInWithNullOrigin(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("a@example.test", "password-for-a-1", false)
	b := e.browser("192.0.2.77")
	b.header.Set("Origin", "null")
	b.header.Set("Sec-Fetch-Site", "same-origin")
	rec := b.signIn("a@example.test", "password-for-a-1")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("sign in with Origin null: %d %s", rec.Code, rec.Body.String())
	}
	b.header.Del("Sec-Fetch-Site")
	if rec := b.do("POST", "/signin", url.Values{"csrf": {"x"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("Origin null without fetch metadata: %d", rec.Code)
	}
}
