package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// PutBackupStatus keeps the agent's latest backup status.
func (s *Store) PutBackupStatus(st model.BackupStatus, at time.Time) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO backup_status (one, status_json, reported_at) VALUES (1, ?, ?)
		ON CONFLICT(one) DO UPDATE SET status_json = excluded.status_json, reported_at = excluded.reported_at`, string(b), fmtTime(at))
	return err
}

// BackupStatus is the latest status the agent reported, or ErrNotFound.
func (s *Store) BackupStatus() (model.BackupStatus, error) {
	var st model.BackupStatus
	var js string
	var at sql.NullString
	err := s.db.QueryRow(`SELECT status_json, reported_at FROM backup_status WHERE one = 1`).Scan(&js, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return st, ErrNotFound
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal([]byte(js), &st); err != nil {
		return model.BackupStatus{}, fmt.Errorf("the stored backup status is damaged: %w", err)
	}
	st.ReportedAt = parseTime(at)
	return st, nil
}

// Snapshot writes a consistent copy of the whole database to w while the
// gateway keeps running: VACUUM INTO a private file in dir, which SQLite
// reads inside one read transaction, then that file is streamed and
// deleted. size, when not nil, is told the copy's length before it is
// written, so a receiver can tell a whole copy from a cut one.
func (s *Store) Snapshot(ctx context.Context, dir string, w io.Writer, size func(int64)) error {
	tmp, err := os.MkdirTemp(dir, "hatchyard-db-copy-")
	if err != nil {
		return fmt.Errorf("could not make room for the database copy: %w", err)
	}
	defer os.RemoveAll(tmp)
	path := filepath.Join(tmp, "copy.db")
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
		return fmt.Errorf("could not copy the database: %w", err)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if size != nil {
		size(fi.Size())
	}
	n, err := io.Copy(w, f)
	if err == nil && n != fi.Size() {
		err = errors.New("the database copy changed size while it was sent")
	}
	return err
}
