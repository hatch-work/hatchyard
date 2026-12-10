package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// changesFixture is a workspace where the admin made the API key
// anas-laptop through the console and the developer added an app.
func changesFixture(t *testing.T) *appTeam {
	t.Helper()
	f := newAppTeam(t)
	f.g.bundles = []gateway.Bundle{{Name: "gitea", Revision: 3, Scopes: map[string][]string{"read": {"gitea.list"}, "operator": {}}}}
	if rec := f.admin.createKey(f.adminIn, "anas-laptop", "gitea:read"); rec.Code >= 400 {
		t.Fatalf("create key: %d %s", rec.Code, rec.Body.String())
	}
	key := openAIKey("K")
	credID := f.admin.mustAddCredential("openai.api_key", "Team OpenAI", "team", key)
	code, appID := installApp(f.dev, f.devIn, url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"medium"}, "cred.openai": {credID}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, appID)
	}
	f.g.apps = []gateway.App{{ID: appID, Name: "chat", Recipe: "open-webui", State: "running", Hosts: []string{"chat.example.com"}}}
	f.g.calls = []gateway.Call{{ID: 3, At: f.e.clock.Now().Add(-time.Minute), KeyName: "anas-laptop", Tool: "crm.add_contact", Status: "ok"}}
	return f
}

func TestOverviewRailKeysAndChanges(t *testing.T) {
	f := changesFixture(t)
	body := f.admin.do("GET", "/installs/"+f.adminIn, nil).Body.String()
	assertCustomerPage(t, "overview", body, "API keys", "anas-laptop", "calls", "Manage",
		"Workspace changes", "added", "View all")
	assertOrder(t, between(body, `class="rail"`, `</aside>`), "Needs your input", "App health", "API keys", "Workspace changes")
	rail := between(body, `class="rail"`, `</aside>`)
	for _, want := range []string{`href="/installs/` + f.adminIn + `/keys"`, `href="/installs/` + f.adminIn + `/calls#changes"`, "Dev added chat", "No calls yet"} {
		if !strings.Contains(rail, want) {
			t.Errorf("the rail lacks %q", want)
		}
	}
	if strings.Contains(between(body, `id="h-changes"`, `</section>`), "crm.add_contact") {
		t.Error("tool calls are listed under Workspace changes")
	}
	// The changes show once, though the app was made and then queued.
	if n := strings.Count(rail, "Dev added chat"); n != 1 {
		t.Errorf("the add is listed %d times", n)
	}
	act := f.admin.do("GET", "/installs/"+f.adminIn+"/calls", nil).Body.String()
	assertCustomerPage(t, "activity", act, "Workspace changes", "Dev added chat")
	if !strings.Contains(act, `id="changes"`) {
		t.Error("Activity has no #changes anchor")
	}
}

func TestChangesContributorSeesOwnRowsOnly(t *testing.T) {
	f := changesFixture(t)
	body := f.con.do("GET", "/installs/"+f.conIn, nil).Body.String()
	if strings.Contains(between(body, `id="h-changes"`, `</section>`), "added chat") {
		t.Error("a contributor sees another member's change")
	}
}

func TestKeyTilesOrderAndWords(t *testing.T) {
	f := newAppTeam(t)
	now := f.e.clock.Now()
	in := &Install{ID: f.adminIn}
	keys := []gateway.Key{
		{Name: "quiet"},
		{Name: "busy", LastUsedAt: now.Add(-3 * time.Minute)},
		{Name: "revoked", Revoked: true},
		{Name: "ops", Grants: []string{gateway.OperatorGrant}},
	}
	got := f.e.srv.keyTiles(1, in, keys, mcpUsage{PerKey: map[string]int{"busy": 12}}, now)
	if len(got) != 2 || got[0].Name != "busy" || got[0].Calls != 12 || got[0].LastCall != "Last call 3 minutes ago" ||
		got[1].Name != "quiet" || got[1].LastCall != "No calls yet" || got[1].MemberName != "Not known" {
		t.Errorf("tiles %+v", got)
	}
}

// changesOn is the Activity page's Workspace changes section for b.
func changesOn(t *testing.T, b *browser, in string) string {
	t.Helper()
	body := b.do("GET", "/installs/"+in+"/calls", nil).Body.String()
	return between(body, `id="changes"`, `</section>`)
}

func TestChangesTemplateNameNeverRawSlug(t *testing.T) {
	f := newAppTeam(t)
	now := f.e.clock.Now()
	if err := f.e.store.Audit(f.adminID, "template_install_started", "stack "+gwInstallID+" template ad-studio install t0000000000000001", now); err != nil {
		t.Fatal(err)
	}
	if err := f.e.store.Audit(f.adminID, "template_install_started", "stack "+gwInstallID+" template no-such-thing install t0000000000000002", now); err != nil {
		t.Fatal(err)
	}
	got := changesOn(t, f.admin, f.adminIn)
	for _, want := range []string{"added Ad studio", "added a setup"} {
		if !strings.Contains(got, want) {
			t.Errorf("Workspace changes lack %q", want)
		}
	}
	for _, slug := range []string{"ad-studio", "no-such-thing"} {
		if strings.Contains(got, slug) {
			t.Errorf("Workspace changes show the raw name %q", slug)
		}
	}
}

func TestChangesContributorSeesYou(t *testing.T) {
	f := newAppTeam(t)
	con := accountIDOf(t, f.e, "con@example.test")
	if err := f.e.store.Audit(con, "app_created", "stack "+gwInstallID+" app "+strings.Repeat("c", 32)+" recipe gitea", f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if got := changesOn(t, f.con, f.conIn); !strings.Contains(got, "You added an app") {
		t.Errorf("a contributor's own change does not read as You: %q", got)
	}
}

func TestChangesTemplateAppsListedOnce(t *testing.T) {
	f := newAppTeam(t)
	now := f.e.clock.Now()
	app := strings.Repeat("d", 32)
	f.g.apps = []gateway.App{{ID: app, Name: "shop", Recipe: "gitea", State: "running"}}
	for _, r := range []struct{ action, detail string }{
		{"app_created", "stack " + gwInstallID + " app " + app + " recipe gitea"},
		{"app_request_queued", "stack " + gwInstallID + " app " + app + " add"},
		{"template_install_started", "stack " + gwInstallID + " template ad-studio install t0000000000000003 apps " + app},
	} {
		if err := f.e.store.Audit(f.adminID, r.action, r.detail, now); err != nil {
			t.Fatal(err)
		}
	}
	got := changesOn(t, f.admin, f.adminIn)
	if n := strings.Count(got, "Boss added"); n != 1 || !strings.Contains(got, "Boss added Ad studio") {
		t.Errorf("a template install is listed %d times (want once, as Ad studio): %q", n, got)
	}
}

// Many changes in another workspace do not push this workspace's out.
func TestChangesFilteredByWorkspaceInQuery(t *testing.T) {
	f := newAppTeam(t)
	now := f.e.clock.Now()
	if err := f.e.store.Audit(f.adminID, "app_created", "stack "+gwInstallID+" app "+strings.Repeat("e", 32)+" recipe gitea", now); err != nil {
		t.Fatal(err)
	}
	other := strings.Repeat("5", 32)
	for i := 0; i < 250; i++ {
		if err := f.e.store.Audit(f.adminID, "app_created", "stack "+other+" app "+strings.Repeat("f", 32)+" recipe gitea", now); err != nil {
			t.Fatal(err)
		}
	}
	if got := changesOn(t, f.admin, f.adminIn); !strings.Contains(got, "Boss added an app") {
		t.Errorf("this workspace's change is lost behind another's: %q", got)
	}
}
