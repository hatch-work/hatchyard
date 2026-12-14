package console

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

const (
	testVolID  = "6e1b2c3d-0000-4000-8000-000000000001"
	testSnapID = "5a1b2c3d-0000-4000-8000-000000000009"
)

// The snapshot calls go to the documented paths with the documented
// bodies, and read the answers' fields.
func TestDOClientSnapshots(t *testing.T) {
	d, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/v2/volumes/"+testVolID+"/snapshots":
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"snapshot":{"id":"` + testSnapID + `","name":"hatchyard-snap-ab-20261213-120000","resource_id":"` + testVolID + `",
				"resource_type":"volume","regions":["nyc3"],"min_disk_size":20,"size_gigabytes":0,"created_at":"2026-12-13T12:00:00Z","tags":["hatchyard-order-ab"]}}`))
		case r.Method == "GET" && r.URL.Path == "/v2/volumes/"+testVolID+"/snapshots":
			w.Write([]byte(`{"snapshots":[{"id":"` + testSnapID + `","name":"hatchyard-snap-ab-20261213-120000","resource_id":"` + testVolID + `","resource_type":"volume"}]}`))
		case r.Method == "GET" && r.URL.Path == "/v2/snapshots/"+testSnapID:
			w.Write([]byte(`{"snapshot":{"id":"` + testSnapID + `","name":"hatchyard-snap-ab-20261213-120000","resource_id":"` + testVolID + `",
				"resource_type":"volume","regions":["nyc3"],"min_disk_size":20,"size_gigabytes":1.25}}`))
		case r.Method == "DELETE" && r.URL.Path == "/v2/snapshots/"+testSnapID:
			w.WriteHeader(http.StatusNoContent)
		case r.Method == "POST" && r.URL.Path == "/v2/volumes":
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"volume":{"id":"6e1b2c3d-0000-4000-8000-000000000002","name":"hatchyard-data-ab","size_gigabytes":20,"region":{"slug":"nyc3"}}}`))
		case r.Method == "GET" && r.URL.Path == "/v2/volumes/"+testVolID:
			w.Write([]byte(`{"volume":{"id":"` + testVolID + `","name":"hatchyard-data-ab","size_gigabytes":20,"droplet_ids":[],"region":{"slug":"nyc3"}}}`))
		case r.Method == "DELETE" && r.URL.Path == "/v2/volumes/"+testVolID:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ctx := context.Background()
	sn, err := c.CreateVolumeSnapshot(ctx, testVolID, "hatchyard-snap-ab-20261213-120000", []string{"hatchyard-order-ab"})
	if err != nil || sn.ID != testSnapID || sn.ResourceID != testVolID || sn.MinDiskSize != 20 || sn.SizeGB != 0 || sn.CreatedAt.IsZero() {
		t.Fatalf("create: %+v %v", sn, err)
	}
	if b := d.body[0]; b["name"] != "hatchyard-snap-ab-20261213-120000" || len(b["tags"].([]any)) != 1 {
		t.Fatalf("create body: %v", b)
	}
	if list, err := c.VolumeSnapshots(ctx, testVolID); err != nil || len(list) != 1 || list[0].ID != testSnapID {
		t.Fatalf("list: %+v %v", list, err)
	}
	if sn, err := c.VolumeSnapshot(ctx, testSnapID); err != nil || sn.SizeGB != 1.25 || !snapshotFinished(sn, Volume{ID: testVolID, SizeGB: 20}) {
		t.Fatalf("read: %+v %v", sn, err)
	}
	if err := c.DeleteVolumeSnapshot(ctx, testSnapID); err != nil {
		t.Fatalf("delete snapshot: %v", err)
	}
	v, err := c.CreateVolumeFromSnapshot(ctx, VolumeRequest{Name: "hatchyard-data-ab", Region: "nyc3", SizeGB: 20, Tags: []string{"hatchyard-order-ab"}}, testSnapID)
	if err != nil || v.ID == "" {
		t.Fatalf("restore: %+v %v", v, err)
	}
	b := d.body[len(d.body)-1]
	if b["snapshot_id"] != testSnapID || b["size_gigabytes"] != float64(20) || b["region"] != "nyc3" || b["name"] != "hatchyard-data-ab" {
		t.Fatalf("restore body: %v", b)
	}
	if err := c.DeleteArchivedVolume(ctx, testVolID); err != nil {
		t.Fatalf("delete volume: %v", err)
	}
	if r := d.reqs[len(d.reqs)-1]; r.Method != "DELETE" || r.URL.Path != "/v2/volumes/"+testVolID {
		t.Fatalf("last request %s %s", r.Method, r.URL.Path)
	}
}

// Nothing reaches DigitalOcean for a name or id that is not the console's
// own, and an attached disk or a foreign snapshot is never deleted.
func TestDOClientSnapshotGuards(t *testing.T) {
	d, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/v2/volumes/"+testVolID:
			w.Write([]byte(`{"volume":{"id":"` + testVolID + `","name":"hatchyard-data-ab","droplet_ids":[42]}}`))
		case r.Method == "GET" && r.URL.Path == "/v2/snapshots/"+testSnapID:
			w.Write([]byte(`{"snapshot":{"id":"` + testSnapID + `","name":"production-backup","resource_type":"volume"}}`))
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	})
	ctx := context.Background()
	for name, err := range map[string]error{
		"snapshot name": func() error { _, err := c.CreateVolumeSnapshot(ctx, testVolID, "backup", nil); return err }(),
		"volume id": func() error {
			_, err := c.CreateVolumeSnapshot(ctx, "../droplets", "hatchyard-snap-x", nil)
			return err
		}(),
		"restore name": func() error {
			_, err := c.CreateVolumeFromSnapshot(ctx, VolumeRequest{Name: "production-db"}, testSnapID)
			return err
		}(),
		"delete id": c.DeleteArchivedVolume(ctx, "../droplets"),
	} {
		if !errors.Is(err, errNotSent) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(d.reqs) != 0 {
		t.Fatalf("%d requests reached DigitalOcean", len(d.reqs))
	}
	if err := c.DeleteArchivedVolume(ctx, testVolID); !errors.Is(err, errNotSent) {
		t.Errorf("an attached disk: %v", err)
	}
	if err := c.DeleteVolumeSnapshot(ctx, testSnapID); !errors.Is(err, errNotSent) {
		t.Errorf("a foreign snapshot: %v", err)
	}
	for _, r := range d.reqs {
		if r.Method == "DELETE" {
			t.Fatalf("a delete reached DigitalOcean: %s", r.URL.Path)
		}
	}
}

// Every page of a volume's snapshots is read.
func TestDOClientListsEverySnapshotPage(t *testing.T) {
	_, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/volumes/"+testVolID+"/snapshots" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		n := doPageSize
		if r.URL.Query().Get("page") == "2" {
			n = 1
		}
		var b strings.Builder
		b.WriteString(`{"snapshots":[`)
		for i := range n {
			if i > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, `{"id":"p%s-%d","name":"hatchyard-snap-x"}`, r.URL.Query().Get("page"), i)
		}
		b.WriteString(`]}`)
		w.Write([]byte(b.String()))
	})
	list, err := c.VolumeSnapshots(context.Background(), testVolID)
	if err != nil || len(list) != doPageSize+1 || list[doPageSize].ID != "p2-0" {
		t.Fatalf("%d snapshots, %v", len(list), err)
	}
}
