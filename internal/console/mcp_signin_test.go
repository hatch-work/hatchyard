package console

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// newHandGateway starts a gateway like newRealGateway, but stores it as a
// workspace the team added by hand: no order. tlsOn false serves it over
// plain http.
func (f *mcpFix) newHandGateway(t *testing.T, name, idChar string, tlsOn bool) *realGateway {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	g, err := gateway.New(st, gateway.Options{Now: f.e.clock.Now, TokenHTTP: handlerClient(f.e.h)})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := g.RegisterBundle(ctx, toolsBundle("apps", "read", "deploy", "admin")); err != nil {
		t.Fatal(err)
	}
	op, _, err := g.CreateKey(ctx, "ops", []string{gateway.OperatorGrant})
	if err != nil {
		t.Fatal(err)
	}
	var srv *httptest.Server
	if tlsOn {
		srv = httptest.NewTLSServer(g.Handler())
	} else {
		srv = httptest.NewServer(g.Handler())
	}
	t.Cleanup(srv.Close)
	id, err := newRowID()
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := f.e.srv.sealer.Seal(id, []byte(op))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.e.store.CreateInstall(Install{ID: id, TeamID: f.team, AccountID: f.adminID, Name: name, URL: srv.URL,
		InstallID: strings.Repeat(idChar, 32), SealedKey: sealed, CreatedAt: f.e.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	return &realGateway{g: g, srv: srv, row: id}
}

func (f *mcpFix) signIn(b *browser, row, action string) *httptest.ResponseRecorder {
	return b.do("POST", "/installs/"+row+"/signin", url.Values{"csrf": {b.csrf("/account")}, "action": {action}})
}

func optedIn(t *testing.T, e *testEnv, row string) bool {
	t.Helper()
	on, err := e.store.installSignIn(row)
	if err != nil {
		t.Fatal(err)
	}
	return on
}

// A team admin turns sign-in on for a hand-added workspace: the policy is
// sent at once, apps sign in, and the sweep keeps it. Turned off, the
// policy is cleared, apps are disconnected and no new token is made.
func TestSignInOptInOnAndOff(t *testing.T) {
	f := newMCPFix(t)
	e := f.e
	h := f.newHandGateway(t, "Home lab", "c", true)
	settings := "/installs/" + h.row + "/edit"

	// Off by default, and the sweep leaves it alone.
	e.srv.SweepIssuers(context.Background())
	if h.g.TrustedIssuerPolicy() != nil {
		t.Fatal("the sweep told a hand-added gateway before sign-in was turned on")
	}
	page := f.admin.do("GET", settings, nil).Body.String()
	if !strings.Contains(page, "Sign-in for AI apps") || !strings.Contains(page, `value="on"`) {
		t.Fatalf("settings page lacks the Turn on button:\n%s", page)
	}

	// Only a team admin may turn it on; the developer sees no button.
	if page := f.dev.do("GET", settings, nil).Body.String(); strings.Contains(page, `value="on"`) || !strings.Contains(page, "Only a team admin can turn sign-in on or off") {
		t.Fatal("a developer was offered the switch")
	}
	for _, b := range []*browser{f.dev, f.con} {
		if rec := f.signIn(b, h.row, "on"); rec.Code != http.StatusForbidden {
			t.Fatalf("a non-admin turned sign-in on: %d", rec.Code)
		}
	}
	// Without the form's CSRF token: refused.
	if rec := f.admin.do("POST", "/installs/"+h.row+"/signin", url.Values{"action": {"on"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("no csrf: %d", rec.Code)
	}
	if h.g.TrustedIssuerPolicy() != nil || optedIn(t, e, h.row) {
		t.Fatal("a refused request turned sign-in on")
	}
	// Before: no token for it.
	rec := f.admin.do("GET", f.authorizeURL(h.srv.URL, nil), nil)
	if rec.Header().Get("Location") != consentPath {
		t.Fatalf("authorize: %d", rec.Code)
	}
	if q := refusedBack(t, f.admin.do("GET", consentPath, nil), f.redirect); q.Get("error") != "invalid_target" {
		t.Fatalf("a hand-added gateway was a resource before sign-in: %v", q)
	}

	// The admin turns it on: pushed at once.
	rec = f.signIn(f.admin, h.row, "on")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Sign-in is on.") {
		t.Fatalf("turn on: %d %s", rec.Code, rec.Body.String())
	}
	p := h.g.TrustedIssuerPolicy()
	if p == nil || p.Audience != h.srv.URL || p.Issuer != testPublicURL {
		t.Fatalf("policy after turning on: %+v", p)
	}
	if !optedIn(t, e, h.row) || e.audited(t, "gateway_signin_on") != 1 {
		t.Fatal("turning on was not saved or audited")
	}
	if page := f.admin.do("GET", settings, nil).Body.String(); !strings.Contains(page, `value="off"`) {
		t.Fatal("the settings page does not offer Turn off")
	}

	// An app signs in and calls the gateway.
	ans, _ := f.consent(t, f.admin, h.srv.URL, nil)
	tk := mustMCPTokens(t, e.postToken(f.codeForm(ans.Get("code"), h.srv.URL), "", ""))
	if tools, err := f.tools(h, tk.AccessToken); err != nil || len(tools) == 0 {
		t.Fatalf("tools with a sign-in token: %v %v", tools, err)
	}

	// The sweep includes it: a policy lost on the gateway is put back.
	if err := h.g.SetTrustedIssuer(nil); err != nil {
		t.Fatal(err)
	}
	e.srv.SweepIssuers(context.Background())
	if q := h.g.TrustedIssuerPolicy(); q == nil || *q != *p {
		t.Fatalf("the sweep did not put back an opted-in gateway's policy: %+v", q)
	}

	// A code given out before turning off, exchanged after.
	pending, _ := f.consent(t, f.admin, h.srv.URL, nil)

	// Turned off: cleared on the gateway, apps disconnected.
	rec = f.signIn(f.admin, h.row, "off")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Sign-in is off.") {
		t.Fatalf("turn off: %d %s", rec.Code, rec.Body.String())
	}
	if h.g.TrustedIssuerPolicy() != nil || optedIn(t, e, h.row) || e.audited(t, "gateway_signin_off") != 1 {
		t.Fatal("turning off did not clear the policy, the setting or the audit")
	}
	if _, err := f.tools(h, tk.AccessToken); err == nil {
		t.Fatal("the gateway still took a sign-in token after turning off")
	}
	wantOAuthError(t, "refresh after off", e.postToken(f.refresh(tk.RefreshToken), "", ""), http.StatusBadRequest, "invalid_grant")
	wantOAuthError(t, "code after off", e.postToken(f.codeForm(pending.Get("code"), h.srv.URL), "", ""), http.StatusBadRequest, "invalid_grant")
	rec = f.admin.do("GET", f.authorizeURL(h.srv.URL, nil), nil)
	if rec.Header().Get("Location") != consentPath {
		t.Fatalf("authorize: %d", rec.Code)
	}
	if q := refusedBack(t, f.admin.do("GET", consentPath, nil), f.redirect); q.Get("error") != "invalid_target" {
		t.Fatalf("a new sign-in after off: %v", q)
	}

	// The sweep skips it again; the ordered servers keep theirs.
	e.srv.SweepIssuers(context.Background())
	if h.g.TrustedIssuerPolicy() != nil {
		t.Fatal("the sweep put back a policy that was turned off")
	}
	if f.a.g.TrustedIssuerPolicy() == nil || f.b.g.TrustedIssuerPolicy() == nil {
		t.Fatal("ordered servers lost their policy")
	}
	// Another workspace's apps were not touched.
	mustMCPTokens(t, e.postToken(f.refresh(f.tokenFor(t, f.admin).RefreshToken), "", ""))
}

// An ordered server is always on: no switch, and a post cannot turn it
// off.
func TestSignInOrderedAlwaysOn(t *testing.T) {
	f := newMCPFix(t)
	page := f.admin.do("GET", "/installs/"+f.a.row+"/edit", nil).Body.String()
	if !strings.Contains(page, "sign-in is always on") || strings.Contains(page, `value="off"`) {
		t.Fatalf("ordered server's settings:\n%s", page)
	}
	rec := f.signIn(f.admin, f.a.row, "off")
	if rec.Code != http.StatusConflict || f.a.g.TrustedIssuerPolicy() == nil {
		t.Fatalf("an ordered server's sign-in was turned off: %d", rec.Code)
	}
}

// A gateway without an https address cannot take sign-in.
func TestSignInNeedsHTTPS(t *testing.T) {
	f := newMCPFix(t)
	h := f.newHandGateway(t, "Plain", "d", false)
	page := f.admin.do("GET", "/installs/"+h.row+"/edit", nil).Body.String()
	if strings.Contains(page, `value="on"`) || !strings.Contains(page, "starts with https://") {
		t.Fatalf("http gateway's settings:\n%s", page)
	}
	rec := f.signIn(f.admin, h.row, "on")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "starts with https://") {
		t.Fatalf("turn on over http: %d %s", rec.Code, rec.Body.String())
	}
	if h.g.TrustedIssuerPolicy() != nil || optedIn(t, f.e, h.row) {
		t.Fatal("an http gateway was turned on")
	}
	// Nor does a row set by hand make the sweep send it.
	if err := f.e.store.setInstallSignIn(f.team, h.row, true); err != nil {
		t.Fatal(err)
	}
	f.e.srv.SweepIssuers(context.Background())
	if h.g.TrustedIssuerPolicy() != nil {
		t.Fatal("the sweep told an http gateway")
	}
}

// A gateway that cannot be reached: nothing is turned on, and the page
// says why.
func TestSignInUnreachableStaysOff(t *testing.T) {
	f := newMCPFix(t)
	h := f.newHandGateway(t, "Gone", "e", true)
	h.srv.Close()
	rec := f.signIn(f.admin, h.row, "on")
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "could not reach the gateway") || !strings.Contains(rec.Body.String(), "Sign-in stays off.") {
		t.Fatalf("unreachable: %d %s", rec.Code, rec.Body.String())
	}
	if optedIn(t, f.e, h.row) {
		t.Fatal("sign-in was left on for a gateway that never took it")
	}
}

// A hand-added gateway that already trusts another issuer is left alone:
// Turn on refuses, and Turn off does not clear the other policy.
func TestSignInLeavesAForeignIssuer(t *testing.T) {
	f := newMCPFix(t)
	h := f.newHandGateway(t, "Shared", "f", true)
	foreign := gateway.TrustedIssuer{Issuer: "https://other.example.test", JWKSURI: "https://other.example.test/jwks",
		Audience: h.srv.URL, InstallID: 77, KidPrefix: "at-", Typ: "at+jwt", MaxTTL: 600}
	if err := h.g.SetTrustedIssuer(&foreign); err != nil {
		t.Fatal(err)
	}
	// Off on a never-enabled workspace: nothing of the other issuer's goes.
	if rec := f.signIn(f.admin, h.row, "off"); rec.Code != http.StatusOK {
		t.Fatalf("off: %d", rec.Code)
	}
	if p := h.g.TrustedIssuerPolicy(); p == nil || *p != foreign {
		t.Fatalf("turning off cleared another issuer's policy: %+v", p)
	}
	rec := f.signIn(f.admin, h.row, "on")
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "another console") {
		t.Fatalf("on over a foreign policy: %d %s", rec.Code, rec.Body.String())
	}
	if p := h.g.TrustedIssuerPolicy(); p == nil || *p != foreign || optedIn(t, f.e, h.row) {
		t.Fatalf("a foreign policy was replaced: %+v", p)
	}
	// The sweep leaves it too, even with the row set by hand.
	if err := f.e.store.setInstallSignIn(f.team, h.row, true); err != nil {
		t.Fatal(err)
	}
	f.e.srv.SweepIssuers(context.Background())
	if p := h.g.TrustedIssuerPolicy(); p == nil || *p != foreign {
		t.Fatalf("the sweep replaced a foreign policy: %+v", p)
	}

	// Turned on, then pointed elsewhere by its operator: the sweep stops
	// the console making tokens for it.
	if err := h.g.SetTrustedIssuer(nil); err != nil {
		t.Fatal(err)
	}
	if rec := f.signIn(f.admin, h.row, "on"); rec.Code != http.StatusOK {
		t.Fatalf("on: %d %s", rec.Code, rec.Body.String())
	}
	if ready, err := f.e.store.issuerReady(h.row, h.srv.URL); err != nil || !ready {
		t.Fatalf("not ready after on: %v", err)
	}
	if err := h.g.SetTrustedIssuer(&foreign); err != nil {
		t.Fatal(err)
	}
	f.e.srv.SweepIssuers(context.Background())
	if ready, err := f.e.store.issuerReady(h.row, h.srv.URL); err != nil || ready {
		t.Fatalf("still ready after the gateway was pointed elsewhere: %v", err)
	}
}

// A consent page opened before Turn off gives no code after it.
func TestSignInOffDuringConsent(t *testing.T) {
	f := newMCPFix(t)
	h := f.newHandGateway(t, "Lab", "9", true)
	if rec := f.signIn(f.admin, h.row, "on"); rec.Code != http.StatusOK {
		t.Fatalf("on: %d", rec.Code)
	}
	if rec := f.admin.do("GET", f.authorizeURL(h.srv.URL, nil), nil); rec.Header().Get("Location") != consentPath {
		t.Fatalf("authorize: %d", rec.Code)
	}
	body := f.admin.do("GET", consentPath, nil).Body.String()
	if rec := f.signIn(f.admin, h.row, "off"); rec.Code != http.StatusOK {
		t.Fatalf("off: %d", rec.Code)
	}
	ans := f.admin.do("POST", consentPath, url.Values{"csrf": {csrfField.FindStringSubmatch(body)[1]}, "scope": {hiddenField(t, body, "scope")},
		"request": {hiddenField(t, body, "request")}, "decision": {"allow"}})
	if strings.Contains(ans.Header().Get("Location"), "code=") {
		t.Fatalf("a code was given for a gateway turned off: %q", ans.Header().Get("Location"))
	}
	var n int
	if err := f.e.store.db.QueryRow(`SELECT count(*) FROM mcp_grants g JOIN mcp_gateways w ON w.id = g.gateway_id WHERE w.install_row = ? AND g.revoked_at IS NULL`, h.row).Scan(&n); err != nil || n != 0 {
		t.Fatalf("live grants after off: %d %v", n, err)
	}
}

// The store refuses a code for a gateway that no longer takes sign-in,
// even when the page's own check came before Turn off.
func TestIssueCodeChecksTheGateway(t *testing.T) {
	f := newMCPFix(t)
	h := f.newHandGateway(t, "Lab", "8", true)
	if rec := f.signIn(f.admin, h.row, "on"); rec.Code != http.StatusOK {
		t.Fatalf("on: %d", rec.Code)
	}
	var gwID int64
	if err := f.e.store.db.QueryRow(`SELECT id FROM mcp_gateways WHERE install_row = ?`, h.row).Scan(&gwID); err != nil {
		t.Fatal(err)
	}
	now := f.e.clock.Now()
	if err := f.e.store.putMCPRequest("", mcpRequest{IDHash: "req-hash", ClientID: f.client, RedirectURI: mcpRedirect, State: mcpState,
		CodeChallenge: pkceChallenge(mcpVerifier), Resource: h.srv.URL, Scope: gateway.GatewayScope, CreatedAt: now, ExpiresAt: now.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if rec := f.signIn(f.admin, h.row, "off"); rec.Code != http.StatusOK {
		t.Fatalf("off: %d", rec.Code)
	}
	g := mcpGrant{ID: strings.Repeat("ab", 16), ClientID: f.client, AccountID: f.adminID, TeamID: f.team, Role: RoleAdmin, GatewayID: gwID,
		Scope: "apps:read", CreatedAt: now, LastUsedAt: now}
	if err := f.e.store.issueMCPCode("req-hash", g, "code-hash", now.Add(time.Minute)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a code for a gateway turned off: %v", err)
	}
}
