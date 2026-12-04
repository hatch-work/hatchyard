package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// StatusFile is the agent's record of the stack's backups, in the install's
// config folder. It holds no credential and no key.
const StatusFile = "backups.json"

// maxStatusError is how much of an error the status keeps.
const maxStatusError = 500

// LoadStatus reads the status file in dir; a missing file is an empty status.
func LoadStatus(dir string) (model.BackupStatus, error) {
	var st model.BackupStatus
	b, err := os.ReadFile(filepath.Join(dir, StatusFile))
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return model.BackupStatus{}, fmt.Errorf("the backup status file %s is damaged; delete it and the next run makes a new one", filepath.Join(dir, StatusFile))
	}
	return st, nil
}

// SaveStatus writes the status file in dir, readable by its owner only.
func SaveStatus(dir string, st model.BackupStatus) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, StatusFile+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, StatusFile))
}

// Sync makes st's items the plan's items, in plan order, keeping what is
// known about each.
func Sync(st *model.BackupStatus, items []Item) {
	known := map[string]model.BackupItem{}
	for _, it := range st.Items {
		known[it.ID] = it
	}
	out := make([]model.BackupItem, 0, len(items))
	for _, it := range items {
		s := it.baseStatus()
		if k, ok := known[it.ID]; ok {
			k.Title, k.How, k.RunsAsRoot, k.Restorable = s.Title, s.How, s.RunsAsRoot, s.Restorable
			s = k
		}
		out = append(out, s)
	}
	st.Items = out
}

func find(st *model.BackupStatus, id string) *model.BackupItem {
	for i := range st.Items {
		if st.Items[i].ID == id {
			return &st.Items[i]
		}
	}
	return nil
}

func clip(s string) string {
	if len(s) > maxStatusError {
		return s[:maxStatusError] + "…"
	}
	return s
}

// Record notes one backup of item id in st.
func Record(st *model.BackupStatus, id string, snap Snapshot, err error, now time.Time) {
	s := find(st, id)
	if s == nil {
		return
	}
	s.LastTry = now.UTC()
	if err != nil {
		s.LastError = clip(err.Error())
		return
	}
	s.LastError = ""
	s.LastGood, s.LastSnapshot, s.LastBytes = now.UTC(), snap.ID, snap.Bytes
}

// RecordVerify notes one test restore of item id in st. A snapshot too
// big to test-restore counts as verified when the repository check passed.
func RecordVerify(st *model.BackupStatus, id string, err error, now time.Time) {
	s := find(st, id)
	if s == nil {
		return
	}
	if err != nil && !errors.Is(err, ErrTooBig) {
		s.VerifyError = clip(err.Error())
		return
	}
	s.VerifyError = ""
	if errors.Is(err, ErrTooBig) {
		s.VerifyError = ErrTooBig.Error()
	}
	s.LastVerified = now.UTC()
}

// Scheduled is one scheduled round: every item backed up, old snapshots
// pruned when a prune is due, and every item test-restored when that is
// due. It updates st and returns how many items failed.
func (r *Runner) Scheduled(ctx context.Context, items []Item, st *model.BackupStatus, sched Schedule, now func() time.Time) int {
	Sync(st, items)
	st.Configured = true
	st.Target = r.target.String()
	st.KeyFingerprint = Fingerprint(r.key)
	failed := 0
	for _, it := range items {
		if ctx.Err() != nil {
			return failed
		}
		r.logf("Backing up %s…", it.Title)
		snap, err := r.Backup(ctx, it, "scheduled")
		Record(st, it.ID, snap, err, now())
		if err != nil {
			failed++
			r.logf("The backup of %s failed: %v", it.Title, err)
		} else {
			r.logf("Backed up %s as snapshot %s.", it.Title, short(snap.ID))
		}
	}
	if Due(st.LastPrune, now(), sched.PruneEvery) && ctx.Err() == nil {
		if err := r.Forget(ctx); err != nil {
			r.logf("%v", err)
		} else {
			st.LastPrune = now().UTC()
		}
	}
	if Due(st.LastCheck, now(), sched.VerifyEvery) && ctx.Err() == nil {
		r.verifyAll(ctx, items, st, now)
	}
	st.NextRun = sched.Next(now())
	return failed
}

// verifyAll checks the stored data and test-restores every item.
func (r *Runner) verifyAll(ctx context.Context, items []Item, st *model.BackupStatus, now func() time.Time) {
	r.logf("Checking the stored backups…")
	if err := r.Check(ctx); err != nil {
		st.CheckError = clip(err.Error())
		r.logf("%v", err)
	} else {
		st.CheckError = ""
	}
	for _, it := range items {
		if ctx.Err() != nil {
			return
		}
		r.logf("Test-restoring %s…", it.Title)
		_, err := r.Verify(ctx, it)
		RecordVerify(st, it.ID, err, now())
		if err != nil && !errors.Is(err, ErrTooBig) {
			r.logf("%v", err)
		}
	}
	st.LastCheck = now().UTC()
}
