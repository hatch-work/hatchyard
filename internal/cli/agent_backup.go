package cli

// The agent's side of backups: the hourly round, {kind: backup} requests
// from the console, and the backup the engine takes before an app's
// upgrade or remove.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/hatch-work/hatchyard/internal/backup"
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// agentBackupLook is how often the agent looks whether a backup round is due.
const agentBackupLook = time.Minute

// maybeBackup runs the hourly round when it is due: every item backed up,
// a daily prune and a weekly test restore. It never waits for the
// installer lock; a busy box is tried again a minute later.
func (a *agent) maybeBackup(ctx context.Context) {
	now := time.Now()
	if now.Before(a.nextBackupLook) {
		return
	}
	a.nextBackupLook = now.Add(agentBackupLook)
	st, err := backup.LoadStatus(a.dir)
	if err != nil {
		a.logf(ctx, slog.LevelError, "%s", sentence(err))
		return
	}
	if !st.NextRun.IsZero() && now.Before(st.NextRun) {
		return
	}
	unlock, err := fileLock(a.dir)(bundles.InstallLock)
	if err != nil {
		return // an install is running; look again in a minute
	}
	defer unlock()
	log := func(s string) { a.logf(ctx, slog.LevelInfo, "%s", a.scrub(s)) }
	env, err := newBackupEnv(a.dir, log)
	if err != nil {
		a.logf(ctx, slog.LevelError, "backups: %s", a.scrub(sentence(err)))
		a.nextBackupLook = now.Add(time.Hour) // say it once an hour, not every minute
		return
	}
	if err := env.runner.Load(ctx); err != nil {
		if errors.Is(err, backup.ErrNotConfigured) {
			// Look again in an hour, not every minute.
			st.Configured = false
			st.NextRun = env.sched.Next(env.now())
			env.save(ctx, st, log)
			return
		}
		a.logf(ctx, slog.LevelError, "backups: %s", a.scrub(sentence(err)))
		return
	}
	items, err := env.plan(ctx)
	if err != nil {
		a.logf(ctx, slog.LevelError, "backups: %s", a.scrub(sentence(err)))
		return
	}
	env.sleepAwareRound(log) // sleeping apps (agent_sleep.go)
	failed := env.runner.Scheduled(ctx, items, &st, env.sched, env.now)
	env.save(ctx, st, log)
	if failed > 0 {
		a.logf(ctx, slog.LevelError, "backups: %d of %d items failed this round; see hatchyard backup status", failed, len(items))
	}
}

// checkBackup refuses a backup request this agent must not run. Only the
// action and the item and snapshot ids are taken from it.
func (a *agent) checkBackup(req gateway.InstallRequest) string {
	switch req.Action {
	case "now", "restore":
	default:
		return fmt.Sprintf("The action %q is not one a backup request has (now or restore), so nothing was run.", req.Action)
	}
	if req.Bundle != gateway.BackupBundle || req.App != "" || req.Purge {
		return "A backup request names an item and nothing else; nothing was run."
	}
	for k := range req.Set {
		if k != "item" && k != "snapshot" {
			return "A backup request takes only an item and a snapshot; nothing was run."
		}
	}
	item, snap := req.Set["item"], req.Set["snapshot"]
	if item != "" && !backup.ValidItemID(item) {
		return "The request names no valid backup item, so nothing was run."
	}
	if snap != "" && !backup.ValidSnapshotID(snap) {
		return "The request names no valid snapshot, so nothing was run."
	}
	if req.Action == "restore" && (item == "" || len(snap) != 64) {
		return "A restore names the item and the full id of the snapshot to put back; nothing was run."
	}
	return ""
}

// runBackupRequest runs a checked backup request under the installer lock.
func (a *agent) runBackupRequest(ctx context.Context, io IO, req gateway.InstallRequest) error {
	unlock, err := fileLock(a.dir)(bundles.InstallLock)
	if err != nil {
		var busy *lockBusyError
		if errors.As(err, &busy) {
			return &busyError{msg: err.Error()}
		}
		return err
	}
	defer unlock()
	log := func(s string) { fmt.Fprintln(io.Stdout, s) }
	env, err := newBackupEnv(a.dir, log)
	if err != nil {
		return err
	}
	env.held = true // the gateway leaves a stopped app alone meanwhile
	if req.Action == "restore" {
		// A database is put back through the running database.
		env.wakeItemApp(ctx, req.Set["item"], log)
		return env.restore(ctx, req.Set["item"], req.Set["snapshot"], backup.Source{}, log)
	}
	env.sleepAwareRound(log) // a sleeping app is started for its dump
	return env.backupNow(ctx, req.Set["item"], false, log)
}

// engineSnapshots is the engine's Snapshotter: it backs up every item of
// the app (the app and its dependencies) before a change. The caller
// already holds the installer lock.
type engineSnapshots struct {
	dir string
	log func(string)
}

func (s engineSnapshots) Snapshot(ctx context.Context, app gateway.App, reason string) (bool, error) {
	env, err := newBackupEnv(s.dir, s.log)
	if err != nil {
		return false, err
	}
	if err := env.runner.Load(ctx); errors.Is(err, backup.ErrNotConfigured) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	all, err := recipes.LoadAll(recipeCatalogFS, recipes.BuiltinTypes)
	if err != nil {
		return false, err
	}
	items, err := backup.AppItems(app, all)
	if errors.Is(err, backup.ErrNotInCatalog) {
		return false, fmt.Errorf("%s is no longer in the catalog, so Hatchyard cannot tell which of its volumes to back up. To delete its data, remove it without deleting the data first (it is kept), then delete the data from its page", app.Name)
	}
	if err != nil {
		return false, err
	}
	st, _ := backup.LoadStatus(s.dir)
	// The engine runs a request for the app: the gateway leaves a stopped
	// app's workloads alone meanwhile, so its own database is started for
	// the dump (a purge's snapshot first) and stopped again after.
	env.held = true
	var errs []error
	for _, it := range items {
		stop, _, err := env.startStoppedFor(ctx, it, "the backup", s.log)
		if err != nil {
			backup.Record(&st, it.ID, backup.Snapshot{}, err, env.now(), true)
			errs = append(errs, err)
			continue
		}
		snap, err := env.runner.Backup(ctx, it, reason)
		stop()
		// Any real copy will do before a change; only a failed or
		// empty one counts as no copy.
		if err := backup.Record(&st, it.ID, snap, err, env.now(), true); err != nil {
			errs = append(errs, err)
		}
	}
	env.save(ctx, st, s.log)
	return true, errors.Join(errs...)
}

// snapshotTool backs a platform tool up before an upgrade or a purge
// (section 6 of the backups spec). A failed backup stops a purge
// (required) and is only reported otherwise; so does a box where backups
// cannot even be checked, since they may be set up. A stack known to have
// no backups goes on as before. Tests replace it.
var snapshotTool = func(ctx context.Context, dir, name, reason string, required bool, log func(string)) error {
	env, err := newBackupEnv(dir, log)
	if err != nil {
		if required {
			return fmt.Errorf("nothing was deleted: Hatchyard could not check this stack's backups (%s), so no copy of %s could be taken first. Fix that and run again, or add --no-backup to delete %s and its data with no copy kept anywhere", sentence(err), name, name)
		}
		log("Backups cannot run on this box (" + sentence(err) + "), so no copy of " + name + " was taken first.")
		return nil
	}
	if err := env.runner.Load(ctx); errors.Is(err, backup.ErrNotConfigured) {
		log("Backups are not set up on this stack, so no copy of " + name + " was taken first.")
		return nil
	} else if err != nil {
		return toolSnapshotFailed(name, err, required, log)
	}
	cat, err := bundles.NewCatalog(catalogFS)
	if err != nil {
		return err
	}
	m, _, err := cat.Get(name)
	if err != nil {
		return err
	}
	it, ok := backup.ToolItem(m)
	if !ok {
		return nil // it keeps nothing worth a backup
	}
	log("Taking a backup of " + it.Title + " first…")
	snap, err := env.runner.Backup(ctx, it, reason)
	st, _ := backup.LoadStatus(dir)
	err = backup.Record(&st, it.ID, snap, err, env.now(), true)
	env.save(ctx, st, log)
	if err != nil {
		return toolSnapshotFailed(name, err, required, log)
	}
	log("Backed up " + it.Title + " as snapshot " + shortID(snap.ID) + ".")
	return nil
}

func toolSnapshotFailed(name string, err error, required bool, log func(string)) error {
	if required {
		return fmt.Errorf("nothing was deleted, because the backup of %s taken first failed: %s", name, sentence(err))
	}
	log("The backup of " + name + " taken first failed (" + sentence(err) + "); going on, since its data stays on the box.")
	return nil
}
