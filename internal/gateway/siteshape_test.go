package gateway

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/templates"
)

// needsDockerfile is the refusal of a server app without a Dockerfile,
// for every template.
const needsDockerfile = "This is an app that runs on a server. Add a Dockerfile that starts it, or ask Hatch to write one."

// needsDockerfileSite is the website's: the same, and where to install it.
const needsDockerfileSite = needsDockerfile + " Then install it with the app template, which builds your Dockerfile and runs your server."

// toApp is the website's refusal of a server app with its Dockerfile.
const toApp = "This is an app that runs on a server, not a website: it has package.json with a start script and no build script, and a Dockerfile. Install it with the app template, which builds your Dockerfile and runs your server."

// nodeAPI is a Node API, the shape of a live upload that went public as
// files.
func nodeAPI() []map[string]any {
	return []map[string]any{
		{"path": "server.js", "content": "require('express')().listen(3000)"},
		{"path": "package.json", "content": `{"scripts":{"start":"node server.js"},"dependencies":{"express":"^4"}}`},
	}
}

// withDockerfile is files with a Dockerfile.
func withDockerfile(files []map[string]any, dockerfile string) []map[string]any {
	return append(slices.Clone(files), map[string]any{"path": "Dockerfile", "content": dockerfile})
}

// templates.install refuses a server app without a Dockerfile before
// anything is made, for the website and the app template alike; the
// website refuses one with a Dockerfile too, naming the app template.
func TestTemplatesInstallRefusesServerUpload(t *testing.T) {
	h, f := ownRepoHarness(t)
	ai := appsSession(t, h, "templates:deploy")
	for _, tmpl := range []string{"website", "app", "app-postgres"} {
		for _, files := range [][]map[string]any{
			nodeAPI(),
			{{"path": "app.py", "content": "print(1)"}, {"path": "requirements.txt", "content": "flask"}},
			{{"path": "go.mod", "content": "module x"}, {"path": "main.go", "content": "package main"}},
		} {
			text, isErr := callText(t, ai, TemplatesInstallTool, map[string]any{"template": tmpl, "name": "acme", "files": files})
			want := needsDockerfile
			if tmpl == "website" {
				want = needsDockerfileSite
			}
			if !isErr || text != want {
				t.Errorf("%s %v: %s", tmpl, files[0]["path"], text)
			}
		}
	}
	text, isErr := callText(t, ai, TemplatesInstallTool, map[string]any{"template": "website", "name": "acme", "files": withDockerfile(nodeAPI(), "FROM x\nEXPOSE 3000\n")})
	if !isErr || text != toApp {
		t.Errorf("website with a Dockerfile: %s", text)
	}
	// The built site of the same project is taken.
	built := append(nodeAPI(), map[string]any{"path": "dist/index.html", "content": "<h1>Built</h1>"})
	if text, isErr := callText(t, ai, TemplatesInstallTool, map[string]any{"template": "website", "name": "acme", "files": built}); isErr {
		t.Fatalf("a built site was refused: %s", text)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.created) != 1 {
		t.Fatalf("repositories made: %v", f.created)
	}
}

// sites.upload refuses a server app for a website and commits nothing.
func TestSitesUploadRefusesServerApp(t *testing.T) {
	h, f := templateHarness(t)
	fb := &fakeBuilds{gw: h.g, f: f, webhook: true, result: "succeeded"}
	for _, b := range []Bundle{fb.bundle(), SitesBundle(h.g)} {
		if err := h.g.RegisterBundle(context.Background(), b); err != nil {
			t.Fatal(err)
		}
	}
	installUpload(t, h, siteFiles(), runDone)
	f.mu.Lock()
	commits := f.commits
	f.mu.Unlock()
	pub := publisher(t, h)
	for files, want := range map[string]string{"plain": needsDockerfileSite, "docker": toApp} {
		up := nodeAPI()
		if files == "docker" {
			up = withDockerfile(up, "FROM x\n")
		}
		text, isErr := callText(t, pub, SitesUploadTool, map[string]any{"app": "acme", "files": up})
		if !isErr || text != want {
			t.Fatalf("upload %s: %s", files, text)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.commits != commits {
		t.Fatalf("committed: %v", f.lastChange)
	}
}

// A copied repository that is a server app stops the install before the
// build files are added, with the refusal and what to do.
func TestTemplatesInstallOwnRepoRefusesServerApp(t *testing.T) {
	h, f := ownRepoHarness(t)
	f.sources[ownSite] = fakeSource{files: map[string]string{"server.js": "x", "package.json": `{"dependencies":{"koa":"^2"}}`}}
	run := installOwn(t, h, map[string]any{"source_repo": ownSite}, runFailed)
	if run.Detail != needsDockerfileSite || run.Next != "Remove this install with apps.remove first." {
		t.Fatalf("run: %+v", run)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.commits != 0 {
		t.Fatalf("committed: %v", f.lastChange)
	}
}

// installApp installs the template tmpl as acme from files over MCP and
// runs it until it is in state until.
func installApp(t *testing.T, h appsHarness, tmpl string, args map[string]any, until string) *templateRun {
	t.Helper()
	ctx := context.Background()
	ai := appsSession(t, h, "templates:deploy", "apps:read")
	args["template"], args["name"] = tmpl, "acme"
	if text, isErr := callText(t, ai, TemplatesInstallTool, args); isErr {
		t.Fatalf("install: %s", text)
	}
	a, err := h.g.AppByName(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	h.g.TemplateTick(ctx)
	h.agentRuns(t, "add", "running", map[string]any{"placed": true, "hosts": []string{"acme.d.example"}})
	return h.ticksUntil(t, a.ID, until)
}

// The app template takes a server app with its Dockerfile: it is built as
// it is, on the port its Dockerfile EXPOSEs, and gets no build files.
func TestTemplatesInstallApp(t *testing.T) {
	h, f := templateHarness(t)
	run := installApp(t, h, "app", map[string]any{"files": withDockerfile(nodeAPI(), "FROM x\nEXPOSE 3000\nCMD [\"node\", \"server.js\"]\n")}, runDone)
	ns := planStep(run.Plan, templates.StepNamespace, 0)
	if ns == nil || !slices.Equal(ns.Namespace.IngressPorts, []int{3000}) {
		t.Fatalf("plan: %+v", run.Plan)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	files := f.files["yard/acme"]
	if !strings.HasPrefix(string(files["Dockerfile"]), "FROM x") || files["server.js"] == nil {
		t.Fatalf("files: %v", keysOf(files))
	}
	for _, p := range templates.BuildFiles[1:] {
		if files[p] != nil {
			t.Errorf("%s was added", p)
		}
	}
	rollout := string(files["deploy/"+templates.RolloutFile])
	for _, want := range []string{"containerPort: 3000", "tcpSocket:", "runAsUser: 10001", "name: web-vars"} {
		if !strings.Contains(rollout, want) {
			t.Errorf("the rollout lacks %q", want)
		}
	}
	// PORT is the port the app is served on, in the template's own env.
	if cs := planStep(run.Plan, templates.StepComponents, 0).Components; len(cs.Env) != 1 || cs.Env[0].Env[templates.PortEnv] != "3000" {
		t.Fatalf("env: %+v", cs.Env)
	}
}

// A Dockerfile without EXPOSE is served on DefaultPort, and PORT says so,
// so a server that listens on $PORT just works.
func TestTemplatesInstallAppNoExpose(t *testing.T) {
	h, _ := templateHarness(t)
	run := installApp(t, h, "app", map[string]any{"files": withDockerfile(nodeAPI(), "FROM x\nCMD [\"node\", \"server.js\"]\n")}, runDone)
	if ns := planStep(run.Plan, templates.StepNamespace, 0); !slices.Equal(ns.Namespace.IngressPorts, []int{templates.DefaultPort}) {
		t.Fatalf("ports %v", ns.Namespace.IngressPorts)
	}
	if cs := planStep(run.Plan, templates.StepComponents, 0).Components; cs.Env[0].Env[templates.PortEnv] != "8080" {
		t.Fatalf("env: %+v", cs.Env)
	}
	// The team's Environment cannot set PORT apart from the port served.
	if err := h.g.RegisterBundle(context.Background(), EnvBundle(h.g)); err != nil {
		t.Fatal(err)
	}
	ai := appsSession(t, h, "env:write")
	text, isErr := callText(t, ai, EnvSetTool, map[string]any{"app": "acme", "base_version": 0, "set": map[string]any{"PORT": map[string]any{"value": "3000"}}})
	if !isErr || !strings.Contains(text, "PORT is set by Hatchyard for this app, so it can't be set here.") {
		t.Fatalf("env.set PORT: %s", text)
	}
}

// The port input wins over EXPOSE; a repository copied by the install
// needs it, since its Dockerfile is read only after the install starts.
func TestTemplatesInstallAppPortInput(t *testing.T) {
	h, _ := ownRepoHarness(t)
	run := installApp(t, h, "app-postgres", map[string]any{"files": withDockerfile(nodeAPI(), "FROM x\nEXPOSE $PORT\n"), "inputs": map[string]any{"port": "8080"}}, runDone)
	if ns := planStep(run.Plan, templates.StepNamespace, 0); !slices.Equal(ns.Namespace.IngressPorts, []int{8080}) {
		t.Fatalf("ports %v", ns.Namespace.IngressPorts)
	}
	cs := planStep(run.Plan, templates.StepComponents, 0).Components
	if len(cs.Apps) != 1 || cs.Apps[0].Recipe != "postgres" || cs.Env[0].Env["DATABASE_URL"] != "${dep.db.url}" {
		t.Fatalf("components: %+v", cs)
	}
}

// What the app templates refuse before anything is made, in plain words.
func TestTemplatesInstallAppRefusals(t *testing.T) {
	h, f := ownRepoHarness(t)
	ai := appsSession(t, h, "templates:deploy")
	docker := func(df string) []map[string]any { return withDockerfile(nodeAPI(), df) }
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"no code", map[string]any{}, "The app template builds your own code: send its files, or give source_repo, the https address of its public Git repository."},
		{"a repository without the port", map[string]any{"inputs": map[string]any{"source_repo": ownSite}},
			"The app template copies your repository after the install starts, so it cannot read your Dockerfile's EXPOSE first: give the input port, the port your server listens on."},
		{"a variable", map[string]any{"files": docker("FROM x\nARG PORT=3000\nEXPOSE $PORT\n")}, "uses a variable"},
		{"below 1024", map[string]any{"files": docker("FROM x\nEXPOSE 80\n")}, "only root can listen below 1024"},
		{"a bad port input", map[string]any{"files": docker("FROM x\nEXPOSE 3000\n"), "inputs": map[string]any{"port": "80"}}, "the input port is not in the form"},
		{"root", map[string]any{"files": docker("FROM x\nUSER root\nEXPOSE 3000\n")}, "Your Dockerfile switches to USER root"},
		{"no Dockerfile, not a server", map[string]any{"files": []map[string]any{{"path": "index.html", "content": "x"}}}, "The app template builds the Dockerfile at the top of your code, and there is none."},
	}
	for _, c := range cases {
		c.args["template"], c.args["name"] = "app", "acme"
		text, isErr := callText(t, ai, TemplatesInstallTool, c.args)
		if !isErr || !strings.Contains(text, c.want) {
			t.Errorf("%s: %s", c.name, text)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.created) != 0 {
		t.Fatalf("repositories made: %v", f.created)
	}
}
