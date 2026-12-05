//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/hatch-work/hatchyard/internal/bundles"
)

// A lock file left by a command that was killed, or by a reboot, holds no
// kernel lock, so the next command takes the lock and writes itself in.
func TestFileLockStaleFileDoesNotBlock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, lockFile)
	if err := os.WriteFile(path, []byte("pid 999999\nstarted 2026-01-01T00:00:00Z\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unlock, err := fileLock(dir)(bundles.InstallLock)
	if err != nil {
		t.Fatalf("a stale lock file blocked: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("pid %d\nstarted ", os.Getpid()); !strings.HasPrefix(string(b), want) || strings.Contains(string(b), "999999") {
		t.Fatalf("lock file %q, want it to start %q", b, want)
	}
	unlock()
	if fileExists(path) {
		t.Fatal("unlock left the lock file")
	}
}

// A holder with its own open file (as another process would have) blocks,
// and the busy message names it from what it wrote; once it lets go, the
// lock can be taken.
func TestFileLockLiveHolderBlocks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, lockFile)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("pid 4242\nstarted 2026-12-04T10:00:00Z\n"); err != nil {
		t.Fatal(err)
	}
	_, err = fileLock(dir)(bundles.InstallLock)
	if !errors.Is(err, bundles.ErrLocked) {
		t.Fatalf("lock under a live holder: %v, want ErrLocked", err)
	}
	want := "another hatchyard command is already running; wait for it to finish. It is pid 4242, started 2026-12-04T10:00:00Z. If no other hatchyard command is running, delete " + path + " and try again."
	if err.Error() != want {
		t.Fatalf("busy message\n%q\nwant\n%q", err, want)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "pid 4242") {
		t.Fatalf("the busy attempt changed the holder's file: %q", b)
	}

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	unlock, err := fileLock(dir)(bundles.InstallLock)
	if err != nil {
		t.Fatalf("lock after the holder let go: %v", err)
	}
	unlock()
}

// unlock lets the kernel lock go, so another open file can take it.
func TestFileLockUnlockReleases(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, lockFile)
	unlock, err := fileLock(dir)(bundles.InstallLock)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("flock while held: %v, want EWOULDBLOCK", err)
	}
	unlock()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("flock after unlock: %v", err)
	}
}
