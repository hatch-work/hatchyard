package templates_test

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

func TestServerShape(t *testing.T) {
	express := `{"scripts":{"start":"node server.js"},"dependencies":{"express":"^4"}}`
	cases := []struct {
		name  string
		files map[string]string
		found string // "" for a website
	}{
		{"plain site", map[string]string{"index.html": "x", "style.css": "x"}, ""},
		{"vite project", map[string]string{"index.html": "x", "package.json": `{"scripts":{"build":"vite build"}}`}, ""},
		{"built site uploaded", map[string]string{"dist/index.html": "x", "server.js": "x", "package.json": express}, ""},
		{"own Dockerfile", map[string]string{"dockerfile": "FROM x", "go.mod": "module x"}, ""},
		{"npm project with build and no index", map[string]string{"package.json": `{"scripts":{"start":"next start","build":"next build"}}`}, ""},
		{"node api", map[string]string{"server.js": "x", "package.json": express}, "package.json with a start script and no build script"},
		{"express without start", map[string]string{"app.js": "x", "package.json": `{"dependencies":{"fastify":"^4"}}`}, "app.js, and its package.json needs fastify"},
		{"hapi scoped", map[string]string{"main.js": "x", "package.json": `{"dependencies":{"@hapi/hapi":"^21"}}`}, "main.js, and its package.json needs @hapi/hapi"},
		{"browser main.js", map[string]string{"main.js": "x", "package.json": `{"dependencies":{"lodash":"^4"}}`}, ""},
		{"server.js without package.json", map[string]string{"server.js": "x"}, ""},
		{"python", map[string]string{"app.py": "x"}, "app.py"},
		{"python requirements", map[string]string{"requirements.txt": "flask"}, "requirements.txt"},
		{"go", map[string]string{"go.mod": "module x", "main.go": "x"}, "go.mod"},
		{"bad package.json", map[string]string{"package.json": `{"scripts":`, "server.js": "x"}, ""},
		{"deep files do not count", map[string]string{"api/app.py": "x", "README.md": "x"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := templates.FileMap{}
			for p, v := range c.files {
				m[p] = []byte(v)
			}
			found, err := templates.ServerShape(m)
			if err != nil || found != c.found {
				t.Fatalf("ServerShape = %q, %v; want %q", found, err, c.found)
			}
		})
	}
}

// The website template refuses a server app in plain words and names the
// template that runs one; a template without static_site never refuses.
func TestRefuseServerShape(t *testing.T) {
	site, err := templates.LoadShippedTemplate(templatesfs.FS, "website", recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	api := templates.FileMap{"server.js": []byte("x"), "package.json": []byte(`{"scripts":{"start":"node server.js"}}`)}
	err = site.RefuseServerShape(api)
	var se *templates.ServerShapeError
	if !errors.As(err, &se) {
		t.Fatalf("the website template took a Node API: %v", err)
	}
	want := "This looks like a server app, not a website: it has package.json with a start script and no build script. Install it with the web-app-postgres template (it runs your server) or upload only the built site."
	if err.Error() != want {
		t.Fatalf("refusal:\n%s\nwant:\n%s", err, want)
	}
	if err := site.RefuseServerShape(templates.FileMap{"index.html": nil}); err != nil {
		t.Fatalf("the website template refused a site: %v", err)
	}
	app, err := templates.LoadShippedTemplate(templatesfs.FS, "web-app-postgres", recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.RefuseServerShape(api); err != nil {
		t.Fatalf("a template that runs a server refused one: %v", err)
	}
}

// Every shipped static_site names a shipped template that builds the
// team's code.
func TestStaticSiteServerTemplatesExist(t *testing.T) {
	dirs, err := fs.ReadDir(templatesfs.FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		tm, err := templates.LoadShippedTemplate(templatesfs.FS, d.Name(), recipes.BuiltinTypes)
		if err != nil {
			t.Fatal(err)
		}
		if tm.Source == nil || tm.Source.StaticSite == nil {
			continue
		}
		other, err := templates.LoadShippedTemplate(templatesfs.FS, tm.Source.StaticSite.ServerTemplate, recipes.BuiltinTypes)
		if err != nil {
			t.Fatalf("%s: server_template %s: %v", d.Name(), tm.Source.StaticSite.ServerTemplate, err)
		}
		if other.Source == nil || other.Source.StaticSite != nil || !strings.Contains(string(mustRead(t, other.Name+"/template.yaml")), "build:") {
			t.Errorf("%s: server_template %s does not build and run the team's code", d.Name(), other.Name)
		}
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := fs.ReadFile(templatesfs.FS, p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The docs name every marker, framework and output folder the check uses.
func TestServerShapeDocumented(t *testing.T) {
	for _, doc := range []string{"../../docs/connect-your-ai.md", "../../templates/website/README.md"} {
		data, err := os.ReadFile(doc)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Join(strings.Fields(string(data)), " ")
		want := append(append(templates.ServerMarkerFiles(), templates.SiteOutputFolders...), "start", "build", templates.SiteIndex)
		for _, fw := range templates.ServerFrameworks {
			want = append(want, strings.TrimPrefix(fw, "@hapi/"))
		}
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("%s does not say %q", doc, w)
			}
		}
	}
}

func TestParseStaticSite(t *testing.T) {
	for src, want := range map[string]string{
		`source: { starter: starter, static_site: { server_template: web-app-postgres } }`:                 "static_site goes with own_repo",
		`source: { starter: starter, own_repo: true, static_site: { server_template: "" } }`:               "server_template must name",
		`source: { starter: starter, own_repo: true, static_site: { server_template: web-app-postgres } }`: "",
	} {
		doc := "template: 1\nname: own\ntitle: Own\nsummary: A site.\n" + src + "\ncomponents:\n  - name: web\n    build: { from: source }\n    expose: { port: 8080 }\n"
		_, err := templates.Parse("own/template.yaml", []byte(doc), recipes.BuiltinTypes)
		switch {
		case want == "" && err != nil && strings.Contains(err.Error(), "static_site"):
			t.Errorf("%s: %v", src, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%s: %v, want %q", src, err, want)
		}
	}
}
