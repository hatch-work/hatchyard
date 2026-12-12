//go:build live

// The data disk live test runs internal/datadisk for real on a Linux
// machine: it formats, mounts, copies with rsync, checks, binds, undoes and
// grows. It works on a loop device over a file and in folders of its own
// (its own fstab, drop-in and storage folder), so it never touches the
// machine's disks, /etc/fstab or k3s; it only runs systemctl daemon-reload.
// It needs root, Linux, mkfs.ext4, losetup, rsync, chattr and resize2fs. Run
// it by hand on a throwaway machine:
//
//	sudo HATCHYARD_LIVE_DATADISK=1 go test -tags live -run '^TestLiveDataDisk$' ./internal/livetest/ -v
package livetest

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/datadisk"
)

func TestLiveDataDisk(t *testing.T) {
	if os.Getenv("HATCHYARD_LIVE_DATADISK") != "1" {
		t.Skip("set HATCHYARD_LIVE_DATADISK=1 to run the data disk live test (root, Linux)")
	}
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("the data disk live test needs Linux and root")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	sh := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// A 1 GiB disk.
	img := filepath.Join(tmp, "disk.img")
	sh("truncate", "-s", "1G", img)
	dev := sh("losetup", "-f", "--show", img)
	l := datadisk.Layout{
		MountPoint: filepath.Join(tmp, "data"),
		StorageDir: filepath.Join(tmp, "k3s", "storage"),
		Fstab:      filepath.Join(tmp, "fstab"),
		DropIn:     filepath.Join(tmp, "k3s.service.d", "hatchyard-data.conf"),
		ByIDDir:    filepath.Join(tmp, "by-id"),
		K3sUnit:    "hatchyard-live-test-no-such-unit",
		AllowLoop:  true,
		GuardView:  filepath.Join(tmp, "guard-view"),
	}
	t.Cleanup(func() {
		for _, p := range []string{l.StorageDir, l.MountPoint} {
			exec.Command("umount", p).Run()
			exec.Command("chattr", "-i", p).Run()
		}
		exec.Command("losetup", "-d", dev).Run()
	})
	for _, d := range []string{l.ByIDDir, filepath.Dir(l.StorageDir)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(l.Fstab, []byte("# test fstab\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Apps' data on the "root disk": files, a hard link, a symlink.
	pvc := filepath.Join(l.StorageDir, "pvc-1_app_data")
	if err := os.MkdirAll(pvc, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pvc, "PG_VERSION"), []byte("16\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pvc, "big"), make([]byte, 8<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(pvc, "big"), filepath.Join(pvc, "big.link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("PG_VERSION", filepath.Join(pvc, "version")); err != nil {
		t.Fatal(err)
	}

	var said []string
	m := &datadisk.Manager{Host: datadisk.RealHost(), Layout: l, Log: func(s string) { said = append(said, s); t.Log(s) }}
	noop := func(context.Context) error { return nil }
	var saved datadisk.Disk
	mv := &datadisk.Mover{Manager: m, StatePath: filepath.Join(tmp, "data-move.json"),
		Snapshot: noop, Drain: noop, Uncordon: noop, WaitApps: noop,
		Saved: func(d datadisk.Disk) error { saved = d; return nil }, Forgot: func() error { return nil }}

	d, err := m.Choose(ctx, dev)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Blank {
		t.Fatalf("the new loop device is not blank: %+v", d)
	}
	data, _ := m.Host.Tree(l.StorageDir)
	if err := datadisk.RoomFor(d, data.Bytes); err != nil {
		t.Fatal(err)
	}
	// k3s is neither here nor stopped and started: those steps are left out.
	if err := mv.Move(ctx, d, []datadisk.Step{datadisk.StepPrepare, datadisk.StepCopy, datadisk.StepVerify, datadisk.StepSwitch}); err != nil {
		t.Fatal(err)
	}
	if saved.UUID == "" {
		t.Fatal("the disk was not saved")
	}
	st, err := m.Status()
	if err != nil || !st.Ready() {
		t.Fatalf("after the move: %+v %v", st, err)
	}
	if b, err := os.ReadFile(filepath.Join(pvc, "version")); err != nil || string(b) != "16\n" {
		t.Fatalf("the data is not readable through the bind: %q %v", b, err)
	}
	if !strings.Contains(sh("findmnt", "-n", "-o", "SOURCE", l.StorageDir), dev) {
		t.Fatal("k3s's storage is not on the disk")
	}
	if _, err := os.Stat(filepath.Join(l.OldStorage(), "pvc-1_app_data", "PG_VERSION")); err != nil {
		t.Fatalf("the old data is not kept: %v", err)
	}
	fstab, _ := os.ReadFile(l.Fstab)
	if !strings.Contains(string(fstab), "UUID="+saved.UUID+" "+l.MountPoint+" ext4") {
		t.Fatalf("fstab:\n%s", fstab)
	}
	// The hard link stayed one file.
	a, _ := os.Stat(filepath.Join(pvc, "big"))
	b, _ := os.Stat(filepath.Join(pvc, "big.link"))
	if !os.SameFile(a, b) {
		t.Fatal("the hard link was copied as two files")
	}
	// Run again: the start is left (this test leaves it out, so the move
	// is still recorded).
	o, _ := mv.Observe(ctx)
	o.Saved = true
	if steps, err := datadisk.PlanMove(o); err != nil || len(steps) != 1 || steps[0] != datadisk.StepStart {
		t.Fatalf("a second run plans %v %v", steps, err)
	}
	// The storage folder under the bind is empty and immutable on the
	// "root disk"; Bind on the bound server checks it through a view.
	if err := m.Bind(ctx); err != nil {
		t.Fatal(err)
	}
	if exec.Command("mountpoint", "-q", l.GuardView).Run() == nil {
		t.Fatal("the guard view is still mounted")
	}

	// Grow: the disk gets 1 GiB more.
	before := st.Size
	sh("truncate", "-s", "2G", img)
	sh("losetup", "-c", dev)
	if err := m.Grow(ctx, saved.UUID); err != nil {
		t.Fatal(err)
	}
	if st, _ := m.Status(); st.Size <= before {
		t.Fatalf("the file system did not grow: %d, before %d", st.Size, before)
	}

	// Undo.
	if err := mv.Undo(ctx, []datadisk.Step{datadisk.StepUnbind, datadisk.StepRestore}); err != nil {
		t.Fatal(err)
	}
	if st, _ := m.Status(); st.Mounted {
		t.Fatal("the disk is still mounted after the undo")
	}
	if _, err := os.Stat(filepath.Join(l.StorageDir, "pvc-1_app_data", "PG_VERSION")); err != nil {
		t.Fatalf("the old data is not back: %v", err)
	}
	fstab, _ = os.ReadFile(l.Fstab)
	if string(fstab) != "# test fstab\n" {
		t.Fatalf("fstab after the undo:\n%s", fstab)
	}

	// The disk still holds the moved data, which no move records now: a
	// new move refuses it before writing to it, and leaves it unmounted.
	d, err = m.Choose(ctx, dev)
	if err != nil {
		t.Fatal(err)
	}
	err = mv.Move(ctx, d, []datadisk.Step{datadisk.StepPrepare, datadisk.StepCopy, datadisk.StepVerify, datadisk.StepSwitch})
	if !errors.Is(err, datadisk.ErrDiskHoldsData) {
		t.Fatalf("a disk with another move's data: %v", err)
	}
	if st, _ := m.Status(); st.Mounted {
		t.Fatal("the refused disk is still mounted")
	}
}
