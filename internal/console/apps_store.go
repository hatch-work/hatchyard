package console

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// stackApp is an app a team installed on a stack from this console. The
// stack is the gateway's own install id, so every account's install of one
// gateway shares the record.
type stackApp struct {
	TeamID    int64
	StackID   string
	AppID     string
	AppName   string
	CreatedBy int64
	CreatedAt time.Time
}

// appCred is one need of an app and the credential whose values the stack
// holds for it. The value never passes through here.
type appCred struct {
	Need         string
	CredentialID string
	CreatedBy    int64
	CreatedAt    time.Time
}

// errAppTaken is a stack app the team already recorded.
var errAppTaken = errors.New("the app is already recorded")

// StackApp loads the team's record of an app on a stack. Another team's
// app is ErrNotFound.
func (s *Store) StackApp(teamID int64, stackID, appID string) (stackApp, error) {
	var a stackApp
	var created string
	err := s.db.QueryRow(`SELECT team_id, stack_id, app_id, app_name, COALESCE(created_by, 0), created_at FROM stack_apps
		WHERE team_id = ? AND stack_id = ? AND app_id = ?`, teamID, stackID, appID).Scan(&a.TeamID, &a.StackID, &a.AppID, &a.AppName, &a.CreatedBy, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return stackApp{}, ErrNotFound
	}
	a.CreatedAt = parseTS(created)
	return a, err
}

// StackApps lists the team's app records on one stack.
func (s *Store) StackApps(teamID int64, stackID string) ([]stackApp, error) {
	rows, err := s.db.Query(`SELECT team_id, stack_id, app_id, app_name, COALESCE(created_by, 0), created_at FROM stack_apps
		WHERE team_id = ? AND stack_id = ? ORDER BY app_name`, teamID, stackID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []stackApp
	for rows.Next() {
		var a stackApp
		var created string
		if err := rows.Scan(&a.TeamID, &a.StackID, &a.AppID, &a.AppName, &a.CreatedBy, &created); err != nil {
			return nil, err
		}
		a.CreatedAt = parseTS(created)
		out = append(out, a)
	}
	return out, rows.Err()
}

// InsertStackApp records an app the team installed.
func (s *Store) InsertStackApp(a stackApp) error {
	_, err := s.db.Exec(`INSERT INTO stack_apps (team_id, stack_id, app_id, app_name, created_by, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		a.TeamID, a.StackID, a.AppID, a.AppName, a.CreatedBy, ts(a.CreatedAt))
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return errAppTaken
	}
	return err
}

// DeleteStackApp forgets the team's record of an app and its credential
// rows.
func (s *Store) DeleteStackApp(teamID int64, stackID, appID string) error {
	_, err := s.db.Exec(`DELETE FROM stack_apps WHERE team_id = ? AND stack_id = ? AND app_id = ?`, teamID, stackID, appID)
	return err
}

// AppCreds lists the credentials whose values the stack holds for an app,
// by need.
func (s *Store) AppCreds(teamID int64, stackID, appID string) ([]appCred, error) {
	rows, err := s.db.Query(`SELECT need, credential_id, COALESCE(created_by, 0), created_at FROM app_credentials
		WHERE team_id = ? AND stack_id = ? AND app_id = ? ORDER BY need`, teamID, stackID, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []appCred
	for rows.Next() {
		var c appCred
		var created string
		if err := rows.Scan(&c.Need, &c.CredentialID, &c.CreatedBy, &created); err != nil {
			return nil, err
		}
		c.CreatedAt = parseTS(created)
		out = append(out, c)
	}
	return out, rows.Err()
}

// SetAppCreds replaces every credential row of an app in one transaction.
func (s *Store) SetAppCreds(teamID int64, stackID, appID string, creds []appCred) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM app_credentials WHERE team_id = ? AND stack_id = ? AND app_id = ?`, teamID, stackID, appID); err != nil {
		return err
	}
	for _, c := range creds {
		if _, err := tx.Exec(`INSERT INTO app_credentials (team_id, stack_id, app_id, need, credential_id, created_by, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			teamID, stackID, appID, c.Need, c.CredentialID, c.CreatedBy, ts(c.CreatedAt)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// TeamInstallOfStack finds an install of the stack added by a member of
// the team, the oldest first: the console's way to reach a stack for a
// member who has no install of it (an owner revoking a credential).
func (s *Store) TeamInstallOfStack(teamID int64, stackID string) (Install, error) {
	return scanInstall(s.db.QueryRow(`SELECT i.id, i.account_id, i.name, i.url, i.install_id, i.sealed_key, i.created_at, i.pin_ip
		FROM installs i JOIN memberships m ON m.account_id = i.account_id
		WHERE m.team_id = ? AND i.install_id = ? ORDER BY i.created_at, i.id LIMIT 1`, teamID, stackID))
}
