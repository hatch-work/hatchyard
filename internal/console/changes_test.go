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
