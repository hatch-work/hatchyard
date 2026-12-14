package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// The first start leaves an application that is syncing for the next
// round, and one whose spec names images it never deployed as "waiting
// to sync"; neither is pinned while so.
func TestBaselineWaitsForSyncs(t *testing.T) {
	running := strings.Repeat("1", 40)
	digest := "sha256:" + strings.Repeat("e", 64)
	h, images := baselineHarness(t,
		BaselineApp{App: "yard-site", Repo: "yard/site", Target: "main", Running: running, Head: running, Operating: true},
		BaselineApp{App: "yard-blog", Repo: "yard/blog", Target: "main", Running: running, Head: running,
			Images: []string{"registry.example.test/yard/blog=registry.example.test/yard/blog@" + digest}},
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
	if rep.Done || got["yard-site"].Outcome != "" || got["yard-blog"].Outcome != model.BaselineSkipped ||
		!strings.HasPrefix(got["yard-blog"].Reason, BaselineWaitingToSync) {
		t.Fatalf("while syncing: %+v", rep)
	}
	images.mu.Lock()
	pinned := len(images.pinned)
	images.apps[0].Operating = false
	images.mu.Unlock()
	if pinned != 0 {
		t.Fatal("pinned while syncing or waiting to sync")
	}
	tickChanges(t, h.g)
	if rep, _ := h.g.BaselineReport(context.Background()); !rep.Done {
		t.Fatalf("after the sync: %+v", rep)
	}
	images.mu.Lock()
	defer images.mu.Unlock()
	if strings.Join(images.pinned, ",") != "yard-site@"+running {
		t.Fatalf("pinned %v", images.pinned)
	}
}

// The operator's emergency rollback records what it put live, so a later
// rollback can put it back.
func TestEmergencyRollbackRecordsWhatItPutLive(t *testing.T) {
	h, f := templateHarness(t)
	ctx := context.Background()
	older, newer := strings.Repeat("a", 40), strings.Repeat("b", 40)
	d0, d1 := "sha256:"+strings.Repeat("0", 64), "sha256:"+strings.Repeat("1", 64)
	img := "registry.example.test/yard/site"
	if err := h.g.store.PutReleases([]model.ReleaseRecord{{AppID: "repo:yard/site", Component: "", Change: 999, ArgoApp: "yard-site", Commit: newer,
		Image: img, Digest: d1, At: time.Now().UTC()}}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	if f.argo == nil {
		f.argo = map[string]map[string]any{}
	}
	f.built = false
	f.argo["yard-site"] = map[string]any{"metadata": map[string]any{"name": "yard-site", "annotations": map[string]any{}}, "status": map[string]any{"history": []any{
		map[string]any{"id": 3, "revision": older, "source": map[string]any{"kustomize": map[string]any{"images": []any{img + "=" + img + "@" + d0}}}},
		map[string]any{"id": 4, "revision": newer},
	}}}
	f.mu.Unlock()
	h.g.recordEmergencyRollback(asOperator(ctx), json.RawMessage(`{"name":"yard-site","id":3}`))
	list, err := h.g.ListChanges(ctx, ChangeQuery{All: true})
	if err != nil || len(list.Changes) == 0 || list.Changes[0].Kind != model.ChangeKindRollback {
		t.Fatalf("recorded: %+v %v", list.Changes, err)
	}
	recs, err := h.g.store.Releases("repo:yard/site", list.Changes[0].Number)
	if err != nil || len(recs) != 1 || recs[0].Commit != older || recs[0].Digest != d0 || recs[0].ArgoApp != "yard-site" {
		t.Fatalf("its releases: %+v %v", recs, err)
	}
}

// A push is never credited to a member from a reserved name, from an
// account an admin made, or from an account first credited to another
// member (one who left, whose name a new member would get).
func TestPusherNeverMapsAnotherAccount(t *testing.T) {
	h := newChangesHarness(t)
	if err := h.g.store.PutAppSignin(store.AppSignin{AppID: bundleSigninID("gitea"), State: SigninOn}); err != nil {
		t.Fatal(err)
	}
	pol := model.ChangePolicy{Members: []model.ChangeMember{
		{Account: "1", Email: "ana@example.com", Role: model.RoleAdmin},
		{Account: "2", Email: "admin@example.com", Role: model.RoleAdmin},
		{Account: "3", Email: "bob@example.com", Role: model.RoleDeveloper},
	}}
	if a := h.g.pusherActor(CodePush{PusherLogin: "admin"}, pol); a.Member != "" {
		t.Fatalf("a reserved name: %+v", a)
	}
	if err := h.g.store.MarkGiteaLoginMade("bob", time.Now()); err != nil {
		t.Fatal(err)
	}
	if a := h.g.pusherActor(CodePush{PusherLogin: "bob"}, pol); a.Member != "" {
		t.Fatalf("an admin-made account: %+v", a)
	}
	if a := h.g.pusherActor(CodePush{PusherLogin: "ana"}, pol); a.Member != "1" {
		t.Fatalf("ana: %+v", a)
	}
	// Ana left; a new member gets her name.
	pol.Members[0] = model.ChangeMember{Account: "9", Email: "ana@example.org", Role: model.RoleAdmin}
	if a := h.g.pusherActor(CodePush{PusherLogin: "ana"}, pol); a.Member != "" {
		t.Fatalf("a departed member's account mapped to a new member: %+v", a)
	}
}

// What runs changed outside the queue (another revision or image than the
// queue's release) is found on each tick, logged, and recorded once as an
// event on the app's latest change.
func TestChangedOutsideIsRecordedOnEachTick(t *testing.T) {
	running, other := strings.Repeat("1", 40), strings.Repeat("9", 40)
	h, images := baselineHarness(t, BaselineApp{App: "yard-site", Repo: "yard/site", Target: "main", Running: running, Synced: true, Head: running})
	tickChanges(t, h.g)
	images.mu.Lock()
	images.apps[0].Target = running // as the pin left it
	images.mu.Unlock()
	tickChanges(t, h.g)
	images.mu.Lock()
	images.apps[0].Target = other
	images.mu.Unlock()
	tickChanges(t, h.g)
	tickChanges(t, h.g)
	list, err := h.g.ListChanges(context.Background(), ChangeQuery{All: true})
	if err != nil || len(list.Changes) == 0 {
		t.Fatal(err)
	}
	events := 0
	for _, c := range list.Changes {
		v, _ := h.g.GetChange(context.Background(), c.Number)
		for _, e := range v.Events {
			if e.What == model.ChangeEventChangedOutside && strings.Contains(e.Detail, "yard-site") && strings.Contains(e.Detail, other[:12]) {
				events++
			}
		}
	}
	if events != 1 {
		t.Fatalf("changed-outside events: %d", events)
	}
	rep, _ := h.g.BaselineReport(context.Background())
	if len(rep.Apps) == 0 || !strings.HasPrefix(rep.Apps[0].Outside, ChangedOutsideWords) {
		t.Fatalf("report: %+v", rep.Apps)
	}
}

// Tightening who can reach or open an app is a lockdown; loosening is a
// settings change that waits for a window. One place says which.
func TestAccessTightenOrLoosen(t *testing.T) {
	a, b := model.AllowEntry{CIDR: "192.0.2.0/24"}, model.AllowEntry{CIDR: "198.51.100.0/24"}
	for _, c := range []struct {
		curMode string
		cur     []model.AllowEntry
		mode    string
		from    []model.AllowEntry
		tight   bool
	}{
		{model.AllowAnyone, nil, model.AllowNetworks, []model.AllowEntry{a}, true},
		{model.AllowNetworks, []model.AllowEntry{a, b}, model.AllowNetworks, []model.AllowEntry{a}, true},
		{model.AllowNetworks, []model.AllowEntry{a}, model.AllowNetworks, []model.AllowEntry{a, b}, false},
		{model.AllowNetworks, []model.AllowEntry{a}, model.AllowAnyone, nil, false},
	} {
		if got := model.AllowTightens(c.curMode, c.cur, c.mode, c.from); got != c.tight {
			t.Fatalf("%+v: %v", c, got)
		}
	}
	if !model.AccessTightens(model.AccessAnyone, "", model.AccessMembers, model.MemberScopeTeam, 0) ||
		model.AccessTightens(model.AccessMembers, model.MemberScopeTeam, model.AccessAnyone, "", 0) ||
		model.AccessTightens(model.AccessMembers, model.MemberScopeListed, model.AccessMembers, model.MemberScopeListed, 1) ||
		!model.AccessTightens(model.AccessMembers, model.MemberScopeTeam, model.AccessMembers, model.MemberScopeListed, 0) {
		t.Fatal("access")
	}
	if model.AccessChangeKind(true) != model.ChangeKindLockdown || model.AccessChangeKind(false) != model.ChangeKindSettings {
		t.Fatal("kinds")
	}
}

// A tool's answer about a request with no change is done.
func TestRequestAnswerWithoutAChangeIsDone(t *testing.T) {
	h := newAppsHarness(t)
	raw, err := h.g.requestAnswer(map[string]any{}, InstallRequest{}, "Queued.")
	if err != nil || !strings.Contains(string(raw), `"done":true`) {
		t.Fatalf("%s %v", raw, err)
	}
}
