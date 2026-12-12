package console

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// doorFix is a team with a server whose front door is ready, made in the
// console's store alone: the server's address is a domain
// (yard.acme.example.test), sign-in is on and its door client was taken.
type doorFix struct {
	e              *testEnv
	admin, dev     *browser
	adminID, devID int64
	team           int64
	row            string
	gw             int64
	client, secret string
}

const doorStackID = "dddddddddddddddddddddddddddddddd"

func newDoorFix(t *testing.T) *doorFix {
	t.Helper()
	e := newInstallEnv(t)
	f := &doorFix{e: e}
	f.admin, f.adminID = e.signedInBrowser("boss@example.test", "192.0.2.150")
	f.dev, f.devID = joinTeam(t, f.admin, "dev@example.test", "developer", "", "192.0.2.151")
	f.team = teamOf(t, e, f.adminID)
	if err := e.store.SetName(f.devID, "Dana Dev"); err != nil {
		t.Fatal(err)
	}
	row, err := newRowID()
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := e.srv.sealer.Seal(row, []byte("an-operator-key"))
	if err != nil {
		t.Fatal(err)
	}
	in := Install{ID: row, TeamID: f.team, AccountID: f.adminID, Name: "Acme", URL: "https://yard.acme.example.test",
		InstallID: doorStackID, SealedKey: sealed, CreatedAt: e.clock.Now()}
	if err := e.store.CreateInstall(in); err != nil {
		t.Fatal(err)
	}
	if err := e.store.setInstallSignIn(f.team, row, true); err != nil {
		t.Fatal(err)
	}
	g, err := e.store.ensureGateway(in, "https://yard.acme.example.test")
	if err != nil {
		t.Fatal(err)
	}
	f.row, f.gw, f.client = row, g.ID, doorClientID(g.ID)
	f.secret = "a-door-secret-" + strings.Repeat("s", 40)
	if err := e.store.putDoorClient(g.ID, f.client, doorClientName, newDoorSecret{Hash: hashToken(f.secret), KeyHash: "k", Sealed: []byte("x")}, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.store.markDoorPushed(g.ID, hashToken(f.secret), e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	return f
}

// doorCall calls a door API route with HTTP Basic id and secret (none when
// both are empty) from addr.
func (f *doorFix) doorCall(method, path, id, secret, body string) *httptest.ResponseRecorder {
	f.e.t.Helper()
	req := httptest.NewRequest(method, testPublicURL+path, strings.NewReader(body))
	req.RemoteAddr = "198.51.100.60:40000"
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if id != "" || secret != "" {
		req.SetBasicAuth(url.QueryEscape(id), url.QueryEscape(secret))
	}
	rec := httptest.NewRecorder()
	f.e.h.ServeHTTP(rec, req)
	return rec
}

// gwNum is a gateway row number as text.
func gwNum(n int64) string { return subjectOf(n) }

func (f *doorFix) membersPath() string { return "/api/door/members?install=" + gwNum(f.gw) }
func (f *doorFix) hostsPath() string   { return "/api/door/hosts?install=" + gwNum(f.gw) }

// The members route answers only the server's own door client, with its
// current secret, compared in constant time; it lists that team alone.
func TestDoorMembersNeedTheServersOwnClient(t *testing.T) {
	f := newDoorFix(t)
	// Another team, with its own server and door.
	other := newDoorFixIn(t, f.e, "out@example.test", "192.0.2.160", "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "https://yard.other.example.test")

	compares := 0
	f.e.srv.onSecretCompare = func() { compares++ }
	for _, c := range []struct {
		name, id, secret string
		want             int
	}{
		{"no credentials", "", "", http.StatusUnauthorized},
		{"wrong secret", f.client, "not-the-secret-" + strings.Repeat("x", 30), http.StatusUnauthorized},
		{"unknown client", "gw-999999", f.secret, http.StatusUnauthorized},
		{"another server's client", other.client, other.secret, http.StatusForbidden},
	} {
		if rec := f.doorCall("GET", f.membersPath(), c.id, c.secret, ""); rec.Code != c.want {
			t.Errorf("%s: %d, want %d: %s", c.name, rec.Code, c.want, rec.Body.String())
		}
	}
	if compares == 0 {
		t.Error("the secret was never compared through compareSecret")
	}
	rec := f.doorCall("GET", f.membersPath(), f.client, f.secret, "")
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("members: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Members []doorMember `json:"members"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	want := []doorMember{{ID: f.adminID, Email: "boss@example.test", Role: "admin"}, {ID: f.devID, Name: "Dana Dev", Email: "dev@example.test", Role: "developer"}}
	if !slices.Equal(out.Members, want) {
		t.Fatalf("members %+v, want %+v", out.Members, want)
	}
	// A bad install number with the right client: refused, never another's.
	for _, q := range []string{"", "?install=", "?install=abc", "?install=" + gwNum(other.gw), "?install=1&install=" + gwNum(f.gw)} {
		if rec := f.doorCall("GET", "/api/door/members"+q, f.client, f.secret, ""); rec.Code != http.StatusForbidden {
			t.Errorf("install %q: %d", q, rec.Code)
		}
	}
	// Sign-in turned off for the server: its client no longer works.
	if _, err := f.e.store.endDoorClient(f.row, f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if rec := f.doorCall("GET", f.membersPath(), f.client, f.secret, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("after sign-in off: %d", rec.Code)
	}
}

// newDoorFixIn is newDoorFix's server for a new account's own team in e.
func newDoorFixIn(t *testing.T, e *testEnv, email, ip, stack, gwURL string) *doorFix {
	t.Helper()
	f := &doorFix{e: e}
	f.admin, f.adminID = e.signedInBrowser(email, ip)
	f.team = teamOf(t, e, f.adminID)
	row, _ := newRowID()
	sealed, _ := e.srv.sealer.Seal(row, []byte("another-operator-key"))
	in := Install{ID: row, TeamID: f.team, AccountID: f.adminID, Name: "Other", URL: gwURL, InstallID: stack, SealedKey: sealed, CreatedAt: e.clock.Now()}
	if err := e.store.CreateInstall(in); err != nil {
		t.Fatal(err)
	}
	if err := e.store.setInstallSignIn(f.team, row, true); err != nil {
		t.Fatal(err)
	}
	g, err := e.store.ensureGateway(in, gwURL)
	if err != nil {
		t.Fatal(err)
	}
	f.row, f.gw, f.client = row, g.ID, doorClientID(g.ID)
	f.secret = "other-door-secret-" + strings.Repeat("o", 40)
	if err := e.store.putDoorClient(g.ID, f.client, doorClientName, newDoorSecret{Hash: hashToken(f.secret), KeyHash: "k", Sealed: []byte("x")}, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.store.markDoorPushed(g.ID, hashToken(f.secret), e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	return f
}

// The door client's calls are capped per client, like the needs API's.
func TestDoorCallsAreLimited(t *testing.T) {
	f := newDoorFix(t)
	for i := 0; i < doorCallsPerMinute; i++ {
		if rec := f.doorCall("GET", f.membersPath(), f.client, f.secret, ""); rec.Code != http.StatusOK {
			t.Fatalf("call %d: %d", i, rec.Code)
		}
	}
	rec := f.doorCall("GET", f.membersPath(), f.client, f.secret, "")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("over the limit: %d", rec.Code)
	}
	f.e.clock.Advance(time.Minute)
	if rec := f.doorCall("GET", f.membersPath(), f.client, f.secret, ""); rec.Code != http.StatusOK {
		t.Fatalf("a minute later: %d", rec.Code)
	}
}

// The previous secret works for 24 hours after a new one, then stops.
func TestDoorOldSecretWorksForADay(t *testing.T) {
	f := newDoorFix(t)
	next := "the-next-door-secret-" + strings.Repeat("n", 30)
	if err := f.e.store.putDoorClient(f.gw, f.client, doorClientName, newDoorSecret{Hash: hashToken(next), KeyHash: "k2", Sealed: []byte("y")}, f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{f.secret, next} {
		if rec := f.doorCall("GET", f.membersPath(), f.client, s, ""); rec.Code != http.StatusOK {
			t.Fatalf("right after: %d", rec.Code)
		}
	}
	f.e.clock.Advance(24*time.Hour + time.Second)
	if rec := f.doorCall("GET", f.membersPath(), f.client, f.secret, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("the old secret a day later: %d", rec.Code)
	}
	if rec := f.doorCall("GET", f.membersPath(), f.client, next, ""); rec.Code != http.StatusOK {
		t.Fatalf("the new secret a day later: %d", rec.Code)
	}
}

// The door's hosts become its exact redirect addresses, each checked
// against the team's own names; a foreign domain is refused.
func TestDoorHostsRefuseForeignDomains(t *testing.T) {
	f := newDoorFix(t)
	if err := f.e.store.SetDomainVerified(f.team, "crm.acme-own.example", "host", f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	// Another team's verified domain is not this team's.
	other := newDoorFixIn(t, f.e, "out@example.test", "192.0.2.161", "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "https://yard.other.example.test")
	if err := f.e.store.SetDomainVerified(other.team, "theirs.example", "host", f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	hosts := []string{
		"crm.acme.example.test",             // an app under the workspace: yes
		"crm.acme-own.example",              // verified by the team: yes
		"evil.example.com",                  // nobody's: no
		"theirs.example",                    // another team's: no
		"a.b.acme.example.test",             // two levels down: no
		"yard.acme.example.test",            // the gateway itself: no
		"console.example.test",              // the console: no
		"hatchyard-setup.acme.example.test", // the setup host: no
		"203-0-113-7.acme.example.test",     // made from an IP: no
		"CRM.acme.example.test",             // not lower case: no
		"crm.other.example.test",            // another team's workspace: no
	}
	body, _ := json.Marshal(map[string]any{"hosts": hosts})
	rec := f.doorCall("PUT", f.hostsPath(), f.client, f.secret, string(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("hosts: %d %s", rec.Code, rec.Body.String())
	}
	var out struct{ Hosts, Refused []string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if want := []string{"crm.acme.example.test", "crm.acme-own.example"}; !slices.Equal(out.Hosts, want) {
		t.Fatalf("accepted %v, want %v", out.Hosts, want)
	}
	if len(out.Refused) != len(hosts)-2 {
		t.Fatalf("refused %v", out.Refused)
	}
	c, err := f.e.store.OAuthClient(f.client)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"https://crm.acme-own.example/.hatchyard/door/callback", "https://crm.acme.example.test/.hatchyard/door/callback"}
	if !slices.Equal(c.RedirectURIs, want) {
		t.Fatalf("redirects %v, want %v", c.RedirectURIs, want)
	}
	// Another server's client cannot set this one's hosts.
	if rec := f.doorCall("PUT", f.hostsPath(), other.client, other.secret, string(body)); rec.Code != http.StatusForbidden {
		t.Fatalf("another server's client: %d", rec.Code)
	}
	// An empty list clears them.
	if rec := f.doorCall("PUT", f.hostsPath(), f.client, f.secret, `{"hosts":[]}`); rec.Code != http.StatusOK {
		t.Fatalf("clear: %d", rec.Code)
	}
	if c, _ := f.e.store.OAuthClient(f.client); len(c.RedirectURIs) != 0 {
		t.Fatalf("after clearing: %v", c.RedirectURIs)
	}
	// Not JSON: refused.
	if rec := f.doorCall("PUT", f.hostsPath(), f.client, f.secret, ""); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("no body: %d", rec.Code)
	}
}

// doorAuthorize is /oauth/authorize for the door client at host.
func (f *doorFix) doorAuthorize(host string, mod func(url.Values)) string {
	q := url.Values{
		"client_id": {f.client}, "response_type": {"code"}, "redirect_uri": {"https://" + host + "/.hatchyard/door/callback"},
		"scope": {"openid email hatchyard:team"}, "state": {testState}, "nonce": {"n-door-0123"},
		"code_challenge": {testChallenge}, "code_challenge_method": {"S256"},
	}
	if mod != nil {
		mod(q)
	}
	return "/oauth/authorize?" + q.Encode()
}

func (f *doorFix) registerHost(t *testing.T, host string) {
	t.Helper()
	if rec := f.doorCall("PUT", f.hostsPath(), f.client, f.secret, `{"hosts":["`+host+`"]}`); rec.Code != http.StatusOK {
		t.Fatalf("register %s: %d %s", host, rec.Code, rec.Body.String())
	}
}

// A signed-in member of the team gets a code at once: no consent page, no
// Choose a plan. The door may ask for openid, email and hatchyard:team
// only, and someone of another team is refused before any code.
func TestDoorSignInIsSilentForTheTeam(t *testing.T) {
	f := newDoorFix(t)
	const host = "crm.acme.example.test"
	cb := "https://" + host + "/.hatchyard/door/callback"
	f.registerHost(t, host)

	rec := f.dev.do("GET", f.doorAuthorize(host, nil), nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != continuePath {
		t.Fatalf("authorize: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = f.dev.do("GET", continuePath, nil)
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, cb+"?") || !strings.Contains(loc, "code=") {
		t.Fatalf("continue: %d %q %s", rec.Code, loc, rec.Body.String())
	}
	// prompt=none works too, straight to the code.
	rec = f.dev.do("GET", f.doorAuthorize(host, func(q url.Values) { q.Set("prompt", "none") }), nil)
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, cb+"?") || !strings.Contains(loc, "code=") {
		t.Fatalf("prompt=none: %d %q", rec.Code, loc)
	}

	// A wider scope is refused back to the door.
	for _, sc := range []string{"openid email profile hatchyard:team", "openid hatchyard:needs", "openid hatchyard:gateway"} {
		rec := f.dev.do("GET", f.doorAuthorize(host, func(q url.Values) { q.Set("scope", sc) }), nil)
		if loc := rec.Header().Get("Location"); !strings.Contains(loc, "error=invalid_scope") {
			t.Errorf("scope %q: %d %q", sc, rec.Code, loc)
		}
	}
	// An address the door did not register is never redirected to.
	if rec := f.dev.do("GET", f.doorAuthorize("evil.example.com", nil), nil); rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
		t.Fatalf("unregistered address: %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// Someone of another team: a page, no code for this team's server.
	out, _ := f.e.signedInBrowser("out@example.test", "192.0.2.170")
	out.do("GET", f.doorAuthorize(host, nil), nil)
	rec = out.do("GET", continuePath, nil)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "This app belongs to another team") ||
		strings.Contains(rec.Header().Get("Location"), "code=") {
		t.Fatalf("another team: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = out.do("GET", f.doorAuthorize(host, func(q url.Values) { q.Set("prompt", "none") }), nil)
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "error=access_denied") || strings.Contains(loc, "code=") {
		t.Fatalf("another team, prompt=none: %q", loc)
	}
}

// The door's code exchange gives an ID token for the door (aud and azp its
// id), with the team claims; the door may not exchange tokens.
func TestDoorTokensAndGrantTypes(t *testing.T) {
	f := newDoorFix(t)
	const host = "crm.acme.example.test"
	f.registerHost(t, host)
	tk := f.doorTokens(t, host)
	claims := f.e.idClaims(tk.IDToken)
	if claims["aud"] != f.client || claims["azp"] != f.client || claims["sub"] != subjectOf(f.devID) ||
		claims["team_id"] != subjectOf(f.team) || claims["role"] != "developer" || claims["email"] != "dev@example.test" {
		t.Fatalf("claims %v", claims)
	}
	if _, ok := claims["name"]; ok {
		t.Error("the door got a profile claim")
	}
	rec := f.e.postToken(url.Values{"grant_type": {grantTokenExchange}, "subject_token": {tk.AccessToken},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:access_token"}}, f.client, f.secret)
	wantOAuthError(t, "token exchange", rec, http.StatusBadRequest, "unauthorized_client")
	// A refresh works and rotates.
	rec = f.e.postToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tk.RefreshToken}}, f.client, f.secret)
	if next := mustTokens(t, rec); next.RefreshToken == "" || next.RefreshToken == tk.RefreshToken {
		t.Fatalf("refresh: %+v", next)
	}
}

// doorTokens signs the developer in through the door client at host and
// exchanges the code.
func (f *doorFix) doorTokens(t *testing.T, host string) tokenBody {
	t.Helper()
	cb := "https://" + host + "/.hatchyard/door/callback"
	rec := f.dev.do("GET", f.doorAuthorize(host, func(q url.Values) { q.Set("prompt", "none") }), nil)
	u, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || u.Query().Get("code") == "" {
		t.Fatalf("no code: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	return mustTokens(t, f.e.postToken(url.Values{"grant_type": {"authorization_code"}, "code": {u.Query().Get("code")},
		"redirect_uri": {cb}, "code_verifier": {testVerifier}}, f.client, f.secret))
}

// Removing a member revokes their door sign-ins (revokeAccountGrants): the
// gateway's next refresh is refused.
func TestRemovingAMemberRevokesTheirDoorSignIns(t *testing.T) {
	f := newDoorFix(t)
	const host = "crm.acme.example.test"
	f.registerHost(t, host)
	tk := f.doorTokens(t, host)
	if _, err := f.e.store.RemoveMember(f.team, f.devID, f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.e.store.db.QueryRow(`SELECT count(*) FROM oauth_refresh_tokens r JOIN oauth_grants g ON g.id = r.grant_id WHERE g.client_id = ?`, f.client).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("%d refresh tokens of the door left", n)
	}
	if err := f.e.store.db.QueryRow(`SELECT count(*) FROM oauth_grants WHERE client_id = ? AND revoked_at IS NULL`, f.client).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d live door grants (%v)", n, err)
	}
	rec := f.e.postToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tk.RefreshToken}}, f.client, f.secret)
	wantOAuthError(t, "refresh after removal", rec, http.StatusBadRequest, "invalid_grant")
}

// No one makes a gw- client by hand, nor gives one a secret.
func TestDoorClientIDsAreKept(t *testing.T) {
	c := oidcHatch
	c.ID = "gw-12"
	if err := CheckClient(c); err == nil || !strings.Contains(err.Error(), "kept for the front doors") {
		t.Fatalf("CheckClient: %v", err)
	}
	f := newDoorFix(t)
	if _, err := NewClientSecret(f.e.store, f.client, f.e.clock.Now()); err == nil {
		t.Fatal("a door client got a secret by hand")
	}
	for _, id := range []string{"gw-1", "gw-42", "gw-1234567890123456789"} {
		if !isDoorClientID(id) {
			t.Errorf("%s is a door client", id)
		}
	}
	for _, id := range []string{"gw-", "gw-0", "gw-01", "gw-1a", "hatch", "xgw-1", "gw-12345678901234567890"} {
		if isDoorClientID(id) {
			t.Errorf("%s is not a door client", id)
		}
	}
}

// secretGateway is newRealGateway (hosted, an order) or newHandGateway
// (hosted false) with a master key, so it can keep a door client.
func (f *mcpFix) secretGateway(t *testing.T, name, idChar string, hosted bool) (*realGateway, string) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sec, err := gateway.NewSecrets(st, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	g, err := gateway.New(st, gateway.Options{Now: f.e.clock.Now, TokenHTTP: handlerClient(f.e.h), Secrets: sec})
	if err != nil {
		t.Fatal(err)
	}
	op, _, err := g.CreateKey(context.Background(), "ops", []string{gateway.OperatorGrant})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(g.Handler())
	t.Cleanup(srv.Close)
	id, _ := newRowID()
	sealed, err := f.e.srv.sealer.Seal(id, []byte(op))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.e.store.CreateInstall(Install{ID: id, TeamID: f.team, AccountID: f.adminID, Name: name, URL: srv.URL,
		InstallID: strings.Repeat(idChar, 32), SealedKey: sealed, CreatedAt: f.e.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	if hosted {
		now := ts(f.e.clock.Now())
		if _, err := f.e.store.db.Exec(`INSERT INTO orders (id, account_id, team_id, name, state, token_expires_at, region, size, image, install_row, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'ready', ?, 'nyc3', 's-2vcpu-4gb', 'ubuntu-24-04-x64', ?, ?, ?)`,
			strings.Repeat(idChar, 32), f.adminID, f.team, name, now, id, now, now); err != nil {
			t.Fatal(err)
		}
	}
	return &realGateway{g: g, srv: srv, row: id}, op
}

// gatewayRow is the mcp_gateways id of install row.
func (f *mcpFix) gatewayRow(t *testing.T, row string) int64 {
	t.Helper()
	var id int64
	if err := f.e.store.db.QueryRow(`SELECT id FROM mcp_gateways WHERE install_row = ?`, row).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// The door client goes with the sign-in policy: to a hosted server at once,
// to one added by hand only once sign-in is turned on; turned off, it is
// cleared there and stops working here. A new operator key makes a new
// secret, and the old one still works for a day.
func TestDoorClientIsPushedWithSignIn(t *testing.T) {
	f := newMCPFix(t)
	ctx := context.Background()
	hosted, _ := f.secretGateway(t, "Hosted", "d", true)
	hand, _ := f.secretGateway(t, "Home lab", "e", false)
	f.e.srv.SweepIssuers(ctx)

	v := hosted.g.DoorClient()
	gid := f.gatewayRow(t, hosted.row)
	if !v.Set || v.ClientID != doorClientID(gid) || v.Issuer != testPublicURL || v.TeamID != subjectOf(f.team) || v.InstallID != gid {
		t.Fatalf("hosted door client %+v", v)
	}
	if hand.g.DoorClient().Set {
		t.Fatal("a hand-added server got a door client before sign-in was on")
	}
	c, err := f.e.store.OAuthClient(v.ClientID)
	if err != nil || c.Disabled || c.SecretHash == "" || len(c.RedirectURIs) != 0 {
		t.Fatalf("the console's door client %+v (%v)", c, err)
	}
	// The sweep again: nothing new is sent, the secret stays.
	before, _ := f.e.store.doorClientOf(gid)
	f.e.srv.SweepIssuers(ctx)
	if after, _ := f.e.store.doorClientOf(gid); after.PushedAt != before.PushedAt || !bytes.Equal(after.SealedSecret, before.SealedSecret) {
		t.Fatal("the sweep sent the door client again")
	}

	if rec := f.signIn(f.admin, hand.row, "on"); rec.Code != http.StatusOK {
		t.Fatalf("sign-in on: %d %s", rec.Code, rec.Body.String())
	}
	hv := hand.g.DoorClient()
	if !hv.Set || hv.ClientID != doorClientID(f.gatewayRow(t, hand.row)) {
		t.Fatalf("hand-added door client after sign-in on: %+v", hv)
	}
	if rec := f.signIn(f.admin, hand.row, "off"); rec.Code != http.StatusOK {
		t.Fatalf("sign-in off: %d", rec.Code)
	}
	if hand.g.DoorClient().Set {
		t.Fatal("sign-in off left the door client on the server")
	}
	if c, err := f.e.store.OAuthClient(hv.ClientID); err != nil || !c.Disabled {
		t.Fatalf("sign-in off left the console's door client on: %+v (%v)", c, err)
	}

	// A new operator key: a new secret, pushed; the old one works a day.
	old := before
	op2, _, err := hosted.g.CreateKey(ctx, "ops2", []string{gateway.OperatorGrant})
	if err != nil {
		t.Fatal(err)
	}
	sealed, _ := f.e.srv.sealer.Seal(hosted.row, []byte(op2))
	if _, err := f.e.store.db.Exec(`UPDATE installs SET sealed_key = ? WHERE id = ?`, sealed, hosted.row); err != nil {
		t.Fatal(err)
	}
	f.e.srv.SweepIssuers(ctx)
	now, _ := f.e.store.doorClientOf(gid)
	if bytes.Equal(now.SealedSecret, old.SealedSecret) || now.KeyHash == old.KeyHash {
		t.Fatal("a new operator key kept the old door secret")
	}
	c, _ = f.e.store.OAuthClient(v.ClientID)
	if c.OldSecretUntil.IsZero() || !c.OldSecretUntil.Equal(f.e.clock.Now().Add(oldClientSecretFor)) {
		t.Fatalf("the old secret's end %v", c.OldSecretUntil)
	}
	var n int
	if err := f.e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE action = 'door_client_rotated'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rotations recorded %d (%v)", n, err)
	}
}

// A verified domain removed, or a server moved to a new domain, takes the
// door's sign-in addresses under it away at once.
func TestDoorRedirectsFollowDomainChanges(t *testing.T) {
	f := newDoorFix(t)
	if err := f.e.store.SetDomainVerified(f.team, "crm.acme-own.example", "host", f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	body := `{"hosts":["crm.acme.example.test","crm.acme-own.example"]}`
	if rec := f.doorCall("PUT", f.hostsPath(), f.client, f.secret, body); rec.Code != http.StatusOK {
		t.Fatalf("hosts: %d", rec.Code)
	}
	redirects := func() []string {
		c, err := f.e.store.OAuthClient(f.client)
		if err != nil {
			t.Fatal(err)
		}
		return c.RedirectURIs
	}
	if err := f.e.store.ForgetDomainVerified(f.team, "crm.acme-own.example"); err != nil {
		t.Fatal(err)
	}
	f.e.srv.recheckDoorRedirects(context.Background(), f.team, "")
	if r := redirects(); !slices.Equal(r, []string{"https://crm.acme.example.test/.hatchyard/door/callback"}) {
		t.Fatalf("after the domain went: %v", r)
	}
	if _, err := f.e.store.db.Exec(`UPDATE installs SET url = 'https://yard.new.example.test' WHERE id = ?`, f.row); err != nil {
		t.Fatal(err)
	}
	f.e.srv.recheckDoorRedirects(context.Background(), 0, doorStackID)
	if r := redirects(); len(r) != 0 {
		t.Fatalf("after the move: %v", r)
	}
}
