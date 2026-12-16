package console

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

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
			return needsCaller{v: accessView{Account: Account{ID: m.AccountID, Email: m.Email}, Member: m, Grant: grant{AuthTime: f.e.clock.Now()}}}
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
	// The API gives the console's own link as a whole address, so an app
	// that shows it (Hatch) opens the console; an app's own link stays.
	if got := f.e.srv.needView(one).Link; got != testPublicURL+"/installs/"+in.ID+"/changes/1" {
		t.Fatalf("API link %q", got)
	}
	if got := f.e.srv.needView(needItem{Source: "hatch", Link: "/chat/12"}).Link; got != "/chat/12" {
		t.Fatalf("an app's own link became %q", got)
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

// Deciding a change from the queue needs a recent sign-in, as on its
// page: past SecretStepUpWindow the answer is 403 step_up_needed with the
// change's console address, and the server is never asked.
func TestChangeNeedStepUp(t *testing.T) {
	f := queueTeam(t)
	in := installOf(t, f)
	if err := f.e.srv.syncChangeNeeds(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	two := prNeed(t, f.e, settingsTeam(t, f), changeNeedRef(in.ID, 2))
	boss := queueCaller(t, f, "boss@example.test")
	f.e.clock.Advance(SecretStepUpWindow + time.Minute)
	err := f.e.srv.decideChangeNeed(httptest.NewRequest("POST", "/", nil), boss, two, needApproved, "")
	var nr needsRefusal
	if !errors.As(err, &nr) || nr.status != http.StatusForbidden || nr.code != "step_up_needed" || !strings.HasSuffix(nr.link, "/installs/"+in.ID+"/changes/2") {
		t.Fatalf("stale sign-in: %v %+v", err, nr)
	}
	if ds, _ := f.g.changeDecisions(); len(ds) != 0 {
		t.Fatalf("the server was asked: %v", ds)
	}
}

// Through the real route: a person's token from a sign-in older than the
// window is refused with the link; the assistant is refused; a token from
// a fresh sign-in decides, as that person.
func TestChangeNeedDecideRoute(t *testing.T) {
	f := queueTeam(t)
	in := installOf(t, f)
	te := &tokenEnv{oidcEnv: &oidcEnv{testEnv: f.e, acct: f.adminID}, secret: f.e.addClient(oidcHatch)}
	if err := f.e.srv.syncChangeNeeds(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	two := prNeed(t, f.e, settingsTeam(t, f), changeNeedRef(in.ID, 2))
	path := "/api/needs/" + two.ID + "/decide"
	f.e.clock.Advance(SecretStepUpWindow + time.Minute)
	stale := te.needsToken(f.admin)
	rec := f.e.needsCall("POST", path, stale, `{"decision":"approve"}`)
	wantNeedsError(t, "stale sign-in", rec, http.StatusForbidden, "step_up_needed")
	if !strings.Contains(rec.Body.String(), `"link":"`+testPublicURL+`/installs/`+in.ID+`/changes/2"`) {
		t.Errorf("no link: %s", rec.Body.String())
	}
	wantNeedsError(t, "assistant", f.e.needsCall("POST", path, te.assistToken(stale).AccessToken, `{"decision":"approve"}`), http.StatusForbidden, "assistant_cannot_decide")
	if ds, _ := f.g.changeDecisions(); len(ds) != 0 {
		t.Fatalf("the server was asked: %v", ds)
	}
	again := f.e.browser("192.0.2.113")
	again.mustSignIn("boss@example.test", "a long test password")
	if rec := f.e.needsCall("POST", path, te.needsToken(again), `{"decision":"approve"}`); rec.Code != http.StatusOK {
		t.Fatalf("fresh sign-in: %d %s", rec.Code, rec.Body.String())
	}
	ds, bodies := f.g.changeDecisions()
	if acting, _ := bodies[0]["acting"].(map[string]any); len(ds) != 1 || ds[0] != "2 approve" || acting["member"] != subjectOf(f.adminID) {
		t.Fatalf("decisions %v %v", ds, bodies)
	}
}

// The approvers of an open change item follow the team: a developer
// marked after the item was made is added at the next sweep.
func TestChangeNeedApproversRefresh(t *testing.T) {
	f := queueTeam(t)
	team, in := settingsTeam(t, f), installOf(t, f)
	f.e.srv.syncChangeNeeds(context.Background(), in)
	if it := prNeed(t, f.e, team, changeNeedRef(in.ID, 2)); !slices.Equal(it.Approvers, []int64{f.adminID}) {
		t.Fatalf("before %v", it.Approvers)
	}
	if _, err := f.e.store.SetChangeApprover(team, f.devID, f.adminID, true, f.e.srv.now()); err != nil {
		t.Fatal(err)
	}
	f.e.srv.syncChangeNeeds(context.Background(), in)
	if it := prNeed(t, f.e, team, changeNeedRef(in.ID, 2)); !slices.Equal(it.Approvers, []int64{f.adminID, f.devID}) {
		t.Fatalf("after %v", it.Approvers)
	}
}
