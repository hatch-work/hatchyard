package console

import (
	"database/sql"
	"errors"
	"time"
)

// The test runs' tables (migration 51): one row per run in testruns, one per
// recipe tried in testrun_apps, and the DNS records a run's server got in
// testrun_records. A run never has an install row or an order row, so no
// customer page, sweep or bill ever sees its server.

// Test run states. A run is queued (Run now was pressed), then creating
// (its server is being made), waiting (the server sets itself up and
// registers), testing (the catalog is installed one app at a time),
// cleaning (its server, records and data disk are being deleted) and done.
const (
	runQueued   = "queued"
	runCreating = "creating"
	runWaiting  = "waiting"
	runTesting  = "testing"
	runCleaning = "cleaning"
	runDone     = "done"
)

// Test run outcomes, set when a run leaves testing (or never gets there).
const (
	runPassed      = "passed"
	runFailed      = "failed"
	runServerFail  = "server_failed"
	runTimedOut    = "timed_out"
	runInterrupted = "interrupted"
)

// Test run triggers.
const (
	triggerNightly = "nightly"
	triggerRelease = "release"
	triggerManual  = "manual"
)

// Per-app outcomes.
const (
	appPassed        = "passed"
	appInstallFailed = "install_failed"
	appNotRunning    = "not_running"
	appURLFailed     = "url_failed"
	appTimedOut      = "timed_out"
	appSkipped       = "skipped"
)

// TestRun is one test run as stored. It holds no plain secret: the
// registration token is kept by its hash, and the operator and recovery
// keys sealed.
type TestRun struct {
	ID          string
	Trigger     string
	RequestedBy int64
	State       string
	Outcome     string
	Reason      string
	Release     string
	CatalogHash string
	Size        string
	Region      string
	Slug        string
	TokenHash   string
	DropletID   int64
	VolumeID    string
	GatewayURL  string
	GatewayID   string
	PinIP       string
	Step        string
	Owner       string
	SealedKey   []byte

	QueuedAt        time.Time
	StartedAt       time.Time
	ServerCreatedAt time.Time
	FirstBootAt     time.Time
	RegisteredAt    time.Time
	HealthyAt       time.Time
	CheckinAt       time.Time
	EndedAt         time.Time
	CleanedAt       time.Time
	// PortsClosed is nil until checked.
	PortsClosed *bool

	Passed, Failed, Skipped int
}

// active reports whether the run is not done yet.
func (r *TestRun) active() bool { return r.State != runDone }

// TestRunApp is one recipe's result in a run.
type TestRunApp struct {
	RunID   string
	Recipe  string
	Version string
	Outcome string
	Note    string
	// RunningMS is how long the app took to reach Running; 0 when it never
	// did.
	RunningMS int64
	// URLStatus is the answer to the probe of its public address (0: none
	// came, or it has none); URLMS how long until that answer.
	URLStatus   int
	URLMS       int64
	MemoryBytes int64
	CPUMilli    int64
	LogExcerpt  string
	StartedAt   time.Time
	EndedAt     time.Time
}

const testRunColumns = `id, trigger, requested_by, state, outcome, reason, release, catalog_hash, size, region, slug,
  COALESCE(token_hash, ''), droplet_id, volume_id, gateway_url, gateway_install, pin_ip, step, owner, sealed_key,
  queued_at, started_at, server_created_at, first_boot_at, registered_at, healthy_at, checkin_at, ended_at, cleaned_at,
  ports_closed, apps_passed, apps_failed, apps_skipped`

func scanTestRun(row rowScanner) (TestRun, error) {
	var r TestRun
	var queued string
	var started, created, boot, reg, healthy, checkin, ended, cleaned sql.NullString
	var ports sql.NullInt64
	err := row.Scan(&r.ID, &r.Trigger, &r.RequestedBy, &r.State, &r.Outcome, &r.Reason, &r.Release, &r.CatalogHash, &r.Size, &r.Region, &r.Slug,
		&r.TokenHash, &r.DropletID, &r.VolumeID, &r.GatewayURL, &r.GatewayID, &r.PinIP, &r.Step, &r.Owner, &r.SealedKey,
		&queued, &started, &created, &boot, &reg, &healthy, &checkin, &ended, &cleaned,
		&ports, &r.Passed, &r.Failed, &r.Skipped)
	if errors.Is(err, sql.ErrNoRows) {
		return TestRun{}, ErrNotFound
	}
	if err != nil {
		return TestRun{}, err
	}
	r.QueuedAt = parseTS(queued)
	for _, x := range []struct {
		s *sql.NullString
		t *time.Time
	}{{&started, &r.StartedAt}, {&created, &r.ServerCreatedAt}, {&boot, &r.FirstBootAt}, {&reg, &r.RegisteredAt},
		{&healthy, &r.HealthyAt}, {&checkin, &r.CheckinAt}, {&ended, &r.EndedAt}, {&cleaned, &r.CleanedAt}} {
		if x.s.Valid {
			*x.t = parseTS(x.s.String)
		}
	}
	if ports.Valid {
		b := ports.Int64 == 1
		r.PortsClosed = &b
	}
	return r, nil
}

func nullTS(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return ts(t)
}

// errRunBusy is a new run asked for while another is not done.
var errRunBusy = errors.New("a test run is already going")

// InsertTestRun stores a new run, unless another run is not done yet: at
// most one run at a time.
func (s *Store) InsertTestRun(r TestRun) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM testruns WHERE state != ?`, runDone).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return errRunBusy
	}
	if _, err := tx.Exec(`INSERT INTO testruns (id, trigger, requested_by, state, release, catalog_hash, size, region, owner, queued_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, r.ID, r.Trigger, r.RequestedBy, r.State, r.Release, r.CatalogHash, r.Size, r.Region, r.Owner, ts(r.QueuedAt)); err != nil {
		return err
	}
	return tx.Commit()
}

// TestRunByID reads one run.
func (s *Store) TestRunByID(id string) (TestRun, error) {
	return scanTestRun(s.db.QueryRow(`SELECT `+testRunColumns+` FROM testruns WHERE id = ?`, id))
}

// ActiveTestRun is the run that is not done, ErrNotFound when none is.
func (s *Store) ActiveTestRun() (TestRun, error) {
	return scanTestRun(s.db.QueryRow(`SELECT `+testRunColumns+` FROM testruns WHERE state != ? ORDER BY queued_at LIMIT 1`, runDone))
}

// TestRunByTokenHash is the waiting run whose registration token hashes to
// hash.
func (s *Store) TestRunByTokenHash(hash string) (TestRun, error) {
	return scanTestRun(s.db.QueryRow(`SELECT `+testRunColumns+` FROM testruns WHERE token_hash = ? AND state = ?`, hash, runWaiting))
}

// ListTestRuns lists the newest runs first, at most limit.
func (s *Store) ListTestRuns(limit int) ([]TestRun, error) {
	rows, err := s.db.Query(`SELECT `+testRunColumns+` FROM testruns ORDER BY queued_at DESC, id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TestRun
	for rows.Next() {
		r, err := scanTestRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LastTestRun is the newest run of any state, ErrNotFound when there is
// none.
func (s *Store) LastTestRun() (TestRun, error) {
	return scanTestRun(s.db.QueryRow(`SELECT ` + testRunColumns + ` FROM testruns ORDER BY queued_at DESC, id LIMIT 1`))
}

// CountTestRunsSince counts the runs queued at or after since, with trigger
// manual (manual) or any other trigger (!manual).
func (s *Store) CountTestRunsSince(since time.Time, manual bool) (int, error) {
	op := "!="
	if manual {
		op = "="
	}
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM testruns WHERE queued_at >= ? AND trigger `+op+` ?`, ts(since), triggerManual).Scan(&n)
	return n, err
}

// NightlyRunSince reports whether a nightly run was queued at or after
// since.
func (s *Store) NightlyRunSince(since time.Time) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM testruns WHERE queued_at >= ? AND trigger = ?`, ts(since), triggerNightly).Scan(&n)
	return n > 0, err
}

// TestRunWithBuild reports whether any run was made for this release and
// catalog.
func (s *Store) TestRunWithBuild(release, catalogHash string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM testruns WHERE release = ? AND catalog_hash = ?`, release, catalogHash).Scan(&n)
	return n > 0, err
}

// TestRunPassedOn says a run on release passed.
func (s *Store) TestRunPassedOn(release string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM testruns WHERE release = ? AND outcome = ?`, release, runPassed).Scan(&n)
	return n > 0, err
}

// StartTestRun moves a queued run to creating, for owner.
func (s *Store) StartTestRun(id, owner, slug, tokenHash string, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE testruns SET state = ?, owner = ?, slug = ?, token_hash = ?, started_at = ? WHERE id = ? AND state = ?`,
		runCreating, owner, slug, tokenHash, ts(at), id, runQueued))
}

// SetTestRunRecoveryKey stores the run's sealed recovery key.
func (s *Store) SetTestRunRecoveryKey(id string, sealed []byte) error {
	return oneRow(s.db.Exec(`UPDATE testruns SET recovery_key = ? WHERE id = ?`, sealed, id))
}

// TestRunRecoveryKey is the run's sealed recovery key, ErrNotFound when it
// has none.
func (s *Store) TestRunRecoveryKey(id string) ([]byte, error) {
	var sealed []byte
	err := s.db.QueryRow(`SELECT recovery_key FROM testruns WHERE id = ?`, id).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) || err == nil && len(sealed) == 0 {
		return nil, ErrNotFound
	}
	return sealed, err
}

// SetTestRunVolume records the run's data disk.
func (s *Store) SetTestRunVolume(id, volumeID string) error {
	return oneRow(s.db.Exec(`UPDATE testruns SET volume_id = ? WHERE id = ?`, volumeID, id))
}

// TestRunCreated records the run's server, made at at: the run now waits
// for it.
func (s *Store) TestRunCreated(id string, dropletID int64, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE testruns SET droplet_id = ?, server_created_at = ?, state = ? WHERE id = ? AND state = ?`,
		dropletID, ts(at), runWaiting, id, runCreating))
}

// TestRunStep records the step the run's server reports.
func (s *Store) TestRunStep(id, step string, at time.Time) error {
	if step == "booting" {
		_, err := s.db.Exec(`UPDATE testruns SET first_boot_at = COALESCE(first_boot_at, ?), step = ? WHERE id = ? AND state = ?`, ts(at), step, id, runWaiting)
		return err
	}
	_, err := s.db.Exec(`UPDATE testruns SET step = ? WHERE id = ? AND state = ?`, step, id, runWaiting)
	return err
}

// TestRunRegistered records the run's registered gateway. The token is void
// from now on.
func (s *Store) TestRunRegistered(id, tokenHash, gwURL, gwID, pinIP string, sealed []byte, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE testruns SET token_hash = NULL, gateway_url = ?, gateway_install = ?, pin_ip = ?, sealed_key = ?, registered_at = ?
WHERE id = ? AND token_hash = ? AND state = ?`, gwURL, gwID, pinIP, sealed, ts(at), id, tokenHash, runWaiting))
}

// TestRunTesting moves a waiting, registered run to testing.
func (s *Store) TestRunTesting(id string, healthyAt time.Time) error {
	return oneRow(s.db.Exec(`UPDATE testruns SET state = ?, healthy_at = ? WHERE id = ? AND state = ? AND registered_at IS NOT NULL`,
		runTesting, nullTS(healthyAt), id, runWaiting))
}

// TestRunCheckin records a good check-in from the run's server.
func (s *Store) TestRunCheckin(id string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE testruns SET checkin_at = ? WHERE id = ? AND state != ?`, ts(at), id, runDone)
	return err
}

// TestRunPorts records whether the server's internal ports were closed.
func (s *Store) TestRunPorts(id string, closed bool) error {
	v := 0
	if closed {
		v = 1
	}
	return oneRow(s.db.Exec(`UPDATE testruns SET ports_closed = ? WHERE id = ?`, v, id))
}

// FinishTestRun ends a run that is not done with outcome and reason, and
// moves it to cleaning. A run that has an outcome keeps it.
func (s *Store) FinishTestRun(id, outcome, reason string, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE testruns SET state = ?, token_hash = NULL,
  outcome = CASE WHEN outcome = '' THEN ? ELSE outcome END,
  reason = CASE WHEN outcome = '' THEN ? ELSE reason END,
  ended_at = COALESCE(ended_at, ?) WHERE id = ? AND state != ?`, runCleaning, outcome, reason, ts(at), id, runDone))
}

// TestRunCleaned marks a cleaning run done: its server and records are gone.
func (s *Store) TestRunCleaned(id string, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE testruns SET state = ?, cleaned_at = ?, sealed_key = NULL, recovery_key = NULL WHERE id = ? AND state = ?`,
		runDone, ts(at), id, runCleaning))
}

// SetTestRunOwner gives a waiting run to owner, after a restart.
func (s *Store) SetTestRunOwner(id, owner string) error {
	return oneRow(s.db.Exec(`UPDATE testruns SET owner = ? WHERE id = ? AND state != ?`, owner, id, runDone))
}

// AddTestRunApp stores one recipe's result and counts it on the run.
func (s *Store) AddTestRunApp(a TestRunApp) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO testrun_apps (run_id, recipe, version, outcome, note, running_ms, url_status, url_ms, memory_bytes, cpu_millicores, log_excerpt, started_at, ended_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, a.RunID, a.Recipe, a.Version, a.Outcome, a.Note, a.RunningMS, a.URLStatus, a.URLMS, a.MemoryBytes, a.CPUMilli, a.LogExcerpt, ts(a.StartedAt), ts(a.EndedAt)); err != nil {
		return err
	}
	col := "apps_failed"
	switch a.Outcome {
	case appPassed:
		col = "apps_passed"
	case appSkipped:
		col = "apps_skipped"
	}
	if _, err := tx.Exec(`UPDATE testruns SET `+col+` = `+col+` + 1 WHERE id = ?`, a.RunID); err != nil {
		return err
	}
	return tx.Commit()
}

// TestRunApps lists a run's results in the order they were tried.
func (s *Store) TestRunApps(runID string) ([]TestRunApp, error) {
	rows, err := s.db.Query(`SELECT run_id, recipe, version, outcome, note, running_ms, url_status, url_ms, memory_bytes, cpu_millicores, log_excerpt, started_at, ended_at
FROM testrun_apps WHERE run_id = ? ORDER BY started_at, recipe`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TestRunApp
	for rows.Next() {
		var a TestRunApp
		var started, ended string
		if err := rows.Scan(&a.RunID, &a.Recipe, &a.Version, &a.Outcome, &a.Note, &a.RunningMS, &a.URLStatus, &a.URLMS, &a.MemoryBytes, &a.CPUMilli, &a.LogExcerpt, &started, &ended); err != nil {
			return nil, err
		}
		a.StartedAt, a.EndedAt = parseTS(started), parseTS(ended)
		out = append(out, a)
	}
	return out, rows.Err()
}

// PreviousTestRun is the newest done run queued before r that got as far
// as testing apps (it has app results), ErrNotFound when there is none.
func (s *Store) PreviousTestRun(r TestRun) (TestRun, error) {
	return scanTestRun(s.db.QueryRow(`SELECT `+testRunColumns+` FROM testruns
WHERE state = ? AND queued_at < ? AND id != ? AND EXISTS (SELECT 1 FROM testrun_apps a WHERE a.run_id = testruns.id)
ORDER BY queued_at DESC LIMIT 1`, runDone, ts(r.QueuedAt), r.ID))
}

// PreviousServerRun is the newest done run queued before r whose server
// got as far as registering, ErrNotFound when there is none.
func (s *Store) PreviousServerRun(r TestRun) (TestRun, error) {
	return scanTestRun(s.db.QueryRow(`SELECT `+testRunColumns+` FROM testruns
WHERE state = ? AND queued_at < ? AND id != ? AND outcome IN (?, ?, ?)
ORDER BY queued_at DESC LIMIT 1`, runDone, ts(r.QueuedAt), r.ID, runPassed, runFailed, runServerFail))
}

// --- the run's DNS records ---

// AddTestRunRecord stores a DNS record made for the run.
func (s *Store) AddTestRunRecord(runID string, r DNSRecord) error {
	_, err := s.db.Exec(`INSERT INTO testrun_records (record_id, run_id, domain, name) VALUES (?, ?, ?, ?)`, r.ID, runID, r.Domain, r.Name)
	return err
}

// TestRunRecords lists the run's stored records.
func (s *Store) TestRunRecords(runID string) ([]DNSRecord, error) {
	rows, err := s.db.Query(`SELECT record_id, domain, name FROM testrun_records WHERE run_id = ? ORDER BY record_id`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DNSRecord
	for rows.Next() {
		var r DNSRecord
		if err := rows.Scan(&r.ID, &r.Domain, &r.Name); err != nil {
			return nil, err
		}
		r.Type = "A"
		out = append(out, r)
	}
	return out, rows.Err()
}

// RemoveTestRunRecord forgets a record that was deleted.
func (s *Store) RemoveTestRunRecord(id int64) error {
	_, err := s.db.Exec(`DELETE FROM testrun_records WHERE record_id = ?`, id)
	return err
}

// --- the run's address ---

// HoldTestRunSlug takes slug for the run in workspace_slugs, so no
// workspace can be given it while the run uses it: errSlugTaken when it is
// taken.
func (s *Store) HoldTestRunSlug(slug, runID string) error {
	res, err := s.db.Exec(`INSERT INTO workspace_slugs (slug, order_id) VALUES (?, ?) ON CONFLICT(slug) DO NOTHING`, slug, runID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errSlugTaken
	}
	return nil
}

// FreeTestRunSlug gives up the run's address. A test run's address has no
// links to protect, so it is not held for 30 days.
func (s *Store) FreeTestRunSlug(runID string) error {
	_, err := s.db.Exec(`DELETE FROM workspace_slugs WHERE order_id = ? AND slug LIKE 'testrun-%'`, runID)
	return err
}

// testRunsMigration makes the test runs' tables. It is appended to
// migrations (store.go) and keeps its place at the end on a rebase.
const testRunsMigration = `
-- Test runs (testrun.go): a throwaway server made on a schedule, every
-- catalog app tried on it, then deleted. token_hash is the SHA-256 of its
-- registration token while it waits to register; sealed_key its gateway's
-- operator key and recovery_key its recovery key, sealed, until it is
-- deleted. ports_closed is NULL until checked.
CREATE TABLE testruns (
  id                TEXT PRIMARY KEY,
  trigger           TEXT NOT NULL CHECK (trigger IN ('nightly','release','manual')),
  requested_by      INTEGER NOT NULL DEFAULT 0,
  state             TEXT NOT NULL CHECK (state IN ('queued','creating','waiting','testing','cleaning','done')),
  outcome           TEXT NOT NULL DEFAULT '',
  reason            TEXT NOT NULL DEFAULT '',
  release           TEXT NOT NULL DEFAULT '',
  catalog_hash      TEXT NOT NULL DEFAULT '',
  size              TEXT NOT NULL DEFAULT '',
  region            TEXT NOT NULL DEFAULT '',
  slug              TEXT NOT NULL DEFAULT '',
  token_hash        TEXT,
  droplet_id        INTEGER NOT NULL DEFAULT 0,
  volume_id         TEXT NOT NULL DEFAULT '',
  recovery_key      BLOB,
  sealed_key        BLOB,
  gateway_url       TEXT NOT NULL DEFAULT '',
  gateway_install   TEXT NOT NULL DEFAULT '',
  pin_ip            TEXT NOT NULL DEFAULT '',
  step              TEXT NOT NULL DEFAULT '',
  owner             TEXT NOT NULL DEFAULT '',
  queued_at         TEXT NOT NULL,
  started_at        TEXT,
  server_created_at TEXT,
  first_boot_at     TEXT,
  registered_at     TEXT,
  healthy_at        TEXT,
  checkin_at        TEXT,
  ended_at          TEXT,
  cleaned_at        TEXT,
  ports_closed      INTEGER,
  apps_passed       INTEGER NOT NULL DEFAULT 0,
  apps_failed       INTEGER NOT NULL DEFAULT 0,
  apps_skipped      INTEGER NOT NULL DEFAULT 0);
CREATE UNIQUE INDEX testruns_token ON testruns(token_hash) WHERE token_hash IS NOT NULL;
CREATE INDEX testruns_queued ON testruns(queued_at);
-- One recipe's result in a run. log_excerpt is the last lines of a failed
-- app's log, scrubbed; never an environment value.
CREATE TABLE testrun_apps (
  run_id         TEXT NOT NULL REFERENCES testruns(id) ON DELETE CASCADE,
  recipe         TEXT NOT NULL,
  version        TEXT NOT NULL,
  outcome        TEXT NOT NULL CHECK (outcome IN ('passed','install_failed','not_running','url_failed','timed_out','skipped')),
  note           TEXT NOT NULL DEFAULT '',
  running_ms     INTEGER NOT NULL DEFAULT 0,
  url_status     INTEGER NOT NULL DEFAULT 0,
  url_ms         INTEGER NOT NULL DEFAULT 0,
  memory_bytes   INTEGER NOT NULL DEFAULT 0,
  cpu_millicores INTEGER NOT NULL DEFAULT 0,
  log_excerpt    TEXT NOT NULL DEFAULT '',
  started_at     TEXT NOT NULL,
  ended_at       TEXT NOT NULL,
  PRIMARY KEY (run_id, recipe));
-- The DNS records a run's server got, by id, deleted before its server.
CREATE TABLE testrun_records (
  record_id INTEGER PRIMARY KEY,
  run_id    TEXT NOT NULL,
  domain    TEXT NOT NULL,
  name      TEXT NOT NULL);
CREATE INDEX testrun_records_run ON testrun_records(run_id);
`
