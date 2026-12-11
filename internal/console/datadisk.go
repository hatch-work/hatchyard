package console

import (
	"context"
	"errors"
	"strings"
)

// The data disk of an ordered server. Before the console creates a droplet,
// it makes one blank block storage volume in the same region and attaches it
// at create; the first-boot script runs hatchyard up --data-disk auto, which
// keeps every app's data on it. The volume is named after the order, so a
// retry finds the one an earlier try made and never makes a second.
//
// The volume is deleted only when the server is deleted on purpose (a
// delete from the server's page or All servers): the order's volume_state
// becomes volumeDelete, and the delete, or else the sweep, removes it. A
// failed try, the clean-up of a failed server and the orphan sweep keep it.
// Servers made before data disks keep running as they are.

// volumeName is the name of the order's data disk.
func volumeName(orderID string) string { return volumeNamePrefix + strings.ToLower(orderID) }

// The order's volume_state.
const (
	volumeKept    = ""        // kept with the server, or there is none
	volumeDelete  = "delete"  // the server was deleted on purpose: delete the disk
	volumeDeleted = "deleted" // the disk is gone
)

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

// orderVolumes is what the droplet of order o attaches at create: its data
// disk, found by name or made now, or nothing when the release it installs
// does not take --data-disk. tier is the team's plan. Any error means no
// droplet may be created on this try.
func (s *Server) orderVolumes(ctx context.Context, o *Order, tier, version string) ([]string, error) {
	if !dataDiskOn(version) {
		return nil, nil
	}
	gb, err := s.dataDiskSize(o.TeamID, tier)
	if err != nil {
		return nil, err
	}
	id, err := s.ensureVolume(ctx, o, gb)
	if err != nil {
		return nil, err
	}
	return []string{id}, nil
}

// ensureVolume is the id of order o's data disk. One that already carries
// its name (an earlier try made it) is reused, whatever its size; otherwise
// a blank one of sizeGB is made. The id is recorded on the order; when that
// fails, the name still finds it.
func (s *Server) ensureVolume(ctx context.Context, o *Order, sizeGB int) (string, error) {
	name := volumeName(o.ID)
	lctx, cancel := context.WithTimeout(ctx, doTimeout)
	vs, err := s.provision.DO.VolumesByName(lctx, name, o.Region)
	cancel()
	if err != nil {
		return "", err
	}
	var id string
	if len(vs) > 0 {
		id = vs[0].ID
	} else {
		cctx, cancel := context.WithTimeout(ctx, doTimeout)
		v, err := s.provision.DO.CreateVolume(cctx, VolumeRequest{Name: name, Region: o.Region, SizeGB: sizeGB, Tags: []string{orderTag(o.ID)}})
		cancel()
		if err != nil {
			return "", err
		}
		id = v.ID
	}
	if o.VolumeID != id {
		if err := s.store.RecordVolume(o.ID, id); err != nil {
			s.log.ErrorContext(ctx, "order: its data disk could not be recorded; its name still finds it", "order_id", o.ID, "volume", id, "err", err)
		} else {
			o.VolumeID = id
		}
	}
	return id, nil
}

// markVolumeForDelete records that order o's server is being deleted on
// purpose, so its data disk goes with it.
func (s *Server) markVolumeForDelete(o *Order) error {
	if err := s.store.MarkVolumeForDelete(o.ID); err != nil {
		return err
	}
	if o.VolumeState == volumeKept {
		o.VolumeState = volumeDelete
	}
	return nil
}

// dropVolume deletes the data disk of order o, whose server was deleted on
// purpose: it detaches it from any droplet still holding it, deletes it and
// marks it deleted. It returns an error when the disk is still there; the
// sweep tries again. Only ever call it for an order whose volume_state is
// volumeDelete.
func (s *Server) dropVolume(ctx context.Context, o *Order) error {
	if o.VolumeState != volumeDelete {
		return errors.New("the server was not deleted on purpose, so its data disk is kept")
	}
	ctx, cancel := context.WithTimeout(ctx, doTimeout)
	defer cancel()
	vs, err := s.provision.DO.VolumesByName(ctx, volumeName(o.ID), o.Region)
	if err != nil {
		return err
	}
	for _, v := range vs {
		for _, d := range v.DropletIDs {
			if err := s.provision.DO.DetachVolume(ctx, v, d); err != nil {
				return err
			}
		}
		if err := s.provision.DO.DeleteVolume(ctx, v); err != nil {
			return err
		}
		s.audit(o.AccountID, "order_disk_deleted", "order "+o.ID+" volume "+v.ID)
	}
	if err := s.store.NoteVolumeDeleted(o.ID); err != nil {
		return err
	}
	o.VolumeState = volumeDeleted
	return nil
}

// dropVolumeNow tries dropVolume right after a deliberate delete. The
// droplet may still be going away, so a disk still attached is left for the
// sweep.
func (s *Server) dropVolumeNow(ctx context.Context, o *Order) {
	if err := s.dropVolume(ctx, o); err != nil {
		s.log.WarnContext(ctx, "order: the server's data disk is left for the sweep to delete", "order_id", o.ID, "err", err)
	}
}
