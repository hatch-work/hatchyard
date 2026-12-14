package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// A gateway from before migration 38 gains the probe tables, empty, and
// keeps its apps.
func TestMigrationAddsProbeTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gw.db")
	all := migrations
	migrations = all[:37]
	old, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	at := fmtTime(time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC))
	if _, err := old.db.Exec(`INSERT INTO apps (id, name, recipe, recipe_version, recipe_revision, recipe_sha256, namespace, size, config_json, state, message, hosts_json, hash_key, created_by, created_at, updated_at)
		VALUES ('a1', 'status', 'uptime-kuma', '2.5.13', 1, 'sha', 'app-status', 'small', '{}', 'running', '', '[]', 'k', '', ?, ?)`, at, at); err != nil {
		t.Fatal(err)
	}
	old.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatalf("open after the migration: %v", err)
	}
	defer s.Close()
	if v, _ := s.SchemaVersion(); v != len(migrations) {
		t.Fatalf("schema version %d, want %d", v, len(migrations))
	}
	if a, _, err := s.GetApp("a1"); err != nil || a.Name != "status" {
		t.Fatalf("old app: %+v %v", a, err)
	}
	if rows, err := s.ProbeRows(); err != nil || len(rows) != 0 {
		t.Fatalf("probe rows %v %v", rows, err)
	}
	if inc, err := s.ListIncidents("", false, 10); err != nil || len(inc) != 0 {
		t.Fatalf("incidents %v %v", inc, err)
	}
}

func TestRecordProbeMovesStateAndIncidents(t *testing.T) {
	s := open(t)
	t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	// Within the grace, failures are kept but open nothing.
	quiet := t0
	check := func(i int, ok bool, status int, cause string) ProbeRow {
		t.Helper()
		r, err := s.RecordProbe("a1", "status", "https://status.example.test", model.ProbeCheck{At: t0.Add(time.Duration(i) * time.Minute), OK: ok, Status: status, MS: 12, Cause: cause}, quiet)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for i := -5; i < 0; i++ {
		check(i, false, 500, model.ProbeCauseServerError)
	}
	if r, _, _ := s.ProbeRowOf("a1"); r.State != model.HealthUnknown || r.Fails != 5 {
		t.Fatalf("in the grace: %+v", r)
	}
	if inc, _ := s.ListIncidents("", false, 10); len(inc) != 0 {
		t.Fatalf("an incident in the grace: %+v", inc)
	}
	check(-1, true, 200, "")
	quiet = time.Time{}
	if r := check(0, false, 500, model.ProbeCauseServerError); r.State != model.HealthUnknown || r.Fails != 1 {
		t.Fatalf("one failure: %+v", r)
	}
	check(1, false, 500, model.ProbeCauseServerError)
	r := check(2, false, 404, model.ProbeCauseNotFound)
	if r.State != model.HealthDown || !r.Since.Equal(t0) || r.Incident == 0 || r.IncidentCause != model.ProbeCauseNotFound {
		t.Fatalf("three failures: %+v", r)
	}
	check(3, true, 200, "")
	r = check(4, true, 200, "")
	if r.State != model.HealthUp || !r.Since.Equal(t0.Add(3*time.Minute)) || r.Incident != 0 {
		t.Fatalf("two oks: %+v", r)
	}
	inc, err := s.ListIncidents("a1", false, 10)
	if err != nil || len(inc) != 1 || inc[0].EndedAt == nil || !inc[0].EndedAt.Equal(t0.Add(3*time.Minute)) || inc[0].ChecksFailed != 3 || inc[0].LastStatus != 404 {
		t.Fatalf("incident %+v %v", inc, err)
	}
	// An app no longer probed: its row goes and an open incident ends.
	for i := 5; i < 8; i++ {
		check(i, false, 0, model.ProbeCauseTimeout)
	}
	if open, _ := s.ListIncidents("", true, 10); len(open) != 1 {
		t.Fatalf("open %+v", open)
	}
	if err := s.ForgetProbes(map[string]bool{}, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, had, _ := s.ProbeRowOf("a1"); had {
		t.Fatal("the row stayed")
	}
	if open, _ := s.ListIncidents("", true, 10); len(open) != 0 {
		t.Fatalf("still open %+v", open)
	}
	if n, err := s.DeleteIncidentsEndedBefore(t0.Add(2 * time.Hour)); err != nil || n != 2 {
		t.Fatalf("pruned %d %v", n, err)
	}
}
