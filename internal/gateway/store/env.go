package store

// The environment of built components (gateway/env.go): the saved
// versions, each component's state, and the team's settings the console
// sends.

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// EnvVersion is one saved version of a component's environment. Sealed is
// the whole set, sealed by the gateway; NamesJSON never holds a secret's
// value.
type EnvVersion struct {
	App       string
	Component string
	Version   int
	CreatedAt time.Time
	CreatedBy string
	Note      string
	Sealed    []byte
	NamesJSON string
	MAC       string
}

// EnvState is where a component's environment stands: the version saved
// last, the one the agent wrote to its Secret (and that version's mac),
// the one the last restart used, whether the deploy file reads it
// (ReadOK, once ReadChecked), when the gateway last committed the line
// that loads it, and the failed writes in a row with the last reason.
// ReleasedVersion is the version a change put live: the one the agent
// writes; a newer saved version waits for its change.
type EnvState struct {
	App              string
	Component        string
	SavedVersion     int
	ReleasedVersion  int
	WrittenVersion   int
	WrittenMAC       string
	WrittenAt        time.Time
	RestartedVersion int
	ReadOK           bool
	ReadChecked      bool
	WiredAt          time.Time
	Failures         int
	Problem          string
}

// StaleError is a save made from a version that is no longer the last:
// Have is the last.
type StaleError struct{ Have int }

func (e *StaleError) Error() string {
	return fmt.Sprintf("the environment changed since version %d was read", e.Have)
}

// AppendEnvVersion adds v as the version after base, when base is still
// the last saved version (else *StaleError), and keeps at most keep
// versions of the component: older ones go, except the one written to
// its Secret and the one the last restart used. v.Version is set.
func (s *Store) AppendEnvVersion(v *EnvVersion, base, keep int) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var saved, released, written, restarted int
	err = tx.QueryRow(`SELECT saved_version, released_version, written_version, restarted_version FROM app_env_state WHERE app_id = ? AND component = ?`, v.App, v.Component).
		Scan(&saved, &released, &written, &restarted)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if saved != base {
		return &StaleError{Have: saved}
	}
	v.Version = saved + 1
	if _, err := tx.Exec(`INSERT INTO app_env_versions (app_id, component, version, created_at, created_by, note, vars_sealed, names_json, mac)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, v.App, v.Component, v.Version, v.CreatedAt.UTC().Format(timeLayout), v.CreatedBy, v.Note, v.Sealed, v.NamesJSON, v.MAC); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO app_env_state (app_id, component, saved_version) VALUES (?, ?, ?)
		ON CONFLICT (app_id, component) DO UPDATE SET saved_version = excluded.saved_version`, v.App, v.Component, v.Version); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM app_env_versions WHERE app_id = ? AND component = ? AND version <= ? AND version NOT IN (?, ?, ?)`,
		v.App, v.Component, v.Version-keep, released, written, restarted); err != nil {
		return err
	}
	return tx.Commit()
}

const envVersionColumns = `app_id, component, version, created_at, created_by, note, vars_sealed, names_json, mac`

func scanEnvVersion(row interface{ Scan(...any) error }) (EnvVersion, error) {
	var v EnvVersion
	var created string
	if err := row.Scan(&v.App, &v.Component, &v.Version, &created, &v.CreatedBy, &v.Note, &v.Sealed, &v.NamesJSON, &v.MAC); err != nil {
		return v, err
	}
	v.CreatedAt, _ = time.Parse(timeLayout, created)
	return v, nil
}

// GetEnvVersion reads one version; ErrNotFound when it is not kept.
func (s *Store) GetEnvVersion(app, component string, version int) (EnvVersion, error) {
	v, err := scanEnvVersion(s.db.QueryRow(`SELECT `+envVersionColumns+` FROM app_env_versions WHERE app_id = ? AND component = ? AND version = ?`, app, component, version))
	if errors.Is(err, sql.ErrNoRows) {
		return v, ErrNotFound
	}
	return v, err
}

// ListEnvVersions is every kept version of a component, newest first.
func (s *Store) ListEnvVersions(app, component string) ([]EnvVersion, error) {
	rows, err := s.db.Query(`SELECT `+envVersionColumns+` FROM app_env_versions WHERE app_id = ? AND component = ? ORDER BY version DESC`, app, component)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EnvVersion
	for rows.Next() {
		v, err := scanEnvVersion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

const envStateColumns = `app_id, component, saved_version, released_version, written_version, written_mac, written_at, restarted_version, read_ok, read_checked, wired_at, failures, problem`

func scanEnvState(row interface{ Scan(...any) error }) (EnvState, error) {
	var st EnvState
	var writtenAt, wiredAt string
	if err := row.Scan(&st.App, &st.Component, &st.SavedVersion, &st.ReleasedVersion, &st.WrittenVersion, &st.WrittenMAC, &writtenAt, &st.RestartedVersion,
		&st.ReadOK, &st.ReadChecked, &wiredAt, &st.Failures, &st.Problem); err != nil {
		return st, err
	}
	st.WrittenAt, _ = time.Parse(timeLayout, writtenAt)
	st.WiredAt, _ = time.Parse(timeLayout, wiredAt)
	return st, nil
}

// GetEnvState is a component's state; a component never saved has the
// zero state (no error).
func (s *Store) GetEnvState(app, component string) (EnvState, error) {
	st, err := scanEnvState(s.db.QueryRow(`SELECT `+envStateColumns+` FROM app_env_state WHERE app_id = ? AND component = ?`, app, component))
	if errors.Is(err, sql.ErrNoRows) {
		return EnvState{App: app, Component: component}, nil
	}
	return st, err
}

// ListEnvStates is every component with a saved version, by app and
// component.
func (s *Store) ListEnvStates() ([]EnvState, error) {
	rows, err := s.db.Query(`SELECT ` + envStateColumns + ` FROM app_env_state WHERE saved_version > 0 ORDER BY app_id, component`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EnvState
	for rows.Next() {
		st, err := scanEnvState(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// SetEnvWritten records that the agent wrote version (with its mac) to the
// component's Secret at at, and whether the deploy file reads it (nil: not
// known, so what was known stands). The failures are cleared.
func (s *Store) SetEnvWritten(app, component string, version int, mac string, at time.Time, readOK *bool) error {
	if readOK == nil {
		return s.updateEnvState(`UPDATE app_env_state SET written_version = ?, written_mac = ?, written_at = ?, failures = 0, problem = ''
			WHERE app_id = ? AND component = ?`, version, mac, at.UTC().Format(timeLayout), app, component)
	}
	return s.updateEnvState(`UPDATE app_env_state SET written_version = ?, written_mac = ?, written_at = ?, read_ok = ?, read_checked = 1, failures = 0, problem = ''
		WHERE app_id = ? AND component = ?`, version, mac, at.UTC().Format(timeLayout), *readOK, app, component)
}

// SetEnvReleased puts version of a component live: the agent writes it to
// the Secret next. An older version than the one released changes
// nothing (ok false), nor does one that was never saved.
func (s *Store) SetEnvReleased(app, component string, version int) (ok bool, err error) {
	res, err := s.db.Exec(`UPDATE app_env_state SET released_version = ? WHERE app_id = ? AND component = ? AND released_version < ? AND saved_version >= ?`,
		version, app, component, version, version)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// SetEnvRead records whether the deploy file reads the component's Secret,
// after a check that found the Secret as written. The failures are
// cleared.
func (s *Store) SetEnvRead(app, component string, readOK bool) error {
	return s.updateEnvState(`UPDATE app_env_state SET read_ok = ?, read_checked = 1, failures = 0, problem = '' WHERE app_id = ? AND component = ?`, readOK, app, component)
}

// SetEnvFailed records a failed write with its reason and returns the
// failures in a row.
func (s *Store) SetEnvFailed(app, component, problem string) (int, error) {
	if err := s.updateEnvState(`UPDATE app_env_state SET failures = failures + 1, problem = ? WHERE app_id = ? AND component = ?`, problem, app, component); err != nil {
		return 0, err
	}
	st, err := s.GetEnvState(app, component)
	return st.Failures, err
}

// SetEnvWired records when the line that loads the component's Secret was
// committed to its deploy file.
func (s *Store) SetEnvWired(app, component string, at time.Time) error {
	return s.updateEnvState(`UPDATE app_env_state SET wired_at = ? WHERE app_id = ? AND component = ?`, at.UTC().Format(timeLayout), app, component)
}

// EnvWritten is, for each component of app, the version written to its
// Secret now.
func (s *Store) EnvWritten(app string) (map[string]int, error) {
	rows, err := s.db.Query(`SELECT component, written_version FROM app_env_state WHERE app_id = ?`, app)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var c string
		var v int
		if err := rows.Scan(&c, &v); err != nil {
			return nil, err
		}
		out[c] = v
	}
	return out, rows.Err()
}

// SetEnvRestarted records that a restart (or a start) of app used, for
// each component in written, that version: the one EnvWritten read just
// before the restart, not one the agent wrote after it.
func (s *Store) SetEnvRestarted(app string, written map[string]int) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for c, v := range written {
		if _, err := tx.Exec(`UPDATE app_env_state SET restarted_version = ? WHERE app_id = ? AND component = ?`, v, app, c); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) updateEnvState(query string, args ...any) error {
	res, err := s.db.Exec(query, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

// TeamSettings is the team's settings as the console last sent them: ok
// is false when it never has.
func (s *Store) TeamSettings() (version int, contentHash, settingsJSON string, ok bool, err error) {
	err = s.db.QueryRow(`SELECT version, content_hash, settings_json FROM team_settings WHERE one = 1`).Scan(&version, &contentHash, &settingsJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", "", false, nil
	}
	return version, contentHash, settingsJSON, err == nil, err
}

// PutTeamSettings replaces the team's settings.
func (s *Store) PutTeamSettings(version int, contentHash, settingsJSON string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO team_settings (one, version, content_hash, settings_json, updated_at) VALUES (1, ?, ?, ?, ?)
		ON CONFLICT (one) DO UPDATE SET version = excluded.version, content_hash = excluded.content_hash, settings_json = excluded.settings_json, updated_at = excluded.updated_at`,
		version, contentHash, settingsJSON, at.UTC().Format(timeLayout))
	return err
}
