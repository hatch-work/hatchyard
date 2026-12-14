package console

import (
	"html"
	"strings"
	"testing"
	"time"
)

// How it fits together shows every repository the platform made: those of
// the templates' organisation and those an AI made under the Git hosting's
// own account, once the workspace's read has them. A member's own
// repository, which the platform account can also see, never shows.
func TestFitShowsEveryRepository(t *testing.T) {
	e := newInstallEnv(t)
	now := e.clock.Now()
	g := stackFixture(t, gwKeyA, gwInstallID, "alpha", now)
	tools := stackTools("alpha", now)
	var searchArgs map[string]any
	tools["gitea.repo_search"] = func(args map[string]any) any {
		searchArgs = args
		return map[string]any{"ok": true, "data": []map[string]any{
			{"name": "alpha-web", "full_name": "yard/alpha-web", "updated_at": now.Add(-30 * time.Minute), "owner": map[string]any{"login": "yard"}},
			{"name": "notes", "full_name": "hatchyard-admin/notes", "updated_at": now.Add(-time.Hour), "owner": map[string]any{"login": "hatchyard-admin"}},
			// A member's own private repository: never shown to the team.
			{"name": "salary-notes", "full_name": "dana/salary-notes", "private": true, "updated_at": now.Add(-time.Minute), "owner": map[string]any{"login": "dana"}},
		}}
	}
	g.mcp = fakeToolsMCP(tools)
	e.addAccount("lead@example.test", "the lead's long password", false)
	a := e.browser("192.0.2.80")
	a.mustSignIn("lead@example.test", "the lead's long password")
	id := a.mustAddInstall("Alpha", g.URL(), gwKeyA)

	// The team's read lists both, each once.
	team := a.do("GET", "/workspaces", nil).Body.String()
	if !strings.Contains(team, "hatchyard-admin/notes") {
		t.Error("the team's read leaves out a repository outside the templates' organisation")
	}
	c, err := e.store.OverviewCache(id)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range decodeSnap(c.Body).Repos {
		names = append(names, r.Name)
	}
	if strings.Join(names, ",") != "yard/alpha-web,hatchyard-admin/notes,yard/alpha-api" {
		t.Errorf("repositories %v", names)
	}
	// The newest first, a known number at most.
	if searchArgs["sort"] != "updated" || searchArgs["order"] != "desc" || searchArgs["limit"] != float64(overviewRepos) {
		t.Errorf("the search asked %v", searchArgs)
	}
	for _, page := range []string{"/workspaces", "/installs/" + id, "/installs/" + id + "/apps", "/search?q=salary"} {
		if body := a.do("GET", page, nil).Body.String(); strings.Contains(body, "salary-notes") || strings.Contains(body, "dana/") {
			t.Errorf("%s shows a member's own repository", page)
		}
	}

	// The workspace's picture has every one as an entry.
	ws := html.UnescapeString(a.do("GET", "/installs/"+id, nil).Body.String())
	fit := between(ws, `id="h-fit"`, "</section>")
	for _, want := range []string{"yard/alpha-web", "yard/alpha-api", "hatchyard-admin/notes", "Repository"} {
		if !strings.Contains(fit, want) {
			t.Errorf("How it fits together lacks %q", want)
		}
	}
}
