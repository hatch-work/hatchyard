package console

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	gateway "github.com/hatch-work/hatchyard/internal/gateway/model"
)

// problemsEnv is healthEnv with one install whose gateway is returned.
func problemsEnv(t *testing.T) (*testEnv, *browser, *fakeGateway, string) {
	t.Helper()
	e, a := healthEnv(t)
	acct := e.addAccount("owner@example.test", "a long test password", false)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	id := strings.Repeat("c", 32)
	seedInstall(t, e, acct, id, "Chat stack", g, gwKeyA, "")
	return e, a, g, id
}

func TestHealthProblemsShowOpenThenCleared(t *testing.T) {
	e, a, g, id := problemsEnv(t)
	now := e.clock.Now()
	cleared := now.Add(-time.Hour)
	const app = "812833834b85aa43f6db27bd6c55fe74"
	g.problems = []gateway.Problem{
		{ID: "p-1", Kind: gateway.ProblemAppFailed, Install: gwInstallID, App: app, Recipe: "open-webui", Since: now.Add(-2 * time.Hour),
			Detail: "chat is failed. The gateway asked the agent to apply it again."},
		{ID: "p-2", Kind: gateway.ProblemNodeDisk, Install: gwInstallID, Since: now.Add(-20 * time.Minute), Detail: "node-1 reports DiskPressure."},
		{ID: "p-3", Kind: gateway.ProblemBackupFailed, Install: gwInstallID, App: app, Recipe: "open-webui", Since: now.Add(-5 * time.Hour),
			Detail: "the nightly backup failed twice.", ClearedAt: &cleared},
	}
	body := a.do("GET", "/admin/health", nil).Body.String()
	for _, want := range []string{
		"Problems on Chat stack", "owner@example.test",
		"App not running", "open-webui", `data-label="Since">2 hours ago</td>`,
		"chat is failed. The gateway asked the agent to apply it again.",
		"Server disk low", `data-label="Since">20 minutes ago</td>`, "node-1 reports DiskPressure.",
		"Cleared in the last day", "Backup failing", "the nightly backup failed twice.",
		"2 open",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the Health page lacks %q", want)
		}
	}
	if i, j := strings.Index(body, "Server disk low"), strings.Index(body, "Backup failing"); i < 0 || j < i {
		t.Error("a cleared problem is listed before an open one")
	}
	if strings.Contains(body, "No problems on this server.") {
		t.Error("a server with problems says it has none")
	}
	if strings.Contains(body, `href="/installs/`+id+`/apps/`) {
		t.Error("a site admin of another team is linked to an app page they cannot open")
	}
}

// An app link is drawn only for a workspace of the viewer's own team: the
// app page is limited to the team, so anyone else would get "Page not found".
func TestHealthProblemsLinkOnlyOwnTeamApps(t *testing.T) {
	e, a, g, theirs := problemsEnv(t)
	admin, err := e.store.AccountByEmail("admin@example.test")
	if err != nil {
		t.Fatal(err)
	}
	ours := strings.Repeat("9", 32)
	seedInstall(t, e, admin.ID, ours, "Own stack", g, gwKeyA, "")
	const app = "812833834b85aa43f6db27bd6c55fe74"
	g.problems = []gateway.Problem{{ID: "p-1", Kind: gateway.ProblemAppFailed, App: app, Recipe: "open-webui", Since: e.clock.Now(), Detail: "chat is failed."}}
	body := a.do("GET", "/admin/health", nil).Body.String()
	if !strings.Contains(body, `href="/installs/`+ours+`/apps/`+app+`"`) {
		t.Error("the admin's own workspace has no app link")
	}
	if strings.Contains(body, `href="/installs/`+theirs+`/apps/`) {
		t.Error("another team's workspace has an app link")
	}
}

func TestHealthProblemsEveryKindHasALabel(t *testing.T) {
	want := map[string]string{
		gateway.ProblemAppFailed:     "App not running",
		gateway.ProblemAppNotReady:   "App not answering",
		gateway.ProblemWakeTimeout:   "App slow to start",
		gateway.ProblemBackupFailed:  "Backup failing",
		gateway.ProblemNodeMemory:    "Server memory low",
		gateway.ProblemNodeDisk:      "Server disk low",
		gateway.ProblemNodeNotReady:  "Part of the server not ready",
		gateway.ProblemDataNotReady:  "Database server not ready",
		gateway.ProblemBuildPlatform: "Build system problem",
		gateway.ProblemArchiveSize:   "Tool call record archive is over 1 GiB",
		gateway.ProblemArchiveFailed: "Old tool call records could not be archived and stay in the database",
		gateway.ProblemImageCleanup:  "Old app images not cleaned up",
	}
	for kind, label := range want {
		if got := problemLabel(kind); got != label {
			t.Errorf("%s: %q, want %q", kind, got, label)
		}
	}
	if got := problemLabel("something_new"); got != "Other problem (something_new)" {
		t.Errorf("an unknown kind: %q", got)
	}
}

func TestHealthProblemsEmpty(t *testing.T) {
	_, a, _, _ := problemsEnv(t)
	body := a.do("GET", "/admin/health", nil).Body.String()
	if !strings.Contains(body, "No problems on this server.") {
		t.Fatal("the Health page lacks the empty state for a server's problems")
	}
	if strings.Contains(body, "Cleared in the last day") {
		t.Error("an empty server shows a cleared list")
	}
	if strings.Contains(body, "style=") || strings.Contains(withoutConsoleJS(body), "<script") {
		t.Error("the Health page has inline style or script")
	}
}

func TestHealthProblemsOlderGateway(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		_, a, g, _ := problemsEnv(t)
		if status == http.StatusNotFound {
			g.noProblems = true
		} else {
			g.problemsStatus = status
		}
		body := a.do("GET", "/admin/health", nil).Body.String()
		if !strings.Contains(body, "This server doesn&#39;t report problems yet.") {
			t.Errorf("%d: the Health page lacks the older-gateway note", status)
		}
		if strings.Contains(body, "No problems on this server.") {
			t.Errorf("%d: an older gateway is said to have no problems", status)
		}
	}
}

func TestHealthProblemsFetchErrorIsShown(t *testing.T) {
	_, a, g, _ := problemsEnv(t)
	g.problemsStatus = http.StatusInternalServerError
	body := a.do("GET", "/admin/health", nil).Body.String()
	if !strings.Contains(body, "Could not read the problems:") || !strings.Contains(body, "the health check is not available") {
		t.Fatal("a failed problems fetch is not shown to the admin")
	}
}

func TestHealthProblemsNonAdminRefused(t *testing.T) {
	e, _, g, _ := problemsEnv(t)
	g.problems = []gateway.Problem{{ID: "p-1", Kind: gateway.ProblemNodeDisk, Since: e.clock.Now(), Detail: "secret-ish node detail"}}
	// The install's own owner is no site admin.
	o := e.browser("192.0.2.20")
	o.mustSignIn("owner@example.test", "a long test password")
	rec := o.do("GET", "/admin/health", nil)
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "secret-ish node detail") || strings.Contains(rec.Body.String(), "Server disk low") {
		t.Fatalf("a non-admin got %d with the problems", rec.Code)
	}
}

// The sweep alerts once for each open problem id at once (the gateway has
// already waited), never twice for one id, and forgets an id once it is
// cleared or gone.
func TestSweepHealthAlertsOncePerProblem(t *testing.T) {
	e, _, g, _ := problemsEnv(t)
	c := &captureLog{}
	e.srv.capture = c.capture
	t0 := e.clock.Now()
	sweep := func(min int) {
		t.Helper()
		e.srv.sweepHealthOnce(context.Background(), t0.Add(time.Duration(min)*time.Minute))
	}
	set := func(ps ...gateway.Problem) {
		g.mu.Lock()
		g.problems = ps
		g.mu.Unlock()
	}
	p1 := gateway.Problem{ID: "p-1", Kind: gateway.ProblemAppFailed, App: "a1", Recipe: "open-webui", Since: t0}
	p2 := gateway.Problem{ID: "p-2", Kind: gateway.ProblemNodeMemory, Since: t0}
	set(p1)
	sweep(0)
	if c.n() != 1 || c.keys[0] != strings.Repeat("c", 32)+":p-1" || !strings.Contains(c.msgs[0], "lasting problem") {
		t.Fatalf("after the first sweep: %v %v", c.msgs, c.keys)
	}
	sweep(5)
	set(p1, p2)
	sweep(10)
	if c.n() != 2 || c.keys[1] != strings.Repeat("c", 32)+":p-2" {
		t.Fatalf("p-1 alerted again or p-2 not at all: %v", c.keys)
	}
	cleared := t0.Add(12 * time.Minute)
	p1c := p1
	p1c.ClearedAt = &cleared
	set(p1c, p2)
	sweep(15)
	e.srv.health.mu.Lock()
	_, kept := e.srv.health.since[serverProblemKey(strings.Repeat("c", 32), "p-1")]
	e.srv.health.mu.Unlock()
	if kept {
		t.Fatal("a cleared problem is still remembered")
	}
	// A gateway that does not answer neither clears nor alerts.
	g.mu.Lock()
	g.problemsStatus = http.StatusInternalServerError
	g.mu.Unlock()
	sweep(20)
	e.srv.health.mu.Lock()
	_, kept = e.srv.health.since[serverProblemKey(strings.Repeat("c", 32), "p-2")]
	e.srv.health.mu.Unlock()
	if !kept {
		t.Fatal("a problem was forgotten while its gateway could not be read")
	}
	g.mu.Lock()
	g.problemsStatus = 0
	g.mu.Unlock()
	set()
	sweep(25)
	if c.n() != 2 {
		t.Fatalf("alerts: %v", c.keys)
	}
	e.srv.health.mu.Lock()
	_, kept = e.srv.health.since[serverProblemKey(strings.Repeat("c", 32), "p-2")]
	e.srv.health.mu.Unlock()
	if kept {
		t.Fatal("a gone problem is still remembered")
	}
}

// A hosted workspace (one with an order that is not deleted) whose backups
// are still not set up a day after its server was ready is listed and
// alerted once; a workspace added by hand, or a deleted order's, is not.
func TestHealthHostedWorkspaceWithoutBackups(t *testing.T) {
	e, _ := healthEnv(t)
	c := &captureLog{}
	e.srv.capture = c.capture
	acct := e.addAccount("hosted@example.test", "a long test password", false)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	hosted, byHand, gone := strings.Repeat("1", 32), strings.Repeat("2", 32), strings.Repeat("3", 32)
	seedInstall(t, e, acct, hosted, "Hosted stack", g, gwKeyA, "")
	seedInstall(t, e, acct, byHand, "Own stack", g, gwKeyA, "")
	seedInstall(t, e, acct, gone, "Gone stack", g, gwKeyA, "")
	for i, in := range []struct{ id, state string }{{hosted, orderReady}, {gone, orderDeleted}} {
		oid := strings.Repeat(string(rune('a'+i)), 32)
		seedOrder(t, e, acct, oid, "Order "+oid[:1], orderReady, time.Hour)
		if _, err := e.store.db.Exec(`UPDATE orders SET install_row = ?, state = ? WHERE id = ?`, in.id, in.state, oid); err != nil {
			t.Fatal(err)
		}
	}
	t0 := e.clock.Now()
	e.srv.sweepHealthOnce(context.Background(), t0.Add(23*time.Hour))
	if c.n() != 0 {
		t.Fatalf("alerted before a day: %v", c.msgs)
	}
	e.srv.sweepHealthOnce(context.Background(), t0.Add(25*time.Hour))
	e.srv.sweepHealthOnce(context.Background(), t0.Add(26*time.Hour))
	if c.n() != 1 || c.keys[0] != hosted || !strings.Contains(c.msgs[0], "no backups") {
		t.Fatalf("alerts: %v %v", c.msgs, c.keys)
	}

	e.clock.Advance(25 * time.Hour)
	// The admin's session ran out with the day: sign in again.
	a := e.browser("192.0.2.30")
	a.mustSignIn("admin@example.test", "admin-password-1")
	body := a.do("GET", "/admin/health", nil).Body.String()
	sec := body[strings.Index(body, "<h2>Backups not set up</h2>"):]
	sec = sec[:strings.Index(sec, "</section>")]
	if !strings.Contains(sec, "Hosted stack") || !strings.Contains(sec, "hosted@example.test") || !strings.Contains(sec, "1 without backups") {
		t.Errorf("the Backups not set up section lacks the hosted workspace: %s", sec)
	}
	if strings.Contains(sec, "Own stack") || strings.Contains(sec, "Gone stack") || strings.Contains(sec, "Could not ask") {
		t.Errorf("the section lists a workspace that is not hosted: %s", sec)
	}

	g.mu.Lock()
	g.backups.Configured = true
	g.mu.Unlock()
	e.srv.sweepHealthOnce(context.Background(), t0.Add(27*time.Hour))
	e.srv.health.mu.Lock()
	_, kept := e.srv.health.since["no-backups:"+hosted]
	e.srv.health.mu.Unlock()
	if kept || c.n() != 1 {
		t.Fatalf("set-up backups did not clear the alert (kept %v, %d alerts)", kept, c.n())
	}
	body = a.do("GET", "/admin/health", nil).Body.String()
	if !strings.Contains(body, "Every hosted workspace a day old has backups set up.") {
		t.Error("the page still lists a workspace whose backups are set up")
	}
}

// A hosted workspace whose backups could not be asked is counted, not
// claimed to have backups.
func TestHealthBackupsUnknownIsSaid(t *testing.T) {
	e, _ := healthEnv(t)
	acct := e.addAccount("hosted@example.test", "a long test password", false)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	hosted := strings.Repeat("1", 32)
	seedInstall(t, e, acct, hosted, "Hosted stack", g, gwKeyA, "")
	oid := strings.Repeat("a", 32)
	seedOrder(t, e, acct, oid, "Hosted order", orderReady, time.Hour)
	if _, err := e.store.db.Exec(`UPDATE orders SET install_row = ? WHERE id = ?`, hosted, oid); err != nil {
		t.Fatal(err)
	}
	g.srv.Close()
	e.clock.Advance(25 * time.Hour)
	a := e.browser("192.0.2.31")
	a.mustSignIn("admin@example.test", "admin-password-1")
	body := a.do("GET", "/admin/health", nil).Body.String()
	if !strings.Contains(body, "Could not ask 1 workspace about backups.") {
		t.Error("the page does not say a workspace could not be asked")
	}
	if strings.Contains(body, "Every hosted workspace a day old has backups set up.") {
		t.Error("the page claims backups it could not check")
	}
}
