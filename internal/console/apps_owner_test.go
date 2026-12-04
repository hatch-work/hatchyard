package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/vault"
)

// installChat installs open-webui as the admin with a team credential.
func installChat(t *testing.T, f *appTeam, credID string) string {
	t.Helper()
	code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"small"}, "cred.openai": {credID}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, appID)
	}
	return appID
}

func (f *appTeam) team(t *testing.T) int64 {
	t.Helper()
	m, err := f.e.store.MembershipOf(f.adminID)
	if err != nil {
		t.Fatal(err)
	}
	return m.TeamID
}

// C1: apps belong to the stack and the team that installed them. Another
// team that added the same gateway sees the app but cannot change it, and
// nothing of the first team's reaches the stack or the vault. The same
// team's developer, through their own install, can.
func TestOtherTeamCannotChangeOurApp(t *testing.T) {
	f := newAppTeam(t)
	key := openAIKey("O")
	credID := f.admin.mustAddCredential("openai.api_key", "Team OpenAI", "team", key)
	appID := installChat(t, f, credID)
	g := f.g
	g.apps[0].State, g.apps[0].Placed = "running", true
	for i := range g.requests {
		g.requests[i].State = "done"
	}
	team := f.team(t)
	ref := appRef(gwInstallID, appID)

	x, _ := f.e.signedInBrowser("stranger@example.test", "192.0.2.120")
	xIn := x.mustAddInstall("Stranger's box", g.URL(), gwKeyA)
	page := x.do("GET", "/installs/"+xIn+"/apps/"+appID, nil)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "Your team did not install this app") || strings.Contains(page.Body.String(), "Update credentials") {
		t.Fatalf("stranger's view: %d", page.Code)
	}
	x.mustAddCredential("openai.api_key", "Stranger OpenAI", "me", openAIKey("X"))
	puts, dels, queued := len(g.secretPuts), len(g.secretDels), len(g.queued)
	tok := x.csrf("/installs/" + xIn + "/apps")
	for _, p := range []struct {
		sub  string
		form url.Values
	}{
		{"/requests", url.Values{"action": {"upgrade"}}},
		{"/requests", url.Values{"action": {"remove"}, "purge": {"1"}, "confirm": {"chat"}}},
		{"/credentials", url.Values{"cred.openai": {credID}}},
		{"/forget", url.Values{"confirm": {"chat"}}},
	} {
		p.form.Set("csrf", tok)
		rec := x.do("POST", "/installs/"+xIn+"/apps/"+appID+p.sub, p.form)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "Your team did not install this app") {
			t.Errorf("stranger POST %s: %d", p.sub, rec.Code)
		}
	}
	if len(g.secretPuts) != puts || len(g.secretDels) != dels || len(g.queued) != queued || len(g.appDeletes) != 0 {
		t.Fatalf("the stranger reached the stack: puts %d dels %d queued %d deletes %d", len(g.secretPuts)-puts, len(g.secretDels)-dels, len(g.queued)-queued, len(g.appDeletes))
	}
	if rows, _ := f.e.store.AppCreds(team, gwInstallID, appID); len(rows) != 1 || rows[0].CredentialID != credID {
		t.Fatalf("our rows changed: %+v", rows)
	}
	if b, err := f.e.srv.vault.BindingOf(t.Context(), team, credID, ref); err != nil || b.State != vault.BindingActive {
		t.Fatalf("our binding changed: %+v %v", b, err)
	}

	// The same team's developer opens it through their own install and
	// upgrades it: the stack gets the team's credential again.
	tok = f.dev.csrf("/installs/" + f.devIn + "/apps/" + appID)
	if rec := f.dev.do("POST", "/installs/"+f.devIn+"/apps/"+appID+"/requests", url.Values{"csrf": {tok}, "action": {"upgrade"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("developer upgrade: %d %s", rec.Code, rec.Body.String())
	}
	if last := g.secretPuts[len(g.secretPuts)-1]; last.Value != key.Get("f_key") || len(g.secretDels) != dels {
		t.Fatalf("upgrade pushed %+v, deleted %v", last.Name, g.secretDels)
	}
}

// I4: the owner declines a request, and revokes an approval: the binding
// goes, the stack drops the values, the app is redeployed and shows that it
// needs a credential.
func TestOwnerDeclinesAndRevokes(t *testing.T) {
	f := newAppTeam(t)
	bossCred := f.admin.mustAddCredential("openai.api_key", "Boss OpenAI", "me", openAIKey("B"))
	code, appID := installApp(f.dev, f.devIn, url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"small"}, "cred.openai": {"ask:" + bossCred}})
	if code != http.StatusSeeOther {
		t.Fatalf("ask: %d %s", code, appID)
	}
	team := f.team(t)
	ref := appRef(gwInstallID, appID)
	creds := f.admin.do("GET", "/credentials", nil).Body.String()
	if !strings.Contains(creds, "/credentials/"+bossCred+"/decline") || !strings.Contains(creds, " box") || strings.Contains(creds, "127.0.0.1") {
		t.Fatalf("owner's page: %s", creds)
	}
	if rec := f.admin.do("POST", "/credentials/"+bossCred+"/decline", url.Values{"csrf": {f.admin.csrf("/credentials")}, "app": {ref}}); rec.Code != http.StatusOK {
		t.Fatalf("decline: %d", rec.Code)
	}
	if _, err := f.e.srv.vault.BindingOf(t.Context(), team, bossCred, ref); err == nil {
		t.Fatal("a declined request is still there")
	}
	// A decline never revokes, and only the owner declines.
	if rec := f.dev.do("POST", "/credentials/"+bossCred+"/decline", url.Values{"csrf": {f.dev.csrf("/credentials")}, "app": {ref}}); rec.Code != http.StatusNotFound {
		t.Fatalf("developer decline: %d", rec.Code)
	}

	// Ask again, approve, install.
	tok := f.dev.csrf("/installs/" + f.devIn + "/apps/" + appID)
	if rec := f.dev.do("POST", "/installs/"+f.devIn+"/apps/"+appID+"/credentials", url.Values{"csrf": {tok}, "cred.openai": {"ask:" + bossCred}}); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "owner was asked") {
		t.Fatalf("ask again: %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.admin.do("POST", "/credentials/"+bossCred+"/approve", url.Values{"csrf": {f.admin.csrf("/credentials")}, "app": {ref}}); rec.Code != http.StatusOK {
		t.Fatalf("approve: %d", rec.Code)
	}
	tok = f.dev.csrf("/installs/" + f.devIn + "/apps/" + appID)
	if rec := f.dev.do("POST", "/installs/"+f.devIn+"/apps/"+appID+"/credentials", url.Values{"csrf": {tok}, "cred.openai": {"ask:" + bossCred}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("install after approval: %d %s", rec.Code, rec.Body.String())
	}
	g := f.g
	g.apps[0].State, g.apps[0].Placed = "running", true
	for i := range g.requests {
		g.requests[i].State = "done"
	}

	// Revoke: the developer cannot, the owner can.
	if rec := f.dev.do("POST", "/credentials/"+bossCred+"/revoke", url.Values{"csrf": {f.dev.csrf("/credentials")}, "app": {ref}}); rec.Code != http.StatusNotFound {
		t.Fatalf("developer revoke: %d", rec.Code)
	}
	creds = f.admin.do("GET", "/credentials", nil).Body.String()
	if !strings.Contains(creds, "Apps using your own credentials") || !strings.Contains(creds, "/credentials/"+bossCred+"/revoke") {
		t.Fatalf("in-use list: %s", creds)
	}
	queued := len(g.queued)
	rec := f.admin.do("POST", "/credentials/"+bossCred+"/revoke", url.Values{"csrf": {f.admin.csrf("/credentials")}, "app": {ref}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "deleted its copy") {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := f.e.srv.vault.BindingOf(t.Context(), team, bossCred, ref); err == nil {
		t.Fatal("the binding outlived the revoke")
	}
	if len(g.secretDels) == 0 || g.secretDels[len(g.secretDels)-1] != appID+"/openai.key" {
		t.Fatalf("the stack kept the value: %v", g.secretDels)
	}
	if len(g.queued) != queued+1 || g.queued[len(g.queued)-1].Action != "upgrade" {
		t.Fatalf("no redeploy queued: %+v", g.queued[queued:])
	}
	if rows, _ := f.e.store.AppCreds(team, gwInstallID, appID); len(rows) != 0 {
		t.Fatalf("rows %+v", rows)
	}
	// The fake stack dropped the name too, as the gateway does.
	g.apps[0].Credentials = nil
	page := f.dev.do("GET", "/installs/"+f.devIn+"/apps/"+appID, nil).Body.String()
	if !strings.Contains(page, "needs a credential") {
		t.Fatalf("app page after revoke: %s", page)
	}
}

// I2: a failed install is taken back on its own context, and the page says
// what is left when it cannot be.
func TestFailedInstallIsUndone(t *testing.T) {
	f := newAppTeam(t)
	credID := f.admin.mustAddCredential("openai.api_key", "Team OpenAI", "team", openAIKey("U"))
	team := f.team(t)
	g := f.g
	g.putFailAfter = 1
	code, body := installApp(f.admin, f.adminIn, url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"small"}, "cred.openai": {credID}})
	if code == http.StatusSeeOther || !strings.Contains(body, "Nothing was installed.") || len(g.appDeletes) != 1 || len(g.apps) != 0 {
		t.Fatalf("undo: %d deletes %d apps %d: %s", code, len(g.appDeletes), len(g.apps), body)
	}
	if apps, _ := f.e.store.StackApps(team, gwInstallID); len(apps) != 0 {
		t.Fatalf("the team's record stayed: %+v", apps)
	}
	if users, _ := f.e.srv.vault.UsersOf(t.Context(), team, credID); len(users) != 0 {
		t.Fatalf("bindings stayed: %+v", users)
	}
	// The stack refuses the delete too: the page says what is left, and the
	// team keeps its record so it can delete the app later.
	g.appDeleteRefuse = http.StatusInternalServerError
	code, body = installApp(f.admin, f.adminIn, url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"small"}, "cred.openai": {credID}})
	if code == http.StatusSeeOther || !strings.Contains(body, "could not be taken back") || strings.Contains(body, "Nothing was installed.") {
		t.Fatalf("failed undo: %d %s", code, body)
	}
	apps, _ := f.e.store.StackApps(team, gwInstallID)
	if len(apps) != 1 || len(g.apps) != 1 {
		t.Fatalf("records %d, stack apps %d", len(apps), len(g.apps))
	}
	g.appDeleteRefuse, g.putFailAfter = 0, 0
	tok := f.admin.csrf("/installs/" + f.adminIn + "/apps/" + apps[0].AppID)
	if rec := f.admin.do("POST", "/installs/"+f.adminIn+"/apps/"+apps[0].AppID+"/forget", url.Values{"csrf": {tok}, "confirm": {"chat"}}); rec.Code != http.StatusSeeOther || len(g.apps) != 0 {
		t.Fatalf("forget the leftover: %d", rec.Code)
	}
}

// I3: changing credentials is all or nothing in the console: when the
// stack refuses the new values, the old credential stays recorded and
// bound and the new binding is taken back; on success the old one is
// released only after the stack took the new values.
func TestCredentialChangeIsAllOrNothing(t *testing.T) {
	f := newAppTeam(t)
	oldCred := f.admin.mustAddCredential("openai.api_key", "Old OpenAI", "team", openAIKey("1"))
	newCred := f.admin.mustAddCredential("openai.api_key", "New OpenAI", "team", openAIKey("2"))
	appID := installChat(t, f, oldCred)
	team := f.team(t)
	ref := appRef(gwInstallID, appID)
	g := f.g
	g.apps[0].State, g.apps[0].Placed = "running", true
	for i := range g.requests {
		g.requests[i].State = "done"
	}
	path := "/installs/" + f.adminIn + "/apps/" + appID
	g.putFailAfter = 1
	queued := len(g.queued)
	rec := f.admin.do("POST", path+"/credentials", url.Values{"csrf": {f.admin.csrf(path)}, "cred.openai": {newCred}})
	if rec.Code == http.StatusSeeOther || !strings.Contains(rec.Body.String(), "Nothing was saved in the console") || !strings.Contains(rec.Body.String(), "got none of the new values") {
		t.Fatalf("failed change: %d %s", rec.Code, rec.Body.String())
	}
	if rows, _ := f.e.store.AppCreds(team, gwInstallID, appID); len(rows) != 1 || rows[0].CredentialID != oldCred {
		t.Fatalf("rows %+v", rows)
	}
	if b, err := f.e.srv.vault.BindingOf(t.Context(), team, oldCred, ref); err != nil || b.State != vault.BindingActive {
		t.Fatal("the old binding was released")
	}
	if _, err := f.e.srv.vault.BindingOf(t.Context(), team, newCred, ref); err == nil {
		t.Fatal("the new binding was kept after the failure")
	}
	if len(g.queued) != queued {
		t.Fatal("a redeploy was queued after the failure")
	}
	g.putFailAfter = 0
	rec = f.admin.do("POST", path+"/credentials", url.Values{"csrf": {f.admin.csrf(path)}, "cred.openai": {newCred}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("change: %d %s", rec.Code, rec.Body.String())
	}
	if rows, _ := f.e.store.AppCreds(team, gwInstallID, appID); len(rows) != 1 || rows[0].CredentialID != newCred {
		t.Fatalf("rows %+v", rows)
	}
	if _, err := f.e.srv.vault.BindingOf(t.Context(), team, oldCred, ref); err == nil {
		t.Fatal("the old binding outlived the change")
	}
	if last := g.secretPuts[len(g.secretPuts)-1]; last.Value != openAIKey("2").Get("f_key") || g.queued[len(g.queued)-1].Action != "upgrade" {
		t.Fatalf("pushed %s, queued %+v", last.Name, g.queued[len(g.queued)-1])
	}
}
