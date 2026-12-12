package datadisk

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// parkedHost is a server with its data disk mounted and k3s's storage
// bound to it.
func parkedHost() (*fakeHost, *Manager) {
	h := newFakeHost()
	l := DefaultLayout()
	h.mounts = append(h.mounts,
		mountEntry{Dev: "8:16", Root: "/", Point: l.MountPoint, FSType: "ext4", Source: "/dev/sda"},
		mountEntry{Dev: "8:16", Root: "/storage", Point: l.StorageDir, FSType: "ext4", Source: "/dev/sda"})
	return h, testManager(h)
}

func TestUnmountFlushesThenUnmountsBindThenDisk(t *testing.T) {
	ctx := context.Background()
	h, m := parkedHost()
	h.k3sStopped = true
	if err := m.Unmount(ctx); err != nil {
		t.Fatal(err)
	}
	ran := h.ranAll()
	want := []string{"sync", "umount /var/lib/rancher/k3s/storage", "umount /var/lib/hatchyard/data"}
	at := -1
	for _, w := range want {
		i := strings.Index(ran, w)
		if i <= at {
			t.Fatalf("%q not after the step before it:\n%s", w, ran)
		}
		at = i
	}
	if st, _ := m.Status(); st.Mounted || st.Bound {
		t.Fatalf("still mounted: %+v", st)
	}
	// Again: nothing left to unmount, no error.
	if err := m.Unmount(ctx); err != nil {
		t.Fatal(err)
	}
	for _, c := range h.ran {
		if strings.HasPrefix(c, "rm") || strings.HasPrefix(c, "wipefs") || strings.HasPrefix(c, "mkfs") {
			t.Fatalf("ran %q", c)
		}
	}
}

func TestUnmountRefusesWhileK3sRuns(t *testing.T) {
	h, m := parkedHost()
	if err := m.Unmount(context.Background()); !errors.Is(err, ErrK3sRuns) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(h.ranAll(), "umount") {
		t.Fatal("unmounted while k3s runs")
	}
}

func TestUnmountRefusesStackedMounts(t *testing.T) {
	h, m := parkedHost()
	h.k3sStopped = true
	l := DefaultLayout()
	h.mounts = append(h.mounts, mountEntry{Dev: "8:16", Root: "/storage", Point: l.StorageDir, FSType: "ext4", Source: "/dev/sda"})
	if err := m.Unmount(context.Background()); err == nil || !strings.Contains(err.Error(), "stacked") {
		t.Fatalf("err = %v", err)
	}
}

func TestSetupRecordIsOnTheDisk(t *testing.T) {
	if got := DefaultLayout().SetupRecord(); got != "/var/lib/hatchyard/data/setup/record" {
		t.Fatal(got)
	}
}
