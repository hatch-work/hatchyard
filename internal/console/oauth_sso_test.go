package console

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// cookieIn is the named cookie the response set, or nil.
func cookieIn(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// reportAccount is a handler that says which account browserSession found,
// wrapped in the console's own middleware (srv.wrap), as a route would be.
// It is not one of the console's routes.
func reportAccount(srv *Server) http.Handler {
	return srv.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := srv.browserSession(w, r)
		if st.account == nil {
			fmt.Fprint(w, "none")
			return
		}
		fmt.Fprintf(w, "account %d", st.account.ID)
	}))
}

// askWith sends method path to h with only the given cookies.
func askWith(h http.Handler, method, path string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, testPublicURL+path, nil)
	req.RemoteAddr = "192.0.2.200:40000"
	for _, c := range cookies {
		if c != nil {
			req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSignInSetsBothCookies(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("sso@example.test", "a long test password", false)
	b := e.browser("192.0.2.200")
	rec := b.signIn("sso@example.test", "a long test password")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("sign in: %d", rec.Code)
	}
	sess, sso := cookieIn(rec, sessionCookie), cookieIn(rec, ssoCookie)
	if sess == nil || sso == nil {
		t.Fatalf("cookies: session %v sso %v", sess, sso)
	}
	if ssoCookie != "__Host-hy_sso" {
		t.Fatalf("sso cookie name %q", ssoCookie)
	}
	if sess.SameSite != http.SameSiteStrictMode {
		t.Errorf("session cookie SameSite %v, want Strict", sess.SameSite)
	}
	if sso.SameSite != http.SameSiteLaxMode {
		t.Errorf("sso cookie SameSite %v, want Lax", sso.SameSite)
	}
	for _, c := range []*http.Cookie{sess, sso} {
		if !c.HttpOnly || !c.Secure || c.Path != "/" || c.Domain != "" {
			t.Errorf("%s: HttpOnly %v Secure %v Path %q Domain %q", c.Name, c.HttpOnly, c.Secure, c.Path, c.Domain)
		}
		if len(c.Value) != 43 {
			t.Errorf("%s: value length %d", c.Name, len(c.Value))
		}
	}
	if sess.MaxAge != sso.MaxAge || sso.MaxAge != int(sessionMax/time.Second) {
		t.Errorf("Max-Age: session %d sso %d", sess.MaxAge, sso.MaxAge)
	}
	if sess.Value == sso.Value {
		t.Error("the two cookies share a value")
	}
	var stored string
	if err := e.store.db.QueryRow(`SELECT sso_hash FROM sessions WHERE id_hash = ?`, hashToken(sess.Value)).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != hashToken(sso.Value) {
		t.Error("sessions.sso_hash is not the hash of the sso cookie")
	}
	var raw int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM sessions WHERE sso_hash = ? OR id_hash = ?`, sso.Value, sso.Value).Scan(&raw); err != nil || raw != 0 {
		t.Errorf("the sso value itself is stored (%d, %v)", raw, err)
	}
}

func TestSSOFindsTheSessionOnlyOnItsRoutes(t *testing.T) {
	e := newEnv(t, "")
	id := e.addAccount("sso@example.test", "a long test password", false)
	b := e.browser("192.0.2.200")
	b.mustSignIn("sso@example.test", "a long test password")
	sso := b.cookies[ssoCookie]
	if sso == nil {
		t.Fatal("no sso cookie after sign-in")
	}
	// The console's own pages do not take it.
	delete(b.cookies, sessionCookie)
	if rec := b.do("GET", "/account", nil); rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/signin") {
		t.Fatalf("GET /account with only the sso cookie: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if b.signedIn() {
		t.Fatal("the sso cookie signed the browser in to the console's pages")
	}

	h := reportAccount(e.srv)
	want := fmt.Sprintf("account %d", id)
	for _, path := range []string{"/oauth/authorize", "/oauth/continue", "/oauth/logout", "/signup", "/billing/return", "/billing/plans", "/billing"} {
		if rec := askWith(h, "GET", path+"?client_id=hatch", sso); rec.Body.String() != want {
			t.Errorf("GET %s: %q, want %q", path, rec.Body.String(), want)
		}
		if rec := askWith(h, "HEAD", path, sso); rec.Code != http.StatusOK {
			t.Errorf("HEAD %s: %d", path, rec.Code)
		}
	}
	for _, path := range []string{"/account", "/", "/team", "/oauth/authorizex", "/signup/x", "/billing/", "/billing/returns", "/billing/checkout", "/billing/portal", "/billing/card"} {
		if rec := askWith(h, "GET", path, sso); rec.Body.String() != "none" {
			t.Errorf("GET %s found %q through the sso cookie", path, rec.Body.String())
		}
	}
	// A form post to a listed path never finds it either (and is refused
	// before the handler for want of a CSRF token).
	if rec := askWith(h, "POST", "/oauth/continue", sso); rec.Body.String() == want {
		t.Error("POST /oauth/continue found the session through the sso cookie")
	}
	// The Strict cookie, when sent, is what finds the session.
	sess := &http.Cookie{Name: sessionCookie, Value: "x"}
	if rec := askWith(h, "GET", "/account", sess); rec.Body.String() != "none" {
		t.Errorf("a wrong session cookie found %q", rec.Body.String())
	}
}

func TestSSONeverMakesAPostWork(t *testing.T) {
	e := newEnv(t, "")
	id := e.addAccount("boss@example.test", "a long test password", true)
	b := e.browser("192.0.2.200")
	b.mustSignIn("boss@example.test", "a long test password")
	sessionCSRF := b.csrf("/account")
	anon := e.browser("192.0.2.201")
	anonCSRFTok := anon.csrf("/signin")
	delete(b.cookies, sessionCookie)
	b.cookies[csrfCookie] = anon.cookies[csrfCookie]

	count := func(q string, args ...any) string {
		var v string
		if err := e.store.db.QueryRow(q, args...).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	snapshot := func() string {
		return count(`SELECT password_hash FROM accounts WHERE id = ?`, id) + "|" +
			count(`SELECT count(*) FROM sessions`) + "|" +
			count(`SELECT count(*) FROM invites`) + "|" +
			count(`SELECT count(*) FROM audit WHERE action NOT IN ('signin')`)
	}
	before := snapshot()
	posts := []struct {
		path string
		form url.Values
	}{
		{"/account/password", url.Values{"current": {"a long test password"}, "new": {"another long password"}}},
		{"/signout-everywhere", url.Values{}},
		{"/signout", url.Values{}},
		{"/team/invites", url.Values{"role": {"developer"}}},
		{"/admin/invites", url.Values{"email": {"new@example.test"}}},
	}
	for _, p := range posts {
		for _, tok := range []string{sessionCSRF, anonCSRFTok} {
			form := url.Values{"csrf": {tok}}
			for k, v := range p.form {
				form[k] = v
			}
			rec := b.do("POST", p.path, form)
			refused := rec.Code == http.StatusForbidden ||
				(rec.Code == http.StatusSeeOther && strings.HasPrefix(rec.Header().Get("Location"), "/signin"))
			if !refused {
				t.Errorf("POST %s with only the sso cookie: %d %q", p.path, rec.Code, rec.Header().Get("Location"))
			}
		}
	}
	if after := snapshot(); after != before {
		t.Errorf("the database changed: %s -> %s", before, after)
	}
}

func TestSSOEmptyCookieFindsNothing(t *testing.T) {
	e := newEnv(t, "")
	id := e.addAccount("sso@example.test", "a long test password", false)
	// A session from before the upgrade: no sso hash.
	if _, err := e.store.db.Exec(`INSERT INTO sessions (id_hash, account_id, csrf, created_at, last_seen_at) VALUES (?, ?, 'c', ?, ?)`,
		hashToken("old-session"), id, ts(e.clock.Now()), ts(e.clock.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SessionBySSO(""); err == nil {
		t.Error(`SessionBySSO("") found a session`)
	}
	h := reportAccount(e.srv)
	for _, c := range []*http.Cookie{nil, {Name: ssoCookie, Value: ""}, {Name: ssoCookie, Value: "x"}, {Name: ssoCookie, Value: hashToken("")[:43]}} {
		if rec := askWith(h, "GET", "/oauth/authorize", c); rec.Body.String() != "none" {
			t.Errorf("cookie %v found %q", c, rec.Body.String())
		}
	}
}

func TestSignOutClearsBothCookies(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("sso@example.test", "a long test password", false)
	for _, path := range []string{"/signout", "/signout-everywhere"} {
		b := e.browser("192.0.2.200")
		b.mustSignIn("sso@example.test", "a long test password")
		sso := b.cookies[ssoCookie]
		rec := b.do("POST", path, url.Values{"csrf": {b.csrf("/account")}})
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("%s: %d", path, rec.Code)
		}
		for _, name := range []string{sessionCookie, ssoCookie} {
			c := cookieIn(rec, name)
			if c == nil || c.MaxAge >= 0 {
				t.Errorf("%s does not clear %s: %v", path, name, c)
			}
		}
		if rec := askWith(reportAccount(e.srv), "GET", "/oauth/authorize", sso); rec.Body.String() != "none" {
			t.Errorf("after %s the old sso cookie still finds %q", path, rec.Body.String())
		}
	}
}

func TestSignInAgainRotatesTheSSOCookie(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("sso@example.test", "a long test password", false)
	b := e.browser("192.0.2.200")
	b.mustSignIn("sso@example.test", "a long test password")
	first := b.cookies[ssoCookie]
	// Signing in again on a browser holding only the sso cookie ends the
	// session it named, as signing in again with both does.
	delete(b.cookies, sessionCookie)
	b.mustSignIn("sso@example.test", "a long test password")
	second := b.cookies[ssoCookie]
	if second == nil || second.Value == first.Value {
		t.Fatal("signing in again kept the sso cookie")
	}
	h := reportAccount(e.srv)
	if rec := askWith(h, "GET", "/oauth/authorize", first); rec.Body.String() != "none" {
		t.Errorf("the old sso cookie still finds %q", rec.Body.String())
	}
	if rec := askWith(h, "GET", "/oauth/authorize", second); rec.Body.String() == "none" {
		t.Error("the new sso cookie finds nothing")
	}
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM sessions`).Scan(&n); err != nil || n != 1 {
		t.Errorf("sessions: %d (%v), want 1", n, err)
	}
}

func TestSSOSessionExpiresLikeTheSession(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("sso@example.test", "a long test password", false)
	b := e.browser("192.0.2.200")
	b.mustSignIn("sso@example.test", "a long test password")
	sso := b.cookies[ssoCookie]
	e.clock.Advance(sessionIdle + time.Second)
	rec := askWith(reportAccount(e.srv), "GET", "/oauth/authorize", sso)
	if rec.Body.String() != "none" {
		t.Fatalf("an idle session was found: %q", rec.Body.String())
	}
	if c := cookieIn(rec, ssoCookie); c == nil || c.MaxAge >= 0 {
		t.Errorf("the expired sso cookie is not cleared: %v", c)
	}
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM sessions WHERE sso_hash = ?`, hashToken(sso.Value)).Scan(&n); err != nil || n != 0 {
		t.Errorf("the expired session row is still there (%d, %v)", n, err)
	}
}

func TestSSOTurnedOffAccountFindsNothing(t *testing.T) {
	e := newEnv(t, "")
	id := e.addAccount("sso@example.test", "a long test password", false)
	b := e.browser("192.0.2.200")
	b.mustSignIn("sso@example.test", "a long test password")
	sso := b.cookies[ssoCookie]
	if _, err := e.store.db.Exec(`UPDATE accounts SET disabled = 1 WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if rec := askWith(reportAccount(e.srv), "GET", "/oauth/authorize", sso); rec.Body.String() != "none" {
		t.Errorf("a turned-off account was found: %q", rec.Body.String())
	}
}

func TestTakeReturnClientOnce(t *testing.T) {
	e := newEnv(t, "")
	id := e.addAccount("sso@example.test", "a long test password", false)
	at := e.clock.Now()
	if err := e.store.CreateSession(NewSession{IDHash: hashToken("a"), SSOHash: hashToken("b"), CSRF: "c", ReturnClient: "hatch", AccountID: id, At: at}); err != nil {
		t.Fatal(err)
	}
	se, err := e.store.SessionByHash(hashToken("a"))
	if err != nil || se.ReturnClient != "hatch" || se.SSOHash != hashToken("b") {
		t.Fatalf("session: %+v %v", se, err)
	}
	if got, err := e.store.SessionBySSO(hashToken("b")); err != nil || got.IDHash != hashToken("a") {
		t.Fatalf("SessionBySSO: %+v %v", got, err)
	}
	if got, err := e.store.TakeReturnClient(hashToken("a")); err != nil || got != "hatch" {
		t.Fatalf("first take: %q %v", got, err)
	}
	if got, err := e.store.TakeReturnClient(hashToken("a")); err != nil || got != "" {
		t.Fatalf("second take: %q %v", got, err)
	}
	if got, err := e.store.TakeReturnClient(hashToken("no such session")); err != nil || got != "" {
		t.Fatalf("unknown session: %q %v", got, err)
	}
	// No client remembered is stored as NULL, not "".
	if err := e.store.CreateSession(NewSession{IDHash: hashToken("d"), SSOHash: hashToken("e"), CSRF: "c", AccountID: id, At: at}); err != nil {
		t.Fatal(err)
	}
	var null int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM sessions WHERE id_hash = ? AND return_client IS NULL`, hashToken("d")).Scan(&null); err != nil || null != 1 {
		t.Errorf("return_client is not NULL: %d %v", null, err)
	}
}
