package console

import (
	"html"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// asTemplateForget turns the app's held forget into a template removal's,
// with a removal run in state on the same stack.
func asTemplateForget(t *testing.T, f *appTeam, appID, state string) string {
	t.Helper()
	m, _ := f.e.store.MembershipOf(f.adminID)
	if _, err := f.e.store.db.Exec(`UPDATE held_forgets SET kind = ? WHERE team_id = ? AND app_id = ?`, forgetByTemplate, m.TeamID, appID); err != nil {
		t.Fatal(err)
	}
	ti := templateInstall{ID: strings.Repeat("ab", 16), TeamID: m.TeamID, StackID: gwInstallID, StackURL: "https://example.test", InstallRow: f.adminIn,
		AccountID: f.adminID, Template: "t", Name: "stack", AppID: "stack-app", PlanJSON: "{}", State: state, CreatedAt: f.e.clock.Now(), UpdatedAt: f.e.clock.Now()}
	if err := f.e.store.InsertTemplateInstall(ti, []templateStep{{Kind: runUnapp, Title: "x", State: "running", Ref: "app=" + appID}}); err != nil {
		t.Fatal(err)
	}
	return ti.ID
}

// A template removal's held forget is its run's to settle while that run
// is still being stepped; once the run is no longer running, the access
// sweep settles it like a page forget.
func TestSweepSettlesTemplateForgetOfAStoppedRun(t *testing.T) {
	f := newAppTeam(t)
	_, appID, _ := heldForgetOf(t, f, 7)
	id := asTemplateForget(t, f, appID, "removing")
	m, _ := f.e.store.MembershipOf(f.adminID)
	f.g.setChangeState(7, model.ChangeLive)
	f.g.mu.Lock()
	f.g.apps = nil
	f.g.mu.Unlock()
	f.e.srv.SweepAccess(t.Context())
	if n, _ := f.e.store.heldForget(m.TeamID, gwInstallID, appID); n != 7 {
		t.Fatalf("the sweep took a running run's row: %d", n)
	}
	if _, err := f.e.store.StackApp(m.TeamID, gwInstallID, appID); err != nil {
		t.Fatalf("the sweep dropped a running run's record: %v", err)
	}
	if err := f.e.store.SetTemplateState(id, "removing", "failed", "x", f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	f.e.srv.SweepAccess(t.Context())
	if n, _ := f.e.store.heldForget(m.TeamID, gwInstallID, appID); n != 0 {
		t.Fatal("the stopped run's row stayed")
	}
	if _, err := f.e.store.StackApp(m.TeamID, gwInstallID, appID); err == nil {
		t.Fatal("the record outlived its live change")
	}
	if n := f.auditCount("app_forgotten", "stack "+gwInstallID+" app "+appID+" change 7"); n != 1 {
		t.Fatalf("%d audits, want 1", n)
	}
}

// A template forget whose run is gone and whose change was declined
// ends its wait and keeps the record.
func TestSweepEndsDeclinedTemplateForgetOfAGoneRun(t *testing.T) {
	f := newAppTeam(t)
	_, appID, _ := heldForgetOf(t, f, 8)
	id := asTemplateForget(t, f, appID, "removing")
	if err := f.e.store.DeleteTemplateInstall(id); err != nil {
		t.Fatal(err)
	}
	f.g.setChangeState(8, model.ChangeDeclined)
	f.e.srv.SweepAccess(t.Context())
	m, _ := f.e.store.MembershipOf(f.adminID)
	if n, _ := f.e.store.heldForget(m.TeamID, gwInstallID, appID); n != 0 {
		t.Fatal("still waiting")
	}
	if _, err := f.e.store.StackApp(m.TeamID, gwInstallID, appID); err != nil {
		t.Fatalf("the record went: %v", err)
	}
}

// The app page settles its own app's forget when drawn: no waiting line
// once the change is declined, before any sweep; and a forget is then
// asked again rather than refused.
func TestAppPageSettlesItsForget(t *testing.T) {
	f := newAppTeam(t)
	path, appID, _ := heldForgetOf(t, f, 9)
	f.g.setChangeState(9, model.ChangeDeclined)
	if page := f.admin.do("GET", path, nil).Body.String(); strings.Contains(html.UnescapeString(page), appForgetWaitsText) {
		t.Fatal("the page still says it waits")
	}
	m, _ := f.e.store.MembershipOf(f.adminID)
	if n, _ := f.e.store.heldForget(m.TeamID, gwInstallID, appID); n != 0 {
		t.Fatal("the row stayed")
	}
	if _, err := f.e.store.StackApp(m.TeamID, gwInstallID, appID); err != nil {
		t.Fatalf("the record went: %v", err)
	}
}

// The forget POST settles first too: a change gone live is not refused.
func TestAppForgetSettlesBeforeRefusing(t *testing.T) {
	f := newAppTeam(t)
	path, appID, _ := heldForgetOf(t, f, 10)
	f.g.setChangeState(10, model.ChangeLive)
	f.g.mu.Lock()
	f.g.appDeleteHold = 0
	f.g.mu.Unlock()
	// Even with the name mistyped: the record already went with its
	// change, so it says so (to the apps list), audited once.
	// The token comes from the apps list: the app's own page would
	// settle the change first.
	rec := f.admin.do("POST", path+"/forget", url.Values{"csrf": {f.admin.csrf("/installs/" + f.adminIn + "/apps")}, "confirm": {"not it"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/installs/"+f.adminIn+"/apps" {
		t.Fatalf("a forget whose change is live: %d %q %s", rec.Code, rec.Header().Get("Location"), visibleText(rec.Body.String()))
	}
	m, _ := f.e.store.MembershipOf(f.adminID)
	if _, err := f.e.store.StackApp(m.TeamID, gwInstallID, appID); err == nil {
		t.Fatal("the record stayed")
	}
	var n int
	if err := f.e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE action = 'app_forgotten' AND detail LIKE ?`, "stack "+gwInstallID+" app "+appID+"%").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("%d app_forgotten audits, want 1", n)
	}
}

// On a read error the page keeps saying it waits.
func TestAppPageKeepsWaitingOnAReadError(t *testing.T) {
	f := newAppTeam(t)
	path, _, _ := heldForgetOf(t, f, 11)
	f.g.mu.Lock()
	f.g.chg.failGet = true
	f.g.mu.Unlock()
	page := f.admin.do("GET", path, nil).Body.String()
	assertHas(t, "waiting", html.UnescapeString(page), appForgetWaitsText)
}
