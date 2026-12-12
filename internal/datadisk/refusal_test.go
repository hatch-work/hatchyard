package datadisk

// What the live test of v0.3.19 found: a refused disk left marked and
// mounted, a disk labelled hatchyard-data that holds other files, undo
// advice that left the apps down, an unguarded storage folder after a
// cut-off switch, and a grow on the wrong device.

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

const dataMount = "/var/lib/hatchyard/data"

// foreignFiles puts someone's files at the root of the disk.
func foreignFiles(h *fakeHost) {
	h.files[dataMount+"/notes.txt"] = []byte("mine")
	h.MkdirAll(dataMount+"/projects/site", 0o755)
}

func TestMoveRefusesALabelledDiskWithOtherFilesBeforeWritingToIt(t *testing.T) {
	h, mv := ourDiskHost()
	foreignFiles(h)
	ctx := context.Background()
	o, _ := mv.Observe(ctx)
	steps, _ := PlanMove(o)
	d, err := mv.Choose(ctx, Auto)
	if err != nil || d.UUID != "other-uuid" {
		t.Fatalf("chose %+v %v", d, err)
	}
	err = mv.Move(ctx, d, steps)
	if !errors.Is(err, ErrDiskHoldsData) || !Complete(err) {
		t.Fatalf("got %v, want a complete ErrDiskHoldsData", err)
	}
	for _, s := range []string{"notes.txt", "projects", "the apps still run", "unmounted again", "wipefs -a /dev/sda"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("the refusal does not say %q: %v", s, err)
		}
	}
	if strings.Contains(err.Error(), "--undo") {
		t.Errorf("the refusal points at an undo with nothing to undo: %v", err)
	}
	if h.Exists(mv.Layout.Marker()) || h.Exists(mv.Layout.DiskStorage()) {
		t.Fatal("the refused disk was written to")
	}
	if s, _ := mv.Status(); s.Mounted {
		t.Fatal("the refused disk is still mounted")
	}
	for _, want := range []string{"umount " + dataMount, "chattr -i " + dataMount} {
		if !strings.Contains(h.ranAll(), want) {
			t.Errorf("did not run %q:\n%s", want, h.ranAll())
		}
	}
	for _, not := range []string{"rsync", "systemctl stop"} {
		if strings.Contains(h.ranAll(), not) {
			t.Fatalf("the move went on (%s):\n%s", not, h.ranAll())
		}
	}
	if h.Exists(mv.StatePath) {
		t.Fatal("the refused disk was recorded as this move's")
	}
}

func TestMoveRefusalSaysHowToStartStoppedApps(t *testing.T) {
	h, mv := ourDiskHost()
	foreignFiles(h)
	// An earlier run, cut off while copying to another disk, stopped k3s.
	h.k3sStopped = true
	ctx := context.Background()
	d, _ := mv.Choose(ctx, Auto)
	err := mv.Move(ctx, d, []Step{StepPrepare, StepStop, StepCopy, StepVerify, StepSwitch, StepStart})
	if !errors.Is(err, ErrDiskHoldsData) || !strings.Contains(err.Error(), StartAppsCommand) {
		t.Fatalf("got %v", err)
	}
	// With the drop-in written, k3s does not start without the disk: the
	// undo takes it out.
	h.files[mv.Layout.DropIn] = []byte("x")
	h.ran = nil
	err = mv.Move(ctx, d, []Step{StepPrepare, StepStop, StepCopy, StepVerify, StepSwitch, StepStart})
	if !errors.Is(err, ErrDiskHoldsData) || !strings.Contains(err.Error(), "move-data --undo") {
		t.Fatalf("with the drop-in: %v", err)
	}
	if !strings.Contains(h.ranAll(), "umount "+dataMount) || strings.Contains(h.ranAll(), "chattr -i") {
		t.Fatalf("with the drop-in, the disk is unmounted and the mount point stays guarded:\n%s", h.ranAll())
	}
}

func TestMoveTakesALabelledDiskThatIsEmpty(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(h *fakeHost)
		ok    bool
	}{
		{"lost+found and an empty storage folder", func(h *fakeHost) {
			h.MkdirAll(dataMount+"/lost+found", 0o700)
			h.MkdirAll(dataMount+"/storage", 0o700)
		}, true},
		{"its own marker", func(h *fakeHost) {
			h.files[dataMount+"/"+MarkerName] = []byte(markerText("other-uuid"))
		}, true},
		{"another disk's marker", func(h *fakeHost) {
			h.files[dataMount+"/"+MarkerName] = []byte(markerText("third-uuid"))
		}, false},
	} {
		h, mv := ourDiskHost()
		c.setup(h)
		ctx := context.Background()
		d, _ := mv.Choose(ctx, Auto)
		err := mv.Move(ctx, d, []Step{StepPrepare, StepStop, StepCopy, StepVerify, StepSwitch, StepStart})
		if c.ok && err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if !c.ok && !errors.Is(err, ErrDiskHoldsData) {
			t.Errorf("%s: got %v, want ErrDiskHoldsData", c.name, err)
		}
	}
}

func TestEnsureRefusesALabelledDiskWithOtherFiles(t *testing.T) {
	h := cloudHost(lsblkCloud, map[string]string{"/dev/sda": "TYPE=ext4\nLABEL=hatchyard-data\nUUID=u1\n"})
	foreignFiles(h)
	_, err := testManager(h).Ensure(context.Background(), Auto, "")
	if !errors.Is(err, ErrDiskHoldsData) || !strings.Contains(err.Error(), "notes.txt") {
		t.Fatalf("got %v", err)
	}
	if h.Exists(dataMount+"/"+MarkerName) || h.Exists(dataMount+"/storage") || strings.Contains(h.ranAll(), "--bind /var") {
		t.Fatalf("the refused disk was used:\n%s", h.ranAll())
	}
	if !strings.Contains(h.ranAll(), "umount "+dataMount) {
		t.Fatalf("the refused disk was left mounted:\n%s", h.ranAll())
	}
}

func TestEnsureOnTheSavedDiskWritesALostMarkerAgain(t *testing.T) {
	// upgrade on this server's own disk, whose marker was deleted: it is
	// never refused (nor pointed at wipefs), only marked again.
	h := cloudHost(lsblkCloud, map[string]string{"/dev/sda": "TYPE=ext4\nLABEL=hatchyard-data\nUUID=u1\n"})
	h.MkdirAll(dataMount+"/storage/pvc-1", 0o700)
	h.dirs["/var/lib/rancher/k3s"] = true
	if _, err := testManager(h).Ensure(context.Background(), Auto, "u1"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(h.files[dataMount+"/"+MarkerName]), "(filesystem u1)") {
		t.Fatal("the marker was not written again")
	}
}

func TestEnsureTakesAnotherServersDiskWithItsData(t *testing.T) {
	// A replacement server on the old server's disk: its marker names its
	// own file system, and it holds volumes.
	h := cloudHost(lsblkCloud, map[string]string{"/dev/sda": "TYPE=ext4\nLABEL=hatchyard-data\nUUID=u1\n"})
	h.files[dataMount+"/"+MarkerName] = []byte(markerText("u1"))
	h.MkdirAll(dataMount+"/storage/pvc-old", 0o700)
	h.dirs["/var/lib/rancher/k3s"] = true
	if _, err := testManager(h).Ensure(context.Background(), Auto, ""); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureRefusesStorageWithDataBeforeTouchingTheDisk(t *testing.T) {
	h := cloudHost(lsblkCloud, nil)
	h.MkdirAll("/var/lib/rancher/k3s/storage/pvc-1", 0o700)
	_, err := testManager(h).Ensure(context.Background(), Auto, "")
	if !errors.Is(err, ErrStorageHasData) {
		t.Fatalf("got %v", err)
	}
	for _, not := range []string{"mkfs", "mount"} {
		if strings.Contains(h.ranAll(), not) {
			t.Fatalf("ran %q:\n%s", not, h.ranAll())
		}
	}
}

func TestUndoAfterACutOffCopyStartsTheAppsAndKeepsTheRecord(t *testing.T) {
	h, mv, calls := moveHost()
	ctx := context.Background()
	d, _ := mv.Choose(ctx, Auto)
	h.failOn = "rsync -aHAX --numeric-ids --delete /"
	if err := mv.Move(ctx, d, []Step{StepPrepare, StepStop, StepCopy, StepVerify, StepSwitch, StepStart}); err == nil {
		t.Fatal("the cut-off copy did not fail")
	}
	h.failOn = ""
	h.MkdirAll(dataMount+"/storage/pvc-1", 0o700) // part of the copy
	o, _ := mv.Observe(ctx)
	if !o.Mounted || !o.Started || o.K3sActive {
		t.Fatalf("observed %+v", o)
	}
	steps, err := mv.PlanUndo(o)
	if err != nil {
		t.Fatal(err)
	}
	*calls = nil
	if err := mv.Undo(ctx, steps); err != nil {
		t.Fatal(err)
	}
	if s, _ := mv.Status(); s.Mounted {
		t.Fatal("the disk is still mounted")
	}
	if !reflect.DeepEqual(*calls, []string{"uncordon", "wait"}) || !strings.Contains(h.ranAll(), "systemctl start k3s") {
		t.Fatalf("calls %v; ran:\n%s", *calls, h.ranAll())
	}
	if !h.Exists(dataMount+"/storage/pvc-1") || !h.Exists("/var/lib/rancher/k3s/storage/pvc-1/PG_VERSION") {
		t.Fatal("data was removed")
	}
	if MoveUnfinished(h.files[mv.StatePath]) {
		t.Fatalf("the undone move is still unfinished: %s", h.files[mv.StatePath])
	}
	if o, _ := mv.Observe(ctx); o.Started || o.Snapshot {
		t.Fatalf("after the undo: %+v", o)
	}
	// A later move to the same disk knows its partial copy is this
	// server's.
	h.answer = mountedAnswer("new-uuid")
	d, _ = mv.Choose(ctx, Auto)
	o, _ = mv.Observe(ctx)
	steps, _ = PlanMove(o)
	if err := mv.Move(ctx, d, steps); err != nil {
		t.Fatalf("the move after the undo: %v", err)
	}
	if h.Exists(mv.StatePath) {
		t.Fatal("the finished move's record was kept")
	}
}

func TestSwitchGuardsTheStorageFolderRightAfterTheRename(t *testing.T) {
	h, mv, _ := moveHost()
	ctx := context.Background()
	d, _ := mv.Choose(ctx, Auto)
	if err := mv.Move(ctx, d, []Step{StepPrepare, StepStop, StepCopy, StepVerify}); err != nil {
		t.Fatal(err)
	}
	// Cut off right after the rename: here fstab cannot be read.
	delete(h.files, "/etc/fstab")
	h.ran = nil
	d.UUID, d.Blank = "new-uuid", false
	if err := mv.Move(ctx, d, []Step{StepSwitch}); err == nil {
		t.Fatal("the switch did not fail")
	}
	if !h.Exists(mv.Layout.OldStorage()+"/pvc-1/PG_VERSION") || !h.Exists(mv.Layout.StorageDir) {
		t.Fatal("the rename did not happen, or the storage folder was not made again")
	}
	if !strings.Contains(h.ranAll(), "chattr +i /var/lib/rancher/k3s/storage") {
		t.Fatalf("the storage folder is not guarded:\n%s", h.ranAll())
	}
}

func TestBindOnABoundServerGuardsTheFoldersUnderTheMounts(t *testing.T) {
	h, mv, _ := moveHost()
	ctx := context.Background()
	d, _ := mv.Choose(ctx, Auto)
	if err := mv.Move(ctx, d, []Step{StepPrepare, StepStop, StepCopy, StepVerify, StepSwitch}); err != nil {
		t.Fatal(err)
	}
	// What the private view shows: the folders the mounts hide.
	h.dirs[guardView+"/storage"] = true
	h.dirs[guardView+"/data"] = true
	inner := h.answer
	h.answer = func(cmd string) ([]byte, error) {
		if cmd == "lsattr -d "+guardView+"/data" {
			return []byte("----i---------e------- " + guardView + "/data\n"), nil
		}
		return inner(cmd)
	}
	h.ran = nil
	if err := mv.Bind(ctx); err != nil {
		t.Fatal(err)
	}
	ran := h.ranAll()
	for _, want := range []string{
		"mount --bind --make-private /var/lib/rancher/k3s " + guardView,
		"chattr +i " + guardView + "/storage",
		"umount " + guardView,
	} {
		if !strings.Contains(ran, want) {
			t.Errorf("did not run %q:\n%s", want, ran)
		}
	}
	if strings.Contains(ran, "chattr +i "+guardView+"/data") {
		t.Errorf("guarded an already guarded folder again:\n%s", ran)
	}
	for _, m := range h.mounts {
		if m.Point == guardView {
			t.Fatal("the view is still mounted")
		}
	}
}

func TestStopSaysWhenK3sWasAlreadyStopped(t *testing.T) {
	h, mv, _ := moveHost()
	h.k3sStopped = true
	var logs []string
	mv.Log = func(s string) { logs = append(logs, s) }
	if err := mv.stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "already stopped") || !strings.Contains(logs[0], "k3s-killall.sh") {
		t.Fatalf("logs %v", logs)
	}
}

func TestStopRefusesStackedMounts(t *testing.T) {
	h, mv, calls := moveHost()
	h.mounts = append(h.mounts,
		mountEntry{Dev: "8:16", Root: "/storage", Point: "/var/lib/rancher/k3s/storage", FSType: "ext4", Source: "/dev/sda"},
		mountEntry{Dev: "8:16", Root: "/storage", Point: "/var/lib/rancher/k3s/storage", FSType: "ext4", Source: "/dev/sda"})
	err := mv.stop(context.Background())
	if err == nil || !Complete(err) || !strings.Contains(err.Error(), "stacked") {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(h.ranAll(), "killall") || len(*calls) != 0 {
		t.Fatalf("went on: %v\n%s", *calls, h.ranAll())
	}
}

func TestSwapToAnotherDiskIsAdvisedOnce(t *testing.T) {
	_, mv, _ := moveHost()
	mv.UndoCommand = "sudo hatchyard move-data --undo --config-dir /srv/hy"
	ctx := context.Background()
	mv.Host.(*fakeHost).files[mv.StatePath] = []byte(`{"device":"x","uuid":"new-uuid","snapshot":true}`)
	err := mv.Move(ctx, Disk{Device: "/dev/sdc", UUID: "third"}, []Step{StepStop, StepPrepare, StepSwitch, StepStart})
	if err == nil || !Complete(err) || !strings.Contains(err.Error(), mv.UndoCommand) {
		t.Fatalf("got %v", err)
	}
}

func TestMoveUnfinished(t *testing.T) {
	for in, want := range map[string]bool{
		`{"device":"x","uuid":"u","snapshot":true}`: true,
		`{"device":"x","uuid":"u","undone":true}`:   false,
		`not json`: true,
	} {
		if got := MoveUnfinished([]byte(in)); got != want {
			t.Errorf("%s: %v, want %v", in, got, want)
		}
	}
}
