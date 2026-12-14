package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/templates"
	"github.com/hatch-work/hatchyard/internal/upload"
)

// uploadKey is the key name of the session installUpload uses.
const uploadKey = "ai-templates-deploy-apps-read"

// zipBytes begins as a zip archive does.
var zipBytes = string(upload.ArchiveMagic[0]) + "rest of a zip"

// installUpload installs the website template as acme from files over
// MCP and runs it until it is in state until.
func installUpload(t *testing.T, h appsHarness, files []map[string]any, until string) (*templateRun, map[string]any) {
	t.Helper()
	ctx := context.Background()
	ai := appsSession(t, h, "templates:deploy", "apps:read")
	text, isErr := callText(t, ai, TemplatesInstallTool, map[string]any{"template": "website", "name": "acme", "files": files})
	if isErr {
		t.Fatalf("install: %s", text)
	}
	var ans map[string]any
	if err := json.Unmarshal([]byte(text), &ans); err != nil {
		t.Fatal(err)
	}
	a, err := h.g.AppByName(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	h.g.TemplateTick(ctx)
	h.agentRuns(t, "add", "running", map[string]any{"placed": true, "hosts": []string{"www.d.example"}})
	return h.ticksUntil(t, a.ID, until), ans
}

func siteFiles() []map[string]any {
	return []map[string]any{
		{"path": "index.html", "content": "<h1>Ours</h1>"},
		{"path": "img/logo.png", "content": base64.StdEncoding.EncodeToString([]byte{0x89, 'P', 'N', 'G'}), "encoding": upload.EncodingBase64},
		{"path": ".env", "content": "API_KEY=secret-value\n"},
		{"path": "old/site.zip", "content": zipBytes},
		{"path": ".git/HEAD", "content": "ref: refs/heads/main"},
	}
}

// An upload without a Dockerfile is the first commit of a new, empty
// repository, by the caller, without the secret file, the archive or
// .git; then the template's build files and deploy files are added on
// top, and the site runs.
func TestTemplatesInstallUploadWithoutDockerfile(t *testing.T) {
	h, f := templateHarness(t)
	run, ans := installUpload(t, h, siteFiles(), runDone)

	up, _ := ans["upload"].(map[string]any)
	if str(up, "repo") != "yard/site" || up["files"] != float64(2) || len(str(up, "commit")) != 40 {
		t.Fatalf("answer: %v", ans)
	}
	if keys, _ := up["env_keys"].([]any); len(keys) != 1 || keys[0] != "API_KEY" || strings.Contains(mustJSON(t, ans), "secret-value") {
		t.Fatalf("env keys: %v", up)
	}
	skipped := mustJSON(t, up["skipped"])
	for _, want := range []string{`{"path":".env","reason":"secret"}`, `{"path":".git/","reason":"ignored"}`, `{"path":"old/site.zip","reason":"archive"}`} {
		if !strings.Contains(skipped, want) {
			t.Errorf("skipped %s lacks %s", skipped, want)
		}
	}
	if msg := str(ans, "message"); !strings.Contains(msg, "archive") || !strings.Contains(msg, "env_keys") {
		t.Errorf("message: %s", msg)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.created) != 1 || f.created[0]["auto_init"] != false || str(f.created[0], "default_branch") != templates.SiteBranch {
		t.Fatalf("repository made: %v", f.created)
	}
	if len(f.changes) != 2 {
		t.Fatalf("%d commits", len(f.changes))
	}
	first := f.changes[0]
	if uploadMessage(str(first, "message")) != uploadedBy+uploadKey || str(first["author"].(map[string]any), "name") != uploadKey || str(first, "branch") != templates.SiteBranch {
		t.Fatalf("first commit: %v", first)
	}
	if ops := first["files"].([]any); len(ops) != 2 {
		t.Fatalf("the upload's commit holds %d files", len(ops))
	}
	if !strings.HasPrefix(str(f.changes[1], "message"), importMessage("website")) {
		t.Fatalf("second commit: %v", f.changes[1]["message"])
	}
	files := f.files["yard/site"]
	if string(files["index.html"]) != "<h1>Ours</h1>" || string(files["img/logo.png"]) != "\x89PNG" {
		t.Fatalf("the upload's files: %v", files)
	}
	for _, p := range []string{".env", "old/site.zip", ".git/HEAD", "favicon.svg"} {
		if files[p] != nil {
			t.Errorf("%s was committed", p)
		}
	}
	for _, p := range append([]string{".hatchyard/pipeline.yaml"}, templates.BuildFiles...) {
		if files[p] == nil {
			t.Errorf("%s was not added", p)
		}
	}
	if !strings.Contains(string(files[templates.DockerfileName]), "chainguard/nginx") {
		t.Fatal("the template's Dockerfile was not added")
	}
	desc := f.repos["yard/site"]
	if !strings.Contains(desc, repoMarker(run.App)) || strings.Contains(desc, templates.CopyingMarker) || f.defaults["yard/site"] != templates.SiteBranch {
		t.Fatalf("description %q, default %q", desc, f.defaults["yard/site"])
	}
	if !strings.Contains(run.Steps[0].Title, "your upload lacks") {
		t.Fatalf("steps: %+v", run.Steps)
	}
}

// An upload with its own Dockerfile keeps it: only the deploy files and
// the pipeline are added.
func TestTemplatesInstallUploadWithDockerfile(t *testing.T) {
	h, f := templateHarness(t)
	installUpload(t, h, []map[string]any{{"path": "Dockerfile", "content": "FROM ours"}, {"path": "app.js", "content": "x"}}, runDone)
	f.mu.Lock()
	defer f.mu.Unlock()
	files := f.files["yard/site"]
	if string(files[templates.DockerfileName]) != "FROM ours" || files[".dockerignore"] != nil {
		t.Fatalf("files: %v", files)
	}
	for _, x := range f.lastChange["files"].([]any) {
		if p := str(x.(map[string]any), "path"); p != ".hatchyard/pipeline.yaml" && !strings.HasPrefix(p, "deploy/") {
			t.Fatalf("added %s", p)
		}
	}
}

// The run keeps only the upload's commit: a restart reads it from the
// store, and a turn that added the build files without recording it finds
// its own commit instead of adding them twice.
func TestTemplatesInstallUploadResumes(t *testing.T) {
	h, f := templateHarness(t)
	ctx := context.Background()
	run, ans := installUpload(t, h, siteFiles(), runDone)
	rs := planStep(run.Plan, templates.StepRepo, 0).Repo
	if rs.Upload != str(ans["upload"].(map[string]any), "commit") {
		t.Fatalf("the plan holds %q", rs.Upload)
	}
	stored, err := h.g.store.TemplateRuns()
	if err != nil || !strings.Contains(stored[run.App], rs.Upload) || strings.Contains(stored[run.App], "Ours") {
		t.Fatalf("stored run: %v %s", err, stored[run.App])
	}
	f.mu.Lock()
	commits, head := f.commits, f.head["yard/site"][0]
	f.mu.Unlock()
	// The gateway restarted after the build files' commit, before the step
	// recorded it.
	sp := &templateStep{Kind: stepRepo, Ref: refFiles + rs.Upload}
	res := h.g.stepUploadRepo(ctx, run, sp, rs)
	if res.state != runDone || res.ref != head {
		t.Fatalf("resumed: %+v", res)
	}
	sp = &templateStep{Kind: stepRepo}
	if res = h.g.stepUploadRepo(ctx, run, sp, rs); res.state != runDone || res.ref != head {
		t.Fatalf("resumed from the start: %+v", res)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.commits != commits {
		t.Fatalf("committed again: %d, was %d", f.commits, commits)
	}
}

// files cannot go with source_repo, nor with a template that takes no
// code of the team's; a bad path or too many bytes are refused before
// anything is made.
func TestTemplatesInstallUploadRefusals(t *testing.T) {
	h, f := ownRepoHarness(t)
	ai := appsSession(t, h, "templates:deploy")
	one := []map[string]any{{"path": "index.html", "content": "x"}}
	cases := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"template": "website", "name": "acme", "files": one, "inputs": map[string]any{"source_repo": ownSite}}, "cannot be used together"},
		{map[string]any{"template": "web-app-postgres", "name": "acme", "files": one}, "cannot take uploaded files"},
		{map[string]any{"template": "website", "name": "acme", "files": []map[string]any{{"path": "../x", "content": "x"}}}, "../x: "},
		{map[string]any{"template": "website", "name": "acme", "files": []map[string]any{{"path": "a", "content": "x", "encoding": "rot13"}}}, "encoding"},
		{map[string]any{"template": "website", "name": "acme", "files": []map[string]any{{"path": ".env", "content": "A=1"}}}, "every file in it was skipped"},
		{map[string]any{"template": "website", "name": "acme", "files": []map[string]any{{"path": "deploy/x.yaml", "content": "kind: Ingress\napiVersion: networking.k8s.io/v1\n"}}}, "Ingress"},
	}
	for _, c := range cases {
		text, isErr := callText(t, ai, TemplatesInstallTool, c.args)
		if !isErr || !strings.Contains(text, c.want) {
			t.Errorf("%v: %s", c.want, text)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.created) != 0 || len(f.changes) != 0 || len(f.migrated) != 0 {
		t.Fatalf("something was made: %v %v %v", f.created, f.changes, f.migrated)
	}
}

// sites.upload replaces the site's files: what the upload lacks is
// deleted, Hatchyard's deploy/ and .hatchyard/ stay, and an upload
// without a Dockerfile of its own gets the template's.
func TestSitesUploadReplacesFiles(t *testing.T) {
	h, f := templateHarness(t)
	fb := &fakeBuilds{gw: h.g, f: f, webhook: true, result: "succeeded"}
	for _, b := range []Bundle{fb.bundle(), SitesBundle(h.g)} {
		if err := h.g.RegisterBundle(context.Background(), b); err != nil {
			t.Fatal(err)
		}
	}
	installUpload(t, h, siteFiles(), runDone)
	f.treePage = 3 // several pages of the tree
	pub := publisher(t, h)
	upload1 := func(files []map[string]any, extra map[string]any) (UploadResult, string, bool) {
		args := map[string]any{"app": "acme", "files": files}
		for k, v := range extra {
			args[k] = v
		}
		text, isErr := callText(t, pub, SitesUploadTool, args)
		var r UploadResult
		if !isErr {
			if err := json.Unmarshal([]byte(text), &r); err != nil {
				t.Fatal(err)
			}
		}
		return r, text, isErr
	}

	r, text, isErr := upload1([]map[string]any{{"path": "index.html", "content": "<h1>New</h1>"}, {"path": "about.html", "content": "about"}, {"path": "notes.tar", "content": strings.Repeat("\x00", upload.TarMagicOffset) + upload.TarMagic}}, nil)
	if isErr || r.Repo != "yard/site" || r.Files != 2 || len(r.Skipped) != 1 || r.Skipped[0].Reason != UploadSkipArchive {
		t.Fatalf("upload: %s", text)
	}
	if r.Change == 0 || r.State == "" || r.Done != (r.State == model.ChangeLive) {
		t.Fatalf("upload's change: %s", text) // done only once live
	}
	f.mu.Lock()
	files := f.files["yard/site"]
	if string(files["index.html"]) != "<h1>New</h1>" || string(files["about.html"]) != "about" || files["img/logo.png"] != nil || files["notes.tar"] != nil {
		t.Fatalf("files: %v", keysOf(files))
	}
	for _, p := range append([]string{".hatchyard/pipeline.yaml"}, templates.BuildFiles...) {
		if files[p] == nil {
			t.Errorf("%s was deleted", p)
		}
	}
	deploys := 0
	for p := range files {
		if strings.HasPrefix(p, "deploy/") {
			deploys++
		}
	}
	if deploys == 0 || uploadMessage(str(f.lastChange, "message")) != uploadedBy+"ai-sites-publish-gitea-write-builds-build" || r.Commit != f.head["yard/site"][0] {
		t.Fatalf("deploy files %d, commit %v", deploys, f.lastChange["message"])
	}
	commits := f.commits
	f.mu.Unlock()

	// The same files again: nothing to commit.
	r, text, isErr = upload1([]map[string]any{{"path": "index.html", "content": "<h1>New</h1>"}, {"path": "about.html", "content": "about"}}, nil)
	f.mu.Lock()
	if isErr || f.commits != commits || r.Commit != f.head["yard/site"][0] {
		t.Fatalf("again: %s, %d commits", text, f.commits-commits)
	}
	if !r.Done || r.Change != 0 || r.State != "" || strings.Contains(text, `"change"`) {
		t.Fatalf("again, nothing to wait for: %s", text)
	}
	f.mu.Unlock()

	// With its own Dockerfile: it replaces the template's, and the
	// template's .dockerignore goes.
	_, text, isErr = upload1([]map[string]any{{"path": "Dockerfile", "content": "FROM ours"}, {"path": "index.html", "content": "x"}}, map[string]any{"message": "Our own build"})
	f.mu.Lock()
	files = f.files["yard/site"]
	if isErr || string(files["Dockerfile"]) != "FROM ours" || files[".dockerignore"] != nil || files["about.html"] != nil || files[".hatchyard/pipeline.yaml"] == nil || uploadMessage(str(f.lastChange, "message")) != "Our own build" {
		f.mu.Unlock()
		t.Fatalf("own Dockerfile: %s %v", text, keysOf(files))
	}
	f.mu.Unlock()

	// Without one again: the upload replaces the files, so the template's
	// Dockerfile and .dockerignore take the place of the custom one.
	_, text, isErr = upload1([]map[string]any{{"path": "index.html", "content": "y"}}, nil)
	f.mu.Lock()
	files = f.files["yard/site"]
	if isErr || !strings.Contains(string(files["Dockerfile"]), "chainguard/nginx") || files[".dockerignore"] == nil {
		f.mu.Unlock()
		t.Fatalf("the template's Dockerfile: %s %v", text, keysOf(files))
	}
	f.mu.Unlock()

	// A dockerfile in another case is refused: builds look for
	// Dockerfile exactly. Nothing changes.
	_, text, isErr = upload1([]map[string]any{{"path": "dockerfile", "content": "FROM lower"}, {"path": "index.html", "content": "y"}}, nil)
	f.mu.Lock()
	files = f.files["yard/site"]
	if !isErr || !strings.Contains(text, "Rename dockerfile to Dockerfile, with a capital D.") || files["dockerfile"] != nil || files["Dockerfile"] == nil {
		f.mu.Unlock()
		t.Fatalf("a lower-case dockerfile: %s %v", text, keysOf(files))
	}
	f.mu.Unlock()

	// Not for a key without the grants sites.publish needs.
	bare := appsSession(t, h, "sites:publish")
	if text, isErr := callText(t, bare, SitesUploadTool, map[string]any{"app": "acme", "files": []map[string]any{{"path": "a", "content": "x"}}}); !isErr || !strings.Contains(text, "gitea:write") {
		t.Fatalf("without grants: %s", text)
	}
}

// A site with no Dockerfile left after an upload without one gets the
// template's build files again.
func TestReplaceOpsAddsBuildFilesWhenNoneLeft(t *testing.T) {
	set, err := upload.FromFiles([]upload.File{{Path: "index.html", Content: "x"}})
	if err != nil {
		t.Fatal(err)
	}
	tree := map[string]string{"index.html": gitBlobID([]byte("x")), "old.html": "abc", "deploy/rollout.yaml": "d"}
	ops, err := replaceOps(set, tree, "website", "starter")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, op := range ops {
		got[str(op, "path")] = str(op, "operation")
	}
	want := map[string]string{"old.html": "delete", templates.DockerfileName: "create", ".dockerignore": "create", templates.SiteBuildScript: "create"}
	if mustJSON(t, got) != mustJSON(t, want) {
		t.Fatalf("ops %v, want %v", got, want)
	}
}

func keysOf(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
