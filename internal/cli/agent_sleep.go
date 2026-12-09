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
//     woken every hour for nothing.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/backup"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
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
	asleep := map[string]gateway.App{}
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
					if a.State == "sleeping" {
						asleep[a.ID] = a
					}
				}
			}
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
