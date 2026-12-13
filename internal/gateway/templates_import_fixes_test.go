package gateway

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/templates"
)

// startOwn starts an install of the website template from ownSite and
// hands its cluster work to the agent; it returns the install's id.
func startOwn(t *testing.T, h appsHarness, inputs map[string]any) string {
	t.Helper()
	ctx := context.Background()
	ai := appsSession(t, h, "templates:deploy", "apps:read")
	if text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme", "inputs": inputs}); isErr {
		t.Fatalf("install: %s", text)
	}
	a, err := h.g.AppByName(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	h.g.TemplateTick(ctx)
	h.agentRuns(t, "add", "running", map[string]any{"placed": true})
	return a.ID
}

// After the copy, main is its default branch and the copying mark is off
// its description, so a propose-only key may not write to main.
func TestTemplatesInstallOwnRepoMainIsDefault(t *testing.T) {
	h, f := ownRepoHarness(t)
	f.sources[ownSite] = fakeSource{files: map[string]string{"index.html": "x"}, branch: "master"}
	installOwn(t, h, map[string]any{"source_repo": ownSite}, runDone)
	f.mu.Lock()
	def, desc, edits := f.defaults["yard/site"], f.repos["yard/site"], len(f.edits)
	migDesc := str(f.migrated[0], "description")
	f.mu.Unlock()
	if def != "main" || edits != 1 || strings.Contains(desc, templates.CopyingMarker) || !strings.Contains(migDesc, templates.CopyingMarker) {
		t.Fatalf("default %q, description %q (copied as %q), %d edits", def, desc, migDesc, edits)
	}
	proposer := appsSession(t, h, "gitea:propose")
	text, isErr := callText(t, proposer, "gitea.repo_change_files", map[string]any{"owner": "yard", "repo": "site",
		"body": map[string]any{"branch": "main", "files": []any{}, "message": "x"}})
	if !isErr || !strings.Contains(text, "may propose changes only") {
		t.Fatalf("propose-only write to main: %s", text)
	}
}

// When Gitea does not take the default branch, the step waits and tries
// again; the build-files commit is not made twice.
func TestTemplatesInstallOwnRepoRetriesTheDefaultBranch(t *testing.T) {
	h, f := ownRepoHarness(t)
	f.sources[ownSite] = fakeSource{files: map[string]string{"index.html": "x"}}
	f.editFails = true
	id := startOwn(t, h, map[string]any{"source_repo": ownSite})
	for range 10 {
		time.Sleep(2 * time.Millisecond)
		h.g.TemplateTick(context.Background())
	}
	run, _ := h.g.loadRun(id)
	if run.State != runRunning || !strings.Contains(run.Detail, "did not make main the default branch") {
		t.Fatalf("run: %+v", run)
	}
	f.mu.Lock()
	f.editFails = false
	f.mu.Unlock()
	h.ticksUntil(t, id, runDone)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.commits != 1 || f.defaults["yard/site"] != "main" {
		t.Fatalf("%d commits, default %q", f.commits, f.defaults["yard/site"])
	}
}

// A source whose own last commit carries the build-files message is not
// taken for the install's commit: the files are still added.
func TestTemplatesInstallOwnRepoDoesNotTrustTheSourcesMessage(t *testing.T) {
	h, f := ownRepoHarness(t)
	f.sources[ownSite] = fakeSource{files: map[string]string{"index.html": "x"}}
	id := startOwn(t, h, map[string]any{"source_repo": ownSite})
	// The copy lands with a head whose message looks like the install's.
	for range 40 {
		time.Sleep(2 * time.Millisecond)
		f.mu.Lock()
		if _, ok := f.repos["yard/site"]; ok && f.commits == 0 {
			f.head["yard/site"] = [2]string{strings.Repeat("a", 40), "Build files from the website template: Dockerfile"}
		}
		f.mu.Unlock()
		h.g.TemplateTick(context.Background())
		if run, _ := h.g.loadRun(id); run.State != runRunning {
			break
		}
	}
	h.ticksUntil(t, id, runDone)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.commits != 1 || f.files["yard/site"]["Dockerfile"] == nil {
		t.Fatalf("%d commits, files %v", f.commits, f.files["yard/site"])
	}
}

// main changed by someone else between the copy and the build files: the
// install stops rather than take that commit for its own.
func TestTemplatesInstallOwnRepoMainChangedUnderneath(t *testing.T) {
	h, f := ownRepoHarness(t)
	f.sources[ownSite] = fakeSource{files: map[string]string{"index.html": "x"}}
	run := &templateRun{App: strings.Repeat("ab", 16), Key: "k", Plan: &templates.Plan{Template: "website"}}
	rs := &templates.RepoStep{Org: "yard", Name: "site", Starter: "starter", Import: ownSite}
	f.mu.Lock()
	f.repos["yard/site"] = "x"
	f.files["yard/site"] = map[string][]byte{}
	f.head["yard/site"] = [2]string{strings.Repeat("c", 40), "Build files from the website template: Dockerfile"}
	f.parents[strings.Repeat("c", 40)] = strings.Repeat("d", 40)
	f.mu.Unlock()
	sp := &templateStep{Ref: "files:" + strings.Repeat("a", 40)}
	res := h.g.addImportFiles(context.Background(), run, sp, rs, "main", strings.Repeat("a", 40))
	if res.state != runFailed || !strings.Contains(res.detail, "changed while the install was adding its build files") {
		t.Fatalf("result: %+v", res)
	}
	// Its own commit, on the copied head, is found again.
	f.mu.Lock()
	f.parents[strings.Repeat("c", 40)] = strings.Repeat("a", 40)
	f.mu.Unlock()
	if res := h.g.addImportFiles(context.Background(), run, sp, rs, "main", strings.Repeat("a", 40)); res.state != runDone || res.ref != strings.Repeat("c", 40) {
		t.Fatalf("resume: %+v", res)
	}
}

// The copy runs outside the runner's turn: a tick returns while it runs.
// A copy Gitea is still making after a restart is waited for, and one that
// went missing after it was made is copied again.
func TestTemplatesInstallOwnRepoCopyInTheBackground(t *testing.T) {
	h, f := ownRepoHarness(t)
	f.sources[ownSite] = fakeSource{files: map[string]string{"index.html": "x"}}
	f.copyGate = make(chan struct{})
	id := startOwn(t, h, map[string]any{"source_repo": ownSite})
	done := make(chan struct{})
	go func() { h.g.TemplateTick(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a tick waited for the copy")
	}
	run, _ := h.g.loadRun(id)
	if !strings.Contains(run.Detail, "Copying "+ownSite) {
		t.Fatalf("run: %+v", run)
	}
	// The gateway restarts; Gitea has the copy, not finished.
	h.g.forgetCopy(id)
	f.mu.Lock()
	f.repos["yard/site"] = importDescription(ownSite, "website", id, true)
	f.files["yard/site"] = map[string][]byte{}
	f.head["yard/site"] = [2]string{strings.Repeat("a", 40), "Their last commit"}
	f.empty["yard/site"] = true
	f.mu.Unlock()
	h.g.TemplateTick(context.Background())
	if run, _ = h.g.loadRun(id); !strings.Contains(run.Detail, "still copying") {
		t.Fatalf("run: %+v", run)
	}
	// It disappears: copied again, this time for real.
	f.mu.Lock()
	delete(f.repos, "yard/site")
	delete(f.empty, "yard/site")
	f.mu.Unlock()
	close(f.copyGate)
	h.ticksUntil(t, id, runDone)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.files["yard/site"]["index.html"] == nil || f.files["yard/site"]["Dockerfile"] == nil {
		t.Fatalf("files: %v", f.files["yard/site"])
	}
}

// A copy deleted after it was made is copied again, not left failed.
func TestTemplatesInstallOwnRepoCopiesAgainWhenGone(t *testing.T) {
	h, f := ownRepoHarness(t)
	f.sources[ownSite] = fakeSource{files: map[string]string{"index.html": "x"}}
	run := &templateRun{App: strings.Repeat("ab", 16), Key: "k", Plan: &templates.Plan{Template: "website"}}
	rs := &templates.RepoStep{Org: "yard", Name: "site", Starter: "starter", Import: ownSite}
	for _, ref := range []string{"imported", "files:" + strings.Repeat("a", 40)} {
		res := h.g.stepImportRepo(context.Background(), run, &templateStep{Ref: ref}, rs)
		if res.state != runRunning || res.ref != "" || !strings.Contains(res.detail, "copying "+ownSite+" again") {
			t.Fatalf("%s: %+v", ref, res)
		}
	}
}

// A name that cannot be looked up for a moment does not stop the install.
func TestTemplatesInstallOwnRepoRetriesALookup(t *testing.T) {
	h, f := ownRepoHarness(t)
	f.sources[ownSite] = fakeSource{files: map[string]string{"index.html": "x"}}
	var calls atomic.Int32
	h.g.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
		if calls.Add(1) == 2 { // the install's own check passes; the step's first fails
			return nil, errors.New("temporary failure in name resolution")
		}
		return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
	}
	id := startOwn(t, h, map[string]any{"source_repo": ownSite})
	h.g.TemplateTick(context.Background())
	run, _ := h.g.loadRun(id)
	if run.State != runRunning || !strings.Contains(run.Detail, "could not be looked up just now") {
		t.Fatalf("run: %+v", run)
	}
	h.ticksUntil(t, id, runDone)
}

// The install is done only when ArgoCD runs a build of main: a build of
// something else (the copy's old default branch) does not count.
func TestTemplatesInstallOwnRepoWaitsForMainsBuild(t *testing.T) {
	h, f := ownRepoHarness(t)
	f.sources[ownSite] = fakeSource{files: map[string]string{"index.html": "x"}}
	f.deployed = strings.Repeat("9", 40)
	id := startOwn(t, h, map[string]any{"source_repo": ownSite})
	for range 30 {
		time.Sleep(2 * time.Millisecond)
		h.g.TemplateTick(context.Background())
	}
	run, _ := h.g.loadRun(id)
	if run.State != runRunning || !strings.Contains(run.Detail, "Waiting for ArgoCD to run the new version") {
		t.Fatalf("run: %+v", run)
	}
	f.mu.Lock()
	f.deployed = ""
	f.mu.Unlock()
	h.ticksUntil(t, id, runDone)
}
