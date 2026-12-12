package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/datadisk"
)

// fakeDisk replaces what the data disk does to the machine.
type fakeDisk struct {
	ensured []string // spec|uuid
	peeked  []string // spec
	grown   []string
	state   datadisk.State
	err     error
}

func installFakeDisk(t *testing.T) *fakeDisk {
	t.Helper()
	f := &fakeDisk{state: datadisk.State{Mounted: true, Marker: true, Bound: true, Size: 100, Used: 10}}
	saved := diskDeps
	t.Cleanup(func() { diskDeps = saved })
	diskDeps.ensure = func(_ context.Context, spec, uuid string, log func(string)) (*config.DataDisk, error) {
		f.ensured = append(f.ensured, spec+"|"+uuid)
		if f.err != nil {
			return nil, f.err
		}
		log("data disk ready")
		return &config.DataDisk{Device: "/dev/disk/by-id/scsi-0Example_Volume_data-1", UUID: "disk-uuid"}, nil
	}
	diskDeps.grow = func(_ context.Context, uuid string, _ func(string)) error {
		f.grown = append(f.grown, uuid)
		return nil
	}
	diskDeps.peek = func(_ context.Context, spec string, _ func(string) error) (bool, error) {
		f.peeked = append(f.peeked, spec)
		return false, nil // a blank disk
	}
	diskDeps.status = func() (datadisk.State, error) { return f.state, nil }
	diskDeps.goos = func() string { return "linux" }
	diskDeps.euid = func() int { return 0 }
	return f
}

func TestUpSetsTheDataDiskUpBeforeK3s(t *testing.T) {
	f := installFakeUp(t)
	disk := installFakeDisk(t)
	dir := t.TempDir()
	code, _, errOut := run(t, upArgs(dir, "--data-disk", "auto")...)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if len(disk.ensured) != 1 || disk.ensured[0] != "auto|" {
		t.Fatalf("ensured %v", disk.ensured)
	}
	if !strings.Contains(errOut, "data disk ready") || strings.Index(errOut, "data disk ready") > strings.Index(errOut, "k3s is running") {
		t.Fatalf("the disk was not set up before k3s:\n%s", errOut)
	}
	in, err := config.LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	if in.DataDisk == nil || in.DataDisk.UUID != "disk-uuid" {
		t.Fatalf("saved %+v", in.DataDisk)
	}
	_ = f
}

func TestUpDataDiskRefusals(t *testing.T) {
	for _, c := range []struct {
		name  string
		extra []string
		euid  int
		want  string
	}{
		{"kubeconfig", []string{"--data-disk", "auto", "--kubeconfig", "/tmp/kc"}, 0, "for k3s on this server"},
		{"not root", []string{"--data-disk", "auto"}, 1000, "needs root"},
		{"not a path", []string{"--data-disk", "sdb"}, 0, "not \"sdb\""},
	} {
		f := installFakeUp(t)
		disk := installFakeDisk(t)
		diskDeps.euid = func() int { return c.euid }
		code, _, errOut := run(t, upArgs(t.TempDir(), c.extra...)...)
		if code == 0 || !strings.Contains(errOut, c.want) {
			t.Errorf("%s: exit %d %s", c.name, code, errOut)
		}
		if len(disk.ensured) != 0 || f.called("ensureK3s") || f.called("connect") {
			t.Errorf("%s: went on: disk %v calls %v", c.name, disk.ensured, f.calls)
		}
	}
}

func TestUpDataDiskFailureStopsBeforeK3s(t *testing.T) {
	f := installFakeUp(t)
	disk := installFakeDisk(t)
	disk.err = errors.New("There is more than one empty disk on this server")
	code, _, errOut := run(t, upArgs(t.TempDir(), "--data-disk", "auto")...)
	if code == 0 || !strings.Contains(errOut, "more than one empty disk") || !strings.Contains(errOut, "--data-disk auto") || f.called("ensureK3s") {
		t.Fatalf("exit %d calls %v: %s", code, f.calls, errOut)
	}
}

func TestUpgradeDataDisk(t *testing.T) {
	disk := installFakeDisk(t)
	var logs []string
	log := func(s string) { logs = append(logs, s) }
	ctx := context.Background()
	k3s := &config.Install{Kubeconfig: cluster.K3sKubeconfig}

	// No disk, none named: nothing.
	if d, err := upgradeDataDisk(ctx, k3s, systemConfigDir, "", log); d != nil || err != nil || len(disk.ensured) != 0 {
		t.Fatalf("got %v %v %v", d, err, disk.ensured)
	}
	// No disk, one named: move-data's.
	_, err := upgradeDataDisk(ctx, k3s, systemConfigDir, "auto", log)
	if err == nil || !strings.Contains(err.Error(), "sudo hatchyard move-data --data-disk auto") || len(disk.ensured) != 0 {
		t.Fatalf("got %v", err)
	}
	// A disk saved: checked with its own device and UUID, then grown.
	saved := &config.Install{Kubeconfig: cluster.K3sKubeconfig, DataDisk: &config.DataDisk{Device: "/dev/disk/by-id/old", UUID: "disk-uuid"}}
	d, err := upgradeDataDisk(ctx, saved, systemConfigDir, "", log)
	if err != nil || d == nil || disk.ensured[0] != "/dev/disk/by-id/old|disk-uuid" || disk.grown[0] != "disk-uuid" {
		t.Fatalf("got %v %v ensured %v grown %v", d, err, disk.ensured, disk.grown)
	}
	// Not root: left alone, said.
	diskDeps.euid = func() int { return 1000 }
	if d, err := upgradeDataDisk(ctx, saved, systemConfigDir, "", log); err != nil || d != saved.DataDisk || len(disk.ensured) != 1 {
		t.Fatalf("not root: %v %v", d, err)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "needs root") {
		t.Fatalf("logs %v", logs)
	}
	// The disk is not right: said, plainly.
	diskDeps.euid = func() int { return 0 }
	disk.err = errors.New("the data disk (file system disk-uuid) is not attached to this server")
	if _, err := upgradeDataDisk(ctx, saved, systemConfigDir, "", log); err == nil || !strings.Contains(err.Error(), "not attached") {
		t.Fatalf("got %v", err)
	}
}

func TestDataDiskLine(t *testing.T) {
	disk := installFakeDisk(t)
	cfg := &config.Install{DataDisk: &config.DataDisk{Device: "/dev/disk/by-id/scsi-0Example_Volume_data-1", UUID: "u"}}
	disk.state = datadisk.State{Mounted: true, Marker: true, Bound: true, Size: 50 << 30, Used: 5 << 30}
	if line, ok := dataDiskLine(cfg); !ok || line != "Data disk: /dev/disk/by-id/scsi-0Example_Volume_data-1, 10% used of 50.0 GiB." {
		t.Fatalf("%v %q", ok, line)
	}
	disk.state.Used = 45 << 30
	if line, ok := dataDiskLine(cfg); ok || !strings.Contains(line, "grow-data") {
		t.Fatalf("%v %q", ok, line)
	}
	disk.state = datadisk.State{}
	if line, ok := dataDiskLine(cfg); ok || !strings.Contains(line, "not mounted") {
		t.Fatalf("%v %q", ok, line)
	}
	if line, ok := dataDiskLine(&config.Install{}); !ok || line != "" {
		t.Fatalf("no disk: %v %q", ok, line)
	}
}

func TestUnfinishedMoveLine(t *testing.T) {
	dir := t.TempDir()
	if line := unfinishedMoveLine(dir); line != "" {
		t.Fatalf("no move: %q", line)
	}
	state := filepath.Join(dir, moveStateFile)
	if err := os.WriteFile(state, []byte(`{"device":"x","uuid":"u","snapshot":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	line := unfinishedMoveLine(dir)
	for _, s := range []string{"has not finished", "move-data --data-disk auto --config-dir", "move-data --undo --config-dir"} {
		if !strings.Contains(line, s) {
			t.Errorf("the line does not say %q: %q", s, line)
		}
	}
	if err := os.WriteFile(state, []byte(`{"device":"x","uuid":"u","undone":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if line := unfinishedMoveLine(dir); line != "" {
		t.Fatalf("an undone move: %q", line)
	}
}

func TestMoveDataRefusals(t *testing.T) {
	installFakeDisk(t)
	dir := t.TempDir()
	if code, _, errOut := run(t, "move-data", "--config-dir", dir, "--data-disk", "auto"); code == 0 || !strings.Contains(errOut, "not installed") {
		t.Fatalf("not installed: %d %s", code, errOut)
	}
	if err := config.SaveInstall(dir, &config.Install{Domain: "example.com", Kubeconfig: "/home/me/.kube/config"}); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := run(t, "move-data", "--config-dir", dir, "--data-disk", "auto"); code == 0 || !strings.Contains(errOut, "move-data is for k3s") {
		t.Fatalf("not k3s: %d %s", code, errOut)
	}
	if code, _, errOut := run(t, "move-data", "--config-dir", dir, "--undo", "--data-disk", "auto"); code == 0 || !strings.Contains(errOut, "--undo takes no other flag") {
		t.Fatalf("undo with a disk: %d %s", code, errOut)
	}
	if code, _, errOut := run(t, "grow-data", "--config-dir", dir); code == 0 || !strings.Contains(errOut, "has no data disk") {
		t.Fatalf("grow without a disk: %d %s", code, errOut)
	}
}

func TestDowntimeEstimate(t *testing.T) {
	if got := downtime(10 << 30); got < 3*time.Minute || got > 4*time.Minute {
		t.Fatalf("10 GiB: %s", got)
	}
	if got := downtime(0); got != 2*time.Minute {
		t.Fatalf("nothing: %s", got)
	}
}
