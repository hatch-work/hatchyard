package console

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// queueCaller is the needs caller for the member of f's team with email.
func queueCaller(t *testing.T, f *appTeam, email string) needsCaller {
	t.Helper()
	ms, err := f.e.store.TeamMembers(settingsTeam(t, f))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		if m.Email == email {
			return needsCaller{v: accessView{Account: Account{ID: m.AccountID, Email: m.Email}, Member: m}}
		}
	}
	t.Fatalf("no member %s", email)
	return needsCaller{}
}

func refusalCode(err error) string {
	var nr needsRefusal
	if errors.As(err, &nr) {
		return nr.code
	}
	return ""
}

// Each change waiting for approval is one approval in Needs you, for the
// people who may approve it minus its requester, linking to its page. It
// is decided there as the person deciding (a decline with a reason), and
// dismissed once the change no longer waits.
func TestChangeNeeds(t *testing.T) {
	f := queueTeam(t)
	team := settingsTeam(t, f)
	in := installOf(t, f)
	if _, err := f.e.store.SetChangeApprover(team, f.devID, f.adminID, true, f.e.srv.now()); err != nil {
		t.Fatal(err)
	}
	if err := f.e.srv.syncChangeNeeds(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	one := prNeed(t, f.e, team, changeNeedRef(in.ID, 1))
	two := prNeed(t, f.e, team, changeNeedRef(in.ID, 2))
	// Change 1 is the developer's own: only the admin decides it.
	if one.Kind != needApproval || one.Link != "/installs/"+in.ID+"/changes/1" || !slices.Equal(one.Approvers, []int64{f.adminID}) ||
		!strings.HasPrefix(one.Title, "Approve change #1 to crm") {
		t.Fatalf("item 1 %+v", one)
	}
	if !slices.Equal(two.Approvers, []int64{f.adminID, f.devID}) {
		t.Fatalf("item 2 approvers %v", two.Approvers)
	}
	if _, err := f.e.store.NeedBySourceRef(team, sourceHatchyard, changeNeedRef(in.ID, 3)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a scheduled change has an item: %v", err)
	}
	// A second sweep makes no new items.
	f.e.srv.syncChangeNeeds(context.Background(), in)
	if open, _ := f.e.store.OpenNeeds(team); len(open) != 2 {
		t.Fatalf("%d open items", len(open))
	}

	req := httptest.NewRequest("POST", "/", nil)
	dev, con := queueCaller(t, f, "dev@example.test"), queueCaller(t, f, "con@example.test")
	if code := refusalCode(f.e.srv.decideChangeNeed(req, dev, two, needDeclined, "")); code != "reason_needed" {
		t.Fatalf("a decline without a reason: %q", code)
	}
	if code := refusalCode(f.e.srv.decideChangeNeed(req, con, two, needApproved, "")); code != "not_an_approver" {
		t.Fatalf("a contributor approved: %q", code)
	}
	if code := refusalCode(f.e.srv.decideChangeNeed(req, dev, one, needApproved, "")); code != "not_an_approver" {
		t.Fatalf("the requester approved their own: %q", code)
	}
	if err := f.e.srv.decideChangeNeed(req, dev, two, needDeclined, "Not before the launch."); err != nil {
		t.Fatal(err)
	}
	ds, bodies := f.g.changeDecisions()
	if len(ds) != 1 || ds[0] != "2 decline" || bodies[0]["reason"] != "Not before the launch." {
		t.Fatalf("decisions %v %v", ds, bodies)
	}
	if acting, _ := bodies[0]["acting"].(map[string]any); acting["member"] != subjectOf(f.devID) || acting["role"] != string(RoleDeveloper) {
		t.Fatalf("acting %v", bodies[0]["acting"])
	}
	// Change 2 is decided now: deciding it again closes the item.
	if code := refusalCode(f.e.srv.decideChangeNeed(req, queueCaller(t, f, "boss@example.test"), two, needApproved, "")); code != "change_gone" {
		t.Fatalf("a decided change: %q", code)
	}
	if it := prNeed(t, f.e, team, changeNeedRef(in.ID, 2)); it.State != needDismissed {
		t.Fatalf("item 2 %+v", it)
	}
	// Change 1 approved on its own page: the sweep dismisses its item.
	f.g.mu.Lock()
	f.g.chg.changes[0].State = model.ChangeScheduled
	f.g.mu.Unlock()
	f.e.srv.syncChangeNeeds(context.Background(), in)
	if it := prNeed(t, f.e, team, changeNeedRef(in.ID, 1)); it.State != needDismissed || it.ClosedBy != 0 {
		t.Fatalf("item 1 %+v", it)
	}
	// A server older than the change queue is skipped quietly.
	f.g.mu.Lock()
	f.g.chg.none = true
	f.g.mu.Unlock()
	if err := f.e.srv.syncChangeNeeds(context.Background(), in); err != nil {
		t.Fatalf("an old server: %v", err)
	}
	if _, _, ok := parseChangeNeedRef("bind:x:y"); ok {
		t.Fatal("a bind ref read as a change")
	}
	if code := refusalCode(f.e.srv.decideChangeNeed(req, dev, needItem{SourceRef: "change:" + in.ID + ":0"}, needApproved, "")); code != "cannot_decide" {
		t.Fatalf("a bad ref: %q", code)
	}
}
