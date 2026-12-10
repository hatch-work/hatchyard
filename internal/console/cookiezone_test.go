package console

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// setCookieInfo makes the fake gateway's GET /api/install report release
// version and cookie zone zone, with the tool call days a Standard
// server already has, so only the cookie filter is in question.
func (g *fakeGateway) setCookieInfo(version, zone string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.info = gateway.InstallInfo{MaxSize: "small", RetainDays: 90, VisibleDays: 7, CookieZone: zone, Version: version}
}

// cookieRequests are the cookie_zone requests the fake gateway was sent.
func cookieRequests(g *fakeGateway) []gateway.InstallInput {
	var out []gateway.InstallInput
	for _, q := range policyRequests(g) {
		if _, ok := q.Set[gateway.PolicyCookieZone]; ok {
			out = append(out, q)
		}
	}
	return out
}

// failCookieRequests ends every open cookie_zone request failed with msg
// at at, as the installer agent does after a rollback.
func failCookieRequests(g *fakeGateway, msg string, at time.Time) {
	endCookieRequests(g, "failed", msg, at)
}

// endCookieRequests ends every open policy request in state with msg at at.
func endCookieRequests(g *fakeGateway, state, msg string, at time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := range g.requests {
		if g.requests[i].Kind == "policy" && g.requests[i].State == "pending" {
			g.requests[i].State, g.requests[i].Message, g.requests[i].FinishedAt = state, msg, at
		}
	}
}

// forgetCookieState drops what the console remembers, as a restart does.
func forgetCookieState(e *orderEnv) {
	e.srv.cookieZone.mu.Lock()
	e.srv.cookieZone.byInstall = nil
	e.srv.cookieZone.mu.Unlock()
}

// cookieAlerts counts the Sentry alerts the health sweep raises for the
// cookie filter.
func cookieAlerts(e *orderEnv) func() int {
	var mu sync.Mutex
	n := 0
	e.srv.capture = func(_ context.Context, msg, _ string, _ ...slog.Attr) {
		if msg == "health: the console could not turn on a server's cookie filter" {
			mu.Lock()
			n++
			mu.Unlock()
		}
	}
	return func() int { mu.Lock(); defer mu.Unlock(); return n }
}

// cookieClock sets the console's clock to a time the test moves.
func cookieClock(e *orderEnv) *time.Time {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	e.srv.now = func() time.Time { return now }
	return &now
}

// cookieLogs sends the console's log to a buffer and returns its lines.
func cookieLogs(e *orderEnv) func() []map[string]any {
	var out bytes.Buffer
	e.srv.log = slog.New(slog.NewJSONHandler(&out, nil))
	return func() []map[string]any { return logLines(e.t, &out) }
}

// cookieProblem is the cookie_filter problem the Health page shows for
// install row id, or nil.
func cookieProblem(t *testing.T, e *orderEnv, id string) *problemRow {
	t.Helper()
	rep := e.srv.healthReport(context.Background(), e.srv.now(), 5*time.Second)
	for _, sp := range rep.Servers {
		if sp.id != id {
			continue
		}
		for _, p := range sp.Open {
			if p.kind == problemCookieFilter {
				return &p
			}
		}
	}
	return nil
}

// Only a gateway from v0.3.12 on is sent the cookie zone; one that does
// not say its release, a local build or anything else is too old.
func TestCookieZoneVersionGate(t *testing.T) {
	e := newOrderEnv(t)
	readyOrderedServer(t, e)
	ctx := context.Background()
	for _, v := range []string{"", "dev", "v0.3.11", "v0.3.12-rc.1", "0.3.12", "latest"} {
		e.gw.setCookieInfo(v, "")
		e.srv.syncCookieZoneOnce(ctx)
		if q := cookieRequests(e.gw); len(q) != 0 {
			t.Fatalf("a gateway on %q was sent %+v", v, q)
		}
	}
	logs := cookieLogs(e)
	e.gw.setCookieInfo("v0.3.12", "")
	e.srv.syncCookieZoneOnce(ctx)
	q := policyRequests(e.gw)
	if len(q) != 1 {
		t.Fatalf("%d policy requests, want 1", len(q))
	}
	if q[0].Action != gateway.PolicyAction || len(q[0].Set) != 1 || q[0].Set[gateway.PolicyCookieZone] != "example.com" ||
		q[0].RequestedBy != cookieZoneRequestedBy {
		t.Fatalf("the request is not the cookie zone alone: %+v", q[0])
	}
	info := linesAt(logs(), "INFO")
	if len(info) != 1 || info[0]["msg"] != "cookie filter: asked the server to turn it on" || info[0]["zone"] != "example.com" || info[0]["install_id"] == "" {
		t.Fatalf("info lines: %v", info)
	}
	// Waiting for the agent: not sent again.
	e.srv.syncCookieZoneOnce(ctx)
	if n := len(cookieRequests(e.gw)); n != 1 {
		t.Fatalf("%d requests while the first waits, want 1", n)
	}
}

// A server with a cookie zone in force, whatever it is, is left alone.
func TestCookieZoneOnlyWhenOff(t *testing.T) {
	e := newOrderEnv(t)
	readyOrderedServer(t, e)
	ctx := context.Background()
	for _, z := range []string{"example.com", "example.test"} {
		e.gw.setCookieInfo("v0.3.13", z)
		e.srv.syncCookieZoneOnce(ctx)
		if q := cookieRequests(e.gw); len(q) != 0 {
			t.Fatalf("a server with zone %q was sent %+v", z, q)
		}
	}
}

// A server the customer connected themselves is theirs to set.
func TestCookieZoneLeavesConnectedServers(t *testing.T) {
	e := newOrderEnv(t)
	b, _ := e.signedInBrowser("owner@example.test", "192.0.2.73")
	b.mustAddInstall("Own box", e.gw.URL(), gwKeyA)
	e.gw.setCookieInfo("v0.3.12", "")
	e.srv.syncCookieZoneOnce(context.Background())
	if q := cookieRequests(e.gw); len(q) != 0 {
		t.Fatalf("a connected server was sent %+v", q)
	}
}

const cookieRollback = "The cookie filter could not be turned on; Traefik is back as it was. Traefik did not answer in time."

// An agent rollback: logged once, shown on the Health page, alerted once,
// and not tried again for 6 hours; once the zone is in force the problem
// clears.
func TestCookieZoneFailureBacksOff(t *testing.T) {
	e := newOrderEnv(t)
	row, _ := readyOrderedServer(t, e)
	now := cookieClock(e)
	logs := cookieLogs(e)
	alerts := cookieAlerts(e)
	ctx := context.Background()
	e.gw.setCookieInfo("v0.3.12", "")
	e.srv.syncCookieZoneOnce(ctx)
	if n := len(cookieRequests(e.gw)); n != 1 {
		t.Fatalf("%d requests, want 1", n)
	}
	failedAt := *now
	failCookieRequests(e.gw, cookieRollback, failedAt)
	*now = now.Add(5 * time.Minute)
	e.srv.syncCookieZoneOnce(ctx)
	e.srv.syncCookieZoneOnce(ctx)
	if n := len(cookieRequests(e.gw)); n != 1 {
		t.Fatalf("%d requests right after the failure, want 1", n)
	}
	warns := linesAt(logs(), "WARN")
	if len(warns) != 1 || warns[0]["msg"] != "cookie filter: the server could not turn it on; the console tries again in 6 hours" ||
		warns[0]["install_id"] == "" || warns[0]["message"] != cookieRollback {
		t.Fatalf("warn lines: %v", warns)
	}
	if errs := linesAt(logs(), "ERROR"); len(errs) != 0 {
		t.Fatalf("error lines (the health alert is the one Sentry issue): %v", errs)
	}
	p := cookieProblem(t, e, row)
	if p == nil || p.Label != "Cookie filter could not be turned on" || p.What != "Whole server" || p.Detail != cookieRollback || p.Since != "5 minutes ago" {
		t.Fatalf("the Health page's problem: %+v", p)
	}
	e.srv.sweepHealthOnce(ctx, *now)
	e.srv.sweepHealthOnce(ctx, *now)
	if n := alerts(); n != 1 {
		t.Fatalf("%d Sentry alerts, want 1", n)
	}

	*now = now.Add(5 * time.Hour)
	e.srv.syncCookieZoneOnce(ctx)
	if n := len(cookieRequests(e.gw)); n != 1 {
		t.Fatalf("%d requests 5 hours after the failure, want 1", n)
	}
	*now = failedAt.Add(cookieZoneBackOff)
	e.srv.syncCookieZoneOnce(ctx)
	if n := len(cookieRequests(e.gw)); n != 2 {
		t.Fatalf("%d requests 6 hours after the failure, want 2", n)
	}
	// It fails again: the problem still dates from the first failure.
	failCookieRequests(e.gw, cookieRollback, *now)
	*now = now.Add(time.Hour)
	e.srv.syncCookieZoneOnce(ctx)
	if p := cookieProblem(t, e, row); p == nil || p.Since != "7 hours ago" {
		t.Fatalf("the problem after a second failure: %+v", p)
	}
	e.srv.sweepHealthOnce(ctx, *now)
	if n := alerts(); n != 1 {
		t.Fatalf("%d Sentry alerts after a second failure in the same problem, want 1", n)
	}
	e.gw.setCookieInfo("v0.3.12", "example.com")
	e.srv.syncCookieZoneOnce(ctx)
	if p := cookieProblem(t, e, row); p != nil {
		t.Fatalf("the problem is still shown with the zone in force: %+v", p)
	}
	e.srv.cookieZone.mu.Lock()
	n := len(e.srv.cookieZone.byInstall)
	e.srv.cookieZone.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d entries kept once the zone is in force, want 0", n)
	}
}

// After a restart the console reads the failed request from the gateway's
// list: nothing is sent within 6 hours of it, and the problem is shown
// again.
func TestCookieZoneRestartAfterFailure(t *testing.T) {
	e := newOrderEnv(t)
	row, _ := readyOrderedServer(t, e)
	now := cookieClock(e)
	ctx := context.Background()
	e.gw.setCookieInfo("v0.3.12", "")
	e.srv.syncCookieZoneOnce(ctx)
	failCookieRequests(e.gw, cookieRollback, *now)
	*now = now.Add(time.Minute)
	e.srv.syncCookieZoneOnce(ctx)
	forgetCookieState(e)
	*now = now.Add(time.Hour)
	e.srv.syncCookieZoneOnce(ctx)
	if n := len(cookieRequests(e.gw)); n != 1 {
		t.Fatalf("%d requests after a restart within 6 hours of a failure, want 1", n)
	}
	if p := cookieProblem(t, e, row); p == nil || p.Detail != cookieRollback {
		t.Fatalf("the problem after a restart: %+v", p)
	}
	*now = now.Add(5 * time.Hour)
	e.srv.syncCookieZoneOnce(ctx)
	if n := len(cookieRequests(e.gw)); n != 2 {
		t.Fatalf("%d requests 6 hours after the failure, want 2", n)
	}
}

// A request still open when the console restarts is waited for, not sent
// again.
func TestCookieZoneRestartWhilePending(t *testing.T) {
	e := newOrderEnv(t)
	readyOrderedServer(t, e)
	ctx := context.Background()
	e.gw.setCookieInfo("v0.3.12", "")
	e.srv.syncCookieZoneOnce(ctx)
	forgetCookieState(e)
	e.srv.syncCookieZoneOnce(ctx)
	e.srv.syncCookieZoneOnce(ctx)
	if n := len(cookieRequests(e.gw)); n != 1 {
		t.Fatalf("%d requests after a restart while one is open, want 1", n)
	}
}

// A request that finished done while the zone is still not in force:
// one Warn, no problem, and the next try 6 hours on.
func TestCookieZoneDoneWithoutZone(t *testing.T) {
	e := newOrderEnv(t)
	row, _ := readyOrderedServer(t, e)
	now := cookieClock(e)
	logs := cookieLogs(e)
	ctx := context.Background()
	e.gw.setCookieInfo("v0.3.12", "")
	e.srv.syncCookieZoneOnce(ctx)
	endCookieRequests(e.gw, "done", "", *now)
	*now = now.Add(time.Minute)
	e.srv.syncCookieZoneOnce(ctx)
	e.srv.syncCookieZoneOnce(ctx)
	warns := linesAt(logs(), "WARN")
	if len(warns) != 1 || warns[0]["msg"] != "cookie filter: the request finished but the server does not report the zone in force; the console tries again in 6 hours" {
		t.Fatalf("warn lines: %v", warns)
	}
	if p := cookieProblem(t, e, row); p != nil {
		t.Fatalf("a done request is shown as a problem: %+v", p)
	}
	*now = now.Add(6 * time.Hour)
	e.srv.syncCookieZoneOnce(ctx)
	if n := len(cookieRequests(e.gw)); n != 2 {
		t.Fatalf("%d requests 6 hours after it was done, want 2", n)
	}
}

// A request the gateway refuses (400, 403) or fails on (5xx) waits 6
// hours, logged in words that say which.
func TestCookieZoneRefusedBacksOff(t *testing.T) {
	for _, c := range []struct {
		status int
		msg    string
	}{
		{http.StatusBadRequest, "cookie filter: the gateway refused the request to turn it on; the console tries again in 6 hours"},
		{http.StatusForbidden, "cookie filter: the gateway refused the request to turn it on; the console tries again in 6 hours"},
		{http.StatusServiceUnavailable, "cookie filter: the gateway had an error with the request to turn it on; the console tries again in 6 hours"},
	} {
		t.Run(http.StatusText(c.status), func(t *testing.T) {
			e := newOrderEnv(t)
			row, _ := readyOrderedServer(t, e)
			now := cookieClock(e)
			logs := cookieLogs(e)
			ctx := context.Background()
			e.gw.setCookieInfo("v0.3.12", "")
			e.gw.mu.Lock()
			e.gw.refuse, e.gw.refuseMsg = c.status, "not taken"
			e.gw.mu.Unlock()
			e.srv.syncCookieZoneOnce(ctx)
			e.gw.mu.Lock()
			e.gw.refuse = 0
			e.gw.mu.Unlock()
			*now = now.Add(time.Hour)
			e.srv.syncCookieZoneOnce(ctx)
			if n := len(cookieRequests(e.gw)); n != 0 {
				t.Fatalf("%d requests taken within 6 hours, want 0", n)
			}
			warns := linesAt(logs(), "WARN")
			if len(warns) != 1 || warns[0]["msg"] != c.msg || warns[0]["install_id"] == "" || warns[0]["status"] != float64(c.status) {
				t.Fatalf("warn lines: %v", warns)
			}
			if cookieProblem(t, e, row) == nil {
				t.Fatal("not shown on the Health page")
			}
			*now = now.Add(5 * time.Hour)
			e.srv.syncCookieZoneOnce(ctx)
			if n := len(cookieRequests(e.gw)); n != 1 {
				t.Fatalf("%d requests 6 hours on, want 1", n)
			}
		})
	}
}

// A 409 (another policy request is open) is tried again on the next sweep,
// and is not a failure.
func TestCookieZoneRetriedAfterConflict(t *testing.T) {
	e := newOrderEnv(t)
	row, _ := readyOrderedServer(t, e)
	logs := cookieLogs(e)
	ctx := context.Background()
	e.gw.setCookieInfo("v0.3.12", "")
	e.gw.mu.Lock()
	e.gw.refuse, e.gw.refuseMsg = http.StatusConflict, "a policy request is already open"
	e.gw.mu.Unlock()
	e.srv.syncCookieZoneOnce(ctx)
	e.gw.mu.Lock()
	e.gw.refuse = 0
	e.gw.mu.Unlock()
	e.srv.syncCookieZoneOnce(ctx)
	if n := len(cookieRequests(e.gw)); n != 1 {
		t.Fatalf("%d requests after the conflict cleared, want 1", n)
	}
	if l := append(linesAt(logs(), "ERROR"), linesAt(logs(), "WARN")...); len(l) != 0 {
		t.Fatalf("a conflict was logged as a failure: %v", l)
	}
	if p := cookieProblem(t, e, row); p != nil {
		t.Fatalf("a conflict is shown as a problem: %+v", p)
	}
}

// A gateway that does not answer in time is tried on the next sweep; one
// that took the request but whose reply was lost is not sent another.
func TestCookieZoneTimeout(t *testing.T) {
	for _, kept := range []bool{false, true} {
		e := newOrderEnv(t)
		row, _ := readyOrderedServer(t, e)
		e.srv.healthTimeout = 100 * time.Millisecond
		ctx := context.Background()
		e.gw.setCookieInfo("v0.3.12", "")
		e.gw.mu.Lock()
		e.gw.queueDelay, e.gw.queueKept = 400*time.Millisecond, kept
		e.gw.mu.Unlock()
		e.srv.syncCookieZoneOnce(ctx)
		time.Sleep(500 * time.Millisecond)
		e.gw.mu.Lock()
		e.gw.queueDelay = 0
		e.gw.mu.Unlock()
		e.srv.healthTimeout = 5 * time.Second
		e.srv.syncCookieZoneOnce(ctx)
		if n := len(cookieRequests(e.gw)); n != 1 {
			t.Fatalf("kept=%v: %d requests after the timeout, want 1", kept, n)
		}
		if p := cookieProblem(t, e, row); p != nil {
			t.Fatalf("kept=%v: a timeout is shown as a problem: %+v", kept, p)
		}
	}
}
