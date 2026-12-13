package console

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

const appHost = "chat.acme.example.test"

// appFix is a door fixture whose server has an app with its own sign-in
// client on appHost.
type appFix struct {
	*doorFix
	appID, appSecret, cb string
}

func newAppFix(t *testing.T) *appFix {
	t.Helper()
	f := newDoorFix(t)
	code, out, raw := f.putApp(t, map[string]any{"app": testApp, "redirect_paths": []string{"/oauth/oidc/callback"}, "hosts": []string{appHost}})
	if code != http.StatusOK {
		t.Fatalf("app client: %d %s", code, raw)
	}
	return &appFix{doorFix: f, appID: out.ClientID, appSecret: out.ClientSecret, cb: "https://" + appHost + "/oauth/oidc/callback"}
}

// people sends the app's people list at version.
func (f *appFix) people(t *testing.T, version int, app string) {
	t.Helper()
	body := `{"version": ` + subjectOf(int64(version)) + `, "apps": [` + app + `]}`
	if rec := f.putPeople(body); rec.Code != http.StatusOK {
		t.Fatalf("people: %d %s", rec.Code, rec.Body.String())
	}
}

// teamApp is the app open to the whole team, with roles.
func teamApp(roles string) string {
	return `{"app": "` + testApp + `", "member_scope": "team", "roles": {` + roles + `}}`
}

// listedApp is the app open to the listed members.
func listedApp(members string) string {
	return `{"app": "` + testApp + `", "member_scope": "listed", "members": [` + members + `]}`
}

// authorize is /oauth/authorize for the app's client, PKCE and a nonce.
func (f *appFix) authorize(mod func(url.Values)) string {
	q := url.Values{
		"client_id": {f.appID}, "response_type": {"code"}, "redirect_uri": {f.cb},
		"scope": {"openid email profile hatchyard:app"}, "state": {testState}, "nonce": {"n-app-0123"},
		"code_challenge": {testChallenge}, "code_challenge_method": {"S256"},
	}
	if mod != nil {
		mod(q)
	}
	return "/oauth/authorize?" + q.Encode()
}

// noPKCE drops the PKCE parameters.
func noPKCE(q url.Values) {
	q.Del("code_challenge")
	q.Del("code_challenge_method")
}

// code signs b in with prompt=none and answers the code, or "" with the
// redirect's error.
func (f *appFix) code(t *testing.T, b *browser, mod func(url.Values)) (string, string) {
	t.Helper()
	rec := b.do("GET", f.authorize(func(q url.Values) {
		q.Set("prompt", "none")
		if mod != nil {
			mod(q)
		}
	}), nil)
	loc := rec.Header().Get("Location")
	u, err := url.Parse(loc)
	if err != nil || !strings.HasPrefix(loc, f.cb+"?") {
		t.Fatalf("authorize: %d %q", rec.Code, loc)
	}
	return u.Query().Get("code"), u.Query().Get("error")
}

// exchange trades code for tokens with verifier ("" for none).
func (f *appFix) exchange(code, verifier string) *httptest.ResponseRecorder {
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {f.cb}}
	if verifier != "" {
		form.Set("code_verifier", verifier)
	}
	return f.e.postToken(form, f.appID, f.appSecret)
}

// tokens signs b in and exchanges the code, with PKCE.
func (f *appFix) tokens(t *testing.T, b *browser) tokenBody {
	t.Helper()
	code, e := f.code(t, b, nil)
	if code == "" {
		t.Fatalf("no code: %s", e)
	}
	return mustTokens(t, f.exchange(code, testVerifier))
}

// A member of the team on the app's list signs in at once, with no consent
// page and no Choose a plan; the app may ask for openid, email, profile
// and hatchyard:app only, and only code and refresh grants.
func TestAppSignInIsSilentForTheList(t *testing.T) {
	f := newAppFix(t)
	f.people(t, 1, teamApp(""))
	rec := f.dev.do("GET", f.authorize(nil), nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != continuePath {
		t.Fatalf("authorize: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = f.dev.do("GET", continuePath, nil)
	if loc := rec.Header().Get("Location"); rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, f.cb+"?") || !strings.Contains(loc, "code=") {
		t.Fatalf("continue: %d %q", rec.Code, loc)
	}
	tk := f.tokens(t, f.dev)
	claims := f.e.idClaims(tk.IDToken)
	if claims["aud"] != f.appID || claims["sub"] != subjectOf(f.devID) || claims["nonce"] != "n-app-0123" {
		t.Fatalf("claims %v", claims)
	}
	for _, sc := range []string{"openid hatchyard:team", "openid hatchyard:needs", "openid hatchyard:gateway", "openid email hatchyard:app hatchyard:team"} {
		if _, e := f.code(t, f.dev, func(q url.Values) { q.Set("scope", sc) }); e != "invalid_scope" {
			t.Errorf("scope %q: %q", sc, e)
		}
	}
	for _, sc := range []string{"openid", "openid email", "openid profile hatchyard:app"} {
		if c, e := f.code(t, f.dev, func(q url.Values) { q.Set("scope", sc) }); c == "" {
			t.Errorf("scope %q: %q", sc, e)
		}
	}
	rec = f.e.postToken(url.Values{"grant_type": {grantTokenExchange}, "subject_token": {tk.AccessToken},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:access_token"}}, f.appID, f.appSecret)
	wantOAuthError(t, "token exchange", rec, http.StatusBadRequest, "unauthorized_client")
	rec = f.e.postToken(url.Values{"grant_type": {"client_credentials"}}, f.appID, f.appSecret)
	wantOAuthError(t, "client credentials", rec, http.StatusBadRequest, "unauthorized_client")
	rec = f.e.postToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tk.RefreshToken}}, f.appID, f.appSecret)
	if next := mustTokens(t, rec); next.RefreshToken == tk.RefreshToken {
		t.Fatal("the refresh did not rotate")
	}
	// An address the app did not register is never redirected to.
	if rec := f.dev.do("GET", f.authorize(func(q url.Values) { q.Set("redirect_uri", "https://evil.example.com/oauth/oidc/callback") }), nil); rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
		t.Fatalf("unregistered address: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

// No other client may ask for hatchyard:app: not a hand-made one, not the
// front door.
func TestOnlyAppClientsGetTheAppScope(t *testing.T) {
	f := newAppFix(t)
	f.people(t, 1, teamApp(""))
	if _, err := AddClient(f.e.store, oidcHatch, f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	q := url.Values{"client_id": {"hatch"}, "response_type": {"code"}, "redirect_uri": {hatchCallback}, "scope": {"openid hatchyard:app"},
		"state": {testState}, "nonce": {"n"}, "code_challenge": {testChallenge}, "code_challenge_method": {"S256"}, "prompt": {"none"}}
	rec := f.dev.do("GET", "/oauth/authorize?"+q.Encode(), nil)
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "error=invalid_scope") {
		t.Fatalf("hatch asking for hatchyard:app: %q", loc)
	}
	f.registerHost(t, "crm.acme.example.test")
	rec = f.dev.do("GET", f.doorAuthorize("crm.acme.example.test", func(q url.Values) {
		q.Set("scope", "openid hatchyard:app")
		q.Set("prompt", "none")
	}), nil)
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "error=invalid_scope") {
		t.Fatalf("the door asking for hatchyard:app: %q", loc)
	}
	// And neither may leave PKCE out, even with a nonce.
	q.Set("scope", "openid")
	q.Del("code_challenge")
	q.Del("code_challenge_method")
	rec = f.dev.do("GET", "/oauth/authorize?"+q.Encode(), nil)
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "error=invalid_request") {
		t.Fatalf("hatch without PKCE: %q", loc)
	}
	rec = f.dev.do("GET", f.doorAuthorize("crm.acme.example.test", func(q url.Values) { noPKCE(q); q.Set("prompt", "none") }), nil)
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "error=invalid_request") {
		t.Fatalf("the door without PKCE: %q", loc)
	}
}

// An app's client may leave PKCE out when it sends a nonce; with neither
// it is refused. A code asked for without PKCE is exchanged without a
// verifier, and one asked for with PKCE needs its verifier.
func TestAppSignInWithoutPKCENeedsANonce(t *testing.T) {
	f := newAppFix(t)
	f.people(t, 1, teamApp(""))
	if _, e := f.code(t, f.dev, func(q url.Values) { noPKCE(q); q.Del("nonce") }); e != "invalid_request" {
		t.Fatalf("neither PKCE nor nonce: %q", e)
	}
	if _, e := f.code(t, f.dev, func(q url.Values) { q.Del("code_challenge_method") }); e != "invalid_request" {
		t.Fatalf("half of PKCE: %q", e)
	}
	code, e := f.code(t, f.dev, noPKCE)
	if code == "" {
		t.Fatalf("nonce without PKCE: %q", e)
	}
	tk := mustTokens(t, f.exchange(code, ""))
	if c := f.e.idClaims(tk.IDToken); c["nonce"] != "n-app-0123" {
		t.Fatalf("claims %v", c)
	}
	// A verifier for a code that had no challenge: refused.
	code, _ = f.code(t, f.dev, noPKCE)
	wantOAuthError(t, "verifier without a challenge", f.exchange(code, testVerifier), http.StatusBadRequest, "invalid_grant")
	// A code with a challenge and no verifier: refused.
	code, _ = f.code(t, f.dev, nil)
	wantOAuthError(t, "no verifier", f.exchange(code, ""), http.StatusBadRequest, "invalid_grant")
	// The front door still needs a verifier at the token endpoint.
	f.registerHost(t, "crm.acme.example.test")
	rec := f.dev.do("GET", f.doorAuthorize("crm.acme.example.test", func(q url.Values) { q.Set("prompt", "none") }), nil)
	u, _ := url.Parse(rec.Header().Get("Location"))
	rec = f.e.postToken(url.Values{"grant_type": {"authorization_code"}, "code": {u.Query().Get("code")},
		"redirect_uri": {"https://crm.acme.example.test/.hatchyard/door/callback"}}, f.client, f.secret)
	wantOAuthError(t, "door without a verifier", rec, http.StatusBadRequest, "invalid_request")
}

// With a listed scope only the listed members and the team's admins sign
// in; anyone else gets a plain page saying they are not on the list. An
// app with no list, or another team's person, signs nobody in.
func TestAppSignInFollowsTheList(t *testing.T) {
	f := newAppFix(t)
	// No list yet: refused.
	f.dev.do("GET", f.authorize(nil), nil)
	rec := f.dev.do("GET", continuePath, nil)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "not on this app") || strings.Contains(rec.Header().Get("Location"), "code=") {
		t.Fatalf("no list: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	f.people(t, 1, listedApp(""))
	if code, _ := f.code(t, f.admin, nil); code == "" {
		t.Fatal("a team admin was refused on a listed app")
	}
	if _, e := f.code(t, f.dev, nil); e != "access_denied" {
		t.Fatalf("an unlisted developer, prompt=none: %q", e)
	}
	f.dev.do("GET", f.authorize(nil), nil)
	rec = f.dev.do("GET", continuePath, nil)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "Ask a team admin") {
		t.Fatalf("an unlisted developer: %d %s", rec.Code, rec.Body.String())
	}
	f.people(t, 2, listedApp(subjectOf(f.devID)))
	if code, _ := f.code(t, f.dev, nil); code == "" {
		t.Fatal("a listed developer was refused")
	}
	// Someone of another team: refused.
	out, _ := f.e.signedInBrowser("out@example.test", "192.0.2.171")
	out.do("GET", f.authorize(nil), nil)
	rec = out.do("GET", continuePath, nil)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "another team") {
		t.Fatalf("another team: %d", rec.Code)
	}
	// Sign-in turned off for the server: nobody.
	if err := f.e.store.setInstallSignIn(f.team, f.row, false); err != nil {
		t.Fatal(err)
	}
	if _, e := f.code(t, f.dev, nil); e != "access_denied" {
		t.Fatalf("sign-in off: %q", e)
	}
}

// A person taken off the list is refused at the app's next refresh, and
// at userinfo at once; their grant ends.
func TestAppRefreshRechecksTheList(t *testing.T) {
	f := newAppFix(t)
	f.people(t, 1, listedApp(subjectOf(f.devID)))
	tk := f.tokens(t, f.dev)
	if rec := f.e.bearerGet("/api/oauth/userinfo", tk.AccessToken); rec.Code != http.StatusOK {
		t.Fatalf("userinfo: %d", rec.Code)
	}
	f.people(t, 2, listedApp(""))
	if rec := f.e.bearerGet("/api/oauth/userinfo", tk.AccessToken); rec.Code != http.StatusUnauthorized {
		t.Fatalf("userinfo off the list: %d", rec.Code)
	}
	rec := f.e.postToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tk.RefreshToken}}, f.appID, f.appSecret)
	wantOAuthError(t, "refresh off the list", rec, http.StatusBadRequest, "invalid_grant")
	// Put back on, the old refresh token stays dead: the grant ended.
	f.people(t, 3, listedApp(subjectOf(f.devID)))
	rec = f.e.postToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tk.RefreshToken}}, f.appID, f.appSecret)
	wantOAuthError(t, "refresh after the grant ended", rec, http.StatusBadRequest, "invalid_grant")
	// The app turned off ends every sign-in.
	tk = f.tokens(t, f.dev)
	if rec := f.doorCall("DELETE", f.appClientPath()+"&app="+testApp, f.client, f.secret, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d", rec.Code)
	}
	rec = f.e.postToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tk.RefreshToken}}, f.appID, f.appSecret)
	wantOAuthError(t, "refresh after the app was turned off", rec, http.StatusUnauthorized, "invalid_client")
}

// A code asked for while on the list but exchanged after coming off it is
// refused.
func TestAppCodeExchangeRechecksTheList(t *testing.T) {
	f := newAppFix(t)
	f.people(t, 1, listedApp(subjectOf(f.devID)))
	code, _ := f.code(t, f.dev, nil)
	f.people(t, 2, listedApp(""))
	wantOAuthError(t, "exchange off the list", f.exchange(code, testVerifier), http.StatusBadRequest, "invalid_grant")
}

// wantAppRole checks the app claims of an ID token and of userinfo.
func (f *appFix) wantAppRole(t *testing.T, name string, tk tokenBody, role string) {
	t.Helper()
	immich := "user"
	if role == "admin" {
		immich = "admin"
	}
	c := f.e.idClaims(tk.IDToken)
	if g, ok := c["groups"].([]any); !ok || len(g) != 1 || g[0] != role || c["hatchyard_app_role"] != role || c["immich_role"] != immich {
		t.Errorf("%s: ID token claims %v, want role %s", name, c, role)
	}
	if v, ok := c["email_verified"]; !ok || v != false {
		t.Errorf("%s: email_verified %v", name, v)
	}
	rec := f.e.bearerGet("/api/oauth/userinfo", tk.AccessToken)
	var u map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &u) != nil {
		t.Fatalf("%s: userinfo %d", name, rec.Code)
	}
	if g, ok := u["groups"].([]any); !ok || len(g) != 1 || g[0] != role || u["hatchyard_app_role"] != role || u["immich_role"] != immich {
		t.Errorf("%s: userinfo %v, want role %s", name, u, role)
	}
}

// The role on an app is the person's override from the list, else their
// team role: admin, developer, and reader for a contributor. A refresh
// after the role changes carries the new role.
func TestAppRoleClaims(t *testing.T) {
	f := newAppFix(t)
	contrib, contribID := joinTeam(t, f.admin, "helper@example.test", "contributor", "", "192.0.2.152")
	f.people(t, 1, teamApp(""))
	f.wantAppRole(t, "admin", f.tokens(t, f.admin), "admin")
	devTk := f.tokens(t, f.dev)
	f.wantAppRole(t, "developer", devTk, "developer")
	f.wantAppRole(t, "contributor", f.tokens(t, contrib), "reader")

	// Overrides: raise the contributor, lower the admin and the developer.
	f.people(t, 2, teamApp(`"`+subjectOf(contribID)+`": "admin", "`+subjectOf(f.adminID)+`": "reader", "`+subjectOf(f.devID)+`": "reader"`))
	f.wantAppRole(t, "contributor raised", f.tokens(t, contrib), "admin")
	f.wantAppRole(t, "admin lowered", f.tokens(t, f.admin), "reader")
	// The developer's existing sign-in: the refresh carries the new role.
	rec := f.e.postToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {devTk.RefreshToken}}, f.appID, f.appSecret)
	f.wantAppRole(t, "developer after a refresh", mustTokens(t, rec), "reader")

	// Without hatchyard:app, no app claims.
	code, _ := f.code(t, f.dev, func(q url.Values) { q.Set("scope", "openid email") })
	tk := mustTokens(t, f.exchange(code, testVerifier))
	if c := f.e.idClaims(tk.IDToken); c["groups"] != nil || c["hatchyard_app_role"] != nil || c["immich_role"] != nil {
		t.Fatalf("claims without the scope: %v", c)
	}
	// A refresh that narrows the scope drops them too.
	rec = f.e.postToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {f.tokens(t, f.dev).RefreshToken}, "scope": {"openid"}}, f.appID, f.appSecret)
	if c := f.e.idClaims(mustTokens(t, rec).IDToken); c["groups"] != nil {
		t.Fatalf("claims after narrowing: %v", c)
	}
}

// Sign-in turned off for the server: an app's existing refresh token is
// refused at once.
func TestAppRefreshAfterSignInOff(t *testing.T) {
	f := newAppFix(t)
	f.people(t, 1, teamApp(""))
	tk := f.tokens(t, f.dev)
	if err := f.e.store.setInstallSignIn(f.team, f.row, false); err != nil {
		t.Fatal(err)
	}
	rec := f.e.postToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tk.RefreshToken}}, f.appID, f.appSecret)
	wantOAuthError(t, "refresh with sign-in off", rec, http.StatusBadRequest, "invalid_grant")
}
