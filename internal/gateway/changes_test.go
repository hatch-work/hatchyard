package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// changesHarness is a gateway with two apps, a website (built) and a
// ready-made one, the changes bundle, a clock on Monday 2026-12-14 08:00
// UTC and the test team (testPolicy) with office-hours windows.
type changesHarness struct {
	apiHarness
	clk *fakeClock
}

const (
	commitA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	commitB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

var (
	dev3   = map[string]any{"member": "3", "role": "developer", "email": "dev@example.com"}
	appr2  = map[string]any{"member": "2", "role": "developer", "email": "approver@example.com"}
	admin1 = map[string]any{"member": "1", "role": "admin", "email": "admin@example.com"}
)

func newChangesHarness(t *testing.T) changesHarness {
	t.Helper()
	h := newAPIHarness(t)
	clk := &fakeClock{t: time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)}
	h.g.opts.Now = clk.Now
	for _, b := range []Bundle{ChangesBundle(h.g), AppsBundle(h.g), EnvBundle(h.g)} {
		if err := h.g.RegisterBundle(context.Background(), b); err != nil {
			t.Fatal(err)
		}
	}
	now := clk.Now()
	for _, a := range []App{
		{ID: randomHex(16), Name: "site", Template: "website", Namespace: AppNamespace("site"), State: "running", CreatedAt: now, UpdatedAt: now},
		{ID: randomHex(16), Name: "shop", Recipe: "uptime-kuma", Namespace: AppNamespace("shop"), State: "running", CreatedAt: now, UpdatedAt: now},
	} {
		if err := h.g.store.InsertApp(a, "k"); err != nil {
			t.Fatal(err)
		}
	}
	ch := changesHarness{apiHarness: h, clk: clk}
	ch.policy(t, 1, func(p *model.ChangePolicy) {})
	// The queue's own rules, without what a release does
	// (changes_release_test.go tests that).
	h.g.SetReleaser(&recordingReleaser{})
	return ch
}

// recordingReleaser puts nothing live, and remembers which changes it was
// given.
type recordingReleaser struct {
	mu       sync.Mutex
	released []int64
}

func (r *recordingReleaser) Release(ctx context.Context, ch model.Change) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.released = append(r.released, ch.Number)
	return nil
}

// policy sends the test team's policy at version v, edited.
func (h changesHarness) policy(t *testing.T, v int, edit func(*model.ChangePolicy)) {
	t.Helper()
	p := testPolicy
	p.Version, p.ContentHash, p.AnyTime = v, "h"+strconv.Itoa(v), false
	p.Windows = []model.ChangeWindow{{Days: weekdays, Start: "09:00", End: "17:00"}}
	p.Members = append([]model.ChangeMember{}, testPolicy.Members...)
	edit(&p)
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/change-policy", p); code != http.StatusOK {
		t.Fatalf("policy: %d %s", code, raw)
	}
}

// change sends a request and reads the change it answers with.
func (h changesHarness) change(t *testing.T, method, path string, body any) (int, model.Change, string) {
	t.Helper()
	code, _, raw := h.do(t, h.operator, method, path, body)
	var ch model.Change
	json.Unmarshal([]byte(raw), &ch)
	return code, ch, raw
}

func (h changesHarness) request(t *testing.T, acting map[string]any, kind, app string, more map[string]any) model.Change {
	t.Helper()
	body := map[string]any{"acting": acting, "kind": kind, "app": app, "summary": "A " + kind + " change"}
	for k, v := range more {
		body[k] = v
	}
	code, ch, raw := h.change(t, "POST", "/api/changes", body)
	if code != http.StatusCreated {
		t.Fatalf("request %s: %d %s", kind, code, raw)
	}
	return ch
}

func (h changesHarness) decide(t *testing.T, n int64, d string, body map[string]any) (int, model.Change, string) {
	t.Helper()
	return h.change(t, "POST", "/api/changes/"+strconv.FormatInt(n, 10)+"/"+d, body)
}

func (h changesHarness) get(t *testing.T, n int64) ChangeView {
	t.Helper()
	v, err := h.g.GetChange(context.Background(), n)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// tick runs the scheduler once and waits for the releases it started.
func (h changesHarness) tick(t *testing.T) {
	t.Helper()
	h.g.changesTick(context.Background())
	if !h.g.WaitBackground(context.Background()) {
		t.Fatal("the releases did not end")
	}
}

func events(v ChangeView) string {
	var w []string
	for _, e := range v.Events {
		w = append(w, string(e.What))
	}
	return strings.Join(w, ",")
}

// A developer's change waits for an approver (never themselves), then for
// the window, and goes live through the Releaser.
func TestChangeRequestApproveGoLive(t *testing.T) {
	h := newChangesHarness(t)
	if code, _, raw := h.change(t, "POST", "/api/changes", map[string]any{"kind": "settings", "app": "shop", "summary": "x"}); code != http.StatusBadRequest || !strings.Contains(raw, "acting is required") {
		t.Fatalf("no acting: %d %s", code, raw)
	}
	if code, _, raw := h.change(t, "POST", "/api/changes", map[string]any{"acting": map[string]any{"member": "3", "role": "owner"}, "kind": "settings", "app": "shop", "summary": "x"}); code != http.StatusBadRequest {
		t.Fatalf("bad acting: %d %s", code, raw)
	}
	ch := h.request(t, dev3, "settings", "shop", nil)
	if ch.State != model.ChangeWaitingApproval || !ch.ApprovalNeeded || ch.RequestedBy.Member != "3" || ch.ClientID != model.ChangeOperatorClient {
		t.Fatalf("requested: %+v", ch)
	}
	if code, _, raw := h.decide(t, ch.Number, "approve", map[string]any{"acting": dev3}); code != http.StatusForbidden {
		t.Fatalf("its requester approves: %d %s", code, raw)
	}
	own := h.request(t, appr2, "settings", "site", nil)
	if code, _, raw := h.decide(t, own.Number, "approve", map[string]any{"acting": appr2}); code != http.StatusForbidden || !strings.Contains(raw, "someone else") {
		t.Fatalf("self-approval: %d %s", code, raw)
	}
	if code, _, raw := h.decide(t, ch.Number, "approve", map[string]any{}); code != http.StatusBadRequest {
		t.Fatalf("approve without acting: %d %s", code, raw)
	}
	code, ch, raw := h.decide(t, ch.Number, "approve", map[string]any{"acting": appr2, "note": "looks good"})
	if code != http.StatusOK || ch.State != model.ChangeScheduled || !ch.GoesLiveAt.Equal(time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)) || ch.DecidedBy.Member != "2" {
		t.Fatalf("approve: %d %s", code, raw)
	}
	if !strings.Contains(ch.StateReason, "goes live at Mon 14 Dec 09:00 UTC") {
		t.Fatalf("reason: %q", ch.StateReason)
	}
	h.tick(t)
	if v := h.get(t, ch.Number); v.Change.State != model.ChangeScheduled {
		t.Fatalf("before the window: %+v", v.Change)
	}
	h.clk.Add(time.Hour)
	h.tick(t)
	v := h.get(t, ch.Number)
	if v.Change.State != model.ChangeLive || v.Change.LiveAt.IsZero() || events(v) != "opened,approved,going_live,live" {
		t.Fatalf("in the window: %+v %s", v.Change, events(v))
	}
	if rr := h.g.chg.releaser.(*recordingReleaser); len(rr.released) != 1 || rr.released[0] != ch.Number {
		t.Fatalf("released %v", rr.released)
	}
	code, _, raw = h.do(t, h.operator, "GET", "/api/changes/"+strconv.FormatInt(ch.Number, 10), nil)
	if code != http.StatusOK || !strings.Contains(raw, `"events"`) || !strings.Contains(raw, `"what":"live"`) {
		t.Fatalf("get: %d %s", code, raw)
	}
}

// An admin's change needs no approval; it still waits for the window.
func TestChangeFreeRein(t *testing.T) {
	h := newChangesHarness(t)
	ch := h.request(t, admin1, "settings", "shop", nil)
	if ch.State != model.ChangeScheduled || ch.ApprovalNeeded || ch.DecidedBy == nil || ch.GoesLiveAt.Hour() != 9 {
		t.Fatalf("admin: %+v", ch)
	}
	op := h.request(t, map[string]any{"operator": true}, "settings", "site", nil)
	if op.State != model.ChangeScheduled || op.ApprovalNeeded {
		t.Fatalf("operator: %+v", op)
	}
	if v := h.get(t, ch.Number); events(v) != "opened,auto_approved" {
		t.Fatalf("events %s", events(v))
	}
}

func TestChangeDeclineAndCancel(t *testing.T) {
	h := newChangesHarness(t)
	ch := h.request(t, dev3, "remove", "shop", nil)
	if code, _, raw := h.decide(t, ch.Number, "decline", map[string]any{"acting": appr2}); code != http.StatusBadRequest || !strings.Contains(raw, "reason") {
		t.Fatalf("decline without reason: %d %s", code, raw)
	}
	code, ch, raw := h.decide(t, ch.Number, "decline", map[string]any{"acting": appr2, "reason": "Not before the sale"})
	if code != http.StatusOK || ch.State != model.ChangeDeclined || ch.StateReason != "Declined: Not before the sale" {
		t.Fatalf("decline: %d %s", code, raw)
	}
	if code, _, _ := h.decide(t, ch.Number, "cancel", map[string]any{"acting": dev3}); code != http.StatusConflict {
		t.Fatalf("cancel a declined change: %d", code)
	}
	other := h.request(t, dev3, "lockdown", "shop", nil)
	if code, _, raw := h.decide(t, other.Number, "cancel", map[string]any{"acting": map[string]any{"member": "9", "role": "developer"}}); code != http.StatusForbidden {
		t.Fatalf("a stranger cancels: %d %s", code, raw)
	}
	if code, ch, raw := h.decide(t, other.Number, "cancel", map[string]any{"acting": dev3}); code != http.StatusOK || ch.State != model.ChangeCancelled {
		t.Fatalf("cancel: %d %s", code, raw)
	}
	if code, _, _ := h.decide(t, 999, "approve", map[string]any{"acting": admin1}); code != http.StatusNotFound {
		t.Fatalf("no such change: %d", code)
	}
}

// A code change waits for its build; a newer commit supersedes it; a
// blocked scan fails it.
func TestChangeCodeCandidates(t *testing.T) {
	h := newChangesHarness(t)
	ctx := context.Background()
	if code, _, raw := h.change(t, "POST", "/api/changes", map[string]any{"acting": dev3, "kind": "code", "app": "shop", "commit": commitA, "summary": "x"}); code != http.StatusConflict || !strings.Contains(raw, "ready-made") {
		t.Fatalf("code for a ready-made app: %d %s", code, raw)
	}
	if code, _, raw := h.change(t, "POST", "/api/changes", map[string]any{"acting": dev3, "kind": "code", "app": "site", "summary": "x"}); code != http.StatusBadRequest || !strings.Contains(raw, "commit") {
		t.Fatalf("code without a commit: %d %s", code, raw)
	}
	first := h.request(t, dev3, "code", "site", map[string]any{"commit": commitA, "ref": "main"})
	if first.State != model.ChangeBuilding || !strings.Contains(first.StateReason, "aaaaaaaaaaaa") {
		t.Fatalf("first: %+v", first)
	}
	second := h.request(t, dev3, "code", "site", map[string]any{"commit": commitB})
	if v := h.get(t, first.Number); v.Change.State != model.ChangeSuperseded || v.Change.SupersededBy != second.Number {
		t.Fatalf("superseded: %+v", v.Change)
	}
	// A settings change of the same app is another group: it stays.
	set := h.request(t, dev3, "settings", "site", nil)
	h.request(t, dev3, "code", "site", map[string]any{"commit": commitA})
	if v := h.get(t, set.Number); v.Change.State != model.ChangeWaitingApproval {
		t.Fatalf("settings superseded by code: %+v", v.Change)
	}
	cand := []model.ChangeCandidate{{Component: "web", Image: "registry.example.test/site", Digest: "sha256:1", Scan: model.ChangeScanPassed}}
	if err := h.g.OfferCandidates(ctx, "", commitB, cand); err != nil {
		t.Fatal(err)
	}
	if v := h.get(t, second.Number); v.Change.State != model.ChangeSuperseded {
		t.Fatalf("a superseded change took candidates: %+v", v.Change)
	}
	third := h.get(t, second.Number+2).Change
	cand[0].Scan = model.ChangeScanBlocked
	if err := h.g.OfferCandidates(ctx, third.Repo, commitA, cand); err != nil {
		t.Fatal(err)
	}
	v := h.get(t, third.Number)
	if v.Change.State != model.ChangeFailed || !strings.Contains(v.Change.Error, "didn't pass") || len(v.Change.Candidates) != 1 {
		t.Fatalf("blocked: %+v", v.Change)
	}
	// An admin's commit goes from building straight to scheduled.
	mine := h.request(t, admin1, "code", "site", map[string]any{"commit": commitB})
	cand[0].Scan = model.ChangeScanPassed
	if err := h.g.OfferCandidates(ctx, mine.Repo, commitB, cand); err != nil {
		t.Fatal(err)
	}
	if v := h.get(t, mine.Number); v.Change.State != model.ChangeScheduled || events(v) != "opened,candidates,ready,auto_approved" {
		t.Fatalf("admin's build: %+v %s", v.Change, events(v))
	}
}

// Of two approved changes of one app due together, the newer goes live.
func TestChangeNewerApprovedWins(t *testing.T) {
	h := newChangesHarness(t)
	old := h.request(t, admin1, "settings", "shop", nil)
	newer := h.request(t, admin1, "settings", "shop", nil)
	h.clk.Add(time.Hour)
	h.tick(t)
	if v := h.get(t, old.Number); v.Change.State != model.ChangeSuperseded || v.Change.SupersededBy != newer.Number {
		t.Fatalf("old: %+v", v.Change)
	}
	if v := h.get(t, newer.Number); v.Change.State != model.ChangeLive {
		t.Fatalf("newer: %+v", v.Change)
	}
}

// At go-live the approval is checked again: an approver who lost the right
// sends the change back to waiting.
func TestChangeApprovalCheckedAtGoLive(t *testing.T) {
	h := newChangesHarness(t)
	ch := h.request(t, dev3, "settings", "shop", nil)
	if code, _, raw := h.decide(t, ch.Number, "approve", map[string]any{"acting": appr2}); code != http.StatusOK {
		t.Fatalf("approve: %d %s", code, raw)
	}
	h.policy(t, 2, func(p *model.ChangePolicy) { p.Members[1].Approver = false })
	h.clk.Add(time.Hour)
	h.tick(t)
	v := h.get(t, ch.Number)
	if v.Change.State != model.ChangeWaitingApproval || v.Change.DecidedBy != nil || !strings.Contains(v.Change.StateReason, "Waits for approval again") || !strings.HasSuffix(events(v), "approval_lost") {
		t.Fatalf("after the approver lost the right: %+v %s", v.Change, events(v))
	}
}

// Waiting too long expires a change; a release that fails fails it.
func TestChangeExpiryAndFailure(t *testing.T) {
	h := newChangesHarness(t)
	waits := h.request(t, dev3, "settings", "shop", nil)
	builds := h.request(t, dev3, "code", "site", map[string]any{"commit": commitA})
	h.policy(t, 2, func(p *model.ChangePolicy) { p.Windows = nil }) // nothing goes live
	sched := h.request(t, admin1, "remove", "site", nil)
	h.policy(t, 3, func(p *model.ChangePolicy) {
		p.Windows = nil
		p.Freezes = []model.ChangeFreeze{{ID: "long", From: "2026-12-14", To: "2027-02-28", Reason: "Season"}}
	})
	h.tick(t)
	if v := h.get(t, sched.Number); v.Change.State != model.ChangeScheduled || !strings.Contains(v.Change.StateReason, "2027") {
		t.Fatalf("a removal in a freeze: %+v", v.Change)
	}
	h.clk.Add(model.ChangeAwaitMaxAge + time.Minute)
	h.tick(t)
	for _, n := range []int64{waits.Number, builds.Number} {
		if v := h.get(t, n); v.Change.State != model.ChangeExpired {
			t.Fatalf("change #%d after 14 days: %+v", n, v.Change)
		}
	}
	h.clk.Add(model.ChangeScheduledMaxAge)
	h.tick(t)
	if v := h.get(t, sched.Number); v.Change.State != model.ChangeExpired {
		t.Fatalf("approved but never live: %+v", v.Change)
	}
	h.g.SetReleaser(failingReleaser{})
	h.policy(t, 4, func(p *model.ChangePolicy) { p.AnyTime = true })
	bad := h.request(t, admin1, "settings", "shop", nil)
	h.tick(t)
	if v := h.get(t, bad.Number); v.Change.State != model.ChangeFailed || !strings.Contains(v.Change.Error, "cluster said no") {
		t.Fatalf("a failed release: %+v", v.Change)
	}
}

type failingReleaser struct{}

func (failingReleaser) Release(context.Context, model.Change) error {
	return errors.New("the cluster said no")
}

// An admin may put an approved change live outside a window, never in a
// freeze; lock-downs don't wait for windows at all.
func TestChangeGoLiveNowAndLockdown(t *testing.T) {
	h := newChangesHarness(t)
	h.clk.Add(10 * time.Hour) // Monday 18:00: no window until tomorrow
	ch := h.request(t, admin1, "settings", "shop", nil)
	if code, _, raw := h.decide(t, ch.Number, "go-live-now", map[string]any{"acting": appr2}); code != http.StatusForbidden {
		t.Fatalf("an approver: %d %s", code, raw)
	}
	code, got, raw := h.decide(t, ch.Number, "go-live-now", map[string]any{"acting": admin1})
	if code != http.StatusOK || got.State != model.ChangeGoingLive {
		t.Fatalf("go live now: %d %s", code, raw)
	}
	h.tick(t)
	if v := h.get(t, ch.Number); v.Change.State != model.ChangeLive || events(v) != "opened,auto_approved,go_live_now,live" {
		t.Fatalf("after go live now: %+v %s", v.Change, events(v))
	}
	lock := h.request(t, dev3, "lockdown", "site", nil)
	if code, ch, raw := h.decide(t, lock.Number, "approve", map[string]any{"acting": appr2}); code != http.StatusOK || ch.StateReason != "Approved; goes live now." {
		t.Fatalf("approve a lock-down: %d %s", code, raw)
	}
	h.tick(t)
	if v := h.get(t, lock.Number); v.Change.State != model.ChangeLive {
		t.Fatalf("lock-down outside a window: %+v", v.Change)
	}
	h.policy(t, 2, func(p *model.ChangePolicy) {
		p.Freezes = []model.ChangeFreeze{{ID: "x", From: "2026-12-14", To: "2026-12-20", Reason: "Year end"}}
	})
	frozen := h.request(t, admin1, "settings", "shop", nil)
	if code, _, raw := h.decide(t, frozen.Number, "go-live-now", map[string]any{"acting": admin1}); code != http.StatusConflict || !strings.Contains(raw, "Year end") {
		t.Fatalf("go live now in a freeze: %d %s", code, raw)
	}
}

// A rollback puts an earlier live change back; the ones after it are
// rolled back.
func TestChangeRollback(t *testing.T) {
	h := newChangesHarness(t)
	ctx := context.Background()
	h.policy(t, 2, func(p *model.ChangePolicy) { p.AnyTime = true })
	cand := []model.ChangeCandidate{{Component: "web", Image: "registry.example.test/site", Digest: "sha256:1", Scan: model.ChangeScanPassed}}
	var live []int64
	for _, c := range []string{commitA, commitB} {
		ch := h.request(t, admin1, "code", "site", map[string]any{"commit": c})
		if err := h.g.OfferCandidates(ctx, ch.Repo, c, cand); err != nil {
			t.Fatal(err)
		}
		h.tick(t)
		live = append(live, ch.Number)
	}
	if code, _, raw := h.change(t, "POST", "/api/changes", map[string]any{"acting": admin1, "kind": "rollback", "app": "site", "summary": "back", "rollback_to": 999}); code != http.StatusNotFound {
		t.Fatalf("rollback to nothing: %d %s", code, raw)
	}
	back := h.request(t, admin1, "rollback", "site", map[string]any{"rollback_to": live[0]})
	h.tick(t)
	if v := h.get(t, back.Number); v.Change.State != model.ChangeLive {
		t.Fatalf("rollback: %+v", v.Change)
	}
	if v := h.get(t, live[1]); v.Change.State != model.ChangeRolledBack || v.Change.RolledBackAt.IsZero() {
		t.Fatalf("the later release: %+v", v.Change)
	}
	if v := h.get(t, live[0]); v.Change.State != model.ChangeLive {
		t.Fatalf("the release put back: %+v", v.Change)
	}
}

// Asking again with the same client_ref is the same change.
func TestChangeClientRef(t *testing.T) {
	h := newChangesHarness(t)
	first := h.request(t, dev3, "settings", "shop", map[string]any{"client_ref": "hatch-42"})
	code, again, raw := h.change(t, "POST", "/api/changes", map[string]any{"acting": dev3, "kind": "settings", "app": "shop", "summary": "x", "client_ref": "hatch-42"})
	if code != http.StatusOK || again.Number != first.Number {
		t.Fatalf("again: %d %s", code, raw)
	}
	if code, _, raw := h.change(t, "POST", "/api/changes", map[string]any{"acting": dev3, "kind": "remove", "app": "shop", "summary": "x", "client_ref": "hatch-42"}); code != http.StatusConflict {
		t.Fatalf("the ref for another kind: %d %s", code, raw)
	}
	// Another member of the same client has refs of their own.
	if other := h.request(t, appr2, "remove", "shop", map[string]any{"client_ref": "hatch-42"}); other.Number == first.Number {
		t.Fatalf("another member's ref gives the first member's change: %+v", other)
	}
	for name, body := range map[string]map[string]any{
		"long summary": {"summary": strings.Repeat("x", model.MaxChangeSummary+1)},
		"http link":    {"preview_url": "http://example.com"},
		"bad risk":     {"risk": "huge"},
		"bad kind":     {"kind": "baseline"},
		"no summary":   {"summary": " "},
		"bad ref":      {"client_ref": "a b"},
		"unknown":      {"color": "red"},
	} {
		b := map[string]any{"acting": dev3, "kind": "settings", "app": "shop", "summary": "x"}
		for k, v := range body {
			b[k] = v
		}
		if code, _, raw := h.change(t, "POST", "/api/changes", b); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, code, raw)
		}
	}
}

func TestChangeList(t *testing.T) {
	h := newChangesHarness(t)
	a := h.request(t, dev3, "settings", "shop", nil)
	h.request(t, dev3, "settings", "site", nil)
	h.decide(t, a.Number, "cancel", map[string]any{"acting": dev3})
	code, _, raw := h.do(t, h.operator, "GET", "/api/changes", nil)
	var list ChangeList
	json.Unmarshal([]byte(raw), &list)
	if code != http.StatusOK || len(list.Changes) != 1 || list.Seq == 0 || !list.NextWindow.Equal(time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)) || list.Note == "" {
		t.Fatalf("open: %d %s", code, raw)
	}
	_, _, raw = h.do(t, h.operator, "GET", "/api/changes?state=all&app=shop", nil)
	json.Unmarshal([]byte(raw), &list)
	if len(list.Changes) != 1 || list.Changes[0].Number != a.Number {
		t.Fatalf("all for shop: %s", raw)
	}
	seq := list.Seq
	_, _, raw = h.do(t, h.operator, "GET", "/api/changes?state=all&since="+strconv.FormatInt(seq, 10), nil)
	json.Unmarshal([]byte(raw), &list)
	if len(list.Changes) != 0 {
		t.Fatalf("nothing moved since: %s", raw)
	}
	for _, q := range []string{"state=some", "since=-1", "limit=0", "limit=101"} {
		if code, _, raw := h.do(t, h.operator, "GET", "/api/changes?"+q, nil); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", q, code, raw)
		}
	}
}

// The policy's version only goes up, as with the team's settings.
func TestChangePolicyVersions(t *testing.T) {
	h := newChangesHarness(t)
	p := testPolicy
	p.Version, p.ContentHash = 1, "h1"
	p.AnyTime, p.Windows = false, []model.ChangeWindow{{Days: weekdays, Start: "09:00", End: "17:00"}}
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/change-policy", p); code != http.StatusOK {
		t.Fatalf("the same again: %d %s", code, raw)
	}
	p.ContentHash = "other"
	if code, m, raw := h.do(t, h.operator, "PUT", "/api/change-policy", p); code != http.StatusConflict || m["have"] != float64(1) {
		t.Fatalf("other content at the same version: %d %s", code, raw)
	}
	p.Version = 0
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/change-policy", p); code != http.StatusBadRequest {
		t.Fatalf("version 0: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/change-policy", map[string]any{"version": 2, "content_hash": "x", "time_zone": "UTC", "extra": 1}); code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d %s", code, raw)
	}
	code, m, raw := h.do(t, h.operator, "GET", "/api/change-policy", nil)
	if code != http.StatusOK || m["version"] != float64(1) || m["content_hash"] != "h1" {
		t.Fatalf("get: %d %s", code, raw)
	}
	if code, _, _ := h.do(t, h.reader, "GET", "/api/change-policy", nil); code != http.StatusForbidden {
		t.Fatalf("a reader reads the policy: %d", code)
	}
	// With none sent, changes go live at any time and only admins approve.
	g := newTestGateway(t)
	if p, err := g.ChangePolicy(); err != nil || p.Version != 0 || !p.AnyTime {
		t.Fatalf("default: %+v %v", p, err)
	}
}

// Observer keys read the queue; they change nothing.
func TestChangesObserver(t *testing.T) {
	h := newChangesHarness(t)
	ch := h.request(t, dev3, "settings", "shop", nil)
	obs, _, err := h.g.CreateKey(context.Background(), "overview", []string{ObserverGrant})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/api/changes", "/api/changes/" + strconv.FormatInt(ch.Number, 10)} {
		code, _, raw := h.do(t, obs, "GET", p, nil)
		if code != http.StatusOK || strings.Contains(raw, "@") || strings.Contains(raw, `"email"`) || !strings.Contains(raw, `"member":"3"`) || !strings.Contains(raw, `"role":"developer"`) {
			t.Fatalf("observer %s: %d %s", p, code, raw)
		}
		// The operator sees who asked in full.
		if code, _, raw := h.do(t, h.operator, "GET", p, nil); code != http.StatusOK || !strings.Contains(raw, "dev@example.com") {
			t.Fatalf("operator %s: %d %s", p, code, raw)
		}
	}
	if code, _, _ := h.do(t, obs, "POST", "/api/changes/"+strconv.FormatInt(ch.Number, 10)+"/approve", map[string]any{"acting": admin1}); code != http.StatusForbidden {
		t.Fatalf("observer approves: %d", code)
	}
	if code, _, _ := h.do(t, obs, "GET", "/api/change-policy", nil); code != http.StatusForbidden {
		t.Fatalf("observer reads the policy: %d", code)
	}
}

func TestPatchKey(t *testing.T) {
	h := newChangesHarness(t)
	if _, _, err := h.g.CreateKey(context.Background(), "claude", []string{"changes:propose"}); err != nil {
		t.Fatal(err)
	}
	code, m, raw := h.do(t, h.operator, "PATCH", "/api/keys/claude", map[string]any{"owner": "1", "change_mode": "request", "change_apps": []string{"site"}, "change_approver_set": "admins", "may_approve": true})
	if code != http.StatusOK || m["owner"] != "1" || m["change_mode"] != "request" || m["change_approver_set"] != "admins" || m["may_approve"] != true {
		t.Fatalf("patch: %d %s", code, raw)
	}
	code, m, raw = h.do(t, h.operator, "PATCH", "/api/keys/claude", map[string]any{"change_mode": "admin"})
	if code != http.StatusOK || m["owner"] != "1" || m["change_mode"] != "admin" || !strings.Contains(raw, `"change_apps":["site"]`) {
		t.Fatalf("a field left out stays: %d %s", code, raw)
	}
	if _, _, raw := h.do(t, h.operator, "GET", "/api/keys", nil); !strings.Contains(raw, `"may_approve":true`) {
		t.Fatalf("list: %s", raw)
	}
	for name, body := range map[string]map[string]any{
		"bad mode":  {"change_mode": "boss"},
		"bad owner": {"owner": "alice"},
		"bad set":   {"change_approver_set": "everyone"},
		"bad app":   {"change_apps": []string{"Not An App"}},
		"app twice": {"change_apps": []string{"site", "site"}},
		"unknown":   {"grants": []string{"operator"}},
	} {
		if code, _, raw := h.do(t, h.operator, "PATCH", "/api/keys/claude", body); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, code, raw)
		}
	}
	if code, _, _ := h.do(t, h.operator, "PATCH", "/api/keys/nobody", map[string]any{"change_mode": "admin"}); code != http.StatusNotFound {
		t.Fatalf("no such key: %d", code)
	}
	if code, _, _ := h.do(t, h.operator, "PATCH", "/api/keys/"+AgentKeyName, map[string]any{"change_mode": "admin"}); code != http.StatusBadRequest {
		t.Fatalf("the agent key: %d", code)
	}
	if code, _, _ := h.do(t, h.reader, "PATCH", "/api/keys/claude", map[string]any{"change_mode": "admin"}); code != http.StatusForbidden {
		t.Fatalf("not an operator: %d", code)
	}
}

// The MCP tools act as the caller's key: a box key in admin mode has free
// rein; a request-mode key asks; only an admin's key with may_approve
// approves.
func TestChangesTools(t *testing.T) {
	h := newChangesHarness(t)
	ctx := context.Background()
	h.policy(t, 2, func(p *model.ChangePolicy) { p.AnyTime = true })
	session := func(name string, grants ...string) func(tool string, args map[string]any) (map[string]any, string, bool) {
		key, _, err := h.g.CreateKey(ctx, name, grants)
		if err != nil {
			t.Fatal(err)
		}
		cs, err := mcpSession(t, h.srv.URL, key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cs.Close() })
		return func(tool string, args map[string]any) (map[string]any, string, bool) {
			text, isErr := callText(t, cs, tool, args)
			var m map[string]any
			json.Unmarshal([]byte(text), &m)
			return m, text, isErr
		}
	}
	reader := session("reader-ai", "changes:read")
	if _, text, isErr := reader(model.ChangesRequestTool, map[string]any{"kind": "settings", "app": "shop", "summary": "x"}); !isErr || !strings.Contains(text, "no grant") {
		t.Fatalf("read requests: %s", text)
	}
	// changes:propose alone asks for nothing: each kind needs the grant
	// that does its work.
	only := session("propose-only-ai", "changes:propose")
	if _, text, isErr := only(model.ChangesRequestTool, map[string]any{"kind": "remove", "app": "shop", "summary": "Take it down"}); !isErr || !strings.Contains(text, "needs the grant apps:admin") {
		t.Fatalf("propose only asks for a removal: %s", text)
	}
	box := session("box-ai", "changes:propose", "env:write")
	if _, text, isErr := box(model.ChangesRequestTool, map[string]any{"kind": "remove", "app": "shop", "summary": "Take it down"}); !isErr || !strings.Contains(text, "apps:admin") {
		t.Fatalf("env:write asks for a removal: %s", text)
	}
	m, text, isErr := box(model.ChangesRequestTool, map[string]any{"kind": "settings", "app": "shop", "summary": "Raise the upload limit", "client_ref": "r1"})
	if isErr || m["change"].(map[string]any)["state"] != "scheduled" {
		t.Fatalf("box key requests: %s", text)
	}
	if m["change"].(map[string]any)["client_id"] != "key:box-ai" {
		t.Fatalf("client: %s", text)
	}
	asker := session("asker-ai", "changes:propose", "apps:admin", "env:write")
	if _, err := h.g.SetKeyChange(ctx, "asker-ai", KeyChangePatch{ChangeMode: ptr(model.ChangeModeRequest)}); err != nil {
		t.Fatal(err)
	}
	m, text, isErr = asker(model.ChangesRequestTool, map[string]any{"kind": "remove", "app": "shop", "summary": "Take it down"})
	ch := m["change"].(map[string]any)
	if isErr || ch["state"] != "waiting_approval" || ch["approval_needed"] != true {
		t.Fatalf("request-mode key: %s", text)
	}
	n := ch["number"]
	approver := session("approver-ai", "changes:approve", "apps:admin", "env:write")
	if _, text, isErr := approver(model.ChangesApproveTool, map[string]any{"number": n}); !isErr || !strings.Contains(text, "may not approve") {
		t.Fatalf("approve without may_approve: %s", text)
	}
	if _, err := h.g.SetKeyChange(ctx, "approver-ai", KeyChangePatch{MayApprove: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if m, text, isErr := approver(model.ChangesApproveTool, map[string]any{"number": n, "note": "ok"}); isErr || m["change"].(map[string]any)["state"] != "scheduled" {
		t.Fatalf("approve with may_approve: %s", text)
	}
	if m, text, isErr := asker(model.ChangesListTool, map[string]any{"mine": true, "state": "all"}); isErr || len(m["changes"].([]any)) != 1 {
		t.Fatalf("mine: %s", text)
	}
	if m, text, isErr := reader(model.ChangesGetTool, map[string]any{"number": n}); isErr || len(m["events"].([]any)) != 2 {
		t.Fatalf("get: %s", text)
	}
	if _, text, isErr := asker(model.ChangesCancelTool, map[string]any{"number": n}); isErr {
		t.Fatalf("cancel own: %s", text)
	}
	// When the key that approved is revoked before go-live, the change waits again.
	m, _, _ = asker(model.ChangesRequestTool, map[string]any{"kind": "settings", "app": "site", "summary": "x"})
	n = m["change"].(map[string]any)["number"]
	if _, text, isErr := approver(model.ChangesApproveTool, map[string]any{"number": n}); isErr {
		t.Fatalf("approve: %s", text)
	}
	if err := h.g.RevokeKey(ctx, "approver-ai"); err != nil {
		t.Fatal(err)
	}
	h.tick(t)
	if v := h.get(t, int64(n.(float64))); v.Change.State != model.ChangeWaitingApproval || !strings.Contains(v.Change.StateReason, "revoked") {
		t.Fatalf("approved by a revoked key: %+v", v.Change)
	}
}

func ptr[T any](v T) *T { return &v }

// A token's role is kept on its principal, and chg narrows an admin's
// client to requests.
func TestTokenRoleAndChangeClaim(t *testing.T) {
	h := trustTestIssuer(t, newAPIHarness(t))
	ctx := context.Background()
	for _, tc := range []struct {
		role, chg, mode string
	}{
		{"admin", "", model.ChangeModeAdmin},
		{"admin", "request", model.ChangeModeRequest},
		{"developer", "", model.ChangeModeRequest},
	} {
		tok := h.token(t, func(c map[string]any) {
			c["role"] = tc.role
			if tc.chg != "" {
				c["chg"] = tc.chg
			}
		})
		k, err := h.g.Authenticate(ctx, tok)
		if err != nil || k.Role != tc.role || k.ChangeMode != tc.mode {
			t.Errorf("%s %q: %+v %v", tc.role, tc.chg, k, err)
		}
	}
	bad := h.token(t, func(c map[string]any) { c["chg"] = "admin" })
	if _, err := h.g.Authenticate(ctx, bad); err == nil {
		t.Fatal("a token with chg admin passes")
	}
	rep := h.token(t, func(c map[string]any) { c["scope"] = "changes:read changes:report" })
	if k, err := h.g.Authenticate(ctx, rep); err != nil || strings.Contains(strings.Join(k.Grants, " "), "report") {
		t.Fatalf("a token reports candidates: %+v %v", k, err)
	}
}

// blockingReleaser holds every release until release is closed.
type blockingReleaser struct{ release chan struct{} }

func (b blockingReleaser) Release(ctx context.Context, _ model.Change) error {
	select {
	case <-b.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A release that hangs fails the change after model.ChangeLiveTimeout;
// its late answer changes nothing.
func TestChangeLiveTimeout(t *testing.T) {
	h := newChangesHarness(t)
	b := blockingReleaser{release: make(chan struct{})}
	h.g.SetReleaser(b)
	h.clk.Add(time.Hour)
	ch := h.request(t, admin1, "settings", "shop", nil)
	h.g.changesTick(context.Background())
	if v := h.get(t, ch.Number); v.Change.State != model.ChangeGoingLive {
		t.Fatalf("going live: %+v", v.Change)
	}
	h.clk.Add(model.ChangeLiveTimeout + time.Minute)
	h.g.changesTick(context.Background())
	close(b.release)
	if !h.g.WaitBackground(context.Background()) {
		t.Fatal("the release did not end")
	}
	if v := h.get(t, ch.Number); v.Change.State != model.ChangeFailed || !strings.Contains(v.Change.Error, "what ran before still runs") {
		t.Fatalf("after the timeout: %+v", v.Change)
	}
}

// When a change goes live, the older changes of its app and group still
// waiting are superseded: an approved change scheduled for a window never
// puts back what a newer one, put live now, replaced.
func TestChangeLiveSupersedesOlder(t *testing.T) {
	h := newChangesHarness(t)
	older := h.request(t, dev3, "settings", "shop", nil)
	if code, ch, raw := h.decide(t, older.Number, "approve", map[string]any{"acting": appr2}); code != http.StatusOK || ch.State != model.ChangeScheduled {
		t.Fatalf("approve: %d %s", code, raw)
	}
	waits := h.request(t, dev3, "lockdown", "shop", nil) // another group: untouched
	newer := h.request(t, admin1, "settings", "shop", nil)
	if v := h.get(t, older.Number); v.Change.State != model.ChangeScheduled {
		t.Fatalf("asking for a newer change supersedes an approved one: %+v", v.Change)
	}
	if code, _, raw := h.decide(t, newer.Number, "go-live-now", map[string]any{"acting": admin1}); code != http.StatusOK {
		t.Fatalf("go live now: %d %s", code, raw)
	}
	h.tick(t)
	h.clk.Add(time.Hour) // the window opens
	h.tick(t)
	if v := h.get(t, older.Number); v.Change.State != model.ChangeSuperseded || v.Change.SupersededBy != newer.Number {
		t.Fatalf("the older change: %+v", v.Change)
	}
	if v := h.get(t, newer.Number); v.Change.State != model.ChangeLive {
		t.Fatalf("the newer change: %+v", v.Change)
	}
	if v := h.get(t, waits.Number); v.Change.State != model.ChangeWaitingApproval {
		t.Fatalf("a change of another group: %+v", v.Change)
	}
	if rr := h.g.chg.releaser.(*recordingReleaser); len(rr.released) != 1 || rr.released[0] != newer.Number {
		t.Fatalf("released %v", rr.released)
	}
}

// countingReleaser holds every release until release is closed, and counts
// them.
type countingReleaser struct {
	release chan struct{}
	calls   *atomic.Int32
}

func (c countingReleaser) Release(ctx context.Context, _ model.Change) error {
	c.calls.Add(1)
	select {
	case <-c.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// After a restart a change going live is released again, and fails only
// model.ChangeLiveTimeout after the restart.
func TestChangeReleasedAgainAfterRestart(t *testing.T) {
	h := newChangesHarness(t)
	r := countingReleaser{release: make(chan struct{}), calls: &atomic.Int32{}}
	h.g.SetReleaser(r)
	h.clk.Add(time.Hour)
	ch := h.request(t, admin1, "settings", "shop", nil)
	ctx, stop := context.WithCancel(context.Background())
	h.g.changesTick(ctx)
	if v := h.get(t, ch.Number); v.Change.State != model.ChangeGoingLive {
		t.Fatalf("going live: %+v", v.Change)
	}
	// The process stops while the release runs, and starts again much later.
	stop()
	if !h.g.WaitBackground(context.Background()) {
		t.Fatal("the release did not end")
	}
	h.g.chg.init(h.g)
	h.g.SetReleaser(r)
	h.clk.Add(model.ChangeLiveTimeout + time.Minute)
	h.g.changesTick(context.Background())
	if v := h.get(t, ch.Number); v.Change.State != model.ChangeGoingLive || r.calls.Load() != 2 {
		t.Fatalf("after the restart: %+v, %d releases", v.Change, r.calls.Load())
	}
	h.clk.Add(model.ChangeLiveTimeout - time.Minute)
	h.g.changesTick(context.Background())
	if v := h.get(t, ch.Number); v.Change.State != model.ChangeGoingLive || r.calls.Load() != 2 {
		t.Fatalf("within the time out of the restart: %+v, %d releases", v.Change, r.calls.Load())
	}
	h.clk.Add(2 * time.Minute)
	h.g.changesTick(context.Background())
	close(r.release)
	if !h.g.WaitBackground(context.Background()) {
		t.Fatal("the release did not end")
	}
	if v := h.get(t, ch.Number); v.Change.State != model.ChangeFailed {
		t.Fatalf("after the time out of the restart: %+v", v.Change)
	}
}

// The tools' enums are the model's lists.
func TestChangesToolEnums(t *testing.T) {
	h := newChangesHarness(t)
	enums := map[string]map[string][]string{}
	for _, tool := range ChangesBundle(h.g).Tools {
		var s struct {
			Properties map[string]struct {
				Enum []string `json:"enum"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(tool.InputSchema, &s); err != nil {
			t.Fatalf("%s: %v", tool.Name, err)
		}
		enums[tool.Name] = map[string][]string{}
		for name, p := range s.Properties {
			if p.Enum != nil {
				enums[tool.Name][name] = p.Enum
			}
		}
	}
	strs := func(xs any) []string {
		b, _ := json.Marshal(xs)
		var out []string
		json.Unmarshal(b, &out)
		return out
	}
	for _, tc := range []struct {
		tool, prop string
		want       []string
	}{
		{model.ChangesRequestTool, "kind", strs(model.RequestableChangeKinds)},
		{model.ChangesRequestTool, "risk", strs(model.ChangeRisks)},
		{model.ChangesListTool, "state", model.ChangeListStates},
	} {
		if got := enums[tc.tool][tc.prop]; !slices.Equal(got, tc.want) {
			t.Errorf("%s %s: %v, want %v", tc.tool, tc.prop, got, tc.want)
		}
	}
	for _, k := range model.RequestableChangeKinds {
		if len(model.ChangeKindGrants[k]) == 0 {
			t.Errorf("kind %s has no grant", k)
		}
	}
}

// A decision remembers the key's row: a new key given a revoked key's name
// does not keep its approval.
func TestChangeDeciderKeyByID(t *testing.T) {
	h := newChangesHarness(t)
	ctx := context.Background()
	grants := []string{"changes:approve", "env:write"}
	if _, _, err := h.g.CreateKey(ctx, "approver", grants); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.SetKeyChange(ctx, "approver", KeyChangePatch{MayApprove: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	old, err := h.g.store.ActiveKey("approver")
	if err != nil {
		t.Fatal(err)
	}
	pol, _ := h.g.ChangePolicy()
	ch := h.request(t, dev3, "settings", "shop", nil)
	if _, err := h.g.ApproveChange(ctx, keyActor(old, "shop", pol), ch.Number, ""); err != nil {
		t.Fatal(err)
	}
	if err := h.g.RevokeKey(ctx, "approver"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.g.CreateKey(ctx, "approver", grants); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.SetKeyChange(ctx, "approver", KeyChangePatch{MayApprove: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	h.clk.Add(time.Hour)
	h.tick(t)
	if v := h.get(t, ch.Number); v.Change.State != model.ChangeWaitingApproval || !strings.Contains(v.Change.StateReason, "revoked") {
		t.Fatalf("approved by a key of the same name: %+v", v.Change)
	}
}
