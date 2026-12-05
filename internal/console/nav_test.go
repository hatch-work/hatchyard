package console

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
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
// order, as "text href".
func hrefsIn(part string) []string {
	var out []string
	for _, m := range regexp.MustCompile(`<a [^>]*href="([^"]*)"[^>]*>(?:<svg.*?</svg>)?([^<]*)</a>`).FindAllStringSubmatch(part, -1) {
		out = append(out, m[2]+" "+m[1])
	}
	return out
}

// The stack pages have no tab row: the sidebar is the only menu, and every
// old tab address still answers.
func TestStackPagesHaveNoTabs(t *testing.T) {
	f := newAppTeam(t)
	base := "/installs/" + f.adminIn
	for _, p := range []string{base, base + "/apps", base + "/map", base + "/market", base + "/market/uptime-kuma",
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
// a stack page each item links into that stack. Ask is not in it.
func TestSidebarHasTheTwoGroups(t *testing.T) {
	f := newAppTeam(t)
	base := "/installs/" + f.adminIn
	body := f.admin.do("GET", base+"/apps", nil).Body.String()
	side := between(body, `<aside class="sidebar"`, `</aside>`)
	ws := between(side, `<nav class="nav-group" aria-label="Workspace">`, `</nav>`)
	want := []string{"Overview " + base, "Apps " + base + "/apps", "Marketplace " + base + "/market", "Map " + base + "/map",
		"Code &amp; builds " + base + "/scans", "Backups " + base + "/backups", "Activity " + base + "/calls"}
	if got := hrefsIn(ws); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("Workspace group:\n got %q\nwant %q", got, want)
	}
	team := between(side, `<nav class="nav-group" aria-label="Team">`, `</nav>`)
	want = []string{"Credentials /credentials", "Connect your AI " + base + "/keys"}
	if got := hrefsIn(team); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("Team group:\n got %q\nwant %q", got, want)
	}
	if !strings.Contains(ws, `href="`+base+`/apps" aria-current="page"`) {
		t.Error("Apps is not marked as the current page")
	}
	if strings.Contains(body, `href="/ask"`) {
		t.Error("the menu links to Ask")
	}
	// The workspace switcher lists the stacks this person can open.
	sw := between(side, `<details class="switcher"`, `</details>`)
	if !strings.Contains(sw, "Boss box") || !strings.Contains(sw, `href="`+base+`/apps"`) {
		t.Errorf("the switcher does not offer the stack: %s", sw)
	}
	if strings.Contains(sw, f.devIn) || strings.Contains(sw, "Dev box") {
		t.Error("the switcher offers another member's stack")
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
	for _, p := range []string{"/", "/credentials", "/installs/" + f.adminIn + "/apps", "/account"} {
		body := f.admin.do("GET", p, nil).Body.String()
		bar := between(body, `<header class="topbar"`, `</header>`)
		if !strings.Contains(bar, `<form class="search" method="get" action="/search" role="search">`) || !strings.Contains(bar, `name="q"`) {
			t.Errorf("%s: no search form in the top bar", p)
		}
		if !strings.Contains(bar, `<details class="profile">`) || !strings.Contains(bar, `action="/signout"`) || !strings.Contains(bar, `href="/account"`) {
			t.Errorf("%s: no profile menu in the top bar", p)
		}
		if !strings.Contains(bar, `href="/#attention"`) {
			t.Errorf("%s: no bell", p)
		}
		low := strings.ToLower(body)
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
		body := b.do("GET", "/", nil).Body.String()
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
		for _, p := range []string{"/", "/apps", "/map", "/connect", "/activity", "/builds", "/backups"} {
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

// A marketplace item has a trail back up and a Back link, inside a stack
// and on the catalog.
func TestMarketplaceItemHasAWayBack(t *testing.T) {
	_, a, _, id := marketSetup(t)
	for _, tc := range []struct{ path, back string }{
		{"/installs/" + id + "/market/uptime-kuma", "/installs/" + id + "/market"},
		{"/marketplace/apps/uptime-kuma", "/marketplace"},
	} {
		body := a.do("GET", tc.path, nil).Body.String()
		crumbs := between(body, `<nav class="crumbs" aria-label="Breadcrumb">`, `</nav>`)
		if crumbs == "" || !strings.Contains(crumbs, `href="`+tc.back+`"`) || !strings.Contains(crumbs, `aria-current="page"`) {
			t.Errorf("%s: no breadcrumb trail: %q", tc.path, crumbs)
		}
		if !strings.Contains(body, `<a class="back" href="`+tc.back+`">`) || !strings.Contains(body, "Back to Marketplace</a>") {
			t.Errorf("%s: no Back to Marketplace link", tc.path)
		}
		if strings.Count(body, `aria-label="Breadcrumb"`) != 1 {
			t.Errorf("%s: more than one breadcrumb trail", tc.path)
		}
	}
	// Deeper pages go back to their parent.
	body := a.do("GET", "/installs/"+id+"/apps/new?recipe=uptime-kuma", nil).Body.String()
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

// Inside a workspace, Overview is that workspace's own overview; elsewhere
// it is the team's. It is marked current only on the page it links to, and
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
		// With one workspace, every page is inside it, so Overview goes
		// there; the team's overview is not that page.
		{"/", base, false, "All workspaces"},
		{"/credentials", base, false, "All workspaces"},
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
	body := f.admin.do("GET", "/", nil).Body.String()
	if item := overview(body); !strings.Contains(item, `href="/" aria-current="page"`) {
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
