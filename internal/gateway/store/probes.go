package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// ProbeRow is where one probed app stands (gateway/probe.go).
type ProbeRow struct {
	AppID string
	// State is model.HealthUp, HealthDown or HealthUnknown; Since is when
	// it began (zero while unknown).
	State string
	Since time.Time
	// Fails and Oks are the failed and good checks in a row (one of them
	// is 0), and StreakAt when that run began.
	Fails, Oks int
	StreakAt   time.Time
	// Last is the last check.
	Last model.ProbeCheck
	// Incident is the open incident's id, 0 for none; IncidentCause its
	// cause.
	Incident      int64
	IncidentCause string
}

const probeColumns = `p.app_id, p.state, p.since, p.fails, p.oks, p.streak_at, p.checked_at, p.status, p.ms, p.ok, p.cause, p.incident_id, COALESCE(i.cause, '')`

const probeFrom = ` FROM app_probes p LEFT JOIN incidents i ON i.id = p.incident_id AND p.incident_id != 0`

func scanProbe(row interface{ Scan(...any) error }) (ProbeRow, error) {
	var r ProbeRow
	var since, streak, checked sql.NullString
	var ok int
	if err := row.Scan(&r.AppID, &r.State, &since, &r.Fails, &r.Oks, &streak, &checked, &r.Last.Status, &r.Last.MS, &ok, &r.Last.Cause, &r.Incident, &r.IncidentCause); err != nil {
		return r, err
	}
	r.Since, r.StreakAt, r.Last.At, r.Last.OK = parseTime(since), parseTime(streak), parseTime(checked), ok == 1
	return r, nil
}

// ProbeRows reads every probed app's row, by app id.
func (s *Store) ProbeRows() (map[string]ProbeRow, error) {
	rows, err := s.db.Query(`SELECT ` + probeColumns + probeFrom)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ProbeRow{}
	for rows.Next() {
		r, err := scanProbe(rows)
		if err != nil {
			return nil, err
		}
		out[r.AppID] = r
	}
	return out, rows.Err()
}

// ProbeRowOf reads one app's row; ok is false when it was never probed.
func (s *Store) ProbeRowOf(appID string) (ProbeRow, bool, error) {
	r, err := scanProbe(s.db.QueryRow(`SELECT `+probeColumns+probeFrom+` WHERE p.app_id = ?`, appID))
	if errors.Is(err, sql.ErrNoRows) {
		return ProbeRow{}, false, nil
	}
	return r, err == nil, err
}

// RecordProbe keeps one check of app appID and moves its state, in one
// transaction: ProbeFailsDown failed checks in a row make it down and open
// an incident from the first of them; while down, each failed check
// updates the incident; ProbeOksUp good ones make it up and end the
// incident at the first of them. name and url are the app's, kept on an
// incident it opens. Before quietUntil (model.ProbeUnknownGrace after the
// app's last change) no incident opens: the checks are kept and the state
// stays as it is.
func (s *Store) RecordProbe(appID, name, url string, c model.ProbeCheck, quietUntil time.Time) (ProbeRow, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return ProbeRow{}, err
	}
	defer tx.Rollback()
	r, err := scanProbe(tx.QueryRow(`SELECT `+probeColumns+probeFrom+` WHERE p.app_id = ?`, appID))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		r = ProbeRow{AppID: appID, State: model.HealthUnknown}
	case err != nil:
		return ProbeRow{}, err
	}
	if c.OK {
		r.Fails, r.Oks = 0, r.Oks+1
	} else {
		r.Fails, r.Oks = r.Fails+1, 0
	}
	if r.Fails == 1 || r.Oks == 1 {
		r.StreakAt = c.At
	}
	r.Last = c
	switch {
	case !c.OK && r.State == model.HealthDown && r.Incident != 0:
		if _, err := tx.Exec(`UPDATE incidents SET cause = ?, detail = ?, last_status = ?, checks_failed = checks_failed + 1 WHERE id = ?`,
			c.Cause, model.ProbeDetail(c.Cause, c.Status), c.Status, r.Incident); err != nil {
			return ProbeRow{}, fmt.Errorf("update incident: %w", err)
		}
		r.IncidentCause = c.Cause
	case !c.OK && r.Fails >= model.ProbeFailsDown && !c.At.Before(quietUntil):
		res, err := tx.Exec(`INSERT INTO incidents (app_id, app_name, app_url, started_at, cause, detail, last_status, checks_failed) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			appID, name, url, fmtTime(r.StreakAt), c.Cause, model.ProbeDetail(c.Cause, c.Status), c.Status, r.Fails)
		if err != nil {
			return ProbeRow{}, fmt.Errorf("open incident: %w", err)
		}
		if r.Incident, err = res.LastInsertId(); err != nil {
			return ProbeRow{}, err
		}
		r.State, r.Since, r.IncidentCause = model.HealthDown, r.StreakAt, c.Cause
	case c.OK && r.Oks >= model.ProbeOksUp && r.State != model.HealthUp:
		if r.Incident != 0 {
			if _, err := tx.Exec(`UPDATE incidents SET ended_at = ? WHERE id = ?`, fmtTime(r.StreakAt), r.Incident); err != nil {
				return ProbeRow{}, fmt.Errorf("end incident: %w", err)
			}
		}
		r.State, r.Since, r.Incident, r.IncidentCause = model.HealthUp, r.StreakAt, 0, ""
	}
	since := ""
	if !r.Since.IsZero() {
		since = fmtTime(r.Since)
	}
	ok := 0
	if c.OK {
		ok = 1
	}
	if _, err := tx.Exec(`INSERT INTO app_probes (app_id, state, since, fails, oks, streak_at, checked_at, status, ms, ok, cause, incident_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (app_id) DO UPDATE SET state = excluded.state, since = excluded.since, fails = excluded.fails, oks = excluded.oks,
		streak_at = excluded.streak_at, checked_at = excluded.checked_at, status = excluded.status, ms = excluded.ms, ok = excluded.ok,
		cause = excluded.cause, incident_id = excluded.incident_id`,
		appID, r.State, since, r.Fails, r.Oks, fmtTime(r.StreakAt), fmtTime(c.At), c.Status, c.MS, ok, c.Cause, r.Incident); err != nil {
		return ProbeRow{}, fmt.Errorf("keep probe: %w", err)
	}
	return r, tx.Commit()
}

// ForgetProbes drops the rows of apps not in keep (no longer probed: they
// sleep, stopped, were removed or deleted) and ends their open incidents
// at at, so an app probed again starts from unknown.
func (s *Store) ForgetProbes(keep map[string]bool, at time.Time) error {
	rows, err := s.ProbeRows()
	if err != nil {
		return err
	}
	var drop []string
	for id := range rows {
		if !keep[id] {
			drop = append(drop, id)
		}
	}
	if len(drop) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range drop {
		if r := rows[id]; r.Incident != 0 {
			if _, err := tx.Exec(`UPDATE incidents SET ended_at = ? WHERE id = ? AND ended_at IS NULL`, fmtTime(at), r.Incident); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`DELETE FROM app_probes WHERE app_id = ?`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListIncidents reads incidents, newest first, at most limit: of one app
// when appID is not "", and only open ones with openOnly.
func (s *Store) ListIncidents(appID string, openOnly bool, limit int) ([]model.Incident, error) {
	var where []string
	var args []any
	if appID != "" {
		where, args = append(where, "app_id = ?"), append(args, appID)
	}
	if openOnly {
		where = append(where, "ended_at IS NULL")
	}
	q := `SELECT id, app_id, app_name, app_url, started_at, ended_at, cause, detail, last_status, checks_failed FROM incidents`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY id DESC LIMIT ?"
	rows, err := s.db.Query(q, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Incident{}
	for rows.Next() {
		var in model.Incident
		var started, ended sql.NullString
		if err := rows.Scan(&in.ID, &in.AppID, &in.App.Name, &in.App.URL, &started, &ended, &in.Cause, &in.Detail, &in.LastStatus, &in.ChecksFailed); err != nil {
			return nil, err
		}
		in.StartedAt = parseTime(started)
		if t := parseTime(ended); !t.IsZero() {
			in.EndedAt = &t
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// DeleteIncidentsEndedBefore removes incidents that ended before cut. Open
// ones stay, however old.
func (s *Store) DeleteIncidentsEndedBefore(cut time.Time) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM incidents WHERE ended_at IS NOT NULL AND ended_at < ?`, fmtTime(cut))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
