package builds

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/templates"
)

// A repository still being copied for an install gets its webhook but no
// first build: the install builds its main itself.
func TestHookKeeperLeavesACopyBeingMade(t *testing.T) {
	h := newHarness(t)
	h.svc.hooked = map[string]time.Time{}
	h.api.listDescription = "Copied from https://github.com/example/site for the website template (hatchyard-install:0123456789abcdef) " + templates.CopyingMarker
	if err := h.svc.syncHooks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(h.api.hooks) != 1 {
		t.Fatalf("hooks %v", h.api.hooks)
	}
	if list, _ := h.st.ListBuilds("yard/site", 10); len(list) != 0 {
		t.Fatalf("built a copy being made: %+v", list)
	}
}

// A push to a branch that is not the repository's default branch builds
// nothing, even when it is called master: a copied repository keeps its
// old default branch beside main.
func TestWebhookBuildsOnlyTheDefaultBranch(t *testing.T) {
	h := newHarness(t)
	good := h.secretFor("yard/site")
	ev := push("refs/heads/master", testCommit)
	ev["repository"].(map[string]any)["default_branch"] = "main"
	rec := h.deliver(h.svc.Handler(), "/hooks/builds/yard/site", good, "push", ev)
	if rec.Code != 202 || !strings.Contains(rec.Body.String(), "only pushes to the repository's default branch build") {
		t.Fatalf("master: %d %s", rec.Code, rec.Body)
	}
	if list, _ := h.st.ListBuilds("", 10); len(list) != 0 {
		t.Fatalf("queued %+v", list)
	}
	ev = push("refs/heads/main", testCommit)
	ev["repository"].(map[string]any)["default_branch"] = "main"
	if rec := h.deliver(h.svc.Handler(), "/hooks/builds/yard/site", good, "push", ev); rec.Code != 202 || strings.Contains(rec.Body.String(), "ignored") {
		t.Fatalf("main: %d %s", rec.Code, rec.Body)
	}
}
