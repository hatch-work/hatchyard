package datadisk

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestPeekMountsReadOnlyAndChangesNothing(t *testing.T) {
	h := cloudHost(lsblkCloud, map[string]string{"/dev/sda": "TYPE=ext4\nLABEL=hatchyard-data\nUUID=data-uuid\n"})
	fstab := string(h.files["/etc/fstab"])
	var seen string
	found, err := testManager(h).Peek(context.Background(), Auto, func(root string) error {
		seen = root
		if _, ok := mountAt(parseMountinfo(h.mountinfo()), root); !ok {
			t.Errorf("%s is not mounted while look runs", root)
		}
		return nil
	})
	if err != nil || !found || seen != peekView {
		t.Fatalf("found %v, root %q, err %v", found, seen, err)
	}
	if !strings.Contains(h.ranAll(), "mount -t ext4 -o ro,noexec,nosuid,nodev /dev/sda "+peekView) || !strings.Contains(h.ranAll(), "umount "+peekView) {
		t.Fatalf("ran:\n%s", h.ranAll())
	}
	for _, not := range []string{"mkfs", "chattr", "--bind", "daemon-reload", DefaultLayout().MountPoint} {
		if strings.Contains(h.ranAll(), not) {
			t.Errorf("peek ran %q:\n%s", not, h.ranAll())
		}
	}
	if string(h.files["/etc/fstab"]) != fstab || h.Exists("/etc/fstab.before-hatchyard") || h.Exists(DefaultLayout().DropIn) || h.Exists(peekView) {
		t.Error("peek left something behind")
	}
	if ms := parseMountinfo(h.mountinfo()); len(ms) != 1 {
		t.Errorf("mounts left: %+v", ms)
	}
}

func TestPeekUnmountsWhenLookFails(t *testing.T) {
	h := cloudHost(lsblkCloud, map[string]string{"/dev/sda": "TYPE=ext4\nLABEL=hatchyard-data\nUUID=data-uuid\n"})
	refused := errors.New("refused")
	_, err := testManager(h).Peek(context.Background(), Auto, func(string) error { return refused })
	if !errors.Is(err, refused) || !strings.Contains(h.ranAll(), "umount "+peekView) {
		t.Fatalf("err %v; ran:\n%s", err, h.ranAll())
	}
}

func TestPeekDoesNotMountABlankDisk(t *testing.T) {
	h := cloudHost(lsblkCloud, nil)
	found, err := testManager(h).Peek(context.Background(), Auto, func(string) error {
		t.Error("look was called for a blank disk")
		return nil
	})
	if err != nil || found || strings.Contains(h.ranAll(), "mount") {
		t.Fatalf("found %v, err %v; ran:\n%s", found, err, h.ranAll())
	}
}

func TestPeekReadsADiskAlreadyMountedInPlace(t *testing.T) {
	mounted := strings.Replace(lsblkCloud, `"uuid":null,"mountpoint":null}`, `"uuid":"data-uuid","mountpoint":"/var/lib/hatchyard/data"}`, 1)
	h := cloudHost(mounted, map[string]string{"/dev/sda": "TYPE=ext4\nLABEL=hatchyard-data\nUUID=data-uuid\n"})
	h.mounts = append(h.mounts, mountEntry{Dev: "8:0", Root: "/", Point: "/var/lib/hatchyard/data", FSType: "ext4", Source: "/dev/sda"})
	var seen string
	if _, err := testManager(h).Peek(context.Background(), Auto, func(root string) error { seen = root; return nil }); err != nil {
		t.Fatal(err)
	}
	if seen != "/var/lib/hatchyard/data" || strings.Contains(h.ranAll(), "mount -t") {
		t.Fatalf("root %q; ran:\n%s", seen, h.ranAll())
	}
}
