package console

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/oidc"
)

// The token endpoint fixture: Hatch with its secret, and a member signed
// in in one browser, ready to reach a code.
const (
	// testVerifier is RFC 7636 appendix B's verifier for testChallenge.
	testVerifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	testNonce    = "n-0S6_WzA2Mj"
	tokenAddr    = "198.51.100.20"
)

type tokenEnv struct {
	*oidcEnv
	secret string
	b      *browser
	// signedInAt is when b signed in: the ID token's auth_time.
	signedInAt time.Time
}

func newTokenEnv(t *testing.T) *tokenEnv {
	t.Helper()
	e := newEnv(t, "")
	secret := e.addClient(oidcHatch)
	acct := e.addAccount(memberEmail, memberPassword, false)
	te := &tokenEnv{oidcEnv: &oidcEnv{testEnv: e, acct: acct}, secret: secret}
	te.signedInAt = e.clock.Now()
	te.b = e.browser("192.0.2.40")
	te.b.mustSignIn(memberEmail, memberPassword)
	return te
}

// code is a fresh code for the signed-in member.
func (e *tokenEnv) code() string {
	e.t.Helper()
	return e.mustCode(e.b, nil).Get("code")
}

// postToken posts form to the token endpoint from tokenAddr, with HTTP
// Basic id and secret unless both are empty.
func (e *testEnv) postToken(form url.Values, id, secret string) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.postTokenFrom(tokenAddr, "application/x-www-form-urlencoded", form.Encode(), id, secret)
}

func (e *testEnv) postTokenFrom(addr, ctype, body, id, secret string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest("POST", testPublicURL+"/api/oauth/token", strings.NewReader(body))
	req.RemoteAddr = addr + ":40000"
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if id != "" || secret != "" {
		req.SetBasicAuth(url.QueryEscape(id), url.QueryEscape(secret))
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

// codeForm is a good authorization_code exchange of code.
func codeForm(code string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {hatchCallback}, "code_verifier": {testVerifier}}
}

// wantOAuthError checks an error answer: status, exactly {"error":code},
// JSON, and never cached.
func wantOAuthError(t *testing.T, name string, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rec.Code != status || rec.Body.String() != `{"error":"`+code+`"}` {
		t.Errorf("%s: %d %s, want %d %s", name, rec.Code, rec.Body.String(), status, code)
	}
	h := rec.Header()
	if h.Get("Content-Type") != "application/json" || h.Get("Cache-Control") != "no-store" || h.Get("Pragma") != "no-cache" {
		t.Errorf("%s: headers %v", name, h)
	}
	if got := h.Get("WWW-Authenticate"); (code == "invalid_client") != (got == `Basic realm="hatchyard"`) {
		t.Errorf("%s: WWW-Authenticate %q", name, got)
	}
}

type tokenBody struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	Scope        string `json:"scope"`
}

func mustTokens(t *testing.T, rec *httptest.ResponseRecorder) tokenBody {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("token: %d %s", rec.Code, rec.Body.String())
	}
	var tb tokenBody
	if err := json.Unmarshal(rec.Body.Bytes(), &tb); err != nil {
		t.Fatal(err)
	}
	return tb
}

// idClaims verifies raw against the console's own key set and returns its
// claims as a map, so a missing key and a null one differ.
func (e *testEnv) idClaims(raw string) map[string]any {
	e.t.Helper()
	jwks := httptest.NewRecorder()
	e.h.ServeHTTP(jwks, httptest.NewRequest("GET", testPublicURL+"/api/oauth/jwks", nil))
	if _, err := oidc.VerifyIDToken(raw, jwks.Body.Bytes()); err != nil {
		e.t.Fatalf("the ID token does not verify: %v", err)
	}
	payload, err := decodeJWTPart(strings.Split(raw, ".")[1])
	if err != nil {
		e.t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		e.t.Fatal(err)
	}
	return m
}

func (e *testEnv) grantRevoked(t *testing.T) bool {
	t.Helper()
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM oauth_grants WHERE revoked_at IS NOT NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

func (e *testEnv) audited(t *testing.T, action string) int {
	t.Helper()
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE action = ?`, action).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCodeExchangeReturnsTokens(t *testing.T) {
	e := newTokenEnv(t)
	e.clock.Advance(7 * time.Second) // so auth_time and iat differ
	code := e.code()
	rec := e.postToken(codeForm(code), "hatch", e.secret)
	tb := mustTokens(t, rec)
	if h := rec.Header(); h.Get("Cache-Control") != "no-store" || h.Get("Pragma") != "no-cache" || h.Get("Content-Type") != "application/json" {
		t.Errorf("headers %v", h)
	}
	if tb.TokenType != "Bearer" || tb.ExpiresIn != 900 || tb.Scope != "openid email profile hatchyard:team" ||
		!strings.HasPrefix(tb.AccessToken, "hya_") || len(tb.AccessToken) != 47 ||
		!strings.HasPrefix(tb.RefreshToken, "hyr_") || len(tb.RefreshToken) != 47 || tb.IDToken == "" {
		t.Fatalf("answer %+v", tb)
	}
	c := e.idClaims(tb.IDToken)
	now := e.clock.Now().Unix()
	m, err := e.store.MembershipOf(e.acct)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"iss": testPublicURL, "aud": "hatch", "azp": "hatch", "sub": strconv.FormatInt(e.acct, 10),
		"iat": float64(now), "exp": float64(now + 900), "auth_time": float64(e.signedInAt.Unix()),
		"nonce": testNonce, "email": memberEmail, "email_verified": false, "name": memberEmail,
		"team_id": strconv.FormatInt(m.TeamID, 10), "team_name": memberEmail, "team_short_name": "member-example-test",
		"role": "admin", "site_admin": false,
	}
	for k, v := range want {
		if c[k] != v {
			t.Errorf("claim %s = %#v, want %#v", k, c[k], v)
		}
	}
	if len(c) != len(want) {
		t.Errorf("claims %v, want exactly %v", c, want)
	}
	// Only hashes are stored.
	var accessHash, refreshHash, expires string
	var acct int64
	if err := e.store.db.QueryRow(`SELECT token_hash, account_id, expires_at FROM oauth_access_tokens`).Scan(&accessHash, &acct, &expires); err != nil {
		t.Fatal(err)
	}
	if err := e.store.db.QueryRow(`SELECT token_hash FROM oauth_refresh_tokens`).Scan(&refreshHash); err != nil {
		t.Fatal(err)
	}
	if accessHash != hashToken(tb.AccessToken) || refreshHash != hashToken(tb.RefreshToken) || acct != e.acct ||
		expires != ts(e.clock.Now().Add(15*time.Minute)) {
		t.Errorf("stored %s %s %d %s", accessHash, refreshHash, acct, expires)
	}
	if e.grantRevoked(t) {
		t.Error("the grant was revoked")
	}
}

func TestCodeReplayRevokesTheGrant(t *testing.T) {
	e := newTokenEnv(t)
	code := e.code()
	mustTokens(t, e.postToken(codeForm(code), "hatch", e.secret))
	if e.count("oauth_access_tokens") != 1 || e.count("oauth_refresh_tokens") != 1 {
		t.Fatal("no tokens stored")
	}
	e.clock.Advance(10 * time.Second)
	wantOAuthError(t, "replay", e.postToken(codeForm(code), "hatch", e.secret), http.StatusBadRequest, "invalid_grant")
	if e.count("oauth_access_tokens") != 0 || e.count("oauth_refresh_tokens") != 0 {
		t.Error("the first exchange's tokens are still there")
	}
	if !e.grantRevoked(t) || e.audited(t, "oauth_grant_revoked") != 1 {
		t.Error("the grant was not revoked and audited")
	}
	// Long after the code expired, while its row is kept, reuse still
	// counts as reuse.
	e.clock.Advance(23 * time.Hour)
	wantOAuthError(t, "replay a day later", e.postToken(codeForm(code), "hatch", e.secret), http.StatusBadRequest, "invalid_grant")
}

func TestCodeExchangedOnceUnderRace(t *testing.T) {
	e := newTokenEnv(t)
	code := e.code()
	const n = 8
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("POST", testPublicURL+"/api/oauth/token", strings.NewReader(codeForm(code).Encode()))
			req.RemoteAddr = tokenAddr + ":40000"
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.SetBasicAuth("hatch", url.QueryEscape(e.secret))
			rec := httptest.NewRecorder()
			e.h.ServeHTTP(rec, req)
			codes[i] = rec.Code
		}()
	}
	wg.Wait()
	ok := 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusBadRequest:
		default:
			t.Errorf("status %d", c)
		}
	}
	if ok != 1 {
		t.Fatalf("%d exchanges got tokens, want exactly 1 (%v)", ok, codes)
	}
	// The later tries were reuse: the one token set is revoked with its grant.
	if e.count("oauth_access_tokens") != 0 || !e.grantRevoked(t) {
		t.Error("the token set outlived the reuse")
	}
}

func TestPKCEMismatchRefused(t *testing.T) {
	e := newTokenEnv(t)
	for name, v := range map[string]string{
		"wrong verifier":        strings.Repeat("A", 43),
		"42 characters":         testVerifier[:42],
		"the challenge":         testChallenge,
		"129 characters":        strings.Repeat("a", 129),
		"a bad character":       testVerifier[:42] + "!",
		"right one with spaces": " " + testVerifier,
	} {
		code := e.code()
		f := codeForm(code)
		f.Set("code_verifier", v)
		wantOAuthError(t, name, e.postToken(f, "hatch", e.secret), http.StatusBadRequest, "invalid_grant")
		if e.count("oauth_access_tokens") != 0 || e.count("oauth_refresh_tokens") != 0 {
			t.Fatalf("%s: tokens stored", name)
		}
		// The code is burned: the right verifier now fails too.
		wantOAuthError(t, name+", then right", e.postToken(codeForm(code), "hatch", e.secret), http.StatusBadRequest, "invalid_grant")
	}
	if e.count("oauth_access_tokens") != 0 {
		t.Fatal("tokens stored")
	}
}

func TestRedirectMismatchAtTokenRefused(t *testing.T) {
	e := newTokenEnv(t)
	for _, uri := range []string{hatchCallback + "/", "https://HATCH.example.test/api/auth/callback/hatchyard", hatchCallback + "?x=1"} {
		code := e.code()
		f := codeForm(code)
		f.Set("redirect_uri", uri)
		wantOAuthError(t, uri, e.postToken(f, "hatch", e.secret), http.StatusBadRequest, "invalid_grant")
		wantOAuthError(t, uri+", then right", e.postToken(codeForm(code), "hatch", e.secret), http.StatusBadRequest, "invalid_grant")
	}
	if e.count("oauth_access_tokens") != 0 {
		t.Fatal("tokens stored")
	}
}

func TestCodeExpiresAfter60Seconds(t *testing.T) {
	e := newTokenEnv(t)
	code := e.code()
	e.clock.Advance(61 * time.Second)
	wantOAuthError(t, "61 s", e.postToken(codeForm(code), "hatch", e.secret), http.StatusBadRequest, "invalid_grant")
	wantOAuthError(t, "61 s again", e.postToken(codeForm(code), "hatch", e.secret), http.StatusBadRequest, "invalid_grant")
	// An expired code that was never used revokes nothing.
	if e.grantRevoked(t) || e.audited(t, "oauth_grant_revoked") != 0 {
		t.Error("an expired, unused code revoked its grant")
	}
	// At exactly 60 seconds it has expired; at 59 it is good.
	code = e.code()
	e.clock.Advance(60 * time.Second)
	wantOAuthError(t, "60 s", e.postToken(codeForm(code), "hatch", e.secret), http.StatusBadRequest, "invalid_grant")
	code = e.code()
	e.clock.Advance(59 * time.Second)
	mustTokens(t, e.postToken(codeForm(code), "hatch", e.secret))
}

func TestCodeOfAnotherClientRefused(t *testing.T) {
	e := newTokenEnv(t)
	other := oidcHatch
	other.ID = "hatch2"
	secret2 := e.addClient(other)
	code := e.code()
	wantOAuthError(t, "hatch2", e.postToken(codeForm(code), "hatch2", secret2), http.StatusBadRequest, "invalid_grant")
	if e.grantRevoked(t) {
		t.Fatal("another client's try revoked the grant")
	}
	mustTokens(t, e.postToken(codeForm(code), "hatch", e.secret))
}

func TestTokenErrorsSayNothingMore(t *testing.T) {
	e := newTokenEnv(t)
	code := e.code()
	f := codeForm(code)
	f.Set("code_verifier", strings.Repeat("A", 43))
	answers := map[string]*httptest.ResponseRecorder{
		"unknown code":   e.postToken(codeForm("not-a-code-"+strings.Repeat("x", 40)), "hatch", e.secret),
		"bad verifier":   e.postToken(f, "hatch", e.secret),
		"used code":      e.postToken(codeForm(code), "hatch", e.secret),
		"no auth":        e.postToken(codeForm(code), "", ""),
		"wrong secret":   e.postToken(codeForm(code), "hatch", "wrong"),
		"unknown client": e.postToken(codeForm(code), "nobody", "wrong"),
		"no grant type":  e.postToken(url.Values{"code": {code}}, "hatch", e.secret),
		"bad grant type": e.postToken(url.Values{"grant_type": {"password"}}, "hatch", e.secret),
		"no code":        e.postToken(url.Values{"grant_type": {"authorization_code"}}, "hatch", e.secret),
	}
	for name, rec := range answers {
		body := rec.Body.String()
		var m map[string]any
		if err := json.Unmarshal([]byte(body), &m); err != nil || len(m) != 1 || m["error"] == nil {
			t.Errorf("%s: body %s", name, body)
		}
		if strings.Contains(body, "error_description") || strings.Contains(body, e.secret) || strings.Contains(body, code) {
			t.Errorf("%s: says more: %s", name, body)
		}
	}
}

func TestTokenNeedsBasicAuth(t *testing.T) {
	e := newTokenEnv(t)
	code := e.code()
	post := codeForm(code)
	post.Set("client_id", "hatch")
	post.Set("client_secret", e.secret)
	wantOAuthError(t, "client_secret_post", e.postToken(post, "", ""), http.StatusUnauthorized, "invalid_client")
	wantOAuthError(t, "no auth", e.postToken(codeForm(code), "", ""), http.StatusUnauthorized, "invalid_client")
	wantOAuthError(t, "wrong secret", e.postToken(codeForm(code), "hatch", "wrong"), http.StatusUnauthorized, "invalid_client")
	wantOAuthError(t, "unknown client", e.postToken(codeForm(code), "nobody", e.secret), http.StatusUnauthorized, "invalid_client")
	// Two ways at once, or a client_id that is not the authenticated one.
	wantOAuthError(t, "basic and post", e.postToken(post, "hatch", e.secret), http.StatusBadRequest, "invalid_request")
	other := codeForm(code)
	other.Set("client_id", "hatch2")
	wantOAuthError(t, "another client_id", e.postToken(other, "hatch", e.secret), http.StatusBadRequest, "invalid_request")
	// None of that used the code up.
	same := codeForm(code)
	same.Set("client_id", "hatch")
	mustTokens(t, e.postToken(same, "hatch", e.secret))
}

func TestTokenFormOnly(t *testing.T) {
	e := newTokenEnv(t)
	code := e.code()
	js, _ := json.Marshal(map[string]string{"grant_type": "authorization_code", "code": code, "redirect_uri": hatchCallback, "code_verifier": testVerifier})
	wantOAuthError(t, "JSON", e.postTokenFrom(tokenAddr, "application/json", string(js), "hatch", e.secret), http.StatusBadRequest, "invalid_request")
	wantOAuthError(t, "no type", e.postTokenFrom(tokenAddr, "", codeForm(code).Encode(), "hatch", e.secret), http.StatusBadRequest, "invalid_request")
	// Parameters in the query do not count.
	req := httptest.NewRequest("POST", testPublicURL+"/api/oauth/token?"+codeForm(code).Encode(), strings.NewReader(""))
	req.RemoteAddr = tokenAddr + ":40000"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("hatch", url.QueryEscape(e.secret))
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	wantOAuthError(t, "query", rec, http.StatusBadRequest, "invalid_request")
	// A repeated parameter.
	twice := codeForm(code)
	twice.Add("code", code)
	wantOAuthError(t, "code twice", e.postToken(twice, "hatch", e.secret), http.StatusBadRequest, "invalid_request")
	// GET is not the endpoint (the console's not-found page answers it).
	get := httptest.NewRecorder()
	e.h.ServeHTTP(get, httptest.NewRequest("GET", testPublicURL+"/api/oauth/token?"+codeForm(code).Encode(), nil))
	if get.Code != http.StatusNotFound {
		t.Errorf("GET: %d", get.Code)
	}
	mustTokens(t, e.postTokenFrom(tokenAddr, "application/x-www-form-urlencoded; charset=UTF-8", codeForm(code).Encode(), "hatch", e.secret))
}

func TestDisabledAccountAtCodeExchange(t *testing.T) {
	e := newTokenEnv(t)
	code := e.code()
	if err := e.store.SetDisabled(e.acct, true, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	wantOAuthError(t, "disabled", e.postToken(codeForm(code), "hatch", e.secret), http.StatusBadRequest, "invalid_grant")
	if !e.grantRevoked(t) || e.count("oauth_access_tokens") != 0 {
		t.Error("the grant was not revoked")
	}
}

func TestEndedMembershipAtCodeExchange(t *testing.T) {
	e := newTokenEnv(t)
	code := e.code()
	if _, err := e.store.db.Exec(`UPDATE memberships SET role = 'contributor', expires_at = ? WHERE account_id = ?`, ts(e.clock.Now().Add(time.Second)), e.acct); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(time.Second)
	wantOAuthError(t, "ended", e.postToken(codeForm(code), "hatch", e.secret), http.StatusBadRequest, "invalid_grant")
	if !e.grantRevoked(t) || e.count("oauth_access_tokens") != 0 {
		t.Error("the grant was not revoked")
	}
}

func TestAccessTokenNeverOutlivesMembership(t *testing.T) {
	e := newTokenEnv(t)
	code := e.code()
	end := e.clock.Now().Add(5 * time.Minute)
	if _, err := e.store.db.Exec(`UPDATE memberships SET role = 'contributor', expires_at = ? WHERE account_id = ?`, ts(end), e.acct); err != nil {
		t.Fatal(err)
	}
	tb := mustTokens(t, e.postToken(codeForm(code), "hatch", e.secret))
	var expires string
	if err := e.store.db.QueryRow(`SELECT expires_at FROM oauth_access_tokens`).Scan(&expires); err != nil {
		t.Fatal(err)
	}
	if expires != ts(end) || tb.ExpiresIn != 300 {
		t.Errorf("expires %s in %d, want %s in 300", expires, tb.ExpiresIn, ts(end))
	}
	// The ID token ends with the membership too (M7).
	if c := e.idClaims(tb.IDToken); c["role"] != "contributor" || c["exp"] != float64(end.Unix()) {
		t.Errorf("role %v exp %v, want contributor %d", c["role"], c["exp"], end.Unix())
	}
}

func TestUnknownGrantType(t *testing.T) {
	e := newTokenEnv(t)
	for _, gt := range []string{"password", "client_credentials", "implicit", "urn:ietf:params:oauth:grant-type:device_code"} {
		wantOAuthError(t, gt, e.postToken(url.Values{"grant_type": {gt}}, "hatch", e.secret), http.StatusBadRequest, "unsupported_grant_type")
	}
	wantOAuthError(t, "none", e.postToken(url.Values{}, "hatch", e.secret), http.StatusBadRequest, "invalid_request")
	wantOAuthError(t, "twice", e.postToken(url.Values{"grant_type": {"authorization_code", "authorization_code"}}, "hatch", e.secret), http.StatusBadRequest, "invalid_request")
}

// Under hatchyard:team every team key is present: a null for an account in
// no team (the controller's contract with Hatch), and site_admin a bool.
func TestTeamClaimsAlwaysPresent(t *testing.T) {
	e := newEnv(t, "")
	a := Account{ID: 7, Email: "loner@example.test", Admin: true}
	b, err := json.Marshal(e.srv.userClaims(a, Membership{}, "openid hatchyard:team"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"team_id", "team_name", "team_short_name", "role"} {
		if v, ok := m[k]; !ok || v != nil {
			t.Errorf("%s: %v present %v, want an explicit null", k, v, ok)
		}
	}
	if m["site_admin"] != true || len(m) != 5 {
		t.Errorf("claims %s", b)
	}
	// Without the scope there are no team keys, and without email or
	// profile no email or name.
	b, err = json.Marshal(e.srv.userClaims(a, Membership{TeamID: 3, TeamName: "x", Role: RoleAdmin}, "openid"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "{}" {
		t.Errorf("openid only: %s", b)
	}
}

func TestTokenStoreErrorIs500(t *testing.T) {
	e := newTokenEnv(t)
	code := e.code()
	e.store.db.Close()
	rec := e.postToken(codeForm(code), "hatch", e.secret)
	wantOAuthError(t, "closed store", rec, http.StatusInternalServerError, "server_error")
}

// Hosted Hatch sends every call from one address: calls whose client
// proved itself are never limited (ruling Task 5 I1).
func TestManySuccessfulTokenCallsFromOneAddress(t *testing.T) {
	e := newTokenEnv(t)
	for i := range 1000 {
		rec := e.postToken(url.Values{"grant_type": {"password"}}, "hatch", e.secret)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("call %d: %d %s", i+1, rec.Code, rec.Body.String())
		}
	}
	mustTokens(t, e.postToken(codeForm(e.code()), "hatch", e.secret))
}

func TestTokenFailuresLimitedPerAddress(t *testing.T) {
	e := newTokenEnv(t)
	for i := range tokenFailsPerAddr {
		wantOAuthError(t, "failure "+strconv.Itoa(i+1), e.postToken(url.Values{}, "hatch", "wrong"), http.StatusUnauthorized, "invalid_client")
	}
	rec := e.postToken(url.Values{}, "hatch", "wrong")
	wantOAuthError(t, "over the limit", rec, http.StatusTooManyRequests, "temporarily_unavailable")
	if rec.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
	wantOAuthError(t, "no credentials over the limit", e.postToken(url.Values{}, "", ""), http.StatusTooManyRequests, "temporarily_unavailable")
	// The right secret from the same address still gets in.
	mustTokens(t, e.postToken(codeForm(e.code()), "hatch", e.secret))
	// Another address is not held back, and a minute later this one is not.
	wantOAuthError(t, "another address", e.postTokenFrom("198.51.100.21", "application/x-www-form-urlencoded", "", "hatch", "wrong"), http.StatusUnauthorized, "invalid_client")
	e.clock.Advance(tokenFailWindow)
	wantOAuthError(t, "a minute later", e.postToken(url.Values{}, "", ""), http.StatusUnauthorized, "invalid_client")
}

// Failures from many addresses write at most 60 audit lines a minute and
// one summary line for the rest, and raise the problem once (M2).
func TestClientAuthAuditCappedAcrossAddresses(t *testing.T) {
	e := newTokenEnv(t)
	const addrs = 500
	for i := range addrs {
		addr := "198.51." + strconv.Itoa(100+i/250) + "." + strconv.Itoa(i%250)
		wantOAuthError(t, addr, e.postTokenFrom(addr, "application/x-www-form-urlencoded", "", "hatch", "wrong"), http.StatusUnauthorized, "invalid_client")
	}
	if n := e.audited(t, "oauth_client_auth_failed"); n != clientAuthAuditsPerMinute {
		t.Errorf("%d failure lines in the first minute, want %d", n, clientAuthAuditsPerMinute)
	}
	const problem = "wrong client secrets are arriving faster than the audit log records them"
	if n := strings.Count(e.log.String(), problem); n != 1 {
		t.Errorf("the problem was raised %d times, want once", n)
	}
	e.clock.Advance(time.Minute)
	e.srv.FlushClientAuthAudits()
	e.srv.FlushClientAuthAudits() // a second flush writes nothing more
	var detail string
	var rows int
	if err := e.store.db.QueryRow(`SELECT count(*), max(detail) FROM audit WHERE action = 'oauth_client_auth_failed_unrecorded'`).Scan(&rows, &detail); err != nil {
		t.Fatal(err)
	}
	if want := strconv.Itoa(addrs-clientAuthAuditsPerMinute) + " more failed client sign-ins not recorded"; rows != 1 || detail != want {
		t.Errorf("summary: %d rows, %q; want 1, %q", rows, detail, want)
	}
	// The next minute records again; the summary also comes with the next
	// failure when no flush ran.
	wantOAuthError(t, "next minute", e.postTokenFrom("203.0.113.1", "application/x-www-form-urlencoded", "", "hatch", "wrong"), http.StatusUnauthorized, "invalid_client")
	if n := e.audited(t, "oauth_client_auth_failed"); n != clientAuthAuditsPerMinute+1 {
		t.Errorf("%d failure lines, want %d", n, clientAuthAuditsPerMinute+1)
	}
	for i := range clientAuthAuditsPerMinute + 5 {
		e.postTokenFrom("203.0.113."+strconv.Itoa(10+i), "application/x-www-form-urlencoded", "", "hatch", "wrong")
	}
	e.clock.Advance(time.Minute)
	e.postTokenFrom("203.0.113.250", "application/x-www-form-urlencoded", "", "hatch", "wrong")
	if n := e.audited(t, "oauth_client_auth_failed_unrecorded"); n != 2 {
		t.Errorf("%d summary lines, want 2", n)
	}
	if n := strings.Count(e.log.String(), problem); n != 1 {
		t.Errorf("the problem was raised %d times in one episode, want once", n)
	}
}

// decodeJWTPart is one base64url part of a compact JWS.
func decodeJWTPart(p string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(p)
}
