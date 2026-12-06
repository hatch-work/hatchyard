package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/vault"
)

// N1: a gateway reports its stack id itself. A member who adds a fake
// gateway claiming the team's real stack id, and serving the same app id,
// gets no credential value and changes no row: the app belongs to the
// connection (address and operator key) it was made through. Adding it is
// refused now (the team already has that stack id); the fake row here is
// one added before workspaces belonged to the team, which the migration
// kept.
func TestFakeGatewayClaimingTheStackGetsNothing(t *testing.T) {
	f := newAppTeam(t)
	bossKey := openAIKey("Z")
	bossCred := f.admin.mustAddCredential("openai.api_key", "Boss OpenAI", "me", bossKey)
	appID := installChat(t, f, bossCred)
	team := f.team(t)
	ref := appRef(gwInstallID, appID)

	fake := newFakeGateway(t, gwKeyB, gwInstallID) // same stack id, another server and key
	fake.apps = []gateway.App{f.g.apps[0]}
	fake.apps[0].State, fake.apps[0].Placed = "running", true
	dev2, dev2ID := joinTeam(t, f.admin, "dev2@example.test", "developer", "", "192.0.2.130")
	if rec := f.admin.addInstall("Looks like the box", fake.URL(), gwKeyB); rec.Code != http.StatusConflict {
		t.Fatalf("adding a second connection to the team's stack: %d", rec.Code)
	}
	fakeIn := seedLegacyInstall(t, f.e, team, dev2ID, "Looks like the box", fake)

	page := dev2.do("GET", "/installs/"+fakeIn+"/apps/"+appID, nil)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "another connection to this workspace") || strings.Contains(page.Body.String(), "Update credentials") {
		t.Fatalf("fake view: %d %s", page.Code, page.Body.String())
	}
	dev2.do("GET", "/installs/"+fakeIn+"/apps", nil) // a GET changes nothing either
	tok := dev2.csrf("/installs/" + fakeIn + "/apps")
	for _, p := range []struct {
		sub  string
		form url.Values
	}{
		{"/requests", url.Values{"action": {"upgrade"}}},
		{"/requests", url.Values{"action": {"add"}}},
		{"/requests", url.Values{"action": {"remove"}, "purge": {"1"}, "confirm": {"chat"}}},
		{"/credentials", url.Values{"cred.openai": {bossCred}}},
		{"/forget", url.Values{"confirm": {"chat"}}},
	} {
		p.form.Set("csrf", tok)
		rec := dev2.do("POST", "/installs/"+fakeIn+"/apps/"+appID+p.sub, p.form)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "different connection") {
			t.Errorf("fake POST %s: %d", p.sub, rec.Code)
		}
	}
	if len(fake.secretPuts) != 0 || len(fake.queued) != 0 || len(fake.appDeletes) != 0 || len(fake.secretDels) != 0 {
		t.Fatalf("the fake gateway got puts %v queued %d deletes %d", fake.secretPuts, len(fake.queued), len(fake.appDeletes))
	}
	if rows, _ := f.e.store.AppCreds(team, gwInstallID, appID); len(rows) != 1 || rows[0].CredentialID != bossCred {
		t.Fatalf("rows %+v", rows)
	}
	if apps, _ := f.e.store.StackApps(team, gwInstallID); len(apps) != 1 {
		t.Fatalf("records %+v", apps)
	}
	if b, err := f.e.srv.vault.BindingOf(t.Context(), team, bossCred, ref); err != nil || b.State != vault.BindingActive {
		t.Fatal("the binding changed")
	}
	// The owner's revoke reaches only the real stack, never the fake one.
	f.g.apps[0].State, f.g.apps[0].Placed = "running", true
	rec := f.admin.do("POST", "/credentials/"+bossCred+"/revoke", url.Values{"csrf": {f.admin.csrf("/credentials")}, "app": {ref}})
	if rec.Code != http.StatusOK || len(fake.secretDels) != 0 || len(fake.queued) != 0 || len(f.g.secretDels) == 0 {
		t.Fatalf("revoke: %d fake dels %v real dels %v", rec.Code, fake.secretDels, f.g.secretDels)
	}
	for _, p := range fake.paths {
		if strings.Contains(p, "/secrets/") {
			t.Fatalf("the fake gateway saw %s", p)
		}
	}
}

// N2: GET pages never forget records; only an admin's confirmed clean-up
// does, and only for apps the matching stack says are gone (404).
func TestCleanupOnlyForgetsAppsTheStackSaysAreGone(t *testing.T) {
	f := newAppTeam(t)
	credID := f.admin.mustAddCredential("openai.api_key", "Team OpenAI", "team", openAIKey("C"))
	chatID := installChat(t, f, credID)
	if code, _ := installApp(f.admin, f.adminIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"status"}, "size": {"small"}}); code != http.StatusSeeOther {
		t.Fatalf("install status: %d", code)
	}
	team := f.team(t)
	g := f.g
	// The stack loses chat (deleted outside the console).
	g.apps = g.apps[1:]
	for _, p := range []string{"/installs/" + f.adminIn + "/apps", "/installs/" + f.adminIn, "/installs/" + f.adminIn + "/apps/cleanup"} {
		f.admin.do("GET", p, nil)
	}
	if apps, _ := f.e.store.StackApps(team, gwInstallID); len(apps) != 2 {
		t.Fatalf("a GET forgot records: %+v", apps)
	}
	// Developers and contributors cannot clean up.
	for _, b := range []*browser{f.dev, f.con} {
		in := f.devIn
		if b == f.con {
			in = f.conIn
		}
		if rec := b.do("GET", "/installs/"+in+"/apps/cleanup", nil); rec.Code != http.StatusForbidden {
			t.Errorf("non-admin cleanup page: %d", rec.Code)
		}
		if rec := b.do("POST", "/installs/"+in+"/apps/cleanup", url.Values{"csrf": {b.csrf("/installs/" + in + "/apps")}, "confirm": {"yes"}}); rec.Code != http.StatusForbidden {
			t.Errorf("non-admin cleanup: %d", rec.Code)
		}
	}
	page := f.admin.do("GET", "/installs/"+f.adminIn+"/apps/cleanup", nil).Body.String()
	if !strings.Contains(page, "<strong>chat</strong>") || strings.Contains(page, "<strong>status</strong>") {
		t.Fatalf("cleanup page: %s", page)
	}
	path := "/installs/" + f.adminIn + "/apps/cleanup"
	if rec := f.admin.do("POST", path, url.Values{"csrf": {f.admin.csrf(path)}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("no confirmation: %d", rec.Code)
	}
	// A gateway that does not answer as the stack cleans up nothing.
	g.installID = "ffffffffffffffffffffffffffffffff"
	f.admin.do("POST", path, url.Values{"csrf": {f.admin.csrf(path)}, "confirm": {"yes"}})
	if apps, _ := f.e.store.StackApps(team, gwInstallID); len(apps) != 2 {
		t.Fatalf("cleaned up with a wrong stack: %+v", apps)
	}
	g.installID = gwInstallID
	if rec := f.admin.do("POST", path, url.Values{"csrf": {f.admin.csrf(path)}, "confirm": {"yes"}}); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Cleaned up 1 record") {
		t.Fatalf("cleanup: %d %s", rec.Code, rec.Body.String())
	}
	apps, _ := f.e.store.StackApps(team, gwInstallID)
	if len(apps) != 1 || apps[0].AppName != "status" {
		t.Fatalf("records %+v", apps)
	}
	if _, err := f.e.srv.vault.BindingOf(t.Context(), team, credID, appRef(gwInstallID, chatID)); err == nil {
		t.Fatal("the gone app's binding stayed")
	}
}

// N3: revoking never reinstalls a removed app.
func TestRevokeDoesNotReinstallARemovedApp(t *testing.T) {
	f := newAppTeam(t)
	bossCred := f.admin.mustAddCredential("openai.api_key", "Boss OpenAI", "me", openAIKey("R"))
	appID := installChat(t, f, bossCred)
	g := f.g
	g.apps[0].State, g.apps[0].Placed, g.apps[0].DataKept = "removed", false, true
	for i := range g.requests {
		g.requests[i].State = "done"
	}
	queued := len(g.queued)
	rec := f.admin.do("POST", "/credentials/"+bossCred+"/revoke", url.Values{"csrf": {f.admin.csrf("/credentials")}, "app": {appRef(gwInstallID, appID)}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "nothing was redeployed") {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body.String())
	}
	if len(g.queued) != queued {
		t.Fatalf("queued %+v", g.queued[queued:])
	}
}
