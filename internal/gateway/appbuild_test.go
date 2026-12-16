package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// apps.get shows a site's newest build: a failed one with the end of its
// log, tokens taken out, and what to do; a key with apps:read only sees
// it, without builds:read.
func TestAppsGetShowsBuild(t *testing.T) {
	h, _, fb := siteHarness(t)
	fb.mu.Lock()
	fb.listed = model.BuildFailed
	fb.mu.Unlock()
	reader := appsSession(t, h, "apps:read")
	text, isErr := callText(t, reader, "apps.get", map[string]any{"name": "acme"})
	if isErr {
		t.Fatalf("apps.get: %s", text)
	}
	var v struct {
		Build *model.AppBuild `json:"build"`
	}
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatal(err)
	}
	b := v.Build
	if b == nil || b.ID != fakeBuildID || b.State != model.BuildFailed || b.Commit != fb.head() {
		t.Fatalf("build: %s", text)
	}
	if !strings.Contains(b.LogTail, "error: index.html: unexpected end") || strings.Contains(b.LogTail, "ghp_abcdef") || !strings.Contains(b.LogTail, "[redacted]") {
		t.Fatalf("log tail: %q", b.LogTail)
	}
	if !strings.Contains(b.Next, "this version is not live") || !strings.Contains(b.Next, fmt.Sprintf("builds.log (id %d)", fakeBuildID)) {
		t.Fatalf("next: %q", b.Next)
	}
	// message is for a person: one sentence, no tool names or ids.
	if b.Message != model.BuildWords(model.BuildFailed) || strings.Contains(b.Message, "builds.") || strings.Contains(b.Message, fmt.Sprint(fakeBuildID)) {
		t.Fatalf("message: %q", b.Message)
	}

	// apps.list reads no builds.
	text, _ = callText(t, reader, "apps.list", map[string]any{})
	if strings.Contains(text, `"build"`) {
		t.Fatalf("apps.list: %s", text)
	}
}

// apps.get's build.message is the words the build posted on its commit
// (its hatchyard/build status) when that status agrees with how the build
// ended; else plain words for its state, never a raw log line.
func TestAppsGetBuildMessageFromCommitStatus(t *testing.T) {
	h, f, fb := siteHarness(t)
	reader := appsSession(t, h, "apps:read")
	get := func() *model.AppBuild {
		t.Helper()
		text, isErr := callText(t, reader, "apps.get", map[string]any{"name": "acme"})
		if isErr {
			t.Fatalf("apps.get: %s", text)
		}
		var v struct {
			Build *model.AppBuild `json:"build"`
		}
		if err := json.Unmarshal([]byte(text), &v); err != nil || v.Build == nil {
			t.Fatalf("apps.get: %s", text)
		}
		return v.Build
	}
	set := func(listed, status, why string) {
		head := fb.head()
		fb.mu.Lock()
		fb.listed, fb.listedMsg = listed, "Finished: FAILURE"
		fb.mu.Unlock()
		f.mu.Lock()
		f.buildOf = map[string]string{head: status}
		f.buildWhy = map[string]string{head: why}
		f.mu.Unlock()
	}
	for _, c := range []struct {
		listed, status, why, want string
	}{
		{model.BuildFailed, "error", "Hatchyard could not finish building this version; the build will be looked at",
			"Hatchyard could not finish building this version; the build will be looked at."},
		{model.BuildSucceeded, "success", "A newer version replaced this one; it was not deployed",
			"A newer version replaced this one; it was not deployed."},
		{model.BuildSucceeded, "warning", "This version can go live; found 2 problems.", "This version can go live; found 2 problems."},
		// A status that says otherwise than the build is not taken.
		{model.BuildFailed, "success", "This version can go live; found 0 problems", model.BuildWords(model.BuildFailed)},
		// No words posted: plain words for the state.
		{model.BuildFailed, "failure", "", model.BuildWords(model.BuildFailed)},
	} {
		set(c.listed, c.status, c.why)
		b := get()
		if b.Message != c.want || strings.Contains(b.Message, "Finished:") {
			t.Errorf("%s/%s %q: message %q, want %q", c.listed, c.status, c.why, b.Message, c.want)
		}
	}
}

// An app made again under a removed app's name has the same repository:
// the builds from before it was made are the old app's, so apps.get shows
// no build until one of its own runs, never the old app's failure.
func TestAppsGetIgnoresBuildsFromBeforeTheApp(t *testing.T) {
	h, _, fb := siteHarness(t)
	a, err := h.g.AppByName(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	before := a.CreatedAt.Add(-24 * time.Hour)
	reader := appsSession(t, h, "apps:read")
	get := func() (*model.AppBuild, string) {
		t.Helper()
		text, isErr := callText(t, reader, "apps.get", map[string]any{"name": "acme"})
		if isErr {
			t.Fatalf("apps.get: %s", text)
		}
		var v struct {
			Build *model.AppBuild `json:"build"`
		}
		if err := json.Unmarshal([]byte(text), &v); err != nil {
			t.Fatal(err)
		}
		return v.Build, text
	}
	fb.mu.Lock()
	fb.listed, fb.listedAt = model.BuildFailed, before
	fb.jenkins = []any{map[string]any{"id": -40, "jenkins_build": 40, "repo": "yard/site", "commit": strings.Repeat("8", 40),
		"state": model.BuildFailed, "started_at": before.Add(time.Hour).UTC().Format(time.RFC3339Nano)}}
	fb.mu.Unlock()
	if b, text := get(); b != nil {
		t.Fatalf("an earlier app's build is shown: %s", text)
	}

	// A Jenkins build of the app itself is shown.
	fb.mu.Lock()
	fb.jenkins = []any{map[string]any{"id": -42, "jenkins_build": 42, "repo": "yard/site", "commit": strings.Repeat("7", 40),
		"state": model.BuildRunning, "started_at": time.Now().UTC().Format(time.RFC3339Nano)}}
	fb.mu.Unlock()
	if b, text := get(); b == nil || b.ID != -42 || b.State != model.BuildRunning {
		t.Fatalf("the app's own Jenkins build: %s", text)
	}

	// So is a build queue build of it, the newer of the two.
	fb.mu.Lock()
	fb.listedAt, fb.listed = time.Now().Add(time.Second), model.BuildSucceeded
	fb.mu.Unlock()
	if b, text := get(); b == nil || b.ID != fakeBuildID || b.State != model.BuildSucceeded {
		t.Fatalf("the app's own build: %s", text)
	}
}

// lastLogLines keeps the end of a log.
func TestLastLogLines(t *testing.T) {
	var lines []string
	for i := range 40 {
		lines = append(lines, fmt.Sprint("line ", i))
	}
	got := lastLogLines(strings.Join(lines, "\n")+"\n", model.AppBuildLogLines)
	if n := strings.Count(got, "\n") + 1; n != model.AppBuildLogLines || !strings.HasSuffix(got, "line 39") || !strings.HasPrefix(got, "line 10") {
		t.Fatalf("%d lines: %q", n, got)
	}
}

// sites.upload answers the build of the upload's commit; when none has
// started within seconds, state waiting and where to look.
func TestSitesUploadAnswersBuild(t *testing.T) {
	h, _, fb := siteHarness(t)
	pub := publisher(t, h)
	up := func(content string) UploadResult {
		t.Helper()
		text, isErr := callText(t, pub, SitesUploadTool, map[string]any{"app": "acme", "files": []map[string]any{{"path": "index.html", "content": content}}})
		if isErr {
			t.Fatalf("upload: %s", text)
		}
		var r UploadResult
		if err := json.Unmarshal([]byte(text), &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := up("<h1>One</h1>")
	if r.Build == nil || r.Build.ID != fakeBuildID || r.Build.State != model.BuildRunning || r.Build.Commit != r.Commit || !strings.Contains(r.Build.Next, "builds.wait") {
		t.Fatalf("build: %+v", r.Build)
	}

	fb.mu.Lock()
	fb.webhook = false
	fb.mu.Unlock()
	r = up("<h1>Two</h1>")
	if r.Build == nil || r.Build.State != model.BuildWaiting || r.Build.Commit != r.Commit || !strings.Contains(r.Build.Next, "apps.get (name acme)") {
		t.Fatalf("waiting: %+v", r.Build)
	}
}
