package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

const fleetKeyC = "hy_op_generated_test_key_ccccccccccccccccccccccccccccccc"

func testMetrics(cpu, mem float64) *gateway.CheckinMetrics {
	data := 40.0
	return &gateway.CheckinMetrics{CPUPct: cpu, MemPct: mem, Load1: 0.5, RootDiskPct: 30, DataDiskPct: &data, RxBytes: 3000, TxBytes: 6000, IntervalS: 300}
}

func metricCount(t *testing.T, e *testEnv, res int) int {
	t.Helper()
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM server_metrics WHERE res = ?`, res).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A check-in's reading is kept raw and added into its hour; a check-in
// without one (an older agent) is taken as before; a reading out of range
// is left out but the check-in counts. Raw rows go after 48 hours, hourly
// rows after 30 days.
func TestCheckinMetricsKeptAndPruned(t *testing.T) {
	e, _, in := checkinSetup(t)
	c := e.checkinOf(in)
	c.Metrics = testMetrics(12.5, 50)
	if rec := e.sendCheckin(c, gwKeyA); rec.Code != http.StatusNoContent {
		t.Fatalf("check-in: %d %s", rec.Code, rec.Body.String())
	}
	m, ok, err := e.store.latestMetric(in.InstallID)
	if err != nil || !ok || m.cpu() != 12.5 || m.mem() != 50 || m.data() != 40 {
		t.Fatalf("latest %+v %v %v", m, ok, err)
	}
	e.clock.Advance(5 * time.Minute)
	c = e.checkinOf(in)
	if rec := e.sendCheckin(c, gwKeyA); rec.Code != http.StatusNoContent {
		t.Fatalf("an old agent's check-in: %d", rec.Code)
	}
	e.clock.Advance(5 * time.Minute)
	c = e.checkinOf(in)
	c.Metrics = testMetrics(150, 50)
	if rec := e.sendCheckin(c, gwKeyA); rec.Code != http.StatusNoContent {
		t.Fatalf("a bad reading: %d", rec.Code)
	}
	if at, _, _ := e.store.installCheckin(in.ID); !at.Equal(e.clock.Now()) {
		t.Fatal("the check-in with a bad reading was not recorded")
	}
	e.clock.Advance(5 * time.Minute)
	c = e.checkinOf(in)
	c.Metrics = testMetrics(-1, 70)
	c.Metrics.DataDiskPct = nil
	if rec := e.sendCheckin(c, gwKeyA); rec.Code != http.StatusNoContent {
		t.Fatalf("a first reading: %d", rec.Code)
	}
	if n := metricCount(t, e, metricsRaw); n != 2 {
		t.Fatalf("%d raw readings, want 2", n)
	}
	hours, err := e.store.metricSeries(in.InstallID, metricsHour, e.clock.Now().Add(-2*time.Hour))
	if err != nil || len(hours) != 1 {
		t.Fatalf("hours %v %v", hours, err)
	}
	h := hours[0]
	if h.N != 2 || h.CPUN != 1 || h.DataN != 1 || h.mem() != 60 || h.cpu() != 12.5 || h.Secs != 600 {
		t.Fatalf("hour %+v", h)
	}
	e.clock.Advance(49 * time.Hour)
	if err := e.srv.PruneSessions(); err != nil {
		t.Fatal(err)
	}
	if metricCount(t, e, metricsRaw) != 0 || metricCount(t, e, metricsHour) != 1 {
		t.Fatal("raw readings past 48 hours were kept, or the hour went too")
	}
	e.clock.Advance(30 * 24 * time.Hour)
	if err := e.srv.PruneSessions(); err != nil {
		t.Fatal(err)
	}
	if metricCount(t, e, metricsHour) != 0 {
		t.Fatal("an hour past 30 days was kept")
	}
}

// The Servers list puts a server that stopped checking in first, then
// fuller servers before emptier ones, and names each server's workspaces.
func TestFleetListWorstFirst(t *testing.T) {
	e, _, quiet := checkinSetup(t)
	b := e.browser("192.0.2.180")
	b.mustSignIn("owner@example.test", "a long test password")
	busyGW := newFakeGateway(t, gwKeyB, strings.Repeat("b", 32))
	busyID := b.mustAddInstall("Busy box", busyGW.URL(), gwKeyB)
	idleGW := newFakeGateway(t, fleetKeyC, strings.Repeat("c", 32))
	idleID := b.mustAddInstall("Idle box", idleGW.URL(), fleetKeyC)
	busy, _ := e.store.Install(quiet.TeamID, busyID)
	idle, _ := e.store.Install(quiet.TeamID, idleID)
	// Quiet checks in, then goes quiet for 20 minutes.
	if rec := e.sendCheckin(e.checkinOf(quiet), gwKeyA); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Code)
	}
	e.clock.Advance(20 * time.Minute)
	for _, x := range []struct {
		in  Install
		key string
		cpu float64
	}{{idle, fleetKeyC, 5}, {busy, gwKeyB, 95}} {
		c := e.checkinOf(x.in)
		c.Metrics = testMetrics(x.cpu, 20)
		if rec := e.sendCheckin(c, x.key); rec.Code != http.StatusNoContent {
			t.Fatalf("check-in: %d %s", rec.Code, rec.Body.String())
		}
	}
	page := b.do("GET", "/admin/servers", nil).Body.String()
	page = page[strings.Index(page, `id="h-fleet"`):]
	q, bz, i := strings.Index(page, "Owner box"), strings.Index(page, "Busy box"), strings.Index(page, "Idle box")
	if q < 0 || bz < 0 || i < 0 || !(q < bz && bz < i) {
		t.Fatalf("order quiet %d, busy %d, idle %d: %s", q, bz, i, page[min(q, bz, i):])
	}
	if !strings.Contains(page, "Not reachable since 20 minutes ago") || !strings.Contains(page, "95%") {
		t.Fatal("the list does not say the quiet server is not reachable, or the busy one's CPU")
	}
	if !strings.Contains(page, "self-hosted") {
		t.Fatal("a server added by hand is not marked self-hosted")
	}
}

// A server's page draws a sentence for each chart with no readings, and
// SVG charts once there are some.
func TestFleetServerPageCharts(t *testing.T) {
	e, _, in := checkinSetup(t)
	b := e.browser("192.0.2.180")
	b.mustSignIn("owner@example.test", "a long test password")
	rec := b.do("GET", "/admin/servers/"+in.ID, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "No readings in the last 24 hours.") || strings.Contains(rec.Body.String(), "series-line") {
		t.Fatalf("empty page: %d", rec.Code)
	}
	for range 3 {
		c := e.checkinOf(in)
		c.Metrics = testMetrics(30, 40)
		if rec := e.sendCheckin(c, gwKeyA); rec.Code != http.StatusNoContent {
			t.Fatal(rec.Code)
		}
		e.clock.Advance(20 * time.Minute)
	}
	body := b.do("GET", "/admin/servers/"+in.ID, nil).Body.String()
	if !strings.Contains(body, "series-line") || !strings.Contains(body, "Workspaces on this server") || !strings.Contains(body, "Owner box") {
		t.Fatal("the server's page has no charts or no workspaces")
	}
	if rec := b.do("GET", "/admin/servers/"+strings.Repeat("f", 32), nil); rec.Code != http.StatusNotFound {
		t.Fatalf("an unknown server: %d", rec.Code)
	}
}

// Everyone but a site admin gets "Page not found" on every new route,
// signed in or not.
func TestOpsRoutesNotFoundForOthers(t *testing.T) {
	e, _, in := checkinSetup(t)
	cust, custID := e.signedInBrowser("cust@example.test", "192.0.2.181")
	anon := e.browser("192.0.2.182")
	for _, b := range []*browser{cust, anon} {
		if rec := b.do("GET", "/admin/servers/"+in.ID, nil); rec.Code != http.StatusNotFound {
			t.Errorf("GET a server's page: %d", rec.Code)
		}
	}
	tok := cust.csrf("/account")
	if rec := cust.do("POST", "/admin/accounts/"+itoa(custID)+"/view-as", url.Values{"csrf": {tok}}); rec.Code != http.StatusNotFound {
		t.Errorf("POST view-as: %d", rec.Code)
	}
	if auditCount(t, e, "view_as_started") != 0 {
		t.Fatal("a view was started")
	}
}
