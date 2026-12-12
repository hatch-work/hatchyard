package console

import (
	"html"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// accessFix is newAppTeam's team with its server's front door ready and
// one app, crm, that only the admin may open.
type accessFix struct {
	*appTeam
	gw             int64
	appID, appPath string
	reqPath, rawGW string
	team           int64
	conID          int64
}

func newAccessFix(t *testing.T) *accessFix {
	t.Helper()
	f := &accessFix{appTeam: newAppTeam(t)}
	f.team = teamOf(t, f.e, f.adminID)
	con, err := f.e.store.AccountByEmail("con@example.test")
	if err != nil {
		t.Fatal(err)
	}
	f.conID = con.ID
	f.appID, f.appPath = controlApp(t, f.appTeam, "uptime-kuma", "crm", "running")
	f.g.changeApp(f.appID, func(a *gateway.App) {
		a.Access, a.Members, a.AllowMode = gateway.AccessMembers, []int64{f.adminID}, gateway.AllowAnyone
	})
	f.gw = readyDoor(t, f.e, f.team, f.adminIn)
	f.rawGW = gwNum(f.gw)
	f.reqPath = accessRequestPath + "?" + url.Values{"install": {f.rawGW}, "app": {"crm"}}.Encode()
	return f
}

// readyDoor gives install row of team a door client its gateway took, with
// sign-in on, and returns the gateway's number.
func readyDoor(t *testing.T, e *testEnv, team int64, row string) int64 {
	t.Helper()
	if err := e.store.setInstallSignIn(team, row, true); err != nil {
		t.Fatal(err)
	}
	in, err := e.store.Install(team, row)
	if err != nil {
		t.Fatal(err)
	}
	g, err := e.store.ensureGateway(in, in.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.putDoorClient(g.ID, doorClientID(g.ID), doorClientName, newDoorSecret{Hash: hashToken("s"), KeyHash: "k", Sealed: []byte("x")}, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.store.markDoorPushed(g.ID, hashToken("s"), e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	return g.ID
}

// ask posts the request form as b with reason; csrf "" fetches a good one.
func (f *accessFix) ask(b *browser, reason, csrf string) *controlResult {
	f.e.t.Helper()
	if csrf == "" {
		csrf = b.csrf(f.reqPath)
	}
	rec := b.do("POST", accessRequestPath, url.Values{"csrf": {csrf}, "install": {f.rawGW}, "app": {"crm"}, "reason": {reason}})
	return &controlResult{code: rec.Code, loc: rec.Header().Get("Location"), body: rec.Body.String()}
}

func (f *accessFix) requests(state string) []accessRequest {
	f.e.t.Helper()
	rs, err := f.e.store.accessList(`WHERE state = ? ORDER BY created_at, id`, state)
	if err != nil {
		f.e.t.Fatal(err)
	}
	return rs
}

func (f *accessFix) accessSets() []string {
	f.g.mu.Lock()
	defer f.g.mu.Unlock()
	return slices.Clone(f.g.accessSets)
}

// Someone not on the server's team is told to ask to be invited, whatever
// the link names; nothing of the team's server or app shows.
func TestAccessRequestOutsideTheTeam(t *testing.T) {
	f := newAccessFix(t)
	out, _ := f.e.signedInBrowser("out@example.test", "192.0.2.180")
	for _, path := range []string{f.reqPath, accessRequestPath + "?install=999999&app=crm", accessRequestPath + "?install=" + f.rawGW + "&app=nope"} {
		rec := out.do("GET", path, nil)
		body := rec.Body.String()
		if rec.Code != http.StatusForbidden || !strings.Contains(body, "Ask a team admin to invite you") || strings.Contains(body, `name="reason"`) {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
	// Their POST is refused the same way, with nothing made.
	tok := out.csrf("/account")
	rec := out.do("POST", accessRequestPath, url.Values{"csrf": {tok}, "install": {f.rawGW}, "app": {"crm"}})
	if rec.Code != http.StatusForbidden || len(f.requests(reqOpen)) != 0 {
		t.Fatalf("outsider's request: %d, %d made", rec.Code, len(f.requests(reqOpen)))
	}
	// A link that is not right.
	for _, q := range []string{"", "?install=abc&app=crm", "?install=" + f.rawGW, "?install=1&install=2&app=crm", "?install=" + f.rawGW + "&app=" + strings.Repeat("a", 101)} {
		if rec := f.dev.do("GET", accessRequestPath+q, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("link %q: %d", q, rec.Code)
		}
	}
	// Signed out: to sign-in, and back here after.
	anon := f.e.browser("192.0.2.181")
	if rec := anon.do("GET", f.reqPath, nil); rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/signin") {
		t.Fatalf("signed out: %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// Another team's admin cannot see or decide this team's request.
	if r := f.ask(f.dev, "", ""); r.code != http.StatusSeeOther {
		t.Fatalf("ask: %d %s", r.code, r.body)
	}
	id := f.requests(reqOpen)[0].ID
	other, _ := f.e.signedInBrowser("other-admin@example.test", "192.0.2.182")
	if rec := other.do("GET", "/access/requests/"+id, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("another team's admin sees it: %d", rec.Code)
	}
	tok = other.csrf("/account")
	if rec := other.do("POST", "/access/requests/"+id, url.Values{"csrf": {tok}, "decision": {"approve"}, "for": {"good"}}); rec.Code != http.StatusNotFound {
		t.Fatalf("another team's admin decides it: %d", rec.Code)
	}
	// A member who is not an admin cannot decide it either.
	if rec := f.dev.do("GET", "/access/requests/"+id, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("a developer opens the decision: %d", rec.Code)
	}
	if len(f.requests(reqOpen)) != 1 || len(f.accessSets()) != 0 {
		t.Fatal("the request changed")
	}
}

// One open request per person per app; the reason is optional and at
// most 500 characters; each POST needs the session's CSRF token.
func TestAccessRequestOneOpenAtATime(t *testing.T) {
	f := newAccessFix(t)
	page := f.dev.do("GET", f.reqPath, nil).Body.String()
	if !strings.Contains(page, `name="reason"`) || !strings.Contains(page, `maxlength="500"`) {
		t.Fatal("no request form")
	}
	if r := f.ask(f.dev, "x", "not-the-token"); r.code != http.StatusForbidden || len(f.requests(reqOpen)) != 0 {
		t.Fatalf("bad csrf: %d", r.code)
	}
	if r := f.ask(f.dev, strings.Repeat("é", 501), ""); r.code != http.StatusBadRequest || !strings.Contains(r.body, accessReasonRule) {
		t.Fatalf("long reason: %d", r.code)
	}
	r := f.ask(f.dev, "  Quarterly <b>numbers</b>  ", "")
	if r.code != http.StatusSeeOther || !strings.HasPrefix(r.loc, accessRequestPath+"?") || !strings.Contains(r.loc, "sent=1") {
		t.Fatalf("ask: %d %q", r.code, r.loc)
	}
	if rec := f.dev.do("GET", r.loc, nil); !strings.Contains(rec.Body.String(), html.EscapeString(accessSentText)) {
		t.Fatal("no sent line")
	}
	if r := f.ask(f.dev, "again", ""); r.code != http.StatusOK || !strings.Contains(r.body, html.EscapeString(accessWaitingText)) {
		t.Fatalf("second ask: %d", r.code)
	}
	open := f.requests(reqOpen)
	if len(open) != 1 || open[0].Reason != "Quarterly <b>numbers</b>" || open[0].AccountID != f.devID || open[0].AppID != f.appID {
		t.Fatalf("open requests %+v", open)
	}
	// The store holds to one open request too.
	if _, err := f.e.store.createAccessRequest(accessRequest{TeamID: f.team, StackID: open[0].StackID, AppID: f.appID, AppName: "crm", AccountID: f.devID}, f.e.clock.Now()); err != errAccessOpen {
		t.Fatalf("a second open request: %v", err)
	}
	// It waits in the admins' Needs your input.
	it, err := f.e.store.NeedBySourceRef(f.team, sourceHatchyard, accessNeedRef(open[0].ID))
	if err != nil || it.Link != "/access/requests/"+open[0].ID || !slices.Contains(it.Approvers, f.adminID) || !strings.Contains(it.Title, "asks to open crm") {
		t.Fatalf("need %+v (%v)", it, err)
	}
	// The admin's page escapes the reason.
	body := f.admin.do("GET", "/access/requests/"+open[0].ID, nil).Body.String()
	if !strings.Contains(body, "Quarterly &lt;b&gt;numbers&lt;/b&gt;") || strings.Contains(body, "<b>numbers") {
		t.Fatal("the reason is not escaped")
	}
	// Someone who may open it already is not asked to.
	if r := f.ask(f.admin, "", ""); r.code != http.StatusOK || len(f.requests(reqOpen)) != 1 {
		t.Fatalf("the admin asks: %d", r.code)
	}
	// The admins hear of it once, five minutes after the first request,
	// with the contributor's request of those minutes in the same email.
	f.e.clock.Advance(2 * time.Minute)
	if r := f.ask(f.con, "", ""); r.code != http.StatusSeeOther {
		t.Fatalf("contributor asks: %d %s", r.code, r.body)
	}
	f.e.srv.SweepAccess(t.Context())
	if n := f.mails("access-asked:"); n != 0 {
		t.Fatalf("%d emails before five minutes", n)
	}
	f.e.clock.Advance(3 * time.Minute)
	f.e.srv.SweepAccess(t.Context())
	f.e.srv.SweepAccess(t.Context())
	if n := f.mails("access-asked:"); n != 1 {
		t.Fatalf("%d emails to the one admin, want 1", n)
	}
}

func (f *accessFix) mails(prefix string) int {
	f.e.t.Helper()
	var n int
	if err := f.e.store.db.QueryRow(`SELECT count(*) FROM mail_outbox WHERE key LIKE ? || '%'`, prefix).Scan(&n); err != nil {
		f.e.t.Fatal(err)
	}
	return n
}

// decide posts the decide form as the admin.
func (f *accessFix) decide(id string, form url.Values) *controlResult {
	f.e.t.Helper()
	form.Set("csrf", f.admin.csrf("/access/requests/"+id))
	rec := f.admin.do("POST", "/access/requests/"+id, form)
	return &controlResult{code: rec.Code, body: rec.Body.String()}
}

// Approved for 7 days, the person is added to the app's people; when the
// days end the access sweep takes them off and records it.
func TestAccessApprovedForAWeekEnds(t *testing.T) {
	f := newAccessFix(t)
	f.ask(f.dev, "", "")
	id := f.requests(reqOpen)[0].ID
	if r := f.decide(id, url.Values{"decision": {"approve"}, "for": {"forever"}}); r.code != http.StatusBadRequest {
		t.Fatalf("bad length: %d", r.code)
	}
	tok := f.admin.csrf("/access/requests/" + id)
	if rec := f.admin.do("POST", "/access/requests/"+id, url.Values{"csrf": {tok + "x"}, "decision": {"approve"}, "for": {"7"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("bad csrf: %d", rec.Code)
	}
	r := f.decide(id, url.Values{"decision": {"approve"}, "for": {"7"}})
	if r.code != http.StatusOK || !strings.Contains(r.body, "Approved. They can open crm now") {
		t.Fatalf("approve: %d %s", r.code, r.body)
	}
	want := "- " + itoa(f.adminID) + "," + itoa(f.devID)
	if sets := f.accessSets(); !slices.Equal(sets, []string{want}) {
		t.Fatalf("sets %v, want %v", sets, want)
	}
	if f.mails("access-decided:"+id) != 1 {
		t.Fatal("the asker was not emailed")
	}
	if r := f.decide(id, url.Values{"decision": {"deny"}}); r.code != http.StatusConflict {
		t.Fatalf("decided twice: %d", r.code)
	}
	if it, _ := f.e.store.NeedBySourceRef(f.team, sourceHatchyard, accessNeedRef(id)); it.State != needApproved {
		t.Fatalf("need state %s", it.State)
	}
	if page := f.dev.do("GET", f.reqPath, nil).Body.String(); !strings.Contains(page, "Your access lasts until") {
		t.Fatal("the asker's page does not say until when")
	}

	f.e.clock.Advance(7*24*time.Hour - time.Minute)
	f.e.srv.SweepAccess(t.Context())
	if len(f.requests(reqEnded)) != 0 {
		t.Fatal("ended early")
	}
	f.e.clock.Advance(2 * time.Minute)
	f.e.srv.SweepAccess(t.Context())
	ended := f.requests(reqEnded)
	if len(ended) != 1 || ended[0].ID != id {
		t.Fatalf("ended %+v", ended)
	}
	if sets := f.accessSets(); len(sets) != 2 || sets[1] != "- "+itoa(f.adminID) {
		t.Fatalf("sets %v", sets)
	}
	var n int
	if err := f.e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE action = 'access_ended'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("access_ended audits %d (%v)", n, err)
	}
	// The card's history says so; the asker may ask again. (Their
	// sessions ended during the week.)
	f.admin.mustSignIn("boss@example.test", "a long test password")
	f.dev.mustSignIn("dev@example.test", "a long test password")
	if body := f.admin.do("GET", f.appPath, nil).Body.String(); !strings.Contains(body, "Access history") || !strings.Contains(body, "Access ended on") {
		t.Fatal("the card has no history")
	}
	if page := f.dev.do("GET", f.reqPath, nil).Body.String(); !strings.Contains(page, `name="reason"`) {
		t.Fatal("no form after the access ended")
	}
}

// A denial keeps the person off, emails them with the note, and the note
// is escaped where it shows.
func TestAccessDeniedWithNote(t *testing.T) {
	f := newAccessFix(t)
	f.ask(f.dev, "", "")
	id := f.requests(reqOpen)[0].ID
	if r := f.decide(id, url.Values{"decision": {"deny"}, "note": {strings.Repeat("n", 501)}}); r.code != http.StatusBadRequest {
		t.Fatalf("long note: %d", r.code)
	}
	r := f.decide(id, url.Values{"decision": {"deny"}, "note": {"Use <i>the report</i> instead"}})
	if r.code != http.StatusOK || !strings.Contains(r.body, "Use &lt;i&gt;the report&lt;/i&gt; instead") {
		t.Fatalf("deny: %d %s", r.code, r.body)
	}
	if len(f.accessSets()) != 0 || f.mails("access-decided:"+id) != 1 {
		t.Fatal("a denial changed the app or emailed no one")
	}
	page := f.dev.do("GET", f.reqPath, nil).Body.String()
	if !strings.Contains(page, "declined your last request") || !strings.Contains(page, "Use &lt;i&gt;the report&lt;/i&gt; instead") || !strings.Contains(page, `name="reason"`) {
		t.Fatal("the asker's page after a denial")
	}
}

// The card: Team members only needs the server's door; Only these people
// keeps the team's admins on the list and takes only team members.
func TestReachCardWhoAndPeople(t *testing.T) {
	f := newAppTeam(t)
	team := teamOf(t, f.e, f.adminID)
	appID, path := controlApp(t, f, "uptime-kuma", "crm", "running")
	f.g.changeApp(appID, func(a *gateway.App) { a.Access, a.AllowMode = gateway.AccessAnyone, gateway.AllowAnyone })
	post := func(b *browser, form url.Values) *controlResult {
		form.Set("csrf", b.csrf(path))
		rec := b.do("POST", path+"/reach", form)
		return &controlResult{code: rec.Code, loc: rec.Header().Get("Location"), body: rec.Body.String()}
	}
	sets := func() []string {
		f.g.mu.Lock()
		defer f.g.mu.Unlock()
		return slices.Clone(f.g.accessSets)
	}
	body := f.admin.do("GET", path, nil).Body.String()
	if !strings.Contains(body, "Team members only") || !strings.Contains(body, doorTurnOnText) || !strings.Contains(body, "/installs/"+f.adminIn+"/edit") {
		t.Fatal("the card does not say to turn sign-in on")
	}
	if r := post(f.admin, url.Values{"action": {"who"}, "access": {"members"}}); r.code != http.StatusConflict || !strings.Contains(r.body, doorTurnOnText) {
		t.Fatalf("members without a door: %d", r.code)
	}
	readyDoor(t, f.e, team, f.adminIn)
	if r := post(f.dev, url.Values{"action": {"who"}, "access": {"members"}}); r.code != http.StatusForbidden {
		t.Fatalf("a developer changes it: %d", r.code)
	}
	if r := post(f.admin, url.Values{"action": {"who"}, "access": {"members"}}); r.code != http.StatusSeeOther {
		t.Fatalf("members: %d %s", r.code, r.body)
	}
	if s := sets(); !slices.Equal(s, []string{"members -"}) {
		t.Fatalf("sets %v", s)
	}
	body = f.admin.do("GET", path, nil).Body.String()
	for _, want := range []string{"Which team members", "Only these people", "dev@example.test", "admin, always included"} {
		if !strings.Contains(body, want) {
			t.Errorf("the card lacks %q", want)
		}
	}
	// Someone not on the team cannot be ticked.
	_, outID := f.e.signedInBrowser("out@example.test", "192.0.2.190")
	if r := post(f.admin, url.Values{"action": {"people"}, "people": {"some"}, "member": {itoa(outID)}}); r.code != http.StatusBadRequest {
		t.Fatalf("an outsider ticked: %d", r.code)
	}
	if r := post(f.admin, url.Values{"action": {"people"}, "people": {"some"}, "member": {itoa(f.devID)}}); r.code != http.StatusSeeOther {
		t.Fatalf("people: %d %s", r.code, r.body)
	}
	ids := []int64{f.adminID, f.devID}
	slices.Sort(ids)
	want := "- " + itoa(ids[0]) + "," + itoa(ids[1])
	// With nobody ticked, the admins alone stay: never an empty list.
	if r := post(f.admin, url.Values{"action": {"people"}, "people": {"some"}}); r.code != http.StatusSeeOther {
		t.Fatalf("nobody: %d", r.code)
	}
	if s := sets(); len(s) != 3 || s[1] != want || s[2] != "- "+itoa(f.adminID) {
		t.Fatalf("sets %v, want [... %s, - %d]", s, want, f.adminID)
	}
	if r := post(f.admin, url.Values{"action": {"people"}, "people": {"everyone"}}); r.code != http.StatusSeeOther {
		t.Fatalf("everyone: %d", r.code)
	}
	if s := sets(); s[len(s)-1] != "- " {
		t.Fatalf("everyone: %v", s)
	}
}
