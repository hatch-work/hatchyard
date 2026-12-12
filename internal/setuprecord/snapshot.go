package setuprecord

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"

	_ "modernc.org/sqlite" // the SQLite driver, as the gateway uses
)

// SnapshotSQLite copies the SQLite database at src to dst with VACUUM
// INTO: one read transaction, so the copy is whole and consistent even
// while another program, such as k3s, writes to src. An earlier file at
// dst is replaced. The copy is checked with quick_check before it is
// used.
func SnapshotSQLite(ctx context.Context, src, dst string) error {
	for _, p := range []string{src, dst} {
		if strings.ContainsAny(p, "?#") {
			return fmt.Errorf("the path %q cannot be opened as a database", p)
		}
	}
	if _, err := os.Stat(src); err != nil {
		return fmt.Errorf("could not read k3s's datastore %s: %v", src, err)
	}
	if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := vacuumInto(ctx, src, dst); err != nil {
		os.Remove(dst)
		return fmt.Errorf("could not copy k3s's datastore %s: %v", src, err)
	}
	if err := quickCheck(ctx, dst); err != nil {
		os.Remove(dst)
		return fmt.Errorf("the copy of k3s's datastore did not check out: %v", err)
	}
	return os.Chmod(dst, 0o600)
}

func vacuumInto(ctx context.Context, src, dst string) error {
	db, err := sql.Open("sqlite", src+"?_pragma=busy_timeout(30000)")
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(ctx, "VACUUM INTO ?", dst)
	return err
}

func quickCheck(ctx context.Context, p string) error {
	db, err := sql.Open("sqlite", p+"?mode=ro")
	if err != nil {
		return err
	}
	defer db.Close()
	var res string
	if err := db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&res); err != nil {
		return err
	}
	if res != "ok" {
		return errors.New(res)
	}
	return nil
}
