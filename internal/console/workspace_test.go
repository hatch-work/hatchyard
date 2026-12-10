package console

import (
	"html"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// The workspace Overview: the title, the two actions, Your apps in its
// order, Needs your input and App health in the rail.
func TestWorkspaceOverview(t *testing.T) {
	f := newAppTeam(t)
	now := f.e.clock.Now()
	f.g.apps = []gateway.App{ // eight apps: one needs input, one setting up, six running
		{ID: hex32("1"), Name: "crm", Recipe: "twenty", State: "running", Hosts: []string{"crm.example.com"}, LastRequest: now.Add(-3 * time.Minute)},
		{ID: hex32("2"), Name: "blog", Recipe: "ghost", State: "needs-setup", Message: "Create the blog's owner account.\nMore text."},
		{ID: hex32("3"), Name: "stats", Recipe: "umami", State: "failed"},
		{ID: hex32("4"), Name: "lists", Recipe: "listmonk", State: "running", Hosts: []string{"lists.example.com"}, LastRequest: now.Add(-1 * time.Hour)},
		{ID: hex32("5"), Name: "vault", Recipe: "vaultwarden", State: "sleeping", Hosts: []string{"vault.example.com"}, LastRequest: now.Add(-2 * time.Hour)},
		{ID: hex32("6"), Name: "status", Recipe: "uptime-kuma", State: "running", Hosts: []string{"status.example.com"}, LastRequest: now.Add(-3 * time.Hour)},
		{ID: hex32("7"), Name: "papers", Recipe: "paperless-ngx", State: "running", Hosts: []string{"papers.example.com"}, LastRequest: now.Add(-4 * time.Hour)},
		{ID: hex32("8"), Name: "photos", Recipe: "immich", State: "running", Hosts: []string{"photos.example.com"}, LastRequest: now.Add(-5 * time.Hour)},
	}
	f.g.keys = []gateway.Key{
		{Name: "anas-laptop", Grants: []string{"apps:read"}}, {Name: "ci", Grants: []string{"apps:read"}},
		// None of these is an API key a member made for an MCP client.
		{Name: "old", Grants: []string{"apps:read"}, Revoked: true},
		{Name: "ops", Grants: []string{gateway.OperatorGrant}},
		{Name: overviewKeyPrefix + "-1", Grants: []string{gateway.ObserverGrant}},
		{Name: gateway.AgentKeyName, Grants: []string{gateway.AgentGrant}},
	}
	// The workspace has a domain of its own (the gateway is yard.<domain>).
	port := f.g.URL()[strings.LastIndex(f.g.URL(), ":"):]
	if _, err := f.e.store.db.Exec(`UPDATE installs SET url = ?, pin_ip = '127.0.0.1' WHERE id = ?`, "http://yard.hatch.example.com"+port, f.devIn); err != nil {
		t.Fatal(err)
	}
	f.g.mu.Lock()
	f.g.paths = nil
	f.g.mu.Unlock()
	rec := f.dev.do("GET", "/installs/"+f.devIn, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("overview: %d", rec.Code)
	}
	body := rec.Body.String()
	assertCustomerPage(t, "overview", body,
		"Your workspace ·", "Add apps", "Connect your AI", "2 API keys active",
		"Add apps from the marketplace; each one runs in Hatch at its own address. Connect an MCP client with the workspace's MCP address and an API key, and it can call tools in every app.",
		"Your apps", "Needs your input first, then setting up, then the most recently used.",
		"See all 8 apps", "Needs your input", "Finish setup: Create the blog's owner account", "App health",
		"1 needs your input", "1 setting up", "6 running", "Last used 3 minutes ago", "crm.example.com",
		"Usually a few minutes. Nothing to do.", "Private until its setup is done")
	if !strings.Contains(body, `Your workspace · <b class="mono">hatch.example.com</b>`) {
		t.Error("the title does not name the workspace's domain")
	}
	rows := regexp.MustCompile(`<tr[^>]*data-key="([0-9a-f]{32})"`).FindAllStringSubmatch(between(body, `id="h-yours"`, `</table>`), -1)
	if len(rows) != 6 {
		t.Fatalf("Your apps has %d rows, want 6", len(rows))
	}
	if rows[0][1] != hex32("2") || rows[1][1] != hex32("3") || rows[2][1] != hex32("1") || rows[3][1] != hex32("4") {
		t.Errorf("order is not input, setting up, most recently used: %v", rows)
	}
	for _, gone := range []string{"Platform tools", "Recent install requests", "Workspace details", `class="stats"`} {
		if strings.Contains(body, gone) {
			t.Errorf("overview still has %q", gone)
		}
	}
	assertOrder(t, body, `id="h-yours"`, `class="rail"`, `id="input"`, "App health")
	assertOrder(t, body, "Add apps", "Connect your AI") // Add apps is the first control
	assertOrder(t, between(body, `id="main"`, `id="h-yours"`), `href="/installs/`+f.devIn+`/market"`, `href="/installs/`+f.devIn+`/keys"`)
	// The needs-input row: tinted, its to-do under the name, a small solid
	// Finish setup to the app page's setup.
	row := func(id string) string {
		return regexp.MustCompile(`(?s)<tr[^>]*data-key="` + id + `".*?</tr>`).FindString(body)
	}
	blog := html.UnescapeString(row(hex32("2")))
	for _, want := range []string{`class="input"`, `data-state="needs-input"`, "Finish setup: Create the blog's owner account", `class="btn btn-sm btn-arrow"`, `/apps/` + hex32("2") + `#setup`} {
		if !strings.Contains(blog, want) {
			t.Errorf("the needs-input row lacks %q: %s", want, blog)
		}
	}
	// Setting up: Open is shown but unavailable; running: a text link.
	if stats := row(hex32("3")); !strings.Contains(stats, `aria-disabled="true"`) || !strings.Contains(stats, "Address soon") || !strings.Contains(stats, `data-state="setting-up"`) {
		t.Errorf("the setting-up row: %s", stats)
	}
	if crm := row(hex32("1")); !strings.Contains(crm, `<a class="lnk" href="https://crm.example.com"`) || !strings.Contains(crm, "Open crm") {
		t.Errorf("the running row has no Open link: %s", crm)
	}
	// The rail's item says what and why, with one button.
	input := html.UnescapeString(between(body, `id="input"`, "</section>"))
	for _, want := range []string{"Finish setup: Create the blog's owner account (blog)", "Ghost asks for this on its own setup page. It stays private, with no address, until you do.", ">Finish setup"} {
		if !strings.Contains(input, want) {
			t.Errorf("Needs your input lacks %q", want)
		}
	}
	// App health links each state to the Apps page filtered to it, and the
	// ring has the count in the middle.
	health := between(body, `id="h-health"`, "</section>")
	for _, want := range []string{"/apps?state=needs-input", "/apps?state=setting-up", "/apps?state=running", ">8</text>", ">apps</text>", "All apps"} {
		if !strings.Contains(health, want) {
			t.Errorf("App health lacks %q", want)
		}
	}
	assertOrder(t, health, "needs your input", "setting up", "running")
	// Task 6 swaps these.
	for _, id := range []string{`data-live id="ws-apps"`, `data-live id="ws-input"`, `data-live id="ws-health"`} {
		if !strings.Contains(body, id) {
			t.Errorf("overview lacks %s", id)
		}
	}
	// Only two reads: apps and keys.
	for _, p := range f.g.paths {
		if strings.Contains(p, "/api/bundles") || strings.Contains(p, "/api/installs") {
			t.Errorf("the overview still reads %s", p)
		}
	}
}

// One API key reads in the singular; a workspace with no apps and no keys
// says so calmly and offers Add apps.
func TestOverviewNoApps(t *testing.T) {
	f := newAppTeam(t)
	body := f.dev.do("GET", "/installs/"+f.devIn, nil).Body.String()
	assertCustomerPage(t, "overview", body, "No apps in Boss box yet.", "No API keys yet", "Nothing needs your input", "No apps yet.", "Add apps")
	yours := between(body, `id="h-yours"`, "</section>")
	if !strings.Contains(yours, "Add apps") || strings.Contains(yours, "<table") || strings.Contains(yours, "See all") {
		t.Errorf("the empty Your apps: %s", yours)
	}
	f.g.keys = []gateway.Key{{Name: "anas-laptop", Grants: []string{"apps:read"}}}
	body = f.dev.do("GET", "/installs/"+f.devIn, nil).Body.String()
	assertCustomerPage(t, "overview", body, "1 API key active")
}

// A workspace that cannot be read still draws every section, calmly.
func TestOverviewUnreachableIsCalm(t *testing.T) {
	f := newAppTeam(t)
	f.g.mu.Lock()
	f.g.down = http.StatusBadGateway
	f.g.mu.Unlock()
	rec := f.dev.do("GET", "/installs/"+f.devIn, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("overview: %d", rec.Code)
	}
	body := rec.Body.String()
	assertCustomerPage(t, "overview", body, settingUpProblem, "Your apps", "Not known right now", "Needs your input", "App health", "Add apps", "Connect your AI")
	for _, bad := range []string{"502", "Bad Gateway", "error", "No apps in", "No API keys yet", "For site admins:"} {
		if strings.Contains(visibleText(body), bad) {
			t.Errorf("the unreachable overview says %q", bad)
		}
	}
	if !strings.Contains(between(body, `id="h-yours"`, "</section>"), "Not known right now") {
		t.Error("Your apps does not say it is not known right now")
	}
	if !strings.Contains(between(body, `id="h-health"`, "</section>"), "Not known right now") {
		t.Error("App health does not say it is not known right now")
	}
	if input := between(body, `id="input"`, "</section>"); !strings.Contains(input, "Not known right now") || strings.Contains(input, "Nothing needs your input") {
		t.Errorf("Needs your input claims to know: %s", input)
	}
	makeSiteAdmin(t, f.e, "dev@example.test")
	if body := f.dev.do("GET", "/installs/"+f.devIn, nil).Body.String(); !strings.Contains(body, "For site admins:") {
		t.Error("a site admin does not see what went wrong")
	}

	// A key the workspace refuses, on a server the team runs: only they can
	// act, so it is in Needs your input with a way to the settings.
	f.g.mu.Lock()
	f.g.down = 0
	f.g.key = "another key"
	f.g.mu.Unlock()
	body = f.admin.do("GET", "/installs/"+f.adminIn, nil).Body.String()
	input := between(body, `id="input"`, "</section>")
	if !strings.Contains(input, "can&#39;t reach this workspace with its key") || !strings.Contains(input, "Open settings") || !strings.Contains(input, "/installs/"+f.adminIn+"/edit") {
		t.Errorf("Needs your input lacks the refused key: %s", input)
	}
	assertCustomerPage(t, "overview", body, "Not known right now")
}

// A gateway from before the apps API answers 404 for its apps: they are
// not known, and nobody is told of a problem; the keys still show.
func TestOverviewOldGatewayHasNoAppsAPI(t *testing.T) {
	f := newAppTeam(t)
	f.g.keys = []gateway.Key{{Name: "anas-laptop", Grants: []string{"apps:read"}}}
	f.g.mu.Lock()
	f.g.noAppsAPI = true
	f.g.mu.Unlock()
	makeSiteAdmin(t, f.e, "dev@example.test")
	body := f.dev.do("GET", "/installs/"+f.devIn, nil).Body.String()
	if !strings.Contains(between(body, `id="h-yours"`, "</section>"), "Not known right now") {
		t.Error("Your apps does not say it is not known right now")
	}
	for _, bad := range []string{settingUpProblem, "For site admins:", "answers as a gateway"} {
		if strings.Contains(body, bad) {
			t.Errorf("an old gateway's overview says %q", bad)
		}
	}
	if !strings.Contains(body, `<span class="st st-run keys">`) || !strings.Contains(body, "1 API key active") {
		t.Error("the key count is missing or not green")
	}
	// With no keys the status has no green state.
	f.g.keys = nil
	body = f.dev.do("GET", "/installs/"+f.devIn, nil).Body.String()
	if !strings.Contains(body, `<span class="st keys">No API keys yet</span>`) {
		t.Errorf("no keys: %s", between(body, `class="go"`, "</div>"))
	}
}

// A running app with no address shown and no way to open it has no Open
// at all, rather than one "available when setup is done"; an app whose
// id cannot be linked gets no Finish setup button.
func TestOverviewOpenAndSetupEdges(t *testing.T) {
	f := newAppTeam(t)
	f.g.apps = []gateway.App{
		{ID: hex32("1"), Name: "crm", Recipe: "twenty", State: "running"},
		{ID: "not-an-id", Name: "odd", Recipe: "ghost", State: "needs-setup", Message: "Make the owner."},
	}
	body := f.dev.do("GET", "/installs/"+f.devIn, nil).Body.String()
	crm := regexp.MustCompile(`(?s)<tr[^>]*data-key="` + hex32("1") + `".*?</tr>`).FindString(body)
	if crm == "" || strings.Contains(crm, "aria-disabled") || strings.Contains(crm, "setup is done") || strings.Contains(crm, ">Open<") {
		t.Errorf("the running app without an address: %s", crm)
	}
	input := between(body, `id="input"`, "</section>")
	if !strings.Contains(input, "Finish setup: Make the owner (odd)") || strings.Contains(input, `href="#setup"`) || strings.Contains(input, "btn") {
		t.Errorf("the unlinkable app's item: %s", input)
	}
}
