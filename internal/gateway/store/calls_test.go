package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// The new columns: a row keeps its bundle (from the tool's name), its
// upstream status and trace ID, and reads back with its result.
func TestCallsKeepBundleUpstreamStatusAndTrace(t *testing.T) {
	s := open(t)
	id, err := s.InsertCallID(model.Call{KeyName: "claude", Tool: "gitea.repo_get", Status: model.StatusStarted, TraceID: "4bf92f3577b34da6a3ce929d0e0e4736"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateCall(id, model.StatusUpstreamError, "status 404", 31, 404, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertCall(model.Call{KeyName: "", Tool: "/mcp", Status: model.StatusUnauthenticated}); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListCalls(model.CallFilter{})
	if err != nil || len(got) != 2 {
		t.Fatalf("list = %v, %v", got, err)
	}
	byTool := map[string]model.Call{}
	for _, c := range got {
		byTool[c.Tool] = c
	}
	c := byTool["gitea.repo_get"]
	if c.Bundle != "gitea" || c.UpstreamStatus != 404 || c.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" || c.DurationMS != 31 ||
		c.Result != model.ResultError || !c.Allowed {
		t.Fatalf("tool row = %+v", c)
	}
	if a := byTool["/mcp"]; a.Bundle != "" || a.Result != model.ResultDenied || a.Allowed {
		t.Fatalf("refused row = %+v", a)
	}
}

func TestCallsFilterByToolBundleResultAndRange(t *testing.T) {
	s := open(t)
	now := time.Now().UTC().Truncate(time.Second)
	for _, c := range []model.Call{
		{At: now.Add(-3 * time.Hour), KeyName: "claude", Tool: "gitea.repo_get", Status: model.StatusOK},
		{At: now.Add(-2 * time.Hour), KeyName: "claude", Tool: "gitea.repo_delete", Status: model.StatusRefused},
		{At: now.Add(-1 * time.Hour), KeyName: "ci", Tool: "argocd.app_sync", Status: model.StatusUpstreamTimeout},
		{At: now, KeyName: "ci", Tool: "argocd.app_sync", Status: model.StatusStarted},
	} {
		if err := s.InsertCall(c); err != nil {
			t.Fatal(err)
		}
	}
	count := func(f model.CallFilter) int {
		t.Helper()
		got, err := s.ListCalls(f)
		if err != nil {
			t.Fatalf("%+v: %v", f, err)
		}
		return len(got)
	}
	cases := []struct {
		f    model.CallFilter
		want int
	}{
		{model.CallFilter{Bundle: "gitea"}, 2},
		{model.CallFilter{Tool: "argocd.app_sync"}, 2},
		{model.CallFilter{Result: model.ResultDenied}, 1},
		{model.CallFilter{Result: model.ResultError}, 1},
		{model.CallFilter{Result: model.ResultRunning}, 1},
		{model.CallFilter{Result: "upstream_timeout"}, 1},
		{model.CallFilter{Since: now.Add(-150 * time.Minute), Until: now}, 2},
		{model.CallFilter{KeyName: "claude", Bundle: "argocd"}, 0},
	}
	for _, c := range cases {
		if got := count(c.f); got != c.want {
			t.Errorf("%+v: %d rows, want %d", c.f, got, c.want)
		}
	}
	if _, err := s.ListCalls(model.CallFilter{Result: "fine"}); err == nil {
		t.Error("an unknown result was accepted")
	}
	n := 0
	if err := s.EachCall(model.CallFilter{Bundle: "argocd", Limit: 1}, func(time.Time, string, string, string, model.Status, int64) { n++ }); err != nil || n != 2 {
		t.Fatalf("EachCall saw %d rows, %v; want 2 (it ignores Limit)", n, err)
	}
}

// Pages walk the whole log once, newest first, even when rows share a
// time, and a cursor that was not handed out is refused.
func TestCallsPages(t *testing.T) {
	s := open(t)
	at := time.Now().UTC().Truncate(time.Second)
	for i := range 7 {
		// Pairs of rows share a time.
		if err := s.InsertCall(model.Call{At: at.Add(time.Duration(i/2) * time.Second), KeyName: "k", Tool: "fake.echo", Status: model.StatusOK, DurationMS: int64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	var seen []int64
	f := model.CallFilter{Limit: 3}
	pages := 0
	for {
		calls, next, err := s.ListCallsPage(f)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, c := range calls {
			seen = append(seen, c.DurationMS)
		}
		if next == "" {
			break
		}
		f.Before = next
	}
	want := []int64{6, 5, 4, 3, 2, 1, 0}
	if pages != 3 || len(seen) != len(want) {
		t.Fatalf("%d pages, rows %v; want 3 pages, %v", pages, seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("rows %v; want %v", seen, want)
		}
	}
	for _, bad := range []string{"nope", "bm9wZQ", cursor("2026-01-01T00:00:00Z", 0)} {
		if _, _, err := s.ListCallsPage(model.CallFilter{Limit: 3, Before: bad}); !errors.Is(err, ErrBadCursor) {
			t.Errorf("cursor %q: %v, want ErrBadCursor", bad, err)
		}
	}
}

// A database from before the audit columns were added: its rows get their
// bundle from the tool's name when the gateway opens it.
func TestCallsMigrationFillsBundle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	const before = 12 // the schema version before the audit columns
	for _, m := range migrations[:before] {
		if _, err := db.Exec(m); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Now().UTC().Format(timeLayout)
	if _, err := db.Exec(`UPDATE schema_version SET version = ?`, before); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"gitea.repo_get", "/api/keys", "secrets"} {
		if _, err := db.Exec(`INSERT INTO calls (at, key_name, tool, status) VALUES (?, 'k', ?, 'ok')`, at, tool); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.ListCalls(model.CallFilter{})
	if err != nil || len(got) != 3 {
		t.Fatalf("list = %v, %v", got, err)
	}
	for _, c := range got {
		want := map[string]string{"gitea.repo_get": "gitea", "/api/keys": "", "secrets": ""}[c.Tool]
		if c.Bundle != want {
			t.Errorf("%s: bundle %q, want %q", c.Tool, c.Bundle, want)
		}
	}
}
