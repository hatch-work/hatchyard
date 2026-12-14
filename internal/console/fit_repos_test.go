package console

import (
	"html"
	"strings"
	"testing"
	"time"
)

// How it fits together shows every repository the team has: those of the
// templates' organisation and those an AI made outside it (under the Git
// hosting's own account), once the workspace's read has them.
func TestFitShowsEveryRepository(t *testing.T) {
	e := newInstallEnv(t)
	now := e.clock.Now()
	g := stackFixture(t, gwKeyA, gwInstallID, "alpha", now)
	tools := stackTools("alpha", now)
	tools["gitea.repo_search"] = func(map[string]any) any {
		return map[string]any{"ok": true, "data": []map[string]any{
			{"name": "alpha-web", "full_name": "yard/alpha-web", "updated_at": now.Add(-30 * time.Minute), "owner": map[string]any{"login": "yard"}},
			{"name": "notes", "full_name": "hatchyard-admin/notes", "updated_at": now.Add(-time.Hour), "owner": map[string]any{"login": "hatchyard-admin"}},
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

	// The workspace's picture has every one as an entry.
	ws := html.UnescapeString(a.do("GET", "/installs/"+id, nil).Body.String())
	fit := between(ws, `id="h-fit"`, "</section>")
	for _, want := range []string{"yard/alpha-web", "yard/alpha-api", "hatchyard-admin/notes", "Repository"} {
		if !strings.Contains(fit, want) {
			t.Errorf("How it fits together lacks %q", want)
		}
	}
}
