package console

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// appPageApps gives the fake gateway three apps: crm (a Twenty) running at
// crm.example.com in size medium, with two MCP tools, calls from two API
// keys and a backup each of the last three nights; blog (a Ghost) waiting
// on its setup; stats (an Umami) setting up.
func appPageApps(f *appTeam) {
	now := f.e.clock.Now()
	f.g.mu.Lock()
	defer f.g.mu.Unlock()
	f.g.apps = []gateway.App{
		{ID: hex32("1"), Name: "crm", Recipe: "twenty", RecipeVersion: "2.67.0", State: "running", Size: "medium",
			Hosts: []string{"crm.example.com"}, LastRequest: now.Add(-3 * time.Minute), CreatedAt: now.Add(-48 * time.Hour)},
		{ID: hex32("2"), Name: "blog", Recipe: "ghost", State: "needs-setup", Size: "small", Message: "Create the blog's owner account.\nOpen its setup page."},
		{ID: hex32("3"), Name: "stats", Recipe: "umami", State: "installing", Size: "small"},
	}
	f.g.bundles = append(f.g.bundles, gateway.Bundle{Name: "twenty", Tools: []gateway.Tool{
		{Name: "twenty.find_people", Description: "Find contacts and companies.\nSearches by name or email."},
		{Name: "twenty.add_contact", Description: "Add a contact."},
	}})
	f.g.calls = []gateway.Call{
		{At: now.Add(-time.Hour), KeyName: "anas-laptop", Tool: "twenty.find_people", Bundle: "twenty", Status: gateway.StatusOK},
		{At: now.Add(-26 * time.Hour), KeyName: "anas-laptop", Tool: "twenty.find_people", Bundle: "twenty", Status: gateway.StatusOK},
		{At: now.Add(-50 * time.Hour), KeyName: "ci", Tool: "twenty.add_contact", Bundle: "twenty", Status: gateway.StatusOK},
		// Not counted: the operator, and a call older than 7 days.
		{At: now.Add(-2 * time.Hour), KeyName: gateway.OperatorGrant, Tool: "twenty.find_people", Bundle: "twenty", Status: gateway.StatusOK},
		{At: now.Add(-8 * 24 * time.Hour), KeyName: "ci", Tool: "twenty.add_contact", Bundle: "twenty", Status: gateway.StatusOK},
	}
	var snaps []gateway.BackupSnapshot
	for d := range 3 {
		snaps = append(snaps, gateway.BackupSnapshot{ID: strings.Repeat("ab", 32), Time: now.Add(-time.Duration(d)*24*time.Hour - 6*time.Hour), Reason: "scheduled"})
	}
	f.g.backups = gateway.BackupStatus{Configured: true, Items: []gateway.BackupItem{
		{ID: "app:" + hex32("1"), Title: "crm", LastGood: snaps[0].Time, Restorable: true, Snapshots: snaps},
	}}
}

// ownApp records app id as the team's, added by the admin through this
// workspace's connection, as installing it from the console does.
func ownApp(t *testing.T, f *appTeam, gwURL, id, name, recipe string) {
	t.Helper()
	m, err := f.e.store.MembershipOf(f.adminID)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(gwKeyA))
	if err := f.e.store.InsertStackApp(stackApp{TeamID: m.TeamID, StackID: gwInstallID, AppID: id, URL: gwURL, KeySHA256: hex.EncodeToString(sum[:]),
		AppName: name, Recipe: recipe, CreatedBy: f.adminID, CreatedAt: f.e.clock.Now().Add(-48 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
}

// flat is s with each run of white space one space.
func flat(s string) string { return strings.Join(strings.Fields(s), " ") }

func TestAppPageV4(t *testing.T) {
	f := newAppTeam(t)
	// Enterprise, so the rail has Size (sizes_test.go).
	setTeamPlan(t, f.e, planEnterprise)
	appPageApps(f)
	ownApp(t, f, f.g.URL(), hex32("1"), "crm", "twenty")
	path := "/installs/" + f.devIn + "/apps/" + hex32("1")
	rec := f.dev.do("GET", path, nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("app page: %d", rec.Code)
	}
	assertCustomerPage(t, "app", body, "Apps", "Open Twenty", "Works with",
		"doesn't work with another app in", "MCP tools", "tool calls in the last 7 days",
		"Address", "Copy", "Your own domain", "State", "Size", "Medium", "For a team of up to about 20",
		"Backups", "Last backed up", "Back up now", "Restore", "All backups", "Facts", "Changes", "Remove", "refreshes every 5s")
	assertOrder(t, body, "Works with", `id="h-logs"`, `id="h-req"`, "MCP tools", "Remove")
	assertOrder(t, between(body, `class="rail"`, `</aside>`), "Address", "State", "Size", "Backups", "Facts", "Changes")
	for _, gone := range []string{"Sign in to", "CPU", "memory", `http-equiv="refresh"`, "Recent requests", "style="} {
		if strings.Contains(body, gone) {
			t.Errorf("app page has %q", gone)
		}
	}
	text := flat(visibleText(body))
	for _, want := range []string{
		"CRM · A customer relationship manager", // the kind and the recipe's first sentence
		"crm doesn't work with another app in Boss box yet.",
		"3 tool calls in the last 7 days, from 2 API keys",
		"Find contacts and companies.", "twenty.find_people", "2 calls", "1 call",
		"crm.example.com", "Last used 3 minutes ago",
		"Last backed up 6 hours ago",
		"Twenty 2.67.0", "Added by", "Boss",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("app page lacks %q", want)
		}
	}
	if strings.Contains(text, "Searches by name or email") {
		t.Error("a tool shows more than the first line of its description")
	}
	// The breadcrumb row: Apps / crm, with the freshness line on its right.
	trail := between(body, `<div class="trail">`, `</div>`)
	if !strings.Contains(trail, `href="/installs/`+f.devIn+`/apps"`) || !strings.Contains(trail, ">crm<") || !strings.Contains(trail, "data-fresh=") {
		t.Errorf("the breadcrumb row: %s", trail)
	}
	// Copy works by the script, with no inline handler.
	if !strings.Contains(body, `data-copy="crm.example.com"`) || strings.Contains(body, "onclick") {
		t.Error("the Copy button is not a data-copy button")
	}
	// This workspace's only name is made from its IP: no domain of your own yet.
	if !strings.Contains(text, "Custom domains are available once this workspace has its own name.") || strings.Contains(body, `name="host"`) {
		t.Error("a workspace with no name of its own offers a domain")
	}
	// Backups: Back up now posts this app; Restore and All backups link to the Backups page.
	bk := between(body, `aria-labelledby="h-bk"`, `</section>`)
	for _, want := range []string{`action="/installs/` + f.devIn + `/backups/now"`, `name="item" value="app:` + hex32("1") + `"`,
		`href="/installs/` + f.devIn + `/backups"`, `class="nights"`} {
		if !strings.Contains(bk, want) {
			t.Errorf("Backups lacks %s", want)
		}
	}
	if n := strings.Count(bk, `<i class="done"`); n != 3 {
		t.Errorf("%d nights marked backed up, want 3", n)
	}
	// The 7-day bars: one bar a day.
	if bars := between(body, `<svg class="mini"`, `</svg>`); strings.Count(bars, "<rect") != 7 {
		t.Errorf("the tool bars: %s", bars)
	}
}

// On a workspace with a name of its own, Your own domain posts what the
// domains page posts.
func TestAppPageOwnDomainForm(t *testing.T) {
	e := newInstallEnv(t)
	f := &appTeam{e: e, g: newFakeGateway(t, gwKeyA, gwInstallID)}
	f.adminID = e.addAccount("boss@example.test", "a long test password", false)
	f.admin = e.browser("192.0.2.110")
	f.admin.mustSignIn("boss@example.test", "a long test password")
	appPageApps(f)
	id := hex32("d")
	domainInstallAt(t, e, f.adminID, id, "yard.example.com", f.g, gwKeyA)
	ownApp(t, f, "http://yard.example.com"+f.g.URL()[strings.LastIndex(f.g.URL(), ":"):], hex32("1"), "crm", "twenty")
	body := f.admin.do("GET", "/installs/"+id+"/apps/"+hex32("1"), nil).Body.String()
	assertCustomerPage(t, "app", body, "Your own domain", "Use this domain")
	form := between(body, `action="/installs/`+id+`/apps/`+hex32("1")+`/domains"`, `</form>`)
	for _, want := range []string{`name="csrf"`, `name="host"`, `name="action" value="add"`} {
		if !strings.Contains(form, want) {
			t.Errorf("the domain form lacks %s: %s", want, form)
		}
	}
}

func TestAppPageNeedsInputHead(t *testing.T) {
	f := newAppTeam(t)
	appPageApps(f)
	path := "/installs/" + f.devIn + "/apps/" + hex32("2")
	body := f.dev.do("GET", path, nil).Body.String()
	assertCustomerPage(t, "app", body, "Finish setup", "Finish setup: Create the blog's owner account",
		"Ghost asks for this on its own setup page.", "MCP clients can call these once blog is running.",
		"Private until its setup is done", "Needs your input", "CMS · A publishing platform")
	head := between(body, `class="aphead`, `</header>`)
	if !strings.Contains(head, `href="#setup"`) || !strings.Contains(head, "Finish setup") || strings.Contains(head, "Open Ghost") {
		t.Errorf("the head: %s", head)
	}
	if !strings.Contains(body, `id="setup"`) {
		t.Error("no #setup anchor for Finish setup")
	}
	if strings.Contains(between(body, `aria-labelledby="h-addr"`, `</section>`), "data-copy") {
		t.Error("an app with no address has a Copy button")
	}
	// Setting up: Open is shown, not usable.
	body = f.dev.do("GET", "/installs/"+f.devIn+"/apps/"+hex32("3"), nil).Body.String()
	assertCustomerPage(t, "app", body, "Setting up", "Usually a few minutes. Nothing to do.", "Open Umami", "Address soon")
	if !strings.Contains(between(body, `class="aphead`, `</header>`), `aria-disabled="true"`) {
		t.Error("Open is usable while the app sets up")
	}
}

func TestAppPageWorksWith(t *testing.T) {
	f := newAppTeam(t)
	appPageApps(f)
	f.g.mu.Lock()
	f.g.apps[0].Wires = []gateway.AppWire{{To: "settings.email_key", From: hex32("4"), Value: "api_token"}}
	f.g.apps = append(f.g.apps, gateway.App{ID: hex32("4"), Name: "lists", Recipe: "listmonk", State: "running", Hosts: []string{"lists.example.com"}})
	f.g.mu.Unlock()
	f.e.srv.wireWords = map[wireKey]templates.WireSays{{Taker: "twenty", Giver: "listmonk"}: {Uses: "sends email through", UsedBy: "sends the email for"}}
	body := f.dev.do("GET", "/installs/"+f.devIn+"/apps/"+hex32("1"), nil).Body.String()
	ww := flat(visibleText(between(body, `aria-labelledby="h-ww"`, `</section>`)))
	for _, want := range []string{"lists", "Running", "crm sends email through lists.", "crm uses lists."} {
		if !strings.Contains(ww, want) {
			t.Errorf("Works with lacks %q: %s", want, ww)
		}
	}
	if strings.Contains(ww, "doesn't work with") {
		t.Error("the no-links sentence shows beside a link")
	}
	// From the other side.
	body = f.dev.do("GET", "/installs/"+f.devIn+"/apps/"+hex32("4"), nil).Body.String()
	if ww := flat(visibleText(between(body, `aria-labelledby="h-ww"`, `</section>`))); !strings.Contains(ww, "lists sends the email for crm.") || !strings.Contains(ww, "crm uses lists.") {
		t.Errorf("Works with from the giver's side: %s", ww)
	}
	// No words, no link: a wire without says: is not drawn.
	f.e.srv.wireWords = nil
	body = f.dev.do("GET", "/installs/"+f.devIn+"/apps/"+hex32("1"), nil).Body.String()
	if !strings.Contains(flat(visibleText(body)), "crm doesn't work with another app in Boss box yet.") {
		t.Error("a link without words was drawn")
	}
}

func TestAppPageSuggestsAPartner(t *testing.T) {
	f := newAppTeam(t)
	appPageApps(f)
	f.e.srv.wireWords = map[wireKey]templates.WireSays{{Taker: "twenty", Giver: "listmonk"}: {Uses: "sends email through", UsedBy: "sends the email for"}}
	body := f.dev.do("GET", "/installs/"+f.devIn+"/apps/"+hex32("1"), nil).Body.String()
	ww := between(body, `aria-labelledby="h-ww"`, `</section>`)
	if !strings.Contains(ww, `href="/installs/`+f.devIn+`/market/listmonk"`) || !strings.Contains(flat(visibleText(ww)), "Add listmonk") {
		t.Errorf("no suggestion: %s", ww)
	}
	// Installed already: no suggestion.
	f.g.mu.Lock()
	f.g.apps = append(f.g.apps, gateway.App{ID: hex32("4"), Name: "lists", Recipe: "listmonk", State: "running"})
	f.g.mu.Unlock()
	body = f.dev.do("GET", "/installs/"+f.devIn+"/apps/"+hex32("1"), nil).Body.String()
	if strings.Contains(body, "/market/listmonk") {
		t.Error("an installed app is suggested")
	}
}

// The member's own app keeps every function of the old page: the setup,
// credentials, domain, upgrade and remove forms, and Facts names who added it.
func TestAppPageOwnAppKeepsItsForms(t *testing.T) {
	f := newAppTeam(t)
	code, id := installApp(f.admin, f.adminIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"status"}, "size": {"small"}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, id)
	}
	f.g.mu.Lock()
	f.g.apps[0].State, f.g.apps[0].Hosts = "running", []string{"status.example.com"}
	f.g.mu.Unlock()
	base := "/installs/" + f.adminIn + "/apps/" + id
	body := f.admin.do("GET", base, nil).Body.String()
	for _, want := range []string{
		`href="` + base + `/domains"`,
		`action="` + base + `/requests"`, `value="upgrade"`, `value="remove"`, `name="confirm"`,
		`<h2 id="h-creds">Credentials</h2>`,
		`action="/installs/` + f.adminIn + `/backups/now"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("own app page lacks %s", want)
		}
	}
	text := flat(visibleText(between(body, `aria-labelledby="h-facts"`, `</section>`)))
	for _, want := range []string{"Added by", "Boss", "Added on its own", "Uptime Kuma"} {
		if !strings.Contains(text, want) {
			t.Errorf("Facts lacks %q: %s", want, text)
		}
	}
	if !strings.Contains(visibleText(between(body, `aria-labelledby="h-chg"`, `</section>`)), "status") {
		t.Error("Changes does not list adding the app")
	}
	// A contributor sees the page but none of the forms that change it.
	body = f.con.do("GET", "/installs/"+f.conIn+"/apps/"+id, nil).Body.String()
	for _, gone := range []string{`value="remove"`, `/backups/now"`, `name="host"`} {
		if strings.Contains(body, gone) {
			t.Errorf("a contributor sees %s", gone)
		}
	}
}

func TestSizeWords(t *testing.T) {
	for _, c := range []struct {
		size, word, note string
		bars             int
	}{
		{"small", "Small", "For a few people", 1},
		{"medium", "Medium", "For a team of up to about 20", 2},
		{"large", "Large", "For a busy team, or lots of data", 3},
		{"x_large", "X large", "", 0},
	} {
		w, n, b := sizeWords(c.size)
		if w != c.word || n != c.note || b != c.bars {
			t.Errorf("sizeWords(%q) = %q, %q, %d", c.size, w, n, b)
		}
	}
}

func TestAppToolBundle(t *testing.T) {
	a := gateway.App{Name: "crm", Recipe: "twenty"}
	bs := []gateway.Bundle{{Name: "apps"}, {Name: "twenty"}, {Name: "crm"}, {Name: gateway.AppToolBundle("crm")}}
	for _, c := range []struct {
		bundles []gateway.Bundle
		want    string
	}{
		{bs, gateway.AppToolBundle("crm")},
		{bs[:3], "crm"},
		{bs[:2], "twenty"},
		{bs[:1], ""},
	} {
		b, ok := appToolBundle(a, c.bundles)
		if b.Name != c.want || ok != (c.want != "") {
			t.Errorf("appToolBundle with %d bundles = %q, %v; want %q", len(c.bundles), b.Name, ok, c.want)
		}
	}
	// A built-in bundle is never an app's, whatever the app is called.
	if _, ok := appToolBundle(gateway.App{Name: "apps", Recipe: "apps"}, bs); ok {
		t.Error("the built-in apps bundle was taken for an app's tools")
	}
}

// A removed app's page says it is removed, in a neutral tone: no Open,
// no wait for MCP tools, no Back up now.
func TestAppPageRemoved(t *testing.T) {
	f := newAppTeam(t)
	appPageApps(f)
	ownApp(t, f, f.g.URL(), hex32("1"), "crm", "twenty")
	path := "/installs/" + f.adminIn + "/apps/" + hex32("1")
	if !strings.Contains(f.admin.do("GET", path, nil).Body.String(), "Back up now") {
		t.Fatal("the running app has no Back up now")
	}
	f.g.changeApp(hex32("1"), func(a *gateway.App) { a.State, a.DataKept = "removed", true })
	body := f.admin.do("GET", path, nil).Body.String()
	head := between(body, `class="aphead`, `</header>`)
	text := flat(visibleText(head))
	if !strings.Contains(text, "Removed") || !strings.Contains(text, "Install it again to bring it back.") {
		t.Errorf("the head: %s", text)
	}
	if strings.Contains(text, "Open Twenty") || strings.Contains(head, `aria-disabled`) || strings.Contains(head, "st-setup") || !strings.Contains(head, "st-off") {
		t.Errorf("the head reads as setting up: %s", head)
	}
	if strings.Contains(body, "Usually a few minutes") || strings.Contains(body, "MCP clients can call these once") {
		t.Error("a removed app's page says it is on its way")
	}
	if strings.Contains(between(body, `aria-labelledby="h-bk"`, `</section>`), "Back up now") {
		t.Error("a removed app offers Back up now")
	}
	noHiddenWords(t, "the removed app's page", body)
}

// A running app with no address to open has no button in its head, not
// a disabled one that says to wait for setup.
func TestAppPageRunningWithoutOpen(t *testing.T) {
	f := newAppTeam(t)
	appPageApps(f)
	f.g.changeApp(hex32("1"), func(a *gateway.App) { a.Hosts = nil })
	head := between(f.dev.do("GET", "/installs/"+f.devIn+"/apps/"+hex32("1"), nil).Body.String(), `class="aphead`, `</header>`)
	if strings.Contains(head, "aria-disabled") || strings.Contains(head, "Open Twenty") || strings.Contains(head, "setup is done") {
		t.Errorf("the head: %s", head)
	}
}

// The setup section does not repeat the head's to-do, and Restore, like
// Back up now, is for members who can deploy.
func TestAppPageSetupAndRestore(t *testing.T) {
	f := newAppTeam(t)
	appPageApps(f)
	body := f.dev.do("GET", "/installs/"+f.devIn+"/apps/"+hex32("2"), nil).Body.String()
	if setup := between(body, `id="setup"`, `</section>`); strings.Contains(setup, "Create the blog") {
		t.Errorf("the setup section repeats the to-do: %s", setup)
	}
	path := "/installs/" + f.adminIn + "/apps/" + hex32("1")
	ownApp(t, f, f.g.URL(), hex32("1"), "crm", "twenty")
	if !strings.Contains(between(f.admin.do("GET", path, nil).Body.String(), `aria-labelledby="h-bk"`, `</section>`), "Restore") {
		t.Error("an admin has no Restore")
	}
	if bk := between(f.con.do("GET", path, nil).Body.String(), `aria-labelledby="h-bk"`, `</section>`); bk == "" || strings.Contains(bk, "Restore") || strings.Contains(bk, "Back up now") {
		t.Errorf("a contributor can restore: %s", bk)
	}
}

// The counts and the bars use one window, from UTC midnight 6 days ago;
// a full page of calls says 1000+.
func TestAppToolsWindow(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	b := gateway.Bundle{Name: "x", Tools: []gateway.Tool{{Name: "x.a"}}}
	calls := []gateway.Call{
		{At: time.Date(2026, 12, 2, 20, 0, 0, 0, time.UTC), KeyName: "k1", Tool: "x.a", Bundle: "x", Status: gateway.StatusOK},
		{At: time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC), KeyName: "k2", Tool: "x.a", Bundle: "x", Status: gateway.StatusOK},
	}
	if s := appToolsSince(now); !s.Equal(time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("since %v", s)
	}
	v := &appView{}
	appToolsOf(v, b, calls, now)
	if v.ToolsLine != "1 tool call in the last 7 days, from 1 API key" || v.Tools[0].Calls != 1 {
		t.Errorf("one window: %q %+v", v.ToolsLine, v.Tools)
	}
	many := make([]gateway.Call, appToolLimit)
	for i := range many {
		many[i] = calls[1]
	}
	v = &appView{}
	appToolsOf(v, b, many, now)
	if !strings.HasPrefix(v.ToolsLine, "1000+ tool calls") {
		t.Errorf("a full page: %q", v.ToolsLine)
	}
}

// An app being removed reads as removed, not as setting up, and its Remove
// section does not offer to remove it again.
func TestAppPageRemoving(t *testing.T) {
	f := newAppTeam(t)
	appPageApps(f)
	ownApp(t, f, f.g.URL(), hex32("1"), "crm", "twenty")
	path := "/installs/" + f.adminIn + "/apps/" + hex32("1")
	f.g.changeApp(hex32("1"), func(a *gateway.App) { a.State = "removing" })
	body := f.admin.do("GET", path, nil).Body.String()
	head := between(body, `class="aphead`, `</header>`)
	if text := flat(visibleText(head)); !strings.Contains(text, "Removed") || strings.Contains(text, "Setting up") || !strings.Contains(head, "st-off") {
		t.Errorf("a removing app's head: %s", text)
	}
	if strings.Contains(body, "Usually a few minutes") || strings.Contains(body, "MCP clients can call these once") {
		t.Error("a removing app's page says it is on its way")
	}
	rm := between(body, `aria-labelledby="h-rm"`, `</section>`)
	if strings.Contains(rm, `value="remove" class="btn-danger">Remove crm`) {
		t.Error("a removing app offers Remove again")
	}
}

// A page drawn again after a POST (here a refused purge) has no freshness
// line: its poll would fetch the POST's address.
func TestAppPageNoFreshAfterPost(t *testing.T) {
	f := newAppTeam(t)
	appPageApps(f)
	ownApp(t, f, f.g.URL(), hex32("1"), "crm", "twenty")
	path := "/installs/" + f.adminIn + "/apps/" + hex32("1")
	if !strings.Contains(f.admin.do("GET", path, nil).Body.String(), "data-fresh=") {
		t.Fatal("the app page has no freshness line")
	}
	tok := f.admin.csrf(path)
	rec := f.admin.do("POST", path+"/requests", url.Values{"csrf": {tok}, "action": {"remove"}, "purge": {"1"}, "confirm": {"nope"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("refused purge: %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "data-fresh=") {
		t.Error("the page drawn after a POST polls for freshness")
	}
}

// A blue/green release whose new version waits for room in the app's limit
// shows Setting up and why, in plain words; a normal switch shows Setting
// up alone, and a finished one nothing. No Kubernetes text reaches the page.
func TestAppPageReleaseWaitingForRoom(t *testing.T) {
	f := newAppTeam(t)
	now := f.e.clock.Now()
	f.e.srv.recipes["site"] = &recipes.Recipe{Name: "site", Category: "website", Source: recipes.Source{Build: &recipes.Build{Git: "https://git.example.com/acme/site"}}}
	f.g.mu.Lock()
	f.g.apps = []gateway.App{{ID: hex32("5"), Name: "site", Recipe: "site", State: "running", Hosts: []string{"site.example.com"}}}
	f.g.mu.Unlock()
	page := func(deploy string) string {
		t.Helper()
		snap := `{"bundles":["gitea"],"builds":[{"repo":"acme/site","state":"passed","at":"` + now.Add(-5*time.Minute).UTC().Format(time.RFC3339) + `"}],"deploys":[` + deploy + `]}`
		if err := f.e.srv.store.PutOverviewRead(f.devIn, snap, now); err != nil {
			t.Fatal(err)
		}
		return f.dev.do("GET", "/installs/"+f.devIn+"/apps/"+hex32("5"), nil).Body.String()
	}

	body := page(`{"name":"acme-site","health":"Progressing","blue_green":"switching","waits_for_room":true}`)
	assertCustomerPage(t, "held release", body, "New version", "Setting up", lineWaitsForRoom)
	text := visibleText(body)
	for _, bad := range []string{"quota", "pods", "switching", "ReplicaSet", "Progressing"} {
		if strings.Contains(text, bad) {
			t.Errorf("held release page shows %q", bad)
		}
	}

	body = page(`{"name":"acme-site","health":"Progressing","blue_green":"switching"}`)
	assertCustomerPage(t, "normal switch", body, "New version", "Setting up")
	if strings.Contains(visibleText(body), lineWaitsForRoom) {
		t.Error("a normal switch says it waits for room")
	}

	body = page(`{"name":"acme-site","health":"Healthy","blue_green":"new version live"}`)
	if strings.Contains(visibleText(body), "New version") {
		t.Error("a finished release still shows New version")
	}
}

// The overview read keeps only whether a Rollout's health message says the
// new version was refused for room, never the message; blueGreen keeps its
// words for site admins.
func TestWaitsForRoom(t *testing.T) {
	held := `ReplicaSet "site-5d8f" create Pod "site-5d8f-x" failed: pods "site-5d8f-x" is forbidden: exceeded quota: hatchyard, requested: pods=1, used: pods=2, limited: pods=2`
	if !waitsForRoom(held) {
		t.Error("a quota refusal does not read as waiting for room")
	}
	for _, m := range []string{"", "updated replicas are still becoming available", "Rollout is paused"} {
		if waitsForRoom(m) {
			t.Errorf("waitsForRoom(%q) = true", m)
		}
	}
	if got := blueGreen("Progressing"); got != "switching" {
		t.Errorf("blueGreen(Progressing) = %q, want switching", got)
	}
	if releaseOf(snapDeploy{BlueGreen: "new version live"}) != nil {
		t.Error("a live new version has a New version line")
	}
}

// A removed app whose data is kept says, in plain words, until when: the
// day a server on an older release deletes it, or until you delete it.
func TestAppPageDataKeptUntil(t *testing.T) {
	f := newAppTeam(t)
	appPageApps(f)
	ownApp(t, f, f.g.URL(), hex32("1"), "crm", "twenty")
	path := "/installs/" + f.adminIn + "/apps/" + hex32("1")
	f.g.changeApp(hex32("1"), func(a *gateway.App) {
		a.State, a.DataKept, a.Message = "removed", true, "removed; the data is kept until 2026-12-18"
	})
	body := f.admin.do("GET", path, nil).Body.String()
	rm := flat(visibleText(between(body, `aria-labelledby="h-rm"`, `</section>`)))
	if !strings.Contains(rm, "Data kept until 18 Dec 2026.") || strings.Contains(rm, "2026-12-18") {
		t.Errorf("the Remove section: %s", rm)
	}
	noHiddenWords(t, "the dated kept app's page", body)
	// With no day from the gateway, the data is kept until you delete it.
	for _, msg := range []string{"removed; its database is kept until you delete its data", ""} {
		f.g.changeApp(hex32("1"), func(a *gateway.App) { a.Message = msg })
		body = f.admin.do("GET", path, nil).Body.String()
		rm := flat(visibleText(between(body, `aria-labelledby="h-rm"`, `</section>`)))
		if !strings.Contains(rm, "The app is removed. Data kept until you delete it.") || strings.Contains(rm, "7 days") {
			t.Errorf("with no day (%q): %s", msg, rm)
		}
		noHiddenWords(t, "the kept app's page", body)
	}
}
