package console

import (
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// queueTeam is an app team with three changes on its workspace's queue:
// #1 asked by the developer and waiting, #2 asked by the contributor and
// waiting, #3 approved and scheduled, #4 declined.
func queueTeam(t *testing.T) *appTeam {
	t.Helper()
	f := newAppTeam(t)
	at := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	dev := model.ChangeActor{Member: subjectOf(f.devID), Email: "dev@example.test", Role: model.RoleDeveloper, Key: "member:" + subjectOf(f.devID), Client: "dyn-hatch"}
	f.g.addChange(model.Change{Number: 1, Kind: model.ChangeKindCode, State: model.ChangeWaitingApproval, AppName: "crm", Summary: "New pricing page",
		Risk: model.ChangeRiskDesign, Repo: "yard/crm", Commit: strings.Repeat("a", 40), PreviewURL: "https://preview.example.com/1", RequestedBy: dev,
		ApprovalNeeded: true, ApproverSet: model.ChangeApproversAny, OpenedAt: at},
		model.ChangeEvent{Seq: 1, Change: 1, At: at, What: model.ChangeEventOpened, Actor: &dev})
	con := model.ChangeActor{Member: "999999", Email: "con@example.test", Role: model.RoleContributor}
	f.g.addChange(model.Change{Number: 2, Kind: model.ChangeKindSettings, State: model.ChangeWaitingApproval, AppName: "crm", Summary: "Turn on sign-up",
		Risk: model.ChangeRiskFeature, RequestedBy: con, ApprovalNeeded: true, ApproverSet: model.ChangeApproversAny, OpenedAt: at})
	boss := model.ChangeActor{Member: subjectOf(f.adminID), Email: "boss@example.test", Role: model.RoleAdmin}
	f.g.addChange(model.Change{Number: 3, Kind: model.ChangeKindCode, State: model.ChangeScheduled, AppName: "shop", Summary: "Footer links",
		Risk: model.ChangeRiskContent, RequestedBy: boss, DecidedBy: &boss, GoesLiveAt: at.Add(24 * time.Hour), OpenedAt: at})
	f.g.addChange(model.Change{Number: 4, Kind: model.ChangeKindRemove, State: model.ChangeDeclined, AppName: "old", Summary: "Remove old",
		Risk: model.ChangeRiskData, RequestedBy: dev, DecidedBy: &boss, DecisionNote: "Still in use", OpenedAt: at})
	return f
}

// assertChangePage is assertCustomerPage for the change queue's pages,
// which say "live" ("Go live now", "going live"): it describes when a
// change takes effect, not the service's health. Every other banned word,
// "failed" included, still fails.
func assertChangePage(t *testing.T, name, body string, must ...string) {
	t.Helper()
	for _, p := range customerPageProblems(body, must...) {
		if l := strings.ToLower(p); strings.HasPrefix(l, `says "live"`) {
			continue
		}
		t.Errorf("%s: %s", name, p)
	}
}

// assertHas fails for each part body lacks.
func assertHas(t *testing.T, name, body string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(body, p) {
			t.Errorf("%s lacks %s", name, p)
		}
	}
}

// changePath is change n's page on f's workspace.
func changePath(f *appTeam, n int) string {
	return "/installs/" + f.adminIn + "/changes/" + strconv.Itoa(n)
}

// decide posts decision d on change n as b.
func decide(b *browser, f *appTeam, n int, d model.ChangeDecision, form url.Values) *httpResult {
	if form == nil {
		form = url.Values{}
	}
	form.Set("csrf", b.csrf(changePath(f, n)))
	rec := b.do("POST", changePath(f, n)+"/"+string(d), form)
	return &httpResult{code: rec.Code, body: rec.Body.String()}
}

// Every kind, risk and event has its words.
func TestChangeWordsCoverEverything(t *testing.T) {
	for k := range model.ChangeKindRules {
		if changeKindWords[k] == "" {
			t.Errorf("kind %s has no words", k)
		}
	}
	for _, r := range model.ChangeRisks {
		if changeRiskWords[r] == "" {
			t.Errorf("risk %s has no words", r)
		}
	}
	for _, e := range []model.ChangeEventWhat{model.ChangeEventOpened, model.ChangeEventCandidates, model.ChangeEventReady, model.ChangeEventApproved,
		model.ChangeEventAutoApproved, model.ChangeEventDeclined, model.ChangeEventCancelled, model.ChangeEventSuperseded, model.ChangeEventExpired,
		model.ChangeEventApprovalLost, model.ChangeEventGoLiveNow, model.ChangeEventGoingLive, model.ChangeEventLive, model.ChangeEventFailed, model.ChangeEventRolledBack,
		model.ChangeEventChangedOutside, model.ChangeEventClosed} {
		if changeEventWords[e] == "" {
			t.Errorf("event %s has no words", e)
		}
	}
	for _, d := range model.ChangeDecisions {
		if w := changeDecisionWords[d]; w.Button == "" || w.Done == "" {
			t.Errorf("decision %s has no words", d)
		}
	}
	for _, p := range []stepUpPurpose{stepUpSecrets, stepUpChanges, stepUpChangeRules} {
		if w := stepUpWords[p]; w.Text == "" || w.Needs == "" {
			t.Errorf("step-up %s has no words", p)
		}
	}
}

// The Changes page lists what waits (a row the viewer may decide marked
// "You can decide"),
// what is scheduled and what ended, each in the model's own state words,
// with who asked.
func TestChangesPageLists(t *testing.T) {
	f := queueTeam(t)
	page := f.admin.do("GET", "/installs/"+f.adminIn+"/changes", nil).Body.String()
	assertChangePage(t, "changes", page, changeGroupTitles[changeGroupYours], changeGroupTitles[changeGroupScheduled], changeGroupTitles[changeGroupDone],
		"New pricing page", "Footer links", "Remove old", model.ChangeWaitingApproval.Words(), model.ChangeScheduled.Words(), model.ChangeDeclined.Words(),
		personName("dev@example.test"))
	// Each row is one link, the whole row; the first change is open
	// beside the list and its row is marked.
	assertHas(t, "changes", page, `class="cq-row" href="`+changePath(f, 1)+`"`, `aria-current="page"`, `id="cq-title"`)
	yours := between(page, `id="cq-g-yours"`, `</section>`)
	if !strings.Contains(yours, `data-change="1"`) || !strings.Contains(yours, `data-change="2"`) || strings.Contains(yours, `data-change="3"`) {
		t.Error("the admin's group is wrong")
	}
	if done := between(page, `id="cq-g-done"`, `</section>`); !strings.Contains(done, `data-change="4"`) || strings.Contains(done, `data-change="1"`) {
		t.Error("the done group is wrong")
	}
	// No column that is empty for most rows: no risk, no "Goes live" dash.
	list := between(page, `class="cq-list"`, `</nav>`)
	if strings.Contains(list, changeRiskWords[model.ChangeRiskDesign]) || strings.Contains(list, "—") {
		t.Error("the list carries the old columns")
	}
	// A developer who may not approve sees the changes waiting for
	// someone else, not for them; a contributor reads the page too.
	dev := f.dev.do("GET", "/installs/"+f.adminIn+"/changes", nil).Body.String()
	if strings.Contains(dev, `id="cq-g-yours"`) || !strings.Contains(dev, `id="cq-g-waiting"`) {
		t.Error("a developer who may not approve is asked")
	}
	if rec := f.con.do("GET", "/installs/"+f.adminIn+"/changes", nil); rec.Code != http.StatusOK {
		t.Fatalf("contributor: %d", rec.Code)
	}
}

// A change's own address opens it beside the list, its row marked; an
// unknown number is not found.
func TestChangePageOpensBesideTheList(t *testing.T) {
	f := queueTeam(t)
	page := f.admin.do("GET", changePath(f, 3), nil).Body.String()
	assertHas(t, "change 3", page, `class="cq cq-picked"`, `href="`+changePath(f, 3)+`" data-change="3" aria-current="page"`, "Footer links", "All changes")
	if strings.Contains(between(page, `data-change="1"`, `</a>`), "aria-current") {
		t.Error("another row is marked")
	}
	if rec := f.admin.do("GET", changePath(f, 99), nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown change: %d", rec.Code)
	}
}

// Decline asks for its reason only once it is chosen; a decline that
// came back with a problem opens it again with the reason kept.
func TestChangeDeclineAsksForItsReasonWhenChosen(t *testing.T) {
	f := queueTeam(t)
	page := f.admin.do("GET", changePath(f, 1), nil).Body.String()
	if !strings.Contains(page, `<details class="cq-decline">`) {
		t.Fatal("the reason box shows before Decline is chosen")
	}
	if !strings.Contains(page, "You can decide until ") {
		t.Error("no line saying how long the sign-in lets them decide")
	}
	res := decide(f.admin, f, 1, model.ChangeDecline, url.Values{"reason": {strings.Repeat("x", model.MaxChangeSummary+1)}})
	if res.code != http.StatusBadRequest || !strings.Contains(res.body, `<details class="cq-decline" open>`) {
		t.Fatalf("decline came back: %d", res.code)
	}
}

// An admin approves a member's change after a recent sign-in: the gateway
// gets the decision with the admin acting, and it is audited.
func TestChangeAdminApproves(t *testing.T) {
	f := queueTeam(t)
	page := f.admin.do("GET", changePath(f, 1), nil).Body.String()
	assertChangePage(t, "change", page, "New pricing page", "yard/crm", "given by the requester", "https://preview.example.com/1",
		changeEventWords[model.ChangeEventOpened], "Why you decline it", personName("dev@example.test"), "through an AI app", changeRiskWords[model.ChangeRiskDesign])
	assertHas(t, "change", page, `action="`+changePath(f, 1)+`/approve"`)
	res := decide(f.admin, f, 1, model.ChangeApprove, nil)
	if res.code != http.StatusOK || !strings.Contains(res.body, html.EscapeString(changeDecisionWords[model.ChangeApprove].Done)) {
		t.Fatalf("approve: %d %s", res.code, between(res.body, "<main", "</main>"))
	}
	ds, bodies := f.g.changeDecisions()
	if len(ds) != 1 || ds[0] != "1 approve" {
		t.Fatalf("decisions %v", ds)
	}
	acting, _ := bodies[0]["acting"].(map[string]any)
	if acting["member"] != subjectOf(f.adminID) || acting["role"] != model.RoleAdmin || acting["email"] != "boss@example.test" {
		t.Fatalf("acting %v", acting)
	}
	if n := f.auditCount("change_decided", "install "+f.adminIn+" change 1 approve"); n != 1 {
		t.Fatalf("%d audit rows", n)
	}
}

// The requester's own change: the buttons are off with the line saying
// why, and a forged post is refused before the gateway.
func TestChangeOwnIsOff(t *testing.T) {
	f := queueTeam(t)
	if _, err := f.e.store.SetChangeApprover(settingsTeam(t, f), f.devID, f.adminID, true, f.e.srv.now()); err != nil {
		t.Fatal(err)
	}
	page := f.dev.do("GET", changePath(f, 1), nil).Body.String()
	assertChangePage(t, "own change", page, changeOwnText)
	if strings.Contains(page, `/approve"`) || strings.Contains(page, `/decline"`) {
		t.Fatal("the requester is offered Approve or Decline")
	}
	if res := decide(f.dev, f, 1, model.ChangeApprove, nil); res.code != http.StatusForbidden || !strings.Contains(res.body, html.EscapeString(changeOwnText)) {
		t.Fatalf("forged approve: %d", res.code)
	}
	if ds, _ := f.g.changeDecisions(); len(ds) != 0 {
		t.Fatalf("reached the gateway: %v", ds)
	}
}

// A developer an admin did not mark may not approve; once marked, they
// approve someone else's change as themselves.
func TestChangeApproverRight(t *testing.T) {
	f := queueTeam(t)
	if res := decide(f.dev, f, 2, model.ChangeApprove, nil); res.code != http.StatusForbidden || !strings.Contains(res.body, html.EscapeString(changeNotApproverText)) {
		t.Fatalf("unmarked: %d", res.code)
	}
	if _, err := f.e.store.SetChangeApprover(settingsTeam(t, f), f.devID, f.adminID, true, f.e.srv.now()); err != nil {
		t.Fatal(err)
	}
	if res := decide(f.dev, f, 2, model.ChangeApprove, nil); res.code != http.StatusOK {
		t.Fatalf("marked: %d %s", res.code, between(res.body, "<main", "</main>"))
	}
	ds, bodies := f.g.changeDecisions()
	if len(ds) != 1 || ds[0] != "2 approve" {
		t.Fatalf("decisions %v", ds)
	}
	if acting, _ := bodies[0]["acting"].(map[string]any); acting["member"] != subjectOf(f.devID) || acting["role"] != model.RoleDeveloper {
		t.Fatalf("acting %v", acting)
	}
	// A contributor never decides.
	if res := decide(f.con, f, 1, model.ChangeDecline, url.Values{"reason": {"no"}}); res.code != http.StatusForbidden {
		t.Fatalf("contributor: %d", res.code)
	}
}

// A change that asks for an admin is off for an approver who is not one.
func TestChangeAdminsOnly(t *testing.T) {
	f := newAppTeam(t)
	f.g.addChange(model.Change{Number: 7, Kind: model.ChangeKindCode, State: model.ChangeWaitingApproval, AppName: "crm", Summary: "x",
		RequestedBy: model.ChangeActor{Member: "424242"}, ApproverSet: model.ChangeApproversAdmins})
	if _, err := f.e.store.SetChangeApprover(settingsTeam(t, f), f.devID, f.adminID, true, f.e.srv.now()); err != nil {
		t.Fatal(err)
	}
	if res := decide(f.dev, f, 7, model.ChangeApprove, nil); res.code != http.StatusForbidden || !strings.Contains(res.body, changeAdminsOnlyText) {
		t.Fatalf("admins only: %d", res.code)
	}
}

// Declining needs a reason, and the gateway gets it.
func TestChangeDeclineNeedsReason(t *testing.T) {
	f := queueTeam(t)
	if res := decide(f.admin, f, 1, model.ChangeDecline, url.Values{"reason": {"  "}}); res.code != http.StatusBadRequest || !strings.Contains(res.body, changeReasonText) {
		t.Fatalf("no reason: %d", res.code)
	}
	if res := decide(f.admin, f, 1, model.ChangeDecline, url.Values{"reason": {"The copy is not final"}}); res.code != http.StatusOK {
		t.Fatalf("decline: %d", res.code)
	}
	ds, bodies := f.g.changeDecisions()
	if len(ds) != 1 || ds[0] != "1 decline" || bodies[0]["reason"] != "The copy is not final" {
		t.Fatalf("decisions %v %v", ds, bodies)
	}
}

// Fifteen minutes after sign-in, deciding needs Confirm it's you for
// approving changes: the page says so and links there, and a post is
// refused before the gateway.
func TestChangeNeedsStepUp(t *testing.T) {
	f := queueTeam(t)
	f.e.clock.Advance(time.Hour)
	page := f.admin.do("GET", changePath(f, 1), nil).Body.String()
	href := stepUpHrefFor(changePath(f, 1), stepUpChanges)
	// The main button itself says to sign in, and goes to Confirm it's
	// you, coming back here; no Approve that would only be refused.
	assertChangePage(t, "stale change", page, changeStepUpApprove, changeStepUpHelp)
	assertHas(t, "stale change", page, `<a class="btn" href="`+html.EscapeString(href)+`">`+changeStepUpApprove+`</a>`)
	if strings.Contains(page, `/approve"`) {
		t.Error("an Approve the console would refuse is offered")
	}
	// Someone signed in who opens the sign-in page on the way back here
	// is sent to Confirm it's you, not straight back.
	signin := f.admin.do("GET", "/signin?next="+url.QueryEscape(changePath(f, 1)), nil)
	if loc := signin.Header().Get("Location"); signin.Code != http.StatusSeeOther || loc != stepUpHrefFor(changePath(f, 1), stepUpChanges) {
		t.Errorf("signed-in sign-in page: %d to %q", signin.Code, loc)
	}
	// Any other page goes on as before: no password asked for nothing.
	other := f.admin.do("GET", "/signin?next="+url.QueryEscape("/installs/"+f.adminIn+"/apps"), nil)
	if loc := other.Header().Get("Location"); loc != "/installs/"+f.adminIn+"/apps" {
		t.Errorf("signed-in sign-in page to another page went to %q", loc)
	}
	if res := decide(f.admin, f, 1, model.ChangeApprove, nil); res.code != http.StatusForbidden {
		t.Fatalf("stale approve: %d", res.code)
	}
	if ds, _ := f.g.changeDecisions(); len(ds) != 0 {
		t.Fatalf("reached the gateway: %v", ds)
	}
	confirm := f.admin.do("GET", href, nil).Body.String()
	if !strings.Contains(confirm, "Approving or declining changes needs your password") || !strings.Contains(confirm, `name="for" value="changes"`) {
		t.Fatalf("the confirm page: %s", between(confirm, "<main", "</main>"))
	}
	// Cancelling needs no step-up: it only stops a change.
	if res := decide(f.admin, f, 1, model.ChangeCancel, nil); res.code != http.StatusOK {
		t.Fatalf("cancel: %d", res.code)
	}
}

// Go live now is an admin's, on an approved change; a gateway refusal
// (a freeze) is shown in its words.
func TestChangeGoLiveNow(t *testing.T) {
	f := queueTeam(t)
	if page := f.dev.do("GET", changePath(f, 3), nil).Body.String(); strings.Contains(page, "/go-live-now") {
		t.Fatal("a developer is offered Go live now")
	}
	if res := decide(f.dev, f, 3, model.ChangeGoLiveNow, nil); res.code != http.StatusForbidden {
		t.Fatalf("developer: %d", res.code)
	}
	f.g.mu.Lock()
	f.g.chg.refuse = "A freeze is on until 2026-12-27: nothing goes live, not even now."
	f.g.mu.Unlock()
	if res := decide(f.admin, f, 3, model.ChangeGoLiveNow, nil); res.code != http.StatusConflict || !strings.Contains(res.body, "A freeze is on until 2026-12-27") {
		t.Fatalf("frozen: %d %s", res.code, between(res.body, "<main", "</main>"))
	}
}

// An unknown change, a bad number and an unknown decision are the same
// plain 404.
func TestChangeNotFound(t *testing.T) {
	f := queueTeam(t)
	for _, p := range []string{changePath(f, 99), "/installs/" + f.adminIn + "/changes/x", "/installs/" + f.adminIn + "/changes/0"} {
		if rec := f.admin.do("GET", p, nil); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "Change not found") {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
	if res := decide(f.admin, f, 1, "merge", nil); res.code != http.StatusNotFound {
		t.Fatalf("unknown decision: %d", res.code)
	}
}

// A change that didn't go live says so in plain words, and the gateway's
// lists and text are bounded on its page.
func TestChangePageWordsAndBounds(t *testing.T) {
	f := queueTeam(t)
	var pages []string
	for i := range model.MaxChangePages + 10 {
		pages = append(pages, "/pg-"+itoa(int64(i)))
	}
	long := strings.Repeat("x", 3*maxShownField)
	f.g.addChange(model.Change{Number: 9, Kind: model.ChangeKindCode, State: model.ChangeScheduled, AppName: "crm", Summary: "Bounds",
		RequestedBy: model.ChangeActor{Member: "424242"}, Pages: pages, Checks: []string{long}, ApproverSet: model.ChangeApproversAny},
		model.ChangeEvent{Seq: 1, Change: 9, What: model.ChangeEventFailed, Detail: long})
	page := f.admin.do("GET", changePath(f, 9), nil).Body.String()
	assertChangePage(t, "change 9", page, "Didn't go live")
	if n := strings.Count(page, "/pg-"); n != model.MaxChangePages {
		t.Errorf("%d pages shown", n)
	}
	if strings.Contains(page, strings.Repeat("x", maxShownField+1)) {
		t.Error("gateway text is shown unbounded")
	}
}

// A site admin viewing an account decides none of its changes: the page
// says why instead of offering a sign-in they could never finish, and the
// sign-in page sends them on as before.
func TestChangeViewAsDecidesNothing(t *testing.T) {
	e := newInstallEnv(t)
	admin, _ := e.signedInSiteAdmin("admin@example.test", "192.0.2.190")
	cust, custID := e.signedInBrowser("cust@example.test", "192.0.2.191")
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	in := cust.mustAddInstall("Cust box", g.URL(), gwKeyA)
	g.addChange(model.Change{Number: 1, Kind: model.ChangeKindCode, State: model.ChangeWaitingApproval, AppName: "crm", Summary: "New pricing page",
		RequestedBy: model.ChangeActor{Email: "dev@example.test"}, ApprovalNeeded: true, ApproverSet: model.ChangeApproversAny, OpenedAt: e.clock.Now()})
	beginView(t, admin, custID)
	path := "/installs/" + in + "/changes/1"
	page := admin.do("GET", path, nil).Body.String()
	assertHas(t, "viewed change", page, html.EscapeString(changeViewAsText))
	for _, bad := range []string{changeStepUpApprove, `/approve"`, `/cancel"`} {
		if strings.Contains(page, bad) {
			t.Errorf("an admin viewing the account is offered %s", bad)
		}
	}
	if rec := admin.do("GET", "/signin?next="+url.QueryEscape(path), nil); rec.Header().Get("Location") != path {
		t.Errorf("viewing admin's sign-in page went to %q", rec.Header().Get("Location"))
	}
}
