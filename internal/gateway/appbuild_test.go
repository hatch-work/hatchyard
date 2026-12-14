package gateway

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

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
