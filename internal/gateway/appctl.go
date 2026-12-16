package gateway

// Restart, stop and start of one app, asked for by a person (the console,
// through POST /api/apps/{id}/restart, /stop and /start, operator keys
// only) or by an AI (the apps.restart, apps.stop and apps.start tools).
//
//   - Restart replaces the app's pods: each Deployment's pod template gets
//     a new restart annotation, and each Argo Rollout (an app that
//     upgrades blue/green) gets spec.restartAt. A Deployment with the
//     default rolling update starts the new pod before the old one goes;
//     an app with a volume (strategy Recreate, its volume mounts on one pod
//     at a time) stops the old pod first. The app stays running.
//   - Stop reuses the sleep machinery (sleep.go): the record goes to
//     stopped first, with the replicas of each workload; then its
//     addresses go to the waker; then its workloads are scaled to 0. Unlike
//     a sleeping app, a visit never starts it: the waker answers a calm
//     page that says it is stopped. The sleeper and the health check leave
//     it alone, its tools answer that it is stopped, its room on the server
//     stays counted (room.go) so a start always fits, and its backups go
//     on (a scheduled round skips a database dump that needs its pod; a
//     backup request, a restore and the backup before a remove start that
//     database for the work only: the sleeper leaves the app's workloads
//     alone while such a request runs).
//   - Start brings a stopped app back the way a visit wakes a sleeping
//     one: the record goes to starting (with a sleep record in the waking
//     phase), its workloads go back to their replicas, and once every one
//     is ready it runs again and the waker lets go of its addresses.
//     Meanwhile a visitor gets the usual starting page. A change saved
//     while it was stopped (its domains, or a deploy refused with
//     app_stopped) is deployed then: the gateway queues that deploy.
//
// A stop, a start and a restart are refused while a request works on the
// app or a backup runs (busy): a restore or a dump may have started a
// stopped app's database for itself. A stop and the queueing of a request
// take the same lock (ctlMu), so neither slips in between the other's
// check and its change.
//
// While the workspace is held (hold.go), a start and a restart are
// refused (workspace_held); a stop is not.
//
// A sleeping app may be stopped (it becomes stopped) but not restarted:
// it starts fresh on its next visit anyway. An app that waits for its
// setup (needs-setup) may be stopped too: its start brings it back to
// needs-setup, with the message it had, once its workloads are ready. Stopping an app other running
// apps take values from (wires) is refused with the names of those apps.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
)

// The reasons of the app control refusals (409, "reason"; client.Reason).
const (
	// ReasonBlockInUse: other apps use the one to stop. The answer names
	// them in "used_by".
	ReasonBlockInUse = "block_in_use"
	// ReasonNotRunning: a stop or a restart of an app that is not running.
	ReasonNotRunning = "not_running"
	// ReasonNotStopped: a start of an app that is neither stopped nor
	// running (being installed, failed, removed).
	ReasonNotStopped = "not_stopped"
	// ReasonBusy: an install, upgrade, remove or backup is running; the
	// app may be stopped or restarted once it is done.
	ReasonBusy = "busy"
	// ReasonCannotStop: an app built from source (a template install),
	// which ArgoCD keeps running.
	ReasonCannotStop = "cannot_stop"
	// ReasonAppStopped: installer work that would start a stopped app
	// (an install again, an upgrade, a publish); start it first.
	ReasonAppStopped = "app_stopped"
)

// Stopped app wording, kept here so the waker, the tools and the tests
// say the same thing.
const (
	stoppedMessage  = "Stopped. Start it to bring it back."
	startingMessage = "Starting."
	// StoppedPageText is what a visitor of a stopped app reads.
	StoppedPageText = "This app is stopped. A team admin can start it."
)

// usingStates are the states of an app that runs, or is about to: an app
// in one of them that takes a value from another app uses it.
var usingStates = map[string]bool{"installing": true, "running": true, "needs-setup": true, "sleeping": true, "starting": true}

// appControlOff refuses an app control when the gateway cannot change the
// cluster's workloads (the sleep machinery is off).
func (g *Gateway) appControlOff(what string) error {
	if g.sleepOn() {
		return nil
	}
	if g.ipMode() {
		return refuse(http.StatusConflict, "%s apps is not available on a server reached by its IP address.", what)
	}
	return refuse(http.StatusConflict, "%s apps is not available here: this gateway does not manage the server's workloads.", what)
}

// appUsers names the other apps, running or about to, that take a value
// from a (its wires), sorted.
func (g *Gateway) appUsers(a App) ([]string, error) {
	all, err := g.store.ListApps()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, o := range all {
		if o.ID == a.ID || !usingStates[o.State] {
			continue
		}
		if slices.ContainsFunc(o.Wires, func(w AppWire) bool { return w.From == a.ID }) {
			out = append(out, o.Name)
		}
	}
	sort.Strings(out)
	return slices.Compact(out), nil
}

// appBusy refuses when a request works on the app, or a backup runs.
func (g *Gateway) appBusy(a App, what string) error {
	active, backups, err := g.store.ActiveRequests()
	if err != nil {
		return fmt.Errorf("the install queue could not be read: %w", err)
	}
	switch {
	case active[a.ID]:
		return refuseFor(ReasonBusy, http.StatusConflict, "%s has an install, upgrade or remove running. %s it once that is done.", a.Name, what)
	case backups:
		return refuseFor(ReasonBusy, http.StatusConflict, "A backup is running on this server. %s %s in a few minutes, once it is done.", what, a.Name)
	}
	return nil
}

// appControlAudit records one app control.
func (g *Gateway) appControlAudit(ctx context.Context, keyName, tool string, a App, err error) {
	args := fmt.Sprintf(`{"app":%q,"name":%q}`, a.ID, a.Name)
	if err != nil {
		g.audit(ctx, keyName, tool, args, StatusRefused, err.Error())
		return
	}
	g.audit(ctx, keyName, tool, args, StatusOK, "")
}

// RestartApp replaces the pods of a running app, one rollout at a time;
// the app stays running.
func (g *Gateway) RestartApp(ctx context.Context, keyName, id string) error {
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return err
	}
	err = g.restartApp(ctx, a)
	g.appControlAudit(ctx, keyName, "apps.restart", a, err)
	if err == nil {
		g.appLog(g.sleepLog(), "restart", a).InfoContext(ctx, "restart: restarting an app", "by", keyName)
	}
	return err
}

func (g *Gateway) restartApp(ctx context.Context, a App) error {
	if err := g.appControlOff("Restarting"); err != nil {
		return err
	}
	g.ctlMu.Lock()
	defer g.ctlMu.Unlock()
	if err := g.refuseHeld(); err != nil {
		return err
	}
	switch {
	case a.State == "starting":
		return refuseFor(ReasonNotRunning, http.StatusConflict, "%s is starting, so there is nothing to restart yet.", a.Name)
	case a.State == "sleeping":
		return refuseFor(ReasonNotRunning, http.StatusConflict, "%s is asleep, so there is nothing to restart: it starts fresh on its next visit.", a.Name)
	case a.State == "stopped":
		return refuseFor(ReasonNotRunning, http.StatusConflict, "%s is stopped, so there is nothing to restart. Start it instead.", a.Name)
	case (a.State != "running" && a.State != "needs-setup") || a.Asleep != nil || !a.Placed:
		return refuseFor(ReasonNotRunning, http.StatusConflict, "%s is %s, not running, so there is nothing to restart.", a.Name, a.State)
	}
	if err := g.appBusy(a, "Restart"); err != nil {
		return err
	}
	s := &g.sleep
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.opts.Cluster
	ws, err := c.Workloads(ctx, a.Namespace, a.ID)
	if err != nil {
		return fmt.Errorf("the app's workloads could not be read: %w", err)
	}
	// Its new pods take the settings written before the restart (env.go);
	// read now, so a version the agent writes meanwhile is not counted.
	written := g.envWrittenNow(ctx, a)
	var errs []error
	restarted := 0
	for _, w := range ws {
		if w.Replicas == 0 || (w.Kind != "Deployment" && w.Kind != "Rollout") {
			continue
		}
		if err := c.Restart(ctx, a.Namespace, a.ID, w.Kind, w.Name); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", w.Key(), err))
			continue
		}
		restarted++
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s could not be restarted: %w", a.Name, errors.Join(errs...))
	}
	if restarted == 0 {
		return refuseFor(ReasonNotRunning, http.StatusConflict, "%s has nothing running to restart.", a.Name)
	}
	g.noteRestart(ctx, a, written)
	return nil
}

// StopApp stops a running or sleeping app until a start: its workloads go
// to 0 and its addresses answer that it is stopped.
func (g *Gateway) StopApp(ctx context.Context, keyName, id string) error {
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return err
	}
	err = g.stopApp(ctx, keyName, a)
	g.appControlAudit(ctx, keyName, "apps.stop", a, err)
	if err == nil {
		g.appLog(g.sleepLog(), "stop", a).InfoContext(ctx, "stop: stopped an app", "by", keyName)
	}
	return err
}

func (g *Gateway) stopApp(ctx context.Context, keyName string, a App) error {
	if err := g.appControlOff("Stopping"); err != nil {
		return err
	}
	// The busy check below and the stop are one step against a request
	// being queued (queueInstall holds the same lock).
	g.ctlMu.Lock()
	defer g.ctlMu.Unlock()
	switch {
	case a.State == "stopped":
		return refuseFor(ReasonNotRunning, http.StatusConflict, "%s is already stopped.", a.Name)
	case a.State != "running" && a.State != "needs-setup" && a.State != "sleeping" && a.State != "starting":
		return refuseFor(ReasonNotRunning, http.StatusConflict, "%s is %s, not running, so there is nothing to stop.", a.Name, a.State)
	case a.Template != "":
		return refuseFor(ReasonCannotStop, http.StatusConflict, "%s is built from source, and such apps are kept running by their deploy tool, so it cannot be stopped. Remove it if you no longer need it.", a.Name)
	}
	users, err := g.appUsers(a)
	if err != nil {
		return fmt.Errorf("the apps could not be read: %w", err)
	}
	if len(users) > 0 {
		return &queueError{status: http.StatusConflict, reason: ReasonBlockInUse, usedBy: users,
			msg: fmt.Sprintf("%s is in use by %s, which would stop working. Stop %s first.", a.Name, strings.Join(users, ", "), andList(users))}
	}
	if err := g.appBusy(a, "Stop"); err != nil {
		return err
	}
	s := &g.sleep
	s.mu.Lock()
	defer s.mu.Unlock()
	c, log := s.opts.Cluster, g.sleepLog()
	ws, err := c.Workloads(ctx, a.Namespace, a.ID)
	if err != nil {
		return fmt.Errorf("the app's workloads could not be read: %w", err)
	}
	now := g.now().UTC()
	a, err = g.store.UpdateApp(a.ID, func(x *App) error {
		if x.Stopped != nil || (x.State != "running" && x.State != "needs-setup" && !withSleepRecord(x.State)) {
			return errSleepSkip
		}
		resume, resumeMsg := "", ""
		switch {
		case x.State == "needs-setup":
			resume, resumeMsg = x.State, x.Message
		case x.Asleep != nil:
			// Stopped again while it was starting: it still goes back
			// to the state it was first stopped in.
			resume, resumeMsg = x.Asleep.Resume, x.Asleep.ResumeMessage
		}
		replicas := map[string]int32{}
		for _, w := range ws {
			n := w.Replicas
			// A sleeping (or waking, or starting) app's workloads may be
			// at 0 now: its sleep record knows what they ran with.
			if x.Asleep != nil {
				if r, ok := x.Asleep.Replicas[w.Key()]; ok && r > n {
					n = r
				}
			}
			replicas[w.Key()] = n
		}
		x.State, x.Message = "stopped", stoppedMessage
		x.Stopped = &AppStopped{Since: now, By: keyName, Replicas: replicas, Resume: resume, ResumeMessage: resumeMsg}
		if x.Asleep != nil {
			// Stopped again while it was starting: the change it was to
			// deploy still waits.
			x.Stopped.DeployBy = x.Asleep.DeployAfter
		}
		x.Asleep = nil
		x.UpdatedAt = now
		return nil
	})
	if err != nil {
		if errors.Is(err, errSleepSkip) {
			return refuseFor(ReasonNotRunning, http.StatusConflict, "%s changed while it was being stopped; look at it again and try once more.", a.Name)
		}
		return err
	}
	g.forgetWake(a.ID)
	// A setup page open on it would only show an error now.
	g.EndSetupSessions(ctx, a.ID, "the app is stopped")
	if err := g.applyWaker(ctx); err != nil {
		// Its addresses answer nothing until the next reconcile puts them
		// on the waker; it is stopped all the same.
		g.appLog(log, "stop", a).WarnContext(ctx, "stop: the waker could not take the stopped app's addresses yet; trying again next minute", "err", err.Error())
	}
	for _, w := range ws {
		if w.Replicas == 0 {
			continue
		}
		if err := c.Scale(ctx, a.Namespace, a.ID, w.Kind, w.Name, 0); err != nil {
			g.appLog(log, "stop", a).ErrorContext(ctx, "stop: could not stop a workload; trying again next minute", "workload", w.Key(), "err", err.Error())
		}
	}
	g.refreshWakerTable()
	return nil
}

// andList is names as "a", "a and b" or "a, b and c": the apps to stop
// first.
func andList(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// StartApp starts a stopped app again. It is a no-op for an app that runs
// (or sleeps, or starts already, or waits for its setup).
func (g *Gateway) StartApp(ctx context.Context, keyName, id string) error {
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return err
	}
	started, err := g.startApp(ctx, a)
	if err != nil || started {
		g.appControlAudit(ctx, keyName, "apps.start", a, err)
	}
	if started {
		g.appLog(g.sleepLog(), "start", a).InfoContext(ctx, "start: starting a stopped app", "by", keyName)
	}
	return err
}

// startApp reports whether it started the app.
func (g *Gateway) startApp(ctx context.Context, a App) (bool, error) {
	// Checked first (and again under ctlMu): while the workspace is held,
	// no start, not even a no-op one, is answered as if it could work.
	if err := g.refuseHeld(); err != nil {
		return false, err
	}
	switch {
	case a.State == "running" || a.State == "sleeping" || a.State == "starting" || a.State == "needs-setup":
		return false, nil
	case a.State != "stopped" || a.Stopped == nil:
		return false, refuseFor(ReasonNotStopped, http.StatusConflict, "%s is %s, not stopped, so there is nothing to start.", a.Name, a.State)
	}
	if err := g.appControlOff("Starting"); err != nil {
		return false, err
	}
	g.ctlMu.Lock()
	defer g.ctlMu.Unlock()
	if err := g.refuseHeld(); err != nil {
		return false, err
	}
	// A restore or a dump may have started the app's database for itself
	// (cli/agent_sleep.go), and stops it again when it is done: a start
	// now would race it.
	if err := g.appBusy(a, "Start"); err != nil {
		return false, err
	}
	s := &g.sleep
	s.mu.Lock()
	defer s.mu.Unlock()
	now := g.now().UTC()
	a, err := g.store.UpdateApp(a.ID, func(x *App) error {
		if x.State != "stopped" || x.Stopped == nil {
			return errSleepSkip
		}
		// Started the way a visit wakes a sleeping app: the wake watch
		// takes it to running once every workload is ready.
		x.Asleep = &AppAsleep{Phase: phaseWaking, Since: now, WakeStarted: now, Replicas: maps.Clone(x.Stopped.Replicas),
			DeployAfter: x.Stopped.DeployBy, Resume: x.Stopped.Resume, ResumeMessage: x.Stopped.ResumeMessage}
		if x.Asleep.Replicas == nil {
			x.Asleep.Replicas = map[string]int32{}
		}
		x.State, x.Message, x.Stopped = "starting", startingMessage, nil
		x.LastRequest = now
		x.UpdatedAt = now
		return nil
	})
	if errors.Is(err, errSleepSkip) {
		return false, nil // started or changed meanwhile
	}
	if err != nil {
		return false, err
	}
	s.seen[a.ID] = now
	g.scaleUpLocked(ctx, a)
	g.watchWakeLocked(a.ID)
	g.refreshWakerTable()
	return true, nil
}

// markDeployPending records that a deploy of a stopped app waits for its
// start, asked for by keyName. It reports whether the app is still
// stopped. Holds ctlMu (queueRecipe).
func (g *Gateway) markDeployPending(id, keyName string) bool {
	_, err := g.store.UpdateApp(id, func(x *App) error {
		if x.Stopped == nil {
			return errSleepSkip
		}
		if x.Stopped.DeployBy == "" {
			x.Stopped.DeployBy = keyName
		}
		return nil
	})
	return err == nil
}

// deployAfterStart queues the deploy of a change saved while the app was
// stopped, once its start brought it back, as the key that asked for the
// change. A failure is logged and audited: the change is saved, and any
// later deploy (an upgrade) applies it.
func (g *Gateway) deployAfterStart(ctx context.Context, a App, keyName string) {
	_, err := g.queueInstall(ctx, keyName, InstallInput{Kind: "recipe", Action: "upgrade", App: a.ID,
		RequestedBy: "the start of " + a.Name + ", for a change saved while it was stopped"}, nil)
	if err != nil {
		g.audit(ctx, keyName, "apps.start", fmt.Sprintf(`{"app":%q,"name":%q,"deploy":true}`, a.ID, a.Name), StatusRefused, err.Error())
		g.appLog(g.sleepLog(), "start", a).WarnContext(ctx, "start: the app runs again, but the deploy of the change saved while it was stopped could not be queued; upgrade it to apply that change", "err", err.Error())
		return
	}
	g.appLog(g.sleepLog(), "start", a).InfoContext(ctx, "start: queued the deploy of a change saved while the app was stopped")
}

func (g *Gateway) apiRestartApp(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	if err := g.RestartApp(r.Context(), key.Name, r.PathValue("id")); err != nil {
		writeAppControlError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (g *Gateway) apiStopApp(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	if err := g.StopApp(r.Context(), key.Name, r.PathValue("id")); err != nil {
		writeAppControlError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (g *Gateway) apiStartApp(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	if err := g.StartApp(r.Context(), key.Name, r.PathValue("id")); err != nil {
		writeAppControlError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// writeAppControlError is writeQueueError, with any other error (the
// cluster could not be read or changed) as a 500 that says to try again.
func writeAppControlError(w http.ResponseWriter, err error) {
	var qe *queueError
	if errors.As(err, &qe) {
		writeQueueError(w, err)
		return
	}
	writeError(w, http.StatusInternalServerError, sentenceOf(err)+" Try again in a minute.")
}
