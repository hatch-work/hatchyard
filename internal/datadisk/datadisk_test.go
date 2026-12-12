package datadisk

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// A cloud server: the root disk vda (vda1 at /, vda15 at /boot/efi), an
// attached volume sda, and whatever the test adds.
const lsblkCloud = `{"blockdevices": [
  {"name":"sda","path":"/dev/sda","type":"disk","size":53687091200,"ro":false,"fstype":null,"label":null,"uuid":null,"mountpoint":null},
  {"name":"vda","path":"/dev/vda","type":"disk","size":26843545600,"ro":false,"fstype":null,"label":null,"uuid":null,"mountpoint":null,
   "children":[
     {"name":"vda1","path":"/dev/vda1","type":"part","size":26730299392,"ro":false,"fstype":"ext4","label":"cloudimg-rootfs","uuid":"root-uuid","mountpoint":"/"},
     {"name":"vda15","path":"/dev/vda15","type":"part","size":111149056,"ro":false,"fstype":"vfat","label":"UEFI","uuid":"ABCD-1234","mountpoint":"/boot/efi"}
   ]},
  {"name":"vdb","path":"/dev/vdb","type":"disk","size":493568,"ro":true,"fstype":"iso9660","label":"config-2","uuid":null,"mountpoint":null},
  {"name":"loop0","path":"/dev/loop0","type":"loop","size":67108864,"ro":true,"fstype":"squashfs","label":null,"uuid":null,"mountpoint":"/snap/core/1"}
]}`

// cloudHost is a fake machine with lsblkOut and these blkid answers per
// device ("" = blank).
func cloudHost(lsblkOut string, blkid map[string]string) *fakeHost {
	h := newFakeHost()
	h.links["/dev/disk/by-id/scsi-0Example_Volume_data-1"] = "/dev/sda"
	h.links["/dev/disk/by-id/wwn-0x5000c500a1b2c3d4"] = "/dev/sda"
	h.links["/dev/disk/by-id/virtio-root"] = "/dev/vda"
	h.links["/dev/disk/by-id/virtio-root-part1"] = "/dev/vda1"
	for name := range h.links {
		h.files[name] = nil
	}
	h.answer = func(cmd string) ([]byte, error) {
		switch {
		case strings.HasPrefix(cmd, "lsblk"):
			return []byte(lsblkOut), nil
		case strings.HasPrefix(cmd, "blkid -p -o export "):
			dev := strings.TrimPrefix(cmd, "blkid -p -o export ")
			out := blkid[dev]
			if out == "" {
				return nil, &CmdError{Name: "blkid", Code: 2}
			}
			return []byte(out), nil
		}
		return nil, nil
	}
	return h
}

func testManager(h *fakeHost) *Manager {
	return &Manager{Host: h, Layout: DefaultLayout()}
}

func TestParseLsblkReadsOldAndNewOutput(t *testing.T) {
	old := `{"blockdevices": [{"name":"sdb","type":"disk","size":"1073741824","ro":"0","fstype":null,"mountpoint":null}]}`
	for _, out := range []string{old, lsblkCloud} {
		devs, err := parseLsblk([]byte(out))
		if err != nil {
			t.Fatal(err)
		}
		if devs[0].Size == 0 || bool(devs[0].RO) || !strings.HasPrefix(devs[0].Path, "/dev/sd") {
			t.Errorf("first device read as %+v", devs[0])
		}
	}
	devs, _ := parseLsblk([]byte(lsblkCloud))
	var vda1 *blockDev
	for _, d := range devs {
		if d.Name == "vda1" {
			vda1 = d
		}
	}
	if vda1 == nil || vda1.top().Name != "vda" || !vda1.top().holdsRoot() {
		t.Fatalf("vda1's parent is not read: %+v", vda1)
	}
}

func TestChooseAutoTakesTheOneBlankDisk(t *testing.T) {
	h := cloudHost(lsblkCloud, map[string]string{"/dev/vda": "PTTYPE=gpt\n"})
	d, err := testManager(h).Choose(context.Background(), Auto)
	if err != nil {
		t.Fatal(err)
	}
	want := Disk{Device: "/dev/sda", ByID: "/dev/disk/by-id/scsi-0Example_Volume_data-1", Size: 53687091200, Blank: true}
	if d != want {
		t.Fatalf("chose %+v, want %+v", d, want)
	}
}

func TestChooseAutoRefusesTwoBlankDisksAndNamesThem(t *testing.T) {
	two := strings.Replace(lsblkCloud, `{"name":"vda",`, `{"name":"sdb","path":"/dev/sdb","type":"disk","size":10737418240,"ro":false},
  {"name":"vda",`, 1)
	h := cloudHost(two, nil)
	h.links["/dev/disk/by-id/scsi-0Example_Volume_data-2"] = "/dev/sdb"
	h.files["/dev/disk/by-id/scsi-0Example_Volume_data-2"] = nil
	_, err := testManager(h).Choose(context.Background(), Auto)
	if err == nil {
		t.Fatal("two empty disks were not refused")
	}
	for _, s := range []string{"more than one empty disk", "scsi-0Example_Volume_data-1", "scsi-0Example_Volume_data-2", "--data-disk "} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("the refusal does not say %q: %v", s, err)
		}
	}
	if strings.Contains(h.ranAll(), "mkfs") {
		t.Error("a disk was formatted")
	}
}

func TestChooseAutoNeverTakesADiskThatHoldsData(t *testing.T) {
	h := cloudHost(lsblkCloud, map[string]string{"/dev/sda": "TYPE=xfs\nLABEL=backups\nUUID=x1\n"})
	_, err := testManager(h).Choose(context.Background(), Auto)
	if !errors.Is(err, ErrNoDisk) {
		t.Fatalf("got %v, want ErrNoDisk", err)
	}
	// A partition table with no partitions is data too.
	h = cloudHost(lsblkCloud, map[string]string{"/dev/sda": "PTTYPE=dos\n"})
	if _, err := testManager(h).Choose(context.Background(), Auto); !errors.Is(err, ErrNoDisk) {
		t.Fatalf("a disk with a partition table: got %v, want ErrNoDisk", err)
	}
}

func TestChooseAutoTakesHatchyardsOwnDiskFirst(t *testing.T) {
	two := strings.Replace(lsblkCloud, `{"name":"vda",`, `{"name":"sdb","path":"/dev/sdb","type":"disk","size":10737418240,"ro":false},
  {"name":"vda",`, 1)
	h := cloudHost(two, map[string]string{"/dev/sdb": "TYPE=ext4\nLABEL=hatchyard-data\nUUID=data-uuid\n"})
	h.links["/dev/disk/by-id/scsi-0Example_Volume_old"] = "/dev/sdb"
	h.files["/dev/disk/by-id/scsi-0Example_Volume_old"] = nil
	d, err := testManager(h).Choose(context.Background(), Auto)
	if err != nil {
		t.Fatal(err)
	}
	if d.Device != "/dev/sdb" || d.UUID != "data-uuid" || d.Blank {
		t.Fatalf("chose %+v, want Hatchyard's own disk /dev/sdb", d)
	}
}

func TestChooseAutoSkipsDisksWithoutAStableName(t *testing.T) {
	h := cloudHost(lsblkCloud, nil)
	delete(h.links, "/dev/disk/by-id/scsi-0Example_Volume_data-1")
	delete(h.links, "/dev/disk/by-id/wwn-0x5000c500a1b2c3d4")
	delete(h.files, "/dev/disk/by-id/scsi-0Example_Volume_data-1")
	delete(h.files, "/dev/disk/by-id/wwn-0x5000c500a1b2c3d4")
	if _, err := testManager(h).Choose(context.Background(), Auto); !errors.Is(err, ErrNoDisk) {
		t.Fatalf("got %v, want ErrNoDisk", err)
	}
}

func TestChooseNamedRefusals(t *testing.T) {
	withParts := strings.Replace(lsblkCloud, `{"name":"sda","path":"/dev/sda","type":"disk","size":53687091200,"ro":false,"fstype":null,"label":null,"uuid":null,"mountpoint":null}`,
		`{"name":"sda","path":"/dev/sda","type":"disk","size":53687091200,"ro":false,"children":[{"name":"sda1","path":"/dev/sda1","type":"part","size":1000,"ro":false}]}`, 1)
	mounted := strings.Replace(lsblkCloud, `"uuid":null,"mountpoint":null}`, `"uuid":null,"mountpoint":"/srv"}`, 1)
	for _, c := range []struct {
		name, lsblk, spec, blkid, want string
	}{
		{"not a device", lsblkCloud, "sdb", "", "not \"sdb\""},
		{"root disk", lsblkCloud, "/dev/vda", "", "root file system"},
		{"root partition", lsblkCloud, "/dev/vda1", "", "root file system"},
		{"other root-disk partition", lsblkCloud, "/dev/vda15", "", "partition of the root disk"},
		{"read-only", lsblkCloud, "/dev/vdb", "", "read-only"},
		{"loop", lsblkCloud, "/dev/loop0", "", "is a loop"},
		{"partitions", withParts, "/dev/sda", "", "has partitions"},
		{"mounted", mounted, "/dev/sda", "", "mounted at /srv"},
		{"file system", lsblkCloud, "/dev/sda", "TYPE=ext4\nLABEL=photos\nUUID=u\n", `ext4 file system labelled "photos"`},
		{"missing", lsblkCloud, "/dev/disk/by-id/nope", "", "not on this server"},
	} {
		h := cloudHost(c.lsblk, map[string]string{"/dev/sda": c.blkid})
		_, err := testManager(h).Choose(context.Background(), c.spec)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want a refusal that says %q", c.name, err, c.want)
		}
		if strings.Contains(h.ranAll(), "mkfs") {
			t.Errorf("%s: a disk was formatted", c.name)
		}
	}
}

func TestChooseNamedTakesAByIDPath(t *testing.T) {
	h := cloudHost(lsblkCloud, nil)
	d, err := testManager(h).Choose(context.Background(), "/dev/disk/by-id/wwn-0x5000c500a1b2c3d4")
	if err != nil {
		t.Fatal(err)
	}
	if d.Device != "/dev/sda" || !d.Blank || d.ByID != "/dev/disk/by-id/scsi-0Example_Volume_data-1" {
		t.Fatalf("got %+v", d)
	}
}

func TestFstabLinesAndUpdate(t *testing.T) {
	l := DefaultLayout()
	got := l.FstabLines("1111-2222")
	want := []string{
		fstabTag,
		"UUID=1111-2222 /var/lib/hatchyard/data ext4 defaults,nofail,x-systemd.device-timeout=30s 0 2",
		fstabTag,
		"/var/lib/hatchyard/data/storage /var/lib/rancher/k3s/storage none bind,nofail,x-systemd.requires-mounts-for=/var/lib/hatchyard/data 0 0",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("fstab lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	base := "# /etc/fstab\nUUID=root-uuid / ext4 defaults 0 1\n"
	one, err := l.UpdateFstab([]byte(base), "1111-2222")
	if err != nil {
		t.Fatal(err)
	}
	if string(one) != base+strings.Join(want, "\n")+"\n" {
		t.Fatalf("fstab:\n%s", one)
	}
	again, _ := l.UpdateFstab(one, "1111-2222")
	if string(again) != string(one) {
		t.Fatalf("a second update changed fstab:\n%s", again)
	}
	other, _ := l.UpdateFstab(one, "3333")
	if strings.Contains(string(other), "1111-2222") || strings.Count(string(other), "UUID=3333") != 1 {
		t.Fatalf("a new disk did not replace the old line:\n%s", other)
	}
	gone, _ := l.UpdateFstab(one, "")
	if string(gone) != base {
		t.Fatalf("undo left:\n%s", gone)
	}
	foreign := base + "/dev/sdc /var/lib/rancher/k3s/storage ext4 defaults 0 2\n"
	if _, err := l.UpdateFstab([]byte(foreign), "1111-2222"); err == nil || !strings.Contains(err.Error(), "left it alone") {
		t.Fatalf("someone else's line was not refused: %v", err)
	}
}

func TestDropInHoldsK3sUntilTheDiskIsThere(t *testing.T) {
	text := DefaultLayout().DropInText()
	for _, s := range []string{
		"[Unit]\nWants=var-lib-hatchyard-data.mount var-lib-rancher-k3s-storage.mount\nAfter=var-lib-hatchyard-data.mount var-lib-rancher-k3s-storage.mount\n",
		"ExecStartPre=/usr/bin/mountpoint -q /var/lib/hatchyard/data\n",
		"ExecStartPre=/usr/bin/test -f /var/lib/hatchyard/data/.hatchyard-data\n",
		"ExecStartPre=/usr/bin/mountpoint -q /var/lib/rancher/k3s/storage\n",
	} {
		if !strings.Contains(text, s) {
			t.Errorf("the drop-in lacks %q:\n%s", s, text)
		}
	}
	// Required mounts would leave k3s failed for good after a disk that
	// shows up late; k3s's own restarts must keep trying instead.
	if strings.Contains(text, "Requires") {
		t.Errorf("the drop-in requires the mounts:\n%s", text)
	}
}

func TestMountUnit(t *testing.T) {
	for in, want := range map[string]string{
		"/var/lib/hatchyard/data":      "var-lib-hatchyard-data.mount",
		"/var/lib/rancher/k3s/storage": "var-lib-rancher-k3s-storage.mount",
		"/tmp/Test-1/.x//data/":        `tmp-Test\x2d1-.x-data.mount`,
		"/.hidden":                     `\x2ehidden.mount`,
		"/":                            "-.mount",
	} {
		if got := MountUnit(in); got != want {
			t.Errorf("MountUnit(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseMountinfo(t *testing.T) {
	ms := parseMountinfo([]byte("36 25 8:16 / /var/lib/hatchyard/data rw,relatime shared:5 - ext4 /dev/sda rw\n" +
		"37 25 8:16 /storage /var/lib/rancher/k3s/storage rw,relatime shared:5 - ext4 /dev/sda rw\n" +
		"38 25 0:5 / /mnt/with\\040space rw - tmpfs tmpfs rw\n"))
	if len(ms) != 3 || ms[1].Root != "/storage" || ms[1].Dev != "8:16" || ms[2].Point != "/mnt/with space" || ms[0].Source != "/dev/sda" {
		t.Fatalf("got %+v", ms)
	}
}

func TestEnsureSetsUpABlankDisk(t *testing.T) {
	h := cloudHost(lsblkCloud, nil)
	formatted := false
	inner := h.answer
	h.answer = func(cmd string) ([]byte, error) {
		if strings.HasPrefix(cmd, "mkfs.ext4") {
			formatted = true
		}
		if formatted && cmd == "blkid -p -o export /dev/sda" {
			return []byte("TYPE=ext4\nLABEL=hatchyard-data\nUUID=new-uuid\n"), nil
		}
		return inner(cmd)
	}
	h.dirs["/var/lib/rancher/k3s"] = true
	h.usage["/var/lib/hatchyard/data"] = [2]uint64{50 << 30, 1 << 20}
	m := testManager(h)
	d, err := m.Ensure(context.Background(), Auto, "")
	if err != nil {
		t.Fatal(err)
	}
	if d.UUID != "new-uuid" {
		t.Fatalf("got %+v", d)
	}
	for _, want := range []string{
		"mkfs.ext4 -q -L hatchyard-data -m 1 /dev/sda",
		"chattr +i /var/lib/hatchyard/data",
		"mount -t ext4 -o defaults /dev/sda /var/lib/hatchyard/data",
		"chattr +i /var/lib/rancher/k3s/storage",
		"mount --bind /var/lib/hatchyard/data/storage /var/lib/rancher/k3s/storage",
		"systemctl daemon-reload",
	} {
		if !strings.Contains(h.ranAll(), want) {
			t.Errorf("did not run %q; ran:\n%s", want, h.ranAll())
		}
	}
	if !strings.Contains(string(h.files["/etc/fstab"]), "UUID=new-uuid /var/lib/hatchyard/data ext4") {
		t.Errorf("fstab:\n%s", h.files["/etc/fstab"])
	}
	if string(h.files["/etc/fstab.before-hatchyard"]) != "UUID=root-uuid / ext4 defaults 0 1\n" {
		t.Error("the fstab from before was not kept")
	}
	if !h.Exists("/var/lib/hatchyard/data/.hatchyard-data") || !h.Exists(DefaultLayout().DropIn) {
		t.Error("the marker or the drop-in is missing")
	}
	s, err := m.Status()
	if err != nil || !s.Ready() || s.Problem(m.Layout) != "" {
		t.Fatalf("status after ensure: %+v %v", s, err)
	}

	// Again: nothing is formatted or mounted twice, and nothing is
	// rewritten. lsblk may name either of the disk's two mounts.
	h.ran = nil
	h.answer = func(cmd string) ([]byte, error) {
		if strings.HasPrefix(cmd, "lsblk") {
			return []byte(strings.Replace(lsblkCloud, `"uuid":null,"mountpoint":null}`, `"uuid":"new-uuid","mountpoint":"/var/lib/rancher/k3s/storage"}`, 1)), nil
		}
		if cmd == "blkid -p -o export /dev/sda" {
			return []byte("TYPE=ext4\nLABEL=hatchyard-data\nUUID=new-uuid\n"), nil
		}
		return inner(cmd)
	}
	if _, err := m.Ensure(context.Background(), "/dev/sda", "new-uuid"); err != nil {
		t.Fatal(err)
	}
	for _, not := range []string{"mkfs", "mount -t", "mount --bind /var", "daemon-reload"} {
		if strings.Contains(h.ranAll(), not) {
			t.Errorf("a second ensure ran %q:\n%s", not, h.ranAll())
		}
	}
}

func TestEnsureRefusesStorageThatHoldsData(t *testing.T) {
	h := cloudHost(lsblkCloud, map[string]string{"/dev/sda": "TYPE=ext4\nLABEL=hatchyard-data\nUUID=u1\n"})
	h.MkdirAll("/var/lib/rancher/k3s/storage/pvc-1", 0o700)
	_, err := testManager(h).Ensure(context.Background(), Auto, "")
	if !errors.Is(err, ErrStorageHasData) || !strings.Contains(err.Error(), "hatchyard move-data") {
		t.Fatalf("got %v, want ErrStorageHasData", err)
	}
	if strings.Contains(h.ranAll(), "--bind") {
		t.Error("the storage was bound over data")
	}
}

func TestEnsureRefusesAnotherDiskThanTheSavedOne(t *testing.T) {
	h := cloudHost(lsblkCloud, nil)
	_, err := testManager(h).Ensure(context.Background(), Auto, "saved-uuid")
	if err == nil || !strings.Contains(err.Error(), "not this server's data disk") || strings.Contains(h.ranAll(), "mkfs") {
		t.Fatalf("got %v; ran %s", err, h.ranAll())
	}
}

func TestStatusProblems(t *testing.T) {
	l := DefaultLayout()
	for _, c := range []struct {
		s    State
		want string
	}{
		{State{}, "not mounted"},
		{State{Mounted: true}, "no Hatchyard marker"},
		{State{Mounted: true, Marker: true}, "not bound"},
	} {
		if p := c.s.Problem(l); !strings.Contains(p, c.want) {
			t.Errorf("%+v: %q, want %q", c.s, p, c.want)
		}
	}
	if p := (State{Size: 100, Used: 86}).Percent(); p != 86 {
		t.Errorf("percent %d", p)
	}
}

func TestPlanMove(t *testing.T) {
	all := []Step{StepPrepare, StepSnapshot, StepStop, StepCopy, StepVerify, StepSwitch, StepStart}
	for _, c := range []struct {
		name string
		o    Observed
		want []Step
		err  error
	}{
		{"fresh", Observed{K3sActive: true}, all, nil},
		// k3s stopped by hand leaves its containers running: the stop
		// still runs, to stop them before the copy.
		{"fresh, k3s stopped", Observed{}, all, nil},
		{"no backup", Observed{K3sActive: true, SkipBackup: true}, []Step{StepPrepare, StepStop, StepCopy, StepVerify, StepSwitch, StepStart}, nil},
		{"snapshot taken, cut off while copying", Observed{Snapshot: true}, []Step{StepPrepare, StepStop, StepCopy, StepVerify, StepSwitch, StepStart}, nil},
		{"rebooted after the snapshot", Observed{Snapshot: true, K3sActive: true}, []Step{StepPrepare, StepStop, StepCopy, StepVerify, StepSwitch, StepStart}, nil},
		{"cut off after the rename", Observed{OldExists: true}, []Step{StepStop, StepPrepare, StepSwitch, StepStart}, nil},
		{"rebooted after the rename", Observed{OldExists: true, K3sActive: true}, []Step{StepStop, StepPrepare, StepSwitch, StepStart}, nil},
		{"cut off before the apps ran", Observed{OldExists: true, Bound: true}, []Step{StepStart}, nil},
		{"cut off before the uncordon", Observed{OldExists: true, Bound: true, Saved: true, Started: true, K3sActive: true}, []Step{StepStart}, nil},
		{"already on the disk", Observed{Bound: true, K3sActive: true}, nil, ErrAlreadyMoved},
		{"moved, run again", Observed{Bound: true, OldExists: true, Saved: true, K3sActive: true}, nil, ErrAlreadyMoved},
		// Finished, but k3s is down: it is started.
		{"moved, k3s down", Observed{Bound: true, OldExists: true, Saved: true}, []Step{StepStart}, nil},
		{"moved, old folder freed, k3s down", Observed{Bound: true, Saved: true}, []Step{StepStart}, nil},
	} {
		got, err := PlanMove(c.o)
		if !errors.Is(err, c.err) || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v %v, want %v %v", c.name, got, err, c.want, c.err)
		}
	}
}

func TestPlanUndo(t *testing.T) {
	m := testManager(newFakeHost())
	if _, err := m.PlanUndo(Observed{Bound: true}); err == nil || !strings.Contains(err.Error(), "nothing to undo") {
		t.Fatalf("got %v", err)
	}
	got, _ := m.PlanUndo(Observed{Bound: true, OldExists: true, K3sActive: true})
	if !reflect.DeepEqual(got, []Step{StepStop, StepUnbind, StepRestore, StepStart}) {
		t.Fatalf("got %v", got)
	}
	got, _ = m.PlanUndo(Observed{Bound: true, OldExists: true})
	if !reflect.DeepEqual(got, []Step{StepStop, StepUnbind, StepRestore, StepStart}) {
		t.Fatalf("k3s stopped: got %v", got)
	}
	// Cut off between the drop-in and the rename: the data never moved,
	// and only the drop-in that holds k3s comes out.
	got, err := m.PlanUndo(Observed{BootSet: true, Started: true})
	if err != nil || !reflect.DeepEqual(got, []Step{StepUnboot, StepStart}) {
		t.Fatalf("drop-in only: got %v %v", got, err)
	}
	// A server set up with up --data-disk whose bind is missing for a
	// moment, with no move recorded: nothing to undo, nothing taken apart.
	if got, err := m.PlanUndo(Observed{BootSet: true, Mounted: true, Saved: true}); err == nil {
		t.Fatalf("a never-moved server: planned %v", got)
	}
	// Cut off while copying: the disk is mounted, the apps stopped and
	// the machine drained.
	got, err = m.PlanUndo(Observed{Mounted: true, Started: true})
	if err != nil || !reflect.DeepEqual(got, []Step{StepUnmount, StepStart}) {
		t.Fatalf("cut-off copy: got %v %v", got, err)
	}
	got, err = m.PlanUndo(Observed{BootSet: true, Mounted: true, Started: true})
	if err != nil || !reflect.DeepEqual(got, []Step{StepUnboot, StepUnmount, StepStart}) {
		t.Fatalf("cut off before the rename: got %v %v", got, err)
	}
	// Nothing to undo: the advice starts the apps and lets them run.
	_, err = m.PlanUndo(Observed{})
	if err == nil || !strings.Contains(err.Error(), StartAppsCommand) {
		t.Fatalf("nothing: %v", err)
	}
}

func TestRoomFor(t *testing.T) {
	d := Disk{Device: "/dev/sda", Size: 12 << 30}
	if err := RoomFor(d, 10<<30); err != nil {
		t.Fatalf("12 GiB for 10 GiB: %v", err)
	}
	err := RoomFor(d, 11<<30)
	if err == nil || !strings.Contains(err.Error(), "too small") || !strings.Contains(err.Error(), "13.2 GiB") {
		t.Fatalf("got %v", err)
	}
}

// moveHost is a server whose apps keep 3 GiB on the root disk, and an
// empty 50 GiB disk.
func moveHost() (*fakeHost, *Mover, *[]string) {
	h := cloudHost(lsblkCloud, nil)
	formatted := false
	inner := h.answer
	h.answer = func(cmd string) ([]byte, error) {
		if strings.HasPrefix(cmd, "mkfs.ext4") {
			formatted = true
		}
		if formatted && cmd == "blkid -p -o export /dev/sda" {
			return []byte("TYPE=ext4\nLABEL=hatchyard-data\nUUID=new-uuid\n"), nil
		}
		return inner(cmd)
	}
	h.MkdirAll("/var/lib/rancher/k3s/storage/pvc-1", 0o700)
	h.files["/var/lib/rancher/k3s/storage/pvc-1/PG_VERSION"] = []byte("16")
	h.MkdirAll("/etc/hatchyard", 0o700)
	tree := TreeCount{Files: 1200, Dirs: 40, Bytes: 3 << 30}
	h.trees["/var/lib/rancher/k3s/storage"] = tree
	h.trees["/var/lib/hatchyard/data/storage"] = tree
	h.files[DefaultLayout().KillAll] = nil
	var calls []string
	mv := &Mover{
		Manager:   testManager(h),
		StatePath: "/etc/hatchyard/data-move.json",
		Snapshot:  func(context.Context) error { calls = append(calls, "snapshot"); return nil },
		Drain:     func(context.Context) error { calls = append(calls, "drain"); return nil },
		Uncordon:  func(context.Context) error { calls = append(calls, "uncordon"); return nil },
		WaitApps:  func(context.Context) error { calls = append(calls, "wait"); return nil },
		Saved:     func(d Disk) error { calls = append(calls, "saved "+d.UUID); return nil },
		Forgot:    func() error { calls = append(calls, "forgot"); return nil },
	}
	return h, mv, &calls
}

func TestMoveRunsEveryStepInOrderAndCanBeUndone(t *testing.T) {
	h, mv, calls := moveHost()
	ctx := context.Background()
	o, err := mv.Observe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := PlanMove(o)
	if err != nil {
		t.Fatal(err)
	}
	d, err := mv.Choose(ctx, Auto)
	if err != nil {
		t.Fatal(err)
	}
	if err := mv.Move(ctx, d, steps); err != nil {
		t.Fatal(err)
	}
	want := []string{"snapshot", "drain", "saved new-uuid", "uncordon", "wait"}
	if !reflect.DeepEqual(*calls, want) {
		t.Fatalf("calls %v, want %v", *calls, want)
	}
	ran := h.ranAll()
	order := []string{
		"mkfs.ext4", "mount -t ext4", "systemctl stop k3s", DefaultLayout().KillAll,
		"rsync -aHAX --numeric-ids --delete /var/lib/rancher/k3s/storage/ /var/lib/hatchyard/data/storage/",
		"systemctl daemon-reload", "mount --bind", "systemctl start k3s",
	}
	at := 0
	for _, s := range order {
		i := strings.Index(ran[at:], s)
		if i < 0 {
			t.Fatalf("%q did not run after the step before it; ran:\n%s", s, ran)
		}
		at += i
	}
	if !h.Exists("/var/lib/rancher/k3s/storage.before-data-disk/pvc-1/PG_VERSION") {
		t.Fatal("the old data is not kept, renamed")
	}
	o, _ = mv.Observe(ctx)
	if !o.Bound || !o.OldExists {
		t.Fatalf("after the move: %+v", o)
	}

	// Undo.
	*calls = nil
	h.ran = nil
	o.K3sActive = true
	steps, err = mv.PlanUndo(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := mv.Undo(ctx, steps); err != nil {
		t.Fatal(err)
	}
	if !h.Exists("/var/lib/rancher/k3s/storage/pvc-1/PG_VERSION") || h.Exists("/var/lib/rancher/k3s/storage.before-data-disk") {
		t.Fatal("the old data is not back in place")
	}
	if strings.Contains(string(h.files["/etc/fstab"]), "hatchyard") || h.Exists(DefaultLayout().DropIn) {
		t.Fatalf("the boot still mounts the disk:\n%s", h.files["/etc/fstab"])
	}
	for _, s := range []string{"umount /var/lib/rancher/k3s/storage", "chattr -i /var/lib/rancher/k3s/storage", "umount /var/lib/hatchyard/data"} {
		if !strings.Contains(h.ranAll(), s) {
			t.Errorf("undo did not run %q:\n%s", s, h.ranAll())
		}
	}
	if !reflect.DeepEqual(*calls, []string{"drain", "forgot", "uncordon", "wait"}) {
		t.Fatalf("undo calls %v", *calls)
	}
}

func TestMoveStopsWhenTheCopyDoesNotMatch(t *testing.T) {
	h, mv, calls := moveHost()
	h.trees["/var/lib/hatchyard/data/storage"] = TreeCount{Files: 1199, Dirs: 40, Bytes: 3 << 30}
	ctx := context.Background()
	d, _ := mv.Choose(ctx, Auto)
	err := mv.Move(ctx, d, []Step{StepPrepare, StepStop, StepCopy, StepVerify, StepSwitch, StepStart})
	if err == nil || !strings.Contains(err.Error(), "does not match") || !strings.Contains(err.Error(), "untouched") {
		t.Fatalf("got %v", err)
	}
	if h.Exists("/var/lib/rancher/k3s/storage.before-data-disk") || strings.Contains(h.ranAll(), "--bind") {
		t.Fatal("the switch happened after a bad copy")
	}
	for _, c := range *calls {
		if strings.HasPrefix(c, "saved") {
			t.Fatal("the disk was saved in the settings after a bad copy")
		}
	}
}

func TestMoveResumesAfterTheRename(t *testing.T) {
	h, mv, calls := moveHost()
	ctx := context.Background()
	d, _ := mv.Choose(ctx, Auto)
	// Cut off right after the rename: the boot settings are written, the
	// old folder renamed, nothing bound.
	if err := mv.Move(ctx, d, []Step{StepPrepare, StepStop, StepCopy, StepVerify}); err != nil {
		t.Fatal(err)
	}
	if err := mv.WriteBoot(ctx, "new-uuid"); err != nil {
		t.Fatal(err)
	}
	if err := h.Rename("/var/lib/rancher/k3s/storage", "/var/lib/rancher/k3s/storage.before-data-disk"); err != nil {
		t.Fatal(err)
	}
	o, _ := mv.Observe(ctx)
	steps, err := PlanMove(o)
	if err != nil {
		t.Fatal(err)
	}
	h.answer = func(cmd string) ([]byte, error) {
		switch {
		case strings.HasPrefix(cmd, "lsblk"):
			return []byte(strings.Replace(lsblkCloud, `"uuid":null,"mountpoint":null}`, `"uuid":"new-uuid","mountpoint":"/var/lib/hatchyard/data"}`, 1)), nil
		case cmd == "blkid -p -o export /dev/sda":
			return []byte("TYPE=ext4\nLABEL=hatchyard-data\nUUID=new-uuid\n"), nil
		}
		return nil, nil
	}
	d, err = mv.Choose(ctx, Auto)
	if err != nil {
		t.Fatal(err)
	}
	*calls = nil
	if err := mv.Move(ctx, d, steps); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*calls, []string{"saved new-uuid", "uncordon", "wait"}) {
		t.Fatalf("calls %v", *calls)
	}
	if o, _ := mv.Observe(ctx); !o.Bound || !o.OldExists {
		t.Fatalf("after resuming: %+v", o)
	}
}

func TestGrowRunsResize2fsOnTheMountedDevice(t *testing.T) {
	// lsblk lists a clone of the disk (same UUID) first: grow-data must
	// take the device the kernel has mounted, not the first with the UUID.
	clone := strings.Replace(lsblkCloud, `"uuid":null,"mountpoint":null}`, `"uuid":"data-uuid","mountpoint":null}`, 1)
	h := cloudHost(clone, map[string]string{
		"/dev/sda": "TYPE=ext4\nLABEL=hatchyard-data\nUUID=data-uuid\n",
		"/dev/sdb": "TYPE=ext4\nLABEL=hatchyard-data\nUUID=data-uuid\n",
	})
	h.mounts = append(h.mounts, mountEntry{Dev: "8:16", Root: "/", Point: "/var/lib/hatchyard/data", FSType: "ext4", Source: "/dev/sdb"})
	h.usage["/var/lib/hatchyard/data"] = [2]uint64{50 << 30, 1 << 30}
	var logs []string
	m := testManager(h)
	m.Log = func(s string) { logs = append(logs, s) }
	if err := m.Grow(context.Background(), "data-uuid"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.ranAll(), "resize2fs /dev/sdb") || strings.Contains(h.ranAll(), "resize2fs /dev/sda") {
		t.Fatalf("ran %s", h.ranAll())
	}
	if len(logs) == 0 || !strings.Contains(logs[0], "already fills") {
		t.Fatalf("logs %v", logs)
	}
	h.ran = nil
	if err := m.Grow(context.Background(), "other"); err == nil || !strings.Contains(err.Error(), "not this server's data disk") || strings.Contains(h.ranAll(), "resize2fs") {
		t.Fatalf("another disk: %v", err)
	}
	h.mounts = h.mounts[:1]
	if err := m.Grow(context.Background(), "data-uuid"); err == nil || !strings.Contains(err.Error(), "not mounted") {
		t.Fatalf("a missing disk: %v", err)
	}
}
