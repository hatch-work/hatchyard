package datadisk

import (
	"context"
	"errors"
	"fmt"
	"path"
)

// SetupDir is the folder on the disk that holds the setup record
// (internal/setuprecord).
func (l Layout) SetupDir() string { return path.Join(l.MountPoint, "setup") }

// SetupRecord is the setup record's file on the disk.
func (l Layout) SetupRecord() string { return path.Join(l.SetupDir(), "record") }

// K3sActive says whether k3s runs.
func (m *Manager) K3sActive(ctx context.Context) bool {
	_, err := m.Host.Run(ctx, "systemctl", "is-active", "--quiet", m.Layout.K3sUnit)
	return err == nil
}

// Stop stops every app gently (Drain), then k3s and the containers it
// leaves running, as move-data does before it copies. With k3s already
// stopped it only stops the containers.
func (mv *Mover) Stop(ctx context.Context) error { return mv.stop(ctx) }

// Start starts k3s, lets the apps run on this machine again (Uncordon) and
// waits for every one of them (WaitApps).
func (mv *Mover) Start(ctx context.Context) error { return mv.start(ctx) }

// ErrK3sRuns is an unmount asked for while k3s runs.
var ErrK3sRuns = errors.New("k3s still runs, so the data disk was not unmounted. Stop it first: sudo hatchyard park")

// Unmount writes everything still in memory to the disks (sync), then
// unmounts k3s's storage bind and the data disk, in that order. Nothing
// on the disk is touched, and /etc/fstab and the drop-in stay: a reboot
// mounts the disk again. k3s must be stopped. Mounts already gone are
// fine; it reports what it unmounted.
func (m *Manager) Unmount(ctx context.Context) error {
	if m.K3sActive(ctx) {
		return ErrK3sRuns
	}
	if err := m.noStackedMounts(); err != nil {
		return err
	}
	if _, err := m.Host.Run(ctx, "sync"); err != nil {
		return fmt.Errorf("could not write what is still in memory to the disk (sync): %w", err)
	}
	for _, p := range []string{m.Layout.StorageDir, m.Layout.MountPoint} {
		ms, err := m.mounts()
		if err != nil {
			return err
		}
		if _, ok := mountAt(ms, p); !ok {
			continue
		}
		if _, err := m.Host.Run(ctx, "umount", p); err != nil {
			return fmt.Errorf("could not unmount %s (%v). See what still uses it with: sudo fuser -vm %s; then run again", p, err, p)
		}
		m.log("Unmounted %s.", p)
	}
	ms, err := m.mounts()
	if err != nil {
		return err
	}
	for _, p := range []string{m.Layout.StorageDir, m.Layout.MountPoint} {
		if _, ok := mountAt(ms, p); ok {
			return fmt.Errorf("%s is still mounted after it was unmounted (two mounts were stacked there?). Check with: findmnt %s", p, p)
		}
	}
	return nil
}
