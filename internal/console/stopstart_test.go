package console

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// settingsOf is the workspace settings page of install row as b sees it.
func settingsOf(t *testing.T, b *browser, row string) string {
	t.Helper()
	rec := b.do("GET", "/installs/"+row+"/edit", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("settings: %d %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// stopServer posts the stop confirm form as b and returns the answer.
func stopServer(t *testing.T, b *browser, row string) *httptest.ResponseRecorder {
	t.Helper()
	return b.do("POST", "/installs/"+row+"/stop", url.Values{"csrf": {b.csrf("/installs/" + row + "/edit")}})
}

// parks is every park request the fake gateway took.
func (e *orderEnv) parks() []gateway.InstallInput {
	e.gw.mu.Lock()
	defer e.gw.mu.Unlock()
	var out []gateway.InstallInput
	for _, q := range e.gw.queued {
		if q.Kind == "park" {
			out = append(out, q)
		}
	}
	return out
}

// sendParkReport posts rep to the park report address, signed with key,
// as the installer agent would.
func (e *orderEnv) sendParkReport(rep gateway.ParkReport, key string) *httptest.ResponseRecorder {
	e.t.Helper()
	body, err := json.Marshal(rep)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.sendParkBody(body, gateway.SignParkReport(key, body))
}

func (e *orderEnv) sendParkBody(body []byte, sig string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", testPublicURL+parkReportPath, bytes.NewReader(body))
	req.RemoteAddr = "198.51.100.7:50000"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(gateway.ParkSignatureHeader, sig)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

// stoppingServer is readyKeyedServer, then a stop asked for through the
// settings page. It returns the browser, the account and the order, now
// stopping.
func (e *orderEnv) stoppingServer() (*browser, int64, Order) {
	t := e.t
	t.Helper()
	b, acct, o := e.readyKeyedServer()
	if rec := stopServer(t, b, o.InstallRow); rec.Code != http.StatusSeeOther {
		t.Fatalf("stop: %d %s", rec.Code, rec.Body.String())
	}
	o = e.order(acct, o.ID)
	if o.State != orderStopping || o.ParkRequestID == "" {
		t.Fatalf("after the stop: %+v", o)
	}
	return b, acct, o
}

// parkedReport is the report of a park that finished, for order o.
func parkedReport(o Order) gateway.ParkReport {
	return gateway.ParkReport{InstallID: gwInstallID, InstallRequest: o.ParkRequestID, State: gateway.ParkStateParked, SafeToDelete: true,
		Message: "This server is parked.", At: time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)}
}

// The Stop button is there only for a ready server with a data disk, a
// recovery key and a gateway at v0.3.22 or later; otherwise one plain line
// says why, and a stop posted anyway is refused with nothing queued.
func TestStopOnlyForKeyedDiskServer(t *testing.T) {
	e := newOrderEnv(t)
	b, acct, o := e.readyKeyedServer()
	row := o.InstallRow
	page := settingsOf(t, b, row)
	if !strings.Contains(page, `href="/installs/`+row+`/stop"`) || !strings.Contains(page, "Running") {
		t.Fatalf("no Stop button on a server that can stop: %s", page)
	}
	if rec := b.do("GET", "/installs/"+row+"/stop", nil); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), "offline while it is stopped") || !strings.Contains(rec.Body.String(), "same address") {
		t.Fatalf("stop confirm: %d %s", rec.Code, rec.Body.String())
	}

	cases := []struct {
		name  string
		set   func()
		undo  func()
		line  string
		state string
	}{
		{"old release", func() { e.setGatewayVersion("v0.3.21") }, func() { e.setGatewayVersion(keyedVersion) }, lineNoStopVersion, orderReady},
		{"no recovery key", func() { e.store.db.Exec(`UPDATE orders SET recovery_key = NULL WHERE id = ?`, o.ID) }, func() {}, lineNoStopVersion, orderReady},
	}
	for _, c := range cases {
		c.set()
		page := settingsOf(t, b, row)
		if strings.Contains(page, `href="/installs/`+row+`/stop"`) || !strings.Contains(page, htmlText(c.line)) {
			t.Errorf("%s: the button is shown or the line is missing", c.name)
		}
		if rec := stopServer(t, b, row); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), htmlText(c.line)) {
			t.Errorf("%s: stop posted anyway: %d", c.name, rec.Code)
		}
		if n := len(e.parks()); n != 0 || e.order(acct, o.ID).State != c.state {
			t.Errorf("%s: %d parks queued", c.name, n)
		}
		c.undo()
	}
	// A server with no data disk.
	e.store.db.Exec(`UPDATE orders SET volume_id = '' WHERE id = ?`, o.ID)
	if page := settingsOf(t, b, row); strings.Contains(page, `href="/installs/`+row+`/stop"`) || !strings.Contains(page, htmlText(lineNoStopDisk)) {
		t.Error("no data disk: the button is shown or the line is missing")
	}
	if rec := stopServer(t, b, row); rec.Code != http.StatusConflict || len(e.parks()) != 0 {
		t.Errorf("no data disk: stop posted anyway: %d", rec.Code)
	}
}

// htmlText is s as html/template writes it in a page.
func htmlText(s string) string { return strings.ReplaceAll(s, "'", "&#39;") }

// A team member who is not an admin sees the server's state but no
// button, and cannot post a stop.
func TestStopNeedsTeamAdmin(t *testing.T) {
	e := newOrderEnv(t)
	b, _, o := e.readyKeyedServer()
	dev, _ := joinTeam(t, b, "dev@example.test", "developer", "", "192.0.2.91")
	page := settingsOf(t, dev, o.InstallRow)
	if strings.Contains(page, "/stop\"") || !strings.Contains(page, "Running") {
		t.Fatal("a developer sees the Stop button, or no state")
	}
	if rec := dev.do("POST", "/installs/"+o.InstallRow+"/stop", url.Values{"csrf": {dev.csrf("/installs/" + o.InstallRow + "/edit")}}); rec.Code != http.StatusForbidden {
		t.Fatalf("a developer's stop: %d", rec.Code)
	}
	if len(e.parks()) != 0 {
		t.Fatal("a developer queued a park")
	}
}

// A stop queues one park with the console's report address, from
// console:park, and the order is stopping; the customer reads Stopping.
func TestStopQueuesPark(t *testing.T) {
	e := newOrderEnv(t)
	b, acct, o := e.stoppingServer()
	parks := e.parks()
	if len(parks) != 1 || parks[0].ReportURL != testPublicURL+"/api/orders/park-report" || parks[0].RequestedBy != "console:park" || parks[0].Action != "run" {
		t.Fatalf("parks: %+v", parks)
	}
	got := e.order(acct, o.ID)
	if got.ParkRequestedAt == nil || got.StoppedVersion != keyedVersion {
		t.Fatalf("order: %+v", got)
	}
	page := settingsOf(t, b, o.InstallRow)
	if !strings.Contains(page, "Stopping") || strings.Contains(page, "/stop\"") {
		t.Fatalf("settings while stopping: %s", page)
	}
	if e.auditCount("order_stop_requested", "order "+o.ID+" request "+o.ParkRequestID) != 1 {
		t.Error("the stop was not audited")
	}
	// A second post changes nothing.
	if rec := b.do("POST", "/installs/"+o.InstallRow+"/stop", url.Values{"csrf": {b.csrf("/installs/" + o.InstallRow + "/edit")}}); rec.Code != http.StatusSeeOther || len(e.parks()) != 1 {
		t.Fatalf("second stop: %d, %d parks", rec.Code, len(e.parks()))
	}
}

// The gateway's refusals are plain lines, the server stays Running, and
// any other failure opens a problem for the operators.
func TestStopGatewayRefusals(t *testing.T) {
	cases := []struct {
		name            string
		status          int
		reason, msg     string
		line            string
		problemExpected bool
	}{
		{"no data disk", http.StatusConflict, gateway.ReasonNoDataDisk, "This server keeps its apps' data on the root disk", lineStopNoDisk, false},
		{"parking", http.StatusConflict, gateway.ReasonParking, "This server is being parked", lineStopAlready, false},
		{"gateway error", http.StatusInternalServerError, "", "boom", lineStopRunning, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newOrderEnv(t)
			b, acct, o := e.readyKeyedServer()
			e.gw.mu.Lock()
			e.gw.refuse, e.gw.refuseReason, e.gw.refuseMsg = c.status, c.reason, c.msg
			e.gw.mu.Unlock()
			rec := stopServer(t, b, o.InstallRow)
			body := rec.Body.String()
			if rec.Code < 400 || !strings.Contains(body, htmlText(c.line)) {
				t.Fatalf("answer: %d %s", rec.Code, body)
			}
			for _, word := range []string{"park", "root disk", "boom"} {
				if strings.Contains(strings.ToLower(body), word) {
					t.Errorf("the customer reads %q", word)
				}
			}
			if got := e.order(acct, o.ID); got.State != orderReady || got.ParkRequestID != "" {
				t.Fatalf("order: %+v", got)
			}
			if e.problemOpen(stopFailedKey(o.ID)) != c.problemExpected {
				t.Errorf("problem open: %v", !c.problemExpected)
			}
		})
	}
}

// A report with a bad signature, another request or another install
// changes nothing.
func TestParkReportRefused(t *testing.T) {
	e := newOrderEnv(t)
	_, acct, o := e.stoppingServer()
	good := parkedReport(o)
	other := good
	other.InstallRequest = "reqzzzzz9"
	wrongInstall := good
	wrongInstall.InstallID = strings.Repeat("f", 32)
	body, _ := json.Marshal(good)
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"wrong key":     e.sendParkReport(good, gwKeyA+"x"),
		"no signature":  e.sendParkBody(body, ""),
		"other request": e.sendParkReport(other, gwKeyA),
		"other install": e.sendParkReport(wrongInstall, gwKeyA),
		"not json":      e.sendParkBody([]byte("nope"), gateway.SignParkReport(gwKeyA, []byte("nope"))),
		"tampered body": e.sendParkBody(bytes.Replace(body, []byte(`"parked"`), []byte(`"failed"`), 1), gateway.SignParkReport(gwKeyA, body)),
		"too large":     e.sendParkBody(bytes.Repeat([]byte(" "), maxParkReport+1), "sha256=00"),
		"empty request": e.sendParkReport(gateway.ParkReport{InstallID: gwInstallID, State: gateway.ParkStateParked, SafeToDelete: true}, gwKeyA),
	} {
		if rec.Code < 400 || rec.Code >= 500 {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	if got := e.order(acct, o.ID); got.State != orderStopping || got.ParkReportedAt != nil || e.do.dropletCount() != 1 || len(e.storedRecords(o.ID)) != 2 {
		t.Fatalf("a refused report changed something: %+v, %d droplets", got, e.do.dropletCount())
	}
}

// A checked parked report deletes the server (records, then the droplet by
// tag), keeps its disk without the "kept without a server" problem, keeps
// the address and the install, and marks the order stopped. The same
// report again deletes nothing more.
func TestParkReportParkedStopsServer(t *testing.T) {
	e := newOrderEnv(t)
	b, acct, o := e.stoppingServer()
	slug := o.Slug
	if rec := e.sendParkReport(parkedReport(o), gwKeyA); rec.Code != http.StatusNoContent {
		t.Fatalf("report: %d %s", rec.Code, rec.Body.String())
	}
	got := e.order(acct, o.ID)
	if got.State != orderStopped || got.StoppedAt == nil || got.Slug != slug || got.InstallRow != o.InstallRow || got.VolumeState != volumeKept {
		t.Fatalf("order: %+v", got)
	}
	e.do.mu.Lock()
	deleted := append([]string(nil), e.do.deletedTags...)
	e.do.mu.Unlock()
	if len(deleted) != 1 || deleted[0] != orderTag(o.ID) || e.do.dropletCount() != 0 {
		t.Fatalf("deleted tags %v, %d droplets", deleted, e.do.dropletCount())
	}
	if len(e.storedRecords(o.ID)) != 0 {
		t.Fatal("the DNS records are still stored")
	}
	if v, ok := e.volumeOf(o.ID); !ok || len(v.DropletIDs) != 0 {
		t.Fatal("the data disk is gone or still attached")
	}
	if e.slugReleased(slug) {
		t.Fatal("the stopped server's address was released")
	}
	if e.auditCount("order_stopped", "order "+o.ID+" volume "+o.VolumeID) != 1 {
		t.Error("the stop was not audited")
	}
	e.srv.SweepOrders(context.Background())
	if e.problemOpen(diskKeptKey(o.ID)) {
		t.Fatal("a stopped server's disk is reported kept without a server")
	}
	if _, err := e.store.Install(o.TeamID, o.InstallRow); err != nil {
		t.Fatalf("the workspace is gone: %v", err)
	}
	page := settingsOf(t, b, o.InstallRow)
	if !strings.Contains(page, "Stopped") || !strings.Contains(page, `href="/installs/`+o.InstallRow+`/start"`) {
		t.Fatalf("settings when stopped: %s", page)
	}

	// A stopped server is not down: the network watch and the health
	// sweep leave it out.
	e.srv.netLiveTick(context.Background())
	if _, checked := e.srv.netStatuses()[o.InstallRow]; checked {
		t.Error("the network watch checks a stopped server")
	}
	for _, g := range e.srv.healthReport(context.Background(), e.clock.Now(), 5*time.Second).Unreachable {
		if g.id == o.InstallRow {
			t.Error("Health lists a stopped server as unreachable")
		}
	}

	// The same report again: answered, nothing deleted twice.
	if rec := e.sendParkReport(parkedReport(o), gwKeyA); rec.Code != http.StatusNoContent {
		t.Fatalf("second report: %d", rec.Code)
	}
	e.do.mu.Lock()
	n := len(e.do.deletedTags)
	e.do.mu.Unlock()
	if n != 1 {
		t.Fatalf("a second report deleted again: %d deletes", n)
	}
	// Sweeps over days keep it so.
	for range 3 {
		e.clock.Advance(defaultFailedRetention + time.Hour)
		e.srv.SweepOrders(context.Background())
	}
	if got := e.order(acct, o.ID); got.State != orderStopped || e.problemOpen(diskKeptKey(o.ID)) {
		t.Fatalf("after sweeps: %s", got.State)
	}
	if _, ok := e.volumeOf(o.ID); !ok {
		t.Fatal("a sweep deleted the disk")
	}
}

// A parked report whose droplet delete fails is answered 503, so the agent
// sends it again, and the order stays stopping until a later one works.
func TestParkReportDeleteFailsIsRetried(t *testing.T) {
	e := newOrderEnv(t)
	_, acct, o := e.stoppingServer()
	e.do.mu.Lock()
	e.do.deleteErr = &doError{op: "delete droplets", status: 500}
	e.do.mu.Unlock()
	if rec := e.sendParkReport(parkedReport(o), gwKeyA); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("report: %d", rec.Code)
	}
	if got := e.order(acct, o.ID); got.State != orderStopping || got.ParkReportedAt != nil {
		t.Fatalf("order: %+v", got)
	}
	e.do.mu.Lock()
	e.do.deleteErr = nil
	e.do.mu.Unlock()
	if rec := e.sendParkReport(parkedReport(o), gwKeyA); rec.Code != http.StatusNoContent || e.order(acct, o.ID).State != orderStopped {
		t.Fatalf("retry: %d", rec.Code)
	}
}

// A failed park that started the server again puts it back to Running and
// tells the operators, with the park's own words escaped and cut short.
func TestParkReportFailedRunning(t *testing.T) {
	e := newOrderEnv(t)
	b, acct, o := e.stoppingServer()
	rep := parkedReport(o)
	rep.State, rep.SafeToDelete, rep.ServerStopped = gateway.ParkStateFailed, false, false
	rep.Message = "<b>The apps did not stop</b>" + strings.Repeat(" more", 100)
	if rec := e.sendParkReport(rep, gwKeyA); rec.Code != http.StatusNoContent {
		t.Fatalf("report: %d", rec.Code)
	}
	if got := e.order(acct, o.ID); got.State != orderReady {
		t.Fatalf("order: %s", got.State)
	}
	if e.do.dropletCount() != 1 || len(e.storedRecords(o.ID)) != 2 {
		t.Fatal("a failed park deleted something")
	}
	var detail string
	if err := e.store.db.QueryRow(`SELECT detail FROM console_problems WHERE key = ? AND cleared_at IS NULL`, stopFailedKey(o.ID)).Scan(&detail); err != nil {
		t.Fatalf("no problem: %v", err)
	}
	if !strings.Contains(detail, "The apps did not stop") || len(detail) > 600 {
		t.Errorf("problem detail: %s", detail)
	}
	if page := settingsOf(t, b, o.InstallRow); !strings.Contains(page, "Running") || strings.Contains(page, "did not stop") {
		t.Error("the customer does not read Running, or reads the park's words")
	}
	// The health page shows it escaped.
	admin := b
	if rec := admin.do("GET", "/admin/health", nil); strings.Contains(rec.Body.String(), "<b>The apps") {
		t.Error("the park's message is not escaped on Health")
	}
}

// A failed park that left the server stopped keeps the order stopping,
// deletes nothing and opens the problem that asks for hatchyard up.
func TestParkReportFailedStopped(t *testing.T) {
	e := newOrderEnv(t)
	b, acct, o := e.stoppingServer()
	rep := parkedReport(o)
	rep.State, rep.SafeToDelete, rep.ServerStopped = gateway.ParkStateFailed, false, true
	if rec := e.sendParkReport(rep, gwKeyA); rec.Code != http.StatusNoContent {
		t.Fatalf("report: %d", rec.Code)
	}
	if got := e.order(acct, o.ID); got.State != orderStopping || got.ParkReportedAt == nil {
		t.Fatalf("order: %+v", got)
	}
	if e.do.dropletCount() != 1 {
		t.Fatal("the server was deleted")
	}
	var detail string
	if err := e.store.db.QueryRow(`SELECT detail FROM console_problems WHERE key = ? AND cleared_at IS NULL`, stopFailedKey(o.ID)).Scan(&detail); err != nil ||
		!strings.Contains(detail, "sudo hatchyard up --data-disk auto") {
		t.Fatalf("problem: %q %v", detail, err)
	}
	if page := settingsOf(t, b, o.InstallRow); !strings.Contains(page, "Stopping") {
		t.Error("the customer does not read Stopping")
	}
	// A parked report that is not safe to delete is never acted on either.
	e2 := newOrderEnv(t)
	_, acct2, o2 := e2.stoppingServer()
	unsafe := parkedReport(o2)
	unsafe.SafeToDelete = false
	if rec := e2.sendParkReport(unsafe, gwKeyA); rec.Code != http.StatusNoContent || e2.do.dropletCount() != 1 || e2.order(acct2, o2.ID).State != orderStopping {
		t.Fatalf("a parked report not safe to delete: %d", rec.Code)
	}
}

// No report 60 minutes after the park was queued: a problem for the
// operators, nothing deleted, the order still stopping. A report that
// comes later clears it.
func TestParkNoReportSweep(t *testing.T) {
	e := newOrderEnv(t)
	_, acct, o := e.stoppingServer()
	e.clock.Advance(59 * time.Minute)
	e.srv.SweepOrders(context.Background())
	if e.problemOpen(stopUnconfirmedKey(o.ID)) {
		t.Fatal("a problem before 60 minutes")
	}
	e.clock.Advance(2 * time.Minute)
	e.srv.SweepOrders(context.Background())
	if !e.problemOpen(stopUnconfirmedKey(o.ID)) {
		t.Fatal("no problem after 60 minutes")
	}
	var label string
	e.store.db.QueryRow(`SELECT kind FROM console_problems WHERE key = ?`, stopUnconfirmedKey(o.ID)).Scan(&label)
	if !strings.HasPrefix(problemLabel(label), "Park not confirmed") {
		t.Errorf("label %q", problemLabel(label))
	}
	if got := e.order(acct, o.ID); got.State != orderStopping || e.do.dropletCount() != 1 || len(e.storedRecords(o.ID)) != 2 {
		t.Fatal("the sweep changed or deleted something")
	}
	if rec := e.sendParkReport(parkedReport(o), gwKeyA); rec.Code != http.StatusNoContent || e.problemOpen(stopUnconfirmedKey(o.ID)) {
		t.Fatalf("a late report: %d, problem still open", rec.Code)
	}
}
