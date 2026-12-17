package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/registrygc"
)

// openChange inserts an open change of app as given and returns its number.
func (h *imageGCHarness) openChange(t *testing.T, ch model.Change) int64 {
	t.Helper()
	ch.Summary, ch.Risk, ch.ClientID = "A change.", model.ChangeRiskUnknown, model.ChangePushClient
	ch.RequestedBy, ch.ApproverSet, ch.OpenedAt = model.ChangeActor{Role: model.ChangeRequesterUnknown}, model.ChangeApproversAny, h.g.now()
	ch.Candidates = []model.ChangeCandidate{}
	if err := h.g.store.Changes(func(tx *store.ChangeTx) error { return tx.Insert(&ch) }); err != nil {
		t.Fatal(err)
	}
	return ch.Number
}

// finishedBuild records a build of repo at commit that pushed digest.
func (h *imageGCHarness) finishedBuild(t *testing.T, repo, commit, digest string) int64 {
	t.Helper()
	id, err := h.g.store.InsertBuild(model.Build{Repo: repo, Commit: commit, Image: img(repo) + ":" + commit, Trigger: model.TriggerPush})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.store.SetBuildDigest(id, digest); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.store.FinishBuild(id, model.BuildSucceeded, "built"); err != nil {
		t.Fatal(err)
	}
	return id
}

// A rollback waiting to go live keeps what it puts back, however old.
func TestImageCleanupKeepsRollbackTarget(t *testing.T) {
	h := newImageGCHarness(t)
	site := h.app(t, "site", "running", false)
	start := h.g.now()
	for i := 1; i <= 7; i++ {
		h.reg.push("yard/site", "c"+string(rune('0'+i)), dgst(i))
		h.release(t, site.ID, "yard/site", int64(i), "c"+string(rune('0'+i)), dgst(i), start.Add(time.Duration(i)*time.Hour))
	}
	h.openChange(t, model.Change{Kind: model.ChangeKindRollback, State: model.ChangeScheduled, AppID: site.ID, AppName: site.Name, RollbackOf: 1})
	h.clean(t)
	h.advance(registrygc.Grace + time.Hour)
	h.clean(t)
	if !h.reg.has("yard/site", dgst(1)) {
		t.Fatal("the image a waiting rollback puts back was deleted")
	}
	if h.reg.has("yard/site", dgst(2)) {
		t.Fatal("an image nothing needs stayed")
	}
}

// A template install waiting for approval names no image until it goes
// live: its app's newest build stays.
func TestImageCleanupKeepsWaitingInstallBuild(t *testing.T) {
	h := newImageGCHarness(t)
	tpl := h.app(t, "tpl", "running", false)
	h.reg.push("yard/tpl", "old", dgst(60))
	h.release(t, tpl.ID, "yard/tpl", 1, "old", dgst(60), h.g.now())
	h.reg.push("yard/tpl", "mid", dgst(61)) // built, never released, not the newest
	h.reg.push("yard/tpl", "cb", dgst(62))
	h.finishedBuild(t, "yard/tpl", "cb", dgst(62))
	h.openChange(t, model.Change{Kind: model.ChangeKindInstall, State: model.ChangeWaitingApproval, AppID: tpl.ID, AppName: tpl.Name, Repo: "yard/tpl",
		Release: model.ChangeRelease{TemplateRun: true}.Raw()})
	h.clean(t)
	h.advance(registrygc.Grace + time.Hour)
	h.clean(t)
	if !h.reg.has("yard/tpl", dgst(62)) {
		t.Fatal("the build a waiting install deploys was deleted")
	}
	if !h.reg.has("yard/tpl", dgst(60)) {
		t.Fatal("the live release was deleted")
	}
	if h.reg.has("yard/tpl", dgst(61)) {
		t.Fatal("an older unreleased build stayed")
	}
}

// A purge keeps the grace period for an image that came after the app was
// removed (a build on its way), and deletes what was there before.
func TestImageCleanupPurgeKeepsLatePush(t *testing.T) {
	h := newImageGCHarness(t)
	ctx := context.Background()
	gone := h.app(t, "gone", "running", false)
	h.reg.push("yard/gone", "g1", dgst(30))
	h.release(t, gone.ID, "yard/gone", 1, "g1", dgst(30), h.g.now())
	h.clean(t)
	h.advance(time.Hour)
	if _, err := h.g.ReportApp(ctx, "agent", gone.ID, AppStatus{State: "removed", Hosts: []string{}, Purged: true}); err != nil {
		t.Fatal(err)
	}
	h.reg.push("yard/gone", "late", dgst(31)) // pushed as the app goes
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	h.g.WaitBackground(wctx)
	if _, err := h.g.CleanImages(ctx, true); err != nil {
		t.Fatal(err)
	}
	if h.reg.has("yard/gone", dgst(30)) {
		t.Fatal("the purged app's image stayed")
	}
	if !h.reg.has("yard/gone", dgst(31)) {
		t.Fatal("an image pushed after the purge was deleted at once")
	}
}

// What must stay is read again right before deleting: an image a
// workload came to name meanwhile stays.
func TestImageCleanupRereadsBeforeDeleting(t *testing.T) {
	h := newImageGCHarness(t)
	site := h.app(t, "site", "running", false)
	h.reg.push("yard/site", "c1", dgst(1))
	h.reg.push("yard/site", "c2", dgst(2))
	h.release(t, site.ID, "yard/site", 2, "c2", dgst(2), h.g.now())
	h.clean(t)
	h.advance(registrygc.Grace + time.Hour)
	h.mu.Lock()
	base := h.looks
	h.onLook = func(n int) {
		if n == base+2 { // the second look of the next cleanup
			h.inUse = append(h.inUse, img("yard/site")+"@"+dgst(1))
		}
	}
	h.mu.Unlock()
	h.clean(t)
	if !h.reg.has("yard/site", dgst(1)) {
		t.Fatal("an image that came into use during the cleanup was deleted")
	}
}

// A build whose image the cleanup deleted is never offered to a change:
// the change fails and says to build again.
func TestBuildEndedImageGone(t *testing.T) {
	h := newImageGCHarness(t)
	site := h.app(t, "site", "running", false)
	const commit = "0123456789abcdef0123456789abcdef01234567"
	n := h.openChange(t, model.Change{Kind: model.ChangeKindCode, State: model.ChangeBuilding, AppID: site.ID, AppName: site.Name, Repo: "yard/site", Commit: commit})
	h.finishedBuild(t, "yard/site", commit, dgst(70)) // not in the registry
	if err := h.g.BuildEnded(context.Background(), "yard/site", commit); err != nil {
		t.Fatal(err)
	}
	ch, err := h.g.store.Change(n)
	if err != nil {
		t.Fatal(err)
	}
	if ch.State != model.ChangeFailed || !strings.Contains(ch.StateReason, "image cleanup") || len(ch.Candidates) != 0 {
		t.Fatalf("change %s %q %v", ch.State, ch.StateReason, ch.Candidates)
	}
}

// A release with no digest and no commit says nothing of a version: it
// keeps its image by name and takes no place among the newest.
func TestImageCleanupReleaseWithoutVersion(t *testing.T) {
	h := newImageGCHarness(t)
	site := h.app(t, "site", "running", false)
	start := h.g.now()
	h.reg.push("yard/site", "c1", dgst(1))
	h.release(t, site.ID, "yard/site", 1, "c1", dgst(1), start)
	h.reg.push("yard/site", "latest", dgst(2))
	for i := 2; i <= 7; i++ {
		if err := h.g.store.PutReleases([]model.ReleaseRecord{{AppID: site.ID, Change: int64(i), Image: img("yard/site"), At: start.Add(time.Duration(i) * time.Hour)}}); err != nil {
			t.Fatal(err)
		}
	}
	h.clean(t)
	h.advance(registrygc.Grace + time.Hour)
	h.clean(t)
	if !h.reg.has("yard/site", dgst(1)) || !h.reg.has("yard/site", dgst(2)) {
		t.Fatalf("left %v", h.reg.repos["yard/site"])
	}
}

// Releases are ordered by time, not by the text of their times: one at a
// whole second sorts before one half a second later.
func TestAllReleasesByTime(t *testing.T) {
	h := newImageGCHarness(t)
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	for i, d := range []time.Duration{0, 500 * time.Millisecond} {
		if err := h.g.store.PutReleases([]model.ReleaseRecord{{AppID: "a", Change: int64(i + 1), Commit: "c", At: at.Add(d)}}); err != nil {
			t.Fatal(err)
		}
	}
	all, err := h.g.store.AllReleases()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[0].Change != 2 {
		t.Fatalf("newest first: %+v", all)
	}
}
