package setuprecord

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func TestSnapshotSQLiteCopiesAConsistentDatabase(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	src := filepath.Join(dir, "state.db")
	db, err := sql.Open("sqlite", src+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE kine (name TEXT, value BLOB)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO kine VALUES ('/registry/secrets/a', 'x')`); err != nil {
		t.Fatal(err)
	}
	// The writer keeps its connection open, as k3s does.
	dst := filepath.Join(dir, "copy.db")
	if err := SnapshotSQLite(ctx, src, dst); err != nil {
		t.Fatal(err)
	}
	cp, err := sql.Open("sqlite", dst)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := cp.QueryRow(`SELECT count(*) FROM kine`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows = %d, %v", n, err)
	}
	cp.Close()
	// Again, over the earlier copy.
	if err := SnapshotSQLite(ctx, src, dst); err != nil {
		t.Fatalf("second snapshot: %v", err)
	}
	if err := SnapshotSQLite(ctx, filepath.Join(dir, "missing.db"), filepath.Join(dir, "x.db")); err == nil {
		t.Fatal("a missing datastore was copied")
	}
}
