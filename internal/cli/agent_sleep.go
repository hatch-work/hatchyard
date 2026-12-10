package cli

// Sleeping apps on the agent's side. The gateway stops an app nobody uses
// (internal/gateway/sleep.go); before the agent works on one, it asks the
// gateway to start it again and waits until it runs:
//
//   - an add, upgrade or remove backs the app up first, and a database
//     dump needs the database running. When the app will not start the
//     run goes ahead anyway: a deploy starts its workloads itself, and a
//     backup that cannot be made says so;
//   - a backup round wakes an app only when it has changed since its last
//     good backup (agent_backup.go): an app that sleeps for weeks is not
//     woken every hour for nothing;
//   - an app a person stopped (gateway/appctl.go) is never started: its
//     files and a dump from the shared database instance are backed up as
//     usual, and a scheduled dump that runs in its own pod is skipped
//     until it starts again. Under a gateway request (a backup asked for
//     now, a restore, the backup before a remove) that database alone is
//     started for the work and stopped again after (startStoppedFor); run
//     by hand on the box, that work is refused.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/backup"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

func (c backupClients) App(ctx context.Context, id string) (gateway.App, error) {
	return c.op.App(ctx, id)
}
func (c backupClients) WakeApp(ctx context.Context, id string) error {
	return c.op.WakeApp(ctx, id)
}

// itemApp is the app id of an app's backup item ("app:<id>" or
// "app:<id>/<alias>"), or "".
func itemApp(itemID string) string {
	rest, ok := strings.CutPrefix(itemID, "app:")
	if !ok {
		return ""
	}
	id, _, _ := strings.Cut(rest, "/")
	return id
}

// sleepAwareRound makes a scheduled backup round mind sleeping apps. A
// database dump needs the database running: an item of a sleeping app is
// skipped when nobody used the app since its last good backup (nothing
// can have changed), and the app is started first otherwise. Volumes are
// copied by a pod of their own, so file items never need the app.
func (e *backupEnv) sleepAwareRound(log func(string)) {
	w, ok := e.gw.(appWaker)
	if !ok {
		return
	}
	asleep, stopped := map[string]gateway.App{}, map[string]gateway.App{}
	listed := false
	e.runner.Before = func(ctx context.Context, it backup.Item, lastGood time.Time) bool {
		id := itemApp(it.ID)
		if id == "" || it.Kind != backup.KindHook {
			return false
		}
		if !listed {
			listed = true
			if apps, err := e.gw.ListApps(ctx); err == nil {
				for _, a := range apps {
					switch a.State {
					case "sleeping":
						asleep[a.ID] = a
					case "stopped":
						stopped[a.ID] = a
					}
				}
			}
		}
		if a, ok := stopped[id]; ok {
			// A person stopped it: it is never started for a backup. A
			// dump from the shared database instance works without it;
			// one that runs in the app's own pod cannot, and nothing can
			// have changed since it stopped.
			if it.Namespace == shareddb.Namespace {
				return false
			}
			if !lastGood.IsZero() && !lastGood.Before(a.StoppedAt) {
				log(fmt.Sprintf("Skipped %s: %s is stopped, and its last backup is from after it stopped.", it.Title, a.Name))
			} else {
				log(fmt.Sprintf("Skipped %s: %s is stopped, and its database dump needs it running. Start it to back up its database again.", it.Title, a.Name))
			}
			return true
		}
		a, ok := asleep[id]
		if !ok {
			return false
		}
		if !lastGood.IsZero() && !a.LastRequest.After(lastGood) {
			log(fmt.Sprintf("Skipped %s: %s sleeps, and nobody used it since its last backup.", it.Title, a.Name))
			return true
		}
		if err := wakeApp(ctx, w, id, log); err != nil {
			log("Note: " + err.Error() + "; backing it up anyway.")
		}
		delete(asleep, id) // awake now: its other items go as usual
		return false
	}
}

// wakeItemApp starts the app of a backup item first when it sleeps, for a
// backup or a restore asked for by a person.
func (e *backupEnv) wakeItemApp(ctx context.Context, itemID string, log func(string)) {
	w, ok := e.gw.(appWaker)
	id := itemApp(itemID)
	if !ok || id == "" {
		return
	}
	if err := wakeApp(ctx, w, id, log); err != nil {
		log("Note: " + err.Error() + "; going ahead.")
	}
}

// appWaker is what waking needs from the gateway: the operator key's
// client has it.
type appWaker interface {
	App(ctx context.Context, id string) (gateway.App, error)
	WakeApp(ctx context.Context, id string) error
}

// wakeTimeout bounds a wait for an app to start; wakePoll is how often it
// looks.
var (
	wakeTimeout = 10 * time.Minute
	wakePoll    = 3 * time.Second
)

// newAppWaker is the agent's client to the gateway, as a variable for
// tests.
var newAppWaker = func(url, key string) appWaker { return client.New(url, key) }

// wakeApp starts a sleeping app and waits until it runs. An app that does
// not sleep returns at once, and so does one the gateway cannot tell
// about: the work goes on as before sleeping apps existed.
func wakeApp(ctx context.Context, w appWaker, id string, log func(string)) error {
	a, err := w.App(ctx, id)
	if err != nil || a.State != "sleeping" {
		return nil
	}
	log(fmt.Sprintf("%s is asleep; starting it first.", a.Name))
	if err := w.WakeApp(ctx, id); err != nil {
		return fmt.Errorf("could not start %s: %v", a.Name, err)
	}
	ctx, cancel := context.WithTimeout(ctx, wakeTimeout)
	defer cancel()
	t := time.NewTicker(wakePoll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not start within %s", a.Name, wakeTimeout)
		case <-t.C:
		}
		a, err = w.App(ctx, id)
		if err != nil {
			continue
		}
		switch a.State {
		case "sleeping":
		case "running":
			log(fmt.Sprintf("%s runs again.", a.Name))
			return nil
		default:
			return fmt.Errorf("%s did not start: %s", a.Name, a.Message)
		}
	}
}

// wakeForRequest starts the app of a recipe request first, when it sleeps.
func (a *agent) wakeForRequest(ctx context.Context, req gateway.InstallRequest, log func(string)) error {
	if req.Kind != "recipe" || req.App == "" {
		return nil
	}
	if err := wakeApp(ctx, newAppWaker(a.url, a.key), req.App, log); err != nil {
		// The run starts the app's workloads itself (a deploy sets their
		// replicas, a remove deletes them); only the backup before it
		// needs the app up, and it says so if it cannot make one.
		log("Note: " + err.Error() + ". Going ahead; the run starts the app itself.")
	}
	return nil
}

// errStoppedByHand refuses work on a stopped app's own database that
// would need it running, when no gateway request covers the work (a
// person ran it by hand on the box): the gateway would stop the database
// again under it.
type errStoppedByHand struct{ msg string }

func (e *errStoppedByHand) Error() string { return e.msg }

// startStoppedFor starts, for one dump or one restore (what), the
// workloads of a stopped app's item whose dump runs in its own pod (a
// database of the app's own), and returns what stops them again; started
// says it did. Nothing else of the app starts, and the app stays stopped.
// A files item needs no pod of the app (a restore stops and starts its
// workloads at the replicas they have, 0), and a dump on the shared
// database instance goes through that instance: neither starts anything.
//
// The gateway keeps a stopped app's workloads at 0, except while a backup
// request, or a request for the app (a remove), runs (gateway/sleep.go):
// only then is the database started (e.held). Run by hand on the box, the
// work is refused with *errStoppedByHand. The stop it returns reads the
// app again, and stops the database only if the app is still stopped.
func (e *backupEnv) startStoppedFor(ctx context.Context, it backup.Item, what string, log func(string)) (stop func(), started bool, err error) {
	none := func() {}
	id := itemApp(it.ID)
	if id == "" || it.Kind != backup.KindHook || it.Namespace == shareddb.Namespace || e.runner.Cluster == nil {
		return none, false, nil
	}
	app, err := e.appByID(ctx, id)
	if err != nil || app.State != "stopped" {
		return none, false, nil // the work says so if it finds no pod
	}
	if !e.held {
		return none, false, &errStoppedByHand{msg: fmt.Sprintf("%s is stopped, and %s of %s runs in its own pod, which the gateway keeps stopped. "+
			"Do it from the console instead (it starts the database for that only), or start %s first", app.Name, what, it.Title, app.Name)}
	}
	c := e.runner.Cluster
	was, err := c.ScaleDown(ctx, it.Namespace, it.Selector) // already 0: what there is
	if err != nil {
		return none, false, fmt.Errorf("%s is stopped, and its workloads could not be read for %s: %w", app.Name, what, err)
	}
	up, down := map[string]int32{}, map[string]int32{}
	for k := range was {
		up[k], down[k] = 1, 0
	}
	stop = func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		// Only while it is still stopped: never stop what a start (or
		// anything else) has brought back meanwhile.
		now, err := e.appByID(sctx, id)
		if err != nil {
			log(fmt.Sprintf("Note: %s could not be read after %s (%v); the gateway stops %s again within a minute if it is still stopped.", app.Name, what, err, it.Title))
			return
		}
		if now.State != "stopped" {
			log(fmt.Sprintf("%s is %s now, so %s is left running.", app.Name, now.State, it.Title))
			return
		}
		if err := c.ScaleTo(sctx, it.Namespace, down); err != nil {
			log(fmt.Sprintf("Note: %s could not be stopped again after %s (%v); the gateway stops it within a minute.", it.Title, what, err))
			return
		}
		log(fmt.Sprintf("%s is stopped again.", it.Title))
	}
	log(fmt.Sprintf("%s is stopped; starting %s for %s only.", app.Name, it.Title, what))
	if err := c.ScaleTo(ctx, it.Namespace, up); err != nil {
		stop()
		return none, false, fmt.Errorf("%s is stopped, and %s could not be started for %s: %w", app.Name, it.Title, what, err)
	}
	wctx, cancel := context.WithTimeout(ctx, wakeTimeout)
	defer cancel()
	t := time.NewTicker(wakePoll)
	defer t.Stop()
	for {
		if _, err := c.PodFor(wctx, it.Namespace, it.Selector); err == nil {
			return stop, true, nil
		}
		select {
		case <-wctx.Done():
			stop()
			return none, false, fmt.Errorf("%s is stopped, and %s did not start for %s within %s", app.Name, it.Title, what, wakeTimeout)
		case <-t.C:
		}
	}
}

// appByID reads one app from the gateway.
func (e *backupEnv) appByID(ctx context.Context, id string) (gateway.App, error) {
	apps, err := e.gw.ListApps(ctx)
	if err != nil {
		return gateway.App{}, err
	}
	for _, a := range apps {
		if a.ID == id {
			return a, nil
		}
	}
	return gateway.App{}, fmt.Errorf("there is no app %s", id)
}
