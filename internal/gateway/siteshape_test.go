package gateway

import (
	"context"
	"strings"
	"testing"
)

// serverRefusal is the start of every refusal of a server app.
const serverRefusal = "This looks like a server app, not a website: it has "

// nodeAPI is a Node API, the shape of a live upload that went public as
// files.
func nodeAPI() []map[string]any {
	return []map[string]any{
		{"path": "server.js", "content": "require('express')().listen(3000)"},
		{"path": "package.json", "content": `{"scripts":{"start":"node server.js"},"dependencies":{"express":"^4"}}`},
	}
}

// templates.install refuses a server app for the website template before
// anything is made, and names the template that runs one.
func TestTemplatesInstallRefusesServerUpload(t *testing.T) {
	h, f := ownRepoHarness(t)
	ai := appsSession(t, h, "templates:deploy")
	for _, files := range [][]map[string]any{
		nodeAPI(),
		{{"path": "app.py", "content": "print(1)"}, {"path": "requirements.txt", "content": "flask"}},
		{{"path": "go.mod", "content": "module x"}, {"path": "main.go", "content": "package main"}},
	} {
		text, isErr := callText(t, ai, TemplatesInstallTool, map[string]any{"template": "website", "name": "acme", "files": files})
		if !isErr || !strings.Contains(text, serverRefusal) || !strings.Contains(text, "web-app-postgres template (it runs your server) or upload only the built site") {
			t.Errorf("%v: %s", files[0]["path"], text)
		}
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
	fb := &fakeBuilds{f: f, webhook: true, result: "succeeded"}
	for _, b := range []Bundle{fb.bundle(), SitesBundle(h.g)} {
		if err := h.g.RegisterBundle(context.Background(), b); err != nil {
			t.Fatal(err)
		}
	}
	installUpload(t, h, siteFiles(), runDone)
	f.mu.Lock()
	commits := f.commits
	f.mu.Unlock()
	text, isErr := callText(t, publisher(t, h), SitesUploadTool, map[string]any{"app": "acme", "files": nodeAPI()})
	if !isErr || !strings.Contains(text, serverRefusal+"package.json with a start script and no build script") {
		t.Fatalf("upload: %s", text)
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
	if !strings.Contains(run.Detail, serverRefusal+"server.js, and its package.json needs koa") || !strings.Contains(run.Detail, "apps.remove") {
		t.Fatalf("run: %+v", run)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.commits != 0 {
		t.Fatalf("committed: %v", f.lastChange)
	}
}
