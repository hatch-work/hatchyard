package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

func testBuild(commit string) model.Build {
	return model.Build{Repo: "yard/site", Commit: commit, Ref: "refs/heads/main", Trigger: model.TriggerPush}
}

func TestBuildQueueLifecycle(t *testing.T) {
	s := openTestStore(t)
	c1, c2 := strings.Repeat("a", 40), strings.Repeat("b", 40)
	id1, err := s.InsertBuild(testBuild(c1))
	if err != nil {
		t.Fatal(err)
	}
	// The same commit again, while open: one build.
	again, err := s.InsertBuild(testBuild(c1))
	if !errors.Is(err, ErrBuildOpen) || again != id1 {
		t.Fatalf("duplicate: %d %v", again, err)
	}
	id2, _ := s.InsertBuild(testBuild(c2))

	b, ok, err := s.ClaimBuild()
	if err != nil || !ok || b.ID != id1 || b.State != model.BuildRunning || b.StartedAt.IsZero() {
		t.Fatalf("claim: %+v %v %v", b, ok, err)
	}
	if err := s.PlanBuild(id1, "", "Dockerfile", ".", "img", "yard-site"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBuildPhase(id1, model.PhaseBuild, "qb-1-build-1", true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBuildLog(id1, "== clone ==\nok\n"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetBuild(id1)
	if !got.Planned || got.Phase != model.PhaseBuild || got.Job != "qb-1-build-1" || got.Attempts != 1 || got.App != "yard-site" {
		t.Fatalf("after plan and phase: %+v", got)
	}
	if log, _ := s.BuildLog(id1); log != "== clone ==\nok\n" {
		t.Fatalf("log %q", log)
	}
	running, _ := s.BuildsInState(model.BuildRunning)
	if len(running) != 1 || running[0].ID != id1 {
		t.Fatalf("running %+v", running)
	}

	// Cancel: the queued one at once, the running one by request.
	q, _ := s.CancelBuild(id2, "cancelled by test")
	if q.State != model.BuildCancelled || q.FinishedAt.IsZero() {
		t.Fatalf("queued cancel %+v", q)
	}
	r, _ := s.CancelBuild(id1, "x")
	if r.State != model.BuildRunning || !r.CancelRequested {
		t.Fatalf("running cancel %+v", r)
	}
	if ended, err := s.FinishBuild(id1, model.BuildCancelled, "stopped"); err != nil || !ended {
		t.Fatalf("finish: %v %v", ended, err)
	}
	if ended, _ := s.FinishBuild(id1, model.BuildSucceeded, "late"); ended {
		t.Fatal("a finished build was finished again")
	}
	if _, err := s.FinishBuild(id1, model.BuildRunning, ""); err == nil {
		t.Fatal("running is not a final state")
	}
	// Once ended, the same commit may be queued again.
	if _, err := s.InsertBuild(testBuild(c1)); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.ClaimBuild(); !ok {
		t.Fatal("the new build was not claimable")
	}
	if _, ok, _ := s.ClaimBuild(); ok {
		t.Fatal("claimed from an empty queue")
	}
	list, _ := s.ListBuilds("yard/site", 10)
	if len(list) != 3 || list[0].ID < list[2].ID {
		t.Fatalf("list %+v", list)
	}
	if n, _ := s.CountBuilds("yard/site"); n != 3 {
		t.Fatalf("count %d", n)
	}
	if forCommit, _ := s.BuildsForCommit("yard/site", c1); len(forCommit) != 2 {
		t.Fatalf("for commit %+v", forCommit)
	}
	if _, err := s.GetBuild(999); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestBuildLogBounded(t *testing.T) {
	s := openTestStore(t)
	id, _ := s.InsertBuild(testBuild(strings.Repeat("c", 40)))
	long := strings.Repeat("line of log\n", MaxBuildLog/6)
	if err := s.SetBuildLog(id, long+"the end\n"); err != nil {
		t.Fatal(err)
	}
	log, _ := s.BuildLog(id)
	if len(log) > MaxBuildLog || !strings.HasSuffix(log, "the end\n") || !strings.HasPrefix(log, "[the start of the log is cut]\nline of log\n") {
		t.Fatalf("log of %d bytes: %q...", len(log), log[:80])
	}
}

func TestPruneBuildsKeepsOpen(t *testing.T) {
	s := openTestStore(t)
	for i := 0; i < 5; i++ {
		id, _ := s.InsertBuild(testBuild(strings.Repeat(string(rune('a'+i)), 40)))
		if i < 4 {
			s.FinishBuild(id, model.BuildSucceeded, "")
		}
	}
	n, err := s.PruneBuilds(2)
	if err != nil || n != 2 {
		t.Fatalf("pruned %d %v", n, err)
	}
	list, _ := s.ListBuilds("", 10)
	if len(list) != 3 || list[0].State != model.BuildQueued {
		t.Fatalf("left %+v", list)
	}
}
