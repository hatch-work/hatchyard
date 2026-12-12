package console

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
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
