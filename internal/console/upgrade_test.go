package console

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// The console in these tests pins v1.2.3 (orderEnvOn).
const upgradePinTest = "v1.2.3"

// setUpgradeInfo makes the fake gateway's GET /api/install report release
// version and workspace hold hold.
func (g *fakeGateway) setUpgradeInfo(version, hold string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.info = gateway.InstallInfo{MaxSize: "small", RetainDays: 90, VisibleDays: 7, CookieZone: "example.com", Hold: hold, Version: version}
}

// upgradeRequests are the upgrade requests the fake gateway was sent.
func upgradeRequestsSent(g *fakeGateway) []gateway.InstallInput {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []gateway.InstallInput
	for _, q := range g.queued {
		if q.Kind == "upgrade" {
			out = append(out, q)
		}
	}
	return out
}

// endUpgradeRequests ends every open upgrade request in state with msg at
// at, as the installer agent does.
func endUpgradeRequests(g *fakeGateway, state, msg string, at time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := range g.requests {
		if g.requests[i].Kind == "upgrade" && (g.requests[i].State == "pending" || g.requests[i].State == "running") {
			g.requests[i].State, g.requests[i].Message, g.requests[i].FinishedAt = state, msg, at
		}
	}
}

// upgradeProblem is the hatchyard_upgrade problem the Health page shows
// for install row id, or nil.
func upgradeProblem(t *testing.T, e *orderEnv, id string) *problemRow {
	t.Helper()
	rep := e.srv.healthReport(context.Background(), e.srv.now(), 5*time.Second)
	for _, sp := range rep.Servers {
		if sp.id != id {
			continue
		}
		for _, p := range sp.Open {
			if p.kind == problemUpgrade {
				return &p
			}
		}
	}
	return nil
}

// A server at least v0.3.14 and below the pin is sent one upgrade to the
// pin, logged at Info; it is not sent another while that one is open.
func TestUpgradeQueuedOnce(t *testing.T) {
	e := newOrderEnv(t)
	readyOrderedServer(t, e)
	logs := cookieLogs(e)
	ctx := context.Background()
	e.gw.setUpgradeInfo("v0.3.14", "")
	e.srv.syncUpgradesOnce(ctx)
	q := upgradeRequestsSent(e.gw)
	if len(q) != 1 || q[0].Version != upgradePinTest || q[0].Action != gateway.UpgradeAction || q[0].RequestedBy != upgradeRequestedBy {
		t.Fatalf("upgrade requests: %+v", q)
	}
	info := linesAt(logs(), "INFO")
	if len(info) != 1 || info[0]["msg"] != "hatchyard upgrade: asked the server to upgrade" || info[0]["version"] != upgradePinTest ||
		info[0]["install_id"] == "" || info[0]["running"] != "v0.3.14" {
		t.Fatalf("info lines: %v", info)
	}
	e.srv.syncUpgradesOnce(ctx)
	e.srv.syncUpgradesOnce(ctx)
	if n := len(upgradeRequestsSent(e.gw)); n != 1 {
		t.Fatalf("%d requests while the first is open, want 1", n)
	}
	// It finishes on the pin: nothing more.
	endUpgradeRequests(e.gw, "done", "", e.srv.now())
	e.gw.setUpgradeInfo(upgradePinTest, "")
	e.srv.syncUpgradesOnce(ctx)
	if n := len(upgradeRequestsSent(e.gw)); n != 1 {
		t.Fatalf("%d requests once on the pin, want 1", n)
	}
}

// A server on the pin or later, or on a release that cannot upgrade from
// the console, is left alone. Versions compare as numbers.
func TestUpgradeVersionGate(t *testing.T) {
	e := newOrderEnv(t)
	readyOrderedServer(t, e)
	ctx := context.Background()
	for _, v := range []string{upgradePinTest, "v1.2.4", "v1.10.0", "v0.3.13", "v0.3.9", "v0.3.14-rc.1", "dev", "", "0.3.14"} {
		e.gw.setUpgradeInfo(v, "")
		e.srv.syncUpgradesOnce(ctx)
		if q := upgradeRequestsSent(e.gw); len(q) != 0 {
			t.Fatalf("a gateway on %q was sent %+v", v, q)
		}
	}
	// v0.3.100 is after v0.3.14 (not as text) and below the pin.
	e.gw.setUpgradeInfo("v0.3.100", "")
	e.srv.syncUpgradesOnce(ctx)
	if n := len(upgradeRequestsSent(e.gw)); n != 1 {
		t.Fatalf("%d requests for v0.3.100, want 1", n)
	}
}

// A console that is not a release build pins nothing and upgrades nothing.
func TestUpgradeNoPin(t *testing.T) {
	e := newOrderEnv(t)
	readyOrderedServer(t, e)
	e.srv.provision.Version = "dev"
	e.gw.setUpgradeInfo("v0.3.14", "")
	e.srv.syncUpgradesOnce(context.Background())
	if q := upgradeRequestsSent(e.gw); len(q) != 0 {
		t.Fatalf("a console without a pin sent %+v", q)
	}
}

// A server the customer connected themselves is never upgraded.
func TestUpgradeLeavesConnectedServers(t *testing.T) {
	e := newOrderEnv(t)
	b, _ := e.signedInBrowser("owner@example.test", "192.0.2.73")
	b.mustAddInstall("Own box", e.gw.URL(), gwKeyA)
	e.gw.setUpgradeInfo("v0.3.14", "")
	e.srv.syncUpgradesOnce(context.Background())
	if q := upgradeRequestsSent(e.gw); len(q) != 0 {
		t.Fatalf("a connected server was sent %+v", q)
	}
}

// Two servers due an upgrade: one per sweep, and the second only once the
// first has finished.
func TestUpgradeOneAtATime(t *testing.T) {
	e := newOrderEnv(t)
	gw2 := newFakeGateway(t, gwKeyB, "fedcba9876543210fedcba9876543210")
	b, _ := e.signedInSiteAdmin("buyer@example.test", "192.0.2.71")
	target := e.gw.URL()
	e.srv.orderGatewayURL = func(*Order, string, string) string { return target }
	b.mustOrder("First server")
	if rec := e.register(e.do.tokenOf(t, 0), e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	target = gw2.URL()
	b.mustOrder("Second server")
	if rec := e.register(e.do.tokenOf(t, 1), gw2.URL(), gwKeyB); rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	ctx := context.Background()
	e.gw.setUpgradeInfo("v0.3.14", "")
	gw2.setUpgradeInfo("v0.3.14", "")
	e.srv.syncUpgradesOnce(ctx)
	n1, n2 := len(upgradeRequestsSent(e.gw)), len(upgradeRequestsSent(gw2))
	if n1+n2 != 1 {
		t.Fatalf("%d and %d requests in one sweep, want 1 in all", n1, n2)
	}
	first, second := e.gw, gw2
	if n2 == 1 {
		first, second = gw2, e.gw
	}
	// The first is still open: the second waits.
	e.srv.syncUpgradesOnce(ctx)
	if n := len(upgradeRequestsSent(second)); n != 0 {
		t.Fatalf("%d requests to the second server while the first is open, want 0", n)
	}
	// The first is running while its gateway is not reached: still waits.
	first.mu.Lock()
	first.down = http.StatusBadGateway
	first.mu.Unlock()
	e.srv.syncUpgradesOnce(ctx)
	if n := len(upgradeRequestsSent(second)); n != 0 {
		t.Fatalf("%d requests to the second server while the first is not reached, want 0", n)
	}
	first.mu.Lock()
	first.down = 0
	first.mu.Unlock()
	endUpgradeRequests(first, "done", "", e.srv.now())
	first.setUpgradeInfo(upgradePinTest, "")
	e.srv.syncUpgradesOnce(ctx)
	if n := len(upgradeRequestsSent(second)); n != 1 {
		t.Fatalf("%d requests to the second server once the first finished, want 1", n)
	}
	if n := len(upgradeRequestsSent(first)); n != 1 {
		t.Fatalf("%d requests to the first server, want 1", n)
	}
}

// An upgrade already open on the server, whoever sent it, is waited for.
func TestUpgradeAlreadyRunning(t *testing.T) {
	e := newOrderEnv(t)
	readyOrderedServer(t, e)
	e.gw.mu.Lock()
	e.gw.requests = append(e.gw.requests, gateway.InstallRequest{ID: "reqbyhand", Kind: "upgrade", Action: gateway.UpgradeAction,
		Version: "v1.2.0", RequestedBy: "operator", State: "running", CreatedAt: e.srv.now()})
	e.gw.mu.Unlock()
	e.gw.setUpgradeInfo("v0.3.14", "")
	e.srv.syncUpgradesOnce(context.Background())
	if q := upgradeRequestsSent(e.gw); len(q) != 0 {
		t.Fatalf("a server with an upgrade running was sent %+v", q)
	}
}

// A Stopped (held) workspace is not upgraded, whether the gateway or the
// console's billing says so.
func TestUpgradeNotWhileStopped(t *testing.T) {
	e := newOrderEnv(t)
	_, team := readyOrderedServer(t, e)
	ctx := context.Background()
	for _, hold := range []string{gateway.HoldUnpaid, gateway.HoldEnded} {
		e.gw.setUpgradeInfo("v0.3.14", hold)
		e.srv.syncUpgradesOnce(ctx)
		if q := upgradeRequestsSent(e.gw); len(q) != 0 {
			t.Fatalf("a server held %q was sent %+v", hold, q)
		}
	}
	e.gw.setUpgradeInfo("v0.3.14", "")
	if err := e.store.PutHold(team, holdUnpaid, e.srv.now()); err != nil {
		t.Fatal(err)
	}
	e.srv.syncUpgradesOnce(ctx)
	if q := upgradeRequestsSent(e.gw); len(q) != 0 {
		t.Fatalf("a team held in billing was sent %+v", q)
	}
	if err := e.store.DeleteHold(team); err != nil {
		t.Fatal(err)
	}
	e.srv.syncUpgradesOnce(ctx)
	if n := len(upgradeRequestsSent(e.gw)); n != 1 {
		t.Fatalf("%d requests once the hold ended, want 1", n)
	}
}

const upgradeRollback = "The upgrade to v1.2.3 failed; the previous Hatchyard is back. hatchyard upgrade did not finish."

// A failed upgrade: logged once at Warn, shown on the Health page, alerted
// once, not tried again for 6 hours (also after a restart), and cleared
// once the server is on the pin.
func TestUpgradeFailureBacksOff(t *testing.T) {
	e := newOrderEnv(t)
	row, _ := readyOrderedServer(t, e)
	now := cookieClock(e)
	logs := cookieLogs(e)
	var mu sync.Mutex
	alerts := 0
	e.srv.capture = func(_ context.Context, msg, _ string, _ ...slog.Attr) {
		if msg == "health: the console could not upgrade a server's Hatchyard" {
			mu.Lock()
			alerts++
			mu.Unlock()
		}
	}
	ctx := context.Background()
	e.gw.setUpgradeInfo("v0.3.14", "")
	e.srv.syncUpgradesOnce(ctx)
	failedAt := *now
	endUpgradeRequests(e.gw, "failed", upgradeRollback, failedAt)
	*now = now.Add(5 * time.Minute)
	e.srv.syncUpgradesOnce(ctx)
	e.srv.syncUpgradesOnce(ctx)
	if n := len(upgradeRequestsSent(e.gw)); n != 1 {
		t.Fatalf("%d requests right after the failure, want 1", n)
	}
	warns := linesAt(logs(), "WARN")
	if len(warns) != 1 || warns[0]["msg"] != "hatchyard upgrade: the server could not upgrade; the console tries again in 6 hours" ||
		warns[0]["install_id"] == "" || warns[0]["message"] != upgradeRollback || warns[0]["version"] != upgradePinTest {
		t.Fatalf("warn lines: %v", warns)
	}
	p := upgradeProblem(t, e, row)
	if p == nil || p.Label != "Hatchyard upgrade could not finish" || p.What != "Whole server" || p.Detail != upgradeRollback || p.Since != "5 minutes ago" {
		t.Fatalf("the Health page's problem: %+v", p)
	}
	e.srv.sweepHealthOnce(ctx, *now)
	e.srv.sweepHealthOnce(ctx, *now)
	mu.Lock()
	n := alerts
	mu.Unlock()
	if n != 1 {
		t.Fatalf("%d Sentry alerts, want 1", n)
	}
	// A restart forgets the console's memory; the gateway's list keeps the wait.
	e.srv.upgrades.mu.Lock()
	e.srv.upgrades.byInstall = nil
	e.srv.upgrades.mu.Unlock()
	*now = now.Add(5 * time.Hour)
	e.srv.syncUpgradesOnce(ctx)
	if n := len(upgradeRequestsSent(e.gw)); n != 1 {
		t.Fatalf("%d requests 5 hours after the failure, want 1", n)
	}
	if p := upgradeProblem(t, e, row); p == nil || p.Detail != upgradeRollback {
		t.Fatalf("the problem after a restart: %+v", p)
	}
	*now = failedAt.Add(upgradeBackOff)
	e.srv.syncUpgradesOnce(ctx)
	if n := len(upgradeRequestsSent(e.gw)); n != 2 {
		t.Fatalf("%d requests 6 hours after the failure, want 2", n)
	}
	// This one works: the problem clears.
	endUpgradeRequests(e.gw, "done", "", *now)
	e.gw.setUpgradeInfo(upgradePinTest, "")
	e.srv.syncUpgradesOnce(ctx)
	if p := upgradeProblem(t, e, row); p != nil {
		t.Fatalf("the problem is still shown on the pin: %+v", p)
	}
	e.srv.upgrades.mu.Lock()
	kept := len(e.srv.upgrades.byInstall)
	e.srv.upgrades.mu.Unlock()
	if kept != 0 {
		t.Fatalf("%d entries kept once on the pin, want 0", kept)
	}
}

// A request the gateway refuses waits 6 hours and is a problem; a 409 is
// tried again on the next sweep and is not.
func TestUpgradeRefusedAndConflict(t *testing.T) {
	e := newOrderEnv(t)
	row, _ := readyOrderedServer(t, e)
	now := cookieClock(e)
	logs := cookieLogs(e)
	ctx := context.Background()
	e.gw.setUpgradeInfo("v0.3.14", "")
	e.gw.mu.Lock()
	e.gw.refuse, e.gw.refuseMsg = http.StatusConflict, "an upgrade of Hatchyard on this server is already waiting or running"
	e.gw.mu.Unlock()
	e.srv.syncUpgradesOnce(ctx)
	if l := linesAt(logs(), "WARN"); len(l) != 0 || upgradeProblem(t, e, row) != nil {
		t.Fatalf("a conflict was a failure: %v", l)
	}
	e.gw.mu.Lock()
	e.gw.refuse, e.gw.refuseMsg = http.StatusBadRequest, "not taken"
	e.gw.mu.Unlock()
	e.srv.syncUpgradesOnce(ctx)
	e.gw.mu.Lock()
	e.gw.refuse = 0
	e.gw.mu.Unlock()
	*now = now.Add(time.Hour)
	e.srv.syncUpgradesOnce(ctx)
	if n := len(upgradeRequestsSent(e.gw)); n != 0 {
		t.Fatalf("%d requests taken within 6 hours of a refusal, want 0", n)
	}
	warns := linesAt(logs(), "WARN")
	if len(warns) != 1 || warns[0]["msg"] != "hatchyard upgrade: the gateway refused the request; the console tries again in 6 hours" || warns[0]["status"] != float64(http.StatusBadRequest) {
		t.Fatalf("warn lines: %v", warns)
	}
	if upgradeProblem(t, e, row) == nil {
		t.Fatal("a refusal is not shown on the Health page")
	}
	*now = now.Add(5 * time.Hour)
	e.srv.syncUpgradesOnce(ctx)
	if n := len(upgradeRequestsSent(e.gw)); n != 1 {
		t.Fatalf("%d requests 6 hours on, want 1", n)
	}
}
