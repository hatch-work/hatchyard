package console

import (
	"time"
)

// appCred is one need of an app and the credential chosen for it. The
// value never passes through here: the vault resolves it at push time.
type appCred struct {
	InstallID    string
	AppID        string
	AppName      string
	Need         string
	CredentialID string
	TeamID       int64
	CreatedBy    int64
	CreatedAt    time.Time
}

// AppCreds lists the credentials chosen for one app of an install, by need.
func (s *Store) AppCreds(installID, appID string) ([]appCred, error) {
	rows, err := s.db.Query(`SELECT install_id, app_id, app_name, need, credential_id, team_id, COALESCE(created_by, 0), created_at
		FROM app_credentials WHERE install_id = ? AND app_id = ? ORDER BY need`, installID, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []appCred
	for rows.Next() {
		var c appCred
		var created string
		if err := rows.Scan(&c.InstallID, &c.AppID, &c.AppName, &c.Need, &c.CredentialID, &c.TeamID, &c.CreatedBy, &created); err != nil {
			return nil, err
		}
		c.CreatedAt = parseTS(created)
		out = append(out, c)
	}
	return out, rows.Err()
}

// AppNameOf finds the name of an app the console recorded, for the bind
// requests an owner sees: its name, or false when the console has no row.
func (s *Store) AppNameOf(installID, appID string) (string, bool) {
	var name string
	if err := s.db.QueryRow(`SELECT app_name FROM app_credentials WHERE install_id = ? AND app_id = ? LIMIT 1`, installID, appID).Scan(&name); err != nil {
		return "", false
	}
	return name, true
}

// SetAppCred records (or replaces) the credential chosen for a need.
func (s *Store) SetAppCred(c appCred) error {
	_, err := s.db.Exec(`INSERT INTO app_credentials (install_id, app_id, app_name, need, credential_id, team_id, created_by, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(install_id, app_id, need) DO UPDATE SET credential_id = excluded.credential_id, created_by = excluded.created_by, created_at = excluded.created_at`,
		c.InstallID, c.AppID, c.AppName, c.Need, c.CredentialID, c.TeamID, c.CreatedBy, ts(c.CreatedAt))
	return err
}

// DeleteAppCred forgets the credential chosen for one need.
func (s *Store) DeleteAppCred(installID, appID, need string) error {
	_, err := s.db.Exec(`DELETE FROM app_credentials WHERE install_id = ? AND app_id = ? AND need = ?`, installID, appID, need)
	return err
}

// DeleteAppCreds forgets every credential chosen for an app.
func (s *Store) DeleteAppCreds(installID, appID string) error {
	_, err := s.db.Exec(`DELETE FROM app_credentials WHERE install_id = ? AND app_id = ?`, installID, appID)
	return err
}
