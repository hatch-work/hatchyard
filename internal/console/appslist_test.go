package console

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// listApps gives the fake gateway the four apps of the Apps list: crm
// running (used 3 minutes ago), blog waiting on its setup, stats setting
// up, lists running (used 40 minutes ago).
func listApps(f *appTeam) {
	now := f.e.clock.Now()
	f.g.mu.Lock()
	defer f.g.mu.Unlock()
	f.g.apps = []gateway.App{
		{ID: hex32("1"), Name: "crm", Recipe: "twenty", State: "running", Hosts: []string{"crm.example.com"}, LastRequest: now.Add(-3 * time.Minute)},
		{ID: hex32("2"), Name: "blog", Recipe: "ghost", State: "needs-setup", Message: "Create the blog's owner account."},
		{ID: hex32("3"), Name: "stats", Recipe: "umami", State: "installing"},
		{ID: hex32("4"), Name: "lists", Recipe: "listmonk", State: "running", Hosts: []string{"lists.example.com"}, LastRequest: now.Add(-40 * time.Minute)},
	}
}

func TestAppsListFiltersAndSorts(t *testing.T) {
	f := newAppTeam(t)
	listApps(f)
	base := "/installs/" + f.devIn + "/apps"
	body := f.dev.do("GET", base, nil).Body.String()
	assertCustomerPage(t, "apps", body, "Apps", "Every app in", "Open one to use it.", "refreshes every 5s",
		"List", "How it fits together", "Add apps", "Search by name, type or address",
		"All", "Needs your input", "Setting up", "Running", "Needs input first", "Last used", "Name",
		"Showing 4 of 4 apps", "Works with", "Add an app", "Adds to")
	assertOrder(t, body, `data-key="`+hex32("2"), `data-key="`+hex32("3"), `data-key="`+hex32("1"), `data-key="`+hex32("4"))
	if strings.Contains(body, "Last build") {
		t.Error("Last build on a workspace that does not build code")
	}
	body = f.dev.do("GET", base+"?state=running&sort=name", nil).Body.String()
	assertCustomerPage(t, "apps", body, "Showing 2 of 4 apps")
	assertOrder(t, body, ">crm<", ">lists<")
	if strings.Contains(body, `data-key="`+hex32("2")) {
		t.Error("a needs-input app in the Running filter")
	}
	body = f.dev.do("GET", base+"?q=CR", nil).Body.String()
	// The markup is not visible text, so the match is checked in the raw page.
	assertCustomerPage(t, "apps", body, "Showing 1 of 4 apps")
	if !strings.Contains(body, "<mark>cr</mark>m") {
		t.Error("the match is not marked")
	}
	// Last used puts the most recently used first; unknown params fall back.
	body = f.dev.do("GET", base+"?sort=used&state=bogus&view=nope", nil).Body.String()
	assertCustomerPage(t, "apps", body, "Showing 4 of 4 apps")
	assertOrder(t, body, `data-key="`+hex32("1"), `data-key="`+hex32("4"))
}

func TestAppsSearchIsLiteralAndEscaped(t *testing.T) {
	f := newAppTeam(t)
	listApps(f)
	for _, q := range []string{`<b>x</b>`, `.*`, `"quoted"`} {
		body := f.dev.do("GET", "/installs/"+f.devIn+"/apps?q="+url.QueryEscape(q), nil).Body.String()
		if strings.Contains(body, "<b>x</b>") {
			t.Errorf("%s: unescaped", q)
		}
		if !strings.Contains(visibleText(body), `No apps match "`+q+`".`) {
			t.Errorf("%s: no empty line", q)
		}
		if !strings.Contains(body, "Clear the search") {
			t.Errorf("%s: no way back", q)
		}
	}
}

func TestParseAppsQuery(t *testing.T) {
	long := strings.Repeat("é", 150)
	q := parseAppsQuery(url.Values{"q": {"  hi  " + long}, "state": {"running"}, "sort": {"name"}})
	if q.State != "running" || q.Sort != "name" || len([]rune(q.Q)) != 100 || !strings.HasPrefix(q.Q, "hi") {
		t.Errorf("got %+v", q)
	}
	q = parseAppsQuery(url.Values{"state": {"failed"}, "sort": {"id; drop"}})
	if q.State != "" || q.Sort != "input" {
		t.Errorf("unknown values kept: %+v", q)
	}
}

func TestMarkMatch(t *testing.T) {
	for _, c := range []struct{ s, q, want string }{
		{"crm", "CR", "<mark>cr</mark>m"},
		{"a<b>c", "<b>", "a<mark>&lt;b&gt;</mark>c"},
		{"a.b", ".*", "a.b"},
		{"x", "", "x"},
		{"aXa", "x", "a<mark>X</mark>a"},
	} {
		if got := string(markMatch(c.s, c.q)); got != c.want {
			t.Errorf("markMatch(%q,%q) = %q, want %q", c.s, c.q, got, c.want)
		}
	}
}

// On a workspace that builds code the list has Last build for the apps built
// from Git, in the customer's words.
func TestAppsListLastBuildOnCodeWorkspace(t *testing.T) {
	f := newAppTeam(t)
	listApps(f)
	now := f.e.clock.Now()
	f.e.srv.recipes["site"] = &recipes.Recipe{Name: "site", Category: "website", Source: recipes.Source{Build: &recipes.Build{Git: "https://git.example.com/acme/site"}}}
	f.e.srv.recipes["wiki"] = &recipes.Recipe{Name: "wiki", Category: "website", Source: recipes.Source{Build: &recipes.Build{Git: "https://git.example.com/acme/wiki"}}}
	f.g.mu.Lock()
	f.g.apps = append(f.g.apps, gateway.App{ID: hex32("5"), Name: "site", Recipe: "site", State: "running", Hosts: []string{"site.example.com"}},
		gateway.App{ID: hex32("6"), Name: "wiki", Recipe: "wiki", State: "running", Hosts: []string{"wiki.example.com"}})
	f.g.mu.Unlock()
	snap := `{"bundles":["gitea"],"builds":[{"repo":"acme/site","state":"failed","at":"` + now.Add(-3*time.Hour).UTC().Format(time.RFC3339) + `"},{"repo":"acme/site","state":"blocked","at":"` + now.Add(-2*time.Hour).UTC().Format(time.RFC3339) + `"}]}`
	if err := f.e.srv.store.PutOverviewRead(f.devIn, snap, now); err != nil {
		t.Fatal(err)
	}
	body := f.dev.do("GET", "/installs/"+f.devIn+"/apps", nil).Body.String()
	assertCustomerPage(t, "apps", body, "Last build", "Stopped by a check · 2 hours ago", "No build yet", "Not built from code")
	snap = `{"bundles":["gitea"],"builds":[{"repo":"acme/site","state":"blocked","at":"` + now.Add(-3*time.Hour).UTC().Format(time.RFC3339) + `"},{"repo":"acme/site","state":"passed","at":"` + now.Add(-20*time.Minute).UTC().Format(time.RFC3339) + `"}]}`
	if err := f.e.srv.store.PutOverviewRead(f.devIn, snap, now); err != nil {
		t.Fatal(err)
	}
	body = f.dev.do("GET", "/installs/"+f.devIn+"/apps", nil).Body.String()
	assertCustomerPage(t, "apps", body, "Passed · 20 minutes ago")
}

// Tabs keep the search and the sort; the search box keeps the state; the empty
// lines say what is empty and the way back keeps the state and the sort.
func TestAppsListLinksKeepTheQuery(t *testing.T) {
	f := newAppTeam(t)
	listApps(f)
	base := "/installs/" + f.devIn + "/apps"
	body := f.dev.do("GET", base+"?q=m&sort=name&state=running", nil).Body.String()
	for _, want := range []string{`href="` + base + `?q=m&amp;sort=name"`, `href="` + base + `?q=m&amp;sort=name&amp;state=needs-input"`,
		`name="state" value="running"`, `<option value="name" selected>`, `data-live id="apps-rows"`, `data-autosubmit`} {
		if !strings.Contains(body, want) {
			t.Errorf("lacks %s", want)
		}
	}
	body = f.dev.do("GET", base+"?q=zzz&sort=used&state=running", nil).Body.String()
	assertCustomerPage(t, "apps", body, `No apps match "zzz".`, "Showing 0 of 4 apps")
	if !strings.Contains(body, `href="`+base+`?sort=used&amp;state=running"`) {
		t.Error("Clear the search drops the state or the sort")
	}
	f.g.mu.Lock()
	f.g.apps = f.g.apps[:1]
	f.g.mu.Unlock()
	body = f.dev.do("GET", base+"?state=needs-input", nil).Body.String()
	assertCustomerPage(t, "apps", body, "No apps need your input right now.")
	f.g.mu.Lock()
	f.g.apps = nil
	f.g.mu.Unlock()
	assertCustomerPage(t, "apps", f.dev.do("GET", base, nil).Body.String(), "No apps are installed on this workspace yet", "Browse the marketplace")
}

func TestAppsListScriptAndStyle(t *testing.T) {
	js, _ := scriptFS.ReadFile("static/console.js")
	for _, want := range []string{"data-autosubmit", "300"} {
		if !strings.Contains(string(js), want) {
			t.Errorf("console.js lacks %q", want)
		}
	}
	if strings.Contains(string(js), "innerHTML") {
		t.Error("console.js writes HTML")
	}
}

// A cold load carries the version of the apps it drew, from its own single
// read of them.
func TestAppsListVersionIsFromItsOwnRead(t *testing.T) {
	f := newAppTeam(t)
	listApps(f)
	f.g.mu.Lock()
	f.g.paths = nil
	f.g.mu.Unlock()
	body := f.dev.do("GET", "/installs/"+f.devIn+"/apps", nil).Body.String()
	want := freshHash(f.g.apps, f.g.calls)
	if !strings.Contains(body, `data-v="`+want+`"`) {
		t.Errorf("the page's version is not the hash of the apps it drew (want %s)", want)
	}
	f.g.mu.Lock()
	n := 0
	for _, p := range f.g.paths {
		if p == "/api/apps" {
			n++
		}
	}
	f.g.mu.Unlock()
	if n != 1 {
		t.Errorf("%d reads of the apps for one cold load, want 1 (paths %v)", n, f.g.paths)
	}
}

// Search finds a row exactly when something in it is marked.
func TestMatchSpansAgreeWithMark(t *testing.T) {
	for _, c := range []struct{ s, q string }{{"Straße", "ss"}, {"İstanbul", "i"}, {"crm", "CR"}, {"a.b", "."}} {
		marked := strings.Contains(string(markMatch(c.s, c.q)), "<mark>")
		found := listRow{appTile: appTile{Name: c.s}}.matches(c.q)
		if marked != found {
			t.Errorf("%q in %q: marked %v, found %v", c.q, c.s, marked, found)
		}
	}
}
