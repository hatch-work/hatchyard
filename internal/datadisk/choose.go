package datadisk

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
)

// Auto is the --data-disk value that finds the one extra disk by itself.
const Auto = "auto"

// Disk is the data disk Hatchyard chose.
type Disk struct {
	// Device is the block device, such as /dev/sdb.
	Device string
	// ByID is its stable name under /dev/disk/by-id, or "" when it has
	// none.
	ByID string
	// Size is the device's size in bytes.
	Size int64
	// Blank says nothing is on it: Hatchyard formats it.
	Blank bool
	// UUID is the file system's UUID once it carries Hatchyard's.
	UUID string
	// MountedAt is where it is mounted now, or "".
	MountedAt string
}

// Name is how messages and settings name the disk: its stable name when
// it has one.
func (d Disk) Name() string {
	if d.ByID != "" {
		return d.ByID
	}
	return d.Device
}

// blockDev is one device of lsblk's JSON. Older lsblk prints numbers and
// booleans as strings; flexInt and flexBool read both.
type blockDev struct {
	Name       string     `json:"name"`
	Path       string     `json:"path"`
	Type       string     `json:"type"`
	Size       flexInt    `json:"size"`
	RO         flexBool   `json:"ro"`
	FSType     string     `json:"fstype"`
	PTType     string     `json:"pttype"`
	Label      string     `json:"label"`
	UUID       string     `json:"uuid"`
	MountPoint string     `json:"mountpoint"`
	Children   []blockDev `json:"children"`
	parent     *blockDev
}

type flexInt int64

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return fmt.Errorf("lsblk gave a size Hatchyard cannot read: %s", b)
	}
	*f = flexInt(n)
	return nil
}

type flexBool bool

func (f *flexBool) UnmarshalJSON(b []byte) error {
	switch strings.Trim(string(b), `"`) {
	case "true", "1":
		*f = true
	default:
		*f = false
	}
	return nil
}

// lsblkArgs are the arguments lsblk runs with: every device, sizes in
// bytes, as JSON.
var lsblkArgs = []string{"-J", "-b", "-o", "NAME,PATH,TYPE,SIZE,RO,FSTYPE,PTTYPE,LABEL,UUID,MOUNTPOINT"}

// parseLsblk reads lsblk's JSON into a flat list, each device knowing its
// parent.
func parseLsblk(out []byte) ([]*blockDev, error) {
	var doc struct {
		Devices []blockDev `json:"blockdevices"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, fmt.Errorf("could not read the list of disks from lsblk: %v", err)
	}
	var flat []*blockDev
	var walk func(d *blockDev, parent *blockDev)
	walk = func(d *blockDev, parent *blockDev) {
		d.parent = parent
		if d.Path == "" {
			d.Path = "/dev/" + d.Name
		}
		flat = append(flat, d)
		for i := range d.Children {
			walk(&d.Children[i], d)
		}
	}
	for i := range doc.Devices {
		walk(&doc.Devices[i], nil)
	}
	return flat, nil
}

// top is the disk a device is part of.
func (d *blockDev) top() *blockDev {
	for d.parent != nil {
		d = d.parent
	}
	return d
}

// mounts lists every mount point in d and below it.
func (d *blockDev) mounts() []string {
	var out []string
	if d.MountPoint != "" {
		out = append(out, d.MountPoint)
	}
	for i := range d.Children {
		out = append(out, d.Children[i].mounts()...)
	}
	return out
}

// holdsRoot reports whether the root file system is on d or below it.
func (d *blockDev) holdsRoot() bool {
	for _, mp := range d.mounts() {
		if mp == "/" {
			return true
		}
	}
	return false
}

// probe is what blkid finds on a device by reading it (not its cache).
type probe struct {
	Blank  bool
	Type   string // a file system's type, or "" with a partition table
	Label  string
	UUID   string
	PTType string // a partition table's type
}

func (p probe) ours() bool { return p.Type == "ext4" && p.Label == Label }

// what says what a device holds, for a refusal.
func (p probe) what() string {
	switch {
	case p.PTType != "":
		return "a partition table (" + p.PTType + ")"
	case p.Type != "" && p.Label != "":
		return fmt.Sprintf("a %s file system labelled %q", p.Type, p.Label)
	case p.Type != "":
		return "a " + p.Type + " file system"
	}
	return "something Hatchyard does not recognise"
}

// parseBlkid reads blkid -o export output: KEY=value lines.
func parseBlkid(out []byte) probe {
	p := probe{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok {
			continue
		}
		switch k {
		case "TYPE":
			p.Type = v
		case "LABEL":
			p.Label = v
		case "UUID":
			p.UUID = v
		case "PTTYPE":
			p.PTType = v
		}
	}
	return p
}

// probeDevice asks blkid what is on dev. blkid exits 2 when it finds
// nothing: the device is blank. It also exits 2, with a message, when it
// cannot open the device at all: that is never taken as blank.
func (m *Manager) probeDevice(ctx context.Context, dev string) (probe, error) {
	out, err := m.Host.Run(ctx, "blkid", "-p", "-o", "export", dev)
	if exitCode(err) == 2 {
		var ce *CmdError
		errors.As(err, &ce)
		msg := strings.TrimSpace(ce.Output)
		if msg == "" {
			msg = strings.TrimSpace(string(out))
		}
		if msg != "" {
			return probe{}, fmt.Errorf("could not read what is on %s, so Hatchyard leaves it alone: %s", dev, msg)
		}
		return probe{Blank: true}, nil
	}
	if err != nil {
		return probe{}, fmt.Errorf("could not read what is on %s: %w", dev, err)
	}
	p := parseBlkid(out)
	if p.Type == "" && p.PTType == "" {
		// blkid found a signature it gives no type for (RAID, LVM): never
		// blank.
		p.Type = "unknown"
	}
	return p, nil
}

// probeBlock is probeDevice for a device lsblk listed. A device blkid
// finds blank while lsblk (udev) knows a file system or a partition table
// on it is not blank: either could be right, so the disk is left alone.
func (m *Manager) probeBlock(ctx context.Context, d *blockDev) (probe, error) {
	p, err := m.probeDevice(ctx, d.Path)
	if err != nil || !p.Blank {
		return p, err
	}
	if d.FSType != "" || d.PTType != "" {
		p = probe{Type: d.FSType, PTType: d.PTType}
		if p.Type == "" && p.PTType == "" {
			p.Type = "unknown"
		}
	}
	return p, nil
}

// byIDNames maps each whole device to its stable name under ByIDDir.
// Partitions' names (-partN) are left out. When a device has several, the
// one a person would recognise is preferred (not wwn- or eui. names).
func (m *Manager) byIDNames() (map[string]string, error) {
	names, err := m.Host.Entries(m.Layout.ByIDDir)
	if err != nil {
		return nil, fmt.Errorf("could not list %s: %v", m.Layout.ByIDDir, err)
	}
	sort.Slice(names, func(i, j int) bool {
		ri, rj := byIDRank(names[i]), byIDRank(names[j])
		if ri != rj {
			return ri < rj
		}
		return names[i] < names[j]
	})
	out := map[string]string{}
	for _, n := range names {
		if strings.Contains(n, "-part") {
			continue
		}
		link := path.Join(m.Layout.ByIDDir, n)
		dev, err := m.Host.EvalSymlinks(link)
		if err != nil {
			continue
		}
		if _, ok := out[dev]; !ok {
			out[dev] = link
		}
	}
	return out, nil
}

func byIDRank(name string) int {
	for _, p := range []string{"wwn-", "nvme-eui.", "nvme-nvme.", "dm-", "lvm-", "md-"} {
		if strings.HasPrefix(name, p) {
			return 1
		}
	}
	return 0
}

// listDevices runs lsblk.
func (m *Manager) listDevices(ctx context.Context) ([]*blockDev, error) {
	out, err := m.Host.Run(ctx, "lsblk", lsblkArgs...)
	if err != nil {
		return nil, fmt.Errorf("could not list this machine's disks: %w", err)
	}
	return parseLsblk(out)
}

// ErrNoDisk is auto finding no extra disk.
var ErrNoDisk = errors.New("No extra disk was found on this server: every disk is in use, holds data, or has partitions. Attach an empty disk (any size above what the apps need), then run again. Hatchyard never formats a disk that holds data.")

// Choose finds the data disk: spec is Auto or a block device's path.
//
// Auto takes the one disk that has no partitions, holds nothing and is not
// mounted, among the disks with a name under /dev/disk/by-id; a disk that
// already carries Hatchyard's file system comes first. It refuses when
// there is more than one, and names them.
//
// A path must be a disk or a partition that is not the root disk and is
// not mounted (except at the data disk's own mount point). A device that
// holds anything but Hatchyard's own file system is refused, never
// formatted.
func (m *Manager) Choose(ctx context.Context, spec string) (Disk, error) {
	devs, err := m.listDevices(ctx)
	if err != nil {
		return Disk{}, err
	}
	ids, err := m.byIDNames()
	if err != nil {
		return Disk{}, err
	}
	if spec == Auto {
		return m.chooseAuto(ctx, devs, ids)
	}
	return m.chooseNamed(ctx, spec, devs, ids)
}

func (m *Manager) chooseAuto(ctx context.Context, devs []*blockDev, ids map[string]string) (Disk, error) {
	var ours, blank []Disk
	for _, d := range devs {
		if d.parent != nil || d.Type != "disk" || bool(d.RO) {
			continue
		}
		byID, ok := ids[d.Path]
		if !ok || d.holdsRoot() || len(d.Children) > 0 {
			continue
		}
		if d.MountPoint != "" && !m.ourMount(d.MountPoint) {
			continue
		}
		p, err := m.probeBlock(ctx, d)
		if err != nil {
			return Disk{}, err
		}
		disk := Disk{Device: d.Path, ByID: byID, Size: int64(d.Size), MountedAt: d.MountPoint}
		switch {
		case p.ours():
			disk.UUID = p.UUID
			ours = append(ours, disk)
		case p.Blank && d.MountPoint == "":
			disk.Blank = true
			blank = append(blank, disk)
		}
	}
	switch {
	case len(ours) == 1:
		return ours[0], nil
	case len(ours) > 1:
		return Disk{}, fmt.Errorf("More than one disk carries Hatchyard's data file system (%s), so Hatchyard cannot tell which is this server's. Name the one to use, for example: --data-disk %s", diskNames(ours), ours[0].Name())
	case len(blank) == 1:
		return blank[0], nil
	case len(blank) > 1:
		return Disk{}, fmt.Errorf("There is more than one empty disk on this server (%s), so Hatchyard did not choose. Name the one to use, for example: --data-disk %s", diskNames(blank), blank[0].Name())
	}
	return Disk{}, ErrNoDisk
}

func diskNames(ds []Disk) string {
	var names []string
	for _, d := range ds {
		names = append(names, fmt.Sprintf("%s, %s", d.Name(), HumanBytes(d.Size)))
	}
	return strings.Join(names, "; ")
}

func (m *Manager) chooseNamed(ctx context.Context, spec string, devs []*blockDev, ids map[string]string) (Disk, error) {
	if !strings.HasPrefix(spec, "/dev/") {
		return Disk{}, fmt.Errorf("--data-disk takes auto or a block device's path such as /dev/disk/by-id/<name> or /dev/sdb, not %q", spec)
	}
	dev, err := m.Host.EvalSymlinks(spec)
	if err != nil {
		return Disk{}, fmt.Errorf("%s is not on this server (%v). List the disks with: lsblk", spec, err)
	}
	var d *blockDev
	for _, c := range devs {
		if c.Path == dev {
			d = c
			break
		}
	}
	if d == nil {
		return Disk{}, fmt.Errorf("%s is not a disk lsblk knows. List the disks with: lsblk", spec)
	}
	switch {
	case d.Type != "disk" && d.Type != "part" && !(d.Type == "loop" && m.Layout.AllowLoop):
		return Disk{}, fmt.Errorf("%s is a %s, not a disk or a partition; give a disk, for example one listed by: ls -l %s", spec, d.Type, m.Layout.ByIDDir)
	case bool(d.RO):
		return Disk{}, fmt.Errorf("%s is read-only, so it cannot hold app data", spec)
	case d.holdsRoot():
		return Disk{}, fmt.Errorf("%s holds this server's root file system; the data disk must be another disk", spec)
	case d.Type == "part" && d.top().holdsRoot():
		return Disk{}, fmt.Errorf("%s is a partition of the root disk; the data disk must be another disk", spec)
	case len(d.Children) > 0:
		return Disk{}, fmt.Errorf("%s has partitions, so Hatchyard leaves it alone. Give an empty disk; Hatchyard never formats a disk that holds data", spec)
	case d.MountPoint != "" && !m.ourMount(d.MountPoint):
		return Disk{}, fmt.Errorf("%s is mounted at %s, so it is in use; give an empty disk", spec, d.MountPoint)
	}
	p, err := m.probeBlock(ctx, d)
	if err != nil {
		return Disk{}, err
	}
	byID := ids[d.Path]
	if byID == "" && strings.HasPrefix(spec, m.Layout.ByIDDir+"/") {
		byID = spec
	}
	disk := Disk{Device: d.Path, ByID: byID, Size: int64(d.Size), MountedAt: d.MountPoint}
	switch {
	case p.ours():
		disk.UUID = p.UUID
		return disk, nil
	case p.Blank && d.MountPoint == "":
		disk.Blank = true
		return disk, nil
	}
	return Disk{}, fmt.Errorf("%s already holds %s, so Hatchyard did not format it: it never formats a disk that holds data. If nothing on it is needed, erase it yourself (wipefs -a %s) and run again", spec, p.what(), d.Path)
}

// ourMount reports whether mp is one of the data disk's own mounts. lsblk
// names one mount of a device, and a data disk has two: itself, and the
// bind of its storage folder.
func (m *Manager) ourMount(mp string) bool {
	return mp == m.Layout.MountPoint || mp == m.Layout.StorageDir
}

// mountedDevice is the device mounted at the mount point, as the kernel
// says (/proc/self/mountinfo), once blkid confirms it carries the file
// system with this UUID. A UUID alone can name several devices (a clone,
// a loop or device-mapper device over the disk); the mount names the one
// in use.
func (m *Manager) mountedDevice(ctx context.Context, uuid string) (string, error) {
	ms, err := m.mounts()
	if err != nil {
		return "", err
	}
	e, ok := mountAt(ms, m.Layout.MountPoint)
	if !ok {
		return "", fmt.Errorf("The data disk is not mounted at %s, so it was not grown. Check that the disk is attached; k3s mounts it when it starts (to try at once: sudo systemctl restart k3s), then run again", m.Layout.MountPoint)
	}
	if !strings.HasPrefix(e.Source, "/dev/") {
		return "", fmt.Errorf("%s is mounted from %q, not a disk, so it was not grown", m.Layout.MountPoint, e.Source)
	}
	p, err := m.probeDevice(ctx, e.Source)
	if err != nil {
		return "", err
	}
	if p.UUID != uuid {
		return "", fmt.Errorf("The disk mounted at %s (%s, file system %s) is not this server's data disk (file system %s), so it was not grown. Check which disk is attached", m.Layout.MountPoint, e.Source, orNone(p.UUID), uuid)
	}
	return e.Source, nil
}
