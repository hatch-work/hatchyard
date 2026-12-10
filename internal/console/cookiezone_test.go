package console

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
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

// failCookieRequests ends every open cookie_zone request failed with msg,
// as the installer agent does after a rollback.
func failCookieRequests(g *fakeGateway, msg string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := range g.requests {
		if g.requests[i].Kind == "policy" && g.requests[i].State == "pending" {
			g.requests[i].State, g.requests[i].Message = "failed", msg
		}
	}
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

// An agent rollback: logged once, shown on the Health page, and not tried
// again for 6 hours; once the zone is in force the problem clears.
func TestCookieZoneFailureBacksOff(t *testing.T) {
	e := newOrderEnv(t)
	row, _ := readyOrderedServer(t, e)
	now := cookieClock(e)
	logs := cookieLogs(e)
	ctx := context.Background()
	e.gw.setCookieInfo("v0.3.12", "")
	e.srv.syncCookieZoneOnce(ctx)
	if n := len(cookieRequests(e.gw)); n != 1 {
		t.Fatalf("%d requests, want 1", n)
	}
	const msg = "The cookie filter could not be turned on; Traefik is back as it was. Traefik did not answer in time."
	failCookieRequests(e.gw, msg)
	*now = now.Add(5 * time.Minute)
	e.srv.syncCookieZoneOnce(ctx)
	e.srv.syncCookieZoneOnce(ctx)
	if n := len(cookieRequests(e.gw)); n != 1 {
		t.Fatalf("%d requests right after the failure, want 1", n)
	}
	errs := linesAt(logs(), "ERROR")
	if len(errs) != 1 || errs[0]["msg"] != "cookie filter: the server could not turn it on; it is tried again in 6 hours" ||
		errs[0]["install_id"] == "" || errs[0]["message"] != msg {
		t.Fatalf("error lines: %v", errs)
	}
	p := cookieProblem(t, e, row)
	if p == nil || p.Label != "Cookie filter could not be turned on" || p.What != "Whole server" || p.Detail != msg {
		t.Fatalf("the Health page's problem: %+v", p)
	}

	*now = now.Add(5 * time.Hour)
	e.srv.syncCookieZoneOnce(ctx)
	if n := len(cookieRequests(e.gw)); n != 1 {
		t.Fatalf("%d requests 5 hours after the failure, want 1", n)
	}
	*now = now.Add(time.Hour)
	e.srv.syncCookieZoneOnce(ctx)
	if n := len(cookieRequests(e.gw)); n != 2 {
		t.Fatalf("%d requests 6 hours after the failure, want 2", n)
	}
	// Still shown while the second try waits.
	if cookieProblem(t, e, row) == nil {
		t.Fatal("the problem cleared before the zone was in force")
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

// A request the gateway refuses (400) is treated as a failure: logged,
// shown, and not sent again for 6 hours.
func TestCookieZoneRefusedBacksOff(t *testing.T) {
	e := newOrderEnv(t)
	row, _ := readyOrderedServer(t, e)
	now := cookieClock(e)
	logs := cookieLogs(e)
	ctx := context.Background()
	e.gw.setCookieInfo("v0.3.12", "")
	e.gw.mu.Lock()
	e.gw.refuse, e.gw.refuseMsg = http.StatusBadRequest, "cookie_zone must be a parent of the server's domain"
	e.gw.mu.Unlock()
	e.srv.syncCookieZoneOnce(ctx)
	e.gw.mu.Lock()
	e.gw.refuse = 0
	e.gw.mu.Unlock()
	*now = now.Add(time.Hour)
	e.srv.syncCookieZoneOnce(ctx)
	if n := len(cookieRequests(e.gw)); n != 0 {
		t.Fatalf("%d requests taken within 6 hours of a refusal, want 0", n)
	}
	errs := linesAt(logs(), "ERROR")
	if len(errs) != 1 || errs[0]["msg"] != "cookie filter: the gateway refused the request to turn it on; it is tried again in 6 hours" || errs[0]["install_id"] == "" {
		t.Fatalf("error lines: %v", errs)
	}
	if cookieProblem(t, e, row) == nil {
		t.Fatal("a refusal is not shown on the Health page")
	}
	*now = now.Add(5 * time.Hour)
	e.srv.syncCookieZoneOnce(ctx)
	if n := len(cookieRequests(e.gw)); n != 1 {
		t.Fatalf("%d requests 6 hours after the refusal, want 1", n)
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
	if errs := linesAt(logs(), "ERROR"); len(errs) != 0 {
		t.Fatalf("a conflict was logged as an error: %v", errs)
	}
	if p := cookieProblem(t, e, row); p != nil {
		t.Fatalf("a conflict is shown as a problem: %+v", p)
	}
}
