package gateway

import (
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"
)

const ownSite = "https://github.com/example/site"

// ownRepoHarness is a template harness whose DNS answers a public address
// for github.com and a private one for private.example.
func ownRepoHarness(t *testing.T) (appsHarness, *fakeForge) {
	t.Helper()
	h, f := templateHarness(t)
	h.g.lookupIP = func(_ context.Context, host string) ([]netip.Addr, error) {
		if host == "private.example" {
			return []netip.Addr{netip.MustParseAddr("10.0.0.7")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
	}
	return h, f
}

// installOwn installs the website template as acme from source and runs it
// until it is done or failed.
func installOwn(t *testing.T, h appsHarness, inputs map[string]any, until string) *templateRun {
	t.Helper()
	ctx := context.Background()
	ai := appsSession(t, h, "templates:deploy", "apps:read")
	text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme", "inputs": inputs})
	if isErr || !strings.Contains(text, "copies "+ownSite) {
		t.Fatalf("install: %s", text)
	}
	a, err := h.g.AppByName(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	h.g.TemplateTick(ctx)
	h.agentRuns(t, "add", "running", map[string]any{"placed": true, "hosts": []string{"www.d.example"}})
	return h.ticksUntil(t, a.ID, until)
}

// A repository without a Dockerfile is copied, a plain copy, and gets the
// template's build files and deploy files in one commit; its own files
// are untouched.
func TestTemplatesInstallOwnRepoWithoutDockerfile(t *testing.T) {
	h, f := ownRepoHarness(t)
	f.sources[ownSite] = fakeSource{files: map[string]string{"index.html": "<h1>Ours</h1>", "README.md": "# ours", "deploy/notes.txt": "ours"}}
	run := installOwn(t, h, map[string]any{"source_repo": ownSite}, runDone)

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.migrated) != 1 {
		t.Fatalf("migrations: %v", f.migrated)
	}
	m := f.migrated[0]
	if m["mirror"] != false || m["private"] != true || str(m, "clone_addr") != ownSite || str(m, "repo_owner") != "yard" || str(m, "repo_name") != "site" {
		t.Fatalf("migration: %v", m)
	}
	files := f.files["yard/site"]
	if string(files["index.html"]) != "<h1>Ours</h1>" || string(files["README.md"]) != "# ours" || string(files["deploy/notes.txt"]) != "ours" {
		t.Fatalf("their files changed: %v", files)
	}
	for _, p := range []string{"Dockerfile", ".dockerignore", ".hatchyard/pipeline.yaml"} {
		if files[p] == nil {
			t.Errorf("%s was not added", p)
		}
	}
	if !strings.Contains(string(files["Dockerfile"]), "chainguard/nginx") || files["favicon.svg"] != nil {
		t.Fatalf("the starter's page came along, or not its Dockerfile: %v", files)
	}
	deploy := 0
	for p := range files {
		if strings.HasPrefix(p, "deploy/") && p != "deploy/notes.txt" {
			deploy++
		}
	}
	if deploy == 0 {
		t.Fatal("no deploy files were added")
	}
	if f.commits != 1 || !strings.HasPrefix(str(f.lastChange, "message"), "Build files from the website template") ||
		str(f.lastChange, "branch") != "main" || f.lastChange["new_branch"] != nil {
		t.Fatalf("commit %d: %v", f.commits, f.lastChange)
	}
	for _, x := range f.lastChange["files"].([]any) {
		if op := x.(map[string]any); str(op, "operation") != "create" {
			t.Fatalf("an operation other than create: %v", op)
		}
	}
	if !strings.Contains(f.repos["yard/site"], repoMarker(run.App)) || f.argo["yard-site"] == nil {
		t.Fatalf("repository %q, application %v", f.repos["yard/site"], f.argo["yard-site"])
	}
}

// A repository with its own Dockerfile keeps it, and gets no build files;
// one with every file gets no commit at all.
func TestTemplatesInstallOwnRepoWithDockerfile(t *testing.T) {
	h, f := ownRepoHarness(t)
	f.sources[ownSite] = fakeSource{files: map[string]string{"Dockerfile": "FROM ours", "src/app.js": "x"}}
	installOwn(t, h, map[string]any{"source_repo": ownSite}, runDone)
	f.mu.Lock()
	files := f.files["yard/site"]
	if string(files["Dockerfile"]) != "FROM ours" || files[".dockerignore"] != nil || files["index.html"] != nil {
		t.Fatalf("files: %v", files)
	}
	for _, x := range f.lastChange["files"].([]any) {
		if p := str(x.(map[string]any), "path"); p != ".hatchyard/pipeline.yaml" && !strings.HasPrefix(p, "deploy/") {
			t.Fatalf("added %s", p)
		}
	}
	all := map[string]string{}
	for p, d := range files {
		all[p] = string(d)
	}
	f.mu.Unlock()

	// The same repository with the deploy files already in it: nothing is
	// added.
	h2, f2 := ownRepoHarness(t)
	f2.sources[ownSite] = fakeSource{files: all}
	run := installOwn(t, h2, map[string]any{"source_repo": ownSite}, runDone)
	f2.mu.Lock()
	defer f2.mu.Unlock()
	if f2.commits != 0 {
		t.Fatalf("committed %d times: %v", f2.commits, f2.lastChange)
	}
	if d := run.Steps[2].Detail; !strings.Contains(d, "nothing was added") {
		t.Fatalf("repository step: %+v", run.Steps)
	}
}

// A repository whose branch is not main: main is made from it with the
// build files, and sites.publish then commits to main.
func TestTemplatesInstallOwnRepoOtherBranch(t *testing.T) {
	h, f := ownRepoHarness(t)
	f.sources[ownSite] = fakeSource{files: map[string]string{"index.html": "x"}, branch: "master"}
	installOwn(t, h, map[string]any{"source_repo": ownSite, "source_ref": "master"}, runDone)
	f.mu.Lock()
	if str(f.lastChange, "branch") != "master" || str(f.lastChange, "new_branch") != "main" || !f.branches["yard/site"]["main"] {
		t.Fatalf("commit: %v", f.lastChange)
	}
	f.mu.Unlock()

	fb := &fakeBuilds{f: f, webhook: true, result: "succeeded"}
	for _, b := range []Bundle{fb.bundle(), SitesBundle(h.g)} {
		if err := h.g.RegisterBundle(context.Background(), b); err != nil {
			t.Fatal(err)
		}
	}
	h.g.sitesTiming = siteTiming{find: 30 * time.Millisecond, poll: 5 * time.Millisecond, wait: 3 * time.Second}
	ans, text, isErr := publish(t, publisher(t, h), map[string]any{"name": "acme", "files": map[string]any{"index.html": "<h1>New</h1>"}})
	if isErr || ans.Repo != "yard/site" || ans.Branch != "main" {
		t.Fatalf("publish: %s", text)
	}
}

// A branch the repository does not have, or a main beside another chosen
// branch, stops the install with what to do.
func TestTemplatesInstallOwnRepoBranchProblems(t *testing.T) {
	h, f := ownRepoHarness(t)
	f.sources[ownSite] = fakeSource{files: map[string]string{"index.html": "x"}, branch: "master"}
	run := installOwn(t, h, map[string]any{"source_repo": ownSite, "source_ref": "gh-pages"}, runFailed)
	if !strings.Contains(run.Detail, "has no branch gh-pages") {
		t.Fatalf("run: %+v", run)
	}

	// The default branch is master, and main is another branch.
	h2, f2 := ownRepoHarness(t)
	f2.sources[ownSite] = fakeSource{files: map[string]string{"index.html": "x"}, branch: "master", otherMain: true}
	run = installOwn(t, h2, map[string]any{"source_repo": ownSite}, runFailed)
	if !strings.Contains(run.Detail, "has a branch main as well as master") || !strings.Contains(run.Detail, "Merge master into main") {
		t.Fatalf("run: %+v", run)
	}
	f2.mu.Lock()
	defer f2.mu.Unlock()
	if f2.commits != 0 {
		t.Fatalf("committed: %v", f2.lastChange)
	}
}

// A private or missing repository stops the install with a plain reason
// and what to do.
func TestTemplatesInstallOwnRepoPrivateOrMissing(t *testing.T) {
	h, _ := ownRepoHarness(t)
	run := installOwn(t, h, map[string]any{"source_repo": ownSite}, runFailed)
	for _, want := range []string{"could not be copied: it is private, it is not there, or this server cannot reach that address", "public repositories only", "make the repository public"} {
		if !strings.Contains(run.Detail, want) {
			t.Fatalf("detail %q lacks %q", run.Detail, want)
		}
	}
}

// Bad addresses and branches are refused before anything is recorded.
func TestTemplatesInstallOwnRepoRefusals(t *testing.T) {
	h, f := ownRepoHarness(t)
	ai := appsSession(t, h, "templates:deploy")
	for _, c := range []struct {
		inputs map[string]any
		want   string
	}{
		{map[string]any{"source_repo": "http://github.com/example/site"}, "https"},
		{map[string]any{"source_repo": "https://user:ghp_secret@github.com/example/site"}, "user name, password or token"},
		{map[string]any{"source_repo": "https://10.0.0.7/example/site"}, "not an IP address"},
		{map[string]any{"source_repo": "https://private.example/example/site"}, "must be a public address"},
		{map[string]any{"source_repo": "https://gitea.internal/example/site"}, "public host"},
		{map[string]any{"source_repo": ownSite, "source_ref": "main; rm -rf /"}, "name of a branch"},
		{map[string]any{"source_ref": "main"}, "goes with source_repo"},
		{map[string]any{"source_repo": ownSite, "nope": "x"}, "takes no inputs other than source_repo and source_ref"},
	} {
		text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme", "inputs": c.inputs})
		if !isErr || !strings.Contains(text, c.want) {
			t.Errorf("%v: %s", c.inputs, text)
		}
		if strings.Contains(text, "ghp_secret") {
			t.Errorf("the refusal quotes the token: %s", text)
		}
	}
	if _, err := h.g.AppByName(context.Background(), "acme"); err == nil {
		t.Fatal("a refused install was recorded")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.migrated) != 0 {
		t.Fatalf("copied: %v", f.migrated)
	}
}

// An install without source_repo makes and fills the starter repository
// as before, and copies nothing.
func TestTemplatesInstallWithoutOwnRepoUnchanged(t *testing.T) {
	h, f := ownRepoHarness(t)
	ctx := context.Background()
	ai := appsSession(t, h, "templates:deploy")
	if text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme"}); isErr || strings.Contains(text, "copies") {
		t.Fatalf("install: %s", text)
	}
	a, _ := h.g.AppByName(ctx, "acme")
	h.g.TemplateTick(ctx)
	h.agentRuns(t, "add", "running", map[string]any{"placed": true})
	h.ticksUntil(t, a.ID, runDone)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.migrated) != 0 || f.files["yard/site"]["index.html"] == nil || !strings.HasPrefix(str(f.lastChange, "message"), "Starter code from the website template") {
		t.Fatalf("migrated %v, files %v, commit %v", f.migrated, f.files["yard/site"], f.lastChange)
	}
}

// When no push builds the copy's commit within a few minutes (its webhook
// came after the commit, and its default branch is not main), the build
// queue is asked for the build once.
func TestTemplatesInstallOwnRepoStartsAMissedBuild(t *testing.T) {
	h, f := ownRepoHarness(t)
	ctx := context.Background()
	f.sources[ownSite] = fakeSource{files: map[string]string{"index.html": "x"}, branch: "master"}
	f.built = false
	fb := &fakeBuilds{f: f, result: "succeeded"}
	if err := h.g.RegisterBundle(ctx, fb.bundle()); err != nil {
		t.Fatal(err)
	}
	ai := appsSession(t, h, "templates:deploy")
	if text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme", "inputs": map[string]any{"source_repo": ownSite}}); isErr {
		t.Fatalf("install: %s", text)
	}
	a, _ := h.g.AppByName(ctx, "acme")
	h.g.TemplateTick(ctx)
	h.agentRuns(t, "add", "running", map[string]any{"placed": true})
	for range 3 {
		h.g.TemplateTick(ctx)
	}
	fb.mu.Lock()
	early := len(fb.started)
	fb.mu.Unlock()
	if early != 0 {
		t.Fatal("a build was started before the push had its time")
	}
	later := time.Now().Add(3 * time.Minute)
	h.g.opts.Now = func() time.Time { return later }
	for range 3 {
		h.g.TemplateTick(ctx)
	}
	fb.mu.Lock()
	started := fb.started
	fb.mu.Unlock()
	if len(started) != 1 || str(started[0], "ref") != "refs/heads/main" || str(started[0], "commit") != fb.head() || str(started[0], "repo") != "yard/site" {
		t.Fatalf("started: %v", started)
	}
	f.mu.Lock()
	f.built = true
	f.mu.Unlock()
	if run := h.ticksUntil(t, a.ID, runDone); run.State != runDone {
		t.Fatalf("run: %+v", run)
	}
}
