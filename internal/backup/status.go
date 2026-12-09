package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

// minGoodRatio: a backup smaller than a tenth of the last good one is
// not counted as good unless someone accepts it.
const minGoodRatio = 10

// ErrSuspiciouslySmall is a backup that holds nothing, or far less than the
// last good one: likely a dump that printed nothing, not real data.
var ErrSuspiciouslySmall = errors.New("suspiciously small")

// Record notes one backup of item id in st and returns why it does not
// count as good, if it does not: the backup failed, or it holds nothing,
// or (unless accept) less than a tenth of the last good one. A failed
// backup that left a snapshot behind lists it as incomplete.
func Record(st *model.BackupStatus, id string, snap Snapshot, err error, now time.Time, accept bool) error {
	var inc *IncompleteError
	if errors.As(err, &inc) && ValidSnapshotID(inc.ID) && !slices.Contains(st.Incomplete, inc.ID) {
		st.Incomplete = append(st.Incomplete, inc.ID)
	}
	s := find(st, id)
	if err == nil {
		switch {
		case snap.Bytes <= 0:
			err = fmt.Errorf("the backup of %s is empty, so it was not counted as good (%w)", id, ErrSuspiciouslySmall)
		case !accept && s != nil && s.LastBytes > 0 && snap.Bytes*minGoodRatio < s.LastBytes:
			err = fmt.Errorf("the backup of %s holds %d bytes, less than a tenth of the last good one (%d), so it was not counted as good (%w). If the data really shrank, take one with: hatchyard backup now %s --accept-small",
				id, snap.Bytes, s.LastBytes, ErrSuspiciouslySmall, id)
		}
	}
	if s == nil {
		return err
	}
	s.LastTry = now.UTC()
	if err != nil {
		s.LastError = clip(err.Error())
		return err
	}
	s.LastError = ""
	s.LastGood, s.LastSnapshot, s.LastBytes = now.UTC(), snap.ID, snap.Bytes
	return nil
}

// How many snapshots of an item the status lists for a restore: the
// newest regular ones, and the newest pre-restore copies.
const (
	maxListed      = 30
	maxListedUndos = 10
)

// SetSnapshots fills each item's snapshot list from snaps (this stack's,
// newest first), leaving out incomplete ones.
func SetSnapshots(st *model.BackupStatus, snaps []Snapshot) {
	by := map[string][]model.BackupSnapshot{}
	undos, regular := map[string]int{}, map[string]int{}
	for _, sn := range snaps {
		if len(sn.ID) != 64 || slices.Contains(st.Incomplete, sn.ID) || !reasonRe.MatchString(sn.Reason) {
			continue
		}
		if sn.Reason == "pre-restore" {
			if undos[sn.Item] >= maxListedUndos {
				continue
			}
			undos[sn.Item]++
		} else {
			if regular[sn.Item] >= maxListed {
				continue
			}
			regular[sn.Item]++
		}
		by[sn.Item] = append(by[sn.Item], model.BackupSnapshot{ID: sn.ID, Time: sn.Time, Bytes: sn.Bytes, Reason: sn.Reason})
	}
	for i := range st.Items {
		st.Items[i].Snapshots = by[st.Items[i].ID]
	}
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

// Scheduled is one scheduled round: incomplete snapshots deleted, every
// item backed up, old snapshots pruned when a prune is due, every item's
// last good backup test-restored when that is due, and the snapshot lists
// refreshed. It updates st and returns how many items failed.
func (r *Runner) Scheduled(ctx context.Context, items []Item, st *model.BackupStatus, sched Schedule, now func() time.Time) int {
	Sync(st, items)
	st.Configured = true
	st.Target = r.target.String()
	st.KeyFingerprint = Fingerprint(r.key)
	st.StackID = r.Host
	if len(st.Incomplete) > 0 {
		if err := r.ForgetIncomplete(ctx, st.Incomplete); err != nil {
			r.logf("%v", err)
		} else {
			st.Incomplete = nil
		}
	}
	failed := 0
	for _, it := range items {
		if ctx.Err() != nil {
			return failed
		}
		if r.Before != nil {
			var lastGood time.Time
			if s := find(st, it.ID); s != nil {
				lastGood = s.LastGood
			}
			if r.Before(ctx, it, lastGood) {
				continue
			}
		}
		r.logf("Backing up %s…", it.Title)
		snap, err := r.Backup(ctx, it, "scheduled")
		if err := Record(st, it.ID, snap, err, now(), false); err != nil {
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
	r.RefreshSnapshots(ctx, st)
	st.NextRun = sched.Next(now())
	return failed
}

// RefreshSnapshots lists this stack's snapshots into st, for a restore to
// pick from. A failed list leaves the old lists.
func (r *Runner) RefreshSnapshots(ctx context.Context, st *model.BackupStatus) {
	if ctx.Err() != nil {
		return
	}
	snaps, err := r.StackSnapshots(ctx, "")
	if err != nil {
		r.logf("could not list the snapshots: %v", err)
		return
	}
	st.StackID = r.Host
	SetSnapshots(st, snaps)
}

// verifyAll checks the stored data and test-restores every item's last
// good backup.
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
		last := ""
		if s := find(st, it.ID); s != nil {
			last = s.LastSnapshot
		}
		r.logf("Test-restoring %s…", it.Title)
		_, err := r.Verify(ctx, it, last)
		RecordVerify(st, it.ID, err, now())
		if err != nil && !errors.Is(err, ErrTooBig) {
			r.logf("%v", err)
		}
	}
	st.LastCheck = now().UTC()
}
