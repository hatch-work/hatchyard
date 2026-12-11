package console

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
	gateway "github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/obs"
)

// healthEnv is a console logging through obs, with a signed-in site admin
// and gateway calls allowed to the test's loopback gateways.
func healthEnv(t *testing.T) (*testEnv, *browser) {
	t.Helper()
	e, _ := newObsEnv(t, "")
	e.srv.allowLoopbackHTTP = true
	e.srv.healthTimeout = 500 * time.Millisecond
	e.addAccount("admin@example.test", "admin-password-1", true)
	a := e.browser("192.0.2.10")
	a.mustSignIn("admin@example.test", "admin-password-1")
	return e, a
}

// seedOrder stores an order in state, made age ago.
func seedOrder(t *testing.T, e *testEnv, acct int64, id, name, state string, age time.Duration) {
	t.Helper()
	at := e.clock.Now().Add(-age)
	o := Order{ID: id, TeamID: teamOf(t, e, acct), AccountID: acct, Name: name, State: state, TokenHash: "hash-" + id, TokenExpiresAt: at.Add(2 * time.Hour),
		Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64", CreatedAt: at, Slug: "seed-" + id}
	if err := e.store.CreateOrder(o, orderLimits{99, 99, 99, 99}); err != nil {
		t.Fatal(err)
	}
}

func setOrderState(t *testing.T, e *testEnv, id, state string) {
	t.Helper()
	if _, err := e.store.db.Exec(`UPDATE orders SET state = ? WHERE id = ?`, state, id); err != nil {
		t.Fatal(err)
	}
}

// seedInstall stores an install of acct whose gateway is g.
func seedInstall(t *testing.T, e *testEnv, acct int64, id, name string, g *fakeGateway, key, pinIP string) {
	t.Helper()
	sealed, err := e.srv.sealer.Seal(id, []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	url := "https://gateway.example.test:1"
	if g != nil {
		url = g.URL()
	}
	if err := e.store.CreateInstall(Install{ID: id, TeamID: teamOf(t, e, acct), AccountID: acct, Name: name, URL: url,
		InstallID: id, SealedKey: sealed, CreatedAt: e.clock.Now(), PinIP: pinIP}); err != nil {
		t.Fatal(err)
	}
}

func TestHealthPageIsSiteAdminOnly(t *testing.T) {
	e, _ := healthEnv(t)
	if rec := e.browser("192.0.2.11").do("GET", "/admin/health", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("signed out: %d", rec.Code)
	}
	u, _ := e.signedInBrowser("user@example.test", "192.0.2.12")
	if rec := u.do("GET", "/admin/health", nil); rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "Recent errors") {
		t.Fatalf("non-admin: %d", rec.Code)
	}
	if rec := u.do("GET", "/workspaces", nil); strings.Contains(rec.Body.String(), `href="/admin/health"`) {
		t.Fatal("a non-admin's sidebar links to the Health page")
	}
}

func TestHealthPageEmpty(t *testing.T) {
	_, a := healthEnv(t)
	rec := a.do("GET", "/admin/health", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`href="/admin/health" aria-current="page"`,
		"Servers stuck while being set up", "No server is stuck.",
		"Servers that failed today", "No server failed in the last 24 hours.",
		"Installs that failed today", "No install failed in the last 24 hours.",
		"Servers the console cannot reach", "The console reached every server.",
		"Recent errors", "No errors since the console started.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the empty Health page lacks %q", want)
		}
	}
	if strings.Contains(body, "style=") || strings.Contains(withoutConsoleJS(body), "<script") {
		t.Error("the Health page has inline style or script")
	}
}

func TestHealthStuckOrders(t *testing.T) {
	e, a := healthEnv(t)
	acct := e.addAccount("buyer@example.test", "a long test password", false)
	seedOrder(t, e, acct, strings.Repeat("1", 32), "Old box", orderInstalling, 31*time.Minute)
	seedOrder(t, e, acct, strings.Repeat("2", 32), "New box", orderInstalling, 29*time.Minute)
	seedOrder(t, e, acct, strings.Repeat("3", 32), "Booting box", orderBooting, 2*time.Hour)
	seedOrder(t, e, acct, strings.Repeat("4", 32), "Done box", orderReady, 2*time.Hour)
	seedOrder(t, e, acct, strings.Repeat("5", 32), "Broken box", orderFailed, time.Hour)
	if _, err := e.store.db.Exec(`UPDATE orders SET failed_at = ?, reason = 'The install script stopped.' WHERE id = ?`,
		ts(e.clock.Now().Add(-time.Hour)), strings.Repeat("5", 32)); err != nil {
		t.Fatal(err)
	}
	seedOrder(t, e, acct, strings.Repeat("6", 32), "Ancient failure", orderFailed, 72*time.Hour)
	e.store.db.Exec(`UPDATE orders SET failed_at = ? WHERE id = ?`, ts(e.clock.Now().Add(-48*time.Hour)), strings.Repeat("6", 32))

	rep := e.srv.healthReport(context.Background(), e.clock.Now(), e.srv.healthDeadline)
	var stuck []string
	for _, o := range rep.StuckOrders {
		stuck = append(stuck, o.Name)
	}
	if strings.Join(stuck, ",") != "Old box,Booting box" && strings.Join(stuck, ",") != "Booting box,Old box" {
		t.Fatalf("stuck orders: %v, want Old box (31m) and Booting box, not New box (29m)", stuck)
	}
	if len(rep.FailedOrders) != 1 || rep.FailedOrders[0].Name != "Broken box" {
		t.Fatalf("failed orders: %+v", rep.FailedOrders)
	}
	body := a.do("GET", "/admin/health", nil).Body.String()
	for _, want := range []string{"Old box", "Booting box", "Broken box", "The install script stopped.", "buyer@example.test", "2 stuck", "1 failed"} {
		if !strings.Contains(body, want) {
			t.Errorf("the Health page lacks %q", want)
		}
	}
	for _, not := range []string{"New box", "Done box", "Ancient failure"} {
		if strings.Contains(body, not) {
			t.Errorf("the Health page lists %q", not)
		}
	}
}

func TestHealthFailedRequestsShowTraceID(t *testing.T) {
	e, a := healthEnv(t)
	acct := e.addAccount("dev@example.test", "a long test password", false)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	now := e.clock.Now()
	const trace = "4bf92f3577b34da6a3ce929d0e0e4736"
	g.requests = []gateway.InstallRequest{
		{ID: "req-failed", Action: "install", Bundle: "gitea", State: "failed", Message: "the image could not be pulled", TraceID: trace, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour)},
		{ID: "req-old", Action: "install", Bundle: "plane", State: "failed", Message: "an old failure", TraceID: strings.Repeat("a", 32), CreatedAt: now.Add(-48 * time.Hour), UpdatedAt: now.Add(-48 * time.Hour)},
		{ID: "req-done", Action: "install", Bundle: "outline", State: "done", CreatedAt: now, UpdatedAt: now},
		{ID: "req-untraced", Action: "upgrade", Bundle: "gitea", State: "failed", Message: "no trace kept", CreatedAt: now, UpdatedAt: now},
	}
	seedInstall(t, e, acct, strings.Repeat("d", 32), "Dev stack", g, gwKeyA, "")

	body := a.do("GET", "/admin/health", nil).Body.String()
	for _, want := range []string{"Dev stack", "the image could not be pulled", trace, "no trace kept", "2 failed"} {
		if !strings.Contains(body, want) {
			t.Errorf("the Health page lacks %q", want)
		}
	}
	for _, not := range []string{"an old failure", "outline"} {
		if strings.Contains(body, not) {
			t.Errorf("the Health page lists %q", not)
		}
	}
	if !strings.Contains(body, "The console reached every server.") {
		t.Error("a reachable gateway is listed as unreachable")
	}
}

func TestHealthUnreachableGatewayShowsNoIP(t *testing.T) {
	e, a := healthEnv(t)
	acct := e.addAccount("far@example.test", "a long test password", false)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	id := strings.Repeat("e", 32)
	seedInstall(t, e, acct, id, "Far stack", g, gwKeyA, "")
	// Reached once, then the gateway goes away.
	if body := a.do("GET", "/admin/health", nil).Body.String(); !strings.Contains(body, "The console reached every server.") {
		t.Fatal("the gateway was not reached while it ran")
	}
	reached := e.clock.Now()
	g.srv.Close()
	e.clock.Advance(10 * time.Minute)
	// A second install pinned to a documentation address that never answers.
	seedInstall(t, e, acct, strings.Repeat("f", 32), "Pinned stack", nil, gwKeyA, "198.51.100.231")
	// An error record that names an IP.
	e.srv.log.Error("the gateway at 198.51.100.231 did not answer")

	start := time.Now()
	rec := a.do("GET", "/admin/health", nil)
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("the page took %s with dead gateways", took)
	}
	body := rec.Body.String()
	for _, want := range []string{"Far stack", "Pinned stack", "far@example.test", "Last reached " + day(reached), "Not reached since the console started", "2 unreachable"} {
		if !strings.Contains(body, want) {
			t.Errorf("the Health page lacks %q", want)
		}
	}
	if strings.Contains(body, "198.51.100.231") {
		t.Fatal("the Health page shows a server IP")
	}
}

// The page asks all the gateways within one deadline, however many there
// are: those still asking or still queued when it runs out are shown as not
// answering in time.
func TestHealthPageDeadline(t *testing.T) {
	e, a := healthEnv(t)
	e.srv.healthTimeout = 10 * time.Second
	e.srv.healthDeadline = 300 * time.Millisecond
	acct := e.addAccount("slow@example.test", "a long test password", false)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	g.slow = 5 * time.Second
	n := healthGatewayParallel + 2 // more than are asked at once
	for i := range n {
		seedInstall(t, e, acct, fmt.Sprintf("%032x", i+1), fmt.Sprintf("Slow stack %d", i+1), g, gwKeyA, "")
	}
	start := time.Now()
	body := a.do("GET", "/admin/health", nil).Body.String()
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("the page took %s with slow gateways", took)
	}
	if got := strings.Count(body, problemNotInTime); got != n {
		t.Fatalf("%d gateways shown as not answering in time, want %d", got, n)
	}
	if !strings.Contains(body, fmt.Sprintf("%d unreachable", n)) {
		t.Error("the page does not count the slow gateways as unreachable")
	}
}

func TestHealthRecentErrorsAndSentryLinks(t *testing.T) {
	e, a := healthEnv(t)
	const trace = "0af7651916cd43dd8448eb211c80319c"
	e.srv.log.ErrorContext(obs.WithTrace(context.Background(), trace), "the overview could not be read")
	recs := obs.Recent()
	if len(recs) == 0 || recs[0].TraceID != trace {
		t.Fatalf("obs.Recent: %+v", recs)
	}
	body := a.do("GET", "/admin/health", nil).Body.String()
	for _, want := range []string{"the overview could not be read", trace, "console"} {
		if !strings.Contains(body, want) {
			t.Errorf("the Health page lacks %q", want)
		}
	}
	if strings.Contains(body, "sentry.example.com") || strings.Contains(body, "Open in Sentry") {
		t.Fatal("a Sentry link is shown without HATCHYARD_SENTRY_ISSUES_URL")
	}

	e.srv.sentryIssuesURL = "https://sentry.example.com/organizations/example/issues/"
	body = a.do("GET", "/admin/health", nil).Body.String()
	want := `href="https://sentry.example.com/organizations/example/issues/?query=trace_id%3a` + trace + `"`
	if !strings.Contains(strings.ToLower(body), strings.ToLower(want)) {
		t.Fatalf("the Health page lacks the Sentry link %s", want)
	}
}

func TestSentryIssuesURLMustBeHTTPS(t *testing.T) {
	for _, bad := range []string{"http://issues.example.test/issues/", "issues.example.test", "https://issues.example.test/issues/?project=1", "https://user:pw@issues.example.test/"} {
		err := CheckSentryIssuesURL(bad)
		if err == nil {
			t.Errorf("%q was accepted", bad)
			continue
		}
		if strings.Contains(err.Error(), bad) || strings.Contains(err.Error(), "pw@") {
			t.Errorf("the error quotes the rejected value: %v", err)
		}
	}
	for _, good := range []string{"", "https://sentry.example.com/organizations/example/issues/"} {
		if err := CheckSentryIssuesURL(good); err != nil {
			t.Errorf("%q: %v", good, err)
		}
	}
}

// captureLog records the sweep's alerts.
type captureLog struct {
	mu   sync.Mutex
	msgs []string
	keys []string
}

func (c *captureLog) capture(_ context.Context, msg, key string, _ ...slog.Attr) {
	c.mu.Lock()
	c.msgs = append(c.msgs, msg)
	c.keys = append(c.keys, key)
	c.mu.Unlock()
}

func (c *captureLog) n() int { c.mu.Lock(); defer c.mu.Unlock(); return len(c.msgs) }

// The sweep alerts once per continuous episode of 15 minutes: never while it
// is younger, never twice in one episode, and again only after it cleared.
func TestSweepHealthAlertsOncePerEpisode(t *testing.T) {
	e, _ := healthEnv(t)
	c := &captureLog{}
	e.srv.capture = c.capture
	acct := e.addAccount("buyer@example.test", "a long test password", false)
	id := strings.Repeat("7", 32)
	seedOrder(t, e, acct, id, "Stuck box", orderInstalling, 31*time.Minute)
	t0 := e.clock.Now()
	step := func(min int, want int) {
		t.Helper()
		e.srv.sweepHealthOnce(context.Background(), t0.Add(time.Duration(min)*time.Minute))
		if got := c.n(); got != want {
			t.Fatalf("at t=%d: %d alerts, want %d (%v)", min, got, want, c.msgs)
		}
	}
	step(0, 0)
	step(5, 0)
	step(10, 0)
	step(15, 1)
	step(20, 1)
	setOrderState(t, e, id, orderReady)
	step(25, 1)
	setOrderState(t, e, id, orderInstalling)
	step(30, 1)
	step(35, 1)
	step(40, 1)
	step(45, 2)
	step(50, 2)
}

// A gateway the sweep's deadline ran out on is unknown, never an alert; a
// dead gateway, cut by its own timeout, still alerts.
func TestSweepHealthIgnoresNotInTime(t *testing.T) {
	e, _ := healthEnv(t)
	c := &captureLog{}
	e.srv.capture = c.capture
	e.srv.healthTimeout = 10 * time.Second
	e.srv.sweepDeadline = 100 * time.Millisecond
	acct := e.addAccount("slow@example.test", "a long test password", false)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	g.slow = 5 * time.Second
	seedInstall(t, e, acct, strings.Repeat("a", 32), "Slow stack", g, gwKeyA, "")
	t0 := e.clock.Now()
	for min := 0; min <= 25; min += 5 {
		e.srv.sweepHealthOnce(context.Background(), t0.Add(time.Duration(min)*time.Minute))
	}
	if c.n() != 0 {
		t.Fatalf("a gateway cut by the sweep's deadline raised alerts: %v", c.msgs)
	}

	d, _ := healthEnv(t)
	dc := &captureLog{}
	d.srv.capture = dc.capture
	d.srv.healthTimeout = 200 * time.Millisecond
	dacct := d.addAccount("dead@example.test", "a long test password", false)
	dead := newFakeGateway(t, gwKeyA, gwInstallID)
	dead.slow = 5 * time.Second // answers after its own timeout: dead to the console
	seedInstall(t, d, dacct, strings.Repeat("b", 32), "Dead stack", dead, gwKeyA, "")
	d0 := d.clock.Now()
	for min := 0; min <= 15; min += 5 {
		d.srv.sweepHealthOnce(context.Background(), d0.Add(time.Duration(min)*time.Minute))
	}
	if dc.n() != 1 || !strings.Contains(dc.msgs[0], "has not reached a gateway") {
		t.Fatalf("a dead gateway's alerts: %v", dc.msgs)
	}
}

// An alert reaches Sentry as one message naming the order, with no IP.
func TestSweepHealthSendsToSentry(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	tr := &healthTransport{got: make(chan *sentry.Event, 10)}
	logger, shutdown := obs.Setup(obs.Options{Component: "console", Version: "test", DSN: "https://public@sentry.example.com/1",
		Format: "json", Out: &bytes.Buffer{}, Transport: tr})
	t.Cleanup(shutdown)
	e := newInstallEnv(t)
	e.srv.log = logger
	e.srv.healthTimeout = 500 * time.Millisecond
	acct := e.addAccount("buyer@example.test", "a long test password", false)
	id := strings.Repeat("8", 32)
	seedOrder(t, e, acct, id, "Stuck box", orderBooting, time.Hour)
	pinned := strings.Repeat("9", 32)
	seedInstall(t, e, acct, pinned, "Pinned stack", nil, gwKeyA, "198.51.100.231")
	t0 := e.clock.Now()
	e.srv.sweepHealthOnce(context.Background(), t0)
	e.srv.sweepHealthOnce(context.Background(), t0.Add(15*time.Minute))
	var evs []*sentry.Event
	for range 2 {
		select {
		case ev := <-tr.got:
			evs = append(evs, ev)
		case <-time.After(3 * time.Second):
			t.Fatalf("got %d Sentry events, want 2", len(evs))
		}
	}
	var sawOrder, sawGateway bool
	for _, ev := range evs {
		if ev.Level != sentry.LevelWarning {
			t.Errorf("level %s, want warning", ev.Level)
		}
		if ev.Tags["order_id"] == id {
			sawOrder = true
			if len(ev.Fingerprint) != 2 || ev.Fingerprint[1] != id {
				t.Errorf("stuck order fingerprint = %v, want the message and the order ID", ev.Fingerprint)
			}
		}
		if ev.Tags["install_id"] == pinned {
			sawGateway = true
			if len(ev.Fingerprint) != 2 || ev.Fingerprint[1] != pinned {
				t.Errorf("gateway fingerprint = %v, want the message and the install ID", ev.Fingerprint)
			}
		}
		if strings.Contains(ev.Message, "198.51.100.231") || strings.Contains(ev.Message, "buyer@") {
			t.Errorf("the alert names an IP or email: %q", ev.Message)
		}
	}
	if !sawOrder || !sawGateway {
		t.Fatalf("alerts: %+v", evs)
	}
}

type healthTransport struct{ got chan *sentry.Event }

func (h *healthTransport) Configure(sentry.ClientOptions)        {}
func (h *healthTransport) Flush(time.Duration) bool              { return true }
func (h *healthTransport) FlushWithContext(context.Context) bool { return true }
func (h *healthTransport) Close()                                {}
func (h *healthTransport) SendEvent(e *sentry.Event)             { h.got <- e }
