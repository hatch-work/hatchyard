// Package datadisk keeps a server's app data on one attached block disk
// (docs/install.md, "A data disk").
//
// Every persistent volume on a Hatchyard server is a folder under k3s's
// local-path storage, /var/lib/rancher/k3s/storage: the databases, Gitea's
// repositories, uploads, the registry's images, the gateway's own file.
// With a data disk, that folder is a bind mount of a folder on the disk:
//
//	disk (ext4, label hatchyard-data)  mounted at /var/lib/hatchyard/data
//	/var/lib/hatchyard/data/storage    bind-mounted at /var/lib/rancher/k3s/storage
//
// The path k3s and every volume use does not change, so volumes made
// before a move keep working after it, and nothing in k3s's settings is
// rewritten. The disk survives the server being replaced, and it can grow
// while the apps run (resize2fs online).
//
// The disk is mounted by its file system's UUID through /etc/fstab, with
// nofail so a missing disk never stops the server from booting. k3s then
// must not start on the root disk instead: a systemd drop-in makes it
// wait for both mounts, and checks before it starts that the disk is
// mounted and carries Hatchyard's marker file. The empty folders under the
// mounts are made immutable, so nothing can write into them while the disk
// is away.
//
// Every command it runs goes through Host, with fixed arguments and never
// a shell, so tests run it against a fake machine.
package datadisk

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
)

const (
	// Label is the file system label of a Hatchyard data disk. A disk with
	// it is mounted, never formatted again.
	Label = "hatchyard-data"
	// MarkerName is the file at the root of the disk that says it is
	// Hatchyard's data disk; k3s does not start without it.
	MarkerName = ".hatchyard-data"
	// FullPercent is the use, in percent, over which the health check
	// raises data_disk_full; it clears under ClearPercent.
	FullPercent  = 85
	ClearPercent = 80
	// Headroom is how much bigger than the data a disk must be for
	// move-data: 20% more.
	HeadroomPercent = 20
	// fstabTag is the comment line before each line Hatchyard writes to
	// fstab, so it finds its own lines again and never touches anyone
	// else's.
	fstabTag = "# hatchyard data disk (docs/install.md, A data disk)"
	// dropInName is the systemd drop-in for k3s.service.
	dropInName = "hatchyard-data.conf"
)

// Layout is where the data disk and k3s's storage are on the machine. Only
// the live test uses another one than DefaultLayout.
type Layout struct {
	// MountPoint is where the disk is mounted.
	MountPoint string
	// StorageDir is k3s's local-path storage folder, bind-mounted from
	// the disk.
	StorageDir string
	// Fstab is the file system table.
	Fstab string
	// DropIn is the systemd drop-in that holds k3s until the disk is
	// mounted.
	DropIn string
	// ByIDDir holds the stable names of the machine's disks.
	ByIDDir string
	// K3sUnit is the systemd unit of k3s.
	K3sUnit string
	// KillAll stops every container k3s started (stopping the k3s
	// service alone leaves them running); the k3s installer puts it
	// there. "" skips it.
	KillAll string
	// AllowLoop lets a loop device be the disk: only the live test's.
	AllowLoop bool
	// GuardView is an empty folder where the folders hidden under the
	// mounts are looked at; "" is /run/hatchyard-guard.
	GuardView string
	// PeekView is an empty folder where Peek mounts a disk read-only; ""
	// is /run/hatchyard-peek.
	PeekView string
}

// DefaultLayout is the layout of every Hatchyard server.
func DefaultLayout() Layout {
	return Layout{
		MountPoint: "/var/lib/hatchyard/data",
		StorageDir: "/var/lib/rancher/k3s/storage",
		Fstab:      "/etc/fstab",
		DropIn:     "/etc/systemd/system/k3s.service.d/" + dropInName,
		ByIDDir:    "/dev/disk/by-id",
		K3sUnit:    "k3s",
		KillAll:    "/usr/local/bin/k3s-killall.sh",
	}
}

// DiskStorage is the folder on the disk that k3s's storage is bound to.
func (l Layout) DiskStorage() string { return path.Join(l.MountPoint, "storage") }

// Marker is the marker file's path.
func (l Layout) Marker() string { return path.Join(l.MountPoint, MarkerName) }

// OldStorage is where move-data keeps the data from before the move,
// untouched, so the move can be undone.
func (l Layout) OldStorage() string { return l.StorageDir + ".before-data-disk" }

// TreeCount is what a folder holds, counted entry by entry. A copy is good
// when both sides count the same.
type TreeCount struct {
	Files, Dirs, Links, Other int64
	// Bytes is the sum of the regular files' sizes.
	Bytes int64
}

func (t TreeCount) String() string {
	return fmt.Sprintf("%d files, %d folders, %d links, %s", t.Files, t.Dirs, t.Links, HumanBytes(t.Bytes))
}

// Host is everything the data disk does to the machine. RealHost is the
// machine itself; tests use a fake.
type Host interface {
	// Run runs the program name with args, never through a shell, and
	// returns its output (stdout and stderr). A program that ran and
	// failed returns a *CmdError.
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
	ReadFile(name string) ([]byte, error)
	// WriteFile replaces name with data, by a rename, so a crash leaves
	// the old or the new file and never half of one.
	WriteFile(name string, data []byte, perm fs.FileMode) error
	MkdirAll(name string, perm fs.FileMode) error
	Rename(oldpath, newpath string) error
	// Remove removes a file or an empty folder.
	Remove(name string) error
	Exists(name string) bool
	// Entries lists a folder's names; a missing folder lists none.
	Entries(dir string) ([]string, error)
	EvalSymlinks(name string) (string, error)
	// Usage is the size of the file system that holds name, and how much
	// of it is used.
	Usage(name string) (size, used uint64, err error)
	// Tree counts what the folder holds.
	Tree(dir string) (TreeCount, error)
}

// CmdError is a program that ran and failed.
type CmdError struct {
	Name   string
	Code   int
	Output string
}

func (e *CmdError) Error() string {
	out := strings.TrimSpace(e.Output)
	if len(out) > 400 {
		out = out[len(out)-400:]
	}
	if out == "" {
		return fmt.Sprintf("%s failed (exit status %d)", e.Name, e.Code)
	}
	return fmt.Sprintf("%s failed (exit status %d): %s", e.Name, e.Code, out)
}

// exitCode is the exit status of a failed program, or -1.
func exitCode(err error) int {
	var ce *CmdError
	if errors.As(err, &ce) {
		return ce.Code
	}
	return -1
}

// Manager sets the data disk up and reads how it stands.
type Manager struct {
	Host   Host
	Layout Layout
	// Log gets each step, in plain words; nil logs nothing.
	Log func(string)
}

// New is a manager of this machine's data disk.
func New(log func(string)) *Manager {
	return &Manager{Host: RealHost(), Layout: DefaultLayout(), Log: log}
}

func (m *Manager) log(format string, a ...any) {
	if m.Log != nil {
		m.Log(fmt.Sprintf(format, a...))
	}
}

// HumanBytes is n in the largest binary unit that keeps it at 1 or more.
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}
