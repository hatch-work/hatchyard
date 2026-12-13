package templates_test

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

func TestCheckSourceRepo(t *testing.T) {
	for _, ok := range []string{
		"https://github.com/example/site",
		"https://github.com/example/site.git",
		"https://git.example.com/team/sub/site",
		"https://github.com/example/my_site-2/",
	} {
		if err := templates.CheckSourceRepo(ok); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for bad, want := range map[string]string{
		"":                                               "empty",
		"http://github.com/example/site":                 "https",
		"git@github.com:example/site.git":                "user name, password or token",
		"ssh://git@github.com/example/site":              "user name, password or token",
		"https://user:pw@github.com/example/site":        "user name, password or token",
		"https://ghp_token@github.com/example/sit":       "user name, password or token",
		"file:///etc/passwd":                             "https",
		"https://127.0.0.1/example/site":                 "not an IP address",
		"https://[::1]/example/site":                     "not an IP address",
		"https://localhost/example/site":                 "public host name",
		"https://gitea.internal/example/site":            "public host",
		"https://github.com:8443/example/site":           "port",
		"https://github.com/example/site?x=1":            "query",
		"https://github.com/example/site#main":           "fragment",
		"https://github.com/example":                     "address of a repository",
		"https://github.com/":                            "address of a repository",
		"https://github.com/example/../site":             "address of a repository",
		"https://github.com/example/s%2e%2e":             "characters",
		"https://github.com/example/site name":           "characters",
		"https://github.com/" + strings.Repeat("a", 600): "longer than",
	} {
		err := templates.CheckSourceRepo(bad)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", bad, err, want)
		}
		if err != nil && bad != "" && strings.Contains(err.Error(), bad) && !strings.HasPrefix("https://github.com/example/site", bad) {
			t.Errorf("%q: the error quotes the address: %v", bad, err)
		}
	}
}

func TestCheckSourceRef(t *testing.T) {
	for _, ok := range []string{"main", "master", "gh-pages", "release/1.2", "v2_site"} {
		if err := templates.CheckSourceRef(ok); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-main", "a..b", "a//b", "main/", "main.", "x.lock", "a/.b", "main branch", "main;rm", "$(x)", "refs/heads/main~1", "a\nb", strings.Repeat("a", 101)} {
		if err := templates.CheckSourceRef(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// The website template takes the team's own repository; the plan copies
// it instead of pushing the starter, with the same deploy files.
func TestPlanOwnRepo(t *testing.T) {
	ts, err := templates.LoadShipped(templatesfs.FS, catalog(t), recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	var site *templates.Template
	for _, tp := range ts {
		if tp.Name == "website" {
			site = tp
		}
	}
	if site == nil || !site.TakesOwnRepo() {
		t.Fatalf("website takes no own repository: %+v", site)
	}
	in := templates.PlanInput{Name: "acme", Domain: "d.example", Installed: templates.Platform, Available: templates.Platform, Catalog: catalog(t)}
	plain, err := site.Plan(in)
	if err != nil {
		t.Fatal(err)
	}
	in.SourceRepo, in.SourceRef = "https://github.com/example/site", "gh-pages"
	own, err := site.Plan(in)
	if err != nil {
		t.Fatal(err)
	}
	repoOf := func(p *templates.Plan) *templates.RepoStep {
		for _, st := range p.Steps {
			if st.Kind == templates.StepRepo {
				return st.Repo
			}
		}
		t.Fatal("no repository step")
		return nil
	}
	pr, or := repoOf(plain), repoOf(own)
	if pr.Import != "" || or.Import != "https://github.com/example/site" || or.ImportRef != "gh-pages" || or.Name != pr.Name || len(or.Files) != len(pr.Files) {
		t.Fatalf("repository steps: plain %+v, own %+v", pr, or)
	}
	if _, err := templates.StarterFiles(templatesfs.FS, "website", or); err == nil {
		t.Fatal("an import got starter files")
	}

	for _, bad := range []templates.PlanInput{
		{SourceRef: "main"},
		{SourceRepo: "http://github.com/example/site"},
		{SourceRepo: "https://github.com/example/site", SourceRef: "a..b"},
	} {
		bad.Name, bad.Domain, bad.Installed, bad.Available, bad.Catalog = "acme", "d.example", templates.Platform, templates.Platform, catalog(t)
		if _, err := site.Plan(bad); err == nil {
			t.Errorf("planned %+v", bad)
		}
	}
}

func TestParseOwnRepoNeedsStarter(t *testing.T) {
	src := `template: 1
name: own
title: Own
summary: A site.
source: { git: "https://github.com/example/site", ref: "` + strings.Repeat("a", 40) + `", own_repo: true }
components:
  - name: web
    build: { from: source }
    expose: { port: 8080 }
`
	_, err := templates.Parse("own/template.yaml", []byte(src), recipes.BuiltinTypes)
	if err == nil || !strings.Contains(err.Error(), "own_repo needs starter") {
		t.Fatalf("parse: %v", err)
	}
}

func TestImportFiles(t *testing.T) {
	fsys := fstest.MapFS{
		"site/starter/Dockerfile":    {Data: []byte("FROM x")},
		"site/starter/.dockerignore": {Data: []byte("deploy/")},
		"site/starter/index.html":    {Data: []byte("<h1>starter</h1>")},
	}
	rs := &templates.RepoStep{Starter: "starter", Import: "https://github.com/example/site",
		Files: map[string]string{"deploy/rollout.yaml": "r", ".hatchyard/pipeline.yaml": "p"}}
	names := func(fs []templates.StarterFile) string {
		var out []string
		for _, f := range fs {
			out = append(out, f.Path)
		}
		return strings.Join(out, ",")
	}
	repoHas := func(paths ...string) func(string) (bool, error) {
		return func(p string) (bool, error) {
			for _, x := range paths {
				if x == p {
					return true, nil
				}
			}
			return false, nil
		}
	}

	// No Dockerfile: the build files and the wiring, never the page.
	got, err := templates.ImportFiles(fsys, "site", rs, repoHas("index.html"))
	if err != nil || names(got) != ".dockerignore,.hatchyard/pipeline.yaml,Dockerfile,deploy/rollout.yaml" {
		t.Fatalf("no Dockerfile: %s %v", names(got), err)
	}
	// Its own .dockerignore and deploy file are kept.
	got, _ = templates.ImportFiles(fsys, "site", rs, repoHas(".dockerignore", "deploy/rollout.yaml"))
	if names(got) != ".hatchyard/pipeline.yaml,Dockerfile" {
		t.Fatalf("own .dockerignore: %s", names(got))
	}
	// Its own Dockerfile: no build files.
	got, _ = templates.ImportFiles(fsys, "site", rs, repoHas("Dockerfile"))
	if names(got) != ".hatchyard/pipeline.yaml,deploy/rollout.yaml" {
		t.Fatalf("own Dockerfile: %s", names(got))
	}
	// Everything there: nothing to add.
	got, _ = templates.ImportFiles(fsys, "site", rs, repoHas("Dockerfile", ".hatchyard/pipeline.yaml", "deploy/rollout.yaml"))
	if len(got) != 0 {
		t.Fatalf("all there: %s", names(got))
	}
	// A failed read stops it.
	if _, err := templates.ImportFiles(fsys, "site", rs, func(string) (bool, error) { return false, errors.New("down") }); err == nil {
		t.Fatal("a failed read was ignored")
	}
}
