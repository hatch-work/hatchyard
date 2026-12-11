//go:build !windows

package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// The owner is the database's, or its folder's before the database exists.
func TestConsoleOwner(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "console.db")
	uid, gid, err := consoleOwner(db)
	if err != nil || uid != os.Getuid() || gid != os.Getgid() {
		t.Fatalf("no database yet: %d %d %v", uid, gid, err)
	}
	if err := os.WriteFile(db, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	uid, gid, err = consoleOwner(db)
	if err != nil || uid != os.Getuid() || gid != os.Getgid() {
		t.Fatalf("database: %d %d %v", uid, gid, err)
	}
	if _, _, err := consoleOwner(filepath.Join(dir, "absent", "console.db")); err == nil {
		t.Fatal("a missing folder gave an owner")
	}
	// Not root: chownLikeDB changes nothing and succeeds.
	if os.Geteuid() != 0 {
		if err := chownLikeDB(db, db); err != nil {
			t.Fatal(err)
		}
	}
}
