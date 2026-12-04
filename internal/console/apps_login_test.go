package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestAdminLoginIsShownOnceToTheInstaller(t *testing.T) {
	f := newAppTeam(t)
	credID := f.admin.mustAddCredential("openai.api_key", "Team OpenAI", "team", openAIKey("L"))
	code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"small"}, "cred.openai": {credID}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, appID)
	}
	g := f.g
	g.apps[0].State, g.apps[0].Placed, g.apps[0].Hosts = "running", true, []string{"chat.example.com"}
	g.apps[0].Login, g.apps[0].Outputs = "ready", []string{"admin_password", "admin_username", "api_token"}
	for i := range g.requests {
		g.requests[i].State = "done"
	}
	path := "/installs/" + f.adminIn + "/apps/" + appID
	page := f.admin.do("GET", path, nil).Body.String()
	if !strings.Contains(page, "Show the admin login") || !strings.Contains(page, "Sign in to Open WebUI") || strings.Contains(page, fakeAdminPassword) {
		t.Fatalf("page before:\n%s", page)
	}
	// A developer of the same team did not install it: no button, and the
	// route refuses without asking the stack.
	devPath := "/installs/" + f.devIn + "/apps/" + appID
	if body := f.dev.do("GET", devPath, nil).Body.String(); strings.Contains(body, "Show the admin login") {
		t.Fatal("the developer sees the button")
	}
	rec := f.dev.do("POST", devPath+"/login", url.Values{"csrf": {f.dev.csrf(devPath)}})
	if rec.Code != http.StatusForbidden || g.reveals != 0 || strings.Contains(rec.Body.String(), fakeAdminPassword) {
		t.Fatalf("developer reveal: %d, %d reveals", rec.Code, g.reveals)
	}
	// Without the form token nothing happens.
	if rec := f.admin.do("POST", path+"/login", url.Values{}); rec.Code == http.StatusOK || g.reveals != 0 {
		t.Fatalf("reveal without csrf: %d", rec.Code)
	}
	rec = f.admin.do("POST", path+"/login", url.Values{"csrf": {f.admin.csrf(path)}})
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, fakeAdminPassword) || !strings.Contains(body, "admin@chat.local") ||
		!strings.Contains(body, "saved in your vault") || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("reveal: %d\n%s", rec.Code, body)
	}
	// Saved as the installer's personal app.login credential.
	m, _ := f.e.store.MembershipOf(f.adminID)
	creds, err := f.e.srv.vault.List(t.Context(), m.vaultMember())
	if err != nil {
		t.Fatal(err)
	}
	var saved bool
	for _, c := range creds {
		if c.Type == LoginCredentialType {
			saved = c.Owner == f.adminID && c.Label == "chat admin login"
		}
	}
	if !saved {
		t.Fatal("the login is not in the installer's vault")
	}
	// The token was kept sealed and is gone now.
	if tok, err := f.e.store.RevealToken(m.TeamID, gwInstallID, appID); err != nil || tok != nil {
		t.Fatalf("token after reveal %v %v", tok, err)
	}
	// Never again.
	page = f.admin.do("GET", path, nil).Body.String()
	if strings.Contains(page, fakeAdminPassword) || strings.Contains(page, "Show the admin login") || !strings.Contains(page, "was shown once") {
		t.Fatalf("page after:\n%s", page)
	}
	rec = f.admin.do("POST", path+"/login", url.Values{"csrf": {f.admin.csrf(path)}})
	if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), fakeAdminPassword) || g.reveals != 1 {
		t.Fatalf("second reveal: %d, %d reveals", rec.Code, g.reveals)
	}
}

func TestNeedsSetupPageAndPublish(t *testing.T) {
	f := newAppTeam(t)
	code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"status"}, "size": {"small"}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, appID)
	}
	g := f.g
	g.apps[0].State, g.apps[0].Placed = "needs-setup", true
	g.apps[0].Message = "Uptime Kuma runs, but it stays private: choose Finish setup on this app's page."
	for i := range g.requests {
		g.requests[i].State = "done"
	}
	path := "/installs/" + f.adminIn + "/apps/" + appID
	page := f.admin.do("GET", path, nil).Body.String()
	if !strings.Contains(page, "Private until its setup is done") || !strings.Contains(page, "choose Finish setup") || !strings.Contains(page, `value="publish"`) ||
		!strings.Contains(page, `action="`+path+`/setup"`) || strings.Contains(page, "tunnel") {
		t.Fatalf("page:\n%s", page)
	}
	// A developer who did not install it may not publish it.
	devPath := "/installs/" + f.devIn + "/apps/" + appID
	if body := f.dev.do("GET", devPath, nil).Body.String(); strings.Contains(body, `value="publish"`) || strings.Contains(body, "/setup\"") || !strings.Contains(body, "or a team admin, publishes it") {
		t.Fatal("the developer sees the publish button")
	}
	queuedBefore := len(g.queued)
	if rec := f.dev.do("POST", devPath+"/requests", url.Values{"csrf": {f.dev.csrf(devPath)}, "action": {"publish"}}); rec.Code != http.StatusForbidden || len(g.queued) != queuedBefore {
		t.Fatalf("developer publish: %d", rec.Code)
	}
	rec := f.admin.do("POST", path+"/requests", url.Values{"csrf": {f.admin.csrf(path)}, "action": {"publish"}})
	if rec.Code != http.StatusSeeOther || g.queued[len(g.queued)-1].Action != "publish" {
		t.Fatalf("publish: %d", rec.Code)
	}
	// Only an app waiting for its setup is published.
	g.requests[len(g.requests)-1].State = "done"
	g.apps[0].State = "running"
	queued := len(g.queued)
	if rec := f.admin.do("POST", path+"/requests", url.Values{"csrf": {f.admin.csrf(path)}, "action": {"publish"}}); rec.Code != http.StatusConflict || len(g.queued) != queued {
		t.Fatalf("publish of a running app: %d", rec.Code)
	}
}
