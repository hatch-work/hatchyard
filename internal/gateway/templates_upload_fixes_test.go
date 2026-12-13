package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/templates"
	"github.com/hatch-work/hatchyard/internal/upload"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// sitesHarness is templateHarness with the builds and sites tools.
func sitesHarness(t *testing.T) (appsHarness, *fakeForge) {
	t.Helper()
	h, f := templateHarness(t)
	fb := &fakeBuilds{f: f, webhook: true, result: "succeeded"}
	for _, b := range []Bundle{fb.bundle(), SitesBundle(h.g)} {
		if err := h.g.RegisterBundle(context.Background(), b); err != nil {
			t.Fatal(err)
		}
	}
	return h, f
}

// startUpload calls templates.install with files for acme, without running
// the install.
func startUpload(t *testing.T, ai *mcp.ClientSession, files []map[string]any) (string, bool) {
	t.Helper()
	return callText(t, ai, TemplatesInstallTool, map[string]any{"template": "website", "name": "acme", "files": files})
}

// installer is the session startUpload's calls come from.
func installer(t *testing.T, h appsHarness) *mcp.ClientSession {
	return appsSession(t, h, "templates:deploy", "apps:read")
}

// Gitea saves a big commit, but its answer is lost: over the gateway's
// answer cap, or after the wait. The branch read back shows the commit is
// there, so the upload is a success, for an install and for sites.upload.
func TestUploadCommitAnswerLost(t *testing.T) {
	for _, mode := range []string{"big", "error"} {
		t.Run(mode, func(t *testing.T) {
			h, f := sitesHarness(t)
			f.mu.Lock()
			f.lostAnswer = mode
			f.mu.Unlock()
			text, isErr := startUpload(t, installer(t, h), []map[string]any{{"path": "index.html", "content": "<h1>x</h1>"}})
			f.mu.Lock()
			head := f.head["yard/site"][0]
			f.lostAnswer = ""
			f.mu.Unlock()
			if isErr || !strings.Contains(text, head) {
				t.Fatalf("install: %s (head %s)", text, head)
			}
			a, err := h.g.AppByName(context.Background(), "acme")
			if err != nil {
				t.Fatal(err)
			}
			h.g.TemplateTick(context.Background())
			h.agentRuns(t, "add", "running", map[string]any{"placed": true, "hosts": []string{"www.d.example"}})
			h.ticksUntil(t, a.ID, runDone)

			f.mu.Lock()
			f.lostAnswer = mode
			f.mu.Unlock()
			text, isErr = callText(t, publisher(t, h), SitesUploadTool, map[string]any{"app": "acme", "files": []map[string]any{{"path": "index.html", "content": "<h1>y</h1>"}}})
			f.mu.Lock()
			defer f.mu.Unlock()
			var r UploadResult
			if isErr || json.Unmarshal([]byte(text), &r) != nil || r.Commit != f.head["yard/site"][0] || string(f.files["yard/site"]["index.html"]) != "<h1>y</h1>" {
				t.Fatalf("sites.upload: %s", text)
			}
		})
	}
}

// committedOnto counts only the commit asked for: the right message on
// top of the right parent.
func TestCommittedOnto(t *testing.T) {
	h, f := templateHarness(t)
	ctx := context.Background()
	c0, c1, c2, f1 := strings.Repeat("0", 40), strings.Repeat("c", 40), strings.Repeat("d", 40), strings.Repeat("f", 40)
	f.mu.Lock()
	f.repos["yard/x"] = "x"
	f.head["yard/x"] = [2]string{c2, "Uploaded by ai\n"}
	f.parents[c2] = c1
	f.head["yard/y"] = [2]string{f1, "Uploaded by ai"}
	f.parents[f1] = ""
	f.mu.Unlock()
	cases := []struct {
		repo, base, msg string
		ok              bool
	}{
		{"x", c1, "Uploaded by ai", true},
		{"x", c0, "Uploaded by ai", false}, // another parent
		{"x", c1, "Uploaded by someone", false},
		{"x", c2, "Uploaded by ai", false}, // nothing on top of base
		{"y", "", "Uploaded by ai", true},  // a first commit
		{"x", "", "Uploaded by ai", false}, // not a first commit
		{"z", "", "Uploaded by ai", false}, // no branch
	}
	for _, c := range cases {
		if _, ok := h.g.committedOnto(ctx, "k", "yard", c.repo, templates.SiteBranch, c.base, c.msg); ok != c.ok {
			t.Errorf("%+v: %v", c, ok)
		}
	}
}

// When Gitea refuses the upload's commit, the install is taken back: its
// app, and the repository the call made. The same name works again.
func TestInstallUploadFailureRemovesRepo(t *testing.T) {
	h, f := templateHarness(t)
	f.mu.Lock()
	f.failCommit = true
	f.mu.Unlock()
	ai := installer(t, h)
	text, isErr := startUpload(t, ai, []map[string]any{{"path": "index.html", "content": "x"}})
	if !isErr || !strings.Contains(text, "Gitea did not take the upload") {
		t.Fatalf("install: %s", text)
	}
	if _, err := h.g.AppByName(context.Background(), "acme"); !isNotFound(err) {
		t.Fatalf("the app is left: %v", err)
	}
	f.mu.Lock()
	if _, ok := f.repos["yard/site"]; ok || !slices.Equal(f.removed, []string{"yard/site"}) {
		f.mu.Unlock()
		t.Fatalf("repository left: %v", f.removed)
	}
	f.failCommit = false
	f.mu.Unlock()
	if text, isErr := startUpload(t, ai, []map[string]any{{"path": "index.html", "content": "x"}}); isErr {
		t.Fatalf("again: %s", text)
	}
}

// removeUploadRepo deletes only a repository with both this install's mark
// and the copying mark.
func TestRemoveUploadRepoOnlyOurs(t *testing.T) {
	h, f := templateHarness(t)
	id := strings.Repeat("a", 32)
	f.mu.Lock()
	f.repos["yard/ours"] = uploadDescription("website", id, true)
	f.repos["yard/done"] = uploadDescription("website", id, false)
	f.repos["yard/other"] = uploadDescription("website", strings.Repeat("b", 32), true)
	f.mu.Unlock()
	for _, name := range []string{"ours", "done", "other"} {
		h.g.removeUploadRepo(context.Background(), "k", &templates.RepoStep{Org: "yard", Name: name}, id)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(f.removed, []string{"yard/ours"}) {
		t.Fatalf("removed %v", f.removed)
	}
}

// While the install still runs, sites.upload and sites.publish are
// refused: their commit would race the install's own.
func TestSiteChangesWaitForTheInstall(t *testing.T) {
	h, _ := sitesHarness(t)
	if text, isErr := startUpload(t, installer(t, h), []map[string]any{{"path": "index.html", "content": "x"}}); isErr {
		t.Fatal(text)
	}
	pub := publisher(t, h)
	one := []map[string]any{{"path": "index.html", "content": "y"}}
	if text, isErr := callText(t, pub, SitesUploadTool, map[string]any{"app": "acme", "files": one}); !isErr || !strings.Contains(text, "still being set up") {
		t.Fatalf("sites.upload: %s", text)
	}
	if _, text, isErr := publish(t, pub, map[string]any{"name": "acme", "files": map[string]any{"index.html": "y"}}); !isErr || !strings.Contains(text, "still being set up") {
		t.Fatalf("sites.publish: %s", text)
	}
}

// A name that is a file in the site and a folder in the upload, or the
// other way round, is refused: Gitea cannot swap them in one commit.
func TestReplaceOpsRefusesSwaps(t *testing.T) {
	build := map[string]string{templates.DockerfileName: "d", ".dockerignore": "i"}
	for _, c := range []struct {
		files []upload.File
		tree  map[string]string
	}{
		{[]upload.File{{Path: "about/index.html", Content: "x"}}, map[string]string{"about": "f"}},
		{[]upload.File{{Path: "about", Content: "x"}}, map[string]string{"about/index.html": "f"}},
		{[]upload.File{{Path: "a/b", Content: "x"}}, map[string]string{"a/b/c/d.html": "f"}},
	} {
		set, err := upload.FromFiles(c.files)
		if err != nil {
			t.Fatal(err)
		}
		tree := map[string]string{}
		for k, v := range build {
			tree[k] = v
		}
		for k, v := range c.tree {
			tree[k] = v
		}
		if _, err := replaceOps(set, tree, "website", "starter"); err == nil || !strings.Contains(err.Error(), "cannot swap") {
			t.Errorf("%v over %v: %v", c.files, c.tree, err)
		}
	}
}

// The upload gate refuses after its wait when every slot is taken.
func TestUploadGateRefusesWhenFull(t *testing.T) {
	g := &uploadGate{wait: 20 * time.Millisecond}
	var dones []func()
	for range uploadSlots {
		done, err := g.take(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		dones = append(dones, done)
	}
	start := time.Now()
	_, err := g.take(context.Background())
	var qe *queueError
	if !errors.As(err, &qe) || qe.status != http.StatusServiceUnavailable || !strings.Contains(err.Error(), "other uploads") || time.Since(start) < g.wait {
		t.Fatalf("full: %v", err)
	}
	dones[0]()
	if _, err := g.take(context.Background()); err != nil {
		t.Fatalf("after one ended: %v", err)
	}
}

// The build files an upload lacks are found from Gitea's tree, never by
// reading a file; the Dockerfile in any case is the team's own.
func TestTreeFiles(t *testing.T) {
	h, f := templateHarness(t)
	f.mu.Lock()
	f.files["yard/t"] = map[string][]byte{"dockerfile": []byte("FROM x"), "deploy/a.yaml": []byte("a"), "img/x/y.png": []byte("p")}
	f.mu.Unlock()
	tf := h.g.treeFiles(context.Background(), "k", "yard", "t", "main")
	for p, want := range map[string]bool{
		templates.DockerfileName: true, "dockerfile": true, "deploy/a.yaml": true, "img/x/y.png": true,
		"deploy/b.yaml": false, ".dockerignore": false, "img/x": false, "nope/a.yaml": false, "deploy/A.yaml": false,
	} {
		if got, err := tf.has(p); err != nil || got != want {
			t.Errorf("%s: %v %v", p, got, err)
		}
	}
	calls, _ := h.g.Calls(context.Background(), CallFilter{Tool: "gitea.repo_get_contents", Limit: 10})
	if len(calls) != 0 {
		t.Fatalf("%d contents reads", len(calls))
	}
}

// A store's error answers 500 in plain words; a refusal keeps its own.
func TestAsServerError(t *testing.T) {
	var qe *queueError
	err := asServerError("the install could not be recorded", errors.New("database is locked: /data/x.db"))
	if !errors.As(err, &qe) || qe.status != http.StatusInternalServerError || strings.Contains(err.Error(), "/data") {
		t.Fatalf("%v", err)
	}
	ref := refuse(http.StatusConflict, "taken")
	if asServerError("x", ref) != ref {
		t.Fatal("a refusal was replaced")
	}
}
