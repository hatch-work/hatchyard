package store

import (
	"database/sql"
	"errors"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// SaveTemplateRun writes the run of the template install appID
// (gateway/templates_run.go), as the gateway's JSON.
func (s *Store) SaveTemplateRun(appID, runJSON string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO template_runs (app_id, run_json, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(app_id) DO UPDATE SET run_json = excluded.run_json, updated_at = excluded.updated_at`, appID, runJSON, fmtTime(at))
	return err
}

// TemplateRun reads the run of the template install appID, or
// ErrNotFound.
func (s *Store) TemplateRun(appID string) (string, error) {
	var j string
	err := s.db.QueryRow(`SELECT run_json FROM template_runs WHERE app_id = ?`, appID).Scan(&j)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return j, err
}

// TemplateRuns reads every run, by app id.
func (s *Store) TemplateRuns() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT app_id, run_json FROM template_runs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, j string
		if err := rows.Scan(&id, &j); err != nil {
			return nil, err
		}
		out[id] = j
	}
	return out, rows.Err()
}

// DeleteTemplateRun forgets the run of appID; none is no error.
func (s *Store) DeleteTemplateRun(appID string) error {
	_, err := s.db.Exec(`DELETE FROM template_runs WHERE app_id = ?`, appID)
	return err
}

// InstallRequest reads one install request, or ErrNotFound.
func (s *Store) InstallRequest(id string) (model.InstallRequest, error) {
	r, err := scanInstall(s.db.QueryRow(`SELECT `+installColumns+` FROM install_requests WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}
