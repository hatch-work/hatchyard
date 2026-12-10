package console

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// controlApp installs an app as the team's admin and leaves it in state;
// it returns the app's id and page.
func controlApp(t *testing.T, f *appTeam, recipe, name, state string) (string, string) {
	t.Helper()
	code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {recipe}, "name": {name}, "size": {"small"}})
	if code != http.StatusSeeOther {
		t.Fatalf("install %s: %d %s", name, code, appID)
	}
	f.g.changeApp(appID, func(a *gateway.App) {
		a.State, a.Hosts = state, []string{name + ".example.com"}
	})
	f.g.mu.Lock()
	for i := range f.g.requests {
		f.g.requests[i].State = "done"
	}
	f.g.mu.Unlock()
	return appID, "/installs/" + f.adminIn + "/apps/" + appID
}

// control posts one control (restart, stop or start) of the app at path
// as b, with a good CSRF token.
func control(b *browser, path, action string) *controlResult {
	tok := b.csrf(path)
	rec := b.do("POST", path+"/"+action, url.Values{"csrf": {tok}})
	return &controlResult{code: rec.Code, loc: rec.Header().Get("Location"), body: rec.Body.String()}
}

type controlResult struct {
	code      int
	loc, body string
}

func (g *fakeGateway) controls() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.controlCalls)
}

func (f *appTeam) auditCount(action, detail string) int {
	f.e.t.Helper()
	var n int
	if err := f.e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE action = ? AND detail = ?`, action, detail).Scan(&n); err != nil {
		f.e.t.Fatal(err)
	}
	return n
}

func TestAppControlAdminRestarts(t *testing.T) {
	f := newAppTeam(t)
	appID, path := controlApp(t, f, "uptime-kuma", "crm", "running")
	page := f.admin.do("GET", path, nil).Body.String()
	head := between(page, `id="ap-head"`, `</header>`)
	for _, want := range []string{`action="` + path + `/restart"`, "Restart crm", `href="` + path + `?confirm=stop"`, "Stop crm"} {
		if !strings.Contains(head, want) {
			t.Errorf("the head of a running app lacks %q", want)
		}
	}
	if strings.Contains(head, "Start crm") {
		t.Error("a running app offers Start")
	}
	res := control(f.admin, path, "restart")
	if res.code != http.StatusSeeOther || !strings.HasPrefix(res.loc, path+"?") {
		t.Fatalf("restart: %d %q %s", res.code, res.loc, res.body)
	}
	if got := f.g.controls(); !slices.Equal(got, []string{"restart " + appID}) {
		t.Errorf("gateway calls %v", got)
	}
	after := f.admin.do("GET", res.loc, nil).Body.String()
	assertCustomerPage(t, "after restart", after, "crm is restarting. It stays up while it does.")
	if f.auditCount("app_restarted", "stack "+gwInstallID+" app "+appID) != 1 {
		t.Error("no app_restarted audit row")
	}
}

func TestAppControlStopNeedsConfirm(t *testing.T) {
	f := newAppTeam(t)
	appID, path := controlApp(t, f, "uptime-kuma", "crm", "running")
	page := f.admin.do("GET", path+"?confirm=stop", nil).Body.String()
	assertCustomerPage(t, "stop confirm", page, "Visitors and MCP clients can't reach crm until you start it. Its data is kept.", "Cancel")
	head := between(page, `id="ap-head"`, `</header>`)
	for _, want := range []string{`action="` + path + `/stop"`, ">Stop crm</button>", `href="` + path + `">Cancel</a>`} {
		if !strings.Contains(head, want) {
			t.Errorf("the confirm step lacks %q: %s", want, head)
		}
	}
	if strings.Contains(head, "/restart") {
		t.Error("the confirm step still offers Restart")
	}
	if got := f.g.controls(); len(got) != 0 {
		t.Fatalf("showing the confirm step called the gateway: %v", got)
	}
	res := control(f.admin, path, "stop")
	if res.code != http.StatusSeeOther {
		t.Fatalf("stop: %d %s", res.code, res.body)
	}
	if got := f.g.controls(); !slices.Equal(got, []string{"stop " + appID}) {
		t.Errorf("gateway calls %v", got)
	}
	if f.auditCount("app_stopped", "stack "+gwInstallID+" app "+appID) != 1 {
		t.Error("no app_stopped audit row")
	}
	// Stopped now: Start, and neither Restart nor Stop.
	after := f.admin.do("GET", res.loc, nil).Body.String()
	assertCustomerPage(t, "after stop", after, "crm is stopped.", "Start crm")
	head = between(after, `id="ap-head"`, `</header>`)
	if !strings.Contains(head, `action="`+path+`/start"`) || strings.Contains(head, "Restart crm") || strings.Contains(head, "Stop crm") {
		t.Errorf("a stopped app's head: %s", head)
	}
	res = control(f.admin, path, "start")
	if res.code != http.StatusSeeOther {
		t.Fatalf("start: %d %s", res.code, res.body)
	}
	if f.auditCount("app_started", "stack "+gwInstallID+" app "+appID) != 1 {
		t.Error("no app_started audit row")
	}
	assertCustomerPage(t, "after start", f.admin.do("GET", res.loc, nil).Body.String(), "crm is starting.")
}

func TestAppControlContributorGets404(t *testing.T) {
	f := newAppTeam(t)
	_, path := controlApp(t, f, "uptime-kuma", "crm", "running")
	for _, action := range []string{"restart", "stop", "start"} {
		if res := control(f.con, path, action); res.code != http.StatusNotFound {
			t.Errorf("a contributor's %s: %d", action, res.code)
		}
	}
	if got := f.g.controls(); len(got) != 0 {
		t.Errorf("a contributor reached the gateway: %v", got)
	}
	for _, p := range []string{path, path + "?confirm=stop"} {
		body := f.con.do("GET", p, nil).Body.String()
		for _, bad := range []string{"Restart crm", "Stop crm", "Start crm", "/restart", "/stop\"", "/start\"", "can't reach crm until"} {
			if strings.Contains(body, bad) {
				t.Errorf("a contributor's %s shows %q", p, bad)
			}
		}
	}
}

func TestAppControlBlockInUse(t *testing.T) {
	f := newAppTeam(t)
	_, path := controlApp(t, f, "postgres", "postgres", "running")
	f.g.controlRefuse = controlRefusal{status: http.StatusConflict, reason: "block_in_use", usedBy: []string{"crm", "blog"}}
	res := control(f.admin, path, "stop")
	if res.code != http.StatusConflict {
		t.Fatalf("stop: %d", res.code)
	}
	assertCustomerPage(t, "block in use", res.body, "PostgreSQL can't be stopped while crm and blog use it. Stop those first.")
	if strings.Contains(res.body, "secret gateway words") {
		t.Error("the gateway's own text reached the page")
	}
	f.g.controlRefuse.usedBy = []string{"crm", "blog", "wiki"}
	if res := control(f.admin, path, "stop"); !strings.Contains(visibleText(res.body), "while crm, blog and wiki use it.") {
		t.Errorf("three apps: %s", visibleText(res.body))
	}
	f.g.controlRefuse.usedBy = []string{"crm"}
	if res := control(f.admin, path, "stop"); !strings.Contains(visibleText(res.body), "while crm uses it.") {
		t.Errorf("one app: %s", visibleText(res.body))
	}
}

func TestAppControlOldGateway(t *testing.T) {
	f := newAppTeam(t)
	appID, path := controlApp(t, f, "uptime-kuma", "crm", "running")
	f.g.noControl = true
	for _, action := range []string{"restart", "stop"} {
		res := control(f.admin, path, action)
		if res.code < 400 {
			t.Errorf("%s on an older gateway: %d", action, res.code)
		}
		assertCustomerPage(t, action+" on an older gateway", res.body, "This needs a newer Hatchyard on this workspace.")
	}
	if f.auditCount("app_restarted", "stack "+gwInstallID+" app "+appID) != 0 {
		t.Error("a refused restart was audited")
	}
}

func TestAppControlNotRunning(t *testing.T) {
	f := newAppTeam(t)
	_, path := controlApp(t, f, "uptime-kuma", "crm", "running")
	f.g.controlRefuse = controlRefusal{status: http.StatusConflict, reason: "not_running"}
	res := control(f.admin, path, "stop")
	if res.code != http.StatusSeeOther {
		t.Fatalf("a second stop: %d %s", res.code, res.body)
	}
	body := f.admin.do("GET", res.loc, nil).Body.String()
	assertCustomerPage(t, "a second stop", body, "crm is already stopped.")
	if strings.Contains(body, `class="error"`) || strings.Contains(body, "secret gateway words") {
		t.Error("a second stop reads as an error")
	}
	if !strings.Contains(body, `<p class="notice" role="status">crm is already stopped.</p>`) {
		t.Error("the calm line is not a notice")
	}
	// A Restart of an app that is not running says so, calmly.
	res = control(f.admin, path, "restart")
	if res.code != http.StatusSeeOther || !strings.Contains(res.loc, "done=restart-not-running") {
		t.Fatalf("a restart of a stopped app: %d %q", res.code, res.loc)
	}
	body = f.admin.do("GET", res.loc, nil).Body.String()
	if !strings.Contains(body, `<p class="notice" role="status">crm isn&#39;t running, so it can&#39;t be restarted. Start it first.</p>`) {
		t.Errorf("a restart of a stopped app: %s", between(body, `<main`, `id="ap-head"`))
	}
	if strings.Contains(body, `class="error"`) || strings.Contains(body, "already stopped") {
		t.Error("a restart of a stopped app reads as an error or as a stop")
	}
}

func TestAppControlRemovedApp(t *testing.T) {
	f := newAppTeam(t)
	_, path := controlApp(t, f, "uptime-kuma", "crm", "removing")
	for _, action := range []string{"restart", "stop", "start"} {
		if res := control(f.admin, path, action); res.code != http.StatusNotFound {
			t.Errorf("%s of a removing app: %d", action, res.code)
		}
	}
	if got := f.g.controls(); len(got) != 0 {
		t.Errorf("gateway calls %v", got)
	}
}

func TestAppControlCSRF(t *testing.T) {
	f := newAppTeam(t)
	_, path := controlApp(t, f, "uptime-kuma", "crm", "running")
	for _, action := range []string{"restart", "stop", "start"} {
		for _, form := range []url.Values{{}, {"csrf": {"not-the-token"}}} {
			if rec := f.admin.do("POST", path+"/"+action, form); rec.Code != http.StatusForbidden {
				t.Errorf("%s without a good token: %d", action, rec.Code)
			}
		}
	}
	if got := f.g.controls(); len(got) != 0 {
		t.Errorf("gateway calls %v", got)
	}
}

func TestChangesShowControl(t *testing.T) {
	f := newAppTeam(t)
	_, path := controlApp(t, f, "uptime-kuma", "crm", "running")
	for _, action := range []string{"restart", "stop", "start"} {
		if res := control(f.admin, path, action); res.code != http.StatusSeeOther {
			t.Fatalf("%s: %d", action, res.code)
		}
	}
	act := f.admin.do("GET", "/installs/"+f.adminIn+"/calls", nil).Body.String()
	assertCustomerPage(t, "activity", act, "Boss restarted crm", "Boss stopped crm", "Boss started crm")
}

// stoppedOps is a workspace for the template runner whose apps are given;
// it records every install it is asked to queue.
type stoppedOps struct {
	templateOps
	apps   []gateway.App
	queued []gateway.InstallInput
}

func (o *stoppedOps) ListApps(context.Context) ([]gateway.App, error) { return o.apps, nil }
func (o *stoppedOps) QueueInstall(_ context.Context, in gateway.InstallInput) (gateway.InstallRequest, error) {
	o.queued = append(o.queued, in)
	return gateway.InstallRequest{ID: "req1", State: "pending"}, nil
}

// A template run never starts an app a member stopped: its step waits,
// and says why; an app that takes a value from a stopped app waits too.
func TestTemplateRunLeavesStoppedAppAlone(t *testing.T) {
	f := newAppTeam(t)
	crm := gateway.App{ID: hex32("c"), Name: "crm", State: "stopped"}
	mail := gateway.App{ID: hex32("d"), Name: "mail", State: "new",
		Wires: []gateway.AppWire{{To: "settings.token", From: crm.ID, Value: "api_token"}}}
	ops := &stoppedOps{apps: []gateway.App{crm, mail}}
	p := &templates.Plan{Steps: []templates.Step{
		{Kind: templates.StepApp, App: &templates.AppStep{App: "crm"}},
		{Kind: templates.StepApp, App: &templates.AppStep{App: "mail"}},
	}}
	steps := []templateStep{{Idx: 0, Kind: runApp, Ref: "app=" + crm.ID}, {Idx: 1, Kind: runApp, Ref: "app=" + mail.ID}}
	res := f.e.srv.stepApp(context.Background(), ops, p, steps, steps[0])
	if res.state != "running" || res.detail != "crm is stopped. Start it from its page to go on." {
		t.Errorf("the stopped app's step: %+v", res)
	}
	res = f.e.srv.stepApp(context.Background(), ops, p, steps, steps[1])
	if res.state != "running" || !strings.Contains(res.detail, "crm is stopped") || strings.Contains(res.detail, "Waiting for crm to run") {
		t.Errorf("the step of an app that takes a value from it: %+v", res)
	}
	if len(ops.queued) != 0 {
		t.Errorf("the run queued %+v", ops.queued)
	}
}

// Requests on a stopped app says it gets none while stopped.
func TestStoppedAppRequestsLine(t *testing.T) {
	f := newAppTeam(t)
	_, path := controlApp(t, f, "uptime-kuma", "crm", "stopped")
	body := f.admin.do("GET", path, nil).Body.String()
	if !strings.Contains(body, "No requests while crm is stopped.") || strings.Contains(body, "once crm has its address") {
		t.Error("Requests on a stopped app does not say it is stopped")
	}
}

// The gateway refuses an upgrade of a stopped app (app_stopped): the page
// says so in plain words, and Upgrade stays on the page.
func TestAppStoppedRefusal(t *testing.T) {
	f := newAppTeam(t)
	_, path := controlApp(t, f, "uptime-kuma", "crm", "stopped")
	if !strings.Contains(f.admin.do("GET", path, nil).Body.String(), `value="upgrade"`) {
		t.Fatal("a stopped app's page has no Upgrade")
	}
	f.g.mu.Lock()
	f.g.refuse, f.g.refuseReason, f.g.refuseMsg = http.StatusConflict, "app_stopped", "secret gateway words"
	f.g.mu.Unlock()
	tok := f.admin.csrf(path)
	rec := f.admin.do("POST", path+"/requests", url.Values{"csrf": {tok}, "action": {"upgrade"}})
	body := rec.Body.String()
	if rec.Code != http.StatusConflict {
		t.Fatalf("upgrade of a stopped app: %d", rec.Code)
	}
	assertCustomerPage(t, "upgrade of a stopped app", body, "crm is stopped. Start it first, then try again.")
	if strings.Contains(body, "secret gateway words") {
		t.Error("the gateway's own text reached the page")
	}
	if !strings.Contains(body, `value="upgrade"`) {
		t.Error("Upgrade is gone after the refusal")
	}
	if got := appStoppedText(""); got != "This app is stopped. Start it first, then try again." {
		t.Errorf("unnamed: %q", got)
	}
}
