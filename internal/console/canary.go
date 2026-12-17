package console

// The canary: a daily test customer. On each server listed in
// canary_installs (a row the owner adds by hand) the console walks a
// customer's path with an app of its own: install it, open it, make it
// team members only and check that a stranger meets the sign-in, let it
// sleep and wake it with a visit, back it up and restore it, and remove it
// with its data. A step that does not go as a customer's would raises one
// console problem for the server (canaryProblem), which Health shows and
// alerts on; a run that goes through clears it.
//
// Hard limits: it makes no servers, domains, payments or mail. It installs
// only the canaryRecipe, under a name it makes (canaryAppPrefix + run id),
// and it removes only apps its own runs recorded (canary_store.go), never
// one found by name. It works with the operator key the console keeps for
// the server, as the console's own work.
// Design: docs/superpowers/specs/2026-12-16-solo-ops-design.md, item 3.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

const (
	// canaryEvery is how often a server gets a run.
	canaryEvery = 24 * time.Hour
	// canaryTick is how often the runner looks for a server that is due.
	canaryTick = 5 * time.Minute
	// canaryRecipe is the catalog's unlisted test page.
	canaryRecipe = "canary"
	// canaryStoppedWithConsole is a run's note when the console stopped
	// during it. Such a run does not count as the day's: the next start
	// runs again.
	canaryStoppedWithConsole = "Stopped with the console."
	// canaryAppPrefix starts the name of every app the canary makes.
	canaryAppPrefix = "canary-"
	// canaryBy is who the gateway records as asking.
	canaryBy = "console:canary"
	// canarySize is the size the app is installed at.
	canarySize = "small"
	// canarySleep is the app's idle time before it sleeps: the shortest
	// the catalog allows.
	canarySleep = "5m"
	// canaryRunningWait bounds an install, and the redeploy that follows
	// a change of who may open the app.
	canaryRunningWait = 12 * time.Minute
	// canarySleepWait bounds the wait for the app to sleep.
	canarySleepWait = 12 * time.Minute
	// canaryWakeWait is the wake budget a visitor is promised.
	canaryWakeWait = 10 * time.Minute
	// canaryBackupWait bounds a backup, and a restore.
	canaryBackupWait = 10 * time.Minute
	// canaryRemoveWait bounds the removal of the app.
	canaryRemoveWait = 5 * time.Minute
	// canaryPoll is how often a wait looks again.
	canaryPoll = 10 * time.Second
	// canaryBodyMax is how much of a page the canary reads.
	canaryBodyMax = 4 << 10
	// canaryRequestsSeen is how many of the server's newest requests are
	// read to find the canary's own.
	canaryRequestsSeen = 50

	// problemCanary is the console problem kind of a run that did not go
	// through; the key names the server (canaryProblemKey).
	problemCanary = "canary_step"
)

// The steps, in order, as runs keep them.
const (
	canaryStepInstall = "install"
	canaryStepOpen    = "open"
	canaryStepDoor    = "members only"
	canaryStepSleep   = "sleep"
	canaryStepWake    = "wake"
	canaryStepBackup  = "backup"
	canaryStepRestore = "restore"
	canaryStepRemove  = "remove"
)

// How a step went.
const (
	canaryPassed  = "passed"
	canaryFailed  = "failed"
	canarySkipped = "skipped"
)

func canaryProblemKey(installRow string) string { return "canary:" + installRow }

// canaryGateway is what a run asks of the server's gateway; the gateway
// client has it. Tests use a fake.
type canaryGateway interface {
	CreateApp(ctx context.Context, in gateway.AppInput) (gateway.App, error)
	QueueInstall(ctx context.Context, in gateway.InstallInput) (gateway.InstallRequest, error)
	ListInstalls(ctx context.Context, limit int) ([]gateway.InstallRequest, error)
	App(ctx context.Context, id string) (gateway.App, error)
	DeleteApp(ctx context.Context, id string) error
	SetAppAccess(ctx context.Context, id string, access *string, members *[]int64) (gateway.AppPatched, error)
	SetAppSleep(ctx context.Context, id, sleep string) error
	BackupStatus(ctx context.Context) (gateway.BackupStatus, error)
}

// canaryAnswer is what a visit to the app got: its status, where a
// redirect sends it, and the start of its page.
type canaryAnswer struct {
	Status   int
	Location string
	Body     string
}

// canaryState is the runner's lock and the outside calls tests replace.
type canaryState struct {
	mu         sync.Mutex // one round at a time
	gatewayFor func(in *Install) (canaryGateway, bool)
	// visit GETs url as a browser would, at ip when it is valid, and
	// follows no redirect.
	visit func(ctx context.Context, ip netip.Addr, url string) (canaryAnswer, error)
	sleep func(ctx context.Context, d time.Duration) error
}

func (s *Server) setupCanary() {
	s.canary = &canaryState{
		gatewayFor: func(in *Install) (canaryGateway, bool) { return s.installClient(in) },
		visit:      s.canaryVisit,
		sleep:      sleepCtx,
	}
}

// RunCanary gives each canary server a run once every canaryEvery, until
// ctx ends. With no canary_installs row it never does anything.
func (s *Server) RunCanary(ctx context.Context) {
	t := time.NewTicker(canaryTick)
	defer t.Stop()
	for {
		s.canaryRound(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// canaryRound runs every server that is due, one after the other.
func (s *Server) canaryRound(ctx context.Context) {
	if !s.canary.mu.TryLock() {
		return
	}
	defer s.canary.mu.Unlock()
	ins, last, err := s.store.canaryInstalls()
	if err != nil {
		slog.ErrorContext(ctx, "could not read the canary's servers", "err", err)
		return
	}
	for i := range ins {
		if ctx.Err() != nil {
			return
		}
		if !last[i].IsZero() && s.now().Sub(last[i]) < canaryEvery {
			continue
		}
		s.canaryRun(ctx, &ins[i])
	}
}

// canaryRun is one run on one server.
func (s *Server) canaryRun(ctx context.Context, in *Install) {
	gw, ok := s.canary.gatewayFor(in)
	if !ok {
		s.raiseProblem(ctx, canaryProblemKey(in.ID), problemCanary, in.TeamID, "The test customer could not open the server's stored operator key.")
		return
	}
	ctx = client.WithOperator(s.asConsole(ctx, *in))
	runID, err := s.store.startCanaryRun(in.ID, s.now())
	if err != nil {
		slog.ErrorContext(ctx, "could not record a canary run", "install_row", in.ID, "err", err)
		return
	}
	r := &canaryRunner{s: s, gw: gw, in: in, runID: runID}
	r.removeLeftovers(ctx)
	failed, detail := r.walk(ctx)
	if ctx.Err() != nil {
		// The console is stopping: no verdict, and the next start's run
		// removes what this one left.
		_ = s.store.finishCanaryRun(runID, s.now(), "", canaryStoppedWithConsole, r.steps)
		return
	}
	if err := s.store.finishCanaryRun(runID, s.now(), failed, detail, r.steps); err != nil {
		slog.ErrorContext(ctx, "could not record a canary run's end", "run", runID, "err", err)
	}
	if failed == "" {
		s.clearProblem(ctx, canaryProblemKey(in.ID))
		return
	}
	s.raiseProblem(ctx, canaryProblemKey(in.ID), problemCanary, in.TeamID,
		fmt.Sprintf("The daily test customer on %s stopped at %s: %s", in.Name, failed, detail))
}

// canaryRunner is one run's state.
type canaryRunner struct {
	s     *Server
	gw    canaryGateway
	in    *Install
	runID int64
	appID string
	steps []canaryStep
	start time.Time // the current step's
}

func (r *canaryRunner) begin() { r.start = r.s.now() }

func (r *canaryRunner) done(name, outcome, note string) {
	r.steps = append(r.steps, canaryStep{Name: name, Outcome: outcome, MS: r.s.now().Sub(r.start).Milliseconds(), Note: note})
}

// walk runs the steps; it returns the step that did not go through and
// why, or "" when all did. The app is removed whatever happened.
func (r *canaryRunner) walk(ctx context.Context) (string, string) {
	failed, detail := r.steps1to7(ctx)
	r.begin()
	if r.appID != "" {
		if !r.remove(ctx, r.appID, r.runID) {
			r.done(canaryStepRemove, canaryFailed, "It was not removed within 5 minutes.")
			if failed == "" {
				failed, detail = canaryStepRemove, "the app was not removed within 5 minutes."
			}
			return failed, detail
		}
		r.done(canaryStepRemove, canaryPassed, "")
	}
	return failed, detail
}

// fail records a failed step and returns it for walk.
func (r *canaryRunner) fail(step, why string) (string, string) {
	r.done(step, canaryFailed, why)
	return step, why
}

func (r *canaryRunner) steps1to7(ctx context.Context) (string, string) {
	// 1. Install.
	r.begin()
	name := canaryAppName(r.runID)
	a, err := r.call(ctx, func(c context.Context) (gateway.App, error) {
		return r.gw.CreateApp(c, gateway.AppInput{Name: name, Recipe: canaryRecipe, Size: canarySize, CreatedBy: canaryBy})
	})
	if err != nil {
		return r.fail(canaryStepInstall, "the server refused the app: "+gatewaySays(err))
	}
	r.appID = a.ID
	if err := r.s.store.setCanaryApp(r.runID, a.ID, name); err != nil {
		return r.fail(canaryStepInstall, "the run could not be recorded.")
	}
	if _, err := r.queue(ctx, gateway.InstallInput{Kind: "recipe", Action: "add", App: a.ID, RequestedBy: canaryBy}); err != nil {
		return r.fail(canaryStepInstall, "the server did not queue the install: "+gatewaySays(err))
	}
	if a, err = r.waitState(ctx, canaryRunningWait, "running"); err != nil {
		return r.fail(canaryStepInstall, err.Error())
	}
	r.done(canaryStepInstall, canaryPassed, "")

	// 2. Open.
	r.begin()
	urls := a.URLs()
	if len(urls) == 0 {
		return r.fail(canaryStepOpen, "the app has no public address.")
	}
	page := urls[0]
	token, err := r.openPage(ctx, page, canaryRunningWait)
	if err != nil {
		return r.fail(canaryStepOpen, err.Error())
	}
	r.done(canaryStepOpen, canaryPassed, "")

	// 3. Members only: a stranger meets the sign-in and nothing of the
	// page; then open to anyone again for the visits below.
	r.begin()
	if why := r.membersOnly(ctx, page, token); why != "" {
		return r.fail(canaryStepDoor, why)
	}
	r.done(canaryStepDoor, canaryPassed, "")

	// 4. Sleep.
	r.begin()
	if err := r.callErr(ctx, func(c context.Context) error { return r.gw.SetAppSleep(c, r.appID, canarySleep) }); err != nil {
		return r.fail(canaryStepSleep, "the server did not take the sleep setting: "+gatewaySays(err))
	}
	if _, err := r.waitState(ctx, canarySleepWait, "sleeping"); err != nil {
		return r.fail(canaryStepSleep, err.Error())
	}
	r.done(canaryStepSleep, canaryPassed, "")

	// 5. Wake: one visitor's request brings it back within the budget.
	r.begin()
	if got, err := r.openPage(ctx, page, canaryWakeWait); err != nil {
		return r.fail(canaryStepWake, err.Error())
	} else if got != token {
		return r.fail(canaryStepWake, "it woke with another page than it slept with.")
	}
	r.done(canaryStepWake, canaryPassed, "")

	// 6 and 7. Back up, restore, and find the same page.
	return r.backupAndRestore(ctx, page, token)
}

// call runs f with a gateway time limit.
func (r *canaryRunner) call(ctx context.Context, f func(context.Context) (gateway.App, error)) (gateway.App, error) {
	c, cancel := context.WithTimeout(ctx, 3*gatewayTimeout)
	defer cancel()
	return f(c)
}

func (r *canaryRunner) callErr(ctx context.Context, f func(context.Context) error) error {
	c, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	return f(c)
}

func (r *canaryRunner) queue(ctx context.Context, in gateway.InstallInput) (gateway.InstallRequest, error) {
	c, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	return r.gw.QueueInstall(c, in)
}

// waitState waits up to d for the app to be in state; an app that failed
// ends the wait at once.
func (r *canaryRunner) waitState(ctx context.Context, d time.Duration, state string) (gateway.App, error) {
	by := r.s.now().Add(d)
	var a gateway.App
	for {
		cur, err := r.call(ctx, func(c context.Context) (gateway.App, error) { return r.gw.App(c, r.appID) })
		if err == nil {
			a = cur
			switch {
			case a.State == state:
				return a, nil
			case a.State == "failed":
				return a, errors.New("the app failed: " + sentence(shorten(a.Message)))
			}
		}
		if !r.s.now().Before(by) || r.s.canary.sleep(ctx, canaryPoll) != nil {
			return a, fmt.Errorf("it was not %s within %d minutes (it was %s).", stateWords(state), int(d.Minutes()), stateWords(a.State))
		}
	}
}

// openPage visits page until it answers 200 with the test page's token,
// up to d, and returns the token.
func (r *canaryRunner) openPage(ctx context.Context, page string, d time.Duration) (string, error) {
	by := r.s.now().Add(d)
	last := "no answer"
	for {
		ans, err := r.visit(ctx, page)
		switch {
		case err != nil:
			last = "no answer"
		case ans.Status == http.StatusOK && canaryToken(ans.Body) != "":
			return canaryToken(ans.Body), nil
		default:
			last = "HTTP " + strconv.Itoa(ans.Status)
		}
		if !r.s.now().Before(by) || r.s.canary.sleep(ctx, canaryPoll) != nil {
			return "", fmt.Errorf("its page did not open within %d minutes (last: %s).", int(d.Minutes()), last)
		}
	}
}

func (r *canaryRunner) visit(ctx context.Context, page string) (canaryAnswer, error) {
	ip, _ := netip.ParseAddr(r.in.PinIP)
	c, cancel := context.WithTimeout(ctx, 2*gatewayTimeout)
	defer cancel()
	return r.s.canary.visit(c, ip, page)
}

// canaryToken is the test page's token: its whole body, 32 hex digits, or
// "" for any other page.
func canaryToken(body string) string {
	t := strings.TrimSpace(body)
	if len(t) != 32 || strings.Trim(t, "0123456789abcdef") != "" {
		return ""
	}
	return t
}

// membersOnly makes the app team members only, checks what a stranger
// gets, and opens it to anyone again. It returns why it did not go
// through, or "".
func (r *canaryRunner) membersOnly(ctx context.Context, page, token string) string {
	set := func(access string) error {
		return r.callErr(ctx, func(c context.Context) error {
			_, err := r.gw.SetAppAccess(c, r.appID, &access, nil)
			return err
		})
	}
	if err := set(model.AccessMembers); err != nil {
		return "the server did not take members only: " + gatewaySays(err)
	}
	u, err := url.Parse(page)
	if err != nil {
		return "its address cannot be read."
	}
	// The server applies the change by rolling the app out again, so for
	// a while the old setting still answers with the page. That is only
	// a leak if it still does once the wait is over.
	by := r.s.now().Add(canaryRunningWait)
	last, open := "no answer", false
	for {
		ans, err := r.visit(ctx, page)
		if err == nil {
			if doorStart(ans, u.Host) && !strings.Contains(ans.Body, token) {
				break
			}
			open = strings.Contains(ans.Body, token)
			last = "HTTP " + strconv.Itoa(ans.Status)
		}
		if !r.s.now().Before(by) || r.s.canary.sleep(ctx, canaryPoll) != nil {
			mins := int(canaryRunningWait.Minutes())
			if open {
				return fmt.Sprintf("a stranger still saw the app's page %d minutes after it was set to members only.", mins)
			}
			return fmt.Sprintf("a stranger was not sent to sign in within %d minutes (last: %s).", mins, last)
		}
	}
	if err := set(model.AccessAnyone); err != nil {
		return "the server did not open the app to anyone again: " + gatewaySays(err)
	}
	if _, err := r.openPage(ctx, page, canaryRunningWait); err != nil {
		return "after opening it to anyone again, " + err.Error()
	}
	return ""
}

// doorStart reports whether ans is the front door sending a browser to
// sign in: a redirect to the app's own host at the door's start path.
func doorStart(ans canaryAnswer, host string) bool {
	if ans.Status != http.StatusFound {
		return false
	}
	loc, err := url.Parse(ans.Location)
	if err != nil {
		return false
	}
	return (loc.Host == "" || strings.EqualFold(loc.Host, host)) && loc.Path == model.DoorPrefix+"start"
}

// backupAndRestore backs the app up, restores that backup, and opens the
// page again. A server with no backup place set skips both.
func (r *canaryRunner) backupAndRestore(ctx context.Context, page, token string) (string, string) {
	r.begin()
	item := "app:" + r.appID
	st, err := r.backupStatus(ctx)
	if err != nil {
		return r.fail(canaryStepBackup, "the server's backups could not be read: "+gatewaySays(err))
	}
	if !st.Configured {
		r.done(canaryStepBackup, canarySkipped, "The server has no backup place set.")
		r.done(canaryStepRestore, canarySkipped, "The server has no backup place set.")
		return "", ""
	}
	q, err := r.queue(ctx, gateway.InstallInput{Kind: "backup", Action: "now", Set: map[string]string{"item": item}, RequestedBy: canaryBy})
	if err != nil {
		return r.fail(canaryStepBackup, "the server did not queue the backup: "+gatewaySays(err))
	}
	if why := r.waitRequest(ctx, q.ID); why != "" {
		return r.fail(canaryStepBackup, why)
	}
	if st, err = r.backupStatus(ctx); err != nil {
		return r.fail(canaryStepBackup, "the server's backups could not be read: "+gatewaySays(err))
	}
	snap := ""
	for _, it := range st.Items {
		if it.ID == item && !it.LastTry.Before(r.start) && it.LastSnapshot != "" {
			snap = it.LastSnapshot
		}
	}
	if snap == "" {
		return r.fail(canaryStepBackup, "the backup finished but the server lists no new copy of the app.")
	}
	r.done(canaryStepBackup, canaryPassed, "")

	r.begin()
	q, err = r.queue(ctx, gateway.InstallInput{Kind: "backup", Action: backupRestoreAction, Set: map[string]string{"item": item, "snapshot": snap}, RequestedBy: canaryBy})
	if err != nil {
		return r.fail(canaryStepRestore, "the server did not queue the restore: "+gatewaySays(err))
	}
	if why := r.waitRequest(ctx, q.ID); why != "" {
		return r.fail(canaryStepRestore, why)
	}
	if got, err := r.openPage(ctx, page, canaryRunningWait); err != nil {
		return r.fail(canaryStepRestore, "after the restore, "+err.Error())
	} else if got != token {
		return r.fail(canaryStepRestore, "after the restore the app shows another page than it was backed up with.")
	}
	r.done(canaryStepRestore, canaryPassed, "")
	return "", ""
}

func (r *canaryRunner) backupStatus(ctx context.Context) (gateway.BackupStatus, error) {
	c, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	return r.gw.BackupStatus(c)
}

// waitRequest waits up to canaryBackupWait for a queued request to end.
// It returns why it did not end well, or "".
func (r *canaryRunner) waitRequest(ctx context.Context, id string) string {
	by := r.s.now().Add(canaryBackupWait)
	for {
		c, cancel := context.WithTimeout(ctx, gatewayTimeout)
		reqs, err := r.gw.ListInstalls(c, canaryRequestsSeen)
		cancel()
		if err == nil {
			for _, q := range reqs {
				if q.ID != id {
					continue
				}
				switch q.State {
				case "done":
					return ""
				case "failed":
					return "the server could not do it: " + sentence(shorten(q.Message))
				}
			}
		}
		if !r.s.now().Before(by) || r.s.canary.sleep(ctx, canaryPoll) != nil {
			return fmt.Sprintf("it did not finish within %d minutes.", int(canaryBackupWait.Minutes()))
		}
	}
}

// removeLeftovers removes the apps earlier runs on this server made and
// did not see removed (a console that stopped mid-run, say).
func (r *canaryRunner) removeLeftovers(ctx context.Context) {
	left, err := r.s.store.canaryLeftovers(r.in.ID)
	if err != nil {
		slog.ErrorContext(ctx, "could not read the canary's leftovers", "install_row", r.in.ID, "err", err)
		return
	}
	for _, a := range left {
		if a.RunID == r.runID {
			continue
		}
		r.remove(ctx, a.AppID, a.RunID)
	}
}

// canaryAppName is the name of the app run id makes.
func canaryAppName(id int64) string { return canaryAppPrefix + strconv.FormatInt(id, 10) }

// remove removes one app the canary made, with its data, and records it
// gone. It reports whether it is gone.
func (r *canaryRunner) remove(ctx context.Context, appID string, runID int64) bool {
	// Only an app of the canary's recipe, under the name its run gave
	// it: a record that somehow
	// names another app is left alone, and forgotten.
	a, err := r.call(ctx, func(c context.Context) (gateway.App, error) { return r.gw.App(c, appID) })
	switch {
	case client.StatusCode(err) == http.StatusNotFound:
		_ = r.s.store.canaryAppGone(runID)
		return true
	case err != nil:
		return false
	case a.Recipe != canaryRecipe || a.Name != canaryAppName(runID):
		slog.ErrorContext(ctx, "a canary record names an app that is not the canary's; left alone", "install_row", r.in.ID, "app", appID)
		_ = r.s.store.canaryAppGone(runID)
		return true
	}
	if !removeAppWithData(ctx, r.gw, appID, canaryBy, canaryRemoveWait, r.s.now, r.s.canary.sleep, canaryPoll) {
		return false
	}
	_ = r.s.store.canaryAppGone(runID)
	return true
}

// canaryVisit GETs url as a browser would, connecting to ip when it is
// valid (an ordered server's address) and through DNS otherwise. It
// follows no redirect and reads at most canaryBodyMax of the page.
func (s *Server) canaryVisit(ctx context.Context, ip netip.Addr, u string) (canaryAnswer, error) {
	var c *http.Client
	if ip.IsValid() {
		c = s.pinnedHTTP(ip)
		// Its transport is this visit's own: nothing is left open.
		defer c.CloseIdleConnections()
	} else {
		cp := *s.gatewayHTTP
		c = &cp
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return canaryAnswer{}, err
	}
	req.Header.Set("Accept", "text/html")
	req.Header.Set("User-Agent", "hatchyard-console-canary")
	resp, err := c.Do(req)
	if err != nil {
		return canaryAnswer{}, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, canaryBodyMax))
	return canaryAnswer{Status: resp.StatusCode, Location: resp.Header.Get("Location"), Body: string(b)}, nil
}
