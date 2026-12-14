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
		{"own Dockerfile", map[string]string{"dockerfile": "FROM x", "go.mod": "module x"}, "go.mod"},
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

// The refusals of the team's code (RefuseCode): a server app without a
// Dockerfile for any template that takes code; a server app with one for
// the website, which names the app template; code without a Dockerfile,
// or with USER root, for the app templates.
func TestRefuseCode(t *testing.T) {
	load := func(name string) *templates.Template {
		tm, err := templates.LoadShippedTemplate(templatesfs.FS, name, recipes.BuiltinTypes)
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}
	site, app, appDB, fixed := load("website"), load("app"), load("app-postgres"), load("web-app-postgres")
	api := templates.FileMap{"server.js": []byte("x"), "package.json": []byte(`{"scripts":{"start":"node server.js"}}`)}
	withDockerfile := func(m templates.FileMap, df string) templates.FileMap {
		out := templates.FileMap{"Dockerfile": []byte(df)}
		for k, v := range m {
			out[k] = v
		}
		return out
	}
	apiDocker := withDockerfile(api, "FROM x\nEXPOSE 3000\n")
	const needs = "This is an app that runs on a server. Add a Dockerfile that starts it, or ask Hatch to write one."
	toApp := "This is an app that runs on a server, not a website: it has package.json with a start script and no build script, and a Dockerfile. Install it with the app template, which builds your Dockerfile and runs your server."
	noDocker := "The app template builds the Dockerfile at the top of your code, and there is none. Add a Dockerfile that starts your server, or ask Hatch to write one."
	cases := []struct {
		name string
		t    *templates.Template
		code templates.FileMap
		want string // "" for taken
	}{
		{"website: server app without a Dockerfile", site, api, needs + " Then install it with the app template, which builds your Dockerfile and runs your server."},
		{"app: server app without a Dockerfile", app, api, needs},
		{"app-postgres: server app without a Dockerfile", appDB, api, needs},
		{"website: python without a Dockerfile", site, templates.FileMap{"app.py": nil}, needs},
		{"website: server app with a Dockerfile", site, apiDocker, toApp},
		{"website: site", site, templates.FileMap{"index.html": nil}, ""},
		{"website: site with its own Dockerfile", site, templates.FileMap{"index.html": nil, "Dockerfile": []byte("FROM x")}, ""},
		{"app: server app with a Dockerfile", app, apiDocker, ""},
		{"app: dockerfile in lower case", app, templates.FileMap{"dockerfile": []byte("FROM x\nEXPOSE 8080\n"), "go.mod": nil}, "Rename dockerfile to Dockerfile, with a capital D."},
		{"website: DockerFile in another case", site, templates.FileMap{"DockerFile": []byte("FROM x"), "index.html": nil}, "Rename DockerFile to Dockerfile, with a capital D."},
		{"app: a Dockerfile spelt right next to a dockerfile", app, templates.FileMap{"Dockerfile": []byte("FROM x\n"), "dockerfile": []byte("FROM y\n"), "go.mod": nil}, ""},
		{"app: a dockerfile in a folder is not it", app, templates.FileMap{"Dockerfile": []byte("FROM x\n"), "docs/dockerfile": nil, "go.mod": nil}, ""},
		{"app: USER 00", app, withDockerfile(api, "FROM x\nUSER 00\n"), "Your Dockerfile switches to USER 00"},
		{"app: root inherited from the stage it is built from", app, withDockerfile(api, "FROM x AS base\nUSER root\nFROM base\nCMD [\"srv\"]\n"), "USER root"},
		{"app: a line too long", app, withDockerfile(api, "FROM x\nRUN "+strings.Repeat("a", templates.MaxDockerfileLine)+"\n"), "Line 2 of your Dockerfile is longer than 64 KiB"},
		{"app: no Dockerfile at all", app, templates.FileMap{"index.html": nil}, noDocker},
		{"app: USER root", app, withDockerfile(api, "FROM x\nUSER root\nEXPOSE 3000\n"), "Your Dockerfile switches to USER root, but apps here never run as root: they run as user 10001, with no extra privileges."},
		{"app: USER 0:0 in the last stage", app, withDockerfile(api, "FROM x AS b\nUSER 1000\nFROM y\nUSER 0:0\n"), "USER 0:0"},
		{"app: root only in an earlier stage", app, withDockerfile(api, "FROM x AS b\nUSER root\nFROM y\nUSER 1000\n"), ""},
		{"web-app-postgres takes no code", fixed, api, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.t.RefuseCode(c.code)
			if c.want == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			var cr *templates.CodeRefusal
			if !errors.As(err, &cr) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("refusal:\n%v\nwant:\n%s", err, c.want)
			}
		})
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
