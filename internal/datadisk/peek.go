package datadisk

import (
	"context"
	"fmt"
)

// peekView is where Peek mounts a disk read-only for a look.
const peekView = "/run/hatchyard-peek"

// Peek lets look read the disk spec names (Auto or a path) before anything
// on the machine is changed: no format, no mount at the mount point, no
// fstab line, no drop-in, no guard. look gets the folder the disk's root is
// seen at: the mount point when the disk is mounted there already, or else
// a temporary read-only mount (noexec, nosuid, nodev) that is taken off
// again, with its empty folder, before Peek returns.
//
// A disk that does not carry Hatchyard's file system yet (a blank disk)
// holds nothing to read: look is not called and found is false.
func (m *Manager) Peek(ctx context.Context, spec string, look func(root string) error) (found bool, err error) {
	d, err := m.Choose(ctx, spec)
	if err != nil {
		return false, err
	}
	if d.Blank || d.UUID == "" {
		return false, nil
	}
	ms, err := m.mounts()
	if err != nil {
		return false, err
	}
	if _, ok := mountAt(ms, m.Layout.MountPoint); ok {
		if !m.ourMount(d.MountedAt) {
			return false, fmt.Errorf("Something else is mounted at %s, so Hatchyard did not look at %s. Unmount it, then run again", m.Layout.MountPoint, d.Name())
		}
		return true, look(m.Layout.MountPoint)
	}
	view := m.Layout.PeekView
	if view == "" {
		view = peekView
	}
	if _, ok := mountAt(ms, view); ok {
		return false, fmt.Errorf("Something is mounted at %s (perhaps left by a run that was cut off), so Hatchyard did not look at %s. Unmount it with: sudo umount %s, then run again", view, d.Name(), view)
	}
	if err := m.Host.MkdirAll(view, 0o700); err != nil {
		return false, fmt.Errorf("could not make %s: %v", view, err)
	}
	if _, err := m.Host.Run(ctx, "mount", "-t", "ext4", "-o", "ro,noexec,nosuid,nodev", d.Device, view); err != nil {
		_ = m.Host.Remove(view)
		return false, fmt.Errorf("could not mount %s read-only to look at it: %w", d.Name(), err)
	}
	defer func() {
		// Taken off even after Ctrl-C.
		if _, uerr := m.Host.Run(context.WithoutCancel(ctx), "umount", view); uerr != nil {
			if err == nil {
				err = fmt.Errorf("could not unmount %s from %s (%v); unmount it with: sudo umount %s", d.Name(), view, uerr, view)
			}
			return
		}
		_ = m.Host.Remove(view)
	}()
	return true, look(view)
}
