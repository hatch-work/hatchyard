package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// openChangeNumbers are the numbers of the changes the open list (what the
// console's "Needs you" sweep reads) holds.
func openChangeNumbers(t *testing.T, g *Gateway) map[int64]bool {
	t.Helper()
	l, err := g.ListChanges(context.Background(), ChangeQuery{})
	if err != nil {
		t.Fatal(err)
	}
	out := map[int64]bool{}
	for _, ch := range l.Changes {
		out[ch.Number] = true
	}
	return out
}

func appNamed(t *testing.T, g *Gateway, name string) App {
	t.Helper()
	a, err := g.store.AppByName(name)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func assertClosed(t *testing.T, h changesHarness, n int64) {
	t.Helper()
	v := h.get(t, n)
	if v.Change.State != model.ChangeClosed || v.Change.StateReason != model.ChangeClosedAppRemoved || v.Change.EndedAt.IsZero() {
		t.Fatalf("change #%d: %+v", n, v.Change)
	}
	if !strings.HasSuffix(events(v), ",closed") || strings.Count(events(v), "closed") != 1 {
		t.Fatalf("change #%d events: %s", n, events(v))
	}
}

// Removing an app closes its waiting changes, building or waiting for
// approval, and they leave the open list the approvals come from. A new
// app given the same name has its own changes, untouched.
func TestRemovingAppClosesItsChanges(t *testing.T) {
	h := newChangesHarness(t)
	ctx := context.Background()
	site := appNamed(t, h.g, "site")
	waits := h.request(t, dev3, "settings", "site", nil)
	builds := h.request(t, dev3, "code", "site", map[string]any{"commit": commitA})
	other := h.request(t, dev3, "settings", "shop", nil)
	if waits.State != model.ChangeWaitingApproval || builds.State != model.ChangeBuilding {
		t.Fatalf("before: %+v %+v", waits, builds)
	}
	if open := openChangeNumbers(t, h.g); !open[waits.Number] || !open[builds.Number] {
		t.Fatalf("open before: %v", open)
	}
	h.clk.Add(time.Minute)
	if _, err := h.g.ReportApp(ctx, "agent", site.ID, AppStatus{State: "removing"}); err != nil {
		t.Fatal(err)
	}
	if v := h.get(t, waits.Number); v.Change.State != model.ChangeWaitingApproval {
		t.Fatalf("closed while removing: %+v", v.Change)
	}
	if _, err := h.g.ReportApp(ctx, "agent", site.ID, AppStatus{State: "removed"}); err != nil {
		t.Fatal(err)
	}
	assertClosed(t, h, waits.Number)
	assertClosed(t, h, builds.Number)
	open := openChangeNumbers(t, h.g)
	if open[waits.Number] || open[builds.Number] {
		t.Fatalf("closed changes still listed open: %v", open)
	}
	if v := h.get(t, other.Number); v.Change.State != model.ChangeWaitingApproval || !open[other.Number] {
		t.Fatalf("another app's change: %+v", v.Change)
	}
	// A closed change can no longer be decided.
	if code, _, raw := h.decide(t, waits.Number, "approve", map[string]any{"acting": appr2}); code < 400 {
		t.Fatalf("approve a closed change: %d %s", code, raw)
	}

	// The record goes; a new app takes the name.
	if err := h.g.DeleteApp(ctx, "operator", site.ID); err != nil {
		t.Fatal(err)
	}
	h.clk.Add(time.Minute)
	now := h.clk.Now()
	fresh := App{ID: randomHex(16), Name: "site", Template: "website", Namespace: AppNamespace("site"), State: "running", CreatedAt: now, UpdatedAt: now}
	if err := h.g.store.InsertApp(fresh, "k"); err != nil {
		t.Fatal(err)
	}
	mine := h.request(t, dev3, "settings", "site", nil)
	if mine.AppID != fresh.ID || mine.State != model.ChangeWaitingApproval {
		t.Fatalf("the new app's change: %+v", mine)
	}
	h.g.closeRemovedAppChanges(ctx)
	h.tick(t)
	if v := h.get(t, mine.Number); v.Change.State != model.ChangeWaitingApproval {
		t.Fatalf("the new app's change after the cleanup: %+v", v.Change)
	}
	assertClosed(t, h, waits.Number) // closed once, not again
}

// A removed app's record installed again under its own id keeps the new
// install's change: only changes opened before the removal are closed.
func TestRemovedAppReinstallChangeStays(t *testing.T) {
	h := newChangesHarness(t)
	ctx := context.Background()
	shop := appNamed(t, h.g, "shop")
	old := h.request(t, dev3, "settings", "shop", nil)
	h.clk.Add(time.Minute)
	if _, err := h.g.ReportApp(ctx, "agent", shop.ID, AppStatus{State: "removed"}); err != nil {
		t.Fatal(err)
	}
	assertClosed(t, h, old.Number)
	h.clk.Add(time.Minute)
	again, err := h.g.openChange(changeOpen{Kind: model.ChangeKindInstall, AppID: shop.ID, AppName: shop.Name, Summary: "Install shop (uptime-kuma).",
		Actor: model.ChangeActor{Member: "3", Role: model.RoleDeveloper}, ClientID: model.ChangeConsoleClient})
	if err != nil {
		t.Fatal(err)
	}
	if again.State != model.ChangeWaitingApproval {
		t.Fatalf("reinstall: %+v", again)
	}
	h.g.closeRemovedAppChanges(ctx)
	if v := h.get(t, again.Number); v.Change.State != model.ChangeWaitingApproval {
		t.Fatalf("the reinstall's change after the cleanup: %+v", v.Change)
	}
}

// The start's cleanup closes the changes left waiting by apps removed (or
// deleted) before removals closed them, and running it again changes
// nothing.
func TestStartupClosesRemovedAppChanges(t *testing.T) {
	h := newChangesHarness(t)
	ctx := context.Background()
	site, shop := appNamed(t, h.g, "site"), appNamed(t, h.g, "shop")
	waits := h.request(t, dev3, "settings", "site", nil)
	builds := h.request(t, dev3, "code", "site", map[string]any{"commit": commitA})
	sched := h.request(t, admin1, "settings", "shop", nil) // approved, waits for the window
	if sched.State != model.ChangeScheduled {
		t.Fatalf("scheduled: %+v", sched)
	}
	keeps := h.request(t, dev3, "settings", "shop", nil)
	h.clk.Add(time.Minute)
	// As before the fix: the site's record says removed, its changes wait
	// still, and the shop's record is gone without a word to its changes.
	if _, err := h.g.store.UpdateApp(site.ID, func(a *App) error {
		a.State, a.UpdatedAt = "removed", h.clk.Now()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.g.store.DeleteApp(shop.ID); err != nil {
		t.Fatal(err)
	}
	gone := h.g.store.Changes(func(tx *store.ChangeTx) error {
		ch := model.Change{Kind: model.ChangeKindCode, State: model.ChangeBuilding, AppID: model.ChangeRepoAppPrefix + "team/handmade", AppName: "team/handmade",
			Summary: "x", Risk: model.ChangeRiskUnknown, ClientID: model.ChangePushClient, OpenedAt: h.clk.Now(), Candidates: []model.ChangeCandidate{}}
		return tx.Insert(&ch)
	})
	if gone != nil {
		t.Fatal(gone)
	}
	h.g.closeRemovedAppChanges(ctx)
	for _, n := range []int64{waits.Number, builds.Number, sched.Number, keeps.Number} {
		assertClosed(t, h, n)
	}
	// A repository's change with no app of this server is not an app's.
	l, err := h.g.store.ListChanges(store.ChangeFilter{AppID: model.ChangeRepoAppPrefix + "team/handmade"})
	if err != nil || len(l) != 1 || l[0].State != model.ChangeBuilding {
		t.Fatalf("a repository's change: %+v %v", l, err)
	}
	h.g.closeRemovedAppChanges(ctx)
	for _, n := range []int64{waits.Number, builds.Number, sched.Number, keeps.Number} {
		assertClosed(t, h, n) // one closed event each, not two
	}
}
