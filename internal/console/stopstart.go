package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/obs"
)

// Stopping and starting an ordered server (owner, 2026-12-11: a server can
// go away while its data disk and setup are kept, and come back later).
// Nothing here deletes customer data.
//
// Stop: a team admin asks, on the workspace's settings, for a server the
// console ordered that is ready, keeps its apps' data on a data disk, has
// a recovery key the console keeps, and runs v0.3.22 or later. The console
// queues a park request (docs/install.md, "Park from the console") naming
// /api/orders/park-report, and the order is stopping. Park stops every app
// and k3s, writes the setup record and unmounts the disk; the installer
// agent then sends a report signed with the server's operator key. Only a
// checked report that says parked and safe_to_delete lets the console
// delete the server: its DNS records first, then the droplet by the
// order's tag. The disk is kept, the order is stopped, and its address
// stays the team's. Any other report, or none, leaves the server alone and
// tells the operators on Health.
//
// Start: on a stopped order, the same order row goes back to creating,
// marked restarting, with a new registration token. A droplet is made in
// the same region with the kept disk attached, on the pinned release (the
// one the server ran or a newer one), and the same first-boot script as a
// new server with a data disk: it fetches the order's recovery key and runs
// hatchyard up --data-disk auto --recovery-key-file -, which brings the
// server back from its setup record, keys included. The naming step makes
// the DNS records again for the new address, and the registration brings
// the install row the order kept up to date instead of adding one.
//
// Customers read Running, Stopping, Stopped or Setting up, never how.

const (
	// parkRequestedBy is who the park requests are from, as the gateway's
	// request list shows them.
	parkRequestedBy = "console:park"
	// parkReportPath is where the installer agent sends a park's report.
	parkReportPath = "/api/orders/park-report"
	// maxParkReport bounds a park report's body.
	maxParkReport = 64 << 10
	// parkNoReportAfter is how long after a park was queued the sweep
	// tells the operators that no report came. The agent gives up sending
	// one about 15 minutes after the run ends; a park takes a few.
	parkNoReportAfter = 60 * time.Minute
	// stopStartSince is the first release whose server can be stopped and
	// started again from the console: the one that keeps a recovery key
	// (recoveryKeySince) and whose agent parks from the queue.
	stopStartSince = recoveryKeySince
	// powerTimeout bounds the gateway and DigitalOcean calls of one stop
	// or start.
	powerTimeout = 30 * time.Second
)

// Console problem kinds of stopping and starting a server. Each has a
// plain label in problemLabels (health.go). They are for the operators
// only.
const (
	problemStopUnconfirmed = "server_stop_unconfirmed"
	problemStopFailed      = "server_stop_failed"
	problemStartFailed     = "server_start_failed"
)

func stopUnconfirmedKey(orderID string) string { return "stop-unconfirmed:" + orderID }
func stopFailedKey(orderID string) string      { return "stop-failed:" + orderID }
func startFailedKey(orderID string) string     { return "start-failed:" + orderID }

// What a customer reads about stopping and starting. Never how it is done.
const (
	lineNoStopDisk      = "This server can't be stopped and started again: its data is not on a disk of its own."
	lineNoStopVersion   = "This server can't be stopped and started again until it is updated. Updates happen on their own; check back later."
	lineNoStopReach     = "This server can't be stopped right now because it isn't answering. Try again in a few minutes."
	lineNoStopConsole   = "Servers can't be stopped from this console right now. Nothing was changed. We've been told."
	lineNoStopSuspended = "This workspace is suspended, so its server can't be stopped."
	lineStopRunning     = "The server could not be stopped just now, so it keeps running. We've been told; try again later."
	lineStopNoDisk      = "This server can't be stopped: its data is not on a disk of its own, so stopping it would not keep it. Nothing was changed."
	lineStopAlready     = "This server is already stopping. Reload this page in a few minutes."
	lineStopping        = "The server is stopping. Its apps and data are kept. This takes a few minutes."
	lineStoppedServer   = "The server is stopped. Its apps and data are kept, and its sites are offline until a team admin starts it again in the workspace's settings."
	lineStarting        = "The server is starting. Its sites come back at the same address in a few minutes."
	lineStartRefused    = "The server can't be started right now. Nothing was changed. We've been told; try again later."
	lineStartLater      = "The server could not be started just now, so it stays stopped. We've been told; try again in a few minutes."
)

// serverPower is a hosted workspace's server as its settings page draws
// it: the word, its line, and which button a team admin gets.
type serverPower struct {
	Word, Line string
	// CanStop and CanStart say whether the button is there; Why is the
	// plain line when a running server cannot be stopped.
	CanStop, CanStart bool
	Why               string
	// Confirm is "stop" or "start" on a confirm page.
	Confirm string
}

// stopRefusal is why o, the ready order behind in, cannot be stopped, in
// a customer's words; "" when it can. version is the release its gateway
// runs (read now), "" when it did not answer.
func (s *Server) stopRefusal(o *Order, version string) string {
	switch {
	case o.State != orderReady || o.Restarting:
		return lineStopAlready
	case o.SuspendedAt != nil:
		return lineNoStopSuspended
	case o.VolumeID == "" || o.VolumeState != volumeWithServer:
		return lineNoStopDisk
	case o.Slug == "" || s.provision == nil || s.liveNames() == nil || s.parkReportURL() == "":
		return lineNoStopConsole
	}
	if _, err := s.store.OrderRecoveryKey(o.ID); err != nil {
		return lineNoStopVersion
	}
	if version == "" {
		return lineNoStopReach
	}
	if !versionAtLeast(version, stopStartSince) {
		return lineNoStopVersion
	}
	return ""
}

// parkReportURL is where the installer agent sends a park's report: on the
// console's own public address, which must be https at a domain name (the
// gateway takes no IP address and no localhost). "" when it is not.
func (s *Server) parkReportURL() string {
	u, err := url.Parse(s.publicURL)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || strings.EqualFold(u.Hostname(), "localhost") {
		return ""
	}
	if _, err := netip.ParseAddr(u.Hostname()); err == nil {
		return ""
	}
	return strings.TrimRight(s.publicURL, "/") + parkReportPath
}

// gatewayVersion is the release in's gateway runs, read now, and "" when
// it does not answer as in.
func (s *Server) gatewayVersion(ctx context.Context, in *Install) string {
	c, ok := s.installClient(in)
	if !ok {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	info, err := c.Install(ctx)
	if err != nil || info.ID != in.InstallID {
		return ""
	}
	return info.Version
}

// powerOf is the stop and start state of the hosted workspace in, whose
// order is o, for its settings page. version is read from its gateway only
// when it runs.
func (s *Server) powerOf(ctx context.Context, o *Order, in *Install) *serverPower {
	p := &serverPower{}
	switch {
	case o.Restarting:
		p.Word, p.Line = "Setting up", lineStarting
	case o.State == orderStopping:
		p.Word, p.Line = "Stopping", lineStopping
	case o.State == orderStopped:
		p.Word, p.Line = "Stopped", lineStoppedServer
		p.CanStart = s.startRefusal(o) == ""
		if !p.CanStart {
			p.Why = lineStartRefused
		}
	case o.State == orderReady:
		p.Word = "Running"
		if p.Why = s.stopRefusal(o, s.gatewayVersion(ctx, in)); p.Why == "" {
			p.CanStop = true
		}
	default:
		return nil
	}
	return p
}

// orderOfInstall is the order behind the hosted workspace in, or false
// when the console did not order its server.
func (s *Server) orderOfInstall(ctx context.Context, in *Install) (Order, bool) {
	o, err := s.store.OrderOfInstall(in.TeamID, in.ID)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			s.log.ErrorContext(ctx, "the workspace's order could not be read", "install_id", in.ID, "err", err)
		}
		return Order{}, false
	}
	return o, true
}

// --- the pages ---

// powerPage draws the confirm page for confirm ("stop" or "start"). A
// workspace whose server can't do that now, or that the console did not
// order, is sent back to its settings, which say why.
func (s *Server) powerPage(w http.ResponseWriter, r *http.Request, in *Install, confirm string) {
	if !s.canAdmin(r) {
		s.teamAdminRefused(w)
		return
	}
	o, ok := s.orderOfInstall(r.Context(), in)
	var p *serverPower
	if ok {
		p = s.powerOf(r.Context(), &o, in)
	}
	if p == nil || (confirm == "stop" && !p.CanStop) || (confirm == "start" && !p.CanStart) {
		http.Redirect(w, r, "/installs/"+in.ID+"/edit", http.StatusSeeOther)
		return
	}
	p.Confirm = confirm
	s.renderPower(w, r, http.StatusOK, in, p, "")
}

func (s *Server) renderPower(w http.ResponseWriter, r *http.Request, status int, in *Install, p *serverPower, errMsg string) {
	st := stateOf(r)
	row := rowOf(*in)
	title := "Stop " + in.Name
	if p.Confirm == "start" {
		title = "Start " + in.Name
	}
	s.render(w, status, "server_power", page{Title: title, Account: st.account, CSRF: st.session.CSRF, Install: &row, Power: p, Error: errMsg})
}

func (s *Server) serverStopPage(w http.ResponseWriter, r *http.Request, in *Install) {
	s.powerPage(w, r, in, "stop")
}

// serverStop queues the park of a hosted workspace's server and marks its
// order stopping. Every check is made again here: the button may be old.
func (s *Server) serverStop(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.teamAdminRefused(w)
		return
	}
	o, ok := s.orderOfInstall(r.Context(), in)
	if !ok {
		s.installNotFound(w)
		return
	}
	st := stateOf(r)
	again := func(status int, msg string) {
		s.renderPower(w, r, status, in, &serverPower{Word: "Running", Confirm: "stop"}, msg)
	}
	if o.State == orderStopping || o.State == orderStopped {
		http.Redirect(w, r, "/installs/"+in.ID+"/edit", http.StatusSeeOther)
		return
	}
	s.powerMu.Lock()
	defer s.powerMu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), powerTimeout)
	defer cancel()
	version := s.gatewayVersion(ctx, in)
	if why := s.stopRefusal(&o, version); why != "" {
		if why == lineNoStopConsole {
			s.log.ErrorContext(r.Context(), "stop: servers can't be stopped: the console's public address is not https at a domain, or names or ordering are off", "order_id", o.ID)
		}
		again(http.StatusConflict, why)
		return
	}
	c, ok := s.installClient(in)
	if !ok {
		again(http.StatusConflict, lineNoStopReach)
		return
	}
	req, err := c.QueuePark(ctx, s.parkReportURL(), parkRequestedBy)
	switch {
	case client.Reason(err) == gateway.ReasonNoDataDisk:
		s.log.WarnContext(r.Context(), "stop: the server says it keeps its data on the root disk", "order_id", o.ID, "err", err)
		again(http.StatusConflict, lineStopNoDisk)
		return
	case client.Reason(err) == gateway.ReasonParking || (client.StatusCode(err) == http.StatusConflict && strings.Contains(err.Error(), "park")):
		again(http.StatusConflict, lineStopAlready)
		return
	case err != nil:
		s.log.ErrorContext(r.Context(), "stop: the gateway did not take the park request; the server keeps running", "order_id", o.ID, "err", err)
		s.raiseProblem(r.Context(), stopFailedKey(o.ID), problemStopFailed, o.TeamID,
			fmt.Sprintf("A stop of order %s was asked for, but its gateway did not take the park request, so the server keeps running: %s",
				o.ID, shorten(obs.HidePII(err.Error()))))
		again(http.StatusBadGateway, lineStopRunning)
		return
	}
	if err := s.store.StartStopping(o.ID, req.ID, version, s.now()); err != nil {
		// The park is queued but the order could not record it: its report
		// will find no order and be refused, so the server is never
		// deleted; the operators must check it.
		s.log.ErrorContext(r.Context(), "stop: the park was queued but the order could not record it", "order_id", o.ID, "request", req.ID, "err", err)
		s.raiseProblem(r.Context(), stopFailedKey(o.ID), problemStopFailed, o.TeamID,
			fmt.Sprintf("A park of order %s was queued (request %s), but the console could not record it. Its report will be refused, so the server is not deleted: check it.", o.ID, req.ID))
		again(http.StatusInternalServerError, lineStopRunning)
		return
	}
	s.audit(st.account.ID, "order_stop_requested", "order "+o.ID+" request "+req.ID)
	http.Redirect(w, r, "/installs/"+in.ID+"/edit", http.StatusSeeOther)
}

// --- the park report ---

// apiParkReport takes a park's report from the installer agent. It has no
// session: the signature with the server's own operator key is the only
// credential, checked over the raw body. A report of a park this console
// did not queue, for another install, or with a bad signature changes
// nothing and is answered 403. A report already handled is answered 204
// and changes nothing.
func (s *Server) apiParkReport(w http.ResponseWriter, r *http.Request) {
	if !s.apiCalls.take(clientIP(r, s.proxyHops), s.now()) {
		w.Header().Set("Retry-After", "60")
		apiError(w, http.StatusTooManyRequests, "too many requests from this address; try again later")
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		apiError(w, http.StatusUnsupportedMediaType, "send JSON with Content-Type: application/json")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxParkReport))
	if err != nil {
		apiError(w, http.StatusRequestEntityTooLarge, "the report is too large")
		return
	}
	var rep gateway.ParkReport
	if err := json.Unmarshal(body, &rep); err != nil {
		apiError(w, http.StatusBadRequest, "the body is not a park report")
		return
	}
	refuse := func(why string) {
		s.log.WarnContext(r.Context(), "park report: refused; nothing was changed", "why", why)
		apiError(w, http.StatusForbidden, "that is not a report of a park this console asked for")
	}
	o, err := s.store.OrderByParkRequest(rep.InstallRequest)
	if errors.Is(err, ErrNotFound) {
		refuse("no order has that park request")
		return
	}
	if err != nil {
		panic(err)
	}
	if o.InstallRow == "" {
		refuse("the order has no install")
		return
	}
	in, err := s.store.Install(o.TeamID, o.InstallRow)
	if err != nil {
		refuse("the order's install could not be read")
		return
	}
	if rep.InstallID == "" || rep.InstallID != in.InstallID {
		refuse("the report is for another install")
		return
	}
	key, err := s.sealer.Open(in.ID, in.SealedKey)
	if err != nil {
		s.log.ErrorContext(r.Context(), "park report: the install's operator key could not be opened, so the report can't be checked", "order_id", o.ID)
		refuse("the operator key could not be opened")
		return
	}
	if !gateway.VerifyParkReport(string(key), body, r.Header.Get(gateway.ParkSignatureHeader)) {
		refuse("the signature does not match")
		return
	}
	s.powerMu.Lock()
	defer s.powerMu.Unlock()
	// Read again under the lock: a report sent twice is handled once.
	if cur, err := s.store.AnyOrder(o.ID); err == nil {
		o = cur
	}
	if o.State != orderStopping || o.ParkRequestID != rep.InstallRequest || o.ParkReportedAt != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	msg := shorten(obs.HidePII(strings.TrimSpace(rep.Message)))
	switch {
	case rep.State == gateway.ParkStateParked && rep.SafeToDelete:
		if err := s.finishStop(ctx, &o); err != nil {
			// The agent sends it again after a 5xx, for about 15 minutes;
			// after that the no-report sweep tells the operators.
			apiError(w, http.StatusServiceUnavailable, "the server could not be removed yet; send the report again")
			return
		}
	case rep.State == gateway.ParkStateFailed && !rep.ServerStopped:
		if err := s.store.ParkFailedRunning(o.ID, rep.InstallRequest, s.now()); err != nil && !errors.Is(err, ErrNotFound) {
			panic(err)
		}
		s.log.ErrorContext(ctx, "stop: the park failed and the server runs again", "order_id", o.ID)
		s.audit(o.AccountID, "order_stop_failed", "order "+o.ID)
		s.clearProblem(ctx, stopUnconfirmedKey(o.ID))
		s.raiseProblem(ctx, stopFailedKey(o.ID), problemStopFailed, o.TeamID,
			fmt.Sprintf("A stop of order %s did not finish, and the server runs again; nothing was deleted. The park said: %s", o.ID, msg))
	default:
		// Failed with the server stopped, or anything that is not a safe
		// park: never deleted, and the customer reads Stopping while the
		// operators look.
		if err := s.store.ParkFailedStopped(o.ID, rep.InstallRequest, s.now()); err != nil && !errors.Is(err, ErrNotFound) {
			panic(err)
		}
		s.log.ErrorContext(ctx, "stop: the server stopped part way and does not answer; someone must start it on the server", "order_id", o.ID)
		s.audit(o.AccountID, "order_stop_stuck", "order "+o.ID)
		s.clearProblem(ctx, stopUnconfirmedKey(o.ID))
		s.raiseProblem(ctx, stopFailedKey(o.ID), problemStopFailed, o.TeamID,
			fmt.Sprintf("Server stopped part way (order %s); someone must run sudo hatchyard up --data-disk auto on it. Nothing was deleted. The park said: %s", o.ID, msg))
	}
	w.WriteHeader(http.StatusNoContent)
}

// finishStop removes the server of the stopping order o after a park that
// is safe: its DNS records by their stored ids, then its droplet by the
// order's tag, and marks the order stopped with its disk kept. The address
// stays the order's, so it comes back at the same name. Any error leaves
// the order stopping, so the report can be sent again.
func (s *Server) finishStop(ctx context.Context, o *Order) error {
	if s.provision == nil {
		s.log.ErrorContext(ctx, "stop: ordering is off, so the parked server can't be removed", "order_id", o.ID)
		return errOrderingOff
	}
	dctx, cancel := context.WithTimeout(ctx, doTimeout)
	defer cancel()
	if err := s.dropRecords(dctx, o.ID); err != nil {
		s.logRecordsKept(ctx, o.ID, err)
		return err
	}
	if err := s.provision.DO.DeleteDropletsByTag(dctx, orderTag(o.ID)); err != nil {
		s.log.ErrorContext(ctx, "stop: DigitalOcean did not delete the parked server", "order_id", o.ID, "err", err)
		return err
	}
	if err := s.store.MarkStopped(o.ID, o.ParkRequestID, s.now()); err != nil && !errors.Is(err, ErrNotFound) {
		s.log.ErrorContext(ctx, "stop: the server is removed but the order could not be marked stopped", "order_id", o.ID, "err", err)
		return err
	}
	s.audit(o.AccountID, "order_stopped", "order "+o.ID+" volume "+o.VolumeID)
	s.clearProblem(ctx, stopUnconfirmedKey(o.ID))
	s.clearProblem(ctx, stopFailedKey(o.ID))
	s.log.InfoContext(ctx, "stop: the server is parked and removed; its data disk is kept", "order_id", o.ID)
	return nil
}

// sweepStops runs from SweepOrders: a stopping order with no report
// parkNoReportAfter after its park was queued gets a problem for the
// operators. Nothing is deleted and the order stays stopping. The problem
// clears once the order moves on.
func (s *Server) sweepStops(ctx context.Context, all []adminOrder) {
	open := map[string]bool{}
	now := s.now()
	for _, ao := range all {
		o := ao.Order
		if o.State != orderStopping || o.ParkReportedAt != nil || o.ParkRequestedAt == nil || now.Sub(*o.ParkRequestedAt) < parkNoReportAfter {
			continue
		}
		key := stopUnconfirmedKey(o.ID)
		open[key] = true
		s.raiseProblem(ctx, key, problemStopUnconfirmed, o.TeamID,
			fmt.Sprintf("Park not confirmed: order %s was asked to stop %s (request %s) and no report came. The server was not deleted: check it, and run sudo hatchyard park on it (it says already parked when it is).",
				o.ID, agoText(now, *o.ParkRequestedAt), o.ParkRequestID))
	}
	s.clearProblemsExcept(ctx, problemStopUnconfirmed, open)
}

// withoutParked leaves out of installs every one whose ordered server is
// stopping, stopped or starting again: it is not expected to answer, so
// the checks that alert a down server skip it. When the orders cannot be
// read, all are kept.
func (s *Server) withoutParked(ctx context.Context, installs []adminInstall) []adminInstall {
	parked, err := s.store.ParkedInstalls()
	if err != nil {
		s.log.WarnContext(ctx, "the stopped servers could not be read; every server is checked", "err", err)
		return installs
	}
	if len(parked) == 0 {
		return installs
	}
	out := installs[:0:0]
	for _, ai := range installs {
		if !parked[ai.ID] {
			out = append(out, ai)
		}
	}
	return out
}

// startRefusal is why the stopped order o cannot be started now, in the
// operators' words; "" when it can. The customer reads lineStartRefused.
func (s *Server) startRefusal(o *Order) string {
	pin := s.upgradePin()
	switch {
	case o.State != orderStopped || o.Restarting:
		return "the order is not stopped"
	case o.Slug == "":
		return "the order has no workspace address"
	case o.VolumeID == "" || o.VolumeName == "" || o.VolumeState != volumeKept:
		return "the order has no kept data disk"
	case s.provision == nil:
		return "ordering is off"
	case s.workspaceDomain() == "":
		return "workspace names are off"
	case !versionAtLeast(pin, stopStartSince):
		return fmt.Sprintf("the console pins release %q, and a stopped server starts again only on %s or later", pin, stopStartSince)
	case o.StoppedVersion != "" && versionAtLeast(o.StoppedVersion, "v0.0.0") && !versionAtLeast(pin, o.StoppedVersion):
		return fmt.Sprintf("the console pins release %s, older than the %s the server ran when it stopped", pin, o.StoppedVersion)
	}
	if _, err := s.store.OrderRecoveryKey(o.ID); err != nil {
		return "the order has no recovery key"
	}
	return ""
}

// parkedLine is what a customer reads in place of the workspace's apps
// while its server is stopping, stopped or starting again; "" otherwise,
// and on a console with no store (some tests make one without).
func (s *Server) parkedLine(ctx context.Context, in *Install) string {
	if s.store == nil {
		return ""
	}
	o, ok := s.orderOfInstall(ctx, in)
	switch {
	case !ok:
		return ""
	case o.Restarting:
		return lineStarting
	case o.State == orderStopping:
		return lineStopping
	case o.State == orderStopped:
		return lineStoppedServer
	}
	return ""
}

// --- start ---

func (s *Server) serverStartPage(w http.ResponseWriter, r *http.Request, in *Install) {
	s.powerPage(w, r, in, "start")
}

// serverStart brings a stopped hosted workspace's server back on the same
// order: a new droplet with the kept disk, at the same address. A start
// that can't be made leaves the server stopped, with a plain line for the
// customer and a problem for the operators.
func (s *Server) serverStart(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.teamAdminRefused(w)
		return
	}
	o, ok := s.orderOfInstall(r.Context(), in)
	if !ok {
		s.installNotFound(w)
		return
	}
	st := stateOf(r)
	s.powerMu.Lock()
	defer s.powerMu.Unlock()
	if cur, err := s.store.AnyOrder(o.ID); err == nil {
		o = cur
	}
	if o.State != orderStopped {
		// Started already, or not stopped at all: the settings say how it
		// stands.
		http.Redirect(w, r, "/installs/"+in.ID+"/edit", http.StatusSeeOther)
		return
	}
	again := func(status int, msg string) {
		s.renderPower(w, r, status, in, &serverPower{Word: "Stopped", Confirm: "start"}, msg)
	}
	ctx := context.WithoutCancel(r.Context())
	if why := s.startRefusal(&o); why != "" {
		s.log.ErrorContext(ctx, "start: the stopped server can't be started", "order_id", o.ID, "why", why)
		s.raiseProblem(ctx, startFailedKey(o.ID), problemStartFailed, o.TeamID,
			fmt.Sprintf("A team admin asked to start the stopped server of order %s, but it can't be started: %s. Nothing was changed.", o.ID, why))
		again(http.StatusConflict, lineStartRefused)
		return
	}
	if err := s.restartServer(ctx, &o, st.account.Email); err != nil {
		again(http.StatusBadGateway, lineStartLater)
		return
	}
	s.audit(st.account.ID, "order_start_requested", "order "+o.ID)
	http.Redirect(w, r, "/installs/"+in.ID+"/edit", http.StatusSeeOther)
}

// restartServer makes the new droplet of the stopped order o: same region,
// size and image, its kept data disk attached, and the first-boot script
// of a server with a data disk on the pinned release, which fetches the
// order's recovery key and brings the server back from the disk. The
// Let's Encrypt email is the order's account's, or fallback when it can't
// be read. On any error the order is stopped again, the operators have a
// problem, and the error says only that the start did not go through.
func (s *Server) restartServer(ctx context.Context, o *Order, fallback string) error {
	fail := func(why string, err error) error {
		s.log.ErrorContext(ctx, "start: the stopped server was not started: "+why, "order_id", o.ID, "err", err)
		s.raiseProblem(ctx, startFailedKey(o.ID), problemStartFailed, o.TeamID,
			fmt.Sprintf("A start of the stopped server of order %s did not go through: %s. It stays stopped; the team can try again.", o.ID, why))
		return fmt.Errorf("start of order %s: %s", o.ID, why)
	}
	domain := s.workspaceDomain()
	version := s.upgradePin()
	plan, err := s.store.TeamPlan(o.TeamID)
	if err != nil {
		return fail("the team's plan could not be read", err)
	}
	email := fallback
	if acct, err := s.store.AccountByID(o.AccountID); err == nil {
		email = acct.Email
	}
	// The kept disk must still be there, the same one, and free.
	v, ok, err := s.volumeByName(ctx, o.VolumeName, o.Region)
	switch {
	case err != nil:
		return fail("DigitalOcean did not say whether the kept data disk is there", err)
	case !ok || v.ID != o.VolumeID:
		return fail(fmt.Sprintf("the kept data disk %s is not at DigitalOcean in %s", o.VolumeName, o.Region), nil)
	case len(v.DropletIDs) > 0:
		return fail(fmt.Sprintf("the kept data disk %s is attached to another server", o.VolumeName), nil)
	}
	tok, err := randomToken()
	if err != nil {
		return fail("no registration token could be made", err)
	}
	retain, visible := callDaysFor(plan, version)
	userData, err := renderUserData(userDataInput{OrderID: o.ID, ConsoleURL: s.publicURL, Token: tok, Email: email, Version: version,
		Domain: o.Slug + "." + domain, RetainDays: retain, VisibleDays: visible, MaxSize: maxSizeFor(plan), DataDisk: true})
	if err != nil {
		return fail("the server's setup could not be written", err)
	}
	now := s.now()
	if err := s.store.StartRestart(o.ID, hashToken(tok), now.Add(orderTokenTTL), now); err != nil {
		return fail("the order could not be moved on", err)
	}
	doCtx, cancel := context.WithTimeout(ctx, doTimeout)
	dropletID, err := s.provision.DO.CreateDroplet(doCtx, DropletRequest{
		Name: "hatchyard-" + o.ID[:12], Region: o.Region, Size: o.Size, Image: o.Image, UserData: userData, Tags: []string{orderTag(o.ID)},
		Volumes: []string{v.ID},
	})
	cancel()
	if err != nil {
		s.noteCreateDiskErr(ctx, err, []string{v.ID})
		if rerr := s.store.ReturnToStopped(o.ID, s.now()); rerr != nil {
			s.log.ErrorContext(ctx, "start: the order could not be put back to stopped", "order_id", o.ID, "err", rerr)
		}
		why := "DigitalOcean refused to create the server"
		if !createRefused(err) {
			why = "DigitalOcean did not answer whether it created the server; the sweep reports one if it was made"
		}
		return fail(why, err)
	}
	if err := s.store.RecordDroplet(o.AccountID, o.ID, dropletID, s.now()); err != nil {
		s.log.ErrorContext(ctx, "start: the new server could not be recorded; the sweep finds it by its tag", "order_id", o.ID, "droplet", dropletID, "err", err)
	}
	if err := s.store.StartBooting(o.AccountID, o.ID, s.now()); err != nil {
		s.log.ErrorContext(ctx, "start: the order could not move on to booting", "order_id", o.ID, "err", err)
	}
	s.clearProblem(ctx, startFailedKey(o.ID))
	s.log.InfoContext(ctx, "start: the stopped server is being made again from its kept disk", "order_id", o.ID, "droplet", dropletID)
	return nil
}

// restoreRegister is apiRegister for a restarting order, once every check
// of a new server's registration has passed: the install row the order
// kept gets the new server's address and key, and the order is ready. A
// gateway that is not that workspace (another install id or address) is
// refused and the operators told.
func (s *Server) restoreRegister(w http.ResponseWriter, r *http.Request, o *Order, gwURL, gwID string, ip netip.Addr, key string) {
	sealed, err := s.sealer.Seal(o.InstallRow, []byte(key))
	if err != nil {
		panic(err)
	}
	err = s.store.RestartedOrder(o.AccountID, o.ID, o.TokenHash, restoredServer{GatewayID: gwID, URL: gwURL, PinIP: ip.String(), SealedKey: sealed}, s.now())
	switch {
	case errors.Is(err, ErrOrderNotWaiting):
		apiError(w, http.StatusConflict, "that order is not waiting for a server")
		return
	case errors.Is(err, errRestoreMismatch):
		s.log.ErrorContext(r.Context(), "start: the restored server's gateway is not the workspace the order stopped", "order_id", o.ID)
		s.raiseProblem(r.Context(), startFailedKey(o.ID), problemStartFailed, o.TeamID,
			fmt.Sprintf("The started server of order %s answers as another workspace than the one that stopped, so it was not connected. Check it.", o.ID))
		apiError(w, http.StatusConflict, "this gateway is not the workspace this order stopped")
		return
	case err != nil:
		panic(err)
	}
	s.clearProblem(r.Context(), startFailedKey(o.ID))
	s.audit(o.AccountID, "order_restarted", "order "+o.ID+" install "+o.InstallRow)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "registered"})
}

// sweepRestart runs from SweepOrders for a restarting order whose start
// failed (its server stopped setting up, or did not finish in 2 hours):
// the operators have a problem, and once the failed server has been kept
// for reading its log as long as any failed server, it is removed (its DNS
// records, then the droplet by tag) and the order is stopped again, with
// its data disk and address kept. Nothing else is deleted.
func (s *Server) sweepRestart(ctx context.Context, o *Order, retention time.Duration) {
	s.raiseProblem(ctx, startFailedKey(o.ID), problemStartFailed, o.TeamID,
		fmt.Sprintf("A start of the stopped server of order %s did not finish: %s The new server is kept for reading its log; %d hours after it failed it is removed, its data disk kept, and the order is stopped again.",
			o.ID, o.Reason, int(retention.Hours())))
	if o.FailedAt.IsZero() || s.now().Sub(o.FailedAt) < retention {
		return
	}
	dctx, cancel := context.WithTimeout(ctx, doTimeout)
	defer cancel()
	if err := s.dropRecords(dctx, o.ID); err != nil {
		s.logRecordsKept(ctx, o.ID, err)
		return
	}
	if err := s.provision.DO.DeleteDropletsByTag(dctx, orderTag(o.ID)); err != nil {
		s.log.ErrorContext(ctx, "sweep: order: DigitalOcean did not delete the server of a start that failed", "order_id", o.ID, "err", err)
		return
	}
	if err := s.store.ReturnToStopped(o.ID, s.now()); err != nil && !errors.Is(err, ErrNotFound) {
		s.log.ErrorContext(ctx, "sweep: a start that failed could not be put back to stopped", "order_id", o.ID, "err", err)
		return
	}
	s.audit(o.AccountID, "order_start_undone", "order "+o.ID)
	s.log.InfoContext(ctx, "sweep: removed the server of a start that failed; the order is stopped again with its data disk kept", "order_id", o.ID)
}
