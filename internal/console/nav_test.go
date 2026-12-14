package console

import (
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// between returns the part of body from the first open up to the first
// close after it, or "" when open is not there.
func between(body, open, close string) string {
	i := strings.Index(body, open)
	if i < 0 {
		return ""
	}
	rest := body[i:]
	if j := strings.Index(rest, close); j >= 0 {
		return rest[:j+len(close)]
	}
	return rest
}

// hrefsIn lists the link addresses and texts of a piece of a page, in
// order, as "text href" (a count after the text is left out).
func hrefsIn(part string) []string {
	var out []string
	for _, m := range regexp.MustCompile(`<a [^>]*href="([^"]*)"[^>]*>(?:<svg.*?</svg>)?([^<]*)(?:<span class="cnt">\d+</span>)?</a>`).FindAllStringSubmatch(part, -1) {
		out = append(out, m[2]+" "+m[1])
	}
	return out
}

// The stack pages have no tab row: the sidebar is the only menu, and every
// old tab address still answers.
func TestStackPagesHaveNoTabs(t *testing.T) {
	f := newAppTeam(t)
	base := "/installs/" + f.adminIn
	for _, p := range []string{base, base + "/apps", base + "/apps?view=fit", base + "/market", base + "/market/uptime-kuma",
		base + "/keys", base + "/scans", base + "/backups", base + "/calls", base + "/templates", base + "/apps/new?recipe=uptime-kuma",
		base + "/edit"} {
		rec := f.admin.do("GET", p, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: %d", p, rec.Code)
		}
		body := rec.Body.String()
		if strings.Contains(body, `class="tabs"`) || strings.Contains(body, `aria-label="Stack"`) {
			t.Errorf("%s still has the stack's tab row", p)
		}
	}
}

// The sidebar has two groups, Workspace and Team, in the spec's order; on
// a stack page each item links into that stack.
func TestSidebarHasTheTwoGroups(t *testing.T) {
	f := newAppTeam(t)
	base := "/installs/" + f.adminIn
	body := f.admin.do("GET", base+"/apps", nil).Body.String()
	side := between(body, `<aside class="sidebar"`, `</aside>`)
	ws := between(side, `<nav class="nav-group" aria-label="Workspace">`, `</nav>`)
	want := []string{"Overview " + base, "Apps " + base + "/apps", "Add apps " + base + "/market",
		"Changes " + base + "/changes", "Activity " + base + "/calls", "Backups " + base + "/backups"}
	if got := hrefsIn(ws); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("Workspace group:\n got %q\nwant %q", got, want)
	}
	team := between(side, `<nav class="nav-group" aria-label="Team">`, `</nav>`)
	want = []string{"Connect your AI " + base + "/keys", "Credentials /credentials"}
	if got := hrefsIn(team); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("Team group:\n got %q\nwant %q", got, want)
	}
	if !strings.Contains(ws, `href="`+base+`/apps" aria-current="page"`) {
		t.Error("Apps is not marked as the current page")
	}
	// The workspace switcher lists the stacks this person can open.
	sw := between(body, `<details class="switcher"`, `</details>`)
	if !strings.Contains(sw, "Boss box") || !strings.Contains(sw, `href="`+base+`/apps"`) {
		t.Errorf("the switcher does not offer the stack: %s", sw)
	}
	// The developer's switcher offers the same team stack.
	devSide := between(f.dev.do("GET", base+"/apps", nil).Body.String(), `<details class="switcher"`, `</details>`)
	if !strings.Contains(devSide, "Boss box") || !strings.Contains(devSide, `href="`+base+`/apps"`) {
		t.Errorf("the developer's switcher does not offer the team's stack: %s", devSide)
	}
	// A page without a stack links the sidebar to the pages that ask which.
	body = f.admin.do("GET", "/credentials", nil).Body.String()
	if !strings.Contains(body, `href="`+base+`/backups"`) {
		t.Error("with one stack, the sidebar does not go straight to it")
	}
}

// Every signed-in page has a top bar with search and a profile menu.
func TestTopBarHasSearchAndProfile(t *testing.T) {
	f := newAppTeam(t)
	for _, p := range []string{"/workspaces", "/credentials", "/installs/" + f.adminIn + "/apps", "/account"} {
		body := f.admin.do("GET", p, nil).Body.String()
		bar := between(body, `<header class="topbar"`, `</header>`)
		if !strings.Contains(bar, `<form class="search" method="get" action="/search" role="search">`) || !strings.Contains(bar, `name="q"`) {
			t.Errorf("%s: no search form in the top bar", p)
		}
		if !strings.Contains(bar, `<details class="profile">`) || !strings.Contains(bar, `action="/signout"`) || !strings.Contains(bar, `href="/account"`) {
			t.Errorf("%s: no profile menu in the top bar", p)
		}
		if !strings.Contains(bar, `#input"`) {
			t.Errorf("%s: no bell", p)
		}
		// The freshness line's first-party script is the only one.
		low := strings.ToLower(regexp.MustCompile(`<script src="/static/console\.js\?v=[0-9a-f]+" defer></script>`).ReplaceAllString(body, ""))
		if strings.Contains(low, "<script") || strings.Contains(low, " style=") {
			t.Errorf("%s: a script or an inline style", p)
		}
	}
}

// The profile menu shows each person only what they may open.
func TestProfileMenuRoleMatrix(t *testing.T) {
	f := newAppTeam(t)
	profile := func(b *browser) string {
		return between(b.do("GET", "/credentials", nil).Body.String(), `<details class="profile">`, `</details>`)
	}
	for name, b := range map[string]*browser{"team admin": f.admin, "developer": f.dev} {
		if m := profile(b); !strings.Contains(m, "Team &amp; invites") || !strings.Contains(m, `href="/team"`) {
			t.Errorf("%s: no Team & invites", name)
		}
	}
	if m := profile(f.con); strings.Contains(m, "Team &amp; invites") || strings.Contains(m, `href="/team"`) {
		t.Error("a contributor sees Team & invites")
	}
	for name, b := range map[string]*browser{"team admin": f.admin, "developer": f.dev, "contributor": f.con} {
		body := b.do("GET", "/workspaces", nil).Body.String()
		if strings.Contains(body, "Hosting") || strings.Contains(body, `href="/servers`) || strings.Contains(body, `href="/admin`) {
			t.Errorf("%s: sees Hosting or Admin", name)
		}
		if m := profile(b); !strings.Contains(m, "Workspace settings") {
			t.Errorf("%s: no Workspace settings", name)
		}
	}

	// Hosting is for site admins only; to anyone else it is not there.
	tok := f.admin.csrf("/account")
	for _, p := range []string{"/servers", "/servers/new", "/servers/" + strings.Repeat("a", 32), "/servers/" + strings.Repeat("a", 32) + "/delete"} {
		if rec := f.admin.do("GET", p, nil); rec.Code != http.StatusNotFound {
			t.Errorf("team admin GET %s: %d", p, rec.Code)
		}
	}
	if rec := f.admin.do("POST", "/servers", url.Values{"csrf": {tok}, "name": {"x"}}); rec.Code != http.StatusNotFound {
		t.Errorf("team admin POST /servers: %d", rec.Code)
	}

	f.e.addAccount("site@example.test", "a long test password", true)
	site := f.e.browser("192.0.2.119")
	site.mustSignIn("site@example.test", "a long test password")
	m := profile(site)
	if !strings.Contains(m, `href="/servers"`) || !strings.Contains(m, "Hosting") || !strings.Contains(m, `href="/admin"`) {
		t.Errorf("a site admin's menu lacks Admin: %s", m)
	}
	for _, p := range []string{"/servers", "/servers/new"} {
		if rec := site.do("GET", p, nil); rec.Code != http.StatusOK {
			t.Errorf("site admin GET %s: %d", p, rec.Code)
		}
	}
	if body := site.do("GET", "/servers", nil).Body.String(); !strings.Contains(body, `href="/installs/new"`) || !strings.Contains(body, `href="/admin/servers"`) {
		t.Error("Hosting does not offer connecting an existing server and all servers")
	}
}

// Customers are not offered servers: not on the overview, the getting
// started page or the pages that ask which workspace.
func TestCustomerPagesOfferNoServers(t *testing.T) {
	e := newOrderEnv(t)
	fresh, _ := e.signedInBrowser("fresh@example.test", "192.0.2.120")
	withStack, _ := e.signedInBrowser("stack@example.test", "192.0.2.121")
	withStack.mustAddInstall("Main", e.gw.URL(), gwKeyA)
	for name, b := range map[string]*browser{"getting started": fresh, "overview": withStack} {
		for _, p := range []string{"/workspaces", "/apps", "/connect", "/activity", "/builds", "/backups"} {
			rec := b.do("GET", p, nil)
			body := rec.Body.String()
			if rec.Code != http.StatusOK {
				t.Errorf("%s %s: %d", name, p, rec.Code)
			}
			for _, bad := range []string{"Order a server", "Order your first server", "Add an existing server", "Add an existing install", `href="/servers`} {
				if strings.Contains(body, bad) {
					t.Errorf("%s %s offers %q", name, p, bad)
				}
			}
		}
	}
}

// A marketplace item has a trail back up and one link back to the
// marketplace it came from, inside a stack and on the catalog.
func TestMarketplaceItemHasAWayBack(t *testing.T) {
	_, a, _, id := marketSetup(t)
	// On a workspace: one link back to its marketplace, no breadcrumb.
	body := a.do("GET", "/installs/"+id+"/market/uptime-kuma", nil).Body.String()
	if !strings.Contains(body, `<a class="back mkt-back" href="/installs/`+id+`/market"><span aria-hidden="true">&larr;</span> Home box marketplace</a>`) ||
		strings.Count(body, `class="back`) != 1 || strings.Contains(body, `aria-label="Breadcrumb"`) {
		t.Error("the workspace item page has not exactly one link back")
	}
	// On the public listing: one breadcrumb, no back link.
	body = a.do("GET", "/marketplace/apps/uptime-kuma", nil).Body.String()
	crumbs := between(body, `<nav class="crumbs" aria-label="Breadcrumb">`, `</nav>`)
	if !strings.Contains(crumbs, `href="/marketplace"`) || !strings.Contains(crumbs, `aria-current="page"`) ||
		strings.Count(body, `aria-label="Breadcrumb"`) != 1 || strings.Contains(body, `class="back`) {
		t.Errorf("the public item page has not exactly one breadcrumb: %q", crumbs)
	}
	// Deeper pages go back to their parent.
	body = a.do("GET", "/installs/"+id+"/apps/new?recipe=uptime-kuma", nil).Body.String()
	if !strings.Contains(body, `<a class="back" href="/installs/`+id+`/market/uptime-kuma">`) {
		t.Error("the install form does not go back to the item")
	}
	body = a.do("GET", "/credentials/new", nil).Body.String()
	if !strings.Contains(body, `<a class="back" href="/credentials">`) {
		t.Error("adding a credential does not go back to Credentials")
	}
}

// Workspace settings hold, under Advanced, the form that connects another
// workspace: for team admins only.
func TestWorkspaceSettingsAdvancedConnect(t *testing.T) {
	f := newAppTeam(t)
	body := f.admin.do("GET", "/installs/"+f.adminIn+"/edit", nil).Body.String()
	adv := between(body, `<details class="advanced"`, `</details>`)
	if !strings.Contains(adv, "Advanced") || !strings.Contains(adv, `action="/installs"`) || !strings.Contains(adv, `name="key"`) {
		t.Errorf("no Advanced connect form for a team admin: %q", adv)
	}
	if !strings.Contains(body, "<h1>Workspace settings</h1>") {
		t.Error("the settings page is not called Workspace settings")
	}
	for name, b := range map[string]*browser{"developer": f.dev, "contributor": f.con} {
		in := f.devIn
		if b == f.con {
			in = f.conIn
		}
		if body := b.do("GET", "/installs/"+in+"/edit", nil).Body.String(); strings.Contains(body, `action="/installs"`) {
			t.Errorf("a %s gets the connect form", name)
		}
	}
}

// On a workspace's pages, Overview is that workspace's own overview;
// elsewhere it is the team's. It is marked current only on the page it links to, and
// the switcher names a workspace only on a workspace's own pages.
func TestOverviewItemFollowsTheWorkspace(t *testing.T) {
	f := newAppTeam(t)
	base := "/installs/" + f.adminIn
	overview := func(body string) string {
		return between(between(body, `<nav class="nav-group" aria-label="Workspace">`, `</nav>`), `<li>`, `</li>`)
	}
	switcher := func(body string) string {
		return between(body, `<span class="switcher-name">`, `</span>`)
	}
	cases := []struct {
		path, link string
		current    bool
		name       string
	}{
		{base, base, true, "Boss box"},
		{base + "/apps", base, false, "Boss box"},
		// Off a workspace's pages, Overview is the team's, even with one
		// workspace.
		{"/workspaces", "/workspaces", true, "All workspaces"},
		{"/credentials", "/workspaces", false, "All workspaces"},
	}
	for _, c := range cases {
		body := f.admin.do("GET", c.path, nil).Body.String()
		item := overview(body)
		if !strings.Contains(item, `href="`+c.link+`"`) {
			t.Errorf("%s: Overview is %s, want a link to %s", c.path, item, c.link)
		}
		if got := strings.Contains(item, `aria-current="page"`); got != c.current {
			t.Errorf("%s: Overview current = %v, want %v", c.path, got, c.current)
		}
		if got := switcher(body); !strings.Contains(got, ">"+c.name+"<") {
			t.Errorf("%s: the switcher says %s, want %s", c.path, got, c.name)
		}
	}
	// An account with two workspaces is not inside one on the team's
	// overview: Overview links there and is current.
	second := newFakeGateway(t, gwKeyB, strings.Repeat("7", 32))
	f.admin.mustAddInstall("Second box", second.URL(), gwKeyB)
	body := f.admin.do("GET", "/workspaces", nil).Body.String()
	if item := overview(body); !strings.Contains(item, `href="/workspaces" aria-current="page"`) {
		t.Errorf("the team's overview: Overview is %s", item)
	}
	if got := switcher(body); !strings.Contains(got, ">All workspaces<") {
		t.Errorf("the team's overview: the switcher says %s", got)
	}
}

// An account in no team (here a site admin taken off their team) gets no
// workspace menu at all: no switcher, no Workspace or Team group and no
// Workspace settings, even though it once connected a workspace.
func TestNoTeamAccountHasNoWorkspaceMenu(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	siteID := e.addAccount("lone@example.test", "a long test password", true)
	site := e.browser("192.0.2.170")
	site.mustSignIn("lone@example.test", "a long test password")
	site.mustAddInstall("Lone box", g.URL(), gwKeyA)
	other, _ := joinTeam(t, site, "co-admin@example.test", "admin", "", "192.0.2.171")
	tok := other.csrf("/team")
	if rec := other.do("POST", "/team/members/"+itoa(siteID)+"/remove", url.Values{"csrf": {tok}}); rec.Code != http.StatusOK {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body.String())
	}
	site.mustSignIn("lone@example.test", "a long test password")
	for _, p := range []string{"/", "/admin", "/credentials"} {
		body := site.do("GET", p, nil).Body.String()
		if !strings.Contains(body, `<details class="profile">`) {
			t.Fatalf("%s: not the signed-in layout", p)
		}
		for _, bad := range []string{`<details class="switcher"`, `aria-label="Workspace"`, `aria-label="Team"`, "Workspace settings", "Lone box", "/installs/"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s shows %q to an account in no team", p, bad)
			}
		}
	}
}

// customerWordsBanned are infrastructure words no customer page uses: the
// customer word for a stack is workspace, and its address is never an IP.
var customerWordsBanned = regexp.MustCompile(`(?i)\b(servers?|stacks?|droplets?|clusters?|namespaces?)\b|\b(?-i:IPs?)\b`)

// customerWordsExempt are the only phrases on those pages that may use one
// of the banned words, each with its reason.
var customerWordsExempt = []string{
	// Recipe catalog data: the platform recipes' own descriptions.
	"Deploys your applications to the cluster from Git",
	"container images built in the cluster",
	"A private container registry inside the cluster",
	// The public marketplace's note about self-hosting Hatchyard, which is
	// about the reader's own machine, not a workspace.
	"Templates, apps and tools for your own server",
	"Use with your own server",
	"Everything here also runs on a server you install Hatchyard on yourself.",
	// The backup command's flag, which a person types as it is.
	"--from-stack",
	// Who can reach it: an example of the reader's own network, from the
	// range kept for documentation, never a server's address.
	"Network address or range (for example 203.0.113.0/24)",
}

// tagAttrText are the attributes whose values a person reads or hears.
var tagAttrText = regexp.MustCompile(`\s(?:aria-label|title|placeholder|alt)="([^"]*)"`)

// visibleText is what a person reads on a page: its text and the
// attributes above, without the markup, comments or a site admin's
// Technical details.
func visibleText(body string) string {
	body = regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(body, " ")
	body = techDetails.ReplaceAllString(body, " ")
	body = regexp.MustCompile(`(?s)<[^>]*>`).ReplaceAllStringFunc(body, func(tag string) string {
		var out []string
		for _, m := range tagAttrText.FindAllStringSubmatch(tag, -1) {
			out = append(out, m[1])
		}
		return " " + strings.Join(out, " ") + " "
	})
	return html.UnescapeString(body)
}

// The main customer pages, as a developer sees them, say workspace and
// Hatchyard, never server, stack, droplet, cluster, namespace or IP.
func TestCustomerPagesUseCustomerWords(t *testing.T) {
	e := newInstallEnv(t)
	g := stackFixture(t, gwKeyA, gwInstallID, "alpha", e.clock.Now())
	// Backups set up, so the page shows the backup command and its flag.
	g.backups = gateway.BackupStatus{Configured: true, Target: "bucket b at storage.example.com", KeyFingerprint: "ab12-cd34-ef56", StackID: "ws-one"}
	e.addAccount("lead@example.test", "a long test password", false)
	admin := e.browser("192.0.2.180")
	admin.mustSignIn("lead@example.test", "a long test password")
	dev, devID := joinTeam(t, admin, "dev@example.test", "developer", "", "192.0.2.181")
	id := strings.Repeat("7", 32)
	domainInstallAt(t, e, devID, id, "yard.example.com", g, gwKeyA)
	e.clock.Advance(time.Second)

	stack := "/installs/" + id
	app := stack + "/apps/" + strings.Repeat("1", 32)
	pages := []string{
		"/workspaces", "/apps", "/connect", "/activity", "/builds", "/backups", "/credentials", "/account",
		"/search?q=alpha", "/marketplace",
		stack, stack + "/apps", app, app + "/domains", stack + "/apps?view=fit", stack + "/market", stack + "/keys",
		stack + "/calls", stack + "/scans", stack + "/backups", stack + "/apps/new?recipe=uptime-kuma",
	}
	for _, p := range pages {
		rec := dev.do("GET", p, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status %d", p, rec.Code)
			continue
		}
		text := visibleText(rec.Body.String())
		for _, ok := range customerWordsExempt {
			text = strings.ReplaceAll(text, ok, "")
		}
		for _, m := range customerWordsBanned.FindAllStringIndex(text, -1) {
			from, to := max(0, m[0]-60), min(len(text), m[1]+60)
			t.Errorf("%s says %q: …%s…", p, text[m[0]:m[1]], strings.Join(strings.Fields(text[from:to]), " "))
		}
	}
	// The team is on the standard plan: the pages that would show an
	// app's size show none (sizes_test.go).
	for _, p := range []string{app, stack + "/apps", stack + "/apps?view=fit", stack + "/apps/new?recipe=uptime-kuma", "/marketplace/apps/uptime-kuma"} {
		for _, prob := range standardPageProblems(dev.do("GET", p, nil).Body.String()) {
			if strings.HasPrefix(prob, "shows a size") {
				t.Errorf("%s %s", p, prob)
			}
		}
	}
}

// Every page that says there is no workspace yet knows a team admin: it
// never asks them to ask a team admin. A developer is asked to.
func TestNoWorkspaceKnowsTheTeamAdmin(t *testing.T) {
	e := newInstallEnv(t)
	e.addAccount("lead@example.test", "a long test password", false)
	admin := e.browser("192.0.2.190")
	admin.mustSignIn("lead@example.test", "a long test password")
	dev, _ := joinTeam(t, admin, "dev@example.test", "developer", "", "192.0.2.191")
	const ask, connect = "Ask a team admin to set one up for you.", "If your team already runs one, connect it."
	for _, p := range []string{"/", "/apps", "/connect", "/marketplace/apps/postgres/import"} {
		body := admin.do("GET", p, nil).Body.String()
		if strings.Contains(body, ask) || !strings.Contains(body, connect) {
			t.Errorf("a team admin's %s asks them to ask a team admin", p)
		}
	}
	for _, p := range []string{"/apps", "/marketplace/apps/postgres/import"} {
		body := dev.do("GET", p, nil).Body.String()
		if !strings.Contains(body, ask) || strings.Contains(body, connect) {
			t.Errorf("a developer's %s does not ask them to ask a team admin", p)
		}
	}
}
