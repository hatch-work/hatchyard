package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// A pending request behind an earlier one says what it waits for, not
// that no agent took it, while the agent reports on the earlier one.
func TestRequestPageWaitsForAnEarlierRequest(t *testing.T) {
	e, a, g, id := marketSetup(t)
	start := e.clock.Now()
	g.requests = []gateway.InstallRequest{
		{ID: "gitea1", Action: "add", Bundle: "gitea", State: "running", CreatedAt: start, StartedAt: start, HeartbeatAt: start, UpdatedAt: start},
		{ID: "jenkins1", Action: "add", Bundle: "jenkins", State: "pending", CreatedAt: start.Add(time.Second), UpdatedAt: start.Add(time.Second)},
	}
	e.clock.Advance(15 * time.Minute)
	g.requests[0].HeartbeatAt = e.clock.Now().Add(-20 * time.Second)
	body := a.do("GET", "/installs/"+id+"/requests/jenkins1", nil).Body.String()
	if !strings.Contains(body, "Waiting for Gitea to finish installing first.") || strings.Contains(body, "No agent has picked this up yet") {
		t.Errorf("pending behind a running request: %s", body)
	}
	// Behind a pending one too.
	g.requests[0].State, g.requests[0].StartedAt, g.requests[0].HeartbeatAt = "pending", time.Time{}, time.Time{}
	g.requests = append(g.requests, gateway.InstallRequest{ID: "argo1", Action: "add", Bundle: "argocd", State: "running",
		CreatedAt: start, StartedAt: e.clock.Now(), HeartbeatAt: e.clock.Now(), UpdatedAt: e.clock.Now()})
	if body := a.do("GET", "/installs/"+id+"/requests/jenkins1", nil).Body.String(); !strings.Contains(body, "Waiting for") || strings.Contains(body, "No agent") {
		t.Errorf("pending behind pending ones: %s", body)
	}
	// Nothing has reported for a while: then no agent is the likely cause.
	e.clock.Advance(10 * time.Minute)
	if body := a.do("GET", "/installs/"+id+"/requests/jenkins1", nil).Body.String(); !strings.Contains(body, "No agent has picked this up yet") {
		t.Errorf("all quiet: %s", body)
	}
}

// A request alone in the queue, quiet, while the agent just finished
// another one, gets no hint: an agent is there.
func TestRequestPageNoAgentHintNeedsSilence(t *testing.T) {
	e, a, g, id := marketSetup(t)
	start := e.clock.Now()
	e.clock.Advance(5 * time.Minute)
	g.requests = []gateway.InstallRequest{
		{ID: "done1", Action: "add", Bundle: "gitea", State: "done", CreatedAt: start, StartedAt: start, UpdatedAt: e.clock.Now().Add(-10 * time.Second)},
		{ID: "pend1", Action: "add", Bundle: "argocd", State: "pending", CreatedAt: start.Add(time.Second), UpdatedAt: start.Add(time.Second)},
	}
	if body := a.do("GET", "/installs/"+id+"/requests/pend1", nil).Body.String(); strings.Contains(body, "No agent") {
		t.Errorf("hint while an agent just reported: %s", body)
	}
}

// The runner treats a sleeping or waking app as up: it wakes on its next
// visit. This is the gateway's state, not what the pages show.
func TestTemplateRunnerSleepingIsUp(t *testing.T) {
	for _, st := range []string{"running", "sleeping", "waking", "needs-setup"} {
		if !appUp(st) {
			t.Errorf("appUp(%q) is false", st)
		}
	}
	for _, st := range []string{"installing", "failed", "new", "removed"} {
		if appUp(st) {
			t.Errorf("appUp(%q) is true", st)
		}
	}
	for _, st := range []string{"sleeping", "waking"} {
		src := gateway.App{ID: strings.Repeat("1", 32), Name: "listmonk", State: st, Outputs: []string{"api_token"}}
		a := gateway.App{ID: strings.Repeat("2", 32), Name: "postiz", Wires: []gateway.AppWire{{To: "listmonk.token", From: src.ID, Value: "api_token"}}}
		if res, wait := wiresReady(stackRef{app: a.ID}, a, []gateway.App{src, a}); wait {
			t.Errorf("a %s source holds the app back: %+v", st, res)
		}
	}
}

// The gateway's "needs X installed first" becomes plain words with titles.
func TestRequestMessageNeedsFirst(t *testing.T) {
	want := "Gitea did not install, so Jenkins was not installed. Open Gitea's request to see why, then install Jenkins again."
	for _, msg := range []string{
		"jenkins needs gitea installed first. Run: hatchyard add gitea",
		"step 1 (check) failed: jenkins needs gitea installed first. Run: hatchyard add gitea. It is safe to run hatchyard add jenkins again.",
	} {
		if got := plainRequestMessage(msg); got != want {
			t.Errorf("plainRequestMessage(%q) = %q", msg, got)
		}
		if got := requestRowOf(gateway.InstallRequest{ID: "r1", Bundle: "jenkins", State: "failed", Message: msg}).Message; got != want {
			t.Errorf("row message %q", got)
		}
	}
	if got := plainRequestMessage("the disk is full"); got != "the disk is full" {
		t.Errorf("other messages change: %q", got)
	}
}

// One form of state words: capitalised.
func TestStateLabel(t *testing.T) {
	for in, want := range map[string]string{"running": "Running", "sleeping": "Running", "waking": "Running", "needs-setup": "Needs your input", "failed": "Setting up", "": ""} {
		if got := stateLabel(in); got != want {
			t.Errorf("stateLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

// Installing a block on a server too small for it, or for one it needs
// first, is refused before anything is queued, in words about the block.
func TestPlatformInstallRefusesASmallServer(t *testing.T) {
	e, a, g, id := marketSetup(t)
	g.bundles = nil
	acct := acctOf(t, e, "alice@example.test")
	now := ts(e.clock.Now())
	if _, err := e.store.db.Exec(`INSERT INTO orders (id, account_id, team_id, name, state, token_expires_at, region, size, image, install_row, created_at, updated_at)
		VALUES (?, ?, ?, 'Home box', 'ready', ?, 'nyc3', 's-2vcpu-4gb', 'ubuntu-24-04-x64', ?, ?, ?)`,
		strings.Repeat("e", 32), acct, teamOf(t, e, acct), now, id, now, now); err != nil {
		t.Fatal(err)
	}
	tok := a.csrf("/installs/" + id + "/market")
	// A standard team hears about room, never CPUs or memory.
	rec := a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"add"}, "bundle": {"jenkins"}})
	body := rec.Body.String()
	if rec.Code != http.StatusConflict || !strings.Contains(body, "Jenkins needs more room than this workspace has, so nothing was queued") ||
		strings.Contains(body, "CPUs and") || strings.Contains(body, "GB of memory") {
		t.Fatalf("standard too small: %d %s", rec.Code, body)
	}
	// An Enterprise team sees the numbers.
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = 'enterprise' WHERE id = ?`, teamOf(t, e, acct)); err != nil {
		t.Fatal(err)
	}
	rec = a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"add"}, "bundle": {"jenkins"}})
	body = rec.Body.String()
	if rec.Code != http.StatusConflict || !strings.Contains(body, "Jenkins needs a server with at least 4 CPUs and 8 GB of memory") ||
		!strings.Contains(body, "has 2 CPUs and 4 GB, so nothing was queued") || strings.Contains(body, "This template") {
		t.Fatalf("too small: %d %s", rec.Code, body)
	}
	if len(g.queued) != 0 {
		t.Fatalf("queued %+v", g.queued)
	}
	// Gitea fits.
	if rec := a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"add"}, "bundle": {"gitea"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("gitea: %d", rec.Code)
	}
}

// A refusal of the block itself, after its requirements were queued, says
// what was queued; the gateway's status is mapped, not passed on.
func TestPlatformInstallBlockRefusedAfterRequirements(t *testing.T) {
	_, a, g, id := marketSetup(t)
	g.bundles = []gateway.Bundle{{Name: "gitea"}, {Name: "rollouts"}, {Name: "argocd"}}
	g.refuse, g.refuseMsg, g.refuseBundle = http.StatusBadRequest, "no room", "jenkins"
	tok := a.csrf("/installs/" + id + "/market")
	rec := a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"add"}, "bundle": {"jenkins"}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Already queued: Registry.") {
		t.Fatalf("refused: %d %s", rec.Code, rec.Body.String())
	}
	// A gateway that answers 503 for a requirement: the browser gets the
	// console's own status.
	g.refuse, g.refuseBundle = http.StatusServiceUnavailable, ""
	g.bundles = []gateway.Bundle{{Name: "gitea"}, {Name: "rollouts"}, {Name: "argocd"}}
	rec = a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"add"}, "bundle": {"jenkins"}})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("503 passed on: %d", rec.Code)
	}
}

// The app page says what the app uses, from what the gateway records, and
// never how it is met: shared or its own. How it fits together, which
// replaced the map, never draws databases.
func TestDatabaseLineFromGateway(t *testing.T) {
	f := newAppTeam(t)
	appID, path := sleepyApp(t, f, "stats")
	mapPath := "/installs/" + f.adminIn + "/apps?view=fit"
	// Absent: no line on the app page, though the recipe requires
	// PostgreSQL.
	body := f.admin.do("GET", path, nil).Body.String()
	if strings.Contains(body, "<dt>Uses</dt>") {
		t.Error("an older gateway: the app page says what it uses")
	}
	noHiddenWords(t, "an older gateway's app page", body)
	noHiddenWords(t, "an older gateway's fit view", f.admin.do("GET", mapPath, nil).Body.String())
	for _, dep := range []gateway.AppDependency{
		{As: "db", Recipe: "postgres", Shared: true, Instance: "postgres"},
		{As: "db", Recipe: "postgres", Note: "recorded before this change"},
	} {
		f.g.changeApp(appID, func(a *gateway.App) { a.Dependencies = []gateway.AppDependency{dep} })
		body = f.admin.do("GET", path, nil).Body.String()
		if !strings.Contains(body, "<dt>Uses</dt><dd>PostgreSQL</dd>") || strings.Contains(body, "Recorded before") {
			t.Errorf("shared=%v: %s", dep.Shared, body)
		}
		noHiddenWords(t, "the app page", body)
		m := f.admin.do("GET", mapPath, nil).Body.String()
		if strings.Contains(m, "PostgreSQL") {
			t.Errorf("shared=%v: How it fits together draws the database", dep.Shared)
		}
		noHiddenWords(t, "the fit view", m)
	}
}

// Removing an app whose data outlives it (a database the gateway keeps)
// says the data is kept until the customer deletes it, in plain words:
// nothing about a shared database or a locked login.
func TestRemoveWordingKeepsData(t *testing.T) {
	f := newAppTeam(t)
	appID, path := sleepyApp(t, f, "stats")
	const before = "Removing the app keeps its data until you choose to delete it"
	if body := f.admin.do("GET", path, nil).Body.String(); strings.Contains(body, before) || !strings.Contains(body, "Removing keeps the app's data for 7 days") {
		t.Error("an app with nothing kept past 7 days does not say 7 days")
	}
	f.g.changeApp(appID, func(a *gateway.App) {
		a.Dependencies = []gateway.AppDependency{{As: "db", Recipe: "postgres", Shared: true, Instance: "postgres"}}
	})
	body := f.admin.do("GET", path, nil).Body.String()
	// "7 days" is MCP tools' span too: only Remove must not say it.
	if !strings.Contains(body, before+", so installing it again under the same name brings it back.") || strings.Contains(between(body, `aria-labelledby="h-rm"`, `</section>`), "7 days") {
		t.Errorf("before removing: %s", body)
	}
	noHiddenWords(t, "the app page", body)
	f.g.changeApp(appID, func(a *gateway.App) { a.State, a.DataKept = "removed", true })
	body = f.admin.do("GET", path, nil).Body.String()
	if !strings.Contains(body, "The app is removed. Its data is kept until you delete it.") {
		t.Errorf("removed: %s", body)
	}
	noHiddenWords(t, "the removed app's page", body)
}
