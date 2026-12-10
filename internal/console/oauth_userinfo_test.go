package console

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// bearerGet is GET path with Authorization: Bearer token (none when token
// is ""), as a client server sends it.
func (e *testEnv) bearerGet(path, token string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest("GET", testPublicURL+path, nil)
	req.RemoteAddr = tokenAddr + ":40000"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

// jsonMap decodes a JSON object answer, so a missing key and a null differ.
func jsonMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("not JSON (%d): %s", rec.Code, rec.Body.String())
	}
	return m
}

// wantBadToken checks a refused bearer call: 401, exactly
// {"error":"invalid_token"}, the Bearer challenge, JSON, never cached.
func wantBadToken(t *testing.T, name string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusUnauthorized || rec.Body.String() != `{"error":"invalid_token"}` {
		t.Errorf("%s: %d %s, want 401 invalid_token", name, rec.Code, rec.Body.String())
	}
	h := rec.Header()
	if got := h.Get("WWW-Authenticate"); got != `Bearer error="invalid_token"` {
		t.Errorf("%s: WWW-Authenticate %q", name, got)
	}
	if h.Get("Content-Type") != "application/json" || h.Get("Cache-Control") != "no-store" {
		t.Errorf("%s: headers %v", name, h)
	}
}

// userinfo asks for the claims of token and wants a 200.
func (e *tokenEnv) userinfo(token string) map[string]any {
	e.t.Helper()
	rec := e.bearerGet("/api/oauth/userinfo", token)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("userinfo: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Content-Type") != "application/json" {
		e.t.Errorf("userinfo headers %v", rec.Header())
	}
	return jsonMap(e.t, rec)
}

func TestUserinfoClaimsReadLive(t *testing.T) {
	e := newTokenEnv(t)
	e.secondAdmin()
	tb := e.signInTokens()
	m, err := e.store.MembershipOf(e.acct)
	if err != nil {
		t.Fatal(err)
	}
	if m.TeamShortName == "" {
		t.Fatal("the fixture's team has no short name")
	}
	want := map[string]any{
		"sub": strconv.FormatInt(e.acct, 10), "email": memberEmail, "email_verified": false, "name": memberEmail,
		"team_id": strconv.FormatInt(m.TeamID, 10), "team_name": m.TeamName, "team_short_name": m.TeamShortName,
		"role": "admin", "site_admin": false,
	}
	got := e.userinfo(tb.AccessToken)
	if len(got) != len(want) {
		t.Errorf("claims %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %#v, want %#v", k, got[k], v)
		}
	}

	// Read live: a new team name and site admin show with the same token.
	if _, err := e.store.db.Exec(`UPDATE teams SET name = 'Example Bakery' WHERE id = ?`, m.TeamID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.db.Exec(`UPDATE accounts SET admin = 1 WHERE id = ?`, e.acct); err != nil {
		t.Fatal(err)
	}
	if got := e.userinfo(tb.AccessToken); got["team_name"] != "Example Bakery" || got["site_admin"] != true {
		t.Errorf("not read live: %v", got)
	}

	// A role change ends the access token; the refreshed one carries the
	// new role.
	if err := e.store.SetRole(m.TeamID, e.acct, RoleDeveloper, time.Time{}, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	wantBadToken(t, "after the role change", e.bearerGet("/api/oauth/userinfo", tb.AccessToken))
	next := e.refresh(tb.RefreshToken)
	if got := e.userinfo(next.AccessToken); got["role"] != "developer" {
		t.Errorf("role %v after refresh, want developer", got["role"])
	}

	// Scope openid alone: just sub.
	code := e.mustCode(e.b, func(q url.Values) { q.Set("scope", "openid") }).Get("code")
	only := mustTokens(t, e.postToken(codeForm(code), "hatch", e.secret))
	if got := e.userinfo(only.AccessToken); len(got) != 1 || got["sub"] != strconv.FormatInt(e.acct, 10) {
		t.Errorf("openid only: %v", got)
	}
}

// Under hatchyard:team the team keys are always there: an explicit null
// for an account in no team (the controller's contract with Hatch).
func TestUserinfoTeamKeysNullWithoutATeam(t *testing.T) {
	e := newEnv(t, "")
	b, err := json.Marshal(e.srv.userinfoClaims(Account{ID: 9, Email: "loner@example.test"}, Membership{}, "openid email hatchyard:team"))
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
	if m["sub"] != "9" || m["site_admin"] != false || m["email_verified"] != false {
		t.Errorf("claims %s", b)
	}
}

func TestUserinfoBadTokens(t *testing.T) {
	e := newTokenEnv(t)
	tb := e.signInTokens()
	call := func(name string, mod func(*http.Request)) {
		t.Helper()
		req := httptest.NewRequest("GET", testPublicURL+"/api/oauth/userinfo", nil)
		req.RemoteAddr = tokenAddr + ":40000"
		mod(req)
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		wantBadToken(t, name, rec)
	}
	call("none", func(*http.Request) {})
	call("Bearer x", func(r *http.Request) { r.Header.Set("Authorization", "Bearer x") })
	call("empty bearer", func(r *http.Request) { r.Header.Set("Authorization", "Bearer ") })
	call("Basic", func(r *http.Request) { r.SetBasicAuth("hatch", e.secret) })
	call("two headers", func(r *http.Request) {
		r.Header.Add("Authorization", "Bearer "+tb.AccessToken)
		r.Header.Add("Authorization", "Bearer "+tb.AccessToken)
	})
	call("refresh token as bearer", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tb.RefreshToken) })
	call("in the query", func(r *http.Request) { r.URL.RawQuery = "access_token=" + url.QueryEscape(tb.AccessToken) })
	call("in the query beside the header", func(r *http.Request) {
		r.URL.RawQuery = "access_token=" + url.QueryEscape(tb.AccessToken)
		r.Header.Set("Authorization", "Bearer "+tb.AccessToken)
	})
	call("in the body beside the header", func(r *http.Request) {
		r.Body = io.NopCloser(strings.NewReader("access_token=" + url.QueryEscape(tb.AccessToken)))
		r.ContentLength = -1
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Authorization", "Bearer "+tb.AccessToken)
	})
	call("in the body", func(r *http.Request) {
		r.Body = io.NopCloser(strings.NewReader("access_token=" + url.QueryEscape(tb.AccessToken)))
		r.ContentLength = -1
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	})
	// The scheme is case-insensitive (RFC 7235); the token is still good.
	req := httptest.NewRequest("GET", testPublicURL+"/api/oauth/userinfo", nil)
	req.Header.Set("Authorization", "bearer "+tb.AccessToken)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("lower-case scheme: %d", rec.Code)
	}
	// No CORS: only client servers call this.
	req = httptest.NewRequest("GET", testPublicURL+"/api/oauth/userinfo", nil)
	req.Header.Set("Authorization", "Bearer "+tb.AccessToken)
	req.Header.Set("Origin", hatchOrigin)
	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("with an Origin: %d", rec.Code)
	}
	for k := range rec.Header() {
		if strings.HasPrefix(k, "Access-Control-") {
			t.Errorf("CORS header %s", k)
		}
	}

	e.clock.Advance(15*time.Minute + time.Second)
	wantBadToken(t, "expired", e.bearerGet("/api/oauth/userinfo", tb.AccessToken))
}

func TestUserinfoFailsAtOnceWhenTurnedOff(t *testing.T) {
	e := newTokenEnv(t)
	tb := e.signInTokens()
	if err := e.store.SetDisabled(e.acct, true, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	wantBadToken(t, "turned off", e.bearerGet("/api/oauth/userinfo", tb.AccessToken))
	wantBadToken(t, "turned off, workspace", e.bearerGet("/api/workspace", tb.AccessToken))

	// The check does not rest on the revocation alone: an account turned
	// off while its token is still stored is refused too.
	e = newTokenEnv(t)
	tb = e.signInTokens()
	if _, err := e.store.db.Exec(`UPDATE accounts SET disabled = 1 WHERE id = ?`, e.acct); err != nil {
		t.Fatal(err)
	}
	wantBadToken(t, "turned off, token kept", e.bearerGet("/api/oauth/userinfo", tb.AccessToken))
	wantBadToken(t, "turned off, token kept, workspace", e.bearerGet("/api/workspace", tb.AccessToken))

	e = newTokenEnv(t)
	e.secondAdmin()
	tb = e.signInTokens()
	if _, err := e.store.RemoveMember(teamOf(t, e.testEnv, e.acct), e.acct, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	wantBadToken(t, "removed", e.bearerGet("/api/oauth/userinfo", tb.AccessToken))
	wantBadToken(t, "removed, workspace", e.bearerGet("/api/workspace", tb.AccessToken))
}

// Review Focus 5: a client that is turned off has no tokens that work.
func TestDisabledClientTokensRefused(t *testing.T) {
	e := newTokenEnv(t)
	tb := e.signInTokens()
	if err := e.store.SetClientDisabled("hatch", true, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	wantBadToken(t, "userinfo", e.bearerGet("/api/oauth/userinfo", tb.AccessToken))
	wantBadToken(t, "workspace", e.bearerGet("/api/workspace", tb.AccessToken))

	// Even with its token still stored, the client is checked.
	e = newTokenEnv(t)
	tb = e.signInTokens()
	if _, err := e.store.db.Exec(`UPDATE oauth_clients SET disabled = 1 WHERE id = 'hatch'`); err != nil {
		t.Fatal(err)
	}
	wantBadToken(t, "userinfo, token kept", e.bearerGet("/api/oauth/userinfo", tb.AccessToken))
	wantBadToken(t, "workspace, token kept", e.bearerGet("/api/workspace", tb.AccessToken))
}

// A revoked grant's token fails even if a row were left behind.
func TestRevokedGrantTokenRefused(t *testing.T) {
	e := newTokenEnv(t)
	tb := e.signInTokens()
	if _, err := e.store.db.Exec(`UPDATE oauth_grants SET revoked_at = ?`, ts(e.clock.Now())); err != nil {
		t.Fatal(err)
	}
	wantBadToken(t, "revoked grant", e.bearerGet("/api/oauth/userinfo", tb.AccessToken))
}

func TestBearerStoreErrorIs500(t *testing.T) {
	e := newTokenEnv(t)
	tb := e.signInTokens()
	e.store.db.Close()
	for _, p := range []string{"/api/oauth/userinfo", "/api/workspace"} {
		rec := e.bearerGet(p, tb.AccessToken)
		if rec.Code != http.StatusInternalServerError || rec.Body.String() != `{"error":"server_error"}` {
			t.Errorf("%s: %d %s", p, rec.Code, rec.Body.String())
		}
	}
}
