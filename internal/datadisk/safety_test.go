package datadisk

// The ways a data disk could lose data, each refused.

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestBlkidThatCannotReadTheDiskIsNotBlank(t *testing.T) {
	h := cloudHost(lsblkCloud, nil)
	inner := h.answer
	h.answer = func(cmd string) ([]byte, error) {
		if cmd == "blkid -p -o export /dev/sda" {
			// blkid exits 2 both for "nothing found" and for a device it
			// cannot open.
			return nil, &CmdError{Name: "blkid", Code: 2, Output: "error: /dev/sda: Input/output error"}
		}
		return inner(cmd)
	}
	for _, spec := range []string{Auto, "/dev/sda"} {
		_, err := testManager(h).Choose(context.Background(), spec)
		if err == nil || !strings.Contains(err.Error(), "Input/output error") {
			t.Errorf("%s: got %v, want a refusal", spec, err)
		}
	}
}

func TestLsblkThatKnowsAFileSystemOverrulesABlankBlkid(t *testing.T) {
	withFS := strings.Replace(lsblkCloud, `"size":53687091200,"ro":false,"fstype":null`, `"size":53687091200,"ro":false,"fstype":"LVM2_member"`, 1)
	h := cloudHost(withFS, nil)
	if _, err := testManager(h).Choose(context.Background(), Auto); !errors.Is(err, ErrNoDisk) {
		t.Fatalf("auto: got %v, want ErrNoDisk", err)
	}
	_, err := testManager(h).Choose(context.Background(), "/dev/sda")
	if err == nil || !strings.Contains(err.Error(), "LVM2_member") {
		t.Fatalf("named: got %v", err)
	}
	withPT := strings.Replace(lsblkCloud, `"size":53687091200,"ro":false,"fstype":null`, `"size":53687091200,"ro":false,"pttype":"gpt","fstype":null`, 1)
	h = cloudHost(withPT, nil)
	if _, err := testManager(h).Choose(context.Background(), Auto); !errors.Is(err, ErrNoDisk) {
		t.Fatalf("partition table: got %v, want ErrNoDisk", err)
	}
}

func TestPrepareLooksAgainBeforeFormatting(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		change func(h *fakeHost)
		want   string
	}{
		{"written to", func(h *fakeHost) {
			inner := h.answer
			h.answer = func(cmd string) ([]byte, error) {
				if cmd == "blkid -p -o export /dev/sda" {
					return []byte("TYPE=xfs\nUUID=x\n"), nil
				}
				return inner(cmd)
			}
		}, "xfs"},
		{"another disk under the name", func(h *fakeHost) {
			h.links["/dev/disk/by-id/scsi-0Example_Volume_data-1"] = "/dev/sdc"
		}, "no longer leads"},
		{"mounted", func(h *fakeHost) {
			inner := h.answer
			h.answer = func(cmd string) ([]byte, error) {
				if strings.HasPrefix(cmd, "lsblk") {
					return []byte(strings.Replace(lsblkCloud, `"uuid":null,"mountpoint":null}`, `"uuid":null,"mountpoint":"/srv"}`, 1)), nil
				}
				return inner(cmd)
			}
		}, "mounted"},
	} {
		h := cloudHost(lsblkCloud, nil)
		m := testManager(h)
		d, err := m.Choose(ctx, Auto)
		if err != nil || !d.Blank {
			t.Fatalf("%s: chose %+v %v", c.name, d, err)
		}
		c.change(h)
		_, err = m.Prepare(ctx, d, nil)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want a refusal that says %q", c.name, err, c.want)
		}
		if strings.Contains(h.ranAll(), "mkfs") {
			t.Errorf("%s: the disk was formatted", c.name)
		}
	}
}

// ourDiskHost is moveHost with a disk that already carries Hatchyard's
// file system, mounted nowhere.
func ourDiskHost() (*fakeHost, *Mover) {
	h, mv, _ := moveHost()
	inner := h.answer
	h.answer = func(cmd string) ([]byte, error) {
		if cmd == "blkid -p -o export /dev/sda" {
			return []byte("TYPE=ext4\nLABEL=hatchyard-data\nUUID=other-uuid\n"), nil
		}
		return inner(cmd)
	}
	return h, mv
}

// mountedAnswer answers as a machine whose sda carries Hatchyard's file
// system with this UUID, mounted at the data disk's mount point.
func mountedAnswer(uuid string) func(string) ([]byte, error) {
	return func(cmd string) ([]byte, error) {
		switch {
		case strings.HasPrefix(cmd, "lsblk"):
			return []byte(strings.Replace(lsblkCloud, `"uuid":null,"mountpoint":null}`, `"uuid":"`+uuid+`","mountpoint":"/var/lib/hatchyard/data"}`, 1)), nil
		case cmd == "blkid -p -o export /dev/sda":
			return []byte("TYPE=ext4\nLABEL=hatchyard-data\nUUID=" + uuid + "\n"), nil
		}
		return nil, nil
	}
}

func TestMoveNeverCopiesOverAnotherServersData(t *testing.T) {
	h, mv := ourDiskHost()
	// The disk holds another server's volumes.
	h.MkdirAll("/var/lib/hatchyard/data/storage/pvc-other", 0o700)
	ctx := context.Background()
	o, _ := mv.Observe(ctx)
	steps, _ := PlanMove(o)
	d, err := mv.Choose(ctx, Auto)
	if err != nil || d.UUID != "other-uuid" {
		t.Fatalf("chose %+v %v", d, err)
	}
	err = mv.Move(ctx, d, steps)
	if !errors.Is(err, ErrDiskHoldsData) {
		t.Fatalf("got %v, want ErrDiskHoldsData", err)
	}
	if strings.Contains(h.ranAll(), "rsync") || strings.Contains(h.ranAll(), "systemctl stop") {
		t.Fatalf("the move went on:\n%s", h.ranAll())
	}
	// Nor on a second run: the refused disk was not recorded as this
	// move's.
	h.answer = mountedAnswer("other-uuid")
	if d, err = mv.Choose(ctx, Auto); err != nil {
		t.Fatal(err)
	}
	if err := mv.Move(ctx, d, steps); !errors.Is(err, ErrDiskHoldsData) {
		t.Fatalf("second run: got %v", err)
	}
}

func TestMoveResumesTheCopyOnItsOwnDisk(t *testing.T) {
	h, mv, _ := moveHost()
	ctx := context.Background()
	d, _ := mv.Choose(ctx, Auto)
	// Cut off while copying: part of the data is on the disk.
	h.failOn = "rsync -aHAX --numeric-ids --delete /"
	if err := mv.Move(ctx, d, []Step{StepPrepare, StepStop, StepCopy, StepVerify, StepSwitch, StepStart}); err == nil {
		t.Fatal("the cut-off copy did not fail")
	}
	h.MkdirAll("/var/lib/hatchyard/data/storage/pvc-1", 0o700)
	h.failOn = ""
	h.answer = mountedAnswer("new-uuid")
	d, err := mv.Choose(ctx, Auto)
	if err != nil {
		t.Fatal(err)
	}
	o, _ := mv.Observe(ctx)
	steps, _ := PlanMove(o)
	if err := mv.Move(ctx, d, steps); err != nil {
		t.Fatalf("the resumed move: %v", err)
	}
}

func TestMoveAfterTheRenameRefusesADiskWithoutTheCopy(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		setup func(h *fakeHost, mv *Mover)
		want  string
	}{
		{"a blank disk in its place", func(h *fakeHost, mv *Mover) {
			h.files[mv.StatePath] = []byte(`{"device":"/dev/disk/by-id/x","uuid":"new-uuid","snapshot":true}`)
		}, "is not that disk"},
		{"the record is gone", func(h *fakeHost, mv *Mover) {}, "record"},
	} {
		h, mv, calls := moveHost()
		h.MkdirAll(mv.Layout.OldStorage()+"/pvc-1", 0o700)
		h.Remove("/var/lib/rancher/k3s/storage/pvc-1/PG_VERSION")
		h.Remove("/var/lib/rancher/k3s/storage/pvc-1")
		h.Remove("/var/lib/rancher/k3s/storage")
		c.setup(h, mv)
		o, _ := mv.Observe(ctx)
		steps, err := PlanMove(o)
		if err != nil {
			t.Fatal(err)
		}
		d, err := mv.Choose(ctx, Auto)
		if err != nil || !d.Blank {
			t.Fatalf("%s: chose %+v %v", c.name, d, err)
		}
		err = mv.Move(ctx, d, steps)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want a refusal that says %q", c.name, err, c.want)
		}
		for _, not := range []string{"mkfs", "--bind", "systemctl start"} {
			if strings.Contains(h.ranAll(), not) {
				t.Errorf("%s: ran %q:\n%s", c.name, not, h.ranAll())
			}
		}
		if len(*calls) != 0 {
			t.Errorf("%s: called %v", c.name, *calls)
		}
	}
}

func TestVerifyComparesEveryFilesContent(t *testing.T) {
	h, mv, _ := moveHost()
	ctx := context.Background()
	inner := h.answer
	h.answer = func(cmd string) ([]byte, error) {
		if strings.Contains(cmd, "--checksum --dry-run") {
			return []byte(">fc.T...... pvc-1/base/16384/2619\n"), nil
		}
		return inner(cmd)
	}
	d, _ := mv.Choose(ctx, Auto)
	err := mv.Move(ctx, d, []Step{StepPrepare, StepStop, StepCopy, StepVerify, StepSwitch, StepStart})
	if err == nil || !strings.Contains(err.Error(), "does not match") || !strings.Contains(err.Error(), "pvc-1/base/16384/2619") {
		t.Fatalf("got %v", err)
	}
	if h.Exists(mv.Layout.OldStorage()) || strings.Contains(h.ranAll(), "--bind") {
		t.Fatal("the switch happened after a bad copy")
	}
	if !strings.Contains(h.ranAll(), "rsync -aHAX --numeric-ids --delete --checksum --dry-run --itemize-changes /var/lib/rancher/k3s/storage/ /var/lib/hatchyard/data/storage/") {
		t.Fatalf("ran:\n%s", h.ranAll())
	}
}

func TestSwitchHoldsK3sBeforeTheRenameAndMountsAfterIt(t *testing.T) {
	h, mv, _ := moveHost()
	ctx := context.Background()
	d, _ := mv.Choose(ctx, Auto)
	if err := mv.Move(ctx, d, []Step{StepPrepare, StepStop, StepCopy, StepVerify}); err != nil {
		t.Fatal(err)
	}
	// Cut off between the drop-in and the rename: here the rename is
	// refused because both folders hold data.
	h.MkdirAll(mv.Layout.OldStorage()+"/pvc-1", 0o700)
	o, _ := mv.Observe(ctx)
	steps, _ := PlanMove(o)
	h.answer = mountedAnswer("new-uuid")
	d, _ = mv.Choose(ctx, Auto)
	err := mv.Move(ctx, d, steps)
	if err == nil || !strings.Contains(err.Error(), "both") {
		t.Fatalf("got %v", err)
	}
	if !h.Exists(mv.Layout.DropIn) {
		t.Fatal("k3s is not held before the rename")
	}
	if strings.Contains(string(h.files["/etc/fstab"]), "hatchyard") {
		t.Fatalf("fstab mounts the disk before the rename:\n%s", h.files["/etc/fstab"])
	}
}

func TestUndoBeforeTheRenameTakesTheDropInOut(t *testing.T) {
	h, mv, _ := moveHost()
	ctx := context.Background()
	h.files[mv.StatePath] = []byte(`{"device":"x","uuid":"new-uuid","snapshot":true}`)
	if err := mv.writeDropIn(ctx); err != nil {
		t.Fatal(err)
	}
	o, _ := mv.Observe(ctx)
	steps, err := mv.PlanUndo(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := mv.Undo(ctx, steps); err != nil {
		t.Fatal(err)
	}
	if h.Exists(mv.Layout.DropIn) || !h.Exists("/var/lib/rancher/k3s/storage/pvc-1/PG_VERSION") {
		t.Fatal("the drop-in is still there, or the data moved")
	}
}

func TestStopRefusesWithoutKillAll(t *testing.T) {
	h, mv, _ := moveHost()
	delete(h.files, mv.Layout.KillAll)
	ctx := context.Background()
	d, _ := mv.Choose(ctx, Auto)
	err := mv.Move(ctx, d, []Step{StepPrepare, StepStop, StepCopy})
	if err == nil || !strings.Contains(err.Error(), "k3s-killall.sh") {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(h.ranAll(), "rsync") {
		t.Fatal("copied with the containers maybe running")
	}
}

func TestResumeAfterTheSwitchSavesTheDisk(t *testing.T) {
	_, mv, calls := moveHost()
	ctx := context.Background()
	d, _ := mv.Choose(ctx, Auto)
	if err := mv.Move(ctx, d, []Step{StepPrepare, StepStop, StepCopy, StepVerify, StepSwitch}); err != nil {
		t.Fatal(err)
	}
	*calls = nil
	d.UUID, d.Blank = "new-uuid", false
	if err := mv.Move(ctx, d, []Step{StepStart}); err != nil {
		t.Fatal(err)
	}
	if len(*calls) == 0 || (*calls)[0] != "saved new-uuid" {
		t.Fatalf("calls %v", *calls)
	}
}

func TestUpdateFstabKeepsOtherLinesExactly(t *testing.T) {
	l := DefaultLayout()
	base := "# /etc/fstab: static file system information.\n\nUUID=root-uuid / ext4 defaults 0 1\n\t/swap.img none swap sw 0 0\n" + fstabTag + "\nUUID=x /srv ext4 defaults 0 2\n"
	one, err := l.UpdateFstab([]byte(base), "u1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(one), base) {
		t.Fatalf("other lines changed:\n%s", one)
	}
	gone, _ := l.UpdateFstab(one, "")
	if string(gone) != base {
		t.Fatalf("undo left:\n%q\nwant:\n%q", gone, base)
	}
	long := base + strings.Repeat("x", 70000) + "\n"
	if _, err := l.UpdateFstab([]byte(long), "u1"); err == nil {
		t.Fatal("an fstab Hatchyard could not read whole was rewritten")
	}
}
