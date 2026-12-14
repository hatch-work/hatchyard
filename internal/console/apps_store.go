package console

import (
	"context"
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
	URL       string // the gateway address the app was made through
	KeySHA256 string // hex SHA-256 of the operator key it was made with
	AppName   string
	Recipe    string // the recipe it was made from; empty only for an app made by the single-app template path;
	// multi-app templates record it through recordApp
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

// heldForgetMigration: held_forgets is the change a forget of an app's
// record waits for (the workspace held it for approval): the console
// keeps the record until that change is live. kind is who settles it: a
// template removal's step, or the access sweep for the app page's forget.
const heldForgetMigration = `
CREATE TABLE held_forgets (
  team_id   INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  stack_id  TEXT NOT NULL,
  app_id    TEXT NOT NULL,
  change    INTEGER NOT NULL,
  kind      TEXT NOT NULL CHECK (kind IN ('template', 'page')),
  PRIMARY KEY (team_id, stack_id, app_id)
);
`

// The kinds of held forget (held_forgets.kind).
const (
	forgetByTemplate = "template" // a template removal's step settles it
	forgetByPage     = "page"     // the access sweep settles it
)

// heldForgetRow is a forget of an app's record that waits for its change.
type heldForgetRow struct {
	Seq            int64
	TeamID         int64
	StackID, AppID string
	Change         int64
	Kind           string
}

// forgetSettledHere is the SQL test of a held_forgets row the console
// settles itself, by the access sweep or the app's page: every 'page'
// row, and a 'template' row whose removal run is no longer stepped (no
// console-run install on its stack is running or removing). A run still
// stepped keeps its rows: its step settles them, and nothing races it.
// It matches runs by team and stack id only, wider on purpose than the
// runner's stack id and address: any such run holds the rows, so a row
// may wait longer but is never taken from a live step.
const forgetSettledHere = `(held_forgets.kind = 'page' OR (held_forgets.kind = 'template' AND NOT EXISTS (
	SELECT 1 FROM template_installs t WHERE t.team_id = held_forgets.team_id AND t.stack_id = held_forgets.stack_id
	AND t.made_by = '' AND t.state IN ('running', 'removing'))))`

// heldForget is the change the forget of app appID waits for, 0 for none.
func (s *Store) heldForget(teamID int64, stackID, appID string) (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT change FROM held_forgets WHERE team_id = ? AND stack_id = ? AND app_id = ?`, teamID, stackID, appID).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

// settledForgetOf is app appID's held forget when the console settles it
// itself (forgetSettledHere); ok is false for none.
func (s *Store) settledForgetOf(teamID int64, stackID, appID string) (h heldForgetRow, ok bool, err error) {
	err = s.db.QueryRow(`SELECT rowid, team_id, stack_id, app_id, change, kind FROM held_forgets
		WHERE team_id = ? AND stack_id = ? AND app_id = ? AND `+forgetSettledHere, teamID, stackID, appID).
		Scan(&h.Seq, &h.TeamID, &h.StackID, &h.AppID, &h.Change, &h.Kind)
	if errors.Is(err, sql.ErrNoRows) {
		return h, false, nil
	}
	return h, err == nil, err
}

// setHeldForget records (n > 0) or drops (n == 0) the change the forget
// of app appID waits for, settled as kind says.
func (s *Store) setHeldForget(teamID int64, stackID, appID string, n int64, kind string) error {
	if n == 0 {
		_, err := s.db.Exec(`DELETE FROM held_forgets WHERE team_id = ? AND stack_id = ? AND app_id = ?`, teamID, stackID, appID)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO held_forgets (team_id, stack_id, app_id, change, kind) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (team_id, stack_id, app_id) DO UPDATE SET change = excluded.change, kind = excluded.kind`, teamID, stackID, appID, n, kind)
	return err
}

// settledForgetsAfter is up to limit of the held forgets the console
// settles itself (forgetSettledHere) past seq after, in order.
func (s *Store) settledForgetsAfter(after int64, limit int) ([]heldForgetRow, error) {
	rows, err := s.db.Query(`SELECT rowid, team_id, stack_id, app_id, change, kind FROM held_forgets
		WHERE rowid > ? AND `+forgetSettledHere+` ORDER BY rowid LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []heldForgetRow
	for rows.Next() {
		var h heldForgetRow
		if err := rows.Scan(&h.Seq, &h.TeamID, &h.StackID, &h.AppID, &h.Change, &h.Kind); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// settleHeldForget drops h's row when it still waits for h's change and
// the console still settles it (a template run started again takes its
// row back), at most once: done says this call dropped it.
func (s *Store) settleHeldForget(ctx context.Context, h heldForgetRow) (done bool, err error) {
	err = s.writeLocked(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `DELETE FROM held_forgets
			WHERE team_id = ? AND stack_id = ? AND app_id = ? AND change = ? AND kind = ? AND `+forgetSettledHere,
			h.TeamID, h.StackID, h.AppID, h.Change, h.Kind)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		done = n == 1
		return err
	})
	return done, err
}

// StackApp loads the team's record of an app on a stack. Another team's
// app is ErrNotFound.
func (s *Store) StackApp(teamID int64, stackID, appID string) (stackApp, error) {
	var a stackApp
	var created string
	err := s.db.QueryRow(`SELECT team_id, stack_id, app_id, gateway_url, key_sha256, app_name, COALESCE(created_by, 0), created_at FROM stack_apps
		WHERE team_id = ? AND stack_id = ? AND app_id = ?`, teamID, stackID, appID).Scan(&a.TeamID, &a.StackID, &a.AppID, &a.URL, &a.KeySHA256, &a.AppName, &a.CreatedBy, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return stackApp{}, ErrNotFound
	}
	a.CreatedAt = parseTS(created)
	return a, err
}

// StackApps lists the team's app records on one stack.
func (s *Store) StackApps(teamID int64, stackID string) ([]stackApp, error) {
	rows, err := s.db.Query(`SELECT team_id, stack_id, app_id, gateway_url, key_sha256, app_name, COALESCE(created_by, 0), created_at FROM stack_apps
		WHERE team_id = ? AND stack_id = ? ORDER BY app_name`, teamID, stackID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []stackApp
	for rows.Next() {
		var a stackApp
		var created string
		if err := rows.Scan(&a.TeamID, &a.StackID, &a.AppID, &a.URL, &a.KeySHA256, &a.AppName, &a.CreatedBy, &created); err != nil {
			return nil, err
		}
		a.CreatedAt = parseTS(created)
		out = append(out, a)
	}
	return out, rows.Err()
}

// InsertStackApp records an app the team installed.
func (s *Store) InsertStackApp(a stackApp) error {
	_, err := s.db.Exec(`INSERT INTO stack_apps (team_id, stack_id, app_id, gateway_url, key_sha256, app_name, recipe, created_by, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.TeamID, a.StackID, a.AppID, a.URL, a.KeySHA256, a.AppName, a.Recipe, a.CreatedBy, ts(a.CreatedAt))
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return errAppTaken
	}
	return err
}

// SetRevealToken keeps the app's sealed reveal token; nil drops it.
func (s *Store) SetRevealToken(teamID int64, stackID, appID string, sealed []byte) error {
	_, err := s.db.Exec(`UPDATE stack_apps SET reveal_sealed = ? WHERE team_id = ? AND stack_id = ? AND app_id = ?`, sealed, teamID, stackID, appID)
	return err
}

// SetSetupToken keeps the app's sealed setup token.
func (s *Store) SetSetupToken(teamID int64, stackID, appID string, sealed []byte) error {
	_, err := s.db.Exec(`UPDATE stack_apps SET setup_sealed = ? WHERE team_id = ? AND stack_id = ? AND app_id = ?`, sealed, teamID, stackID, appID)
	return err
}

// SetupToken is the app's sealed setup token, or nil.
func (s *Store) SetupToken(teamID int64, stackID, appID string) ([]byte, error) {
	var b []byte
	err := s.db.QueryRow(`SELECT setup_sealed FROM stack_apps WHERE team_id = ? AND stack_id = ? AND app_id = ?`, teamID, stackID, appID).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return b, err
}

// RevealToken is the app's sealed reveal token, or nil.
func (s *Store) RevealToken(teamID int64, stackID, appID string) ([]byte, error) {
	var b []byte
	err := s.db.QueryRow(`SELECT reveal_sealed FROM stack_apps WHERE team_id = ? AND stack_id = ? AND app_id = ?`, teamID, stackID, appID).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return b, err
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

// TeamInstallsAt lists the team's installs with this stack id and gateway
// address, the oldest first. The caller still checks each one's key
// (Server.sameConnection): the id and the address alone prove nothing.
func (s *Store) TeamInstallsAt(teamID int64, stackID, url string) ([]Install, error) {
	rows, err := s.db.Query(`SELECT `+installColumns+` FROM installs
		WHERE team_id = ? AND install_id = ? AND url = ? ORDER BY created_at, id`, teamID, stackID, url)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Install
	for rows.Next() {
		in, err := scanInstall(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}
