//go:build live

// The keep-disk live test parks a server and brings it back from its data
// disk alone (docs/specs/2026-12-11-hatchyard-keep-disk.md). It installs
// Hatchyard with a data disk, puts a file in the gateway's volume, parks,
// then makes the machine new: it deletes Hatchyard's config folder, the
// agent's unit and k3s (k3s-uninstall.sh, run only once the disk is
// unmounted, so the data on it is out of reach). Then up --data-disk brings
// the server back with the recovery key, and the test checks that the
// gateway answers and the file is still there.
//
// It changes the whole machine: run it by hand, as root, on a throwaway
// Linux server with an empty extra disk and a domain whose yard. name
// points at the server:
//
//	sudo HATCHYARD_LIVE_KEEPDISK=1 HATCHYARD_LIVE_DOMAIN=example.com \
//	  HATCHYARD_LIVE_EMAIL=you@example.com HATCHYARD_LIVE_DISK=/dev/sdb \
//	  HATCHYARD_BIN=/usr/local/bin/hatchyard \
//	  go test -tags live -run '^TestLiveKeepDisk$' ./internal/livetest/ -v -timeout 60m
package livetest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestLiveKeepDisk(t *testing.T) {
	if os.Getenv("HATCHYARD_LIVE_KEEPDISK") != "1" {
		t.Skip("set HATCHYARD_LIVE_KEEPDISK=1 to run the keep-disk live test (root, Linux, throwaway server)")
	}
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("the keep-disk live test needs Linux and root")
	}
	domain, email, disk, bin := os.Getenv("HATCHYARD_LIVE_DOMAIN"), os.Getenv("HATCHYARD_LIVE_EMAIL"), os.Getenv("HATCHYARD_LIVE_DISK"), os.Getenv("HATCHYARD_BIN")
	if domain == "" || email == "" || disk == "" || bin == "" {
		t.Fatal("set HATCHYARD_LIVE_DOMAIN, HATCHYARD_LIVE_EMAIL, HATCHYARD_LIVE_DISK and HATCHYARD_BIN")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 55*time.Minute)
	defer cancel()
	hy := func(stdin string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("hatchyard %s: %v\n%s", strings.Join(args, " "), err, redact(string(out)))
		}
		return string(out)
	}
	sh := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// 1. A server with a data disk; the recovery key is shown once.
	out := hy("", "up", "--domain", domain, "--email", email, "--data-disk", disk)
	key := regexp.MustCompile(`hyrk_[A-Za-z0-9_-]{43}`).FindString(out)
	if key == "" {
		t.Fatal("up did not show a recovery key")
	}
	// A file in the gateway's volume, on the disk.
	folders, err := filepath.Glob("/var/lib/hatchyard/data/storage/*_hatchyard_hatchyard-data")
	if err != nil || len(folders) != 1 {
		t.Fatalf("the gateway's volume folder: %v %v", folders, err)
	}
	marker := filepath.Join(folders[0], "keep-disk-live-test")
	writeFile(t, marker, "still here\n")

	// 2. Park: everything stops and the disk is unmounted.
	out = hy("", "park")
	if !strings.Contains(out, "safe to delete this server") {
		t.Fatalf("park:\n%s", out)
	}
	if exec.CommandContext(ctx, "mountpoint", "-q", "/var/lib/hatchyard/data").Run() == nil {
		t.Fatal("the data disk is still mounted after park")
	}

	// 3. A new machine, as far as Hatchyard can tell: no config, no agent,
	// no k3s. The disk is unmounted, so k3s-uninstall.sh cannot reach it.
	sh("systemctl", "disable", "--now", "hatchyard-agent")
	sh("rm", "-f", "/etc/systemd/system/hatchyard-agent.service")
	sh("/usr/local/bin/k3s-uninstall.sh")
	sh("rm", "-rf", "/etc/hatchyard")
	sh("sed", "-i", `\#/var/lib/hatchyard/data#d`, "/etc/fstab")
	sh("systemctl", "daemon-reload")

	// 4a. Another key is refused before anything changes: the disk is not
	// mounted in its place, fstab is as it was, no config folder is made.
	fstab, err := os.ReadFile("/etc/fstab")
	if err != nil {
		t.Fatal(err)
	}
	wrong := "hyrk_" + strings.Repeat("A", 43)
	cmd := exec.CommandContext(ctx, bin, "up", "--data-disk", disk, "--recovery-key-file", "-")
	cmd.Stdin = strings.NewReader(wrong + "\n")
	if refused, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(refused), "This is not this data disk's recovery key. Nothing on this server or its data disk was changed.") {
		t.Fatalf("a wrong key: %v\n%s", err, redact(string(refused)))
	}
	if after, _ := os.ReadFile("/etc/fstab"); string(after) != string(fstab) {
		t.Fatal("a refused restore changed /etc/fstab")
	}
	for _, p := range []string{"/var/lib/hatchyard/data", "/run/hatchyard-peek"} {
		if exec.CommandContext(ctx, "mountpoint", "-q", p).Run() == nil {
			t.Fatalf("a refused restore left the disk mounted at %s", p)
		}
	}
	if _, err := os.Stat("/etc/hatchyard"); err == nil {
		t.Fatal("a refused restore made /etc/hatchyard")
	}

	// 4. Back from the disk, the key on standard input.
	out = hy(key+"\n", "up", "--data-disk", disk, "--recovery-key-file", "-")
	if strings.Contains(out, key) {
		t.Fatal("the recovery key was printed")
	}
	if !strings.Contains(out, "is back on this machine") {
		t.Fatalf("restore:\n%s", redact(out))
	}
	b, err := os.ReadFile(marker)
	if err != nil || string(b) != "still here\n" {
		t.Fatalf("the file in the gateway's volume: %q %v", b, err)
	}
	if st := hy("", "status"); !strings.Contains(st, "hatchyard") {
		t.Fatalf("status:\n%s", st)
	}
	// 5. Again: a start of the installed server, nothing restored twice.
	hy("", "up", "--data-disk", "auto")
}
