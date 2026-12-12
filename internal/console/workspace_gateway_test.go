package console

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// gatewayOf is the workspace's gateway_url and mcp_url, and whether each
// key is in the answer at all.
func gatewayOf(t *testing.T, rec *httptest.ResponseRecorder) (gw, mcp string, hasGW, hasMCP bool) {
	t.Helper()
	var v struct {
		Workspace map[string]json.RawMessage
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	raw1, hasGW := v.Workspace["gateway_url"]
	raw2, hasMCP := v.Workspace["mcp_url"]
	if hasGW {
		json.Unmarshal(raw1, &gw)
	}
	if hasMCP {
		json.Unmarshal(raw2, &mcp)
	}
	return gw, mcp, hasGW, hasMCP
}

func TestWorkspaceGatewayURL(t *testing.T) {
	e := newTokenEnv(t)
	tb := e.signInTokens()
	team := teamOf(t, e.testEnv, e.acct)
	// No server: neither field.
	if _, _, g, m := gatewayOf(t, e.workspace(tb.AccessToken)); g || m {
		t.Error("gateway fields without a server")
	}
	e.addTeamInstall("i1")
	in, err := e.store.Install(team, "i1")
	if err != nil {
		t.Fatal(err)
	}
	// A server whose gateway does not take sign-in tokens yet: neither.
	if _, _, g, m := gatewayOf(t, e.workspace(tb.AccessToken)); g || m {
		t.Error("gateway fields before the gateway takes sign-in tokens")
	}
	g, err := e.store.ensureGateway(in, gatewayAudience(in.URL))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.markIssuerSet(g.ID, g.Audience, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	// Its policy is in place but sign-in is off: still neither.
	if _, _, g, m := gatewayOf(t, e.workspace(tb.AccessToken)); g || m {
		t.Error("gateway fields while sign-in is off")
	}
	if err := e.store.setInstallSignIn(team, in.ID, true); err != nil {
		t.Fatal(err)
	}
	gw, mcp, _, _ := gatewayOf(t, e.workspace(tb.AccessToken))
	if gw != "https://i1.example.test" || mcp != "https://i1.example.test/mcp" {
		t.Fatalf("gateway_url %q mcp_url %q", gw, mcp)
	}
	// Hatch passes gateway_url unchanged as the exchange's resource.
	if got, err := e.store.teamGatewayFor(team, resourceAudience(gw)); err != nil || got.ID != g.ID {
		t.Errorf("the exchange does not take gateway_url: %+v %v", got, err)
	}
	if resourceAudience(mcp) != gw {
		t.Errorf("mcp_url %q does not name the same gateway", mcp)
	}
	// Every member sees it, not only admins.
	dev, _ := joinTeam(t, e.b, "dev2@example.test", "developer", "", "192.0.2.42")
	if gw, _, _, _ := gatewayOf(t, e.workspace(e.tokensOf(dev).AccessToken)); gw != "https://i1.example.test" {
		t.Errorf("a developer's gateway_url %q", gw)
	}
	// An address made from the server's IP is never given.
	for _, aud := range []string{"https://" + fixtureIP, "https://yard.192-0-2-10.example.test"} {
		if _, err := e.store.db.Exec(`UPDATE mcp_gateways SET audience = ? WHERE id = ?`, aud, g.ID); err != nil {
			t.Fatal(err)
		}
		rec := e.workspace(tb.AccessToken)
		body := rec.Body.String()
		if _, _, g, m := gatewayOf(t, rec); g || m || strings.Contains(body, fixtureIP) || strings.Contains(body, "192-0-2-10") {
			t.Errorf("%s: an IP-based address was given: %s", aud, body)
		}
	}
}

// Hatch reads gateway_url from /api/workspace and exchanges with exactly
// that value as resource; with sign-in off for the gateway, both fields
// are left out and the exchange refuses it too.
func TestWorkspaceGatewayURLIsTheExchangeResource(t *testing.T) {
	f := newMCPFix(t)
	e := f.e
	// The test gateways listen on 127.0.0.1, which is never shown: give
	// server A a name, as a real one has. Server B stays IP-based.
	const named = "https://yard.a.example.test"
	if _, err := e.store.db.Exec(`UPDATE mcp_gateways SET audience = ? WHERE install_row = ?`, named, f.a.row); err != nil {
		t.Fatal(err)
	}
	secret := e.addClient(oidcHatch)
	oe := &oidcEnv{testEnv: e, acct: f.adminID}
	code := oe.mustCode(f.admin, func(q url.Values) { q.Set("scope", "openid hatchyard:team "+gateway.GatewayScope) }).Get("code")
	person := mustTokens(t, e.postToken(codeForm(code), "hatch", secret)).AccessToken
	read := func() *httptest.ResponseRecorder {
		t.Helper()
		rec := e.bearerGet("/api/workspace", person)
		if rec.Code != http.StatusOK {
			t.Fatalf("workspace: %d %s", rec.Code, rec.Body.String())
		}
		return rec
	}
	gw, mcp, _, _ := gatewayOf(t, read())
	if gw != named || mcp != named+"/mcp" {
		t.Fatalf("gateway_url %q mcp_url %q", gw, mcp)
	}
	exchange := func(resource string) *httptest.ResponseRecorder {
		form := url.Values{"grant_type": {grantTokenExchange}, "subject_token": {person}, "subject_token_type": {tokenTypeAccess},
			"resource": {resource}, "scope": {"apps:read"}}
		return e.postToken(form, "hatch", secret)
	}
	rec := exchange(gw)
	if m := jsonMap(t, rec); rec.Code != http.StatusOK || m["scope"] != "apps:read" || m["access_token"] == nil {
		t.Fatalf("exchange with gateway_url: %d %v", rec.Code, m)
	}
	// Sign-in off for server A (no live order, not turned on): neither
	// field, and the exchange refuses the same address.
	if _, err := e.store.db.Exec(`UPDATE orders SET state = ? WHERE install_row = ?`, orderDeleted, f.a.row); err != nil {
		t.Fatal(err)
	}
	if _, _, g, m := gatewayOf(t, read()); g || m {
		t.Fatal("gateway fields while sign-in is off")
	}
	wantOAuthError(t, "sign-in off", exchange(gw), http.StatusBadRequest, "invalid_target")
	// Turned on again by a team admin: back.
	if err := e.store.setInstallSignIn(f.team, f.a.row, true); err != nil {
		t.Fatal(err)
	}
	if gw2, _, _, _ := gatewayOf(t, read()); gw2 != named {
		t.Fatalf("after sign-in on: %q", gw2)
	}
	if rec := exchange(gw); rec.Code != http.StatusOK {
		t.Fatalf("exchange after sign-in on: %d %s", rec.Code, rec.Body.String())
	}
}
