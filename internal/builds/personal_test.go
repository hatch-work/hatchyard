package builds

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// A member's personal repository never builds: a signed push webhook from
// one starts nothing, and neither does builds.start, a queued push or a
// build row that names one. The organisation's repositories, in any
// casing, still build.
func TestPersonalRepositoryNeverBuilds(t *testing.T) {
	h := newHarness(t)
	main := push("refs/heads/main", testCommit)
	const want = "Only repositories in the yard organisation are built and put online; alice/notes is a personal repository."
	for _, repo := range []string{"alice/notes", "hatchyard-admin/notes"} {
		rec := h.deliver(h.svc.Handler(), "/hooks/builds/"+repo, h.secretFor(repo), "push", main)
		if rec.Code != 403 || !strings.Contains(rec.Body.String(), "is a personal repository") {
			t.Fatalf("%s webhook: %d %s", repo, rec.Code, rec.Body)
		}
	}
	rec := h.deliver(h.svc.Handler(), "/hooks/builds/alice/notes", h.secretFor("alice/notes"), "push", main)
	if !strings.Contains(rec.Body.String(), want) {
		t.Fatalf("refusal %q", rec.Body)
	}
	if _, err := h.svc.toolStart(context.Background(), json.RawMessage(`{"repo":"alice/notes"}`)); err == nil || err.Error() != want {
		t.Fatalf("builds.start: %v", err)
	}
	if id, why := h.svc.queuePush(context.Background(), "Alice/notes", "refs/heads/main", testCommit); id != 0 || !strings.Contains(why, "personal repository") {
		t.Fatalf("queuePush: %d %q", id, why)
	}
	if list, _ := h.st.ListBuilds("", 10); len(list) != 0 {
		t.Fatalf("queued %+v", list)
	}
	// A build row that somehow names one fails before anything runs.
	r := &runner{s: h.svc, b: model.Build{ID: 1, Repo: "alice/notes", Commit: testCommit}}
	if err := r.do(context.Background()); err == nil || !strings.Contains(err.Error(), "personal repository") {
		t.Fatalf("run: %v", err)
	}
	if len(h.kc.jobsOfRole("image-build")) != 0 {
		t.Fatal("a Job ran")
	}
	// The organisation, in another casing, still queues.
	if _, why := h.svc.queuePush(context.Background(), "YARD/site", "refs/heads/main", testCommit); why != "" {
		t.Fatalf("yard: %q", why)
	}
}
