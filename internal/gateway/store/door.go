package store

// The front door's records (gateway/door.go): the door client, kept on
// the install's row, and the sessions of people signed in to private
// apps.

import (
	"database/sql"
	"errors"
	"time"
)

// DoorClient is the door client as the JSON the gateway saved, with its
// secret sealed, or "" for none. It is "" until InstallID has made the
// install's row.
func (s *Store) DoorClient() (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT door_client FROM install WHERE one = 1`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetDoorClient saves the door client ("" clears it). The install's row
// must exist (InstallID).
func (s *Store) SetDoorClient(v string) error {
	res, err := s.db.Exec(`UPDATE install SET door_client = ? WHERE one = 1`, v)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("the install has no id yet")
	}
	return nil
}

// DoorSession is one browser signed in to one private app. IDHash is the
// SHA-256 of its cookie, in hex; Refresh the console's refresh token,
// sealed.
type DoorSession struct {
	IDHash    string
	AppID     string
	Sub       string
	Email     string
	TeamID    string
	Role      string
	Refresh   []byte
	CheckedAt time.Time
	ExpiresAt time.Time
	CreatedAt time.Time
}

// PutDoorSession stores a session, replacing one with the same IDHash.
func (s *Store) PutDoorSession(d DoorSession) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO door_sessions (id_hash, app_id, sub, email, team_id, role, refresh, checked_at, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.IDHash, d.AppID, d.Sub, d.Email, d.TeamID, d.Role, d.Refresh, d.CheckedAt.Unix(), d.ExpiresAt.Unix(), d.CreatedAt.Unix())
	return err
}

// GetDoorSession reads a session by IDHash; ErrNotFound when there is none.
func (s *Store) GetDoorSession(idHash string) (DoorSession, error) {
	var d DoorSession
	var checked, expires, created int64
	err := s.db.QueryRow(`SELECT id_hash, app_id, sub, email, team_id, role, refresh, checked_at, expires_at, created_at FROM door_sessions WHERE id_hash = ?`, idHash).
		Scan(&d.IDHash, &d.AppID, &d.Sub, &d.Email, &d.TeamID, &d.Role, &d.Refresh, &checked, &expires, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	if err != nil {
		return d, err
	}
	d.CheckedAt, d.ExpiresAt, d.CreatedAt = time.Unix(checked, 0).UTC(), time.Unix(expires, 0).UTC(), time.Unix(created, 0).UTC()
	return d, nil
}

// DeleteDoorSession removes a session; a missing one is not an error.
func (s *Store) DeleteDoorSession(idHash string) error {
	_, err := s.db.Exec(`DELETE FROM door_sessions WHERE id_hash = ?`, idHash)
	return err
}

// DeleteDoorSessions removes every session: when the door client changes
// to another console or team, or is cleared.
func (s *Store) DeleteDoorSessions() error {
	_, err := s.db.Exec(`DELETE FROM door_sessions`)
	return err
}

// DeleteDoorSessionsForApp removes the sessions of one app: when it opens
// to anyone, or is removed. A session found again later is not trusted.
func (s *Store) DeleteDoorSessionsForApp(appID string) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM door_sessions WHERE app_id = ?`, appID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PruneDoorSessions removes the sessions that ended before now, and
// returns how many.
func (s *Store) PruneDoorSessions(now time.Time) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM door_sessions WHERE expires_at <= ?`, now.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
