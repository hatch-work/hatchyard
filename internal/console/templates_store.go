package console

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// templateInstall is one row of template_installs.
type templateInstall struct {
	ID         string
	TeamID     int64
	StackID    string
	StackURL   string
	StackPin   string
	InstallRow string
	AccountID  int64
	Template   string
	Name       string
	AppID      string
	PlanJSON   string
	State      string
	Reason     string
	KeyName    string
	KeySealed  []byte
	KeyAt      time.Time
	StartedAt  time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time
	// MadeBy is "" for an install the console runs, madeByAI for one an
	// AI made over MCP, and madeByWorkspace for one the console started
	// for the workspace to run (from a repository or uploaded files). The
	// workspace's gateway runs both of those; the console only shows them.
	MadeBy string
}

// Who made a template install the workspace's gateway runs.
const (
	madeByAI        = "ai"
	madeByWorkspace = "workspace"
)

// workspaceRuns says the workspace's gateway runs an install made by
// madeBy, and the console only follows its state.
func workspaceRuns(madeBy string) bool { return madeBy == madeByAI || madeBy == madeByWorkspace }

// templateStep is one row of template_steps.
type templateStep struct {
	Idx       int
	Kind      string
	Title     string
	State     string
	Detail    string
	Ref       string
	StartedAt time.Time
	UpdatedAt time.Time
}

var errTemplateTaken = errors.New("a template install of that name exists in the workspace")

// errTemplateMoved is a compare-and-set that lost: the install's state is
// no longer the one the caller read.
var errTemplateMoved = errors.New("the install changed in the meantime")

const templateColumns = `id, team_id, stack_id, stack_url, stack_pin, install_row, account_id, template, name, app_id, plan_json, state, reason, key_name, key_sealed, key_at, started_at, created_at, updated_at, made_by`

func scanTemplateInstall(row interface{ Scan(...any) error }) (templateInstall, error) {
	var t templateInstall
	var keyAt, started, created, updated string
	err := row.Scan(&t.ID, &t.TeamID, &t.StackID, &t.StackURL, &t.StackPin, &t.InstallRow, &t.AccountID, &t.Template, &t.Name, &t.AppID, &t.PlanJSON, &t.State,
		&t.Reason, &t.KeyName, &t.KeySealed, &keyAt, &started, &created, &updated, &t.MadeBy)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	t.StartedAt, t.CreatedAt, t.UpdatedAt = parseTS(started), parseTS(created), parseTS(updated)
	if keyAt != "" {
		t.KeyAt = parseTS(keyAt)
	}
	return t, err
}

// InsertTemplateInstall records a new install with its steps.
func (s *Store) InsertTemplateInstall(t templateInstall, steps []templateStep) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if t.StartedAt.IsZero() {
		t.StartedAt = t.CreatedAt
	}
	_, err = tx.Exec(`INSERT INTO template_installs (`+templateColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.TeamID, t.StackID, t.StackURL, t.StackPin, t.InstallRow, t.AccountID, t.Template, t.Name, t.AppID, t.PlanJSON, t.State, t.Reason, t.KeyName, t.KeySealed,
		keyTS(t.KeyName, t.KeyAt), ts(t.StartedAt), ts(t.CreatedAt), ts(t.UpdatedAt), t.MadeBy)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return errTemplateTaken
		}
		return err
	}
	if err := insertSteps(tx, t.ID, steps, t.CreatedAt); err != nil {
		return err
	}
	return tx.Commit()
}

func insertSteps(tx *sql.Tx, id string, steps []templateStep, at time.Time) error {
	for i, st := range steps {
		if _, err := tx.Exec(`INSERT INTO template_steps (install_id, idx, kind, title, state, detail, ref, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			id, i, st.Kind, st.Title, st.State, st.Detail, st.Ref, ts(at)); err != nil {
			return err
		}
	}
	return nil
}

// ReplaceTemplateSteps moves the install from state from to state with a
// new list of steps (removal runs its own), as one compare-and-set: when
// the install is no longer in from, nothing changes and the answer is
// errTemplateMoved.
func (s *Store) ReplaceTemplateSteps(id, from, state string, steps []templateStep, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE template_installs SET state = ?, reason = '', started_at = ?, updated_at = ? WHERE id = ? AND state = ?`, state, ts(at), ts(at), id, from)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errTemplateMoved
	}
	if _, err := tx.Exec(`DELETE FROM template_steps WHERE install_id = ?`, id); err != nil {
		return err
	}
	if err := insertSteps(tx, id, steps, at); err != nil {
		return err
	}
	return tx.Commit()
}

// RetryTemplate moves a failed install to state (running or removing),
// setting each step in refs back to waiting with that ref, as one
// compare-and-set on the failed state. The run's deadlines start again.
func (s *Store) RetryTemplate(id, state string, refs map[int]string, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE template_installs SET state = ?, reason = '', started_at = ?, updated_at = ? WHERE id = ? AND state = 'failed'`, state, ts(at), ts(at), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errTemplateMoved
	}
	for idx, ref := range refs {
		if _, err := tx.Exec(`UPDATE template_steps SET state = 'waiting', detail = '', ref = ?, started_at = '', updated_at = ? WHERE install_id = ? AND idx = ?`, ref, ts(at), id, idx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// TemplateInstall is the team's install on the stack, by id.
func (s *Store) TemplateInstall(teamID int64, stackID, id string) (templateInstall, error) {
	return scanTemplateInstall(s.db.QueryRow(`SELECT `+templateColumns+` FROM template_installs WHERE id = ? AND team_id = ? AND stack_id = ?`, id, teamID, stackID))
}

// TemplateInstallByApp is the team's install recorded on the stack as app.
func (s *Store) TemplateInstallByApp(teamID int64, stackID, appID string) (templateInstall, error) {
	return scanTemplateInstall(s.db.QueryRow(`SELECT `+templateColumns+` FROM template_installs WHERE app_id = ? AND team_id = ? AND stack_id = ? ORDER BY created_at DESC LIMIT 1`, appID, teamID, stackID))
}

// TemplateInstalls lists the team's installs on the stack, newest first.
func (s *Store) TemplateInstalls(teamID int64, stackID string) ([]templateInstall, error) {
	return s.queryTemplates(`SELECT `+templateColumns+` FROM template_installs WHERE team_id = ? AND stack_id = ? ORDER BY created_at DESC`, teamID, stackID)
}

// ActiveTemplateInstalls are the installs the runner moves on, and every
// other install that still holds a key to revoke. An AI's installs are the
// gateway's to run.
func (s *Store) ActiveTemplateInstalls() ([]templateInstall, error) {
	return s.queryTemplates(`SELECT ` + templateColumns + ` FROM template_installs WHERE made_by = '' AND (state IN ('running', 'removing') OR key_name <> '') ORDER BY created_at`)
}

func (s *Store) queryTemplates(q string, args ...any) ([]templateInstall, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []templateInstall
	for rows.Next() {
		t, err := scanTemplateInstall(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// TemplateSteps are the install's steps in order.
func (s *Store) TemplateSteps(id string) ([]templateStep, error) {
	rows, err := s.db.Query(`SELECT idx, kind, title, state, detail, ref, started_at, updated_at FROM template_steps WHERE install_id = ? ORDER BY idx`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []templateStep
	for rows.Next() {
		var st templateStep
		var started, at string
		if err := rows.Scan(&st.Idx, &st.Kind, &st.Title, &st.State, &st.Detail, &st.Ref, &started, &at); err != nil {
			return nil, err
		}
		st.StartedAt, st.UpdatedAt = parseTS(started), parseTS(at)
		out = append(out, st)
	}
	return out, rows.Err()
}

// SetTemplateStep records one step's state, only while the install is
// still in state installState (errTemplateMoved otherwise). A step's
// started_at is set the first time it is written.
func (s *Store) SetTemplateStep(id, installState string, idx int, state, detail, ref string, at time.Time) error {
	res, err := s.db.Exec(`UPDATE template_steps SET state = ?, detail = ?, ref = ?, updated_at = ?,
		started_at = CASE WHEN started_at = '' THEN ? ELSE started_at END
		WHERE install_id = ? AND idx = ? AND EXISTS (SELECT 1 FROM template_installs WHERE id = ? AND state = ?)`,
		state, detail, ref, ts(at), ts(at), id, idx, id, installState)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errTemplateMoved
	}
	return nil
}

// SetTemplateState moves the install from state from to state with its
// plain reason; errTemplateMoved when it is not in from any more.
func (s *Store) SetTemplateState(id, from, state, reason string, at time.Time) error {
	res, err := s.db.Exec(`UPDATE template_installs SET state = ?, reason = ?, updated_at = ? WHERE id = ? AND state = ?`, state, reason, ts(at), id, from)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errTemplateMoved
	}
	return nil
}

// SetTemplateAccount makes account the person template run id acts for.
func (s *Store) SetTemplateAccount(id string, account int64) error {
	_, err := s.db.Exec(`UPDATE template_installs SET account_id = ? WHERE id = ?`, account, id)
	return err
}

// SetTemplateKey keeps (or, with nil, drops) the install's sealed key,
// made at at.
func (s *Store) SetTemplateKey(id, name string, sealed []byte, at time.Time) error {
	_, err := s.db.Exec(`UPDATE template_installs SET key_name = ?, key_sealed = ?, key_at = ? WHERE id = ?`, name, sealed, keyTS(name, at), id)
	return err
}

// keyTS is when a key was made, or "" with no key.
func keyTS(name string, at time.Time) string {
	if name == "" || at.IsZero() {
		return ""
	}
	return ts(at)
}

// DeleteTemplateInstall forgets a removed install.
func (s *Store) DeleteTemplateInstall(id string) error {
	_, err := s.db.Exec(`DELETE FROM template_installs WHERE id = ?`, id)
	return err
}

// SetAITemplateState records the state the gateway reports for an install
// it runs (workspaceRuns); it never touches an install the console runs.
func (s *Store) SetAITemplateState(id, state string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE template_installs SET state = ?, updated_at = ? WHERE id = ? AND made_by IN (?, ?) AND state <> ?`, state, ts(at), id, madeByAI, madeByWorkspace, state)
	return err
}

// ClearTemplateInstall forgets an install the gateway no longer has, only
// while it is still in state (errTemplateMoved otherwise): a remove or
// retry started meanwhile wins.
func (s *Store) ClearTemplateInstall(id, state string) error {
	res, err := s.db.Exec(`DELETE FROM template_installs WHERE id = ? AND state = ?`, id, state)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errTemplateMoved
	}
	return nil
}
