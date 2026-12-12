package console

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// tokenFor drives a whole sign-in for b on server A and returns its tokens.
func (f *mcpFix) tokenFor(t *testing.T, b *browser) mcpTokens {
	t.Helper()
	ans, _ := f.consent(t, b, f.a.srv.URL, nil)
	return mustMCPTokens(t, f.e.postToken(f.codeForm(ans.Get("code"), f.a.srv.URL), "", ""))
}

func (f *mcpFix) refresh(tok string) url.Values {
	return url.Values{"grant_type": {"refresh_token"}, "client_id": {f.client}, "refresh_token": {tok}}
}

// A client that sends the same refresh twice at once gets the same refresh
// token back; shown again after the race window, it ends the grant.
func TestMCPRefreshRepeatGetsTheSameRefreshToken(t *testing.T) {
	f := newMCPFix(t)
	e := f.e
	tk := f.tokenFor(t, f.admin)
	first := mustMCPTokens(t, e.postToken(f.refresh(tk.RefreshToken), "", ""))
	e.clock.Advance(5 * time.Second)
	again := mustMCPTokens(t, e.postToken(f.refresh(tk.RefreshToken), "", ""))
	if again.RefreshToken != first.RefreshToken {
		t.Fatal("a repeat within the race window got another refresh token")
	}
	if _, err := f.tools(f.a, again.AccessToken); err != nil {
		t.Fatalf("the repeat's access token: %v", err)
	}
	next := mustMCPTokens(t, e.postToken(f.refresh(first.RefreshToken), "", ""))
	e.clock.Advance(mcpRefreshRace)
	wantOAuthError(t, "spent token after the window", e.postToken(f.refresh(tk.RefreshToken), "", ""), http.StatusBadRequest, "invalid_grant")
	wantOAuthError(t, "after reuse", e.postToken(f.refresh(next.RefreshToken), "", ""), http.StatusBadRequest, "invalid_grant")
}

// Allow applies only to the request the page showed: another sign-in
// started in the same browser since is shown, not allowed unseen.
func TestMCPConsentIsBoundToTheRequestShown(t *testing.T) {
	f := newMCPFix(t)
	b := f.admin
	if rec := b.do("GET", f.authorizeURL(f.a.srv.URL, nil), nil); rec.Header().Get("Location") != consentPath {
		t.Fatalf("authorize: %d", rec.Code)
	}
	page := b.do("GET", consentPath, nil).Body.String()
	// Another page starts a sign-in for its own client in this browser.
	evil := f.register(t, map[string]any{"client_name": "Evil", "redirect_uris": []string{"https://evil.example.test/cb"}})
	f.client, f.redirect = evil, "https://evil.example.test/cb"
	if rec := b.do("GET", f.authorizeURL(f.a.srv.URL, nil), nil); rec.Header().Get("Location") != consentPath {
		t.Fatalf("second authorize: %d", rec.Code)
	}
	rec := b.do("POST", consentPath, url.Values{"csrf": {csrfField.FindStringSubmatch(page)[1]}, "scope": {hiddenField(t, page, "scope")},
		"request": {hiddenField(t, page, "request")}, "decision": {"allow"}})
	if rec.Code != http.StatusOK || rec.Header().Get("Location") != "" || !strings.Contains(rec.Body.String(), "Evil") ||
		!strings.Contains(rec.Body.String(), "Another app asked to connect") {
		t.Fatalf("an Allow for one request applied to another: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if f.e.audited(t, "mcp_code_issued") != 0 {
		t.Fatal("a code was issued")
	}
}

// Only the apps in gatewayExchangeClients may ask for hatchyard:gateway or
// exchange for a gateway token.
func TestMCPOnlyListedAppsGetGatewayTokens(t *testing.T) {
	f := newMCPFix(t)
	e := f.e
	secret := e.addClient(otherClient)
	oe := &oidcEnv{testEnv: e, acct: f.adminID}
	rec := f.admin.do("GET", authorizeQuery(func(q url.Values) {
		q.Set("client_id", otherClient.ID)
		q.Set("scope", "openid "+gateway.GatewayScope)
	}), nil)
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "error=invalid_scope") {
		t.Fatalf("another app asked for the gateway scope: %d %q", rec.Code, loc)
	}
	code := oe.mustCode(f.admin, func(q url.Values) { q.Set("client_id", otherClient.ID); q.Set("scope", "openid") }).Get("code")
	person := mustTokens(t, e.postToken(codeForm(code), otherClient.ID, secret)).AccessToken
	form := url.Values{"grant_type": {grantTokenExchange}, "subject_token": {person}, "subject_token_type": {tokenTypeAccess}, "resource": {f.a.srv.URL}}
	wantOAuthError(t, "another app's exchange", e.postToken(form, otherClient.ID, secret), http.StatusBadRequest, "unauthorized_client")
}

// Past the cap, the oldest client nobody allowed goes; allowed ones stay.
func TestMCPUnusedClientsEvictOldest(t *testing.T) {
	f := newMCPFix(t)
	st := f.e.store
	now := f.e.clock.Now()
	ids := []string{"dyn-aaaaaaaaaaaaaaaaaaaaaaaaaa", "dyn-bbbbbbbbbbbbbbbbbbbbbbbbbb", "dyn-cccccccccccccccccccccccc"}
	f.consent(t, f.admin, f.a.srv.URL, nil) // f.client is allowed, so not counted
	for i, id := range ids {
		if err := st.addMCPClient(mcpClient{ID: id, Name: "x", RedirectURIs: []string{mcpRedirect}, CreatedAt: now.Add(time.Duration(i) * time.Second)}, 3); err != nil {
			t.Fatal(err)
		}
	}
	// f.newMCPFix registered nothing else unused, so the cap of 3 is full.
	if err := st.addMCPClient(mcpClient{ID: "dyn-dddddddddddddddddddddddddd", Name: "x", RedirectURIs: []string{mcpRedirect}, CreatedAt: now.Add(time.Minute)}, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := st.mcpClient(ids[0]); err == nil {
		t.Fatal("the oldest unused client was kept past the cap")
	}
	for _, id := range append(ids[1:], f.client, "dyn-dddddddddddddddddddddddddd") {
		if _, err := st.mcpClient(id); err != nil {
			t.Fatalf("client %s went: %v", id, err)
		}
	}
	// A client id the console no longer knows: the page says what to do.
	f.client = ids[0]
	rec := f.admin.do("GET", f.authorizeURL(f.a.srv.URL, nil), nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "remove the Hatchyard connector and add it again") {
		t.Fatalf("unknown client: %d", rec.Code)
	}
}

func TestRegisterKeyGroupsIPv6By64(t *testing.T) {
	if a, b := registerKey("2001:db8:1:2::1"), registerKey("2001:db8:1:2:ffff::9"); a != b || a != "2001:db8:1:2::/64" {
		t.Fatalf("v6 keys %q %q", a, b)
	}
	if k := registerKey("192.0.2.7"); k != "192.0.2.7" {
		t.Fatalf("v4 key %q", k)
	}
}

var revokePath = regexp.MustCompile(`/installs/[^/"]+/connections/([0-9a-f]{32})/revoke`)

// A member disconnects their own apps; a team admin anyone's; a developer
// not another member's.
func TestMCPDisconnect(t *testing.T) {
	f := newMCPFix(t)
	e := f.e
	tk := f.tokenFor(t, f.con)
	keys := "/installs/" + f.a.row + "/keys"
	m := revokePath.FindStringSubmatch(f.admin.do("GET", keys, nil).Body.String())
	if m == nil {
		t.Fatal("the admin does not see the contributor's app")
	}
	if strings.Contains(f.dev.do("GET", keys, nil).Body.String(), m[1]) {
		t.Fatal("a developer sees another member's app")
	}
	rec := f.dev.do("POST", "/installs/"+f.a.row+"/connections/"+m[1]+"/revoke", url.Values{"csrf": {f.dev.csrf("/account")}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("a developer disconnected another member's app: %d", rec.Code)
	}
	mustMCPTokens(t, e.postToken(f.refresh(tk.RefreshToken), "", ""))
	tk = f.tokenFor(t, f.con)
	// The contributor disconnects every app of theirs listed.
	for _, m := range revokePath.FindAllStringSubmatch(f.con.do("GET", keys, nil).Body.String(), -1) {
		rec = f.con.do("POST", "/installs/"+f.a.row+"/connections/"+m[1]+"/revoke", url.Values{"csrf": {f.con.csrf("/account")}})
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Disconnected") {
			t.Fatalf("own disconnect: %d", rec.Code)
		}
	}
	wantOAuthError(t, "after disconnect", e.postToken(f.refresh(tk.RefreshToken), "", ""), http.StatusBadRequest, "invalid_grant")
}

// A token never outlives the member's time in the team.
func TestMCPTokenEndsWithMembership(t *testing.T) {
	f := newMCPFix(t)
	m, err := f.e.store.MembershipOf(f.conID)
	if err != nil || m.Expires.IsZero() {
		t.Fatalf("contributor membership %+v %v", m, err)
	}
	f.e.clock.Advance(m.Expires.Add(-2 * time.Minute).Sub(f.e.clock.Now()))
	f.con.mustSignIn("con@example.test", "a long test password")
	ans, _ := f.consent(t, f.con, f.a.srv.URL, nil)
	rec := f.e.postToken(f.codeForm(ans.Get("code"), f.a.srv.URL), "", "")
	if n := int(jsonMap(t, rec)["expires_in"].(float64)); rec.Code != http.StatusOK || n > 120 {
		t.Fatalf("a token past the membership's end: %d %d", rec.Code, n)
	}
}

// While a moved server is told its new address, refresh is refused for a
// while but the grant is kept.
func TestMCPGatewayNotReadyKeepsTheGrant(t *testing.T) {
	f := newMCPFix(t)
	e := f.e
	tk := f.tokenFor(t, f.admin)
	if _, err := e.store.db.Exec(`UPDATE mcp_gateways SET issuer_set_at = NULL`); err != nil {
		t.Fatal(err)
	}
	wantOAuthError(t, "not ready", e.postToken(f.refresh(tk.RefreshToken), "", ""), http.StatusServiceUnavailable, "temporarily_unavailable")
	e.srv.SweepIssuers(context.Background())
	mustMCPTokens(t, e.postToken(f.refresh(tk.RefreshToken), "", ""))
}
