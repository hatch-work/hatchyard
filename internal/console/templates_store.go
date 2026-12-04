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
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// templateStep is one row of template_steps.
type templateStep struct {
	Idx       int
	Kind      string
	Title     string
	State     string
	Detail    string
	Ref       string
	UpdatedAt time.Time
}

var errTemplateTaken = errors.New("a template install of that name exists on the stack")

const templateColumns = `id, team_id, stack_id, install_row, account_id, template, name, app_id, plan_json, state, reason, key_name, key_sealed, created_at, updated_at`

func scanTemplateInstall(row interface{ Scan(...any) error }) (templateInstall, error) {
	var t templateInstall
	var created, updated string
	err := row.Scan(&t.ID, &t.TeamID, &t.StackID, &t.InstallRow, &t.AccountID, &t.Template, &t.Name, &t.AppID, &t.PlanJSON, &t.State,
		&t.Reason, &t.KeyName, &t.KeySealed, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	t.CreatedAt, t.UpdatedAt = parseTS(created), parseTS(updated)
	return t, err
}

// InsertTemplateInstall records a new install with its steps.
func (s *Store) InsertTemplateInstall(t templateInstall, steps []templateStep) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO template_installs (`+templateColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.TeamID, t.StackID, t.InstallRow, t.AccountID, t.Template, t.Name, t.AppID, t.PlanJSON, t.State, t.Reason, t.KeyName, t.KeySealed,
		ts(t.CreatedAt), ts(t.UpdatedAt))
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

// ReplaceTemplateSteps sets the install's state and a new list of steps
// (removal runs its own).
func (s *Store) ReplaceTemplateSteps(id, state string, steps []templateStep, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM template_steps WHERE install_id = ?`, id); err != nil {
		return err
	}
	if err := insertSteps(tx, id, steps, at); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE template_installs SET state = ?, reason = '', updated_at = ? WHERE id = ?`, state, ts(at), id); err != nil {
		return err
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

// ActiveTemplateInstalls are the installs the runner moves on.
func (s *Store) ActiveTemplateInstalls() ([]templateInstall, error) {
	return s.queryTemplates(`SELECT ` + templateColumns + ` FROM template_installs WHERE state IN ('running', 'removing') ORDER BY created_at`)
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
	rows, err := s.db.Query(`SELECT idx, kind, title, state, detail, ref, updated_at FROM template_steps WHERE install_id = ? ORDER BY idx`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []templateStep
	for rows.Next() {
		var st templateStep
		var at string
		if err := rows.Scan(&st.Idx, &st.Kind, &st.Title, &st.State, &st.Detail, &st.Ref, &at); err != nil {
			return nil, err
		}
		st.UpdatedAt = parseTS(at)
		out = append(out, st)
	}
	return out, rows.Err()
}

// SetTemplateStep records one step's state.
func (s *Store) SetTemplateStep(id string, idx int, state, detail, ref string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE template_steps SET state = ?, detail = ?, ref = ?, updated_at = ? WHERE install_id = ? AND idx = ?`,
		state, detail, ref, ts(at), id, idx)
	return err
}

// SetTemplateState records the install's state and its plain reason.
func (s *Store) SetTemplateState(id, state, reason string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE template_installs SET state = ?, reason = ?, updated_at = ? WHERE id = ?`, state, reason, ts(at), id)
	return err
}

// SetTemplateKey keeps (or, with nil, drops) the install's sealed key.
func (s *Store) SetTemplateKey(id, name string, sealed []byte) error {
	_, err := s.db.Exec(`UPDATE template_installs SET key_name = ?, key_sealed = ? WHERE id = ?`, name, sealed, id)
	return err
}

// DeleteTemplateInstall forgets a removed install.
func (s *Store) DeleteTemplateInstall(id string) error {
	_, err := s.db.Exec(`DELETE FROM template_installs WHERE id = ?`, id)
	return err
}
