package console

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

func TestBuildsCodeFrom(t *testing.T) {
	recs := map[string]*recipes.Recipe{"twenty": {Name: "twenty"}, "site": {Name: "site", Source: recipes.Source{Build: &recipes.Build{Git: "https://git.example.com/hatch/site"}}}}
	cases := []struct {
		name string
		sn   *stackSnap
		apps []stackApp
		tis  []templateInstall
		want bool
	}{
		{"apps only", &stackSnap{Bundles: []string{"apps"}}, []stackApp{{Recipe: "twenty"}}, nil, false},
		{"gitea", &stackSnap{Bundles: []string{"gitea"}}, nil, nil, true},
		{"built app", nil, []stackApp{{Recipe: "site"}}, nil, true},
		{"website setup", nil, nil, []templateInstall{{Template: "website", State: "done"}}, true},
		{"removed setup", nil, nil, []templateInstall{{Template: "website", State: "removed"}}, false},
		// Its building blocks were not read this time, but it has repositories.
		{"repositories", &stackSnap{Repos: []snapRepo{{Name: "yard/site"}}}, nil, nil, true},
	}
	for _, c := range cases {
		if got := buildsCodeFrom(c.sn, c.apps, c.tis, recs, func(n string) bool { return n == "website" }); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

func TestSidebarV4(t *testing.T) {
	f := newAppTeam(t) // no gitea: does not build code
	body := f.dev.do("GET", "/installs/"+f.devIn+"/apps", nil).Body.String()
	side := between(body, `<aside class="sidebar"`, `</aside>`)
	ws := between(side, `aria-label="Workspace"`, `</nav>`)
	assertOrder(t, ws, "Overview", "Apps", "Add apps", "Activity", "Backups")
	for _, gone := range []string{">Map<", "Marketplace", "Code &amp; builds"} {
		if strings.Contains(side, gone) {
			t.Errorf("sidebar has %q", gone)
		}
	}
	if !strings.Contains(ws, `href="/installs/`+f.devIn+`/market"`) {
		t.Error("Add apps does not open this workspace's marketplace")
	}
	assertOrder(t, between(side, `aria-label="Team"`, `</nav>`), "Connect your AI", "Credentials")
	head := between(body, `<header class="topbar"`, `</header>`)
	for _, want := range []string{"Hatchyard", `class="switcher"`, "Search your apps and the marketplace", `class="bell"`, `href="/installs/` + f.devIn + `#input"`} {
		if !strings.Contains(head, want) {
			t.Errorf("header lacks %q", want)
		}
	}
	// A workspace that builds code shows Code & builds after Add apps.
	if err := f.e.srv.store.PutOverviewRead(f.devIn, `{"bundles":["gitea"]}`, f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	body = f.dev.do("GET", "/installs/"+f.devIn+"/apps", nil).Body.String()
	assertOrder(t, between(body, `aria-label="Workspace"`, `</nav>`), "Add apps", "Code &amp; builds", "Activity")
	assertCustomerPage(t, "apps", body, "Add apps", "Connect your AI", "Credentials")
}

func TestBuildsHubListsOnlyCodeWorkspaces(t *testing.T) {
	f := newAppTeam(t)
	g2 := newFakeGateway(t, gwKeyB, strings.Repeat("e", 32))
	second := f.admin.mustAddInstall("Plain box", g2.URL(), gwKeyB)
	if err := f.e.srv.store.PutOverviewRead(f.adminIn, `{"bundles":["jenkins"]}`, f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	body := between(f.admin.do("GET", "/builds", nil).Body.String(), `<main`, `</main>`)
	if !strings.Contains(body, "Boss box") || strings.Contains(body, "Plain box") || strings.Contains(body, second) {
		t.Errorf("builds hub should list only the workspace that builds code:\n%s", between(body, "<main", "</main>"))
	}
	rec := f.admin.do("GET", "/map", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/apps" {
		t.Errorf("/map: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}
