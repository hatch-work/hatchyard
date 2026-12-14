package console

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// The data disk of an ordered server. Before the console creates a droplet,
// it finds or makes one blank block storage volume in the same region and
// attaches it at create; the first-boot script runs hatchyard up
// --data-disk auto, which keeps every app's data on it. A new disk is named
// after the order, so a retry finds the one an earlier try made and never
// makes a second.
//
// The console never deletes a data disk: it holds the customer's data. When
// the server is removed (a delete on purpose, a failed server the sweep
// removes, a form order whose create failed), DigitalOcean detaches the
// disk as it destroys the droplet, and the console records it kept, with
// when, and raises problemDiskKept for the operators. The team's next
// server in the same region takes that disk again, by its name, instead of
// a new one. Servers made before data disks keep running as they are.

// volumeName is the name of a new data disk for the order.
func volumeName(orderID string) string { return volumeNamePrefix + strings.ToLower(orderID) }

// The order's volume_state.
const (
	volumeWithServer = ""      // with the order's server, or there is none
	volumeKept       = "kept"  // the server is gone; the disk is kept, detached
	volumeMoved      = "moved" // a later order of the team took the disk
	// volumeArchived is a stopped server's disk kept as a snapshot and
	// deleted (disksnapshot.go); Start makes it again.
	volumeArchived = "archived"
)

// problemDiskKept is a data disk kept with no server. It is for the
// operators only, and only says where the disk is: nothing deletes it.
const problemDiskKept = "data_disk_kept"

func diskKeptKey(orderID string) string { return "data-disk-kept:" + orderID }

// dataDiskGB is the size in GB of a new server's data disk, by plan: the
// $19 billing plan (standard), the $49 one (plus) and Enterprise.
var dataDiskGB = map[string]int{
	"standard":     20,
	"plus":         50,
	planEnterprise: 100,
}

// dataDiskSince is the first release whose hatchyard up takes --data-disk.
// A server pinned to an older one gets no data disk.
const dataDiskSince = "v0.3.19"

// dataDiskOn reports whether a server installing release version gets a
// data disk.
func dataDiskOn(version string) bool { return versionAtLeast(version, dataDiskSince) }

// recoveryKeySince is the first release that gets a recovery key the
// console makes and keeps (recoverykey.go), for a server with a data disk.
// hatchyard up takes --recovery-key-file from v0.3.21, but only v0.3.22
// keeps pods away from the metadata service. Before it, the pods of a
// server brought back from its disk run before it registers, so they
// could read the registration token from the user data and fetch the key.
const recoveryKeySince = "v0.3.22"

// dataDiskSize is the data disk size for a new server of teamID, whose
// teams.plan is tier: Enterprise's, else the team's billing plan's, else
// the smallest.
func (s *Server) dataDiskSize(teamID int64, tier string) (int, error) {
	if tier == planEnterprise {
		return dataDiskGB[planEnterprise], nil
	}
	sub, err := s.store.Subscription(teamID)
	if errors.Is(err, ErrNotFound) {
		return dataDiskGB["standard"], nil
	}
	if err != nil {
		return 0, err
	}
	if gb, ok := dataDiskGB[sub.Plan]; ok && sub.Plan != planEnterprise {
		return gb, nil
	}
	return dataDiskGB["standard"], nil
}

// Whether the console's DigitalOcean token may use block storage. A token
// made without the block storage scope gets 403 from /v2/volumes; then new
// servers are made without a data disk, exactly as before data disks, and
// problemDiskNoAccess tells the operators. Adding the scope turns disks on
// again within diskRecheck, with no restart.
type diskAccess int

const (
	diskAccessUnknown diskAccess = iota // not checked, or the check failed
	diskAccessYes                       // the token may use volumes
	diskAccessNo                        // DigitalOcean refused the token
)

// diskAccessState is the last check's answer and when it was made.
type diskAccessState struct {
	mu      sync.Mutex
	access  diskAccess
	checked time.Time
}

// diskRecheck is how long a "no access" answer is kept before it is checked
// again; diskCheckTimeout bounds one check.
const (
	diskRecheck      = 10 * time.Minute
	diskCheckTimeout = 10 * time.Second
)

// problemDiskNoAccess is open while the token cannot use block storage. It
// is for the operators only.
const (
	problemDiskNoAccess = "data_disk_no_access"
	diskNoAccessKey     = "data-disk-no-access"
	diskNoAccessDetail  = "DigitalOcean refuses the console's token for block storage (volumes), so new servers are made without a data disk. " +
		"Give the token block storage read and write scope. The console checks again every 10 minutes and gives new servers a data disk once it can."
)

// errDiskAccessUnknown refuses a try while it is not known whether the
// token may use block storage; the try is made again later.
var errDiskAccessUnknown = errors.New("DigitalOcean did not answer whether the console's token may use block storage")

// diskAccessOf reads a volume request's error: 401 or 403 is no access, no
// error is access, anything else is unknown.
func diskAccessOf(err error) diskAccess {
	if err == nil {
		return diskAccessYes
	}
	var de *doError
	if errors.As(err, &de) && (de.status == http.StatusUnauthorized || de.status == http.StatusForbidden) {
		return diskAccessNo
	}
	return diskAccessUnknown
}

// checkDiskAccess asks DigitalOcean whether the token may use block storage,
// keeps the answer, and opens or clears problemDiskNoAccess.
func (s *Server) checkDiskAccess(ctx context.Context) diskAccess {
	cctx, cancel := context.WithTimeout(ctx, diskCheckTimeout)
	err := s.provision.DO.CheckVolumeAccess(cctx)
	cancel()
	a := diskAccessOf(err)
	if a == diskAccessUnknown {
		s.log.WarnContext(ctx, "data disks: DigitalOcean did not answer whether the token may use block storage; checked again when needed", "err", err)
	}
	s.setDiskAccess(ctx, a)
	return a
}

// setDiskAccess keeps a, checked now, and opens or clears
// problemDiskNoAccess to match. An unknown answer leaves the problem as it
// is.
func (s *Server) setDiskAccess(ctx context.Context, a diskAccess) {
	st := &s.diskAccess
	st.mu.Lock()
	was := st.access
	st.access, st.checked = a, s.now()
	st.mu.Unlock()
	switch a {
	case diskAccessNo:
		if was != diskAccessNo {
			s.log.ErrorContext(ctx, "data disks: DigitalOcean refuses the token for block storage, so new servers get no data disk; give the token block storage read and write scope")
		}
		s.raiseProblem(ctx, diskNoAccessKey, problemDiskNoAccess, 0, diskNoAccessDetail)
	case diskAccessYes:
		if was != diskAccessYes {
			s.log.InfoContext(ctx, "data disks: the token may use block storage, so new servers get a data disk")
		}
		s.clearProblem(ctx, diskNoAccessKey)
	}
}

// diskAccessNow is whether the token may use block storage, as a new
// server needs it now: "access" is kept, "no access" is checked again once
// diskRecheck has passed, and "unknown" is checked again every time.
func (s *Server) diskAccessNow(ctx context.Context) diskAccess {
	st := &s.diskAccess
	st.mu.Lock()
	a, at := st.access, st.checked
	st.mu.Unlock()
	if a == diskAccessYes || (a == diskAccessNo && s.now().Sub(at) < diskRecheck) {
		return a
	}
	return s.checkDiskAccess(ctx)
}

// sweepDiskAccess runs from SweepOrders, so the first check is made at
// startup, in the background, and the problem clears once the scope is
// added even with no order waiting. It checks only while disks are on for
// the pinned release and access is not known to be there.
func (s *Server) sweepDiskAccess(ctx context.Context) {
	if !dataDiskOn(pinnedVersion(s.provision.Version)) {
		return
	}
	s.diskAccessNow(ctx)
}

// orderDataDisk is whether a new server installing release version gets a
// data disk: when the release takes --data-disk and the token may use
// block storage. Its answer goes both to orderVolumes and to the server's
// first-boot script, so the volume list and the --data-disk flag always
// agree. errDiskAccessUnknown refuses the try.
func (s *Server) orderDataDisk(ctx context.Context, version string) (bool, error) {
	if !dataDiskOn(version) {
		return false, nil
	}
	switch s.diskAccessNow(ctx) {
	case diskAccessYes:
		return true, nil
	case diskAccessNo:
		return false, nil
	}
	return false, errDiskAccessUnknown
}

// noteDiskErr turns data disks off when a volume request of an order is
// refused for the token (401 or 403): the scope was taken away after the
// last check. This try is still refused; the next goes without a disk.
func (s *Server) noteDiskErr(ctx context.Context, err error) error {
	if err != nil && diskAccessOf(err) == diskAccessNo {
		s.setDiskAccess(ctx, diskAccessNo)
	}
	return err
}

// noteCreateDiskErr turns data disks off when DigitalOcean refused a
// droplet create that listed volumes for a block storage permission (401
// or 403 naming block_storage, such as block_storage_action:create): the
// token lists and creates volumes but may not attach them. This try is
// still refused; the next goes without a disk, and the access check runs
// again after diskRecheck.
func (s *Server) noteCreateDiskErr(ctx context.Context, err error, volumes []string) {
	var de *doError
	if len(volumes) == 0 || !errors.As(err, &de) || !strings.Contains(de.msg, "block_storage") {
		return
	}
	if diskAccessOf(err) == diskAccessNo {
		s.setDiskAccess(ctx, diskAccessNo)
	}
}

// orderVolumes is what the droplet of order o attaches at create: its data
// disk, or nothing when disk is false (orderDataDisk decides it, and the
// same answer sets --data-disk in the server's first-boot script).
// The disk is, in order: the one already recorded on o (an earlier try
// found or made it), a disk kept from an earlier server of the team in the
// same region, a disk carrying o's own name (an earlier try made it but
// could not record it), or a new blank one of the plan's size. tier is the
// team's plan. Any error means no droplet may be created on this try.
func (s *Server) orderVolumes(ctx context.Context, o *Order, tier string, disk bool) ([]string, error) {
	if !disk {
		return nil, nil
	}
	if o.VolumeName != "" {
		if v, ok, err := s.volumeByName(ctx, o.VolumeName, o.Region); err != nil {
			return nil, s.noteDiskErr(ctx, err)
		} else if ok {
			return []string{v.ID}, nil
		}
	}
	if id, ok := s.takeKeptVolume(ctx, o); ok {
		return []string{id}, nil
	}
	gb, err := s.dataDiskSize(o.TeamID, tier)
	if err != nil {
		return nil, err
	}
	name := volumeName(o.ID)
	v, ok, err := s.volumeByName(ctx, name, o.Region)
	if err != nil {
		return nil, s.noteDiskErr(ctx, err)
	}
	if !ok {
		cctx, cancel := context.WithTimeout(ctx, doTimeout)
		v, err = s.provision.DO.CreateVolume(cctx, VolumeRequest{Name: name, Region: o.Region, SizeGB: gb, Tags: []string{orderTag(o.ID)}})
		cancel()
		if err != nil {
			return nil, s.noteDiskErr(ctx, err)
		}
		if v.Name == "" {
			v.Name = name
		}
		if v.SizeGB == 0 {
			v.SizeGB = gb
		}
	}
	if err := s.store.RecordVolume(o.ID, v.ID, v.Name, v.SizeGB); err != nil {
		s.log.ErrorContext(ctx, "order: its data disk could not be recorded; its name still finds it", "order_id", o.ID, "volume", v.ID, "err", err)
	} else {
		o.VolumeID, o.VolumeName, o.VolumeGB = v.ID, v.Name, v.SizeGB
	}
	return []string{v.ID}, nil
}

// volumeByName is the data disk named name in region, if there is one.
func (s *Server) volumeByName(ctx context.Context, name, region string) (Volume, bool, error) {
	lctx, cancel := context.WithTimeout(ctx, doTimeout)
	defer cancel()
	vs, err := s.provision.DO.VolumesByName(lctx, name, region)
	if err != nil || len(vs) == 0 {
		return Volume{}, false, err
	}
	return vs[0], true, nil
}

// takeKeptVolume gives order o the newest disk kept from an earlier server
// of its team in its region, when DigitalOcean still has it and no droplet
// holds it. It returns the disk's id, or false when there is none to take;
// then o gets a disk of its own.
func (s *Server) takeKeptVolume(ctx context.Context, o *Order) (string, bool) {
	// A server with a recovery key looks only at kept disks of its own
	// address (carryRecoveryKey says why).
	slug := ""
	if _, err := s.store.OrderRecoveryKey(o.ID); err == nil {
		slug = o.Slug
	} else if !errors.Is(err, ErrNotFound) {
		s.log.ErrorContext(ctx, "order: its recovery key could not be read, so it gets a new data disk", "order_id", o.ID, "err", err)
		return "", false
	}
	kept, err := s.store.TeamKeptVolume(o.TeamID, o.Region, slug, o.ID)
	if errors.Is(err, ErrNotFound) {
		if slug != "" {
			if other, err := s.store.TeamKeptVolume(o.TeamID, o.Region, "", o.ID); err == nil {
				s.log.InfoContext(ctx, "order: the team's kept data disk is not reused, so it gets a new one", "order_id", o.ID, "kept_order", other.ID,
					"why", "the kept disk belongs to another workspace address")
			}
		}
		return "", false
	}
	if err != nil {
		s.log.ErrorContext(ctx, "order: the team's kept data disks could not be read, so it gets a new one", "order_id", o.ID, "err", err)
		return "", false
	}
	v, ok, err := s.volumeByName(ctx, kept.VolumeName, kept.Region)
	if err != nil {
		s.log.ErrorContext(ctx, "order: the team's kept data disk could not be looked up, so it gets a new one", "order_id", o.ID, "kept_order", kept.ID, "err", err)
		return "", false
	}
	if !ok || v.ID != kept.VolumeID || len(v.DropletIDs) > 0 {
		s.log.WarnContext(ctx, "order: the team's kept data disk is not free at DigitalOcean, so it gets a new one", "order_id", o.ID, "kept_order", kept.ID)
		return "", false
	}
	// A new server with a recovery key runs hatchyard up's restore path
	// on a disk that holds a setup record, which refuses a wrong key or
	// another domain. So such a server takes a kept disk only from an
	// order of the same address that has a key, and takes that key.
	carried, why, err := s.carryRecoveryKey(o, &kept)
	if err != nil {
		s.log.ErrorContext(ctx, "order: the kept data disk's recovery key could not be read, so it gets a new disk", "order_id", o.ID, "kept_order", kept.ID, "err", err)
		return "", false
	}
	if why != "" {
		s.log.InfoContext(ctx, "order: the team's kept data disk is not reused, so it gets a new one", "order_id", o.ID, "kept_order", kept.ID, "why", why)
		return "", false
	}
	if err := s.store.MoveVolume(kept.ID, o.ID, v.ID, kept.VolumeName, kept.VolumeGB, carried); err != nil {
		// Another order took it first.
		return "", false
	}
	o.VolumeID, o.VolumeName, o.VolumeGB, o.VolumeState = v.ID, kept.VolumeName, kept.VolumeGB, volumeWithServer
	s.clearProblem(ctx, diskKeptKey(kept.ID))
	s.audit(o.AccountID, "order_disk_reused", "order "+o.ID+" takes the data disk of order "+kept.ID)
	return v.ID, true
}

// keepVolume records that order o's server is gone and its data disk is
// kept, detached, and raises problemDiskKept. DigitalOcean detaches a
// volume when it destroys the droplet, so nothing else is needed. An order
// with no disk recorded is left as it is.
func (s *Server) keepVolume(ctx context.Context, o *Order) {
	if o.VolumeID == "" || o.VolumeState != volumeWithServer {
		return
	}
	now := s.now()
	if err := s.store.KeepVolume(o.ID, now); err != nil {
		if !errors.Is(err, ErrNotFound) {
			s.log.ErrorContext(ctx, "order: its kept data disk could not be recorded; the sweep tries again", "order_id", o.ID, "err", err)
		}
		return
	}
	o.VolumeState, o.VolumeDetachedAt = volumeKept, &now
	s.audit(o.AccountID, "order_disk_kept", "order "+o.ID+" volume "+o.VolumeID)
	s.raiseDiskKept(ctx, o)
}

// raiseDiskKept opens problemDiskKept for o, whose disk is kept with no
// server: the order, the team, the size and the region. It tells nobody to
// delete it.
func (s *Server) raiseDiskKept(ctx context.Context, o *Order) {
	team := fmt.Sprintf("team %d", o.TeamID)
	if t, err := s.store.Team(o.TeamID); err == nil {
		team = fmt.Sprintf("team %s (%d)", t.Name, o.TeamID)
	}
	since := ""
	if o.VolumeDetachedAt != nil {
		since = " since " + day(*o.VolumeDetachedAt)
	}
	s.raiseProblem(ctx, diskKeptKey(o.ID), problemDiskKept, o.TeamID,
		fmt.Sprintf("A data disk is kept with no server%s: order %s, %s, %d GB in %s (volume %s). It holds the team's data; the team's next server in that region uses it again.",
			since, o.ID, team, o.VolumeGB, o.Region, o.VolumeName))
}

// sweepKeptVolumes runs from SweepOrders. A deleted order whose disk is
// still recorded as with its server is marked kept, and every kept disk has
// its problem open; a disk taken again has its problem cleared. A stopped
// server's disk is kept on purpose, to start it again (stopstart.go), so
// it has no problem.
func (s *Server) sweepKeptVolumes(ctx context.Context, all []adminOrder) {
	open := map[string]bool{}
	for _, ao := range all {
		o := ao.Order
		if o.State == orderDeleted && o.VolumeID != "" && o.VolumeState == volumeWithServer {
			s.keepVolume(ctx, &o)
		}
		if o.VolumeState == volumeKept && o.State != orderStopped && o.State != orderStopping {
			open[diskKeptKey(o.ID)] = true
			s.raiseDiskKept(ctx, &o)
		}
	}
	s.clearProblemsExcept(ctx, problemDiskKept, open)
}

// keepVolumeIfNoServer is keepVolume for a failed order whose server may
// never have been made: only when no droplet carries its tag. Otherwise the
// sweep keeps the disk once it removes that server.
func (s *Server) keepVolumeIfNoServer(ctx context.Context, o *Order) {
	if o.VolumeID == "" {
		return
	}
	lctx, cancel := context.WithTimeout(ctx, doTimeout)
	ds, err := s.provision.DO.DropletsByTag(lctx, orderTag(o.ID))
	cancel()
	if err != nil {
		s.log.WarnContext(ctx, "order: its servers could not be looked up, so its data disk stays recorded with it", "order_id", o.ID, "err", err)
		return
	}
	if len(ds) == 0 {
		s.keepVolume(ctx, o)
	}
}
