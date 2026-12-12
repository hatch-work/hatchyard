package datadisk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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
	// StepUnboot takes the boot settings out again, for a move cut off
	// before the old folder was renamed (undo).
	StepUnboot Step = "unboot"
	// StepUnmount unmounts the disk again, for a move cut off before the
	// old folder was renamed (undo). What is on the disk stays.
	StepUnmount Step = "unmount"
)

// StartAppsCommand starts k3s and lets the apps run on this machine again
// after a drain.
const StartAppsCommand = "sudo systemctl start k3s && sudo k3s kubectl uncordon -l kubernetes.io/os"

// Observed is what a move finds on the machine before it plans.
type Observed struct {
	// Bound: k3s's storage is bound to the disk.
	Bound bool
	// Mounted: a disk is mounted at the data disk's mount point.
	Mounted bool
	// OldExists: the folder from before a move is there.
	OldExists bool
	// Started: a move was started and has not finished or been undone
	// (its record is in the state file).
	Started bool
	// Saved: the server's settings name a data disk.
	Saved bool
	// Snapshot: the snapshot before this move was already taken.
	Snapshot bool
	// SkipBackup: the person said to move without one.
	SkipBackup bool
	// K3sActive: k3s runs.
	K3sActive bool
	// BootSet: the drop-in that holds k3s for the disk is there.
	BootSet bool
}

// ErrAlreadyMoved is a server whose data already lives on the data disk.
var ErrAlreadyMoved = errors.New("This server's app data already lives on the data disk; there is nothing to move.")

// PlanMove is the steps a move still has to take, from what it finds. A
// move that was cut off picks up where it stopped: the old folder is only
// renamed after the copy was checked, so once it is renamed only the
// switch and the start are left.
//
// The stop is always a step, even with k3s stopped: systemctl stop k3s
// leaves the apps' containers running, and a database that still writes
// while it is copied is a broken copy. The stop then only stops the
// containers.
//
// Once bound, a move that is still recorded, or not yet saved in the
// settings, only has the start left (it saves the disk, starts k3s and
// lets the apps run again). A finished move has nothing left, but k3s is
// started when it is down.
func PlanMove(o Observed) ([]Step, error) {
	switch {
	case o.Bound && (o.Started || (o.OldExists && !o.Saved)):
		return []Step{StepStart}, nil
	case o.Bound && (o.OldExists || o.Saved) && !o.K3sActive:
		return []Step{StepStart}, nil
	case o.Bound:
		return nil, ErrAlreadyMoved
	case o.OldExists:
		return []Step{StepStop, StepPrepare, StepSwitch, StepStart}, nil
	}
	steps := []Step{StepPrepare}
	if !o.Snapshot && !o.SkipBackup {
		steps = append(steps, StepSnapshot)
	}
	return append(steps, StepStop, StepCopy, StepVerify, StepSwitch, StepStart), nil
}

// PlanUndo is the steps that put the data back where it was before a move.
func (m *Manager) PlanUndo(o Observed) ([]Step, error) {
	if !o.OldExists && !o.Bound && o.Started {
		// A recorded move cut off before the rename: the data never left
		// its folder. The boot settings that hold k3s come out, the disk is
		// unmounted, and the apps start again (k3s may be stopped, the
		// machine drained). Without the record, the disk and the boot
		// settings may be a server's set up with up --data-disk: they are
		// left alone.
		var steps []Step
		if o.BootSet {
			steps = append(steps, StepUnboot)
		}
		if o.Mounted {
			steps = append(steps, StepUnmount)
		}
		return append(steps, StepStart), nil
	}
	if !o.OldExists {
		return nil, fmt.Errorf("There is no data from before a move at %s, so there is nothing to undo. If the apps are stopped, start them with: %s", m.Layout.OldStorage(), StartAppsCommand)
	}
	return []Step{StepStop, StepUnbind, StepRestore, StepStart}, nil
}

// moveState is what a move keeps between runs, in StatePath.
type moveState struct {
	Device   string `json:"device"`
	UUID     string `json:"uuid,omitempty"`
	Snapshot bool   `json:"snapshot"`
	// Undone: the move was undone before the switch. The record is kept
	// so that a later move to the same disk knows the copy on it is this
	// server's.
	Undone bool `json:"undone,omitempty"`
}

// MoveUnfinished says whether a move's state file (data) records a move
// that was started and has neither finished nor been undone.
func MoveUnfinished(data []byte) bool {
	var st moveState
	if err := json.Unmarshal(data, &st); err != nil {
		// A record Hatchyard cannot read is a move it cannot rule out.
		return true
	}
	return !st.Undone
}

// completeError is an error whose message already says what to do next,
// so the command prints it without its own advice.
type completeError struct{ error }

func (e completeError) Unwrap() error { return e.error }

// Complete says whether err's message already says what to do next.
func Complete(err error) bool {
	var c completeError
	return errors.As(err, &c)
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
	// UndoCommand is the command that undoes the move, for messages; ""
	// is sudo hatchyard move-data --undo.
	UndoCommand string
	// now is the clock, for the copy's speed.
	now func() time.Time
}

func (mv *Mover) undoCommand() string {
	if mv.UndoCommand != "" {
		return mv.UndoCommand
	}
	return "sudo hatchyard move-data --undo"
}

// Observe reads the machine. Saved is the caller's to fill in.
func (mv *Mover) Observe(ctx context.Context) (Observed, error) {
	s, err := mv.Status()
	if err != nil {
		return Observed{}, err
	}
	st, recorded := mv.loadState()
	return Observed{
		Bound:     s.Bound,
		Mounted:   s.Mounted,
		OldExists: mv.Host.Exists(mv.Layout.OldStorage()),
		Started:   recorded && !st.Undone,
		Snapshot:  st.Snapshot && !st.Undone,
		K3sActive: mv.k3sActive(ctx),
		BootSet:   mv.Host.Exists(mv.Layout.DropIn),
	}, nil
}

func (mv *Mover) k3sActive(ctx context.Context) bool {
	_, err := mv.Host.Run(ctx, "systemctl", "is-active", "--quiet", mv.Layout.K3sUnit)
	return err == nil
}

// loadState reads the move's record, and whether there is one.
func (mv *Mover) loadState() (moveState, bool) {
	var st moveState
	data, err := mv.Host.ReadFile(mv.StatePath)
	if err != nil {
		return st, false
	}
	_ = json.Unmarshal(data, &st)
	return st, true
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

// notMovedAdvice says, for a move refused before the switch, where the
// apps stand and how to start them when they are stopped.
func (mv *Mover) notMovedAdvice(ctx context.Context) string {
	switch {
	case mv.k3sActive(ctx):
		return "Nothing else was changed: the apps still run, with their data on the root disk."
	case mv.Host.Exists(mv.Layout.DropIn):
		return "The apps' data is still on the root disk, untouched. To start the apps as they were: " + mv.undoCommand() + "."
	}
	return "The apps' data is still on the root disk, untouched. k3s is stopped; start the apps as they were with: " + StartAppsCommand + "."
}

// moveCheck is move-data's check of a disk this move did not record: it
// must hold nothing but lost+found, an empty storage folder and its own
// marker, as the copy makes the storage folder the same as this server's.
func (mv *Mover) moveCheck(ctx context.Context) func(Disk) error {
	return func(d Disk) error {
		l, err := mv.look(d)
		if err != nil {
			return err
		}
		if l.empty() {
			return nil
		}
		return completeError{fmt.Errorf("%s %w (%s). The copy could delete them or mix with them, so Hatchyard did not use this disk, and nothing on it was changed. %s Use an empty disk; or, if nothing on this one is needed, erase it yourself (wipefs -a %s) and run again", d.Name(), ErrDiskHoldsData, l.what(), mv.notMovedAdvice(ctx), d.Device)}
	}
}

// Move runs the steps of the plan, in order. d is the disk Choose found.
func (mv *Mover) Move(ctx context.Context, d Disk, steps []Step) error {
	st, _ := mv.loadState()
	copies := hasStep(steps, StepCopy)
	switch {
	case !copies && hasStep(steps, StepSwitch) && (st.UUID == "" || st.Undone):
		// The switch without a copy binds the copy an earlier run checked:
		// without the record of that run, no disk is trusted to hold it.
		return completeError{fmt.Errorf("The data was copied by an earlier run, but its record (%s) is missing, so Hatchyard cannot tell which disk holds the checked copy. Nothing was changed. Put the data back as it was with: %s", mv.StatePath, mv.undoCommand())}
	case !copies && st.UUID != "" && d.UUID != st.UUID:
		// A blank or other disk holds none of the data: switching to it
		// would start every app empty.
		return completeError{fmt.Errorf("The data was copied to the disk with file system %s, and %s is not that disk, so nothing was changed. Attach that disk and run again, or put the data back as it was with: %s", st.UUID, d.Name(), mv.undoCommand())}
	case copies && st.UUID != "" && d.UUID != st.UUID:
		// Nothing was switched yet: the earlier disk's partial copy is
		// not used, and the move starts over on this one.
		mv.log("An earlier run copied to another disk (file system %s); starting the copy over on %s.", st.UUID, d.Name())
		st.UUID = ""
	}
	ownCopy := st.UUID != "" && st.UUID == d.UUID
	st.Device = d.Name()
	if d.UUID == "" {
		d.UUID = st.UUID
	}
	for _, s := range steps {
		var err error
		switch s {
		case StepPrepare:
			var check func(Disk) error
			if copies && !ownCopy {
				check = mv.moveCheck(ctx)
			}
			if d, err = mv.Prepare(ctx, d, check); err == nil {
				st.UUID, st.Undone = d.UUID, false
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
			err = mv.verify(ctx)
		case StepSwitch:
			err = mv.switchOver(ctx, d)
		case StepStart:
			if !hasStep(steps, StepSwitch) && mv.Saved != nil && d.UUID != "" {
				// A run cut off after the switch: the settings may not
				// name the disk yet.
				if err = mv.Saved(d); err != nil {
					break
				}
			}
			err = mv.start(ctx)
		default:
			err = fmt.Errorf("a move has no step %q", s)
		}
		if err != nil {
			return err
		}
	}
	if hasStep(steps, StepStart) && mv.Host.Exists(mv.StatePath) {
		// Finished: the record is no longer needed.
		if err := mv.Host.Remove(mv.StatePath); err != nil {
			mv.log("Could not remove the finished move's record %s (%v); remove it with: sudo rm %s", mv.StatePath, err, mv.StatePath)
		}
	}
	return nil
}

// stop stops every app gently, then k3s and its containers.
func (mv *Mover) stop(ctx context.Context) error {
	if err := mv.noStackedMounts(); err != nil {
		return err
	}
	if !mv.k3sActive(ctx) {
		if mv.Layout.KillAll != "" {
			mv.log("k3s is already stopped; stopping the containers it left running (%s)…", mv.Layout.KillAll)
		}
	} else {
		mv.log("Stopping every app (each gets its usual time to shut down)…")
		if err := mv.Drain(ctx); err != nil {
			return fmt.Errorf("%v. Nothing was moved; run again, or let the apps run again with: sudo k3s kubectl uncordon -l kubernetes.io/os", err)
		}
		mv.log("Stopping k3s…")
		if _, err := mv.Host.Run(ctx, "systemctl", "stop", mv.Layout.K3sUnit); err != nil {
			return fmt.Errorf("could not stop k3s: %w", err)
		}
	}
	if mv.Layout.KillAll != "" {
		if !mv.Host.Exists(mv.Layout.KillAll) {
			return fmt.Errorf("%s, which stops the apps' containers, is missing (stopping k3s alone leaves them running and writing), so nothing was moved. Reinstall k3s's scripts, or stop the containers, then run again", mv.Layout.KillAll)
		}
		if _, err := mv.Host.Run(ctx, mv.Layout.KillAll); err != nil {
			return fmt.Errorf("could not stop k3s's containers: %w", err)
		}
	}
	return nil
}

// noStackedMounts refuses a machine where more than one mount is stacked
// at the storage folder or the mount point. k3s-killall.sh may unmount a
// mount there and then delete the folder under it: with two stacked, what
// is under the first is the data disk's storage.
func (mv *Mover) noStackedMounts() error {
	ms, err := mv.mounts()
	if err != nil {
		return err
	}
	for _, p := range []string{mv.Layout.StorageDir, mv.Layout.MountPoint} {
		n := 0
		for _, e := range ms {
			if e.Point == p {
				n++
			}
		}
		if n > 1 {
			return completeError{fmt.Errorf("%d mounts are stacked at %s, so Hatchyard did not stop k3s's containers: their clean-up could delete the data disk's data under the top one. Nothing was changed. Unmount the extra ones (sudo umount %s, once for each extra mount; findmnt %s lists them), then run again", n, p, p, p)}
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
		return fmt.Errorf("the copy did not finish (%w). The apps' data is still on the root disk, untouched; run again to copy again, or start the apps as they were with: sudo systemctl start k3s && sudo k3s kubectl uncordon -l kubernetes.io/os", err)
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
// many bytes, as the source, then has rsync compare every file's content
// (by checksum), owner, permissions, links, ACLs and extended attributes
// on both sides: a dry run that would change nothing.
func (mv *Mover) verify(ctx context.Context) error {
	src, err := mv.Host.Tree(mv.Layout.StorageDir)
	if err != nil {
		return fmt.Errorf("could not count what is in %s: %v", mv.Layout.StorageDir, err)
	}
	dst, err := mv.Host.Tree(mv.Layout.DiskStorage())
	if err != nil {
		return fmt.Errorf("could not count what is in %s: %v", mv.Layout.DiskStorage(), err)
	}
	if src != dst {
		return fmt.Errorf("the copy on the data disk does not match the data on the root disk (root disk: %s; data disk: %s). Nothing was switched: the apps' data is still on the root disk, untouched. Run again to copy again, or start the apps as they were with: sudo systemctl start k3s && sudo k3s kubectl uncordon -l kubernetes.io/os", src, dst)
	}
	mv.log("Comparing every file's content on both disks…")
	out, err := mv.Host.Run(ctx, "rsync", "-aHAX", "--numeric-ids", "--delete", "--checksum", "--dry-run", "--itemize-changes", mv.Layout.StorageDir+"/", mv.Layout.DiskStorage()+"/")
	if err != nil {
		return fmt.Errorf("could not compare the copy with the data on the root disk (%w). Nothing was switched: the apps' data is still on the root disk, untouched. Run again to copy again, or start the apps as they were with: sudo systemctl start k3s && sudo k3s kubectl uncordon -l kubernetes.io/os", err)
	}
	if diff := strings.TrimSpace(string(out)); diff != "" {
		lines := strings.Split(diff, "\n")
		if len(lines) > 5 {
			lines = append(lines[:5], "…")
		}
		return fmt.Errorf("the copy on the data disk does not match the data on the root disk (rsync would still change: %s). Nothing was switched: the apps' data is still on the root disk, untouched. Run again to copy again, or start the apps as they were with: sudo systemctl start k3s && sudo k3s kubectl uncordon -l kubernetes.io/os", strings.Join(lines, "; "))
	}
	mv.log("Checked the copy: %s, the same on both disks.", dst)
	return nil
}

// switchOver keeps the old folder under a new name, untouched, makes the
// boot mount the disk, and binds the disk's folder in its place.
//
// The order is what a reboot part way finds. The drop-in comes first, so
// k3s is held from then on until the disk is bound: after the rename and
// before the bind, k3s would otherwise make the volumes' folders again,
// empty, on the root disk, and start every app with no data. fstab comes
// after the rename: before it, the boot would bind the disk over the old
// folder, so the old data would be hidden under the mount and the move
// could not be undone. Right after the rename, the empty storage folder is
// made again and marked immutable, so a run cut off before the bind leaves
// it guarded, as a server set up with the disk has it.
func (mv *Mover) switchOver(ctx context.Context, d Disk) error {
	if err := mv.writeDropIn(ctx); err != nil {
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
	if err := mv.emptyGuardedDir(ctx, mv.Layout.StorageDir, 0o700); err != nil {
		return err
	}
	if err := mv.writeFstab(ctx, d.UUID); err != nil {
		return err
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
		case StepUnboot:
			err = mv.RemoveBoot(ctx)
		case StepUnmount:
			_, err = mv.release(ctx)
		case StepStart:
			err = mv.start(ctx)
		default:
			err = fmt.Errorf("an undo has no step %q", s)
		}
		if err != nil {
			return err
		}
	}
	st, recorded := mv.loadState()
	switch {
	case !recorded:
	case hasStep(steps, StepRestore):
		_ = mv.Host.Remove(mv.StatePath)
	default:
		// Undone before the switch: the disk's copy is this server's, and
		// a later move to the same disk may copy over it again.
		st.Undone, st.Snapshot = true, false
		if err := mv.saveState(st); err != nil {
			return err
		}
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

func hasStep(steps []Step, s Step) bool {
	for _, x := range steps {
		if x == s {
			return true
		}
	}
	return false
}

// RoomFor checks the disk can take the data with 20% to spare.
func RoomFor(d Disk, data int64) error {
	need := data + data*HeadroomPercent/100
	if d.Size < need {
		return fmt.Errorf("%s is %s, too small for the apps' %s of data with %d%% to spare (%s). Attach a disk of at least %s", d.Name(), HumanBytes(d.Size), HumanBytes(data), HeadroomPercent, HumanBytes(need), HumanBytes(need))
	}
	return nil
}
