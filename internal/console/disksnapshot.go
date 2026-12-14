package console

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/obs"
)

// A stopped server's data disk is kept as a snapshot (owner, 2026-12-13): a
// block storage volume is billed on its whole size, a snapshot only on the
// data it holds. Customer data is never lost on the way: the disk is
// deleted only after DigitalOcean lists a snapshot of it as finished, and
// any doubt keeps the disk.
//
// Archive, in the sweep: a stopped order whose disk has been kept, detached,
// for snapshotAfterStopped gets one snapshot, named and tagged for the order, recorded at once (a
// sweep that could not record it finds it on the disk by its name next
// time, and never asks twice). Each sweep reads it; once it holds data
// (size_gigabytes > 0) and was taken of a disk of this size
// (min_disk_size), the disk is deleted and the order's disk is archived,
// with the snapshot and the size to make it again. A snapshot that fails
// or is not finished within snapshotGiveUpAfter of being due tells the operators and the
// disk stays; the sweep keeps trying.
//
// Start: an archived disk is made again from its snapshot, with the same
// name and size, before the server is created; then Start goes on as for a
// kept disk. A disk made but not recorded is found by its name.
//
// Spare copies: once a started server runs again, the snapshots of its stop
// are spare copies, deleted snapshotKeepAfterStart later. A server stopped
// again before then keeps them until its new snapshot is finished.
//
// Customers read Stopped and Start as before, never how.

const (
	// snapshotAfterStopped is how long a stopped server's disk is kept as
	// it is before it is archived: a start within it takes the disk as it
	// is, which is quicker (owner, 2026-12-13).
	snapshotAfterStopped = 7 * 24 * time.Hour
	// snapshotGiveUpAfter is how long after its snapshot was due the sweep
	// waits for it before it tells the operators. It goes on trying after.
	snapshotGiveUpAfter = 24 * time.Hour
	// snapshotKeepAfterStart is how long a snapshot is kept as a spare
	// copy after its server ran again.
	snapshotKeepAfterStart = 7 * 24 * time.Hour
	// snapshotNamePrefix starts every snapshot the console makes; the
	// client deletes no other.
	snapshotNamePrefix = "hatchyard-snap-"
	// snapshotTimeLayout ends a snapshot's name: when it was asked for, in
	// UTC.
	snapshotTimeLayout = "20060102-150405"
)

// Console problem kinds of keeping disks as snapshots. Each has a label in
// problemLabels (health.go); they are for the operators only.
const (
	problemDiskArchive      = "data_disk_archive_stuck"
	problemSnapshotNoAccess = "data_disk_snapshot_no_access"
	snapshotNoAccessKey     = "data-disk-snapshot-no-access"
	snapshotNoAccessDetail  = "DigitalOcean refuses the console's token for volume snapshots, so stopped servers keep their whole data disks. " +
		"Give the token block storage snapshot scope (create, read, delete). Nothing is lost meanwhile."
)

func diskArchiveKey(orderID string) string { return "data-disk-archive:" + orderID }

// snapshotPrefix starts the name of every snapshot of order orderID.
func snapshotPrefix(orderID string) string {
	return snapshotNamePrefix + strings.ToLower(orderID[:min(12, len(orderID))]) + "-"
}

// snapshotName is the name of a snapshot of order orderID asked for at at.
func snapshotName(orderID string, at time.Time) string {
	return snapshotPrefix(orderID) + at.UTC().Format(snapshotTimeLayout)
}

// snapshotNamedSince reports whether name is a snapshot of order orderID
// asked for at since or later (to the second).
func snapshotNamedSince(name, orderID string, since time.Time) bool {
	rest, ok := strings.CutPrefix(name, snapshotPrefix(orderID))
	if !ok {
		return false
	}
	at, err := time.Parse(snapshotTimeLayout, rest)
	return err == nil && !at.Before(since.UTC().Truncate(time.Second))
}

// snapshotFinished reports whether sn is a finished snapshot of the disk v:
// taken of it, holding data, for a disk of its size.
func snapshotFinished(sn VolumeSnapshot, v Volume) bool {
	return sn.ResourceType == "volume" && sn.ResourceID == v.ID && sn.SizeGB > 0 && sn.MinDiskSize == v.SizeGB
}

// archiveDO is the console's DigitalOcean client when it can keep disks as
// snapshots.
func (s *Server) archiveDO() (diskArchiveDO, bool) {
	if s.provision == nil {
		return nil, false
	}
	do, ok := s.provision.DO.(diskArchiveDO)
	return do, ok
}

// canRestoreDisk reports whether Start can make an archived disk again.
func (s *Server) canRestoreDisk() bool {
	_, ok := s.archiveDO()
	return ok
}

// sweepDiskArchive runs from SweepOrders: it archives stopped servers'
// kept disks, and deletes the spare copies whose time is up. Each order
// is handled under powerMu, read again, so a Start never races it.
func (s *Server) sweepDiskArchive(ctx context.Context, all []adminOrder) {
	do, ok := s.archiveDO()
	if !ok {
		return
	}
	with, err := s.store.OrdersWithSnapshots()
	if err != nil {
		s.log.ErrorContext(ctx, "sweep: the data disk snapshots could not be read; disks are kept as they are", "err", err)
		return
	}
	for _, ao := range all {
		o := ao.Order
		stoppedKept := o.State == orderStopped && o.VolumeState == volumeKept && o.VolumeID != ""
		if o.Restarting || !(stoppedKept || with[o.ID] && (o.State == orderStopped || o.State == orderReady)) {
			continue
		}
		s.powerMu.Lock()
		if cur, err := s.store.AnyOrder(o.ID); err == nil {
			s.archiveStep(ctx, do, &cur)
		}
		s.powerMu.Unlock()
	}
}

// archiveStep moves the disk of order o one step on: under powerMu.
func (s *Server) archiveStep(ctx context.Context, do diskArchiveDO, o *Order) {
	if o.Restarting {
		return
	}
	snaps, err := s.store.OrderSnapshots(o.ID)
	if err != nil {
		s.log.ErrorContext(ctx, "sweep: an order's snapshots could not be read; its disk is kept", "order_id", o.ID, "err", err)
		return
	}
	switch {
	case o.State == orderReady:
		s.dropSpareSnapshots(ctx, do, o, snaps)
	case o.State == orderStopped && o.VolumeState == volumeArchived:
		s.dropOtherSnapshots(ctx, do, o, snaps, o.SnapshotID)
	case o.State == orderStopped && o.VolumeState == volumeKept && o.VolumeID != "":
		s.archiveDisk(ctx, do, o, snaps)
	}
}

// snapshotFailed handles a DigitalOcean error of a snapshot call for order
// o: a token without the scope opens the one no-access problem; anything
// else opens o's problem. The disk is kept either way.
func (s *Server) snapshotFailed(ctx context.Context, o *Order, what string, err error) {
	if diskAccessOf(err) == diskAccessNo {
		s.log.ErrorContext(ctx, "sweep: DigitalOcean refuses the token for volume snapshots; stopped servers keep their whole disks", "order_id", o.ID, "err", err)
		s.raiseProblem(ctx, snapshotNoAccessKey, problemSnapshotNoAccess, 0, snapshotNoAccessDetail)
		return
	}
	s.log.ErrorContext(ctx, "sweep: a stopped server's disk is kept as it is: "+what, "order_id", o.ID, "err", err)
	s.raiseProblem(ctx, diskArchiveKey(o.ID), problemDiskArchive, o.TeamID,
		fmt.Sprintf("The data disk of stopped order %s (volume %s) is kept as it is: %s: %s. Nothing was deleted; the console tries again every sweep.",
			o.ID, o.VolumeName, what, shorten(obs.HidePII(err.Error()))))
}

// archiveDisk takes the stopped order o's kept disk one step towards an
// archive: ask for its snapshot, check it, or delete the disk once it is
// finished. Every other way keeps the disk. The snapshot is read again,
// and found finished, right before every delete.
func (s *Server) archiveDisk(ctx context.Context, do diskArchiveDO, o *Order, snaps []orderSnapshot) {
	problem := func(detail string) {
		s.raiseProblem(ctx, diskArchiveKey(o.ID), problemDiskArchive, o.TeamID, detail)
	}
	if o.VolumeDetachedAt == nil {
		// Without the time the disk was kept, no snapshot can be known to
		// hold its newest data (a start set back to stopped by hand).
		s.log.WarnContext(ctx, "sweep: a stopped server's disk has no time it was kept, so it is not archived", "order_id", o.ID)
		problem(fmt.Sprintf("The data disk of stopped order %s (volume %s) has no time it was kept, so it is not archived and stays as it is. "+
			"If a person set the order back to stopped by hand, set its volume_detached_at to when its last server was removed.", o.ID, o.VolumeName))
		return
	}
	since := *o.VolumeDetachedAt
	if s.now().Sub(since) < snapshotAfterStopped {
		return
	}
	late := func(why string) {
		if s.now().Sub(since) < snapshotAfterStopped+snapshotGiveUpAfter {
			return
		}
		problem(fmt.Sprintf("The data disk of order %s (volume %s) has been kept since %s and is not archived yet: %s. Nothing was deleted; the console tries again every sweep.",
			o.ID, o.VolumeName, day(since), why))
	}
	// This stop's snapshot: of this disk, asked for since it was kept and
	// since the order's last start began (that server may have written
	// to it).
	from := since
	if o.RestartStartedAt != nil && o.RestartStartedAt.After(from) {
		from = *o.RestartStartedAt
	}
	var cur *orderSnapshot
	for i := range snaps {
		if snaps[i].VolumeID == o.VolumeID && !snaps[i].RequestedAt.Before(from) {
			cur = &snaps[i]
		}
	}
	v, found, err := s.volumeByName(ctx, o.VolumeName, o.Region)
	if err != nil {
		// A refusal here is the block storage scope, not the snapshot
		// one: this order's problem says what DigitalOcean answered.
		s.log.ErrorContext(ctx, "sweep: DigitalOcean did not say whether a stopped server's disk is there; it is kept", "order_id", o.ID, "err", err)
		problem(fmt.Sprintf("The data disk of stopped order %s (volume %s) is kept as it is: DigitalOcean did not say whether it is there: %s. Nothing was deleted; the console tries again every sweep.",
			o.ID, o.VolumeName, shorten(obs.HidePII(err.Error()))))
		return
	}
	if found && v.ID != o.VolumeID {
		problem(fmt.Sprintf("The data disk of order %s is recorded as volume %s, but DigitalOcean has another one named %s. Nothing was changed; check it.", o.ID, o.VolumeID, o.VolumeName))
		return
	}
	if found && len(v.DropletIDs) > 0 {
		// DigitalOcean detaches it once the droplet is gone; wait.
		late("the disk is still attached to a server")
		return
	}
	if cur == nil {
		if !found {
			problem(fmt.Sprintf("The kept data disk of order %s (volume %s) is not at DigitalOcean in %s, and no snapshot of it was made. Check it.", o.ID, o.VolumeName, o.Region))
			return
		}
		s.askSnapshot(ctx, do, o, v, from, snaps)
		late("its snapshot was only just asked for")
		return
	}
	if found {
		if !s.snapshotStillFinished(ctx, do, o, v, cur, late) {
			return
		}
		// Finished, read just now: only now is the disk deleted.
		if err := do.DeleteArchivedVolume(ctx, v.ID); err != nil {
			s.snapshotFailed(ctx, o, "the disk could not be deleted after its snapshot finished", err)
			return
		}
	} else if cur.DoneAt == nil {
		// The disk is gone (a delete whose answer was lost): the order is
		// archived only on a snapshot read now as finished for it.
		gone := Volume{ID: o.VolumeID, SizeGB: cur.VolumeGB}
		if gone.SizeGB == 0 {
			gone.SizeGB = o.VolumeGB
		}
		sn, err := do.VolumeSnapshot(ctx, cur.ID)
		if err != nil || !snapshotFinished(sn, gone) {
			problem(fmt.Sprintf("The kept data disk of order %s (volume %s) is gone from DigitalOcean while its snapshot %s is not finished. Check it.", o.ID, o.VolumeName, cur.ID))
			return
		}
		now := s.now()
		if err := s.store.SnapshotDone(cur.ID, sn.SizeGB, now); err != nil && !errors.Is(err, ErrNotFound) {
			s.log.ErrorContext(ctx, "sweep: a finished snapshot could not be recorded", "order_id", o.ID, "err", err)
			return
		}
		cur.DoneAt, cur.UsedGB = &now, sn.SizeGB
	}
	// The disk is gone (deleted just now, or by a sweep that could not
	// record it) and its snapshot was finished.
	if err := s.store.ArchiveDisk(o.ID, o.VolumeID, cur.ID, cur.UsedGB, s.now()); err != nil {
		s.log.ErrorContext(ctx, "sweep: a disk was deleted after its snapshot finished, but the order could not record it; the next sweep does", "order_id", o.ID, "err", err)
		return
	}
	s.audit(o.AccountID, "order_disk_archived", "order "+o.ID+" volume "+o.VolumeID+" snapshot "+cur.ID)
	s.log.InfoContext(ctx, "sweep: a stopped server's disk is kept as a snapshot", "order_id", o.ID, "snapshot", cur.ID)
	s.clearProblem(ctx, diskArchiveKey(o.ID))
	s.clearProblem(ctx, snapshotNoAccessKey)
	o.VolumeState, o.VolumeID, o.SnapshotID = volumeArchived, "", cur.ID
	s.dropOtherSnapshots(ctx, do, o, snaps, cur.ID)
}

// snapshotStillFinished reads the snapshot cur of the kept disk v from
// DigitalOcean now and reports whether it is finished, recording it so.
// Anything else keeps the disk: a snapshot gone is forgotten (the archive
// starts over) and the operators are told; one that no longer reads as
// finished has its done mark cleared. A read that fails changes no mark.
func (s *Server) snapshotStillFinished(ctx context.Context, do diskArchiveDO, o *Order, v Volume, cur *orderSnapshot, late func(string)) bool {
	wasDone := cur.DoneAt != nil
	unmark := func() {
		if !wasDone {
			return
		}
		if err := s.store.SnapshotNotDone(cur.ID); err != nil && !errors.Is(err, ErrNotFound) {
			s.log.ErrorContext(ctx, "sweep: a snapshot's done mark could not be cleared; the disk is kept", "order_id", o.ID, "err", err)
		}
	}
	sn, err := do.VolumeSnapshot(ctx, cur.ID)
	if errors.Is(err, errDropletGone) {
		s.log.WarnContext(ctx, "sweep: a disk's snapshot is gone; the disk is kept and another is asked for", "order_id", o.ID, "snapshot", cur.ID)
		if err := s.store.ForgetOrderSnapshot(cur.ID); err != nil && !errors.Is(err, ErrNotFound) {
			s.log.ErrorContext(ctx, "sweep: a gone snapshot could not be forgotten", "order_id", o.ID, "err", err)
			unmark()
		}
		s.raiseProblem(ctx, diskArchiveKey(o.ID), problemDiskArchive, o.TeamID,
			fmt.Sprintf("The snapshot %s of the data disk of stopped order %s (volume %s) is gone from DigitalOcean, so the disk is kept and a new snapshot is asked for. Check why it went.",
				cur.ID, o.ID, o.VolumeName))
		return false
	}
	if err != nil {
		// A read that failed says nothing about the snapshot: its mark
		// stays, the disk too, and the next sweep reads it again.
		s.snapshotFailed(ctx, o, "its snapshot could not be read", err)
		return false
	}
	s.clearProblem(ctx, snapshotNoAccessKey)
	if !snapshotFinished(sn, v) {
		if wasDone {
			unmark()
			s.raiseProblem(ctx, diskArchiveKey(o.ID), problemDiskArchive, o.TeamID,
				fmt.Sprintf("The snapshot %s of the data disk of stopped order %s (volume %s) read as finished before and does not now, so the disk is kept. Check it.",
					cur.ID, o.ID, o.VolumeName))
			return false
		}
		late(fmt.Sprintf("its snapshot %s is not finished", cur.ID))
		return false
	}
	if !wasDone {
		now := s.now()
		if err := s.store.SnapshotDone(cur.ID, sn.SizeGB, now); err != nil && !errors.Is(err, ErrNotFound) {
			s.log.ErrorContext(ctx, "sweep: a finished snapshot could not be recorded; the disk is kept", "order_id", o.ID, "err", err)
			return false
		}
		cur.DoneAt = &now
	}
	cur.UsedGB = sn.SizeGB
	return true
}

// askSnapshot asks for the snapshot of the stopped order o's kept disk v,
// kept since since, and records it. One already made (by a sweep that
// could not record it) is taken instead of asking twice.
func (s *Server) askSnapshot(ctx context.Context, do diskArchiveDO, o *Order, v Volume, since time.Time, snaps []orderSnapshot) {
	list, err := do.VolumeSnapshots(ctx, v.ID)
	if err != nil {
		s.snapshotFailed(ctx, o, "its snapshots could not be listed", err)
		return
	}
	var sn VolumeSnapshot
	for _, x := range list {
		known := slices.ContainsFunc(snaps, func(r orderSnapshot) bool { return r.ID == x.ID })
		if !known && x.ResourceID == v.ID && snapshotNamedSince(x.Name, o.ID, since) {
			sn = x
		}
	}
	if sn.ID == "" {
		sn, err = do.CreateVolumeSnapshot(ctx, v.ID, snapshotName(o.ID, s.now()), []string{orderTag(o.ID)})
		if err != nil {
			s.snapshotFailed(ctx, o, "its snapshot could not be made", err)
			return
		}
	}
	s.clearProblem(ctx, snapshotNoAccessKey)
	if err := s.store.AddOrderSnapshot(orderSnapshot{ID: sn.ID, OrderID: o.ID, Name: sn.Name, VolumeID: v.ID, VolumeGB: v.SizeGB, RequestedAt: s.now()}); err != nil {
		s.log.ErrorContext(ctx, "sweep: a disk's snapshot was made but not recorded; the next sweep finds it by its name", "order_id", o.ID, "snapshot", sn.ID, "err", err)
		return
	}
	s.log.InfoContext(ctx, "sweep: asked for a snapshot of a stopped server's disk", "order_id", o.ID, "snapshot", sn.ID)
}

// dropOtherSnapshots deletes every snapshot of order o but keep, which is
// finished and holds its newest data.
func (s *Server) dropOtherSnapshots(ctx context.Context, do diskArchiveDO, o *Order, snaps []orderSnapshot, keep string) {
	if keep == "" {
		return
	}
	for _, sn := range snaps {
		if sn.ID != keep && sn.ID != o.SnapshotID {
			s.dropSnapshot(ctx, do, o, sn.ID)
		}
	}
}

// dropSpareSnapshots deletes the spare copies of the running order o once
// snapshotKeepAfterStart has passed since it ran again.
func (s *Server) dropSpareSnapshots(ctx context.Context, do diskArchiveDO, o *Order, snaps []orderSnapshot) {
	if o.VolumeID == "" || o.VolumeState != volumeWithServer {
		return
	}
	for _, sn := range snaps {
		if sn.SpareSince != nil && s.now().Sub(*sn.SpareSince) >= snapshotKeepAfterStart && sn.ID != o.SnapshotID {
			s.dropSnapshot(ctx, do, o, sn.ID)
		}
	}
}

func (s *Server) dropSnapshot(ctx context.Context, do diskArchiveDO, o *Order, id string) {
	if err := do.DeleteVolumeSnapshot(ctx, id); err != nil {
		s.log.WarnContext(ctx, "sweep: an old snapshot could not be deleted; the next sweep tries again", "order_id", o.ID, "snapshot", id, "err", err)
		return
	}
	if err := s.store.ForgetOrderSnapshot(id); err != nil && !errors.Is(err, ErrNotFound) {
		s.log.ErrorContext(ctx, "sweep: a deleted snapshot could not be forgotten", "order_id", o.ID, "snapshot", id, "err", err)
		return
	}
	s.audit(o.AccountID, "order_snapshot_deleted", "order "+o.ID+" snapshot "+id)
}

// restoreDisk makes the archived order o's disk again from its snapshot,
// before Start creates its server, and records it kept: same name, the
// size it had (or the snapshot's least, if larger), same region, the
// order's tag. A disk of that name that is there already (a try that
// could not record it) is taken instead. On success o's disk is kept.
func (s *Server) restoreDisk(ctx context.Context, o *Order) error {
	do, ok := s.archiveDO()
	if !ok {
		return errors.New("this console's DigitalOcean client can't make disks from snapshots")
	}
	if o.SnapshotID == "" || o.VolumeName == "" {
		return errors.New("the archived disk has no snapshot or name recorded")
	}
	v, found, err := s.volumeByName(ctx, o.VolumeName, o.Region)
	if err != nil {
		return fmt.Errorf("DigitalOcean did not say whether the disk is there: %w", err)
	}
	if found && len(v.DropletIDs) > 0 {
		return fmt.Errorf("a disk named %s is attached to another server", o.VolumeName)
	}
	if !found {
		cctx, cancel := context.WithTimeout(ctx, doTimeout)
		defer cancel()
		sn, err := do.VolumeSnapshot(cctx, o.SnapshotID)
		if err != nil {
			return fmt.Errorf("its snapshot %s could not be read: %w", o.SnapshotID, err)
		}
		if len(sn.Regions) > 0 && !slices.Contains(sn.Regions, o.Region) {
			return fmt.Errorf("its snapshot %s is not in %s", o.SnapshotID, o.Region)
		}
		gb := max(o.VolumeGB, sn.MinDiskSize)
		v, err = do.CreateVolumeFromSnapshot(cctx, VolumeRequest{Name: o.VolumeName, Region: o.Region, SizeGB: gb, Tags: []string{orderTag(o.ID)}}, o.SnapshotID)
		if err != nil {
			return s.noteDiskErr(ctx, fmt.Errorf("DigitalOcean did not make it from snapshot %s: %w", o.SnapshotID, err))
		}
		if v.SizeGB == 0 {
			v.SizeGB = gb
		}
	}
	if v.SizeGB == 0 {
		v.SizeGB = o.VolumeGB
	}
	if err := s.store.RestoreDisk(o.ID, v.ID, v.SizeGB, s.now()); err != nil {
		return fmt.Errorf("the disk %s was made but could not be recorded; the next start takes it by its name: %w", v.ID, err)
	}
	s.audit(o.AccountID, "order_disk_restored", "order "+o.ID+" volume "+v.ID+" snapshot "+o.SnapshotID)
	o.VolumeID, o.VolumeGB, o.VolumeState, o.SnapshotID = v.ID, v.SizeGB, volumeKept, ""
	return nil
}

// diskWords is how the admin order page reads the order's data disk: kept
// with no server, or archived with the data its snapshot holds; "" when it
// is with its server or there is none.
func diskWords(o Order) (words, snapshot string) {
	switch {
	case o.VolumeState == volumeKept && o.VolumeID != "":
		return "kept", ""
	case o.VolumeState == volumeArchived:
		return "archived (" + usedGB(o.SnapshotUsedGB) + " used)", o.SnapshotID
	}
	return "", ""
}

// usedGB is the data a snapshot holds in GB, to a tenth: "1.5 GB", "2 GB".
func usedGB(gb float64) string {
	return strings.TrimSuffix(fmt.Sprintf("%.1f", gb), ".0") + " GB"
}
