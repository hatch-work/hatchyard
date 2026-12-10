package console

import (
	"database/sql"
	"errors"
	"sync"
	"time"
)

// LastInstall is the workspace the account last opened, or ErrNotFound.
func (s *Store) LastInstall(accountID int64) (string, error) {
	var id string
	err := s.db.QueryRow(`SELECT install_id FROM last_install WHERE account_id = ?`, accountID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}

// SetLastInstall remembers the workspace the account last opened.
func (s *Store) SetLastInstall(accountID int64, installID string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO last_install (account_id, install_id, at) VALUES (?, ?, ?)
ON CONFLICT(account_id) DO UPDATE SET install_id = excluded.install_id, at = excluded.at`,
		accountID, installID, at.UTC().Format(time.RFC3339))
	return err
}

// noteLastInstall records in as the account's last workspace. It writes only
// when that differs from what is stored; a failed write is not worth failing
// the page for.
func (s *Server) noteLastInstall(accountID int64, in *Install) {
	if v, ok := s.lastNoted.Load(accountID); ok && v == in.ID {
		return
	}
	mu, _ := s.lastNoteMu.LoadOrStore(accountID, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	if v, ok := s.lastNoted.Load(accountID); ok && v == in.ID {
		return
	}
	if err := s.store.SetLastInstall(accountID, in.ID, s.now()); err != nil {
		s.lastNoted.Delete(accountID)
		s.log.Warn("last workspace not saved", "err", err)
		return
	}
	lastInstallWritten()
	s.lastNoted.Store(accountID, in.ID)
}

// lastInstallWritten runs between the stored write and the cache update; a
// test holds it to show the two stay in step.
var lastInstallWritten = func() {}

// landingInstall is the workspace GET / opens: the account's last one when it
// is still among the team's installs now, else the only one, else "". The
// stored id is only ever compared with the team's current list, so a removed
// workspace, lost access or another team's id all fall through.
func (s *Server) landingInstall(accountID int64, ins []Install) string {
	if last, err := s.store.LastInstall(accountID); err == nil {
		for _, in := range ins {
			if in.ID == last {
				return in.ID
			}
		}
	}
	if len(ins) == 1 {
		return ins[0].ID
	}
	return ""
}
