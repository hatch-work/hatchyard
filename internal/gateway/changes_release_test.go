package gateway

// The enforced change queue end to end: what it holds, and what its
// release puts live (design §2, §8).

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// putPolicy sends the team's change policy as the console does: admin 1,
// no windows, no freezes, not any time, unless edit says otherwise.
func putPolicy(t *testing.T, h apiHarness, v int, edit func(*model.ChangePolicy)) {
	t.Helper()
	p := model.ChangePolicy{Version: v, ContentHash: "h" + strconv.Itoa(v), TimeZone: "UTC", Windows: []model.ChangeWindow{}, Freezes: []model.ChangeFreeze{},
		Members: []model.ChangeMember{{Account: "1", Role: model.RoleAdmin}}}
	edit(&p)
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/change-policy", p); code != http.StatusOK {
		t.Fatalf("policy: %d %s", code, raw)
	}
}

// tickChanges moves the queue on once and waits for its releases.
func tickChanges(t *testing.T, g *Gateway) {
	t.Helper()
	g.changesTick(context.Background())
	if !g.WaitBackground(context.Background()) {
		t.Fatal("the releases did not end")
	}
}

func changeNow(t *testing.T, g *Gateway, n int64) model.Change {
	t.Helper()
	ch, err := g.store.Change(n)
	if err != nil {
		t.Fatal(err)
	}
	return ch
}

func approveAsOperator(t *testing.T, g *Gateway, n int64) model.Change {
	t.Helper()
	ch, err := g.ApproveChange(context.Background(), model.ChangeActor{Operator: true}, n, "ok")
	if err != nil {
		t.Fatal(err)
	}
	return ch
}

// releasedImages swaps in a fresh in-memory image releaser.
func releasedImages(h appsHarness) *fakeImages {
	im := &fakeImages{}
	h.g.SetImageReleaser(im)
	return im
}

// A developer's key publishes: the commit is built, but nothing goes live
// until an admin approves, and then only in the team's change window.
func TestDeveloperPublishWaitsForApprovalAndWindow(t *testing.T) {
	h, _, _ := siteHarness(t)
	images := releasedImages(h)
	clk := &fakeClock{t: time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)} // a Monday, before the window
	h.g.opts.Now = clk.Now
	putPolicy(t, h.apiHarness, 1, func(p *model.ChangePolicy) {
		p.Windows = []model.ChangeWindow{{Days: weekdays, Start: "09:00", End: "17:00"}}
	})
	dev := heldSession(t, h, "sites:publish", "gitea:write", "builds:build")
	ans, text, isErr := publish(t, dev, map[string]any{"name": "acme", "files": map[string]any{"index.html": "<h1>New</h1>"}})
	if isErr || ans.Done || ans.Change == 0 || ans.State != model.ChangeWaitingApproval || !strings.Contains(ans.Message, "keeps running the version before") {
		t.Fatalf("publish: %s", text)
	}
	if len(images.releases()) != 0 {
		t.Fatal("something went live before approval")
	}
	ch := approveAsOperator(t, h.g, ans.Change)
	if ch.State != model.ChangeScheduled || !ch.GoesLiveAt.Equal(time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("approved: %+v", ch)
	}
	tickChanges(t, h.g)
	if got := changeNow(t, h.g, ans.Change); got.State != model.ChangeScheduled || len(images.releases()) != 0 {
		t.Fatalf("went live outside the window: %+v", got)
	}
	clk.Add(time.Hour + time.Minute)
	tickChanges(t, h.g)
	got := changeNow(t, h.g, ans.Change)
	rel := images.releases()
	if got.State != model.ChangeLive || len(rel) != 1 || rel[0].Commit != ans.Commit || rel[0].Change != ans.Change || rel[0].App != "yard-site" {
		t.Fatalf("in the window: %+v %+v", got, rel)
	}
	if recs, err := h.g.store.Releases(got.AppID, got.Number); err != nil || len(recs) != 1 || recs[0].Digest == "" {
		t.Fatalf("releases recorded: %+v %v", recs, err)
	}
}

// An admin's key (acting as an admin) publishes under any time: approved
// at once, live before the answer.
func TestAdminPublishGoesLiveAtOnce(t *testing.T) {
	h, _, _ := siteHarness(t)
	images := releasedImages(h)
	admin := appsSession(t, h, "sites:publish", "gitea:write", "builds:build")
	ans, text, isErr := publish(t, admin, map[string]any{"name": "acme", "files": map[string]any{"index.html": "<h1>Now</h1>"}})
	if isErr || !ans.Done || ans.Change == 0 {
		t.Fatalf("publish: %s", text)
	}
	ch := changeNow(t, h.g, ans.Change)
	if ch.State != model.ChangeLive || ch.ApprovalNeeded || ch.RequestedBy.Mode != model.ChangeModeAdmin || len(images.releases()) != 1 {
		t.Fatalf("change %+v, releases %+v", ch, images.releases())
	}
}

// A publish whose change is going live, its release run by the queue's own
// tick rather than the publish, answers only once the change is live; past
// its deadline it answers with the change still going live.
func TestPublishWaitsForAReleaseRunningElsewhere(t *testing.T) {
	h, _, _ := siteHarness(t)
	releasedImages(h)
	dev := heldSession(t, h, "sites:publish", "gitea:write", "builds:build")
	ans, text, _ := publish(t, dev, map[string]any{"name": "acme", "files": map[string]any{"index.html": "<h1>Elsewhere</h1>"}})
	if ans.Change == 0 || ans.State != model.ChangeWaitingApproval {
		t.Fatalf("publish: %s", text)
	}
	// The queue has taken the change and its release is running.
	if err := h.g.store.Changes(func(tx *store.ChangeTx) error {
		cur, err := tx.Get(ans.Change)
		if err != nil {
			return err
		}
		goingLive(&cur, h.g.now())
		return tx.Update(cur, model.ChangeWaitingApproval)
	}); err != nil {
		t.Fatal(err)
	}
	past := siteAnswer{Change: ans.Change}
	if !h.g.followChange(context.Background(), &past, time.Now().Add(-time.Second), "abc") || past.State != model.ChangeGoingLive {
		t.Fatalf("past its deadline: %+v", past)
	}
	released := make(chan error, 1)
	go func() {
		time.Sleep(3 * changeWaitPoll)
		released <- h.g.store.Changes(func(tx *store.ChangeTx) error {
			cur, err := tx.Get(ans.Change)
			if err != nil {
				return err
			}
			return wentLive(tx, cur, h.g.now())
		})
	}()
	got := siteAnswer{Change: ans.Change}
	if !h.g.followChange(context.Background(), &got, time.Now().Add(time.Minute), "abc") || got.State != model.ChangeLive {
		t.Fatalf("answered before the release ended: %+v", got)
	}
	if err := <-released; err != nil {
		t.Fatal(err)
	}
}

// A freeze holds an approved change; nothing goes live until it ends.
func TestFreezeHoldsChanges(t *testing.T) {
	h, _, _ := siteHarness(t)
	images := releasedImages(h)
	clk := &fakeClock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)}
	h.g.opts.Now = clk.Now
	putPolicy(t, h.apiHarness, 1, func(p *model.ChangePolicy) {
		p.AnyTime = true
		p.Freezes = []model.ChangeFreeze{{ID: "x", From: "2026-12-14", To: "2026-12-16", Reason: "Year end"}}
	})
	dev := heldSession(t, h, "sites:publish", "gitea:write", "builds:build")
	ans, text, _ := publish(t, dev, map[string]any{"name": "acme", "files": map[string]any{"index.html": "<h1>Frozen</h1>"}})
	if ans.Change == 0 {
		t.Fatalf("publish: %s", text)
	}
	approveAsOperator(t, h.g, ans.Change)
	tickChanges(t, h.g)
	if got := changeNow(t, h.g, ans.Change); got.State != model.ChangeScheduled || len(images.releases()) != 0 {
		t.Fatalf("went live in a freeze: %+v", got)
	}
	clk.Add(3 * 24 * time.Hour)
	tickChanges(t, h.g)
	if got := changeNow(t, h.g, ans.Change); got.State != model.ChangeLive || len(images.releases()) != 1 {
		t.Fatalf("after the freeze: %+v", got)
	}
}

// A lock-down goes live during a freeze once approved; a removal waits
// the freeze out.
func TestLockdownBeatsAFreezeRemoveWaits(t *testing.T) {
	h := newChangesHarness(t)
	h.policy(t, 2, func(p *model.ChangePolicy) {
		p.AnyTime = true
		p.Freezes = []model.ChangeFreeze{{ID: "x", From: "2026-12-14", To: "2026-12-16", Reason: "Year end"}}
	})
	lock := h.request(t, dev3, "lockdown", "site", nil)
	if code, _, raw := h.decide(t, lock.Number, "approve", map[string]any{"acting": appr2}); code != http.StatusOK {
		t.Fatalf("approve: %d %s", code, raw)
	}
	h.tick(t)
	if v := h.get(t, lock.Number); v.Change.State != model.ChangeLive {
		t.Fatalf("lock-down in a freeze: %+v", v.Change)
	}
	remove := h.request(t, admin1, "remove", "shop", nil)
	h.tick(t)
	if v := h.get(t, remove.Number); v.Change.State != model.ChangeScheduled {
		t.Fatalf("removal in a freeze: %+v", v.Change)
	}
	h.clk.Add(3 * 24 * time.Hour)
	h.tick(t)
	if v := h.get(t, remove.Number); v.Change.State != model.ChangeLive {
		t.Fatalf("removal after the freeze: %+v", v.Change)
	}
}

// A rollback change puts an earlier live change's image back, pinned to
// its commit.
func TestRollbackPutsTheEarlierImageBack(t *testing.T) {
	h, _, _ := siteHarness(t)
	images := releasedImages(h)
	admin := appsSession(t, h, "sites:publish", "gitea:write", "builds:build")
	first, text, _ := publish(t, admin, map[string]any{"name": "acme", "files": map[string]any{"index.html": "<h1>One</h1>"}})
	if !first.Done {
		t.Fatalf("first: %s", text)
	}
	second, text, _ := publish(t, admin, map[string]any{"name": "acme", "files": map[string]any{"index.html": "<h1>Two</h1>"}})
	if !second.Done || second.Commit == first.Commit {
		t.Fatalf("second: %s", text)
	}
	back, _, err := h.g.RequestChange(context.Background(), model.ChangeActor{Operator: true}, "", model.ChangeOperatorClient,
		ChangeRequest{Kind: model.ChangeKindRollback, App: "acme", RollbackTo: first.Change, Summary: "Put the first version back"})
	if err != nil {
		t.Fatal(err)
	}
	tickChanges(t, h.g)
	rel := images.releases()
	if got := changeNow(t, h.g, back.Number); got.State != model.ChangeLive || len(rel) != 3 || rel[2].Commit != first.Commit || rel[2].Change != back.Number {
		t.Fatalf("rollback %+v, releases %+v", got, rel)
	}
	if got := changeNow(t, h.g, second.Change); got.State != model.ChangeRolledBack {
		t.Fatalf("the change rolled back: %+v", got)
	}
}

// ArgoCD's app_create and app_rollback are the release's only: an AI's
// call is refused, the change queue's own call goes through.
func TestArgoCDAppCreateIsTheReleasesOnly(t *testing.T) {
	h, _ := templateHarness(t)
	ai := appsSession(t, h, "argocd:read")
	text, isErr := callText(t, ai, "argocd.app_create", map[string]any{"name": "mine", "repo_url": "https://gitea.d.example/yard/mine.git",
		"path": "deploy", "namespace": "app-mine", "project": "mine", "source_repo": "yard/mine", "revision": strings.Repeat("a", 40)})
	if !isErr || !strings.Contains(text, "Only the change queue makes ArgoCD applications") {
		t.Fatalf("an AI made an application: %s", text)
	}
	ctx := context.Background()
	if _, err := h.g.runTool(ctx, "test", "argocd.app_create", map[string]any{"name": "mine"}); err == nil || !strings.Contains(err.Error(), "change queue") {
		t.Fatalf("in-process without the release: %v", err)
	}
	if _, err := h.g.runTool(withReleaseCap(ctx), "test", "argocd.app_create", map[string]any{"name": "mine", "revision": strings.Repeat("a", 40)}); err != nil {
		t.Fatalf("the release's own call: %v", err)
	}
}

// A settings save from a key that isn't acting as an admin is saved, but
// not handed to the agent to write into the Secret until its change is
// released.
func TestEnvSaveWaitsForItsChange(t *testing.T) {
	h := newEnvHarness(t)
	dev := heldSession(t, h.appsHarness, "env:write")
	text, isErr := callText(t, dev, EnvSetTool, map[string]any{"app": "acme", "base_version": 0, "set": map[string]any{"SITE_TITLE": map[string]any{"value": "Acme"}}})
	if isErr || !strings.Contains(text, `"done":false`) || !strings.Contains(text, `"state":"waiting_approval"`) {
		t.Fatalf("env.set: %s", text)
	}
	if got := h.agentWrites(t, true); got != nil {
		t.Fatalf("written before its change went live: %v", got)
	}
	list, err := h.g.ListChanges(context.Background(), ChangeQuery{})
	if err != nil || len(list.Changes) != 1 || list.Changes[0].Kind != model.ChangeKindSettings {
		t.Fatalf("changes %+v %v", list.Changes, err)
	}
	approveAsOperator(t, h.g, list.Changes[0].Number)
	tickChanges(t, h.g)
	if got := h.agentWrites(t, true); got["SITE_TITLE"] != "Acme" {
		t.Fatalf("after its change: %v", got)
	}
}

// The first start pins every application to the commit it runs and
// changes nothing else: no image is set (so no pod template changes and
// nothing restarts); a branch ahead of what runs waits in a code change.
func TestBaselineRestartsNothing(t *testing.T) {
	h, _, _ := siteHarness(t)
	images := &fakeImages{}
	running, ahead := strings.Repeat("1", 40), strings.Repeat("2", 40)
	digest := "sha256:" + strings.Repeat("e", 64)
	images.apps = []BaselineApp{
		{App: "yard-site", Repo: "yard/site", Target: "main", Running: running, Synced: true, Head: running,
			Images: []string{"registry.example.test/yard/site=registry.example.test/yard/site@" + digest}},
		{App: "yard-blog", Repo: "yard/blog", Target: "main", Running: running, Synced: true, Head: ahead},
	}
	if err := h.g.store.SetBaselineAt(time.Time{}); err != nil {
		t.Fatal(err)
	}
	h.g.SetImageReleaser(images)
	tickChanges(t, h.g)
	images.mu.Lock()
	pinned, released := append([]string(nil), images.pinned...), len(images.released)
	images.mu.Unlock()
	if released != 0 {
		t.Fatalf("the baseline set %d images", released)
	}
	if strings.Join(pinned, ",") != "yard-site@"+running+",yard-blog@"+running {
		t.Fatalf("pinned %v", pinned)
	}
	if at, _ := h.g.store.BaselineAt(); at.IsZero() {
		t.Fatal("the baseline is not marked done")
	}
	list, err := h.g.ListChanges(context.Background(), ChangeQuery{All: true})
	if err != nil {
		t.Fatal(err)
	}
	var live, waiting int
	for _, ch := range list.Changes {
		switch {
		case ch.Kind == model.ChangeKindBaseline && ch.State == model.ChangeLive:
			live++
		case ch.Kind == model.ChangeKindCode && ch.Commit == ahead && ch.State.Open() && ch.ApprovalNeeded:
			waiting++
		}
	}
	if live != 2 || waiting != 1 {
		t.Fatalf("baseline changes %d, waiting %d: %+v", live, waiting, list.Changes)
	}
	// Once only.
	tickChanges(t, h.g)
	images.mu.Lock()
	again := len(images.pinned)
	images.mu.Unlock()
	if again != 2 {
		t.Fatalf("pinned again: %d", again)
	}
}
