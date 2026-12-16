package console

// The canary's records: which servers it runs on (canary_installs, a row
// the owner adds by hand; the console has no page for it), and one row per
// run (canary_runs), with the app it made. The cleanup of a run that ended
// early removes only an app recorded here, so an app a customer named
// "canary-…" is never touched.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

const canaryMigration = `
CREATE TABLE IF NOT EXISTS canary_installs (
	install_row TEXT PRIMARY KEY REFERENCES installs(id) ON DELETE CASCADE,
	added_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);
CREATE TABLE IF NOT EXISTS canary_runs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	install_row TEXT NOT NULL,
	app_id TEXT NOT NULL DEFAULT '',
	app_name TEXT NOT NULL DEFAULT '',
	app_gone INTEGER NOT NULL DEFAULT 0,
	started_at TEXT NOT NULL,
	ended_at TEXT NOT NULL DEFAULT '',
	failed_step TEXT NOT NULL DEFAULT '',
	detail TEXT NOT NULL DEFAULT '',
	steps TEXT NOT NULL DEFAULT '[]'
);
CREATE INDEX IF NOT EXISTS canary_runs_install ON canary_runs (install_row, started_at);
`

// canaryStep is one step of a run as it is kept: its name, how it went
// (canaryPassed, canaryFailed or canarySkipped), how long it took and a
// plain note.
type canaryStep struct {
	Name    string `json:"name"`
	Outcome string `json:"outcome"`
	MS      int64  `json:"ms"`
	Note    string `json:"note,omitempty"`
}

// canaryApp is an app a run made and has not seen removed.
type canaryApp struct {
	RunID int64
	AppID string
}

// canaryInstalls is every install the canary runs on, with its last run's
// start (zero for none).
func (s *Store) canaryInstalls() ([]Install, []time.Time, error) {
	rows, err := s.db.Query(`SELECT `+installColumnsOf("i")+`,
		COALESCE((SELECT MAX(r.started_at) FROM canary_runs r WHERE r.install_row = i.id AND r.detail != ?), '')
		FROM canary_installs c JOIN installs i ON i.id = c.install_row ORDER BY i.id`, canaryStoppedWithConsole)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ins []Install
	var last []time.Time
	for rows.Next() {
		var lastAt string
		in, err := scanInstall(scanPlus{rows, &lastAt})
		if err != nil {
			return nil, nil, err
		}
		ins = append(ins, in)
		last = append(last, parseTS(lastAt))
	}
	return ins, last, rows.Err()
}

// scanPlus scans a row's leading columns into the caller's destinations
// and its last column into extra.
type scanPlus struct {
	rows  rowScanner
	extra *string
}

func (p scanPlus) Scan(dest ...any) error { return p.rows.Scan(append(dest, p.extra)...) }

// startCanaryRun records a run that starts now.
func (s *Store) startCanaryRun(installRow string, at time.Time) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO canary_runs (install_row, started_at) VALUES (?, ?)`, installRow, ts(at))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// setCanaryApp records the app a run made, before it is installed.
func (s *Store) setCanaryApp(runID int64, appID, name string) error {
	_, err := s.db.Exec(`UPDATE canary_runs SET app_id = ?, app_name = ? WHERE id = ?`, appID, name, runID)
	return err
}

// canaryAppGone records that a run's app is removed.
func (s *Store) canaryAppGone(runID int64) error {
	_, err := s.db.Exec(`UPDATE canary_runs SET app_gone = 1 WHERE id = ?`, runID)
	return err
}

// finishCanaryRun records how a run ended.
func (s *Store) finishCanaryRun(runID int64, at time.Time, failedStep, detail string, steps []canaryStep) error {
	b, err := json.Marshal(steps)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE canary_runs SET ended_at = ?, failed_step = ?, detail = ?, steps = ? WHERE id = ?`,
		ts(at), failedStep, detail, string(b), runID)
	return err
}

// canaryLeftovers is every app the canary made on an install and has not
// seen removed.
func (s *Store) canaryLeftovers(installRow string) ([]canaryApp, error) {
	rows, err := s.db.Query(`SELECT id, app_id FROM canary_runs WHERE install_row = ? AND app_id != '' AND app_gone = 0 ORDER BY id`, installRow)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []canaryApp
	for rows.Next() {
		var a canaryApp
		if err := rows.Scan(&a.RunID, &a.AppID); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// lastCanaryRun is an install's newest run, for tests and a later page.
func (s *Store) lastCanaryRun(installRow string) (failedStep, detail string, steps []canaryStep, err error) {
	var raw string
	err = s.db.QueryRow(`SELECT failed_step, detail, steps FROM canary_runs WHERE install_row = ? ORDER BY id DESC LIMIT 1`, installRow).
		Scan(&failedStep, &detail, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil, ErrNotFound
	}
	if err == nil {
		err = json.Unmarshal([]byte(raw), &steps)
	}
	return failedStep, detail, steps, err
}
