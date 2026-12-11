package datadisk

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"strings"
)

// mountEntry is one line of /proc/self/mountinfo.
type mountEntry struct {
	// Dev is the file system's major:minor.
	Dev string
	// Root is the folder of the file system mounted here ("/" for the
	// whole file system, "/storage" for a bind of that folder).
	Root string
	// Point is where it is mounted.
	Point  string
	FSType string
	Source string
}

const mountinfoPath = "/proc/self/mountinfo"

// parseMountinfo reads /proc/self/mountinfo. Its fields are separated by
// spaces, with spaces in paths written as \040; fields 3, 4 and 5 are the
// device, the root and the mount point, and after the lone "-" come the
// file system type and the source.
func parseMountinfo(data []byte) []mountEntry {
	var out []mountEntry
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 7 {
			continue
		}
		sep := -1
		for i := 6; i < len(f); i++ {
			if f[i] == "-" {
				sep = i
				break
			}
		}
		e := mountEntry{Dev: f[2], Root: unescapeMount(f[3]), Point: unescapeMount(f[4])}
		if sep > 0 && sep+2 < len(f) {
			e.FSType, e.Source = f[sep+1], unescapeMount(f[sep+2])
		}
		out = append(out, e)
	}
	return out
}

func unescapeMount(s string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(s)
}

// mountAt is the mount at point, the last one when several are stacked.
func mountAt(ms []mountEntry, point string) (mountEntry, bool) {
	var found mountEntry
	ok := false
	for _, e := range ms {
		if e.Point == point {
			found, ok = e, true
		}
	}
	return found, ok
}

// FstabLines are the lines Hatchyard keeps in fstab for the disk with
// this UUID: the disk itself, then the bind of its storage folder onto
// k3s's, each after a comment that marks it as Hatchyard's. Both have
// nofail, so a missing disk never stops the boot; the bind waits for the
// disk's mount.
func (l Layout) FstabLines(uuid string) []string {
	return []string{
		fstabTag,
		fmt.Sprintf("UUID=%s %s ext4 defaults,nofail,x-systemd.device-timeout=30s 0 2", uuid, l.MountPoint),
		fstabTag,
		fmt.Sprintf("%s %s none bind,nofail,x-systemd.requires-mounts-for=%s 0 0", l.DiskStorage(), l.StorageDir, l.MountPoint),
	}
}

// fstabMountPoint is the second field of an fstab line, or "".
func fstabMountPoint(line string) string {
	t := strings.TrimSpace(line)
	if t == "" || strings.HasPrefix(t, "#") {
		return ""
	}
	f := strings.Fields(t)
	if len(f) < 2 {
		return ""
	}
	return f[1]
}

// UpdateFstab returns fstab with Hatchyard's lines for uuid in place of
// its own earlier ones. With uuid "" it only takes them out (undo). A line
// is Hatchyard's when the line before it is Hatchyard's comment. It
// refuses an fstab where someone else mounts something at the data disk's
// mount point or at k3s's storage folder, rather than overrule them.
func (l Layout) UpdateFstab(fstab []byte, uuid string) ([]byte, error) {
	var kept []string
	tagged := false
	sc := bufio.NewScanner(bytes.NewReader(fstab))
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == fstabTag {
			if tagged {
				kept = append(kept, fstabTag)
			}
			tagged = true
			continue
		}
		mp := fstabMountPoint(line)
		if mp == l.MountPoint || mp == l.StorageDir {
			if !tagged {
				return nil, fmt.Errorf("%s already mounts something at %s (%q), so Hatchyard left it alone. Take that line out, then run again", l.Fstab, mp, strings.TrimSpace(line))
			}
			tagged = false
			continue
		}
		if tagged {
			kept = append(kept, fstabTag)
			tagged = false
		}
		kept = append(kept, line)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("could not read %s: %v", l.Fstab, err)
	}
	if tagged {
		kept = append(kept, fstabTag)
	}
	if uuid != "" {
		kept = append(kept, l.FstabLines(uuid)...)
	}
	out := strings.Join(kept, "\n")
	if out != "" {
		out += "\n"
	}
	return []byte(out), nil
}

// DropInText is the systemd drop-in for k3s: k3s waits for both mounts,
// and starts only when the disk is mounted, carries the marker, and k3s's
// storage folder is bound to it. Without them k3s stays stopped rather
// than write app data to the root disk.
//
// The mounts are wanted, not required: a disk that shows up late fails
// its mount, and with Requires (or RequiresMountsFor) that failed k3s's
// start for good, as a failed dependency is not restarted. Wanted, k3s
// starts after the mounts were tried, its checks fail, and k3s's own
// Restart=always tries again every few seconds, each time trying the
// mounts again, until the disk is there.
func (l Layout) DropInText() string {
	units := MountUnit(l.MountPoint) + " " + MountUnit(l.StorageDir)
	return fmt.Sprintf(`# Written by hatchyard: app data lives on the data disk (docs/install.md,
# "A data disk"). k3s starts only when the disk is mounted at
# %[1]s with Hatchyard's marker, and k3s's storage folder is bound to it,
# so a missing disk never sends app data to the root disk. To see why k3s
# does not start: hatchyard status
[Unit]
Wants=%[4]s
After=%[4]s

[Service]
ExecStartPre=/usr/bin/mountpoint -q %[1]s
ExecStartPre=/usr/bin/test -f %[3]s
ExecStartPre=/usr/bin/mountpoint -q %[2]s
`, l.MountPoint, l.StorageDir, l.Marker(), units)
}

// MountUnit is the name of systemd's mount unit for the path, as
// systemd-escape --path --suffix=mount makes it.
func MountUnit(p string) string {
	var parts []string
	for _, s := range strings.Split(p, "/") {
		if s != "" {
			parts = append(parts, s)
		}
	}
	if len(parts) == 0 {
		return "-.mount"
	}
	var b strings.Builder
	for i, part := range parts {
		if i > 0 {
			b.WriteByte('-')
		}
		for j := 0; j < len(part); j++ {
			c := part[j]
			ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == ':' || c == '_' || c == '.'
			if !ok || (c == '.' && i == 0 && j == 0) {
				fmt.Fprintf(&b, `\x%02x`, c)
				continue
			}
			b.WriteByte(c)
		}
	}
	return b.String() + ".mount"
}

// writeIfChanged writes data to name unless it already holds it, and
// reports whether it wrote.
func (m *Manager) writeIfChanged(name string, data []byte) (bool, error) {
	if old, err := m.Host.ReadFile(name); err == nil && bytes.Equal(old, data) {
		return false, nil
	}
	if err := m.Host.WriteFile(name, data, 0o644); err != nil {
		return false, fmt.Errorf("could not write %s: %v", name, err)
	}
	return true, nil
}

// WriteBoot makes the boot mount the disk with this UUID and bind k3s's
// storage to it, and holds k3s until both are there. The first change to
// fstab keeps a copy of it next to it (fstab.before-hatchyard).
func (m *Manager) WriteBoot(ctx context.Context, uuid string) error {
	if err := m.writeDropIn(ctx); err != nil {
		return err
	}
	return m.writeFstab(ctx, uuid)
}

// writeFstab puts Hatchyard's lines for the disk with this UUID in fstab.
func (m *Manager) writeFstab(ctx context.Context, uuid string) error {
	old, err := m.Host.ReadFile(m.Layout.Fstab)
	if err != nil {
		return fmt.Errorf("could not read %s: %v", m.Layout.Fstab, err)
	}
	fstab, err := m.Layout.UpdateFstab(old, uuid)
	if err != nil {
		return err
	}
	if bytes.Equal(old, fstab) {
		return nil
	}
	keep := m.Layout.Fstab + ".before-hatchyard"
	if !m.Host.Exists(keep) {
		if err := m.Host.WriteFile(keep, old, 0o644); err != nil {
			return fmt.Errorf("could not keep a copy of %s: %v", m.Layout.Fstab, err)
		}
	}
	if err := m.Host.WriteFile(m.Layout.Fstab, fstab, 0o644); err != nil {
		return fmt.Errorf("could not write %s: %v", m.Layout.Fstab, err)
	}
	m.log("Added the data disk to %s, mounted by its UUID with nofail.", m.Layout.Fstab)
	return m.daemonReload(ctx)
}

// writeDropIn writes the drop-in that holds k3s until the disk is mounted
// and bound.
func (m *Manager) writeDropIn(ctx context.Context) error {
	if err := m.Host.MkdirAll(parentDir(m.Layout.DropIn), 0o755); err != nil {
		return fmt.Errorf("could not make %s: %v", parentDir(m.Layout.DropIn), err)
	}
	wrote, err := m.writeIfChanged(m.Layout.DropIn, []byte(m.Layout.DropInText()))
	if err != nil || !wrote {
		return err
	}
	m.log("k3s now starts only once the data disk is mounted (%s).", m.Layout.DropIn)
	return m.daemonReload(ctx)
}

// RemoveBoot takes Hatchyard's lines out of fstab and removes the drop-in
// (undo).
func (m *Manager) RemoveBoot(ctx context.Context) error {
	old, err := m.Host.ReadFile(m.Layout.Fstab)
	if err != nil {
		return fmt.Errorf("could not read %s: %v", m.Layout.Fstab, err)
	}
	fstab, err := m.Layout.UpdateFstab(old, "")
	if err != nil {
		return err
	}
	if !bytes.Equal(old, fstab) {
		if err := m.Host.WriteFile(m.Layout.Fstab, fstab, 0o644); err != nil {
			return fmt.Errorf("could not write %s: %v", m.Layout.Fstab, err)
		}
	}
	if m.Host.Exists(m.Layout.DropIn) {
		if err := m.Host.Remove(m.Layout.DropIn); err != nil {
			return fmt.Errorf("could not remove %s: %v", m.Layout.DropIn, err)
		}
	}
	return m.daemonReload(ctx)
}

func (m *Manager) daemonReload(ctx context.Context) error {
	if _, err := m.Host.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("could not reload systemd's settings: %w", err)
	}
	return nil
}

func parentDir(p string) string {
	if i := strings.LastIndex(p, "/"); i > 0 {
		return p[:i]
	}
	return "/"
}
