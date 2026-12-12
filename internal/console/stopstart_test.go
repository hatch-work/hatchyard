package console

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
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
		{"no recovery key", func() { e.store.db.Exec(`UPDATE orders SET recovery_key = NULL WHERE id = ?`, o.ID) }, func() {}, lineNoStopKey, orderReady},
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

// A safe report whose server can't be removed yet is recorded at once:
// the sweep keeps trying the removal, the operators read what really
// happened (not that no report came), and once DigitalOcean answers the
// order is stopped.
func TestParkReportDeleteFailsIsRetried(t *testing.T) {
	e := newOrderEnv(t)
	_, acct, o := e.stoppingServer()
	e.parkedServerAnswers(false, false)
	e.do.mu.Lock()
	e.do.deleteErr = &doError{op: "delete droplets", status: 500}
	e.do.mu.Unlock()
	if rec := e.sendParkReport(parkedReport(o), gwKeyA); rec.Code != http.StatusNoContent {
		t.Fatalf("report: %d", rec.Code)
	}
	got := e.order(acct, o.ID)
	if got.State != orderStopping || got.ParkReportedAt == nil || !got.ParkDeletePending {
		t.Fatalf("order: %+v", got)
	}
	var detail string
	if err := e.store.db.QueryRow(`SELECT detail FROM console_problems WHERE key = ? AND cleared_at IS NULL`, stopFailedKey(o.ID)).Scan(&detail); err != nil ||
		!strings.Contains(detail, "parked safely") {
		t.Fatalf("problem: %q %v", detail, err)
	}
	// The report came, so no "no report came" problem, however long the
	// removal takes; the sweep tries again and still fails.
	e.clock.Advance(parkNoReportAfter + time.Minute)
	e.srv.SweepOrders(context.Background())
	if e.problemOpen(stopUnconfirmedKey(o.ID)) || e.order(acct, o.ID).State != orderStopping {
		t.Fatal("a no-report problem, or the order moved, while the removal fails")
	}
	// A second report changes nothing.
	if rec := e.sendParkReport(parkedReport(o), gwKeyA); rec.Code != http.StatusNoContent || e.order(acct, o.ID).State != orderStopping {
		t.Fatalf("second report: %d", rec.Code)
	}
	e.do.mu.Lock()
	e.do.deleteErr = nil
	e.do.mu.Unlock()
	e.srv.SweepOrders(context.Background())
	got = e.order(acct, o.ID)
	if got.State != orderStopped || got.ParkDeletePending || got.VolumeState != volumeKept || e.do.dropletCount() != 0 {
		t.Fatalf("after the sweep: %+v", got)
	}
	if e.problemOpen(stopFailedKey(o.ID)) {
		t.Fatal("the problem is still open")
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

// stoppedServer is stoppingServer, then the park's report that it is
// parked, so the order is stopped with its disk kept.
func (e *orderEnv) stoppedServer() (*browser, int64, Order) {
	t := e.t
	t.Helper()
	b, acct, o := e.stoppingServer()
	if rec := e.sendParkReport(parkedReport(o), gwKeyA); rec.Code != http.StatusNoContent {
		t.Fatalf("report: %d %s", rec.Code, rec.Body.String())
	}
	o = e.order(acct, o.ID)
	if o.State != orderStopped {
		t.Fatalf("not stopped: %+v", o)
	}
	return b, acct, o
}

// startServer posts the start confirm form as b and returns the answer.
func startServer(t *testing.T, b *browser, row string) *httptest.ResponseRecorder {
	t.Helper()
	return b.do("POST", "/installs/"+row+"/start", url.Values{"csrf": {b.csrf("/installs/" + row + "/edit")}})
}

func (e *orderEnv) teamInstalls(team int64) int {
	e.t.Helper()
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM installs WHERE team_id = ?`, team).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// Start makes a new droplet in the same region with the kept disk, whose
// first-boot script fetches this order's recovery key and runs hatchyard
// up with the same domain. The naming step makes the records again, and
// the registration brings the kept install row up to date: no second
// install.
func TestStartBringsServerBack(t *testing.T) {
	e := newOrderEnv(t)
	b, acct, o := e.stoppedServer()
	row := o.InstallRow
	installs := e.teamInstalls(o.TeamID)
	// The old server's address, as the install row still holds it.
	if _, err := e.store.db.Exec(`UPDATE installs SET pin_ip = '203.0.113.99' WHERE id = ?`, row); err != nil {
		t.Fatal(err)
	}
	rec := b.do("GET", "/installs/"+row+"/start", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "few minutes") || !strings.Contains(rec.Body.String(), "same address") {
		t.Fatalf("start confirm: %d %s", rec.Code, rec.Body.String())
	}
	if rec := startServer(t, b, row); rec.Code != http.StatusSeeOther {
		t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
	}
	if e.do.createdCount() != 2 {
		t.Fatalf("%d droplets created", e.do.createdCount())
	}
	req := e.lastCreated()
	if req.Region != o.Region || len(req.Volumes) != 1 || req.Volumes[0] != o.VolumeID || len(req.Tags) != 1 || req.Tags[0] != orderTag(o.ID) {
		t.Fatalf("droplet request: %+v", req)
	}
	for _, want := range []string{"--recovery-key-file -", "--data-disk auto", `DOMAIN="` + o.Slug + `.example.com"`, "HATCHYARD_VERSION='" + keyedVersion + "'"} {
		if !strings.Contains(req.UserData, want) {
			t.Errorf("user data lacks %s", want)
		}
	}
	got := e.order(acct, o.ID)
	if got.State != orderBooting || !got.Restarting || got.DropletID == 0 || got.VolumeState != volumeWithServer || got.Slug != o.Slug {
		t.Fatalf("order after start: %+v", got)
	}
	if page := settingsOf(t, b, row); !strings.Contains(page, "Setting up") || strings.Contains(page, "/start\"") {
		t.Fatal("the customer does not read Setting up while it starts")
	}

	tok := e.do.tokenOf(t, 1)
	key, _ := e.storedKey(o.ID)
	krec := e.recoveryKey(tok)
	if krec.Code != http.StatusOK || !strings.Contains(krec.Body.String(), key) {
		t.Fatalf("recovery key: %d", krec.Code)
	}
	if rec := e.recoveryKey(e.do.tokenOf(t, 0)); rec.Code == http.StatusOK {
		t.Fatal("the old server's token still fetches the key")
	}
	if rec := e.progress(tok, "naming", false); rec.Code != http.StatusOK || len(e.storedRecords(o.ID)) != 2 {
		t.Fatalf("naming: %d, %d records", rec.Code, len(e.storedRecords(o.ID)))
	}
	if rec := e.register(tok, e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	got = e.order(acct, o.ID)
	if got.State != orderReady || got.Restarting || got.InstallRow != row || got.TokenHash != "" {
		t.Fatalf("order after restore: %+v", got)
	}
	if n := e.teamInstalls(o.TeamID); n != installs {
		t.Fatalf("%d installs, want %d", n, installs)
	}
	in, err := e.store.Install(o.TeamID, row)
	if err != nil || in.PinIP != "127.0.0.1" {
		t.Fatalf("install after restore: %+v %v", in, err)
	}
	if page := settingsOf(t, b, row); !strings.Contains(page, "Running") || !strings.Contains(page, "/stop\"") {
		t.Fatal("the restored server is not Running with its Stop button")
	}
	if e.auditCount("order_restarted", "order "+o.ID+" install "+row) != 1 {
		t.Error("the restore was not audited")
	}
	// The token is burned: registering again is refused.
	if rec := e.register(tok, e.gw.URL(), gwKeyA); rec.Code == http.StatusOK {
		t.Fatal("a second registration went through")
	}
}

// A restored server that answers as another workspace is not connected.
func TestStartRestoreOtherWorkspaceRefused(t *testing.T) {
	e := newOrderEnv(t)
	b, acct, o := e.stoppedServer()
	if rec := startServer(t, b, o.InstallRow); rec.Code != http.StatusSeeOther {
		t.Fatalf("start: %d", rec.Code)
	}
	tok := e.do.tokenOf(t, 1)
	e.gw.mu.Lock()
	e.gw.installID = strings.Repeat("e", 32)
	e.gw.mu.Unlock()
	if rec := e.register(tok, e.gw.URL(), gwKeyA); rec.Code != http.StatusConflict {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	if got := e.order(acct, o.ID); got.State != orderBooting || !got.Restarting {
		t.Fatalf("order: %+v", got)
	}
	if !e.problemOpen(startFailedKey(o.ID)) {
		t.Fatal("no problem for the operators")
	}
	if n := e.teamInstalls(o.TeamID); n != 1 {
		t.Fatalf("%d installs", n)
	}
}

// A console pinned below v0.3.22, or below the release the server ran
// when it stopped, refuses the start with a plain line and a problem, and
// makes nothing.
func TestStartRefusedBelowRelease(t *testing.T) {
	for name, set := range map[string]func(e *orderEnv, o Order){
		"below v0.3.22": func(e *orderEnv, _ Order) { e.srv.provision.Version = "v0.3.21" },
		"below the server's release": func(e *orderEnv, o Order) {
			e.store.db.Exec(`UPDATE orders SET stopped_version = 'v0.3.30' WHERE id = ?`, o.ID)
		},
		"a local build": func(e *orderEnv, _ Order) { e.srv.provision.Version = "v0.3.22-dirty" },
	} {
		t.Run(name, func(t *testing.T) {
			e := newOrderEnv(t)
			b, acct, o := e.stoppedServer()
			set(e, o)
			if page := settingsOf(t, b, o.InstallRow); strings.Contains(page, "/start\"") || !strings.Contains(page, htmlText(lineStartRefused)) {
				t.Error("the Start button is shown, or no line says why")
			}
			rec := startServer(t, b, o.InstallRow)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), htmlText(lineStartRefused)) {
				t.Fatalf("start: %d", rec.Code)
			}
			if e.do.createdCount() != 1 || e.order(acct, o.ID).State != orderStopped || !e.problemOpen(startFailedKey(o.ID)) {
				t.Fatal("a refused start made something, moved the order or told nobody")
			}
		})
	}
}

// DigitalOcean refusing the droplet leaves the server stopped with its disk
// kept; the team can try again, and the second try starts it.
func TestStartCreateFailsStaysStopped(t *testing.T) {
	e := newOrderEnv(t)
	b, acct, o := e.stoppedServer()
	e.do.mu.Lock()
	e.do.createErr = &doError{op: "create droplet", status: 422, msg: "region unavailable"}
	e.do.mu.Unlock()
	rec := startServer(t, b, o.InstallRow)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), htmlText(lineStartLater)) || strings.Contains(rec.Body.String(), "region") {
		t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
	}
	got := e.order(acct, o.ID)
	if got.State != orderStopped || got.Restarting || got.VolumeState != volumeKept || got.TokenHash != "" || !e.problemOpen(startFailedKey(o.ID)) {
		t.Fatalf("after a refused create: %+v", got)
	}
	e.do.mu.Lock()
	e.do.createErr = nil
	e.do.mu.Unlock()
	if rec := startServer(t, b, o.InstallRow); rec.Code != http.StatusSeeOther || e.order(acct, o.ID).State != orderBooting || e.problemOpen(startFailedKey(o.ID)) {
		t.Fatalf("second try: %d", rec.Code)
	}
}

// A start whose server stopped setting up is never deleted as an order:
// the operators are told at once, and after the retention time the sweep
// removes its server and the order is stopped again, with its disk, its
// address and its workspace kept.
func TestStartFailedIsUndoneBySweep(t *testing.T) {
	e := newOrderEnv(t)
	b, acct, o := e.stoppedServer()
	if rec := startServer(t, b, o.InstallRow); rec.Code != http.StatusSeeOther {
		t.Fatalf("start: %d", rec.Code)
	}
	tok := e.do.tokenOf(t, 1)
	// It never fetched the recovery key, so it never touched the disk.
	if rec := e.progress(tok, "booting", true); rec.Code != http.StatusNoContent {
		t.Fatalf("progress: %d", rec.Code)
	}
	e.srv.SweepOrders(context.Background())
	if got := e.order(acct, o.ID); got.State != orderFailed || !e.problemOpen(startFailedKey(o.ID)) || e.do.dropletCount() != 1 {
		t.Fatalf("after the failure: %s", got.State)
	}
	if page := settingsOf(t, b, o.InstallRow); !strings.Contains(page, "Setting up") || strings.Contains(strings.ToLower(page), "failed") {
		t.Error("the customer reads the failure")
	}
	e.clock.Advance(defaultFailedRetention + time.Minute)
	e.srv.SweepOrders(context.Background())
	got := e.order(acct, o.ID)
	if got.State != orderStopped || got.Restarting || got.VolumeState != volumeKept || got.Slug != o.Slug || got.InstallRow != o.InstallRow {
		t.Fatalf("after the sweep: %+v", got)
	}
	if e.do.dropletCount() != 0 {
		t.Fatal("the failed server was not removed")
	}
	if _, ok := e.volumeOf(o.ID); !ok || e.slugReleased(o.Slug) {
		t.Fatal("the disk or the address is gone")
	}
	if _, err := e.store.Install(o.TeamID, o.InstallRow); err != nil {
		t.Fatal("the workspace is gone")
	}
}

// A start whose new server fetched the recovery key may have mounted the
// kept disk, so its server is never removed automatically: when the order
// expires, and long after, the server stays, the order stays failed, and
// the operators read that a person must delete it by hand. The same holds
// for a start that failed while installing, without a key fetch seen.
func TestStartThatMayHaveMountedIsKept(t *testing.T) {
	for _, c := range []struct {
		name string
		fail func(e *orderEnv, tok string)
	}{
		{"key fetched, then expired", func(e *orderEnv, tok string) {
			if rec := e.recoveryKey(tok); rec.Code != http.StatusOK {
				t.Fatalf("recovery key: %d", rec.Code)
			}
			e.clock.Advance(3 * time.Hour)
		}},
		{"failed while installing", func(e *orderEnv, tok string) {
			if rec := e.progress(tok, "installing_hatchyard", true); rec.Code != http.StatusNoContent {
				t.Fatalf("progress: %d", rec.Code)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newOrderEnv(t)
			b, acct, o := e.stoppedServer()
			if rec := startServer(t, b, o.InstallRow); rec.Code != http.StatusSeeOther {
				t.Fatalf("start: %d", rec.Code)
			}
			c.fail(e, e.do.tokenOf(t, 1))
			e.srv.SweepOrders(context.Background())
			if got := e.order(acct, o.ID); got.State != orderFailed || !got.Restarting {
				t.Fatalf("after the failure: %+v", got)
			}
			e.clock.Advance(defaultFailedRetention + time.Hour)
			e.srv.SweepOrders(context.Background())
			got := e.order(acct, o.ID)
			if got.State != orderFailed || !got.Restarting || e.do.dropletCount() != 1 {
				t.Fatalf("the server was removed: %+v, %d droplets", got, e.do.dropletCount())
			}
			var detail string
			if err := e.store.db.QueryRow(`SELECT detail FROM console_problems WHERE key = ? AND cleared_at IS NULL`, startFailedKey(o.ID)).Scan(&detail); err != nil ||
				!strings.Contains(detail, "delete it by hand") {
				t.Fatalf("problem: %q %v", detail, err)
			}
		})
	}
}

// A hosted workspace whose server is stopping, stopped or starting again
// can't be removed from the console: the button is replaced by a plain
// line, the confirm page sends back to the settings, and a post is
// refused with the workspace kept.
func TestRemoveRefusedWhileStoppedOrChanging(t *testing.T) {
	for _, c := range []struct {
		name string
		make func(e *orderEnv) (*browser, Order)
		line string
	}{
		{"stopping", func(e *orderEnv) (*browser, Order) { b, _, o := e.stoppingServer(); return b, o }, lineNoRemoveStopping},
		{"stopped", func(e *orderEnv) (*browser, Order) { b, _, o := e.stoppedServer(); return b, o }, lineNoRemoveStopped},
		{"starting", func(e *orderEnv) (*browser, Order) {
			b, _, o := e.stoppedServer()
			if rec := startServer(e.t, b, o.InstallRow); rec.Code != http.StatusSeeOther {
				e.t.Fatalf("start: %d", rec.Code)
			}
			return b, o
		}, lineNoRemoveStarting},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newOrderEnv(t)
			b, o := c.make(e)
			row := o.InstallRow
			page := settingsOf(t, b, row)
			if !strings.Contains(page, htmlText(c.line)) || strings.Contains(page, "/remove\"") {
				t.Fatalf("settings: the line is missing or the button is shown")
			}
			if rec := b.do("GET", "/installs/"+row+"/remove", nil); rec.Code != http.StatusSeeOther {
				t.Fatalf("confirm page: %d", rec.Code)
			}
			rec := b.do("POST", "/installs/"+row+"/remove", url.Values{"csrf": {b.csrf("/installs/" + row + "/edit")}})
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), htmlText(c.line)) {
				t.Fatalf("remove: %d", rec.Code)
			}
			if _, err := e.store.Install(o.TeamID, row); err != nil {
				t.Fatal("the workspace was removed")
			}
		})
	}
	// A running hosted workspace keeps its Remove button.
	e := newOrderEnv(t)
	b, _, o := e.readyKeyedServer()
	if page := settingsOf(t, b, o.InstallRow); !strings.Contains(page, "/installs/"+o.InstallRow+"/remove\"") {
		t.Fatal("a running workspace has no Remove button")
	}
}

// parkedServerAnswers makes the server's checks answer: /healthz at
// the pinned address when health, a TCP connection when port.
func (e *orderEnv) parkedServerAnswers(health, port bool) {
	e.srv.netHealth = func(context.Context, *Install) error {
		if health {
			return nil
		}
		return errors.New("no answer")
	}
	e.srv.netDial = func(context.Context, string, string) (net.Conn, error) {
		if port {
			c, other := net.Pipe()
			other.Close()
			return c, nil
		}
		return nil, errors.New("connection refused")
	}
}

// pendingDelete is stoppingServer, then a safe park report whose removal
// fails, so the removal is pending; DigitalOcean then answers again.
func (e *orderEnv) pendingDelete() (int64, Order) {
	t := e.t
	t.Helper()
	_, acct, o := e.stoppingServer()
	e.do.mu.Lock()
	e.do.deleteErr = &doError{op: "delete droplets", status: 500}
	e.do.mu.Unlock()
	if rec := e.sendParkReport(parkedReport(o), gwKeyA); rec.Code != http.StatusNoContent || !e.order(acct, o.ID).ParkDeletePending {
		t.Fatalf("report: %d", rec.Code)
	}
	e.do.mu.Lock()
	e.do.deleteErr = nil
	e.do.mu.Unlock()
	return acct, o
}

// The sweep deletes a pending parked server only while it is still down:
// neither /healthz nor a TCP connection answers at its pinned address.
func TestParkedDeleteRetriedOnlyWhileDown(t *testing.T) {
	t.Run("down", func(t *testing.T) {
		e := newOrderEnv(t)
		acct, o := e.pendingDelete()
		e.parkedServerAnswers(false, false)
		e.srv.SweepOrders(context.Background())
		if got := e.order(acct, o.ID); got.State != orderStopped || e.do.dropletCount() != 0 || e.problemOpen(stopFailedKey(o.ID)) {
			t.Fatalf("not removed: %+v", got)
		}
	})
	for _, c := range []struct {
		name         string
		health, port bool
	}{{"healthz answers", true, false}, {"port answers", false, true}} {
		t.Run(c.name, func(t *testing.T) {
			e := newOrderEnv(t)
			acct, o := e.pendingDelete()
			e.parkedServerAnswers(c.health, c.port)
			e.srv.SweepOrders(context.Background())
			got := e.order(acct, o.ID)
			if got.State != orderStopping || got.ParkDeletePending || e.do.dropletCount() != 1 {
				t.Fatalf("a server that answers was deleted, or still pending: %+v", got)
			}
			var detail string
			if err := e.store.db.QueryRow(`SELECT detail FROM console_problems WHERE key = ? AND cleared_at IS NULL`, stopFailedKey(o.ID)).Scan(&detail); err != nil ||
				!strings.Contains(detail, "came back after it was parked") || !strings.Contains(detail, "Mark as running") {
				t.Fatalf("problem: %q %v", detail, err)
			}
			// Later sweeps leave it to a person, even once it is down.
			e.parkedServerAnswers(false, false)
			e.srv.SweepOrders(context.Background())
			if e.do.dropletCount() != 1 {
				t.Fatal("deleted on a later sweep")
			}
		})
	}
	t.Run("past 2 hours", func(t *testing.T) {
		e := newOrderEnv(t)
		acct, o := e.pendingDelete()
		e.parkedServerAnswers(false, false)
		e.clock.Advance(parkedRetryFor + time.Minute)
		e.srv.SweepOrders(context.Background())
		got := e.order(acct, o.ID)
		if got.State != orderStopping || got.ParkDeletePending || e.do.dropletCount() != 1 {
			t.Fatalf("deleted, or still pending, after the limit: %+v", got)
		}
		var detail string
		if err := e.store.db.QueryRow(`SELECT detail FROM console_problems WHERE key = ? AND cleared_at IS NULL`, stopFailedKey(o.ID)).Scan(&detail); err != nil ||
			!strings.Contains(detail, "Finish the stop") {
			t.Fatalf("problem: %q %v", detail, err)
		}
	})
}

// postStuck posts a site admin's way out of a stuck stop for order o.
func postStuck(b *browser, o Order, action string, form url.Values) *httptest.ResponseRecorder {
	form.Set("csrf", b.csrf("/admin/servers"))
	return b.do("POST", "/admin/servers/"+o.ID+"/"+action, form)
}

// Mark as running puts a stuck stop back to ready only while the gateway
// answers at the pinned address, and clears the problems.
func TestAdminMarkRunning(t *testing.T) {
	e := newOrderEnv(t)
	b, acct, o := e.stoppingServer()
	rep := parkedReport(o)
	rep.State, rep.SafeToDelete, rep.ServerStopped = gateway.ParkStateFailed, false, true
	if rec := e.sendParkReport(rep, gwKeyA); rec.Code != http.StatusNoContent || !e.problemOpen(stopFailedKey(o.ID)) {
		t.Fatalf("report: %d", rec.Code)
	}
	if page := b.do("GET", "/servers/"+o.ID, nil).Body.String(); !strings.Contains(page, "mark-running") || !strings.Contains(page, "finish-stop") {
		t.Fatal("the server page does not offer the ways out")
	}
	answers := false
	e.srv.netHealth = func(_ context.Context, in *Install) error {
		if in.PinIP == "" {
			t.Error("checked without the pinned address")
		}
		if answers {
			return nil
		}
		return errors.New("no answer")
	}
	if rec := postStuck(b, o, "mark-running", url.Values{}); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), htmlText(lineStuckNotRunning)) {
		t.Fatalf("down: %d", rec.Code)
	}
	if e.order(acct, o.ID).State != orderStopping {
		t.Fatal("marked running while down")
	}
	// A team member who is not a site admin can't.
	dev, _ := joinTeam(t, b, "dev@example.test", "admin", "", "192.0.2.91")
	if rec := dev.do("POST", "/admin/servers/"+o.ID+"/mark-running", url.Values{"csrf": {dev.csrf("/installs/" + o.InstallRow + "/edit")}}); rec.Code == http.StatusSeeOther {
		t.Fatal("a team admin marked it running")
	}
	answers = true
	if rec := postStuck(b, o, "mark-running", url.Values{}); rec.Code != http.StatusSeeOther {
		t.Fatalf("mark running: %d %s", rec.Code, rec.Body.String())
	}
	got := e.order(acct, o.ID)
	if got.State != orderReady || got.ParkRequestID != "" || got.ParkReportedAt != nil || e.problemOpen(stopFailedKey(o.ID)) {
		t.Fatalf("after: %+v", got)
	}
	if e.do.dropletCount() != 1 {
		t.Fatal("something was deleted")
	}
	if e.audited(t, "order_marked_running") == 0 {
		t.Error("not audited")
	}
	// Only a stopping order.
	if rec := postStuck(b, o, "mark-running", url.Values{}); rec.Code != http.StatusConflict {
		t.Fatalf("a ready order: %d", rec.Code)
	}
}

// Finish the stop needs the box ticked and a gateway that does not answer;
// it then removes the server and its records, keeps the disk, and the
// order is stopped and can start again.
func TestAdminFinishStop(t *testing.T) {
	e := newOrderEnv(t)
	b, acct, o := e.stoppingServer()
	answers := true
	calls, waits := 0, 0
	e.srv.stuckWait = func() { waits++ }
	e.srv.netHealth = func(context.Context, *Install) error {
		calls++
		// Only the last of three tries answering is enough to refuse.
		if answers && calls%3 == 0 {
			return nil
		}
		return errors.New("no answer")
	}
	if rec := postStuck(b, o, "finish-stop", url.Values{}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), htmlText(lineStuckConfirm)) {
		t.Fatalf("no box: %d", rec.Code)
	}
	ticked := url.Values{"parked": {"yes"}}
	if rec := postStuck(b, o, "finish-stop", ticked); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), htmlText(lineStuckAnswers)) {
		t.Fatalf("answers: %d", rec.Code)
	}
	if e.order(acct, o.ID).State != orderStopping || e.do.dropletCount() != 1 || len(e.storedRecords(o.ID)) != 2 {
		t.Fatal("a refused finish changed something")
	}
	if calls != 3 || waits != 2 {
		t.Fatalf("%d checks, %d waits; want 3 and 2", calls, waits)
	}
	answers = false
	e.do.mu.Lock()
	e.do.deleteErr = &doError{op: "delete droplets", status: 500}
	e.do.mu.Unlock()
	if rec := postStuck(b, o, "finish-stop", ticked); rec.Code != http.StatusBadGateway || e.order(acct, o.ID).State != orderStopping {
		t.Fatalf("delete fails: %d", rec.Code)
	}
	e.do.mu.Lock()
	e.do.deleteErr = nil
	e.do.mu.Unlock()
	if rec := postStuck(b, o, "finish-stop", ticked); rec.Code != http.StatusSeeOther {
		t.Fatalf("finish: %d %s", rec.Code, rec.Body.String())
	}
	got := e.order(acct, o.ID)
	if got.State != orderStopped || got.VolumeState != volumeKept || got.DropletID != 0 || e.do.dropletCount() != 0 || len(e.storedRecords(o.ID)) != 0 {
		t.Fatalf("after: %+v", got)
	}
	if _, ok := e.volumeOf(o.ID); !ok {
		t.Fatal("the disk is gone")
	}
	if e.audited(t, "order_stop_finished") == 0 {
		t.Error("not audited")
	}
	if rec := postStuck(b, o, "finish-stop", ticked); rec.Code != http.StatusConflict {
		t.Fatalf("a stopped order: %d", rec.Code)
	}
	// It starts again as any stopped server does.
	if rec := startServer(t, b, o.InstallRow); rec.Code != http.StatusSeeOther {
		t.Fatalf("start: %d", rec.Code)
	}
}

// A stopped server stays on its plan: billing does not take it for a team
// with no server, and a payment places no new order.
func TestStoppedServerNeedsNoNewServer(t *testing.T) {
	e := newOrderEnv(t)
	_, acct, o := e.stoppedServer()
	for _, state := range []string{orderStopping, orderStopped} {
		e.store.db.Exec(`UPDATE orders SET state = ? WHERE id = ?`, state, o.ID)
		if needs, err := e.srv.teamNeedsServer(o.TeamID); err != nil || needs {
			t.Fatalf("%s: needs a server %v %v", state, needs, err)
		}
	}
	e.store.db.Exec(`UPDATE orders SET state = ?, restarting = 1 WHERE id = ?`, orderFailed, o.ID)
	if needs, _ := e.srv.teamNeedsServer(o.TeamID); needs {
		t.Fatal("a failed start counts as no server")
	}
	e.store.db.Exec(`UPDATE orders SET state = ?, restarting = 0 WHERE id = ?`, orderStopped, o.ID)
	e.paidCheckout(acct, o.TeamID, "chk_stopped", "cs_test_stopped")
	e.srv.SweepBilling(context.Background())
	e.clock.Advance(time.Hour)
	e.srv.SweepBilling(context.Background())
	if e.storedOrders() != 1 || e.do.createdCount() != 1 {
		t.Fatalf("a payment ordered a new server: %d orders, %d droplets", e.storedOrders(), e.do.createdCount())
	}
	if got := e.order(acct, o.ID); got.State != orderStopped {
		t.Fatalf("order: %s", got.State)
	}
}

// What customers read on every page of a stopped server never names how:
// no droplet, park, volume or recovery key.
func TestStopStartCustomerWords(t *testing.T) {
	e := newOrderEnv(t)
	b, _, o := e.readyKeyedServer()
	row := o.InstallRow
	var pages []string
	grab := func(path string) {
		rec := b.do("GET", path, nil)
		pages = append(pages, path+"\n"+rec.Body.String())
	}
	grab("/installs/" + row + "/edit")
	grab("/installs/" + row + "/stop")
	stopServer(t, b, row)
	grab("/installs/" + row + "/edit")
	grab("/installs/" + row)
	o = e.order(o.AccountID, o.ID)
	e.sendParkReport(parkedReport(o), gwKeyA)
	grab("/installs/" + row + "/edit")
	grab("/installs/" + row + "/start")
	grab("/installs/" + row)
	grab("/workspaces")
	startServer(t, b, row)
	grab("/installs/" + row + "/edit")
	for _, p := range pages {
		text := strings.ToLower(visibleText(p))
		for _, word := range []string{"droplet", "park", "volume", "recovery", "bundle", "failed"} {
			if strings.Contains(text, word) {
				i := strings.Index(text, word)
				t.Errorf("%s says %q: …%s…", strings.SplitN(p, "\n", 2)[0], word, text[max(0, i-60):min(len(text), i+60)])
			}
		}
	}
}

// The workspace's state for Hatch and the billing overview: a stopped
// server is Stopped and a starting one Setting up, in the four known
// words, with a line that says what happens.
func TestWorkspaceWordsServerStopped(t *testing.T) {
	cases := []struct {
		name         string
		f            workspaceFacts
		role         Role
		status, line string
	}{
		{"stopping", workspaceFacts{Servers: true, ServerStopping: true}, RoleDeveloper, "Stopped", lineServerStopping},
		{"stopped, admin", workspaceFacts{Servers: true, ServerStopped: true}, RoleAdmin, "Stopped", lineServerStoppedAdmin},
		{"stopped, developer", workspaceFacts{Servers: true, ServerStopped: true}, RoleDeveloper, "Stopped", lineServerStoppedMember},
		{"starting", workspaceFacts{Servers: true, ServerStarting: true}, RoleAdmin, "Setting up", lineServerStarting},
		{"held outranks stopped", workspaceFacts{Servers: true, ServerStopped: true, Held: holdUnpaid}, RoleAdmin, "Stopped", lineUnpaidAdmin},
	}
	for _, c := range cases {
		if got := workspaceWords(c.f, c.role); got.Status != c.status || got.Line != c.line || !got.ServerExists {
			t.Errorf("%s: %+v", c.name, got)
		}
	}
	e := newOrderEnv(t)
	_, _, o := e.stoppedServer()
	got, err := e.srv.teamWorkspace(o.TeamID, RoleAdmin)
	if err != nil || got.Line != lineServerStoppedAdmin {
		t.Fatalf("a stopped team's workspace: %+v %v", got, err)
	}
}

// A droplet with a stopped order's tag, still listed just after the stop
// while DigitalOcean deletes it, is not a second server; one still there
// after stoppedListGrace is.
func TestStoppedServerListedAfterDeleteIsNoAlarm(t *testing.T) {
	e := newOrderEnv(t)
	_, _, o := e.stoppedServer()
	e.do.addDroplet(orderTag(o.ID))
	e.srv.SweepOrders(context.Background())
	if e.problemOpen(extraServerKey(o.ID)) {
		t.Fatal("an alarm for the droplet just deleted")
	}
	e.clock.Advance(stoppedListGrace + time.Minute)
	e.srv.SweepOrders(context.Background())
	if !e.problemOpen(extraServerKey(o.ID)) {
		t.Fatal("no alarm for a server long after the stop")
	}
}
