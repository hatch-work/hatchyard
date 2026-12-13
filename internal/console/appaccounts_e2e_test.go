package console

// End-to-end sign-in to an app with its own client: a relying party that
// checks tokens with the standard library only (oidctest) plays the app,
// and every step goes through HTTP: the server's door client asks for the
// app's client and sends its people, members sign in in browsers, and the
// app exchanges, refreshes and reads userinfo.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/oidc/oidctest"
)

// appE2E is a team's server with the door ready, a contributor besides the
// admin and the developer, and an HTTP client to the console.
type appE2E struct {
	*doorFix
	hc       *http.Client
	contrib  *browser
	contribI int64
}

func newAppE2E(t *testing.T) *appE2E {
	t.Helper()
	f := newDoorFix(t)
	contrib, id := joinTeam(t, f.admin, "helper@example.test", "contributor", "", "192.0.2.153")
	return &appE2E{doorFix: f, hc: handlerClient(f.e.h), contrib: contrib, contribI: id}
}

// call sends a door call with the door client's credentials over HTTP.
func (f *appE2E) call(t *testing.T, method, path, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, testPublicURL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.SetBasicAuth(url.QueryEscape(f.client), url.QueryEscape(f.secret))
	resp, err := f.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// app asks for app's client on host over HTTP and answers a relying party
// for it, asking for the app scope.
func (f *appE2E) app(t *testing.T, app, host string) *oidctest.RP {
	t.Helper()
	code, b := f.call(t, "PUT", "/api/door/app-client?install="+gwNum(f.gw),
		`{"app":"`+app+`","redirect_paths":["/oauth/oidc/callback"],"hosts":["`+host+`"],"new_secret":false}`)
	var out appClientAnswer
	if code != http.StatusOK || json.Unmarshal(b, &out) != nil || out.ClientSecret == "" {
		t.Fatalf("app client: %d %s", code, b)
	}
	rp := oidctest.New(t, testPublicURL, f.hc, out.ClientID, out.ClientSecret)
	rp.Now = f.e.clock.Now
	rp.Redirect = "https://" + host + "/oauth/oidc/callback"
	rp.Scope = "openid email profile hatchyard:app"
	return rp
}

// people sends the people list over HTTP.
func (f *appE2E) people(t *testing.T, body string) {
	t.Helper()
	if code, b := f.call(t, "PUT", "/api/door/people?install="+gwNum(f.gw), body); code != http.StatusOK {
		t.Fatalf("people: %d %s", code, b)
	}
}

// signIn signs b in to rp's app and exchanges the code; extra goes on the
// authorize request, and noVerifier exchanges without a verifier.
func signIn(t *testing.T, rp *oidctest.RP, b *browser, extra url.Values, noVerifier bool) (oidctest.Tokens, map[string]any, error) {
	t.Helper()
	u, verifier, _, nonce := rp.AuthorizeURL(extra)
	code, err := rp.Callback(follow(t, b, u))
	if err != nil {
		return oidctest.Tokens{}, nil, err
	}
	if noVerifier {
		verifier = ""
	}
	tok, err := rp.Exchange(code, verifier)
	if err != nil {
		return oidctest.Tokens{}, nil, err
	}
	claims, err := rp.CheckIDToken(tok.ID, nonce)
	if err != nil {
		t.Fatalf("the ID token does not check out: %v", err)
	}
	return tok, claims, nil
}

// userinfo reads userinfo with access over HTTP.
func (f *appE2E) userinfo(t *testing.T, access string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("GET", testPublicURL+"/api/oauth/userinfo", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	resp, err := f.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

// wantRole checks the app claims in c for role.
func wantRole(t *testing.T, name string, c map[string]any, role string) {
	t.Helper()
	immich := "user"
	if role == "admin" {
		immich = "admin"
	}
	g, _ := c["groups"].([]any)
	if len(g) != 1 || g[0] != role || c["hatchyard_app_role"] != role || c["immich_role"] != immich {
		t.Errorf("%s: claims %v, want role %s", name, c, role)
	}
}

// wantRefused checks that err is the token endpoint's refusal code.
func wantRefused(t *testing.T, name string, err error, code string) {
	t.Helper()
	var te *oidctest.TokenError
	if !errors.As(err, &te) || te.Code != code {
		t.Errorf("%s: %v, want %s", name, err, code)
	}
}

func TestAppSignInEndToEnd(t *testing.T) {
	f := newAppE2E(t)
	rp := f.app(t, testApp, appHost)
	f.people(t, `{"version":1,"apps":[{"app":"`+testApp+`","member_scope":"team","members":[],"roles":{}}]}`)

	// Each role, in the ID token and from userinfo.
	toks := map[string]oidctest.Tokens{}
	for _, c := range []struct {
		name string
		b    *browser
		role string
	}{{"admin", f.admin, "admin"}, {"developer", f.dev, "developer"}, {"contributor", f.contrib, "reader"}} {
		tok, claims, err := signIn(t, rp, c.b, nil, false)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		wantRole(t, c.name, claims, c.role)
		code, info := f.userinfo(t, tok.Access)
		if code != http.StatusOK {
			t.Fatalf("%s userinfo: %d", c.name, code)
		}
		wantRole(t, c.name+" userinfo", info, c.role)
		toks[c.name] = tok
	}

	// A role override, then a refresh: the new role.
	f.people(t, `{"version":2,"apps":[{"app":"`+testApp+`","member_scope":"team","members":[],"roles":{"`+subjectOf(f.devID)+`":"admin"}}]}`)
	next, err := rp.Refresh(toks["developer"].Refresh)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := rp.CheckIDToken(next.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	wantRole(t, "developer raised", claims, "admin")
	if _, info := f.userinfo(t, next.Access); info["hatchyard_app_role"] != "admin" {
		t.Errorf("userinfo after the override: %v", info)
	}
	toks["developer"] = next

	// Off a listed app: the refresh is refused, and so is a new sign-in.
	f.people(t, `{"version":3,"apps":[{"app":"`+testApp+`","member_scope":"listed","members":[`+subjectOf(f.contribI)+`],"roles":{}}]}`)
	_, err = rp.Refresh(toks["developer"].Refresh)
	wantRefused(t, "refresh off the list", err, "invalid_grant")
	if _, _, err := signIn(t, rp, f.dev, url.Values{"prompt": {"none"}}, false); err == nil || !strings.Contains(err.Error(), "access_denied") {
		t.Errorf("sign-in off the list: %v", err)
	}
	// A team admin is not listed but passes.
	if _, _, err := signIn(t, rp, f.admin, nil, false); err != nil {
		t.Errorf("an admin on a listed app: %v", err)
	}

	// Removed from the team: the refresh is refused.
	if rec := f.admin.do("POST", "/team/members/"+itoa(f.contribI)+"/remove", url.Values{"csrf": {f.admin.csrf("/team")}}); rec.Code != http.StatusOK && rec.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body.String())
	}
	_, err = rp.Refresh(toks["contributor"].Refresh)
	wantRefused(t, "refresh after leaving the team", err, "invalid_grant")

	// The client deleted: refresh and userinfo stop.
	admin := toks["admin"]
	if code, b := f.call(t, "DELETE", "/api/door/app-client?install="+gwNum(f.gw)+"&app="+testApp, ""); code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", code, b)
	}
	_, err = rp.Refresh(admin.Refresh)
	wantRefused(t, "refresh after delete", err, "invalid_client")
	if code, _ := f.userinfo(t, admin.Access); code != http.StatusUnauthorized {
		t.Errorf("userinfo after delete: %d", code)
	}
}

// An app missing from the latest people list signs nobody in, even one
// that was on an earlier list.
func TestAppMissingFromPeopleEndToEnd(t *testing.T) {
	f := newAppE2E(t)
	other := strings.Repeat("e", 32)
	rp := f.app(t, other, "notes.acme.example.test")
	f.people(t, `{"version":1,"apps":[{"app":"`+other+`","member_scope":"team"}]}`)
	if _, _, err := signIn(t, rp, f.dev, nil, false); err != nil {
		t.Fatalf("on the list: %v", err)
	}
	f.people(t, `{"version":2,"apps":[{"app":"`+testApp+`","member_scope":"team"}]}`)
	if _, _, err := signIn(t, rp, f.admin, url.Values{"prompt": {"none"}}, false); err == nil || !strings.Contains(err.Error(), "access_denied") {
		t.Errorf("an app not in the latest list: %v", err)
	}
}

// Without PKCE, with a nonce: an app's client signs in; the front door and
// a hand-made client are refused.
func TestNoPKCEEndToEnd(t *testing.T) {
	f := newAppE2E(t)
	rp := f.app(t, testApp, appHost)
	f.people(t, `{"version":1,"apps":[{"app":"`+testApp+`","member_scope":"team"}]}`)
	noPKCE := url.Values{"code_challenge": nil, "code_challenge_method": nil}
	tok, claims, err := signIn(t, rp, f.dev, noPKCE, true)
	if err != nil || tok.Access == "" {
		t.Fatalf("an app client without PKCE: %v", err)
	}
	wantRole(t, "no PKCE", claims, "developer")

	// The door.
	if code, b := f.call(t, "PUT", "/api/door/hosts?install="+gwNum(f.gw), `{"hosts":["crm.acme.example.test"]}`); code != http.StatusOK {
		t.Fatalf("hosts: %d %s", code, b)
	}
	door := oidctest.New(t, testPublicURL, f.hc, f.client, f.secret)
	door.Now, door.Redirect, door.Scope = f.e.clock.Now, "https://crm.acme.example.test/.hatchyard/door/callback", "openid email hatchyard:team"
	if _, _, err := signIn(t, door, f.dev, noPKCE, true); err == nil || !strings.Contains(err.Error(), "invalid_request") {
		t.Errorf("the door without PKCE: %v", err)
	}
	if _, _, err := signIn(t, door, f.dev, nil, false); err != nil {
		t.Errorf("the door with PKCE: %v", err)
	}

	// A hand-made client.
	secret, err := AddClient(f.e.store, NewClient{ID: "notes-app", RedirectURIs: []string{"https://notes.example.test/cb"}, AfterSignupURI: "https://notes.example.test/"}, f.e.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	hand := oidctest.New(t, testPublicURL, f.hc, "notes-app", secret)
	hand.Now, hand.Redirect, hand.Scope = f.e.clock.Now, "https://notes.example.test/cb", "openid email"
	if _, _, err := signIn(t, hand, f.dev, noPKCE, true); err == nil || !strings.Contains(err.Error(), "invalid_request") {
		t.Errorf("a hand-made client without PKCE: %v", err)
	}
}

// One app's client cannot redeem a code issued to another's.
func TestAppCodeIsTheClientsOwnEndToEnd(t *testing.T) {
	f := newAppE2E(t)
	appB := strings.Repeat("b", 32)
	rpA := f.app(t, testApp, appHost)
	rpB := f.app(t, appB, "notes.acme.example.test")
	f.people(t, `{"version":1,"apps":[{"app":"`+testApp+`","member_scope":"team"},{"app":"`+appB+`","member_scope":"team"}]}`)
	u, verifier, _, _ := rpB.AuthorizeURL(nil)
	code, err := rpB.Callback(follow(t, f.dev, u))
	if err != nil {
		t.Fatal(err)
	}
	// A presents B's code, with B's redirect address and verifier.
	saved := rpA.Redirect
	rpA.Redirect = rpB.Redirect
	_, err = rpA.Exchange(code, verifier)
	rpA.Redirect = saved
	wantRefused(t, "A redeeming B's code", err, "invalid_grant")
	// B's code still works for B: the other client's attempt changed nothing.
	if _, err := rpB.Exchange(code, verifier); err != nil {
		t.Errorf("B's own code after A tried it: %v", err)
	}
}
