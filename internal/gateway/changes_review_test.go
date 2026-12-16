package gateway

// The change queue's review fixes: who counts as the operator, the first
// start's pinning, rollbacks, held requests, secrets, pushers, pipeline
// reports and the answer contract.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// A context with no key is never the operator: it is Hatchyard itself,
// which has no free rein and never approves.
func TestNoCallerIsNeverTheOperator(t *testing.T) {
	h := newChangesHarness(t)
	pol, err := h.g.ChangePolicy()
	if err != nil {
		t.Fatal(err)
	}
	a, client := h.g.changeCaller(context.Background(), "site", pol)
	if a.Operator || !a.System || client != model.ChangeGatewayClient || freeRein(a, pol) {
		t.Fatalf("no caller: %+v %q", a, client)
	}
	if err := approvalRight(a, model.Change{}, pol); err == nil {
		t.Fatal("Hatchyard itself may approve")
	}
	if !h.g.callerHeld(context.Background()) {
		t.Fatal("a call without a caller is not held")
	}
	if a, _ := h.g.changeCaller(asOperator(context.Background()), "site", pol); !a.Operator {
		t.Fatalf("an explicit operator: %+v", a)
	}
	if h.g.isOperatorCall(context.Background()) {
		t.Fatal("no caller may make the operator's emergency rollback")
	}
}

// baselineHarness is a site harness whose first start has not run, with
// the fake image releaser's apps.
func baselineHarness(t *testing.T, apps ...BaselineApp) (appsHarness, *fakeImages) {
	t.Helper()
	h, _, _ := siteHarness(t)
	images := &fakeImages{apps: apps}
	if err := h.g.store.SetBaselineAt(time.Time{}); err != nil {
		t.Fatal(err)
	}
	h.g.SetImageReleaser(images)
	return h, images
}

// The first start with a branch ahead of what runs: the head waits for a
// person's approval, opened as Hatchyard itself, and nothing goes live
// even when the team's rules let changes go live at any time.
func TestBaselineHeadAheadWaitsEvenAnyTime(t *testing.T) {
	running, ahead := strings.Repeat("1", 40), strings.Repeat("2", 40)
	h, images := baselineHarness(t, BaselineApp{App: "yard-blog", Repo: "yard/blog", Target: "main", Running: running, Synced: true, Head: ahead})
	putPolicy(t, h.apiHarness, 1, func(p *model.ChangePolicy) { p.AnyTime = true })
	tickChanges(t, h.g)
	_ = h.g.OfferCandidates(context.Background(), "yard/blog", ahead, []model.ChangeCandidate{{Image: "registry.example.test/yard/blog",
		Digest: "sha256:" + strings.Repeat("d", 64), Scan: model.ChangeScanPassed}})
	tickChanges(t, h.g)
	tickChanges(t, h.g)
	list, err := h.g.ListChanges(context.Background(), ChangeQuery{All: true})
	if err != nil {
		t.Fatal(err)
	}
	var head *model.Change
	for i, ch := range list.Changes {
		if ch.Commit == ahead {
			head = &list.Changes[i]
		}
	}
	if head == nil || head.State != model.ChangeWaitingApproval || !head.ApprovalNeeded || !head.RequestedBy.System || head.RequestedBy.Operator {
		t.Fatalf("the head's change: %+v", head)
	}
	if n := len(images.releases()); n != 0 {
		t.Fatalf("%d images went live without approval", n)
	}
}

// The pinning records each application's outcome: pinned, skipped with a
// plain reason, failed and tried again. Pinned and skipped apps are not
// run again; a never-deployed app is not pinned.
func TestBaselineOutcomes(t *testing.T) {
	running, head := strings.Repeat("1", 40), strings.Repeat("3", 40)
	h, images := baselineHarness(t,
		BaselineApp{App: "yard-site", Repo: "yard/site", Target: "main", Running: running, Synced: true, Head: running},
		BaselineApp{App: "yard-chart", Repo: "yard/chart", Skip: "it deploys a Helm chart, which takes no image from a build"},
		BaselineApp{App: "yard-new", Repo: "yard/new", Target: "main", Head: head},
		BaselineApp{App: "yard-odd-name", Repo: "yard/site", Target: "main", Running: running, Head: running},
	)
	tickChanges(t, h.g)
	rep, err := h.g.BaselineReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]model.BaselineOutcome{}
	for _, o := range rep.Apps {
		got[o.App] = o
	}
	if !rep.Done || got["yard-site"].Outcome != model.BaselinePinned || got["yard-chart"].Outcome != model.BaselineSkipped ||
		!strings.Contains(got["yard-chart"].Reason, "Helm") || got["yard-new"].Outcome != model.BaselineSkipped ||
		got["yard-odd-name"].Outcome != model.BaselineSkipped {
		t.Fatalf("outcomes: %+v", rep)
	}
	images.mu.Lock()
	pinned := strings.Join(images.pinned, ",")
	images.mu.Unlock()
	if strings.Contains(pinned, "yard-new") {
		t.Fatalf("a never-deployed app was pinned: %s", pinned)
	}
	// The route, for the operator.
	code, _, raw := h.do(t, h.operator, "GET", "/api/changes/baseline", nil)
	if code != http.StatusOK || !strings.Contains(raw, `"yard-chart"`) {
		t.Fatalf("GET baseline: %d %s", code, raw)
	}
}

// A pin is made only while the app still runs the commit read: one that
// deployed again meanwhile fails for now and is tried again; the outcome
// says so.
func TestBaselinePinRetriesWhenTheAppMoved(t *testing.T) {
	running := strings.Repeat("1", 40)
	h, images := baselineHarness(t, BaselineApp{App: "yard-site", Repo: "yard/site", Target: "main", Running: running, Head: running})
	images.moved = true
	tickChanges(t, h.g)
	if at, _ := h.g.store.BaselineAt(); !at.IsZero() {
		t.Fatal("marked done with an app that moved")
	}
	rep, _ := h.g.BaselineReport(context.Background())
	if len(rep.Apps) != 1 || rep.Apps[0].Outcome != model.BaselineFailed || !strings.Contains(rep.Apps[0].Reason, "deployed another commit") {
		t.Fatalf("outcome: %+v", rep.Apps)
	}
	images.mu.Lock()
	images.moved = false
	images.mu.Unlock()
	h.g.chg.baselineNext = time.Time{}
	tickChanges(t, h.g)
	if at, _ := h.g.store.BaselineAt(); at.IsZero() {
		t.Fatal("not done on the retry")
	}
}

// A rollback to the first start's baseline puts its image back by digest
// when it ran one, and removes the override when it ran its manifests'
// own image.
func TestRollbackToBaselineRestoresImages(t *testing.T) {
	running := strings.Repeat("1", 40)
	digest := "sha256:" + strings.Repeat("e", 64)
	img, _ := templates.PipelineImage("yard", "site", "")
	h, images := baselineHarness(t,
		BaselineApp{App: "yard-site", Repo: "yard/site", Target: running, Running: running, Head: running, Deployed: []string{img + "=" + img + "@" + digest}})
	tickChanges(t, h.g)
	admin := appsSession(t, h, "sites:publish", "gitea:write", "builds:build")
	if ans, text, _ := publish(t, admin, map[string]any{"name": "acme", "files": map[string]any{"index.html": "<h1>New</h1>"}}); !ans.Done {
		t.Fatalf("publish: %s", text)
	}
	a, _ := h.g.AppByName(context.Background(), "acme")
	list, _ := h.g.ListChanges(context.Background(), ChangeQuery{All: true, App: "acme"})
	var base int64
	for _, ch := range list.Changes {
		if ch.Kind == model.ChangeKindBaseline {
			base = ch.Number
		}
	}
	if base == 0 {
		t.Fatalf("no baseline change for acme (%s): %+v", a.ID, list.Changes)
	}
	back, _, err := h.g.RequestChange(context.Background(), model.OperatorActor(), "", model.ChangeOperatorClient,
		ChangeRequest{Kind: model.ChangeKindRollback, App: "acme", RollbackTo: base, Summary: "Back to what ran"})
	if err != nil {
		t.Fatal(err)
	}
	tickChanges(t, h.g)
	rel := images.releases()
	last := rel[len(rel)-1]
	if got := changeNow(t, h.g, back.Number); got.State != model.ChangeLive || last.Commit != running || last.Digest != digest || last.App != "yard-site" {
		t.Fatalf("rollback %+v, last release %+v", got, last)
	}
}

// When ArgoCD takes the image but doesn't start the sync, the change is
// live with its release recorded, and the sync is started again.
func TestSyncPendingIsLiveAndRetried(t *testing.T) {
	h, _, _ := siteHarness(t)
	images := releasedImages(h)
	images.syncFails = true
	admin := appsSession(t, h, "sites:publish", "gitea:write", "builds:build")
	ans, text, _ := publish(t, admin, map[string]any{"name": "acme", "files": map[string]any{"index.html": "<h1>Later</h1>"}})
	if ans.Change == 0 {
		t.Fatalf("publish: %s", text)
	}
	ch := changeNow(t, h.g, ans.Change)
	recs, _ := h.g.store.Releases(ch.AppID, ch.Number)
	if ch.State != model.ChangeLive || len(recs) != 1 || !recs[0].SyncPending {
		t.Fatalf("change %+v, releases %+v", ch, recs)
	}
	tickChanges(t, h.g)
	images.mu.Lock()
	synced := len(images.synced)
	images.mu.Unlock()
	if pending, _ := h.g.store.SyncPendingReleases(); synced == 0 || len(pending) != 0 {
		t.Fatalf("synced %d, still pending %+v", synced, pending)
	}
}

// Settings changes replace each other only for the same component; a
// secret setting is a group of its own.
func TestSettingsSupersedeWithinComponent(t *testing.T) {
	env := func(comp string) model.Change {
		return model.Change{Kind: model.ChangeKindSettings, Release: model.ChangeRelease{EnvComponent: comp, EnvVersion: 2}.Raw()}
	}
	secret := model.Change{Kind: model.ChangeKindSettings, Release: model.ChangeRelease{Secret: "settings.admin_password"}.Raw()}
	if model.SupersedeGroup(env("web")) == model.SupersedeGroup(env("worker")) {
		t.Fatal("two components' settings share a group")
	}
	if model.SupersedeGroup(env("web")) == model.SupersedeGroup(secret) {
		t.Fatal("a secret setting and an env save share a group")
	}
	if web, again := env("web"), env("web"); model.SupersedeGroup(web) != model.SupersedeGroup(again) {
		t.Fatal("one component's saves don't share a group")
	}
}

// A held request blocks no other request for its app; when it is released
// after a newer one is waiting, it ends with a plain reason.
func TestHeldRequestBlocksNothing(t *testing.T) {
	h := newAppsHarness(t)
	now := time.Now().UTC()
	held := model.InstallRequest{ID: randomHex(16), Nonce: randomHex(16), Kind: "recipe", Action: "upgrade", App: "app1", State: model.InstallHeld,
		ChangeID: 7, CreatedAt: now, UpdatedAt: now}
	if err := h.g.store.InsertInstallRequest(held); err != nil {
		t.Fatal(err)
	}
	other := model.InstallRequest{ID: randomHex(16), Nonce: randomHex(16), Kind: "recipe", Action: "upgrade", App: "app1", State: "pending", CreatedAt: now, UpdatedAt: now}
	if err := h.g.store.InsertInstallRequest(other); err != nil {
		t.Fatalf("a held request blocked another: %v", err)
	}
	// Handing it on while the other waits: busy, and it stays held.
	ok, busy, err := h.g.store.ReleaseHeldRequest(held.ID, 7, now)
	if err != nil || ok || !busy {
		t.Fatalf("release: ok %v busy %v err %v", ok, busy, err)
	}
	reqs, _ := h.g.store.ListInstallRequests(10)
	for _, r := range reqs {
		if r.ID == held.ID && r.State != model.InstallHeld {
			t.Fatalf("the held request: %+v", r)
		}
	}
}

const reviewWikiRecipe = wikiRecipe

// A secret setting from a key that waits for changes is saved as pending:
// no deploy reads it, a start of the stopped app included, until its
// change goes live.
func TestSetSecretPendingUntilLive(t *testing.T) {
	h := newAppsHarness(t)
	h.g.opts.RecipeFS = fstest.MapFS{"wiki/recipe.yaml": {Data: []byte(reviewWikiRecipe)}}
	if err := h.g.initRecipes(); err != nil {
		t.Fatal(err)
	}
	const pw, pw2 = "the-wiki-admin-password", "another-wiki-admin-password"
	ctx := context.Background()
	aiSecretValuesOn(t, h.g)
	admin := appsSession(t, h, "apps:deploy")
	if text, isErr := callText(t, admin, "apps.install", map[string]any{"recipe": "wiki", "name": "wiki", "secrets": map[string]any{"admin_password": pw}}); isErr {
		t.Fatalf("install: %s", text)
	}
	a, err := h.g.AppByName(ctx, "wiki")
	if err != nil {
		t.Fatal(err)
	}
	h.setApp(t, a.ID, func(a *App) { a.State = "stopped" })
	dev := heldSession(t, h, "apps:deploy")
	text, isErr := callText(t, dev, "apps.set_secret", map[string]any{"app": "wiki", "name": "admin_password", "value": pw2})
	if isErr || !strings.Contains(text, `"done":false`) || !strings.Contains(text, `"change":`) || strings.Contains(text, "goes_live_at") {
		t.Fatalf("set_secret: %s", text)
	}
	if s, _ := h.g.AppSecretsFor(ctx, "agent", a.ID); s.Creds["settings"]["admin_password"] != pw {
		t.Fatal("the pending value is what a deploy reads")
	}
	var ans struct {
		Change int64 `json:"change"`
	}
	_ = json.Unmarshal([]byte(text), &ans)
	approveAsOperator(t, h.g, ans.Change)
	tickChanges(t, h.g)
	if s, _ := h.g.AppSecretsFor(ctx, "agent", a.ID); s.Creds["settings"]["admin_password"] != pw2 {
		t.Fatal("the value is not live after its change")
	}
}

// A pipeline's report: its image must be the pipeline's; a commit with no
// change building gets a plain 409.
func TestCandidatesReportChecks(t *testing.T) {
	h, _, _ := siteHarness(t)
	commit := strings.Repeat("4", 40)
	siteImage, _ := templates.PipelineImage("yard", "site", "")
	cand := func(img string) []model.ChangeCandidate {
		return []model.ChangeCandidate{{Image: img, Digest: "sha256:" + strings.Repeat("d", 64), Scan: model.ChangeScanPassed}}
	}
	if code, err := h.g.reportCandidates(context.Background(), "yard/site", commit, cand("registry.example.test/other/thing")); code != http.StatusBadRequest || err == nil {
		t.Fatalf("a foreign image: %d %v", code, err)
	}
	if code, err := h.g.reportCandidates(context.Background(), "yard/site", commit, cand(siteImage)); code != http.StatusConflict || err == nil {
		t.Fatalf("no change waits: %d %v", code, err)
	}
}

// A build of a commit whose change a newer one replaced gets a 409 with
// reason "replaced", so the pipeline ends cleanly; a commit with no change
// yet gets a 409 without it.
func TestCandidatesReplacedReason(t *testing.T) {
	h := newChangesHarness(t)
	ctx := context.Background()
	push := func(commit string) model.Change {
		t.Helper()
		ch, err := h.g.OpenCodeChange(ctx, CodePush{Repo: "yard/site", Commit: commit, Ref: "refs/heads/main", PusherLogin: templates.GiteaAdmin, Push: true})
		if err != nil {
			t.Fatal(err)
		}
		return ch
	}
	first := push(commitA)
	push(commitB)
	if v := h.get(t, first.Number); v.Change.State != model.ChangeSuperseded {
		t.Fatalf("not superseded: %+v", v.Change)
	}
	key, _, err := h.g.CreateKey(ctx, "ci", []string{model.ChangesReportGrant})
	if err != nil {
		t.Fatal(err)
	}
	org, name, _ := strings.Cut(first.Repo, "/")
	img, _ := templates.PipelineImage(org, name, "")
	body := func(commit string) map[string]any {
		return map[string]any{"repo": first.Repo, "commit": commit, "candidates": []map[string]any{{"image": img, "digest": "sha256:" + strings.Repeat("d", 64), "scan": "passed"}}}
	}
	code, ans, raw := h.do(t, key, "POST", CandidatesPath, body(commitA))
	if code != http.StatusConflict || ans["reason"] != ReasonReplaced || !strings.Contains(raw, "replaced by a newer change") {
		t.Fatalf("replaced: %d %s", code, raw)
	}
	code, ans, raw = h.do(t, key, "POST", CandidatesPath, body(strings.Repeat("c", 40)))
	if code != http.StatusConflict || ans["reason"] != nil {
		t.Fatalf("no change yet: %d %s", code, raw)
	}
}

// The answer contract: goes_live_at only once approved and scheduled, as
// RFC3339 UTC; done tells waiting from live.
func TestChangeAnswerContract(t *testing.T) {
	at := time.Date(2026, 12, 14, 9, 0, 0, 0, time.FixedZone("x", 3600))
	for _, c := range []struct {
		ch     model.Change
		done   bool
		liveAt string
	}{
		{model.Change{Number: 1, State: model.ChangeWaitingApproval, GoesLiveAt: at}, false, ""},
		{model.Change{Number: 2, State: model.ChangeScheduled}, false, ""},
		{model.Change{Number: 3, State: model.ChangeScheduled, GoesLiveAt: at}, false, "2026-12-14T08:00:00Z"},
		{model.Change{Number: 4, State: model.ChangeLive, GoesLiveAt: at}, true, ""},
	} {
		f := map[string]any{"goes_live_at": "stale"}
		addChange(f, c.ch)
		got, has := f["goes_live_at"]
		if f["done"] != c.done || f["change"] != c.ch.Number || f["state"] != c.ch.State || f["state_words"] == "" ||
			(c.liveAt == "" && has) || (c.liveAt != "" && got != c.liveAt) {
			t.Fatalf("change %d: %v", c.ch.Number, f)
		}
	}
}

// The console acts for a person: a developer's settings save through the
// operator route waits for its change; acting from a key that isn't the
// operator's is refused.
func TestConsoleActingIsThePerson(t *testing.T) {
	h := newEnvHarness(t)
	putPolicy(t, h.apiHarness, 1, func(p *model.ChangePolicy) {
		p.AnyTime = true
		p.Members = append(p.Members, model.ChangeMember{Account: "3", Role: model.RoleDeveloper})
	})
	a, err := h.g.AppByName(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"acting": dev3, "base_version": 0, "set": map[string]any{"SITE_TITLE": map[string]any{"value": "Acme"}}}
	code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+a.ID+"/env", body)
	if code != http.StatusOK || !strings.Contains(raw, `"waiting_approval"`) {
		t.Fatalf("a developer's save: %d %s", code, raw)
	}
	if got := h.agentWrites(t, true); got != nil {
		t.Fatalf("written before approval: %v", got)
	}
}

// An install change is a release a rollback can put back; the operator
// may still roll back with argocd.app_rollback, recorded as a live
// rollback change, and an AI may not.
func TestInstallIsARollbackTargetAndOperatorEmergency(t *testing.T) {
	if !model.ReleasesWhatRuns(model.ChangeKindInstall) || model.ReleasesWhatRuns(model.ChangeKindSettings) {
		t.Fatal("rollback targets")
	}
	h, _ := templateHarness(t)
	ctx := context.Background()
	if err := h.g.guardRelease(ctx, "argocd.app_rollback"); err == nil {
		t.Fatal("no caller rolled back")
	}
	if err := h.g.guardRelease(asOperator(ctx), "argocd.app_rollback"); err != nil {
		t.Fatalf("the operator: %v", err)
	}
	h.g.recordEmergencyRollback(asOperator(ctx), json.RawMessage(`{"name":"yard-site","id":3}`))
	list, err := h.g.ListChanges(ctx, ChangeQuery{All: true})
	if err != nil || len(list.Changes) == 0 || list.Changes[0].Kind != model.ChangeKindRollback || list.Changes[0].State != model.ChangeLive {
		t.Fatalf("recorded: %+v %v", list.Changes, err)
	}
}

// The console deploys a template install through the queue: a developer's
// deploy waits for its build and approval; the release makes the
// application pinned to the commit with the built image.
func TestConsoleDeployGoesThroughTheQueue(t *testing.T) {
	h, f := templateHarness(t)
	putPolicy(t, h.apiHarness, 1, func(p *model.ChangePolicy) {
		p.AnyTime = true
		p.Members = append(p.Members, model.ChangeMember{Account: "3", Role: model.RoleDeveloper})
	})
	commit := strings.Repeat("5", 40)
	body := map[string]any{"acting": dev3, "install": "inst1", "commit": commit, "deploy": map[string]any{"app": "yard-guests",
		"repo_url": "https://gitea.d.example/yard/guests.git", "path": "deploy", "namespace": "app-guests", "project": "app-guests", "source_repo": "yard/guests"}}
	code, _, raw := h.do(t, h.operator, "POST", ChangesDeployPath, body)
	if code != http.StatusCreated || !strings.Contains(raw, `"state":"building"`) || !strings.Contains(raw, `"done":false`) {
		t.Fatalf("deploy: %d %s", code, raw)
	}
	var ans struct {
		Change int64 `json:"change"`
	}
	_ = json.Unmarshal([]byte(raw), &ans)
	if err := h.g.OfferCandidates(context.Background(), "yard/guests", commit, []model.ChangeCandidate{{Image: "registry.example.test/yard/guests",
		Digest: "sha256:" + strings.Repeat("d", 64), Scan: model.ChangeScanPassed}}); err != nil {
		t.Fatal(err)
	}
	tickChanges(t, h.g)
	if ch := changeNow(t, h.g, ans.Change); ch.State != model.ChangeWaitingApproval {
		t.Fatalf("a developer's deploy: %+v", ch)
	}
	f.mu.Lock()
	made := f.argo["yard-guests"] != nil
	f.mu.Unlock()
	if made {
		t.Fatal("the application was made before approval")
	}
	approveAsOperator(t, h.g, ans.Change)
	tickChanges(t, h.g)
	f.mu.Lock()
	app := f.argo["yard-guests"]
	f.mu.Unlock()
	if ch := changeNow(t, h.g, ans.Change); ch.State != model.ChangeLive || app == nil ||
		app["spec"].(map[string]any)["source"].(map[string]any)["targetRevision"] != commit {
		t.Fatalf("after approval: %+v %v", ch, app)
	}
	// Without acting the route refuses.
	delete(body, "acting")
	if code, _, raw := h.do(t, h.operator, "POST", ChangesDeployPath, body); code != http.StatusBadRequest {
		t.Fatalf("without acting: %d %s", code, raw)
	}
}
