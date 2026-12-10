package console

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The authorize test fixture: one first-party client, Hatch, and one
// account that is a member (the admin of its own team).
const (
	hatchCallback  = "https://hatch.example.test/api/auth/callback/hatchyard"
	hatchOrigin    = "https://hatch.example.test"
	testChallenge  = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" // RFC 7636 appendix B
	testState      = "hatch-state-0123456789"
	memberEmail    = "member@example.test"
	memberPassword = "a long test password"
	startAgainMsg  = "This sign-in has expired or was already used. Go back to the app and try again."
	notRightMsg    = "This sign-in link is not right. Go back to the app and try again."
	accessEnded    = "Your access to this team has ended. Ask a team admin to invite you again."
)

var oidcHatch = NewClient{
	ID:             "hatch",
	Name:           "Hatch",
	RedirectURIs:   []string{hatchCallback},
	LogoutURIs:     []string{"https://hatch.example.test/"},
	AfterSignupURI: "https://hatch.example.test/auth/hatchyard/start",
}

type oidcEnv struct {
	*testEnv
	acct int64
}

func newOIDCEnv(t *testing.T) *oidcEnv {
	t.Helper()
	e := newEnv(t, "")
	e.addClient(oidcHatch)
	acct := e.addAccount(memberEmail, memberPassword, false)
	return &oidcEnv{testEnv: e, acct: acct}
}

// authorizeQuery is /oauth/authorize with a valid request from Hatch,
// changed by mod.
func authorizeQuery(mod func(url.Values)) string {
	q := url.Values{
		"client_id":             {"hatch"},
		"response_type":         {"code"},
		"redirect_uri":          {hatchCallback},
		"scope":                 {"openid email profile hatchyard:team"},
		"state":                 {testState},
		"nonce":                 {"n-0S6_WzA2Mj"},
		"code_challenge":        {testChallenge},
		"code_challenge_method": {"S256"},
	}
	if mod != nil {
		mod(q)
	}
	return "/oauth/authorize?" + q.Encode()
}

// clientAnswer is the query of a 303 back to Hatch's callback; it fails the
// test for anything else.
func clientAnswer(t *testing.T, rec *httptest.ResponseRecorder) url.Values {
	t.Helper()
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, hatchCallback+"?") {
		t.Fatalf("want a 303 to the client, got %d %q: %s", rec.Code, loc, rec.Body.String())
	}
	q, err := url.ParseQuery(strings.TrimPrefix(loc, hatchCallback+"?"))
	if err != nil {
		t.Fatal(err)
	}
	if q.Get("iss") != testPublicURL {
		t.Errorf("iss = %q, want %q", q.Get("iss"), testPublicURL)
	}
	return q
}

// ssoOnly is a browser that signed in and then lost its Strict cookies, as
// a browser arriving from another site does: it holds only __Host-hy_sso.
func (e *oidcEnv) ssoOnly(ip string) *browser {
	e.t.Helper()
	b := e.browser(ip)
	b.mustSignIn(memberEmail, memberPassword)
	delete(b.cookies, sessionCookie)
	delete(b.cookies, csrfCookie)
	if b.cookies[ssoCookie] == nil {
		e.t.Fatal("no sso cookie")
	}
	return b
}

func (e *oidcEnv) count(table string) int {
	e.t.Helper()
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// mustCode follows a signed-in browser from /oauth/authorize to the code.
func (e *oidcEnv) mustCode(b *browser, mod func(url.Values)) url.Values {
	e.t.Helper()
	rec := b.do("GET", authorizeQuery(mod), nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/oauth/continue" {
		e.t.Fatalf("authorize: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	q := clientAnswer(e.t, b.do("GET", "/oauth/continue", nil))
	if q.Get("code") == "" {
		e.t.Fatalf("no code: %v", q)
	}
	return q
}

func TestAuthorizeUnknownClientNeverRedirects(t *testing.T) {
	e := newOIDCEnv(t)
	e.addClient(hatchDevClient)
	off := oidcHatch
	off.ID = "hatch-off"
	e.addClient(off)
	if err := e.store.SetClientDisabled("hatch-off", true, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	b := e.browser("192.0.2.10")
	for name, mod := range map[string]func(url.Values){
		"unknown":  func(q url.Values) { q.Set("client_id", "nope") },
		"missing":  func(q url.Values) { q.Del("client_id") },
		"disabled": func(q url.Values) { q.Set("client_id", "hatch-off") },
		"twice":    func(q url.Values) { q.Add("client_id", "hatch") },
		"dev, no flag": func(q url.Values) {
			q.Set("client_id", "hatch-dev")
			q.Set("redirect_uri", hatchDevClient.RedirectURIs[0])
		},
		"bad and token": func(q url.Values) { q.Set("client_id", "nope"); q.Set("response_type", "token") },
	} {
		rec := b.do("GET", authorizeQuery(mod), nil)
		if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" || !strings.Contains(rec.Body.String(), notRightMsg) {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Header().Get("Location"))
		}
		if cookieIn(rec, authzCookie) != nil {
			t.Errorf("%s: set the request cookie", name)
		}
	}
	if n := e.count("oauth_requests"); n != 0 {
		t.Errorf("%d pending requests stored", n)
	}
}

func TestAuthorizeRedirectMustMatchExactly(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.browser("192.0.2.11")
	for _, uri := range []string{
		"",
		hatchCallback + "/",
		"https://HATCH.example.test/api/auth/callback/hatchyard",
		hatchCallback + "?x=1",
		"http://hatch.example.test/api/auth/callback/hatchyard",
		"https://hatch.example.test/api/auth/callback/other",
		"https://hatch.example.test/api%2Fauth/callback/hatchyard",
		hatchCallback + "#frag",
		hatchCallback + " ",
	} {
		rec := b.do("GET", authorizeQuery(func(q url.Values) { q.Set("redirect_uri", uri) }), nil)
		if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" || !strings.Contains(rec.Body.String(), notRightMsg) {
			t.Errorf("%q: %d %q", uri, rec.Code, rec.Header().Get("Location"))
		}
	}
	rec := b.do("GET", authorizeQuery(func(q url.Values) { q.Add("redirect_uri", hatchCallback) }), nil)
	if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
		t.Errorf("redirect_uri twice: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestAuthorizeErrorsGoBackInOrder(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.browser("192.0.2.12")
	cases := []struct {
		name  string
		mod   func(url.Values)
		error string
		state string
	}{
		{"response_type token", func(q url.Values) { q.Set("response_type", "token") }, "unsupported_response_type", testState},
		{"no response_type", func(q url.Values) { q.Del("response_type") }, "invalid_request", testState},
		{"token before challenge", func(q url.Values) { q.Set("response_type", "token"); q.Del("code_challenge") }, "unsupported_response_type", testState},
		{"no code_challenge", func(q url.Values) { q.Del("code_challenge") }, "invalid_request", testState},
		{"short code_challenge", func(q url.Values) { q.Set("code_challenge", testChallenge[:42]) }, "invalid_request", testState},
		{"method plain", func(q url.Values) { q.Set("code_challenge_method", "plain") }, "invalid_request", testState},
		{"no method", func(q url.Values) { q.Del("code_challenge_method") }, "invalid_request", testState},
		{"state of 7", func(q url.Values) { q.Set("state", "1234567") }, "invalid_request", "1234567"},
		{"no state", func(q url.Values) { q.Del("state") }, "invalid_request", ""},
		{"state with a space", func(q url.Values) { q.Set("state", "has a space") }, "invalid_request", ""},
		{"state of 513", func(q url.Values) { q.Set("state", strings.Repeat("s", 513)) }, "invalid_request", ""},
		{"nonce of 513", func(q url.Values) { q.Set("nonce", strings.Repeat("n", 513)) }, "invalid_request", testState},
		{"scope without openid", func(q url.Values) { q.Set("scope", "email profile") }, "invalid_scope", testState},
		{"scope openid admin", func(q url.Values) { q.Set("scope", "openid admin") }, "invalid_scope", testState},
		{"no scope", func(q url.Values) { q.Del("scope") }, "invalid_scope", testState},
		{"request", func(q url.Values) { q.Set("request", "eyJhbGciOiJub25lIn0.e30.") }, "request_not_supported", testState},
		{"request_uri", func(q url.Values) { q.Set("request_uri", "https://hatch.example.test/r") }, "request_uri_not_supported", testState},
		{"response_mode fragment", func(q url.Values) { q.Set("response_mode", "fragment") }, "invalid_request", testState},
		{"prompt create", func(q url.Values) { q.Set("prompt", "create") }, "invalid_request", testState},
		{"prompt none login", func(q url.Values) { q.Set("prompt", "none login") }, "invalid_request", testState},
		{"state twice", func(q url.Values) { q.Add("state", "another-state-value") }, "invalid_request", ""},
		{"code_challenge twice", func(q url.Values) { q.Add("code_challenge", testChallenge) }, "invalid_request", testState},
	}
	for _, c := range cases {
		q := clientAnswer(t, b.do("GET", authorizeQuery(c.mod), nil))
		if q.Get("error") != c.error || q.Get("state") != c.state || q.Has("code") {
			t.Errorf("%s: error %q state %q, want %q %q", c.name, q.Get("error"), q.Get("state"), c.error, c.state)
		}
	}
	if n := e.count("oauth_requests"); n != 0 {
		t.Errorf("%d pending requests stored for refused requests", n)
	}
	// Accepted and ignored: response_mode=query, consent and select_account,
	// and the hints a client may send.
	for _, mod := range []func(url.Values){
		func(q url.Values) { q.Set("response_mode", "query") },
		func(q url.Values) { q.Set("prompt", "consent") },
		func(q url.Values) { q.Set("prompt", "select_account") },
		func(q url.Values) { q.Del("nonce") },
		func(q url.Values) {
			q.Set("login_hint", "x@example.test")
			q.Set("max_age", "60")
			q.Set("ui_locales", "en")
			q.Set("display", "page")
		},
		func(q url.Values) { q.Set("scope", "openid") },
	} {
		rec := b.do("GET", authorizeQuery(mod), nil)
		if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/signin?") {
			t.Errorf("an accepted request: %d %q", rec.Code, rec.Header().Get("Location"))
		}
	}
}

func TestAuthorizeSignedOutGoesToSignIn(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.browser("192.0.2.13")
	rec := b.do("GET", authorizeQuery(func(q url.Values) { q.Set("scope", "hatchyard:team openid openid email") }), nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/signin?next=%2Foauth%2Fcontinue" {
		t.Fatalf("authorize: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	c := cookieIn(rec, authzCookie)
	if authzCookie != "__Host-hy_authz" || c == nil {
		t.Fatalf("request cookie %q: %v", authzCookie, c)
	}
	if c.SameSite != http.SameSiteLaxMode || !c.HttpOnly || !c.Secure || c.Path != "/" || c.Domain != "" || c.MaxAge != 900 || len(c.Value) != 43 {
		t.Errorf("request cookie flags: %+v", c)
	}
	var n int
	var clientID, uri, state, nonce, challenge, scope, prompt, created, expires string
	if err := e.store.db.QueryRow(`SELECT count(*) FROM oauth_requests`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("pending rows %d %v", n, err)
	}
	if err := e.store.db.QueryRow(`SELECT client_id, redirect_uri, state, nonce, code_challenge, scope, prompt, created_at, expires_at FROM oauth_requests WHERE id_hash = ?`,
		hashToken(c.Value)).Scan(&clientID, &uri, &state, &nonce, &challenge, &scope, &prompt, &created, &expires); err != nil {
		t.Fatalf("the row is not keyed by the cookie's hash: %v", err)
	}
	now := e.clock.Now()
	if clientID != "hatch" || uri != hatchCallback || state != testState || nonce != "n-0S6_WzA2Mj" || challenge != testChallenge ||
		scope != "openid email hatchyard:team" || prompt != "" || created != ts(now) || expires != ts(now.Add(15*time.Minute)) {
		t.Errorf("stored request: %s %s %s %s %s %q %q %s %s", clientID, uri, state, nonce, challenge, scope, prompt, created, expires)
	}
}

func TestSignInThenContinueIssuesCode(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.browser("192.0.2.14")
	rec := b.do("GET", authorizeQuery(nil), nil)
	authz := cookieIn(rec, authzCookie)
	if authz == nil {
		t.Fatal("no request cookie")
	}
	tok := b.csrf(rec.Header().Get("Location"))
	e.clock.Advance(5 * time.Second)
	rec = b.do("POST", "/signin", url.Values{"csrf": {tok}, "email": {memberEmail}, "password": {memberPassword}, "next": {"/oauth/continue"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/oauth/continue" {
		t.Fatalf("sign in: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	signedInAt := e.clock.Now()
	e.clock.Advance(2 * time.Second)
	rec = b.do("GET", "/oauth/continue", nil)
	q := clientAnswer(t, rec)
	code := q.Get("code")
	if len(code) != 43 || q.Get("state") != testState || q.Has("error") {
		t.Fatalf("answer %v", q)
	}
	if !strings.HasPrefix(rec.Header().Get("Location"), hatchCallback+"?code=") ||
		!strings.Contains(rec.Header().Get("Location"), "iss=https%3A%2F%2Fconsole.example.test") {
		t.Errorf("Location %q", rec.Header().Get("Location"))
	}
	if c := cookieIn(rec, authzCookie); c == nil || c.MaxAge >= 0 {
		t.Errorf("the request cookie is not cleared: %v", c)
	}
	if b.cookies[authzCookie] != nil {
		t.Error("the browser still holds the request cookie")
	}
	if n := e.count("oauth_requests"); n != 0 {
		t.Errorf("%d pending rows left", n)
	}
	now := e.clock.Now()
	var grantID, uri, challenge, nonce, expires string
	var used *string
	if err := e.store.db.QueryRow(`SELECT grant_id, redirect_uri, code_challenge, nonce, expires_at, used_at FROM oauth_codes WHERE code_hash = ?`, hashToken(code)).
		Scan(&grantID, &uri, &challenge, &nonce, &expires, &used); err != nil {
		t.Fatalf("no code row by its hash: %v", err)
	}
	if uri != hatchCallback || challenge != testChallenge || nonce != "n-0S6_WzA2Mj" || expires != ts(now.Add(60*time.Second)) || used != nil {
		t.Errorf("code row: %s %s %s %s %v", uri, challenge, nonce, expires, used)
	}
	if n := e.count("oauth_codes"); n != 1 {
		t.Errorf("%d codes", n)
	}
	var raw int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM oauth_codes WHERE code_hash = ?`, code).Scan(&raw); err != nil || raw != 0 {
		t.Error("the code itself is stored")
	}
	if n := e.count("oauth_grants"); n != 1 {
		t.Fatalf("%d grants", n)
	}
	var gClient, gScope, authTime, created, lastUsed string
	var acct int64
	var revoked *string
	if err := e.store.db.QueryRow(`SELECT client_id, account_id, scope, auth_time, created_at, last_used_at, revoked_at FROM oauth_grants WHERE id = ?`, grantID).
		Scan(&gClient, &acct, &gScope, &authTime, &created, &lastUsed, &revoked); err != nil {
		t.Fatal(err)
	}
	if gClient != "hatch" || acct != e.acct || gScope != "openid email profile hatchyard:team" || authTime != ts(signedInAt) ||
		created != ts(now) || lastUsed != ts(now) || revoked != nil || len(grantID) != 32 {
		t.Errorf("grant: %s %s %d %q %s %s %s %v", grantID, gClient, acct, gScope, authTime, created, lastUsed, revoked)
	}
	if got := e.auditRows("oauth_code_issued"); len(got) != 1 || got[0] != "client hatch" {
		t.Errorf("audit %v", got)
	}
}

func TestAuthorizeAlreadySignedInThroughSSO(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.ssoOnly("192.0.2.15")
	rec := b.do("GET", authorizeQuery(nil), nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/oauth/continue" {
		t.Fatalf("authorize: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	q := clientAnswer(t, b.do("GET", "/oauth/continue", nil))
	if q.Get("code") == "" || q.Get("state") != testState {
		t.Fatalf("answer %v", q)
	}
	// Still only the SSO cookie: no sign-in page was ever drawn.
	if b.cookies[sessionCookie] != nil {
		t.Error("the flow signed the browser in again")
	}
}

func TestPromptNone(t *testing.T) {
	e := newOIDCEnv(t)
	none := func(q url.Values) { q.Set("prompt", "none") }
	q := clientAnswer(t, e.browser("192.0.2.16").do("GET", authorizeQuery(none), nil))
	if q.Get("error") != "login_required" || q.Get("state") != testState || q.Has("code") {
		t.Errorf("signed out: %v", q)
	}
	b := e.ssoOnly("192.0.2.17")
	rec := b.do("GET", authorizeQuery(none), nil)
	q = clientAnswer(t, rec)
	if q.Get("code") == "" || q.Get("state") != testState {
		t.Errorf("signed in: %v", q)
	}
	if n := e.count("oauth_requests"); n != 0 {
		t.Errorf("%d pending rows left", n)
	}
	if n := e.count("oauth_codes"); n != 1 {
		t.Errorf("%d codes", n)
	}
	if b.cookies[authzCookie] != nil {
		t.Error("prompt=none left a request cookie")
	}
}

func TestPromptLoginShowsSignInEvenWhenSignedIn(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.browser("192.0.2.18")
	b.mustSignIn(memberEmail, memberPassword)
	e.clock.Advance(time.Minute)
	rec := b.do("GET", authorizeQuery(func(q url.Values) { q.Set("prompt", "login") }), nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/signin?next=%2Foauth%2Fcontinue" {
		t.Fatalf("authorize: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = b.do("GET", "/signin?next=%2Foauth%2Fcontinue", nil)
	if rec.Code != http.StatusOK || !csrfField.MatchString(rec.Body.String()) {
		t.Fatalf("sign-in page for a signed-in browser: %d", rec.Code)
	}
	// Continuing before signing in again goes back to sign in.
	rec = b.do("GET", "/oauth/continue", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/signin?next=%2Foauth%2Fcontinue" {
		t.Fatalf("continue before a new sign-in: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if n := e.count("oauth_codes"); n != 0 {
		t.Fatalf("%d codes before the new sign-in", n)
	}
	// The form drawn for the signed-in browser posts.
	tok := csrfField.FindStringSubmatch(b.do("GET", "/signin?next=%2Foauth%2Fcontinue", nil).Body.String())[1]
	e.clock.Advance(time.Second)
	rec = b.do("POST", "/signin", url.Values{"csrf": {tok}, "email": {memberEmail}, "password": {memberPassword}, "next": {"/oauth/continue"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/oauth/continue" {
		t.Fatalf("sign in again: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if q := clientAnswer(t, b.do("GET", "/oauth/continue", nil)); q.Get("code") == "" {
		t.Fatalf("no code after signing in again: %v", q)
	}
	var authTime string
	if err := e.store.db.QueryRow(`SELECT auth_time FROM oauth_grants`).Scan(&authTime); err != nil || authTime != ts(e.clock.Now()) {
		t.Errorf("auth_time %q, want the new sign-in %q (%v)", authTime, ts(e.clock.Now()), err)
	}
}

// A browser that came from another site does not send its Strict cookies
// to the sign-in page, so the form carries the pre-sign-in token; posting
// it (now with the Strict session cookie) still works.
func TestPromptLoginFormFromACrossSiteArrival(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.browser("192.0.2.19")
	b.mustSignIn(memberEmail, memberPassword)
	e.clock.Advance(time.Minute)
	b.do("GET", authorizeQuery(func(q url.Values) { q.Set("prompt", "login") }), nil)
	session := b.cookies[sessionCookie]
	delete(b.cookies, sessionCookie)
	tok := b.csrf("/signin?next=%2Foauth%2Fcontinue")
	b.cookies[sessionCookie] = session
	rec := b.do("POST", "/signin", url.Values{"csrf": {tok}, "email": {memberEmail}, "password": {memberPassword}, "next": {"/oauth/continue"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/oauth/continue" {
		t.Fatalf("sign in: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	// Any other form still wants the session's own token.
	session = b.cookies[sessionCookie]
	delete(b.cookies, sessionCookie)
	tok = b.csrf("/signin")
	b.cookies[sessionCookie] = session
	if rec := b.do("POST", "/account/password", url.Values{"csrf": {tok}, "current": {memberPassword}, "new": {"another long password"}}); rec.Code != http.StatusForbidden {
		t.Errorf("a pre-sign-in token on another form: %d", rec.Code)
	}
}

func TestAnotherBrowserCannotFinish(t *testing.T) {
	e := newOIDCEnv(t)
	a := e.browser("192.0.2.20")
	a.do("GET", authorizeQuery(nil), nil)
	aCookie := a.cookies[authzCookie]
	if aCookie == nil {
		t.Fatal("no request cookie")
	}
	b := e.browser("192.0.2.21")
	b.mustSignIn(memberEmail, memberPassword)
	forged, _ := randomToken()
	for name, value := range map[string]string{
		"no cookie":        "",
		"A's request hash": hashToken(aCookie.Value),
		"another value":    forged,
		"short":            "x",
	} {
		delete(b.cookies, authzCookie)
		if value != "" {
			b.cookies[authzCookie] = &http.Cookie{Name: authzCookie, Value: value}
		}
		rec := b.do("GET", "/oauth/continue", nil)
		if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" || !strings.Contains(rec.Body.String(), startAgainMsg) {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Header().Get("Location"))
		}
	}
	if n := e.count("oauth_codes"); n != 0 {
		t.Errorf("%d codes", n)
	}
	if n := e.count("oauth_requests"); n != 1 {
		t.Errorf("A's request is gone: %d rows", n)
	}
}

func TestPendingRequestExpires(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.ssoOnly("192.0.2.22")
	b.do("GET", authorizeQuery(nil), nil)
	e.clock.Advance(15*time.Minute + time.Second)
	rec := b.do("GET", "/oauth/continue", nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), startAgainMsg) {
		t.Fatalf("continue after 15 minutes: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if n := e.count("oauth_codes"); n != 0 {
		t.Errorf("%d codes", n)
	}
}

func TestNewerRequestReplacesOlder(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.ssoOnly("192.0.2.23")
	b.do("GET", authorizeQuery(nil), nil)
	first := b.cookies[authzCookie].Value
	b.do("GET", authorizeQuery(func(q url.Values) { q.Set("state", "the-newer-state") }), nil)
	if n := e.count("oauth_requests"); n != 1 {
		t.Fatalf("%d pending rows, want 1", n)
	}
	if b.cookies[authzCookie].Value == first {
		t.Error("the request cookie did not change")
	}
	if q := clientAnswer(t, b.do("GET", "/oauth/continue", nil)); q.Get("state") != "the-newer-state" {
		t.Errorf("state %q", q.Get("state"))
	}
}

func TestContinueTwiceShowsStartAgain(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.ssoOnly("192.0.2.24")
	authz := func() *http.Cookie {
		b.do("GET", authorizeQuery(nil), nil)
		return b.cookies[authzCookie]
	}()
	clientAnswer(t, b.do("GET", "/oauth/continue", nil))
	// Again, with and without the spent request cookie.
	for _, c := range []*http.Cookie{nil, authz} {
		if c != nil {
			b.cookies[authzCookie] = c
		}
		rec := b.do("GET", "/oauth/continue", nil)
		body := rec.Body.String()
		if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" ||
			!strings.Contains(body, "<title>Start again from the app · Hatchyard</title>") || !strings.Contains(body, startAgainMsg) {
			t.Errorf("continue again: %d %q", rec.Code, rec.Header().Get("Location"))
		}
	}
	if n := e.count("oauth_codes"); n != 1 {
		t.Errorf("%d codes", n)
	}
}

func TestEndedMembershipGetsAccessDenied(t *testing.T) {
	e := newOIDCEnv(t)
	admin := e.browser("192.0.2.25")
	admin.mustSignIn(memberEmail, memberPassword)
	con, conID := joinTeam(t, admin, "con@example.test", "contributor", "30", "192.0.2.26")
	dev, devID := joinTeam(t, admin, "dev@example.test", "developer", "", "192.0.2.27")

	wantLink := html.EscapeString(hatchCallback + "?" + url.Values{"error": {"access_denied"}, "state": {testState}, "iss": {testPublicURL}}.Encode())
	check := func(name string, b *browser) {
		t.Helper()
		rec := b.do("GET", authorizeQuery(nil), nil)
		if rec.Header().Get("Location") != "/oauth/continue" {
			t.Fatalf("%s: authorize %d %q", name, rec.Code, rec.Header().Get("Location"))
		}
		rec = b.do("GET", "/oauth/continue", nil)
		body := rec.Body.String()
		if rec.Code != http.StatusForbidden || rec.Header().Get("Location") != "" || !strings.Contains(body, accessEnded) ||
			!strings.Contains(body, `href="`+wantLink+`"`) || !strings.Contains(body, "Back to Hatch") {
			t.Errorf("%s: %d %q\n%s", name, rec.Code, rec.Header().Get("Location"), body)
		}
		if n := e.count("oauth_codes"); n != 0 {
			t.Errorf("%s: %d codes", name, n)
		}
		if b.cookies[authzCookie] != nil {
			t.Errorf("%s: the request cookie is kept", name)
		}
		// prompt=none says the same to the client, with no page.
		q := clientAnswer(t, b.do("GET", authorizeQuery(func(q url.Values) { q.Set("prompt", "none") }), nil))
		if q.Get("error") != "access_denied" || q.Has("code") {
			t.Errorf("%s with prompt=none: %v", name, q)
		}
	}

	// A contributor past the end date (S12: the end date is moved by SQL).
	if _, err := e.store.db.Exec(`UPDATE memberships SET expires_at = ? WHERE account_id = ?`, ts(e.clock.Now().Add(-time.Second)), conID); err != nil {
		t.Fatal(err)
	}
	check("contributor past the end date", con)

	// A removed member. RemoveMember ends the account's sessions, so it
	// signs in again first.
	if _, err := e.store.RemoveMember(teamOf(t, e.testEnv, e.acct), devID, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	dev.cookies = map[string]*http.Cookie{}
	rec := dev.signIn("dev@example.test", "a long test password")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("removed member signs in: %d", rec.Code)
	}
	check("removed member", dev)
	if n := e.count("oauth_grants"); n != 0 {
		t.Errorf("%d grants", n)
	}
}

func TestSignInPageAllowsTheClientOriginInFormAction(t *testing.T) {
	e := newOIDCEnv(t)
	plain := e.browser("192.0.2.28")
	if got := plain.do("GET", "/signin?next=%2Foauth%2Fcontinue", nil).Header().Get("Content-Security-Policy"); got != csp {
		t.Errorf("without a pending request: %q", got)
	}
	b := e.browser("192.0.2.29")
	b.do("GET", authorizeQuery(nil), nil)
	want := cspWith(hatchOrigin)
	if want != "default-src 'self'; script-src 'self'; frame-ancestors 'none'; form-action 'self' https://hatch.example.test; base-uri 'none'" {
		t.Fatalf("cspWith: %q", want)
	}
	rec := b.do("GET", "/signin?next=%2Foauth%2Fcontinue", nil)
	if got := rec.Header().Get("Content-Security-Policy"); got != want {
		t.Errorf("sign-in page with a pending request: %q", got)
	}
	tok := csrfField.FindStringSubmatch(rec.Body.String())[1]
	rec = b.do("POST", "/signin", url.Values{"csrf": {tok}, "email": {memberEmail}, "password": {"a wrong password"}, "next": {"/oauth/continue"}})
	if got := rec.Header().Get("Content-Security-Policy"); rec.Code != http.StatusUnauthorized || got != want {
		t.Errorf("a wrong password with a pending request: %d %q", rec.Code, got)
	}
	rec = b.do("POST", "/signin", url.Values{"csrf": {tok}, "email": {memberEmail}, "password": {memberPassword}, "next": {"/oauth/continue"}})
	if got := rec.Header().Get("Content-Security-Policy"); got != want {
		t.Errorf("the sign-in that goes on to the client: %q", got)
	}
	if got := b.do("GET", "/oauth/continue", nil).Header().Get("Content-Security-Policy"); got != want {
		t.Errorf("continue: %q", got)
	}
}

func TestNoOpenRedirectFromQuery(t *testing.T) {
	e := newOIDCEnv(t)
	signedIn := e.browser("192.0.2.30")
	signedIn.mustSignIn(memberEmail, memberPassword)
	anon := e.browser("192.0.2.31")
	pending := e.ssoOnly("192.0.2.32")
	pending.do("GET", authorizeQuery(nil), nil)
	locs := []string{}
	ask := func(b *browser, path string) {
		t.Helper()
		rec := b.do("GET", path, nil)
		locs = append(locs, rec.Header().Get("Location"))
	}
	for _, b := range []*browser{signedIn, anon} {
		ask(b, "/signin?next=https://evil.example.net")
		ask(b, "/signin?next=//evil.example.net")
		ask(b, "/signin?next=/%2F/evil.example.net")
		ask(b, "/oauth/continue?redirect_uri=https://evil.example.net")
		ask(b, authorizeQuery(func(q url.Values) { q.Set("redirect_uri", "https://evil.example.net/cb") }))
		ask(b, authorizeQuery(func(q url.Values) { q.Set("redirect_uri", "https://evil.example.net/cb"); q.Set("prompt", "none") }))
	}
	ask(pending, "/oauth/continue?redirect_uri=https://evil.example.net&state=x")
	if !strings.HasPrefix(locs[len(locs)-1], hatchCallback+"?code=") {
		t.Errorf("the pending request did not finish at the registered address: %q", locs[len(locs)-1])
	}
	for _, loc := range locs {
		ok := loc == "" || strings.HasPrefix(loc, hatchCallback+"?") || strings.HasPrefix(loc, testPublicURL+"/") ||
			(strings.HasPrefix(loc, "/") && !strings.HasPrefix(loc, "//") && !strings.HasPrefix(loc, "/\\"))
		if !ok || strings.Contains(loc, "evil.example.net") {
			t.Errorf("Location %q leaves the console and the registered address", loc)
		}
	}
}

func TestAuthorizeQueryNotLogged(t *testing.T) {
	e := newOIDCEnv(t)
	const state = "a-state-value-the-log-must-not-hold"
	b := e.ssoOnly("192.0.2.33")
	b.do("GET", authorizeQuery(func(q url.Values) { q.Set("state", state) }), nil)
	b.do("GET", "/oauth/continue", nil)
	if strings.Contains(e.log.String(), state) || strings.Contains(e.log.String(), testChallenge) {
		t.Error("the log holds the authorize request's state or code_challenge")
	}
	if !strings.Contains(e.log.String(), "/oauth/authorize") {
		t.Error("the authorize request is not in the access log at all")
	}
}

func TestPruneRemovesExpiredRequestsAndCodes(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.ssoOnly("192.0.2.34")
	code := e.mustCode(b, nil).Get("code") // a code, 60 seconds
	b.do("GET", authorizeQuery(nil), nil)  // a pending request, 15 minutes
	// codeGrant is the live grant a second use of the code would revoke
	// (Task 5): found through the code's hash alone.
	codeGrant := func() string {
		t.Helper()
		var id string
		err := e.store.db.QueryRow(`SELECT g.id FROM oauth_codes c JOIN oauth_grants g ON g.id = c.grant_id
			WHERE c.code_hash = ? AND g.revoked_at IS NULL`, hashToken(code)).Scan(&id)
		if err != nil {
			return ""
		}
		return id
	}
	e.clock.Advance(61 * time.Second)
	if err := e.srv.PruneSessions(); err != nil {
		t.Fatal(err)
	}
	if e.count("oauth_codes") != 1 || e.count("oauth_requests") != 1 || codeGrant() == "" {
		t.Errorf("after 61s: codes %d requests %d", e.count("oauth_codes"), e.count("oauth_requests"))
	}
	// The 1-minute tick drops the expired request; the hourly sweep keeps
	// the code: two hours after issue a reuse still finds its grant.
	e.clock.Advance(2 * time.Hour)
	if err := e.srv.PruneAuthRequests(); err != nil {
		t.Fatal(err)
	}
	if e.count("oauth_requests") != 0 {
		t.Errorf("after the minute tick: %d requests", e.count("oauth_requests"))
	}
	if err := e.srv.PruneSessions(); err != nil {
		t.Fatal(err)
	}
	if codeGrant() == "" {
		t.Error("two hours after issue the code no longer leads to its grant")
	}
	// A day after it expired, the code row goes, and with it the grant,
	// which never got a token (Task 4 M4).
	e.clock.Advance(codeKeep)
	if err := e.srv.PruneSessions(); err != nil {
		t.Fatal(err)
	}
	if e.count("oauth_codes") != 0 || e.count("oauth_grants") != 0 {
		t.Errorf("after a day: codes %d grants %d", e.count("oauth_codes"), e.count("oauth_grants"))
	}
}

func TestAuthorizeLimitedPerAddress(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.browser("192.0.2.35")
	for i := 0; i < authorizePerMinute; i++ {
		if rec := b.do("GET", authorizeQuery(nil), nil); rec.Code != http.StatusSeeOther {
			t.Fatalf("request %d: %d", i+1, rec.Code)
		}
	}
	rows := e.count("oauth_requests")
	rec := b.do("GET", authorizeQuery(nil), nil)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Location") != "" || rec.Header().Get("Retry-After") == "" ||
		!strings.Contains(rec.Body.String(), "Too many sign-in attempts from this network. Wait a minute and try again.") {
		t.Errorf("over the limit: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if cookieIn(rec, authzCookie) != nil || e.count("oauth_requests") != rows {
		t.Error("a refused request stored a row or set a cookie")
	}
	if rec := e.browser("192.0.2.36").do("GET", authorizeQuery(nil), nil); rec.Code != http.StatusSeeOther {
		t.Errorf("another address: %d", rec.Code)
	}
	e.clock.Advance(time.Minute + time.Second)
	if rec := b.do("GET", authorizeQuery(nil), nil); rec.Code != http.StatusSeeOther {
		t.Errorf("a minute later: %d", rec.Code)
	}
}

// Of two continues racing on one request, only one gets a code.
func TestIssueCodeOnlyOncePerRequest(t *testing.T) {
	e := newOIDCEnv(t)
	now := e.clock.Now()
	req := authRequest{IDHash: hashToken("request"), ClientID: "hatch", RedirectURI: hatchCallback, State: testState,
		CodeChallenge: testChallenge, Scope: "openid", CreatedAt: now, ExpiresAt: now.Add(authRequestLife)}
	if err := e.store.PutAuthRequest("", req); err != nil {
		t.Fatal(err)
	}
	got, err := e.store.AuthRequest(req.IDHash, now)
	if err != nil || got.State != testState || got.ClientID != "hatch" || !got.ExpiresAt.Equal(req.ExpiresAt) {
		t.Fatalf("AuthRequest: %+v %v", got, err)
	}
	if _, err := e.store.AuthRequest(req.IDHash, req.ExpiresAt); err != ErrNotFound {
		t.Errorf("an expired request: %v", err)
	}
	g := grant{ID: strings.Repeat("a", 32), ClientID: "hatch", AccountID: e.acct, Scope: "openid", AuthTime: now, CreatedAt: now, LastUsedAt: now}
	if err := e.store.IssueCode(req.IDHash, g, hashToken("code one"), now.Add(codeLife)); err != nil {
		t.Fatal(err)
	}
	g.ID = strings.Repeat("b", 32)
	if err := e.store.IssueCode(req.IDHash, g, hashToken("code two"), now.Add(codeLife)); err != ErrNotFound {
		t.Errorf("a second code for one request: %v", err)
	}
	if e.count("oauth_codes") != 1 || e.count("oauth_grants") != 1 {
		t.Errorf("codes %d grants %d", e.count("oauth_codes"), e.count("oauth_grants"))
	}
}

func TestSendBackToClient(t *testing.T) {
	e := newOIDCEnv(t)
	now := e.clock.Now()
	h := e.srv.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.srv.sendBackToClient(w, r, stateOf(r).session)
	}))
	for _, c := range []struct{ client, want string }{
		{"hatch", oidcHatch.AfterSignupURI},
		{"", "/"},
		{"gone", "/"},
	} {
		id, _ := randomToken()
		if err := e.store.CreateSession(NewSession{IDHash: hashToken(id), CSRF: "x", ReturnClient: c.client, AccountID: e.acct, At: now}); err != nil {
			t.Fatal(err)
		}
		for i, want := range []string{c.want, "/"} { // read once
			rec := askWith(h, "GET", "/billing/return", &http.Cookie{Name: sessionCookie, Value: id})
			if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != want {
				t.Errorf("client %q, call %d: %d %q, want %q", c.client, i+1, rec.Code, rec.Header().Get("Location"), want)
			}
		}
	}
	if got := e.srv.planGate(nil, &reqState{}); got != "" {
		t.Errorf("planGate = %q, want \"\" until billing fills it in", got)
	}
}
