package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// moveSetup is a site admin's team with a workspace at an IP-based address
// (its fake gateway at 127.0.0.1). gatewaysGoTo then sends every request
// of the console's gateway client to one fake gateway, whatever its name.
func moveSetup(t *testing.T) (*testEnv, *browser, *fakeGateway, string) {
	t.Helper()
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	e.addAccount("owner@example.test", "a long test password", true)
	b := e.browser("192.0.2.180")
	b.mustSignIn("owner@example.test", "a long test password")
	id := b.mustAddInstall("Owner box", g.URL(), gwKeyA)
	return e, b, g, id
}

func (e *testEnv) gatewaysGoTo(g *fakeGateway) {
	e.srv.gatewayHTTP = &http.Client{Transport: toFake{strings.TrimPrefix(g.URL(), "http://")}}
}

func (b *browser) move(id, to string) (int, string) {
	b.e.t.Helper()
	edit := "/installs/" + id + "/edit"
	rec := b.do("POST", "/installs/"+id+"/address", url.Values{"csrf": {b.csrf(edit)}, "url": {to}})
	return rec.Code, rec.Body.String()
}

// Only a site admin sees and uses the move form; a team admin who is not a
// site admin gets "Page not found" and nothing changes.
func TestMoveWorkspaceOnlyForSiteAdmins(t *testing.T) {
	e, owner, g, id := moveSetup(t)
	e.gatewaysGoTo(g)
	if body := owner.do("GET", "/installs/"+id+"/edit", nil).Body.String(); !strings.Contains(body, `action="/installs/`+id+`/address"`) {
		t.Error("the site admin's settings lack the move form")
	}
	e.addAccount("lead@example.test", "a long test password", false)
	lead := e.browser("192.0.2.181")
	lead.mustSignIn("lead@example.test", "a long test password")
	leadIn := lead.mustAddInstall("Lead box", g.URL(), gwKeyA)
	if body := lead.do("GET", "/installs/"+leadIn+"/edit", nil).Body.String(); strings.Contains(body, "/address\"") || strings.Contains(body, "new address") {
		t.Error("a team admin who is not a site admin sees the move form")
	}
	before, _ := e.store.Install(teamOf(t, e, acctOf(t, e, "lead@example.test")), leadIn)
	if code, _ := lead.move(leadIn, "https://yard.example.test"); code != http.StatusNotFound {
		t.Errorf("a team admin's move: %d, want 404", code)
	}
	after, _ := e.store.Install(teamOf(t, e, acctOf(t, e, "lead@example.test")), leadIn)
	if after.URL != before.URL || after.BaseDomain != before.BaseDomain {
		t.Errorf("a refused move changed the install: %q -> %q", before.URL, after.URL)
	}
}

// An address made from the server's IP, plain http, or a name not under
// yard. is refused with a plain reason, and nothing is saved.
func TestMoveWorkspaceRefusesBadAddresses(t *testing.T) {
	e, owner, g, id := moveSetup(t)
	e.gatewaysGoTo(g)
	team := teamOf(t, e, acctOf(t, e, "owner@example.test"))
	before, _ := e.store.Install(team, id)
	for to, want := range map[string]string{
		"https://yard.203.0.113.9.sslip.io": "made from the server",
		"https://yard.203-0-113-9.nip.io":   "made from the server",
		"https://203.0.113.9":               "made from the server",
		"http://yard.example.test":          "Only https",
		"https://gw.example.test":           "must start with yard.",
		"https://yard.example.test/sub":     "Only https",
	} {
		code, body := owner.move(id, to)
		if code != http.StatusBadRequest || !strings.Contains(body, want) || !strings.Contains(body, "Nothing was saved.") {
			t.Errorf("move to %s: %d, lacks %q", to, code, want)
		}
		if strings.Contains(body, "203.0.113.9") || strings.Contains(body, "203-0-113-9") {
			t.Errorf("move to %s: the answer echoes the IP", to)
		}
	}
	if after, _ := e.store.Install(team, id); after.URL != before.URL || after.BaseDomain != "" {
		t.Errorf("a refused move changed the install: %+v", after)
	}
}

// A gateway that answers at the new address with another install id is
// not this workspace: nothing is saved.
func TestMoveWorkspaceRefusesAnotherGateway(t *testing.T) {
	e, owner, _, id := moveSetup(t)
	other := newFakeGateway(t, gwKeyA, "b0000000000000000000000000000009")
	e.gatewaysGoTo(other)
	team := teamOf(t, e, acctOf(t, e, "owner@example.test"))
	before, _ := e.store.Install(team, id)
	code, body := owner.move(id, "https://yard.example.test")
	if code != http.StatusConflict || !strings.Contains(body, "A different workspace answers at that address") || !strings.Contains(body, "Nothing was saved.") {
		t.Errorf("move to another gateway: %d\n%s", code, body)
	}
	if after, _ := e.store.Install(team, id); after.URL != before.URL || after.BaseDomain != "" {
		t.Errorf("the refused move changed the install: %+v", after)
	}
}

// A move to the gateway's new name saves the address and sets no base domain,
// clears the overview's cached read, and Connect your AI then shows the
// MCP address under the new name.
func TestMoveWorkspaceSucceeds(t *testing.T) {
	e, owner, g, id := moveSetup(t)
	team := teamOf(t, e, acctOf(t, e, "owner@example.test"))
	if body := owner.do("GET", "/installs/"+id+"/keys", nil).Body.String(); !strings.Contains(body, calmLine) {
		t.Fatal("before the move, Connect your AI lacks the calm line")
	}
	if err := e.store.PutOverviewRead(id, "{}", e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	e.gatewaysGoTo(g)
	code, body := owner.move(id, "https://yard.box.example.test")
	if code != http.StatusOK || !strings.Contains(body, "The workspace now uses box.example.test.") {
		t.Fatalf("move: %d\n%s", code, body)
	}
	in, err := e.store.Install(team, id)
	// The workspace's own domain is never its base domain: apps already
	// get names under it, and recipes.CheckExtraHost refuses <app>.<base>
	// under it.
	if err != nil || in.URL != "https://yard.box.example.test" || in.BaseDomain != "" || in.BaseVerified {
		t.Fatalf("after the move: %+v %v", in, err)
	}
	if _, err := e.store.OverviewCache(id); err == nil {
		t.Error("the overview's cached read of the old address is still there")
	}
	keys := owner.do("GET", "/installs/"+id+"/keys", nil).Body.String()
	if !strings.Contains(keys, "https://yard.box.example.test/mcp") || strings.Contains(keys, calmLine) || strings.Contains(keys, "127.0.0.1") {
		t.Errorf("after the move, Connect your AI:\n%s", keys)
	}
}

// A base domain under the old address, or made from an IP, is cleared by a
// move; one of the team's own elsewhere is kept.
func TestMoveWorkspaceClearsStaleBaseDomain(t *testing.T) {
	for base, kept := range map[string]bool{
		"old.example.test":      true, // the workspace had no own domain before: nothing is under it
		"203.0.113.9.sslip.io":  false,
		"box.example.test":      false, // the new own domain
		"apps.box.example.test": false, // under the new own domain
		"apps.team.example.org": true,
	} {
		e, owner, g, id := moveSetup(t)
		team := teamOf(t, e, acctOf(t, e, "owner@example.test"))
		if err := e.store.SetInstallBaseDomain(team, id, base, true); err != nil {
			t.Fatal(err)
		}
		e.gatewaysGoTo(g)
		if code, body := owner.move(id, "https://yard.box.example.test"); code != http.StatusOK {
			t.Fatalf("%s: move %d: %s", base, code, body)
		}
		in, _ := e.store.Install(team, id)
		if got := in.BaseDomain == base && in.BaseVerified; got != kept {
			t.Errorf("base %s after the move: %q verified=%v, want kept=%v", base, in.BaseDomain, in.BaseVerified, kept)
		}
	}
}

// After a move, a public app installs: the new own domain does not become
// a base domain the app's extra name would be refused under.
func TestMoveWorkspaceThenPublicAppInstalls(t *testing.T) {
	e, owner, g, id := moveSetup(t)
	e.gatewaysGoTo(g)
	if code, body := owner.move(id, "https://yard.box.example.test"); code != http.StatusOK {
		t.Fatalf("move: %d: %s", code, body)
	}
	code, out := installApp(owner, id, url.Values{"recipe": {"uptime-kuma"}, "name": {"status"}, "size": {"small"}})
	if code != http.StatusSeeOther {
		t.Fatalf("a public app after the move: %d: %s", code, out)
	}
}
