package console

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// Add it back goes as the developer who asks (the gateway takes acting
// on it, so it waits for approval as theirs); a contributor may not.
func TestActingEnvWireGoesAsThePerson(t *testing.T) {
	f := newAppTeam(t)
	_, path := envApp(t, f)
	from := len(f.g.actingSeen())
	rec := f.dev.do("POST", path+"/wire", url.Values{"csrf": {f.dev.csrf(path)}, "component": {"web"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("developer wire: %d %s", rec.Code, between(rec.Body.String(), "<main", "</main>"))
	}
	got := actingOn(f, from, "POST", "/api/apps/")
	if len(got) != 1 || got[0] == nil || got[0].Role != string(RoleDeveloper) || got[0].Member != subjectOf(f.devID) {
		t.Fatalf("wire went as %+v", got)
	}
	rec = f.con.do("POST", path+"/wire", url.Values{"csrf": {f.con.csrf(path)}, "component": {"web"}})
	if rec.Code != http.StatusForbidden || len(actingOn(f, from, "POST", "/api/apps/")) != 1 {
		t.Fatalf("contributor wire: %d", rec.Code)
	}
}

// A restore needs Confirm it's you, and goes as the admin.
func TestActingRestoreConfirmsAndActsAsAdmin(t *testing.T) {
	f := newAppTeam(t)
	path := "/installs/" + f.adminIn + "/backups"
	f.e.clock.Advance(SecretStepUpWindow + 1)
	rec := f.admin.do("POST", path+"/restore", url.Values{"csrf": {f.admin.csrf(path)}, "item": {"app:" + strings.Repeat("e", 32)},
		"snapshot": {"abcdef12"}, "confirm": {"yes"}})
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), stepUpPath) || !strings.Contains(rec.Header().Get("Location"), "for=restore") {
		t.Fatalf("stale restore: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if n := f.auditCount("backup_restore_refused", "stack "+gwInstallID+" item app:"+strings.Repeat("e", 32)+" snapshot abcdef12: not confirmed recently"); n != 1 {
		t.Errorf("%d refusals audited", n)
	}
	if got := actingOn(f, 0, "POST", "/api/installs"); len(got) != 0 {
		t.Fatalf("a stale restore was sent: %+v", got)
	}
}

// A bought domain's deploy goes as who chose its app; when they left the
// team nothing is changed, the domain needs the team's input, and an
// admin choosing its app again points it as theirs.
func TestActingDomainPointer(t *testing.T) {
	p := newPointEnv(t)
	p.ownApp(shopSiteApp)
	p.payFor("")
	_, team := p.adminTeam()
	p.memberAs(RoleDeveloper)
	var leaverID int64
	if err := p.store.db.QueryRow(`SELECT id FROM accounts WHERE email = ?`, "member1@example.test").Scan(&leaverID); err != nil {
		t.Fatal(err)
	}
	if err := p.store.SetBoughtTarget(team, pointName, p.installID, shopSiteApp, leaverID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.store.db.Exec(`DELETE FROM memberships WHERE account_id = ?`, leaverID); err != nil {
		t.Fatal(err)
	}
	writes := len(recordWrites(p.reg))
	p.srv.pointBought(context.Background(), p.boughtNow())
	if n := p.upgrades(shopSiteApp); n != 0 || len(recordWrites(p.reg)) != writes {
		t.Fatalf("pointed after its chooser left: %d upgrades, %d writes", n, len(recordWrites(p.reg))-writes)
	}
	for _, where := range []string{"/domains", "/domains/" + pointName} {
		body := html.UnescapeString(plainText(p.admin().do("GET", where, nil).Body.String()))
		if !strings.Contains(body, "Needs your input") || !strings.Contains(body, domainPointerLeftText) {
			t.Errorf("%s: %s", where, body)
		}
	}
	// The admin chooses the same app again: pointed, as them.
	adminID, _ := p.adminTeam()
	n := len(p.gw.actingSeen())
	b := p.admin()
	rec := b.do("POST", "/domains/"+pointName+"/app", url.Values{"csrf": {b.csrf("/domains/" + pointName)}, "app": {p.appValue(shopSiteApp)}})
	if rec.Code != http.StatusOK {
		t.Fatalf("choose again: %d", rec.Code)
	}
	if d := p.boughtNow(); d.PointedAt == nil || d.PointedBy != adminID {
		t.Fatalf("bought %+v", d)
	}
	var got []string
	for _, c := range p.gw.actingSeen()[n:] {
		if c.Method == "POST" && c.Path == "/api/installs" && c.Acting != nil {
			got = append(got, c.Acting.Member+" "+c.Acting.Role)
		}
	}
	if len(got) != 1 || got[0] != subjectOf(adminID)+" admin" {
		t.Fatalf("the deploy's acting %v", got)
	}
}

// The console's own pushes that just read the gateway's release go by it:
// none to an older one even when no check-in says so, {"operator":true}
// to a newer one, and by the check-in when it is not known.
func TestActingConsoleAtLiveRelease(t *testing.T) {
	f := newAppTeam(t)
	in := *installOf(t, f)
	f.e.srv.uncheckedGatewayVersion = ""
	for _, tc := range []struct {
		checkin, live string
		operator      bool
	}{
		{"", "v0.3.14", false}, {"", minActingGatewayVersion, true}, {"", "", true},
		{"v0.3.14", minActingGatewayVersion, true}, {"v0.3.14", "", false}, {minActingGatewayVersion, "v0.3.14", false},
	} {
		if _, err := f.e.store.db.Exec(`UPDATE installs SET checkin_version = ?, last_checkin_at = ?`, tc.checkin, ts(f.e.clock.Now())); err != nil {
			t.Fatal(err)
		}
		if got := client.OperatorFrom(f.e.srv.asConsoleAt(context.Background(), in, tc.live)); got != tc.operator {
			t.Errorf("check-in %q, live %q: operator %v", tc.checkin, tc.live, got)
		}
	}
}

// Removing a template install forgets its apps as the person who removed
// it: each DELETE carries them, so a gateway that needs acting takes it.
func TestActingTemplateForgetGoesAsTheRunsPerson(t *testing.T) {
	e, a, g, _, id := templateSetup(t)
	loc := installGuests(t, e, a, id)
	ctx := context.Background()
	e.srv.AdvanceTemplates(ctx)
	g.finishRequests("done", "")
	for range 4 {
		e.srv.AdvanceTemplates(ctx)
	}
	if rec := a.do("POST", loc+"/remove", url.Values{"csrf": {a.csrf(loc)}, "confirm": {"guests"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d", rec.Code)
	}
	for range 2 {
		e.srv.AdvanceTemplates(ctx)
	}
	g.finishRequests("done", "")
	for range 2 {
		e.srv.AdvanceTemplates(ctx)
	}
	var runner int64
	if err := e.store.db.QueryRow(`SELECT account_id FROM template_installs`).Scan(&runner); err != nil {
		t.Fatal(err)
	}
	deletes := 0
	for _, c := range g.actingSeen() {
		if c.Method != http.MethodDelete || !strings.HasPrefix(c.Path, "/api/apps/") {
			continue
		}
		deletes++
		if c.Acting == nil || c.Acting.Member != subjectOf(runner) || c.Acting.Operator {
			t.Errorf("%s %s went as %+v, want member %d", c.Method, c.Path, c.Acting, runner)
		}
	}
	if deletes == 0 {
		t.Fatal("the removal forgot no app")
	}
}

// Without the run's person (they left the team), the forget step forgets
// nothing and says why.
func TestActingTemplateForgetWithoutThePerson(t *testing.T) {
	e := newEnv(t, "")
	res := e.srv.stepForgetApps(context.Background(), &templateInstall{}, nil, []templateStep{{Kind: runUnapp, Ref: "x"}})
	if res.state != "failed" || res.detail != sentence(errNoRunMember.Error()) {
		t.Fatalf("%+v", res)
	}
}

// The single-app forget step does the same: without the run's person it
// sends no delete (which would be refused, 428) and says why.
func TestActingTemplateForgetOneWithoutThePerson(t *testing.T) {
	e := newEnv(t, "")
	ops := &forgetOps{}
	res := e.srv.stepForget(context.Background(), &templateInstall{AppID: "a1"}, ops, nil, templateStep{})
	if res.state != "failed" || res.detail != sentence(errNoRunMember.Error()) || ops.deletes != 0 {
		t.Fatalf("%+v, %d deletes", res, ops.deletes)
	}
}

// A save that went live at once while a change to the settings waits
// says so after Saved, in the gateway's words, linked to that change;
// once the change no longer waits, the line goes.
func TestEnvSaveSaysAChangeWaits(t *testing.T) {
	f := newAppTeam(t)
	_, path := envApp(t, f)
	f.g.addChange(model.Change{Number: 6, Kind: model.ChangeKindSettings, State: model.ChangeWaitingApproval, AppName: "shop", Summary: "x",
		RequestedBy: model.ChangeActor{Member: subjectOf(f.devID)}, ApproverSet: model.ChangeApproversAny})
	f.g.mu.Lock()
	f.g.env.waiting = 6
	f.g.mu.Unlock()
	res := envPost(f.admin, path, url.Values{"value.0": {"Shop"}})
	if res.code != http.StatusSeeOther || !strings.Contains(res.loc, "done=saved") || !strings.Contains(res.loc, "waiting=6") {
		t.Fatalf("save: %d %q", res.code, res.loc)
	}
	page := f.admin.do("GET", res.loc, nil).Body.String()
	assertHas(t, "waiting", html.UnescapeString(page), envSavedText)
	assertHas(t, "waiting", html.UnescapeString(page), model.EnvWaitingWords(6))
	assertHas(t, "waiting", page, `href="/installs/`+f.adminIn+`/changes/6"`)
	// A number that is no change, or one that no longer waits: no line.
	if page := f.admin.do("GET", path+"?done=saved&waiting=99", nil).Body.String(); strings.Contains(page, "#99") {
		t.Error("a change that is not in is said to wait")
	}
}

// A change whose app moved outside the queue says so in its history, in
// the gateway's words, with what runs.
func TestChangeChangedOutsideEvent(t *testing.T) {
	f := newAppTeam(t)
	f.g.addChange(model.Change{Number: 8, Kind: model.ChangeKindCode, State: model.ChangeLive, AppName: "shop", Summary: "x",
		RequestedBy: model.ChangeActor{Member: subjectOf(f.devID)}, ApproverSet: model.ChangeApproversAny},
		model.ChangeEvent{Change: 8, At: f.e.clock.Now(), What: model.ChangeEventChangedOutside, Detail: "ArgoCD application shop: changed outside the queue: it runs web=example.test/shop:2."})
	page := html.UnescapeString(f.admin.do("GET", "/installs/"+f.adminIn+"/changes/8", nil).Body.String())
	assertHas(t, "history", page, "Changed outside the queue")
	assertHas(t, "history", page, "it runs web=example.test/shop:2")
	if changeEventWords[model.ChangeEventChangedOutside] != sentenceCase(gateway.ChangedOutsideWords) {
		t.Error("the event's words are not the gateway's")
	}
}

// An approved access request adds the asker as the approving admin.
func TestActingAccessApprovalGoesAsTheAdmin(t *testing.T) {
	f := newAccessFix(t)
	f.ask(f.dev, "", "")
	id := f.requests(reqOpen)[0].ID
	from := len(f.g.actingSeen())
	if r := f.decide(id, url.Values{"decision": {"approve"}, "for": {"7"}}); r.code != http.StatusOK {
		t.Fatalf("approve: %d", r.code)
	}
	got := actingOn(f.appTeam, from, "PATCH", "/api/apps/"+f.appID)
	if len(got) != 1 || got[0] == nil || got[0].Member != subjectOf(f.adminID) || got[0].Role != string(RoleAdmin) {
		t.Fatalf("the add went as %+v", got)
	}
}

// A revoked credential whose deletion the workspace holds is not said to
// be deleted: the page says it waits, with the change, and nothing is
// redeployed.
func TestActingRevokeHeldSaysItWaits(t *testing.T) {
	f := newAppTeam(t)
	bossCred := f.admin.mustAddCredential("openai.api_key", "Boss OpenAI", "me", openAIKey("H"))
	appID := installChat(t, f, bossCred)
	g := f.g
	g.apps[0].State, g.apps[0].Placed = "running", true
	for i := range g.requests {
		g.requests[i].State = "done"
	}
	g.holdCalls(7, "")
	queued := len(g.queued)
	rec := f.admin.do("POST", "/credentials/"+bossCred+"/revoke", url.Values{"csrf": {f.admin.csrf("/credentials")}, "app": {appRef(gwInstallID, appID)}})
	page := html.UnescapeString(rec.Body.String())
	if rec.Code != http.StatusOK || strings.Contains(page, "deleted its copy") || strings.Contains(page, "being redeployed") {
		t.Fatalf("revoke: %d %s", rec.Code, between(page, "<main", "</main>"))
	}
	assertHas(t, "held revoke", page, changeCredDeleteWaitsText)
	assertHas(t, "held revoke", page, "Revoked.")
	if !strings.Contains(rec.Body.String(), `/changes/7"`) {
		t.Error("the page does not link the change")
	}
	if len(g.queued) != queued {
		t.Fatalf("redeployed while the delete waits: %+v", g.queued[queued:])
	}
}

// setChangeState moves the fake's change n to st.
func (g *fakeGateway) setChangeState(n int64, st model.ChangeState) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := range g.chg.changes {
		if g.chg.changes[i].Number == n {
			g.chg.changes[i].State = st
		}
	}
}

// heldApproval asks as the developer and approves for "for", with the
// workspace holding the addition as change n: the request.
func heldApproval(t *testing.T, f *accessFix, n int64, forDays string) (string, *controlResult) {
	t.Helper()
	f.ask(f.dev, "", "")
	id := f.requests(reqOpen)[0].ID
	f.g.addChange(model.Change{Number: n, Kind: model.ChangeKindSettings, State: model.ChangeWaitingApproval, AppName: "crm", Summary: "x",
		RequestedBy: model.ChangeActor{Member: subjectOf(f.adminID)}, ApproverSet: model.ChangeApproversAny})
	f.g.holdCalls(n, "")
	r := f.decide(id, url.Values{"decision": {"approve"}, "for": {forDays}})
	f.g.mu.Lock()
	f.g.act.hold = nil
	f.g.mu.Unlock()
	return id, r
}

// A held 7-day approval is recorded at once with its end, waits (no
// mail, no decide form, a second approve refused), then goes live (mail)
// and the access sweep takes the person off when the 7 days end.
func TestActingAccessHeldTimedApprovalEnds(t *testing.T) {
	f := newAccessFix(t)
	id, r := heldApproval(t, f, 8, "7")
	body := html.UnescapeString(r.body)
	if r.code != http.StatusOK || strings.Contains(body, "Approved. They can open") || !strings.Contains(body, accessHeldText("crm")) || !strings.Contains(r.body, `/changes/8"`) {
		t.Fatalf("held approve: %d %s", r.code, between(r.body, "<main", "</main>"))
	}
	if strings.Contains(r.body, `name="decision"`) {
		t.Error("the page offers to decide again while the change waits")
	}
	got := f.requests(reqApproved)
	if len(got) != 1 || got[0].HeldChange != 8 || got[0].EndsAt.IsZero() || f.mails("access-decided:"+id) != 0 {
		t.Fatalf("recorded %+v, mails %d", got, f.mails("access-decided:"+id))
	}
	// A second approve while it waits is refused, in plain words.
	r = f.decide(id, url.Values{"decision": {"approve"}, "for": {"good"}})
	if r.code != http.StatusConflict || !strings.Contains(html.UnescapeString(r.body), accessWaitingRefusal(8)) {
		t.Fatalf("second approve: %d %s", r.code, between(r.body, "<main", "</main>"))
	}
	// Live: the sweep settles it and emails the asker.
	f.g.setChangeState(8, model.ChangeLive)
	f.e.srv.SweepAccess(t.Context())
	if got := f.requests(reqApproved); len(got) != 1 || got[0].HeldChange != 0 || f.mails("access-decided:"+id) != 1 {
		t.Fatalf("after live %+v, mails %d", got, f.mails("access-decided:"+id))
	}
	// The 7 days end: taken off.
	f.e.clock.Advance(7*24*time.Hour + time.Minute)
	f.e.srv.SweepAccess(t.Context())
	if ended := f.requests(reqEnded); len(ended) != 1 || ended[0].ID != id {
		t.Fatalf("not ended: %+v", f.requests(reqApproved))
	}
	if sets := f.accessSets(); !slices.Contains(sets, "remove="+itoa(f.devID)) {
		t.Fatalf("not taken off: %v", sets)
	}
}

// A held approval whose change is declined opens the request again, with
// no grant, the next time its page is seen.
func TestActingAccessHeldApprovalDeclinedReopens(t *testing.T) {
	f := newAccessFix(t)
	id, _ := heldApproval(t, f, 9, "7")
	f.g.setChangeState(9, model.ChangeDeclined)
	page := f.admin.do("GET", "/access/requests/"+id, nil).Body.String()
	if !strings.Contains(page, `name="decision"`) || strings.Contains(html.UnescapeString(page), accessHeldText("crm")) {
		t.Fatalf("not open again: %s", between(page, "<main", "</main>"))
	}
	open := f.requests(reqOpen)
	if len(open) != 1 || open[0].ID != id || open[0].HeldChange != 0 || !open[0].EndsAt.IsZero() || len(f.requests(reqApproved)) != 0 {
		t.Fatalf("open %+v approved %+v", open, f.requests(reqApproved))
	}
	if g, err := f.e.store.hasRunningGrant(f.team, open[0].StackID, open[0].AppID, f.devID); err != nil || g {
		t.Fatalf("a grant is still recorded: %v %v", g, err)
	}
	// It can be approved again.
	if r := f.decide(id, url.Values{"decision": {"approve"}, "for": {"7"}}); r.code != http.StatusOK || !strings.Contains(r.body, "Approved. They can open") {
		t.Fatalf("approve again: %d", r.code)
	}
}

// A held revoke that queued several changes says how many more wait with
// the one linked.
func TestAndMoreChanges(t *testing.T) {
	if got := andMoreChanges(4, 1); got != "The link is change #4; 1 more change waits with it." {
		t.Error(got)
	}
	if got := andMoreChanges(4, 2); !strings.Contains(got, "2 more changes") {
		t.Error(got)
	}
}

// countSets is how many of the fake's member changes were set.
func countSets(f *accessFix, set string) int {
	n := 0
	for _, s := range f.accessSets() {
		if s == set {
			n++
		}
	}
	return n
}

// A held 7-day approval whose time ends before its change goes live,
// while a later approval lets the person in: when the old change goes
// live they stay, and nobody is emailed "approved" for the ended one.
func TestActingAccessHeldExpiredKeepsALaterApproval(t *testing.T) {
	f := newAccessFix(t)
	a, _ := heldApproval(t, f, 8, "7")
	f.e.clock.Advance(7*24*time.Hour + time.Minute)
	f.e.srv.SweepAccess(t.Context())
	if ended, err := f.e.store.accessRequestOf(f.team, a); err != nil || ended.State != reqEnded || ended.HeldChange != 8 {
		t.Fatalf("not ended while waiting: %+v %v", ended, err)
	}
	// C: asked again, approved for good, live at once.
	f.g.changeApp(f.appID, func(ap *gateway.App) { ap.Members = nil })
	cr, err := f.e.store.createAccessRequest(accessRequest{TeamID: f.team, StackID: gwInstallID, AppID: f.appID, AppName: "crm", AccountID: f.devID}, f.e.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	c := cr.ID
	f.admin.mustSignIn("boss@example.test", "a long test password") // the 7 days ended the session
	if r := f.decide(c, url.Values{"decision": {"approve"}, "for": {"good"}}); r.code != http.StatusOK || !strings.Contains(r.body, "Approved. They can open") {
		t.Fatalf("approve C: %d", r.code)
	}
	removes := countSets(f, "remove="+itoa(f.devID))
	// The old change goes live: they stay.
	f.g.setChangeState(8, model.ChangeLive)
	f.e.srv.SweepAccess(t.Context())
	f.e.srv.SweepAccess(t.Context())
	if n := countSets(f, "remove="+itoa(f.devID)); n != removes {
		t.Fatalf("taken off although C lets them in: %v", f.accessSets())
	}
	if old, _ := f.e.store.accessRequestOf(f.team, a); old.HeldChange != 0 {
		t.Fatalf("still waiting: %+v", old)
	}
	if n := f.mails("access-decided:" + a); n != 0 {
		t.Fatalf("%d approved mails for an approval that had ended", n)
	}
}

// A held approval whose time ended is taken off when its change goes
// live, once; a live one is mailed once, however often it is settled.
func TestActingAccessHeldSettlesOnce(t *testing.T) {
	f := newAccessFix(t)
	id, _ := heldApproval(t, f, 8, "30")
	f.g.setChangeState(8, model.ChangeLive)
	for range 3 {
		f.e.srv.SweepAccess(t.Context())
		f.admin.do("GET", "/access/requests/"+id, nil)
	}
	if n := f.mails("access-decided:" + id); n != 1 {
		t.Fatalf("%d mails, want 1", n)
	}
	if n := f.auditCount("access_approval_live", "stack "+gwInstallID+" app "+f.appID+" account "+subjectOf(f.devID)); n != 1 {
		t.Fatalf("%d audits, want 1", n)
	}
}

// A change the gateway no longer has counts as not gone live: the
// request opens again.
func TestActingAccessHeldChangeGoneReopens(t *testing.T) {
	f := newAccessFix(t)
	id, _ := heldApproval(t, f, 9, "7")
	f.g.mu.Lock()
	f.g.chg.changes = nil
	f.g.mu.Unlock()
	f.admin.do("GET", "/access/requests/"+id, nil)
	if open := f.requests(reqOpen); len(open) != 1 || open[0].ID != id {
		t.Fatalf("not open again: %+v", f.requests(reqApproved))
	}
}

// The sweep settles every waiting approval, past one batch.
func TestActingAccessHeldSweepPages(t *testing.T) {
	f := newAccessFix(t)
	for i := range accessSweepBatch + 5 {
		_, err := f.e.store.db.Exec(`INSERT INTO access_requests (id, team_id, stack_id, app_id, app_name, account_id, state, decided_at, created_at, held_change)
			VALUES (?, ?, 'gone', ?, 'x', ?, 'approved', ?, ?, 3)`, fmt.Sprintf("%024d", i), f.team, fmt.Sprintf("app%d", i), f.devID, ts(f.e.clock.Now()), ts(f.e.clock.Now()))
		if err != nil {
			t.Fatal(err)
		}
	}
	f.e.srv.SweepAccess(t.Context())
	var n int
	if err := f.e.store.db.QueryRow(`SELECT count(*) FROM access_requests WHERE held_change IS NOT NULL`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d still waiting (%v)", n, err)
	}
}

// heldForgetOf forgets chat's record as the admin, held as change n: the
// app page's path and the app.
func heldForgetOf(t *testing.T, f *appTeam, n int64) (string, string, string) {
	t.Helper()
	cred := f.admin.mustAddCredential("openai.api_key", "Boss OpenAI", "me", openAIKey("F"))
	appID := installChat(t, f, cred)
	f.g.apps[0].State, f.g.apps[0].Placed, f.g.apps[0].DataKept = "removed", false, false
	f.g.addChange(model.Change{Number: n, Kind: model.ChangeKindSettings, State: model.ChangeWaitingApproval, AppName: "chat", Summary: "x",
		RequestedBy: model.ChangeActor{Member: subjectOf(f.adminID)}, ApproverSet: model.ChangeApproversAny})
	f.g.mu.Lock()
	f.g.appDeleteHold = n // the gateway keeps the app while it waits
	f.g.mu.Unlock()
	path := "/installs/" + f.adminIn + "/apps/" + appID
	rec := f.admin.do("POST", path+"/forget", url.Values{"csrf": {f.admin.csrf(path)}, "confirm": {"chat"}})
	if loc := rec.Header().Get("Location"); rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, path) {
		t.Fatalf("held forget: %d %q", rec.Code, loc)
	}
	return path, appID, cred
}

// A held forget keeps the console's record; the app page says it waits
// and refuses a second forget; once the change is live the sweep drops
// the record and its bindings, once.
func TestActingAppForgetHeldThenLive(t *testing.T) {
	f := newAppTeam(t)
	path, appID, cred := heldForgetOf(t, f, 5)
	m, _ := f.e.store.MembershipOf(f.adminID)
	if _, err := f.e.store.StackApp(m.TeamID, gwInstallID, appID); err != nil {
		t.Fatalf("the record went before its change: %v", err)
	}
	page := f.admin.do("GET", path, nil).Body.String()
	assertHas(t, "waiting", html.UnescapeString(page), appForgetWaitsText)
	assertHas(t, "waiting", page, `/changes/5"`)
	deletes := len(f.g.appDeletes)
	rec := f.admin.do("POST", path+"/forget", url.Values{"csrf": {f.admin.csrf(path)}, "confirm": {"chat"}})
	if rec.Code != http.StatusConflict || !strings.Contains(html.UnescapeString(rec.Body.String()), appForgetWaitingRefusal(5)) || len(f.g.appDeletes) != deletes {
		t.Fatalf("second forget: %d", rec.Code)
	}
	f.g.setChangeState(5, model.ChangeLive)
	f.g.mu.Lock()
	f.g.apps = nil // the change deleted the app
	f.g.mu.Unlock()
	for range 2 {
		f.e.srv.SweepAccess(t.Context())
	}
	if _, err := f.e.store.StackApp(m.TeamID, gwInstallID, appID); err == nil {
		t.Fatal("the record outlived its live change")
	}
	if _, err := f.e.srv.vault.BindingOf(t.Context(), m.TeamID, cred, appRef(gwInstallID, appID)); err == nil {
		t.Error("the binding outlived the change")
	}
	if n, _ := f.e.store.heldForget(m.TeamID, gwInstallID, appID); n != 0 {
		t.Error("the held row stayed")
	}
	if n := f.auditCount("app_forgotten", "stack "+gwInstallID+" app "+appID+" change 5"); n != 1 {
		t.Fatalf("%d audits, want 1", n)
	}
}

// A held forget whose change is declined, or gone, keeps the record and
// clears the wait.
func TestActingAppForgetHeldNotLive(t *testing.T) {
	for _, gone := range []bool{false, true} {
		f := newAppTeam(t)
		path, appID, _ := heldForgetOf(t, f, 6)
		if gone {
			f.g.mu.Lock()
			f.g.chg.changes = nil
			f.g.mu.Unlock()
		} else {
			f.g.setChangeState(6, model.ChangeDeclined)
		}
		f.admin.do("GET", path, nil)
		f.e.srv.SweepAccess(t.Context())
		m, _ := f.e.store.MembershipOf(f.adminID)
		if _, err := f.e.store.StackApp(m.TeamID, gwInstallID, appID); err != nil {
			t.Fatalf("gone %v: the record went: %v", gone, err)
		}
		if n, _ := f.e.store.heldForget(m.TeamID, gwInstallID, appID); n != 0 {
			t.Fatalf("gone %v: still waiting", gone)
		}
		if page := f.admin.do("GET", path, nil).Body.String(); strings.Contains(html.UnescapeString(page), appForgetWaitsText) {
			t.Fatalf("gone %v: the page still says it waits", gone)
		}
	}
}

// forgetOps holds every forget under change 30 and answers its state.
type forgetOps struct {
	templateOps
	deletes int
	state   model.ChangeState
}

func (o *forgetOps) DeleteAppActing(ctx context.Context, id string, a gateway.ChangeActing) (int64, error) {
	o.deletes++
	return 30, nil
}

func (o *forgetOps) RequestDeploy(ctx context.Context, in gateway.ConsoleDeployRequest) (model.ChangeAnswer, error) {
	return model.ChangeAnswer{}, nil
}

func (o *forgetOps) GetChange(ctx context.Context, n int64) (gateway.ChangeView, error) {
	return gateway.ChangeView{Change: model.Change{Number: n, State: o.state}}, nil
}

// A stack removal's held forgets keep the apps' records and wait for
// their change, asking only once; live, the records go.
func TestActingTemplateForgetAppsWaitsForItsChange(t *testing.T) {
	f := newAppTeam(t)
	m, _ := f.e.store.MembershipOf(f.adminID)
	ti := &templateInstall{TeamID: m.TeamID, StackID: gwInstallID}
	if err := f.e.store.InsertStackApp(stackApp{TeamID: m.TeamID, StackID: gwInstallID, AppID: "a1", URL: "https://example.test", KeySHA256: "x", AppName: "one", CreatedAt: f.e.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	ops := &forgetOps{state: model.ChangeWaitingApproval}
	ctx := withRunActing(context.Background(), &gateway.ChangeActing{Member: subjectOf(f.adminID), Role: "admin"})
	steps := []templateStep{{Kind: runUnapp, Ref: "app=a1"}}
	for range 2 {
		if res := f.e.srv.stepForgetApps(ctx, ti, ops, steps); res.state != "running" || !strings.Contains(res.detail, "change #30") {
			t.Fatalf("%+v", res)
		}
	}
	if _, err := f.e.store.StackApp(m.TeamID, gwInstallID, "a1"); err != nil || ops.deletes != 1 {
		t.Fatalf("record %v, %d deletes", err, ops.deletes)
	}
	ops.state = model.ChangeLive
	if res := f.e.srv.stepForgetApps(ctx, ti, ops, steps); res.state != "done" {
		t.Fatalf("%+v", res)
	}
	if _, err := f.e.store.StackApp(m.TeamID, gwInstallID, "a1"); err == nil {
		t.Fatal("the record outlived its live change")
	}
}

// The change queue's console migrations follow the private network's
// (60), in order, with none between: 61 acting, 62 held access, 63 held
// forgets.
func TestActingMigrationsFollowTheNetwork(t *testing.T) {
	want := []string{networkMigration, actingMigration, accessHeldMigration, heldForgetMigration}
	if len(migrations) < 63 {
		t.Fatalf("%d migrations, want at least 63", len(migrations))
	}
	for i, m := range want {
		if migrations[59+i] != m {
			t.Errorf("migration %d is not the one expected", 60+i)
		}
	}
}
