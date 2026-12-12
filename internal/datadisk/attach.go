package datadisk

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
)

// ErrStorageHasData is a server whose apps already keep data on the root
// disk: only move-data may bring it over, with the apps stopped.
var ErrStorageHasData = errors.New("This server's apps already keep their data on the root disk. Moving it to the data disk stops every app for a few minutes; do it with: sudo hatchyard move-data --data-disk auto")

// mounts reads the machine's mounts.
func (m *Manager) mounts() ([]mountEntry, error) {
	data, err := m.Host.ReadFile(mountinfoPath)
	if err != nil {
		return nil, fmt.Errorf("could not read this machine's mounts: %v", err)
	}
	return parseMountinfo(data), nil
}

// State is how the data disk stands on the machine now.
type State struct {
	// Mounted: a file system is mounted at the mount point.
	Mounted bool
	// Marker: the marker file is on it.
	Marker bool
	// Bound: k3s's storage folder is the disk's storage folder.
	Bound bool
	// Size and Used are the disk's file system's, when Mounted.
	Size, Used uint64
}

// Ready says the disk is mounted, marked and holds k3s's storage.
func (s State) Ready() bool { return s.Mounted && s.Marker && s.Bound }

// Percent is how full the disk is, 0 to 100.
func (s State) Percent() int {
	if s.Size == 0 {
		return 0
	}
	return int(s.Used * 100 / s.Size)
}

// Problem says, in plain words for an operator, what is wrong with a disk
// that is expected; "" when nothing is.
func (s State) Problem(l Layout) string {
	switch {
	case !s.Mounted:
		return fmt.Sprintf("The data disk is not mounted at %s, so k3s and the apps are held stopped rather than write to the root disk. Check that the disk is attached to the server: k3s mounts it and starts by itself within a minute of it being there. To try at once: sudo systemctl restart k3s", l.MountPoint)
	case !s.Marker:
		return fmt.Sprintf("The disk mounted at %s has no Hatchyard marker (%s), so it may not be this server's data disk. k3s is held stopped. Check which disk is attached.", l.MountPoint, l.Marker())
	case !s.Bound:
		return fmt.Sprintf("k3s's storage folder %s is not bound to the data disk, so k3s is held stopped. Run: sudo systemctl restart k3s (it binds the folder first)", l.StorageDir)
	}
	return ""
}

// Status reads how the data disk stands.
func (m *Manager) Status() (State, error) {
	ms, err := m.mounts()
	if err != nil {
		return State{}, err
	}
	var s State
	disk, ok := mountAt(ms, m.Layout.MountPoint)
	s.Mounted = ok
	if !ok {
		return s, nil
	}
	s.Marker = m.Host.Exists(m.Layout.Marker())
	if st, ok := mountAt(ms, m.Layout.StorageDir); ok && st.Dev == disk.Dev && st.Root == strings.TrimSuffix(disk.Root, "/")+"/storage" {
		s.Bound = true
	}
	if size, used, err := m.Host.Usage(m.Layout.MountPoint); err == nil {
		s.Size, s.Used = size, used
	}
	return s, nil
}

// Prepare formats a blank disk (ext4, label hatchyard-data), mounts it at
// the mount point, and puts the marker and the storage folder on it. A
// disk that already carries Hatchyard's file system is only mounted. It
// returns the disk with its UUID.
//
// check, when not nil, looks at the mounted disk before anything is
// written to it. When it refuses, the disk is unmounted again, left
// exactly as it was, and its refusal is returned.
func (m *Manager) Prepare(ctx context.Context, d Disk, check func(Disk) error) (Disk, error) {
	if d.Blank {
		if err := m.stillBlank(ctx, d); err != nil {
			return d, err
		}
		m.log("Formatting %s (%s) as ext4, labelled %s…", d.Name(), HumanBytes(d.Size), Label)
		if _, err := m.Host.Run(ctx, "mkfs.ext4", "-q", "-L", Label, "-m", "1", d.Device); err != nil {
			return d, fmt.Errorf("could not format %s: %w", d.Name(), err)
		}
		p, err := m.probeDevice(ctx, d.Device)
		if err != nil {
			return d, err
		}
		if !p.ours() || p.UUID == "" {
			return d, fmt.Errorf("%s was formatted, but blkid does not find Hatchyard's file system on it", d.Name())
		}
		d.Blank, d.UUID = false, p.UUID
	}
	if d.UUID == "" {
		return d, fmt.Errorf("%s has no file system UUID", d.Name())
	}
	ms, err := m.mounts()
	if err != nil {
		return d, err
	}
	if _, ok := mountAt(ms, m.Layout.MountPoint); ok {
		if !m.ourMount(d.MountedAt) {
			return d, fmt.Errorf("Something else is mounted at %s, so Hatchyard did not mount %s there. Unmount it, then run again", m.Layout.MountPoint, d.Name())
		}
	} else {
		if err := m.emptyGuardedDir(ctx, m.Layout.MountPoint, 0o755); err != nil {
			return d, err
		}
		m.log("Mounting the data disk at %s…", m.Layout.MountPoint)
		if _, err := m.Host.Run(ctx, "mount", "-t", "ext4", "-o", "defaults", d.Device, m.Layout.MountPoint); err != nil {
			return d, fmt.Errorf("could not mount %s at %s: %w", d.Name(), m.Layout.MountPoint, err)
		}
		d.MountedAt = m.Layout.MountPoint
	}
	if check != nil {
		if err := check(d); err != nil {
			unmounted, rerr := m.release(ctx)
			switch {
			case rerr != nil:
				return d, fmt.Errorf("%w. Also, %v", err, rerr)
			case unmounted:
				return d, fmt.Errorf("%w. The disk was unmounted again", err)
			}
			return d, fmt.Errorf("%w. The disk stays mounted at %s, as k3s's storage is bound to it", err, m.Layout.MountPoint)
		}
	}
	if !m.Host.Exists(m.Layout.Marker()) {
		if err := m.Host.WriteFile(m.Layout.Marker(), []byte(markerText(d.UUID)), 0o644); err != nil {
			return d, fmt.Errorf("could not write the marker %s: %v", m.Layout.Marker(), err)
		}
	}
	if err := m.Host.MkdirAll(m.Layout.DiskStorage(), 0o700); err != nil {
		return d, fmt.Errorf("could not make %s: %v", m.Layout.DiskStorage(), err)
	}
	return d, nil
}

// markerText is what the marker file says on the disk with this UUID.
func markerText(uuid string) string {
	return fmt.Sprintf("This disk holds a Hatchyard server's app data (filesystem %s).\nDo not remove this file: k3s does not start without it.\n", uuid)
}

// release unmounts the disk from the mount point again, unless k3s's
// storage is bound to it, and takes the guard off the empty mount point
// when no boot setting expects the disk there. Nothing on the disk is
// touched.
//
// It reports whether it unmounted the disk; false with no error is a disk
// k3s's storage is bound to, or none mounted.
func (m *Manager) release(ctx context.Context) (bool, error) {
	ms, err := m.mounts()
	if err != nil {
		return false, err
	}
	if _, ok := mountAt(ms, m.Layout.StorageDir); ok {
		return false, nil
	}
	unmounted := false
	if _, ok := mountAt(ms, m.Layout.MountPoint); ok {
		if _, err := m.Host.Run(ctx, "umount", m.Layout.MountPoint); err != nil {
			return false, fmt.Errorf("could not unmount the disk from %s again (%v); unmount it with: sudo umount %s", m.Layout.MountPoint, err, m.Layout.MountPoint)
		}
		m.log("Unmounted the disk from %s again.", m.Layout.MountPoint)
		unmounted = true
	}
	if !m.Host.Exists(m.Layout.DropIn) {
		m.unguard(ctx, m.Layout.MountPoint)
	}
	return unmounted, nil
}

// diskLook is what is at the root of the mounted disk.
type diskLook struct {
	// others are the names that are not Hatchyard's: anything but
	// lost+found, the storage folder and the marker.
	others []string
	// storageData: the storage folder holds something.
	storageData bool
	// marker: the marker file is there; markerOurs: it names this disk's
	// file system.
	marker, markerOurs bool
}

// look reads what is at the root of the disk mounted at the mount point.
func (m *Manager) look(d Disk) (diskLook, error) {
	var l diskLook
	names, err := m.Host.Entries(m.Layout.MountPoint)
	if err != nil {
		return l, fmt.Errorf("could not read what is on %s: %v", d.Name(), err)
	}
	for _, n := range names {
		switch n {
		case "lost+found":
		case "storage":
			in, err := m.Host.Entries(m.Layout.DiskStorage())
			if err != nil {
				return l, fmt.Errorf("could not read %s: %v", m.Layout.DiskStorage(), err)
			}
			l.storageData = len(in) > 0
		case MarkerName:
			l.marker = true
			text, err := m.Host.ReadFile(m.Layout.Marker())
			l.markerOurs = err == nil && d.UUID != "" && strings.Contains(string(text), "(filesystem "+d.UUID+")")
		default:
			l.others = append(l.others, n)
		}
	}
	return l, nil
}

// empty says the disk holds nothing but lost+found, an empty storage
// folder, and the marker of its own file system.
func (l diskLook) empty() bool {
	return len(l.others) == 0 && !l.storageData && (!l.marker || l.markerOurs)
}

// what names what the disk holds that is not Hatchyard's, for a refusal.
func (l diskLook) what() string {
	var parts []string
	if len(l.others) > 0 {
		names := l.others
		if len(names) > 5 {
			names = append(append([]string(nil), names[:5]...), "…")
		}
		parts = append(parts, strings.Join(names, ", "))
	}
	if l.storageData {
		parts = append(parts, "app data in its storage folder")
	}
	if l.marker && !l.markerOurs {
		parts = append(parts, "the marker of another disk")
	}
	return strings.Join(parts, "; ")
}

// ErrDiskHoldsData is a disk labelled hatchyard-data that holds files
// Hatchyard did not put there.
var ErrDiskHoldsData = errors.New("holds files that Hatchyard did not put there")

// setupCheck is up's and upgrade's check of a disk labelled hatchyard-data:
// a disk this server or another one set up (it carries the marker that
// names its file system) is used as it is, with its data; any other disk
// must hold nothing but lost+found and an empty storage folder.
func (m *Manager) setupCheck(d Disk) error {
	l, err := m.look(d)
	if err != nil {
		return err
	}
	if l.markerOurs || l.empty() {
		return nil
	}
	return fmt.Errorf("%s is labelled %s but %w (%s), so Hatchyard did not use it, and nothing on it was changed. Use an empty disk; or, if nothing on this one is needed, erase it yourself (wipefs -a %s) and run again", d.Name(), Label, ErrDiskHoldsData, l.what(), d.Device)
}

// stillBlank looks at the disk again right before it is formatted: its
// stable name still leads to the same device, which is still the same
// size, unmounted, without partitions, and blank. A disk swapped,
// partitioned or written to since Choose looked is left alone.
func (m *Manager) stillBlank(ctx context.Context, d Disk) error {
	changed := func(why string) error {
		return fmt.Errorf("%s changed since Hatchyard looked at it (%s), so it was not formatted. Run again", d.Name(), why)
	}
	if d.ByID != "" {
		dev, err := m.Host.EvalSymlinks(d.ByID)
		if err != nil || dev != d.Device {
			return changed(d.ByID + " no longer leads to " + d.Device)
		}
	}
	devs, err := m.listDevices(ctx)
	if err != nil {
		return err
	}
	var b *blockDev
	for _, c := range devs {
		if c.Path == d.Device {
			b = c
			break
		}
	}
	switch {
	case b == nil:
		return changed("it is gone")
	case int64(b.Size) != d.Size:
		return changed("its size is not the same")
	case len(b.Children) > 0 || len(b.mounts()) > 0 || b.holdsRoot() || bool(b.RO):
		return changed("it has partitions, is mounted or is read-only")
	case b.Type == "part" && b.top().holdsRoot():
		return changed("it is on the root disk")
	}
	p, err := m.probeBlock(ctx, b)
	if err != nil {
		return err
	}
	if !p.Blank {
		return changed("it now holds " + p.what())
	}
	return nil
}

// emptyGuardedDir makes dir if it is missing and, while nothing is mounted
// on it, marks it immutable when it is empty: then nothing can write into
// it on the root disk while the disk is away. A file system that cannot
// mark it (no chattr) only loses this extra guard.
func (m *Manager) emptyGuardedDir(ctx context.Context, dir string, perm fs.FileMode) error {
	if err := m.Host.MkdirAll(dir, perm); err != nil {
		return fmt.Errorf("could not make %s: %v", dir, err)
	}
	names, err := m.Host.Entries(dir)
	if err != nil {
		return fmt.Errorf("could not read %s: %v", dir, err)
	}
	if len(names) == 0 {
		if _, err := m.Host.Run(ctx, "chattr", "+i", dir); err != nil {
			m.log("Could not mark the empty %s immutable (%v); it is not guarded while the data disk is away.", dir, err)
		}
	}
	return nil
}

// guardView is where guardBelow looks at a folder a mount hides.
const guardView = "/run/hatchyard-guard"

// guardBelow makes sure the folder on the root disk that a mount at dir
// hides is still empty and immutable, as emptyGuardedDir left it: a move
// cut off part way, or an older Hatchyard, may have left it unguarded. It
// looks through a private, non-recursive bind of dir's parent folder,
// which shows the folder without the mount on it. It only logs what it
// cannot do: the guard is an extra.
func (m *Manager) guardBelow(ctx context.Context, dir string) {
	view := m.Layout.GuardView
	if view == "" {
		view = guardView
	}
	if ms, err := m.mounts(); err != nil {
		m.log("Could not check that the folder under %s is guarded (%v).", dir, err)
		return
	} else if _, ok := mountAt(ms, view); ok {
		m.log("Something is mounted at %s (perhaps left by a run that was cut off), so the folder under %s was not checked. Unmount it with: sudo umount %s", view, dir, view)
		return
	}
	if err := m.Host.MkdirAll(view, 0o700); err != nil {
		m.log("Could not check that the folder under %s is guarded (%v).", dir, err)
		return
	}
	defer func() { _ = m.Host.Remove(view) }()
	if _, err := m.Host.Run(ctx, "mount", "--bind", "--make-private", parentDir(dir), view); err != nil {
		m.log("Could not check that the folder under %s is guarded (%v).", dir, err)
		return
	}
	defer func() {
		// Unmounted even after Ctrl-C.
		if _, err := m.Host.Run(context.WithoutCancel(ctx), "umount", view); err != nil {
			m.log("Could not unmount %s (%v); unmount it with: sudo umount %s", view, err, view)
		}
	}()
	under := path.Join(view, path.Base(dir))
	if !m.Host.Exists(under) {
		return
	}
	if out, err := m.Host.Run(ctx, "lsattr", "-d", under); err == nil {
		if f := strings.Fields(string(out)); len(f) > 0 && strings.Contains(f[0], "i") {
			return
		}
	}
	names, err := m.Host.Entries(under)
	if err != nil {
		m.log("Could not check that the folder under %s is guarded (%v).", dir, err)
		return
	}
	if len(names) > 0 {
		m.log("The folder %s on the root disk, under the data disk's mount, is not empty, so it was not guarded. Nothing in it is used while the disk is mounted.", dir)
		return
	}
	if _, err := m.Host.Run(ctx, "chattr", "+i", under); err != nil {
		m.log("Could not mark the empty %s under the data disk's mount immutable (%v); it is not guarded while the data disk is away.", dir, err)
		return
	}
	m.log("Guarded the empty folder %s under the data disk's mount, so nothing writes to the root disk while the disk is away.", dir)
}

// unguard takes the immutable mark off dir again (undo).
func (m *Manager) unguard(ctx context.Context, dir string) {
	if m.Host.Exists(dir) {
		_, _ = m.Host.Run(ctx, "chattr", "-i", dir)
	}
}

// Bind binds k3s's storage folder to the disk's. The folder must be empty
// or missing: data already in it is move-data's (ErrStorageHasData).
func (m *Manager) Bind(ctx context.Context) error {
	s, err := m.Status()
	if err != nil {
		return err
	}
	if !s.Mounted || !s.Marker {
		return errors.New(s.Problem(m.Layout))
	}
	if s.Bound {
		m.guardBelow(ctx, m.Layout.MountPoint)
		m.guardBelow(ctx, m.Layout.StorageDir)
		return nil
	}
	ms, err := m.mounts()
	if err != nil {
		return err
	}
	if _, ok := mountAt(ms, m.Layout.StorageDir); ok {
		return fmt.Errorf("Something else is mounted at %s, so Hatchyard did not bind the data disk there. Unmount it, then run again", m.Layout.StorageDir)
	}
	names, err := m.Host.Entries(m.Layout.StorageDir)
	if err != nil {
		return fmt.Errorf("could not read %s: %v", m.Layout.StorageDir, err)
	}
	if len(names) > 0 {
		return ErrStorageHasData
	}
	if err := m.emptyGuardedDir(ctx, m.Layout.StorageDir, 0o700); err != nil {
		return err
	}
	if _, err := m.Host.Run(ctx, "mount", "--bind", m.Layout.DiskStorage(), m.Layout.StorageDir); err != nil {
		return fmt.Errorf("could not bind %s to %s: %w", m.Layout.StorageDir, m.Layout.DiskStorage(), err)
	}
	m.log("k3s keeps app data on the data disk: %s is bound to %s.", m.Layout.StorageDir, m.Layout.DiskStorage())
	return nil
}

// Ensure sets the data disk up: spec is Auto or a device path. A disk set
// up before (wantUUID) must be the one found. It is safe to run again: a
// disk already in place is left as it is.
func (m *Manager) Ensure(ctx context.Context, spec, wantUUID string) (Disk, error) {
	d, err := m.Choose(ctx, spec)
	if err != nil {
		return Disk{}, err
	}
	if wantUUID != "" && d.UUID != wantUUID {
		return Disk{}, fmt.Errorf("%s is not this server's data disk (its file system is %s, this server's is %s). Attach the data disk this server was set up with", d.Name(), orNone(d.UUID), wantUUID)
	}
	// Data already in k3s's storage is move-data's: refused before the
	// disk is touched.
	ms, err := m.mounts()
	if err != nil {
		return Disk{}, err
	}
	if _, bound := mountAt(ms, m.Layout.StorageDir); !bound {
		names, err := m.Host.Entries(m.Layout.StorageDir)
		if err != nil {
			return Disk{}, fmt.Errorf("could not read %s: %v", m.Layout.StorageDir, err)
		}
		if len(names) > 0 {
			return Disk{}, ErrStorageHasData
		}
	}
	// The disk this server was set up with (wantUUID) is used as it is: a
	// lost marker is only written again.
	check := m.setupCheck
	if wantUUID != "" {
		check = nil
	}
	if d, err = m.Prepare(ctx, d, check); err != nil {
		return d, err
	}
	if err := m.Bind(ctx); err != nil {
		return d, err
	}
	return d, m.WriteBoot(ctx, d.UUID)
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// Grow makes the disk's file system fill the disk after the disk was made
// bigger outside, while the apps run (resize2fs online). A file system
// that already fills it is left as it is.
func (m *Manager) Grow(ctx context.Context, uuid string) error {
	dev, err := m.mountedDevice(ctx, uuid)
	if err != nil {
		return err
	}
	before, _, _ := m.Host.Usage(m.Layout.MountPoint)
	if _, err := m.Host.Run(ctx, "resize2fs", dev); err != nil {
		return fmt.Errorf("could not grow the data disk's file system: %w", err)
	}
	after, _, _ := m.Host.Usage(m.Layout.MountPoint)
	if after > before {
		m.log("The data disk grew from %s to %s.", HumanBytes(int64(before)), HumanBytes(int64(after)))
	} else {
		m.log("The data disk's file system already fills the disk (%s).", HumanBytes(int64(after)))
	}
	return nil
}
