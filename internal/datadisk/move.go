package datadisk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Step is one step of moving the data to the disk, or of undoing a move.
type Step string

const (
	// StepPrepare formats (when blank) and mounts the disk.
	StepPrepare Step = "prepare"
	// StepSnapshot takes a backup of everything before the move.
	StepSnapshot Step = "snapshot"
	// StepStop stops every app gently (drain), then k3s.
	StepStop Step = "stop"
	// StepCopy copies k3s's storage to the disk (rsync -aHAX).
	StepCopy Step = "copy"
	// StepVerify checks the copy holds as many files and bytes.
	StepVerify Step = "verify"
	// StepSwitch keeps the old folder renamed and binds the disk's in
	// its place.
	StepSwitch Step = "switch"
	// StepStart starts k3s and waits for every app to run.
	StepStart Step = "start"
	// StepUnbind takes the disk's folder off k3s's storage (undo).
	StepUnbind Step = "unbind"
	// StepRestore puts the old folder back in its place (undo).
	StepRestore Step = "restore"
)

// Observed is what a move finds on the machine before it plans.
type Observed struct {
	// Bound: k3s's storage is bound to the disk.
	Bound bool
	// OldExists: the folder from before a move is there.
	OldExists bool
	// Snapshot: the snapshot before this move was already taken.
	Snapshot bool
	// SkipBackup: the person said to move without one.
	SkipBackup bool
	// K3sActive: k3s runs.
	K3sActive bool
}

// ErrAlreadyMoved is a server whose data already lives on the data disk.
var ErrAlreadyMoved = errors.New("This server's app data already lives on the data disk; there is nothing to move.")

// PlanMove is the steps a move still has to take, from what it finds. A
// move that was cut off picks up where it stopped: the old folder is only
// renamed after the copy was checked, so once it is renamed only the
// switch and the start are left.
func PlanMove(o Observed) ([]Step, error) {
	switch {
	case o.Bound && !o.OldExists:
		return nil, ErrAlreadyMoved
	case o.Bound:
		return []Step{StepStart}, nil
	case o.OldExists:
		steps := []Step{}
		if o.K3sActive {
			steps = append(steps, StepStop)
		}
		return append(steps, StepPrepare, StepSwitch, StepStart), nil
	}
	steps := []Step{StepPrepare}
	if !o.Snapshot && !o.SkipBackup {
		steps = append(steps, StepSnapshot)
	}
	if o.K3sActive {
		steps = append(steps, StepStop)
	}
	return append(steps, StepCopy, StepVerify, StepSwitch, StepStart), nil
}

// PlanUndo is the steps that put the data back where it was before a move.
func (m *Manager) PlanUndo(o Observed) ([]Step, error) {
	if !o.OldExists {
		return nil, fmt.Errorf("There is no data from before a move at %s, so there is nothing to undo. If k3s is stopped, start it with: sudo systemctl start k3s", m.Layout.OldStorage())
	}
	steps := []Step{}
	if o.K3sActive {
		steps = append(steps, StepStop)
	}
	return append(steps, StepUnbind, StepRestore, StepStart), nil
}

// moveState is what a move keeps between runs, in StatePath.
type moveState struct {
	Device   string `json:"device"`
	UUID     string `json:"uuid,omitempty"`
	Snapshot bool   `json:"snapshot"`
}

// Mover moves a server's app data from the root disk to the data disk, and
// back (undo). What it needs of the cluster and the backups comes in as
// functions, so the steps are tested without either.
type Mover struct {
	*Manager
	// StatePath keeps the move's progress, so a run that was cut off
	// picks up again.
	StatePath string
	// Snapshot backs everything up.
	Snapshot func(ctx context.Context) error
	// Drain stops every app on this machine gently.
	Drain func(ctx context.Context) error
	// Uncordon lets apps run on this machine again, once k3s answers.
	Uncordon func(ctx context.Context) error
	// WaitApps waits until every app runs again.
	WaitApps func(ctx context.Context) error
	// Saved records the disk in the server's settings; Forgot takes it out.
	Saved  func(d Disk) error
	Forgot func() error
	// now is the clock, for the copy's speed.
	now func() time.Time
}

// Observe reads the machine.
func (mv *Mover) Observe(ctx context.Context) (Observed, error) {
	s, err := mv.Status()
	if err != nil {
		return Observed{}, err
	}
	st := mv.loadState()
	return Observed{
		Bound:     s.Bound,
		OldExists: mv.Host.Exists(mv.Layout.OldStorage()),
		Snapshot:  st.Snapshot,
		K3sActive: mv.k3sActive(ctx),
	}, nil
}

func (mv *Mover) k3sActive(ctx context.Context) bool {
	_, err := mv.Host.Run(ctx, "systemctl", "is-active", "--quiet", mv.Layout.K3sUnit)
	return err == nil
}

func (mv *Mover) loadState() moveState {
	var st moveState
	if data, err := mv.Host.ReadFile(mv.StatePath); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	return st
}

func (mv *Mover) saveState(st moveState) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := mv.Host.WriteFile(mv.StatePath, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("could not save the move's progress in %s: %v", mv.StatePath, err)
	}
	return nil
}

// Move runs the steps of the plan, in order. d is the disk Choose found.
func (mv *Mover) Move(ctx context.Context, d Disk, steps []Step) error {
	st := mv.loadState()
	if st.Device != "" && st.UUID != "" && d.UUID != "" && st.UUID != d.UUID {
		return fmt.Errorf("A move to another disk (file system %s) was started and not finished. Finish it with that disk, or undo it with: sudo hatchyard move-data --undo", st.UUID)
	}
	st.Device = d.Name()
	if d.UUID == "" {
		d.UUID = st.UUID
	}
	for _, s := range steps {
		var err error
		switch s {
		case StepPrepare:
			if d, err = mv.Prepare(ctx, d); err == nil {
				st.UUID = d.UUID
				err = mv.saveState(st)
			}
		case StepSnapshot:
			mv.log("Taking a backup of everything before the move…")
			if err = mv.Snapshot(ctx); err == nil {
				st.Snapshot = true
				err = mv.saveState(st)
			}
		case StepStop:
			err = mv.stop(ctx)
		case StepCopy:
			err = mv.copy(ctx)
		case StepVerify:
			err = mv.verify()
		case StepSwitch:
			err = mv.switchOver(ctx, d)
		case StepStart:
			err = mv.start(ctx)
		default:
			err = fmt.Errorf("a move has no step %q", s)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// stop stops every app gently, then k3s and its containers.
func (mv *Mover) stop(ctx context.Context) error {
	if mv.k3sActive(ctx) {
		mv.log("Stopping every app (each gets its usual time to shut down)…")
		if err := mv.Drain(ctx); err != nil {
			return fmt.Errorf("%v. Nothing was moved; run again, or let the apps run again with: sudo k3s kubectl uncordon --all", err)
		}
		mv.log("Stopping k3s…")
		if _, err := mv.Host.Run(ctx, "systemctl", "stop", mv.Layout.K3sUnit); err != nil {
			return fmt.Errorf("could not stop k3s: %w", err)
		}
	}
	if mv.Layout.KillAll != "" && mv.Host.Exists(mv.Layout.KillAll) {
		if _, err := mv.Host.Run(ctx, mv.Layout.KillAll); err != nil {
			return fmt.Errorf("could not stop k3s's containers: %w", err)
		}
	}
	return nil
}

// copy copies k3s's storage to the disk: owners, permissions, hard links,
// ACLs and extended attributes kept; what an earlier, cut-off copy left on
// the disk that is no longer in the source is removed.
func (mv *Mover) copy(ctx context.Context) error {
	src, err := mv.Host.Tree(mv.Layout.StorageDir)
	if err != nil {
		return fmt.Errorf("could not count what is in %s: %v", mv.Layout.StorageDir, err)
	}
	mv.log("Copying the app data to the data disk (%s)…", src)
	now := mv.now
	if now == nil {
		now = time.Now
	}
	t0 := now()
	if _, err := mv.Host.Run(ctx, "rsync", "-aHAX", "--numeric-ids", "--delete", mv.Layout.StorageDir+"/", mv.Layout.DiskStorage()+"/"); err != nil {
		return fmt.Errorf("the copy did not finish (%w). The apps' data is still on the root disk, untouched; run again to copy again, or start the apps as they were with: sudo systemctl start k3s", err)
	}
	took := now().Sub(t0)
	mv.log("Copied in %s%s.", took.Round(time.Second), speed(src.Bytes, took))
	return nil
}

func speed(bytes int64, took time.Duration) string {
	if took < time.Second || bytes == 0 {
		return ""
	}
	return fmt.Sprintf(" (%s a second)", HumanBytes(int64(float64(bytes)/took.Seconds())))
}

// verify checks the copy holds as many files, folders and links, and as
// many bytes, as the source.
func (mv *Mover) verify() error {
	src, err := mv.Host.Tree(mv.Layout.StorageDir)
	if err != nil {
		return fmt.Errorf("could not count what is in %s: %v", mv.Layout.StorageDir, err)
	}
	dst, err := mv.Host.Tree(mv.Layout.DiskStorage())
	if err != nil {
		return fmt.Errorf("could not count what is in %s: %v", mv.Layout.DiskStorage(), err)
	}
	if src != dst {
		return fmt.Errorf("the copy on the data disk does not match the data on the root disk (root disk: %s; data disk: %s). Nothing was switched: the apps' data is still on the root disk, untouched. Run again to copy again, or start the apps as they were with: sudo systemctl start k3s", src, dst)
	}
	mv.log("Checked the copy: %s, the same on both disks.", dst)
	return nil
}

// switchOver makes the boot mount the disk and hold k3s for it, keeps the
// old folder under a new name, untouched, and binds the disk's folder in
// its place. The boot settings come first: a reboot in between finds the
// data either still in the old folder or bound from the disk.
func (mv *Mover) switchOver(ctx context.Context, d Disk) error {
	if err := mv.WriteBoot(ctx, d.UUID); err != nil {
		return err
	}
	old := mv.Layout.OldStorage()
	if !mv.Host.Exists(old) {
		if err := mv.Host.Rename(mv.Layout.StorageDir, old); err != nil {
			return fmt.Errorf("could not rename %s to %s: %v", mv.Layout.StorageDir, old, err)
		}
		mv.log("Kept the data from before the move, untouched, in %s.", old)
	} else if names, _ := mv.Host.Entries(mv.Layout.StorageDir); len(names) > 0 {
		return fmt.Errorf("both %s and %s hold data, so Hatchyard stopped rather than guess which is current. k3s is stopped; look at both folders before going on", old, mv.Layout.StorageDir)
	}
	if err := mv.Bind(ctx); err != nil {
		return err
	}
	if mv.Saved != nil {
		if err := mv.Saved(d); err != nil {
			return err
		}
	}
	return nil
}

// start starts k3s, lets the apps run on this machine, and waits for
// every one of them to run.
func (mv *Mover) start(ctx context.Context) error {
	mv.log("Starting k3s…")
	if _, err := mv.Host.Run(ctx, "systemctl", "start", mv.Layout.K3sUnit); err != nil {
		return fmt.Errorf("could not start k3s (%w). See why with: hatchyard status, and: journalctl -u k3s -n 50", err)
	}
	if err := mv.Uncordon(ctx); err != nil {
		return err
	}
	mv.log("Waiting for every app to run again…")
	return mv.WaitApps(ctx)
}

// Undo puts the data back where it was before the move: k3s's storage is
// the old folder again, the disk is unmounted and left as it is, and the
// boot no longer mounts it. What the apps wrote after the move stays on
// the disk only.
func (mv *Mover) Undo(ctx context.Context, steps []Step) error {
	for _, s := range steps {
		var err error
		switch s {
		case StepStop:
			err = mv.stop(ctx)
		case StepUnbind:
			err = mv.unbind(ctx)
		case StepRestore:
			err = mv.restore(ctx)
		case StepStart:
			err = mv.start(ctx)
		default:
			err = fmt.Errorf("an undo has no step %q", s)
		}
		if err != nil {
			return err
		}
	}
	if mv.Host.Exists(mv.StatePath) {
		_ = mv.Host.Remove(mv.StatePath)
	}
	return nil
}

func (mv *Mover) unbind(ctx context.Context) error {
	ms, err := mv.mounts()
	if err != nil {
		return err
	}
	if _, ok := mountAt(ms, mv.Layout.StorageDir); ok {
		if _, err := mv.Host.Run(ctx, "umount", mv.Layout.StorageDir); err != nil {
			return fmt.Errorf("could not unmount %s: %w", mv.Layout.StorageDir, err)
		}
	}
	if err := mv.RemoveBoot(ctx); err != nil {
		return err
	}
	if mv.Host.Exists(mv.Layout.StorageDir) {
		mv.unguard(ctx, mv.Layout.StorageDir)
		if err := mv.Host.Remove(mv.Layout.StorageDir); err != nil {
			return fmt.Errorf("could not remove the empty %s to put the old data back: %v", mv.Layout.StorageDir, err)
		}
	}
	if _, ok := mountAt(ms, mv.Layout.MountPoint); ok {
		if _, err := mv.Host.Run(ctx, "umount", mv.Layout.MountPoint); err != nil {
			return fmt.Errorf("could not unmount the data disk from %s: %w", mv.Layout.MountPoint, err)
		}
	}
	mv.unguard(ctx, mv.Layout.MountPoint)
	return nil
}

func (mv *Mover) restore(_ context.Context) error {
	if err := mv.Host.Rename(mv.Layout.OldStorage(), mv.Layout.StorageDir); err != nil {
		return fmt.Errorf("could not put %s back as %s: %v", mv.Layout.OldStorage(), mv.Layout.StorageDir, err)
	}
	mv.log("Put the data from before the move back in %s.", mv.Layout.StorageDir)
	if mv.Forgot != nil {
		return mv.Forgot()
	}
	return nil
}

// RoomFor checks the disk can take the data with 20% to spare.
func RoomFor(d Disk, data int64) error {
	need := data + data*HeadroomPercent/100
	if d.Size < need {
		return fmt.Errorf("%s is %s, too small for the apps' %s of data with %d%% to spare (%s). Attach a disk of at least %s", d.Name(), HumanBytes(d.Size), HumanBytes(data), HeadroomPercent, HumanBytes(need), HumanBytes(need))
	}
	return nil
}
