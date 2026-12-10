package console

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"

	"github.com/hatch-work/hatchyard/internal/oidc"
)

// hatchLogout is the Hatch fixture's one registered sign-out address.
const hatchLogout = "https://hatch.example.test/"

// Sentences of the sign-out pages.
const (
	signedOutMsg  = "You're signed out."
	stillInMsg    = "You're still signed in to Hatchyard."
	signedOutOfIn = "You're signed out of Hatch. You're still signed in to Hatchyard."
)

// hintFor is an ID token from this console for account, as client aud,
// issued now and already expired (a hint may be expired, OIDC
// RP-Initiated Logout §2).
func (e *oidcEnv) hintFor(account int64, aud string) string {
	e.t.Helper()
	return e.hintIssued(account, aud, e.clock.Now())
}

// hintIssued is hintFor issued at iat, expired a second later.
func (e *oidcEnv) hintIssued(account int64, aud string, iat time.Time) string {
	e.t.Helper()
	tok, err := e.srv.keys.Sign(oidc.IDClaims{
		Issuer: e.srv.publicURL, Subject: strconv.FormatInt(account, 10), Audience: aud, AuthorizedParty: aud,
		Expiry: iat.Add(time.Second).Unix(), IssuedAt: iat.Unix(), AuthTime: iat.Unix(),
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return tok
}

// forgedHint is a well-formed token for the member signed by a key that is
// not ours, under our current key's kid.
func (e *oidcEnv) forgedHint() string {
	e.t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		e.t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: priv, KeyID: e.srv.keys.Current().KID}},
		(&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		e.t.Fatal(err)
	}
	payload, _ := json.Marshal(oidc.IDClaims{Issuer: e.srv.publicURL, Subject: strconv.FormatInt(e.acct, 10), Audience: "hatch", AuthorizedParty: "hatch",
		Expiry: e.clock.Now().Add(time.Hour).Unix(), IssuedAt: e.clock.Now().Unix(), AuthTime: e.clock.Now().Unix()})
	obj, err := signer.Sign(payload)
	if err != nil {
		e.t.Fatal(err)
	}
	tok, err := obj.CompactSerialize()
	if err != nil {
		e.t.Fatal(err)
	}
	return tok
}

// logoutQuery is /oauth/logout as Hatch sends it, changed by mod.
func (e *oidcEnv) logoutQuery(mod func(url.Values)) string {
	e.t.Helper()
	q := url.Values{
		"id_token_hint":            {e.hintFor(e.acct, "hatch")},
		"client_id":                {"hatch"},
		"post_logout_redirect_uri": {hatchLogout},
		"state":                    {"s1"},
	}
	if mod != nil {
		mod(q)
	}
	return "/oauth/logout?" + q.Encode()
}

func (e *oidcEnv) sessions() int {
	e.t.Helper()
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM sessions WHERE account_id = ?`, e.acct).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// clearsBoth reports whether rec cleared both session cookies.
func clearsBoth(rec *httptest.ResponseRecorder) bool {
	n := 0
	for _, c := range rec.Result().Cookies() {
		if (c.Name == sessionCookie || c.Name == ssoCookie) && c.MaxAge < 0 {
			n++
		}
	}
	return n == 2
}

func TestLogoutEndsSessionAndReturns(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.ssoOnly("192.0.2.70")
	sso := b.cookies[ssoCookie]
	if e.sessions() != 1 {
		t.Fatalf("%d sessions before", e.sessions())
	}
	rec := b.do("GET", e.logoutQuery(nil), nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != hatchLogout+"?state=s1" {
		t.Fatalf("logout: %d %q: %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Errorf("the redirect has a body: %s", rec.Body.String())
	}
	if !clearsBoth(rec) {
		t.Errorf("both cookies are not cleared: %v", rec.Result().Cookies())
	}
	if n := e.sessions(); n != 0 {
		t.Errorf("%d sessions left", n)
	}
	if got := askWith(reportAccount(e.srv), "GET", "/oauth/authorize", sso).Body.String(); got != "none" {
		t.Errorf("the old sign-in cookie still finds %q", got)
	}
	if rows := e.auditRows("signout"); len(rows) != 1 {
		t.Errorf("audit rows: %v", rows)
	}
	// Signing out of the console is not signing out of the app: the
	// client revokes its own grant (/api/oauth/revoke), so its grants stay.

	// A browser that still holds the Strict cookie too is signed out the same way.
	b2 := e.browser("192.0.2.71")
	b2.mustSignIn(memberEmail, memberPassword)
	rec = b2.do("GET", e.logoutQuery(func(q url.Values) { q.Del("state") }), nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != hatchLogout || !clearsBoth(rec) {
		t.Fatalf("logout without state: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if b2.signedIn() {
		t.Error("still signed in to the console")
	}
}

func TestLogoutPassesStateUnchanged(t *testing.T) {
	e := newOIDCEnv(t)
	const state = "a/b+c=d&e~f"
	b := e.ssoOnly("192.0.2.72")
	rec := b.do("GET", e.logoutQuery(func(q url.Values) { q.Set("state", state) }), nil)
	loc, err := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || err != nil || loc.Query().Get("state") != state || loc.Scheme+"://"+loc.Host+loc.Path != hatchLogout {
		t.Fatalf("logout: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestLogoutHintNamesTheClient(t *testing.T) {
	// OIDC lets the client leave out client_id when it sends a hint.
	e := newOIDCEnv(t)
	b := e.ssoOnly("192.0.2.73")
	rec := b.do("GET", e.logoutQuery(func(q url.Values) { q.Del("client_id") }), nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != hatchLogout+"?state=s1" || e.sessions() != 0 {
		t.Fatalf("logout without client_id: %d %q, %d sessions", rec.Code, rec.Header().Get("Location"), e.sessions())
	}
}

func TestLogoutUnknownAddressShowsPage(t *testing.T) {
	e := newOIDCEnv(t)
	other := oidcHatch
	other.ID, other.Name, other.LogoutURIs = "other", "Other", []string{"https://other.example.test/"}
	e.addClient(other)
	for name, mod := range map[string]func(url.Values){
		"missing":          func(q url.Values) { q.Del("post_logout_redirect_uri") },
		"unregistered":     func(q url.Values) { q.Set("post_logout_redirect_uri", "https://evil.example.com/") },
		"no trailing /":    func(q url.Values) { q.Set("post_logout_redirect_uri", "https://hatch.example.test") },
		"extra path":       func(q url.Values) { q.Set("post_logout_redirect_uri", hatchLogout+"x") },
		"with a query":     func(q url.Values) { q.Set("post_logout_redirect_uri", hatchLogout+"?next=https://evil.example.com/") },
		"upper case":       func(q url.Values) { q.Set("post_logout_redirect_uri", "https://HATCH.example.test/") },
		"another client's": func(q url.Values) { q.Set("post_logout_redirect_uri", "https://other.example.test/") },
		"twice":            func(q url.Values) { q.Add("post_logout_redirect_uri", hatchLogout) },
		"sign-in callback": func(q url.Values) { q.Set("post_logout_redirect_uri", hatchCallback) },
	} {
		b := e.ssoOnly("192.0.2.74")
		rec := b.do("GET", e.logoutQuery(mod), nil)
		body := plainText(rec.Body.String())
		if rec.Code != http.StatusOK || rec.Header().Get("Location") != "" || !strings.Contains(body, signedOutMsg) {
			t.Errorf("%s: %d %q: %s", name, rec.Code, rec.Header().Get("Location"), body)
		}
		if strings.Contains(rec.Body.String(), "evil.example.com") || strings.Contains(rec.Body.String(), "other.example.test") {
			t.Errorf("%s: the page links to the address asked for", name)
		}
		// The hint was good, so the session ended all the same.
		if !clearsBoth(rec) || e.sessions() != 0 {
			t.Errorf("%s: the session was not ended (%d left)", name, e.sessions())
		}
	}

	// An unknown or turned-off client, signed out already: the same page.
	if err := e.store.SetClientDisabled("other", true, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(url.Values){
		"unknown client": func(q url.Values) { q.Set("client_id", "nope") },
		"disabled client": func(q url.Values) {
			q.Set("client_id", "other")
			q.Set("post_logout_redirect_uri", "https://other.example.test/")
		},
		"no client":     func(q url.Values) { q.Del("client_id"); q.Del("id_token_hint") },
		"bad client id": func(q url.Values) { q.Set("client_id", "../hatch") },
	} {
		b := e.browser("192.0.2.75")
		rec := b.do("GET", e.logoutQuery(mod), nil)
		body := plainText(rec.Body.String())
		if rec.Code != http.StatusOK || rec.Header().Get("Location") != "" || !strings.Contains(body, signedOutMsg) {
			t.Errorf("%s: %d %q: %s", name, rec.Code, rec.Header().Get("Location"), body)
		}
	}
}

func TestLogoutWithoutMatchingHintKeepsSession(t *testing.T) {
	e := newOIDCEnv(t)
	stranger := e.addAccount("stranger@example.test", "another long password", false)
	other := oidcHatch
	other.ID, other.Name, other.LogoutURIs = "other", "Other", []string{"https://other.example.test/"}
	e.addClient(other)
	cases := map[string]func(url.Values){
		"no hint":             func(q url.Values) { q.Del("id_token_hint") },
		"another account":     func(q url.Values) { q.Set("id_token_hint", e.hintFor(stranger, "hatch")) },
		"forged":              func(q url.Values) { q.Set("id_token_hint", e.forgedHint()) },
		"not a token":         func(q url.Values) { q.Set("id_token_hint", "not.a.token") },
		"another client's":    func(q url.Values) { q.Set("id_token_hint", e.hintFor(e.acct, "other")) },
		"two hints":           func(q url.Values) { q.Add("id_token_hint", e.hintFor(e.acct, "hatch")) },
		"another issuer":      func(q url.Values) { q.Set("id_token_hint", e.hintWithIssuer("https://evil.example.com")) },
		"hint too long":       func(q url.Values) { q.Set("id_token_hint", strings.Repeat("a", 9000)) },
		"truncated signature": func(q url.Values) { h := q.Get("id_token_hint"); q.Set("id_token_hint", h[:len(h)-4]) },
	}
	for name, mod := range cases {
		b := e.ssoOnly("192.0.2.76")
		before := e.sessions()
		rec := b.do("GET", e.logoutQuery(mod), nil)
		body := plainText(rec.Body.String())
		if rec.Code != http.StatusOK || rec.Header().Get("Location") != "" {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Header().Get("Location"))
			continue
		}
		if !strings.Contains(body, signedOutOfIn) {
			t.Errorf("%s: page says %q", name, body)
		}
		if e.sessions() != before {
			t.Errorf("%s: a session was ended", name)
		}
		for _, c := range rec.Result().Cookies() {
			if (c.Name == sessionCookie || c.Name == ssoCookie) && c.MaxAge < 0 {
				t.Errorf("%s: %s cleared", name, c.Name)
			}
		}
		// A plain link back to the registered address, with the state.
		if !strings.Contains(rec.Body.String(), `href="`+hatchLogout+`?state=s1"`) {
			t.Errorf("%s: no link back to Hatch: %s", name, rec.Body.String())
		}
		// The page needs no inline style or script.
		if strings.Contains(rec.Body.String(), "<script") || strings.Contains(rec.Body.String(), "style=") {
			t.Errorf("%s: inline script or style", name)
		}
		// The Sign out form posts to /signout with this session's CSRF token.
		m := csrfField.FindStringSubmatch(rec.Body.String())
		if m == nil || !strings.Contains(rec.Body.String(), `action="/signout"`) {
			t.Fatalf("%s: no Sign out form: %s", name, rec.Body.String())
		}
		if !b.signedInSSO() {
			t.Errorf("%s: no longer signed in", name)
		}
	}

	// The Sign out form works from the page, with the Strict cookie a
	// same-site post carries.
	b := e.browser("192.0.2.77")
	b.mustSignIn(memberEmail, memberPassword)
	strict := b.cookies[sessionCookie]
	delete(b.cookies, sessionCookie)
	delete(b.cookies, csrfCookie)
	rec := b.do("GET", e.logoutQuery(func(q url.Values) { q.Del("id_token_hint") }), nil)
	m := csrfField.FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatalf("no csrf: %s", rec.Body.String())
	}
	n := e.sessions()
	b.cookies[sessionCookie] = strict
	rec = b.do("POST", "/signout", url.Values{"csrf": {m[1]}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/signin" || !clearsBoth(rec) || e.sessions() != n-1 {
		t.Fatalf("sign out from the page: %d %q, %d sessions (was %d)", rec.Code, rec.Header().Get("Location"), e.sessions(), n)
	}

	// Without a registered address there is no link; an unknown client
	// names no app.
	b = e.ssoOnly("192.0.2.78")
	rec = b.do("GET", e.logoutQuery(func(q url.Values) {
		q.Del("id_token_hint")
		q.Set("post_logout_redirect_uri", "https://evil.example.com/")
	}), nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "evil.example.com") || strings.Contains(rec.Body.String(), "hatch.example.test") ||
		!strings.Contains(plainText(rec.Body.String()), signedOutOfIn) {
		t.Errorf("unregistered address: %d %s", rec.Code, rec.Body.String())
	}
	rec = b.do("GET", e.logoutQuery(func(q url.Values) { q.Set("client_id", "nope") }), nil)
	body := plainText(rec.Body.String())
	if rec.Code != http.StatusOK || !strings.Contains(body, stillInMsg) || strings.Contains(body, "signed out of") || strings.Contains(rec.Body.String(), "hatch.example.test") {
		t.Errorf("unknown client: %d %s", rec.Code, body)
	}
}

// signedInSSO reports whether the browser's sign-in cookie still finds a
// session.
func (b *browser) signedInSSO() bool {
	b.e.t.Helper()
	return askWith(reportAccount(b.e.srv), "GET", "/oauth/authorize", b.cookies[ssoCookie]).Body.String() != "none"
}

// hintWithIssuer is the member's hint for Hatch signed by our key but
// naming another issuer.
func (e *oidcEnv) hintWithIssuer(iss string) string {
	e.t.Helper()
	tok, err := e.srv.keys.Sign(oidc.IDClaims{Issuer: iss, Subject: strconv.FormatInt(e.acct, 10), Audience: "hatch", AuthorizedParty: "hatch",
		Expiry: e.clock.Now().Add(time.Hour).Unix(), IssuedAt: e.clock.Now().Unix(), AuthTime: e.clock.Now().Unix()})
	if err != nil {
		e.t.Fatal(err)
	}
	return tok
}

func TestLogoutSignedOutGoesBack(t *testing.T) {
	// Nothing to end: a browser already signed out goes back to a
	// registered address, and only to one.
	e := newOIDCEnv(t)
	b := e.browser("192.0.2.79")
	rec := b.do("GET", e.logoutQuery(func(q url.Values) { q.Del("id_token_hint") }), nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != hatchLogout+"?state=s1" {
		t.Fatalf("signed out: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestLogoutOnlyGet(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.ssoOnly("192.0.2.81")
	rec := b.do("HEAD", e.logoutQuery(nil), nil)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("HEAD: %d %q", rec.Code, rec.Header().Get("Allow"))
	}
	if e.sessions() != 1 {
		t.Error("HEAD ended the session")
	}
	// A cross-site form cannot post here either: the route is GET only.
	rec = b.do("POST", "/oauth/logout", url.Values{"id_token_hint": {e.hintFor(e.acct, "hatch")}, "client_id": {"hatch"}})
	if rec.Code == http.StatusSeeOther || e.sessions() != 1 {
		t.Fatalf("POST: %d, %d sessions", rec.Code, e.sessions())
	}
}

func TestLogoutHintNotLogged(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.ssoOnly("192.0.2.82")
	hint := e.hintFor(e.acct, "hatch")
	b.do("GET", e.logoutQuery(func(q url.Values) { q.Set("id_token_hint", hint); q.Set("state", "a-logout-state-not-to-log") }), nil)
	if strings.Contains(e.log.String(), hint) || strings.Contains(e.log.String(), "a-logout-state-not-to-log") {
		t.Error("the log holds the hint or the state")
	}
}

func TestLogoutHintFromBeforeTheSessionKeepsIt(t *testing.T) {
	// A token issued for an earlier session never ends a later one; a
	// minute's slack is allowed.
	e := newOIDCEnv(t)
	b := e.ssoOnly("192.0.2.84")
	created := e.clock.Now() // the fake clock has not moved since sign-in
	old := e.hintIssued(e.acct, "hatch", created.Add(-61*time.Second))
	rec := b.do("GET", e.logoutQuery(func(q url.Values) { q.Set("id_token_hint", old) }), nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Location") != "" || !strings.Contains(plainText(rec.Body.String()), signedOutOfIn) {
		t.Fatalf("an older hint: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if e.sessions() != 1 || !b.signedInSSO() {
		t.Fatal("an older hint ended the session")
	}
	slack := e.hintIssued(e.acct, "hatch", created.Add(-59*time.Second))
	rec = b.do("GET", e.logoutQuery(func(q url.Values) { q.Set("id_token_hint", slack) }), nil)
	if rec.Code != http.StatusSeeOther || e.sessions() != 0 {
		t.Fatalf("a hint within the slack: %d, %d sessions", rec.Code, e.sessions())
	}
}

func TestLogoutLimitedPerAddress(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.ssoOnly("192.0.2.85")
	for i := 0; i < authorizePerMinute; i++ {
		if rec := b.do("GET", e.logoutQuery(func(q url.Values) { q.Del("id_token_hint") }), nil); rec.Code != http.StatusOK {
			t.Fatalf("request %d: %d", i+1, rec.Code)
		}
	}
	rec := b.do("GET", e.logoutQuery(nil), nil)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Location") != "" || rec.Header().Get("Retry-After") == "" ||
		!strings.Contains(rec.Body.String(), "Too many sign-in attempts from this network. Wait a minute and try again.") {
		t.Fatalf("over the limit: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if e.sessions() != 1 || clearsBoth(rec) {
		t.Fatal("a refused request ended the session")
	}
	// The bucket is the one authorize uses.
	if rec := b.do("GET", authorizeQuery(nil), nil); rec.Code != http.StatusTooManyRequests {
		t.Errorf("authorize after the logout limit: %d", rec.Code)
	}
	if rec := e.browser("192.0.2.86").do("GET", e.logoutQuery(nil), nil); rec.Code == http.StatusTooManyRequests {
		t.Errorf("another address: %d", rec.Code)
	}
	e.clock.Advance(time.Minute + time.Second)
	if rec := b.do("GET", e.logoutQuery(nil), nil); rec.Code != http.StatusSeeOther || e.sessions() != 0 {
		t.Errorf("a minute later: %d, %d sessions", rec.Code, e.sessions())
	}
}
