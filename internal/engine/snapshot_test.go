package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

type fakeSnapshots struct {
	reasons []string
	taken   bool
	err     error
}

func (f *fakeSnapshots) Snapshot(ctx context.Context, app gateway.App, reason string) (bool, error) {
	f.reasons = append(f.reasons, reason)
	return f.taken, f.err
}

func TestSnapshotBeforeRemove(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	app.Placed = true
	h := newHarness(t, app)
	snaps := &fakeSnapshots{taken: true}
	h.e.Snapshots = snaps
	if _, err := h.e.Run(context.Background(), request("remove", app)); err != nil {
		t.Fatal(err)
	}
	if len(snaps.reasons) != 1 || snaps.reasons[0] != "pre-remove" || len(h.c.removed) != 1 {
		t.Fatalf("reasons %v removed %v", snaps.reasons, h.c.removed)
	}

	// A failed snapshot stops a purge, and leaves the app alone.
	h = newHarness(t, app)
	h.e.Snapshots = &fakeSnapshots{err: errors.New("the bucket is gone")}
	req := request("remove", app)
	req.Purge = true
	_, err := h.e.Run(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") || len(h.c.removed) != 0 || h.c.purged || len(h.g.reports) != 0 {
		t.Fatalf("purge after a failed snapshot: %v removed %v reports %v", err, h.c.removed, h.g.reports)
	}
	// ...but not a plain remove, whose data stays on the box.
	if _, err := h.e.Run(context.Background(), request("remove", app)); err != nil || len(h.c.removed) != 1 {
		t.Fatalf("remove after a failed snapshot: %v %v", err, h.c.removed)
	}

	// No backup target: the remove goes on and says so.
	h = newHarness(t, app)
	h.e.Snapshots = &fakeSnapshots{}
	if _, err := h.e.Run(context.Background(), request("remove", app)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.logs.String(), "Backups are not set up") {
		t.Errorf("logs:\n%s", h.logs)
	}
}

func TestSnapshotBeforeUpgrade(t *testing.T) {
	// Postgres requires a snapshot before an upgrade (upgrade.backup).
	app := testApp(t, "db", "postgres")
	app.Placed = true
	h := newHarness(t, app)
	snaps := &fakeSnapshots{err: errors.New("restic stopped with exit code 1")}
	h.e.Snapshots = snaps
	_, err := h.e.Run(context.Background(), request("upgrade", app))
	if err == nil || !strings.Contains(err.Error(), "backup taken first failed") || len(h.c.applies) != 0 {
		t.Fatalf("postgres upgrade after a failed snapshot: %v applies %d", err, len(h.c.applies))
	}
	if len(snaps.reasons) != 1 || snaps.reasons[0] != "pre-upgrade" {
		t.Errorf("reasons %v", snaps.reasons)
	}

	// A first install takes no snapshot.
	app.Placed = false
	h = newHarness(t, app)
	snaps = &fakeSnapshots{taken: true}
	h.e.Snapshots = snaps
	h.e.Run(context.Background(), request("add", app))
	if len(snaps.reasons) != 0 {
		t.Errorf("an install took a snapshot: %v", snaps.reasons)
	}
}
