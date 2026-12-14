package console

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The DigitalOcean calls that keep a stopped server's data disk as a
// snapshot and make it again (disksnapshot.go). They live apart from
// DOClient, like a test run's, so the one call that deletes a data disk is
// reachable only from the archive sweep. Every one refuses a name that is
// not the console's own: a snapshot's starts with snapshotNamePrefix, a
// data disk's with volumeNamePrefix.

// VolumeSnapshot is what the console reads back about a volume snapshot.
// SizeGB is the data it holds (DigitalOcean's size_gigabytes, 0 while it
// is being made) and MinDiskSize the size of the volume it was taken of.
type VolumeSnapshot struct {
	ID           string
	Name         string
	ResourceID   string
	ResourceType string
	Regions      []string
	MinDiskSize  int
	SizeGB       float64
	CreatedAt    time.Time
	Tags         []string
}

// diskArchiveDO is what keeping a stopped server's disk as a snapshot
// needs of DigitalOcean on top of DOClient. The real client (doAPI) has
// it; a console whose client lacks it keeps stopped servers' disks as
// they are.
type diskArchiveDO interface {
	DOClient
	// CreateVolumeSnapshot asks for a snapshot of volume volumeID named
	// name, which must start with snapshotNamePrefix.
	CreateVolumeSnapshot(ctx context.Context, volumeID, name string, tags []string) (VolumeSnapshot, error)
	// VolumeSnapshots lists the snapshots of volume volumeID.
	VolumeSnapshots(ctx context.Context, volumeID string) ([]VolumeSnapshot, error)
	// VolumeSnapshot reads one snapshot. A 404 wraps errDropletGone.
	VolumeSnapshot(ctx context.Context, id string) (VolumeSnapshot, error)
	// DeleteVolumeSnapshot deletes snapshot id after reading it back and
	// finding it is a volume snapshot named snapshotNamePrefix. One gone
	// already is not an error.
	DeleteVolumeSnapshot(ctx context.Context, id string) error
	// CreateVolumeFromSnapshot makes a data disk (its name starts with
	// volumeNamePrefix) from snapshot snapshotID.
	CreateVolumeFromSnapshot(ctx context.Context, req VolumeRequest, snapshotID string) (Volume, error)
	// DeleteArchivedVolume deletes data disk id after reading it back and
	// finding it is a data disk attached to no droplet. One gone already
	// is not an error. Only the archive sweep calls it, and only once the
	// disk's snapshot is finished.
	DeleteArchivedVolume(ctx context.Context, id string) error
}

type doSnapshot struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	ResourceID   string   `json:"resource_id"`
	ResourceType string   `json:"resource_type"`
	Regions      []string `json:"regions"`
	MinDiskSize  int      `json:"min_disk_size"`
	SizeGB       float64  `json:"size_gigabytes"`
	CreatedAt    string   `json:"created_at"`
	Tags         []string `json:"tags"`
}

func toSnapshot(d doSnapshot) VolumeSnapshot {
	sn := VolumeSnapshot{ID: d.ID, Name: d.Name, ResourceID: d.ResourceID, ResourceType: d.ResourceType, Regions: d.Regions,
		MinDiskSize: d.MinDiskSize, SizeGB: d.SizeGB, Tags: d.Tags}
	if t, err := time.Parse(time.RFC3339, d.CreatedAt); err == nil {
		sn.CreatedAt = t
	}
	return sn
}

// doIDShape is a DigitalOcean volume or snapshot id as the console sends
// it in a path: a UUID (volumeIDShape) or plain digits.
func doIDShape(id string) bool {
	if volumeIDShape.MatchString(id) {
		return true
	}
	if id == "" || len(id) > 32 {
		return false
	}
	_, err := strconv.ParseUint(id, 10, 64)
	return err == nil
}

func (c *doAPI) CreateVolumeSnapshot(ctx context.Context, volumeID, name string, tags []string) (VolumeSnapshot, error) {
	if !volumeIDShape.MatchString(volumeID) || !strings.HasPrefix(name, snapshotNamePrefix) {
		return VolumeSnapshot{}, fmt.Errorf("%w: the console only snapshots its own data disks", errNotSent)
	}
	var out struct {
		Snapshot doSnapshot `json:"snapshot"`
	}
	body := map[string]any{"name": name, "tags": tags}
	if err := c.do(ctx, "create snapshot", http.MethodPost, "/v2/volumes/"+volumeID+"/snapshots", body, &out, http.StatusCreated); err != nil {
		return VolumeSnapshot{}, err
	}
	if out.Snapshot.ID == "" {
		return VolumeSnapshot{}, errors.New("DigitalOcean create snapshot: the answer had no snapshot id")
	}
	return toSnapshot(out.Snapshot), nil
}

func (c *doAPI) VolumeSnapshots(ctx context.Context, volumeID string) ([]VolumeSnapshot, error) {
	if !volumeIDShape.MatchString(volumeID) {
		return nil, fmt.Errorf("%w: that is not a volume id", errNotSent)
	}
	var out []VolumeSnapshot
	for page := 1; page <= doMaxPages; page++ {
		var resp struct {
			Snapshots []doSnapshot `json:"snapshots"`
		}
		path := "/v2/volumes/" + volumeID + "/snapshots?" + url.Values{"per_page": {strconv.Itoa(doPageSize)}, "page": {strconv.Itoa(page)}}.Encode()
		if err := c.do(ctx, "list snapshots", http.MethodGet, path, nil, &resp, http.StatusOK); err != nil {
			return nil, err
		}
		for _, sn := range resp.Snapshots {
			out = append(out, toSnapshot(sn))
		}
		if len(resp.Snapshots) < doPageSize {
			return out, nil
		}
	}
	return nil, errors.New("DigitalOcean list snapshots: more pages than the console reads")
}

func (c *doAPI) VolumeSnapshot(ctx context.Context, id string) (VolumeSnapshot, error) {
	if !doIDShape(id) {
		return VolumeSnapshot{}, fmt.Errorf("%w: that is not a snapshot id", errNotSent)
	}
	var out struct {
		Snapshot doSnapshot `json:"snapshot"`
	}
	if err := c.do(ctx, "read snapshot", http.MethodGet, "/v2/snapshots/"+id, nil, &out, http.StatusOK); err != nil {
		return VolumeSnapshot{}, err
	}
	return toSnapshot(out.Snapshot), nil
}

func (c *doAPI) DeleteVolumeSnapshot(ctx context.Context, id string) error {
	sn, err := c.VolumeSnapshot(ctx, id)
	if errors.Is(err, errDropletGone) {
		return nil
	}
	if err != nil {
		return err
	}
	if sn.ResourceType != "volume" || !strings.HasPrefix(sn.Name, snapshotNamePrefix) {
		return fmt.Errorf("%w: snapshot %s is not one of the console's data disk snapshots", errNotSent, id)
	}
	err = c.do(ctx, "delete snapshot", http.MethodDelete, "/v2/snapshots/"+id, nil, nil, http.StatusNoContent)
	if errors.Is(err, errDropletGone) {
		return nil
	}
	return err
}

func (c *doAPI) CreateVolumeFromSnapshot(ctx context.Context, r VolumeRequest, snapshotID string) (Volume, error) {
	if !strings.HasPrefix(r.Name, volumeNamePrefix) || !doIDShape(snapshotID) {
		return Volume{}, fmt.Errorf("%w: the console only makes its own data disks from its own snapshots", errNotSent)
	}
	// size_gigabytes must be at least the snapshot's min_disk_size; the
	// region is the snapshot's.
	body := map[string]any{
		"name":           r.Name,
		"region":         r.Region,
		"size_gigabytes": r.SizeGB,
		"snapshot_id":    snapshotID,
		"description":    "Hatchyard data disk",
		"tags":           r.Tags,
	}
	var out struct {
		Volume doVolume `json:"volume"`
	}
	if err := c.do(ctx, "create volume from snapshot", http.MethodPost, "/v2/volumes", body, &out, http.StatusCreated, http.StatusAccepted); err != nil {
		return Volume{}, err
	}
	if out.Volume.ID == "" {
		return Volume{}, errors.New("DigitalOcean create volume from snapshot: the answer had no volume id")
	}
	return toVolume(out.Volume), nil
}

func (c *doAPI) DeleteArchivedVolume(ctx context.Context, id string) error {
	if !volumeIDShape.MatchString(id) {
		return fmt.Errorf("%w: that is not a volume id", errNotSent)
	}
	var got struct {
		Volume doVolume `json:"volume"`
	}
	err := c.do(ctx, "read volume", http.MethodGet, "/v2/volumes/"+id, nil, &got, http.StatusOK)
	if errors.Is(err, errDropletGone) {
		return nil
	}
	if err != nil {
		return err
	}
	if !strings.HasPrefix(got.Volume.Name, volumeNamePrefix) || got.Volume.ID != id {
		return fmt.Errorf("%w: volume %s is not a data disk", errNotSent, id)
	}
	if len(got.Volume.DropletIDs) > 0 {
		return fmt.Errorf("%w: volume %s is attached to a server", errNotSent, id)
	}
	err = c.do(ctx, "delete volume", http.MethodDelete, "/v2/volumes/"+id, nil, nil, http.StatusNoContent)
	if errors.Is(err, errDropletGone) {
		return nil
	}
	return err
}
