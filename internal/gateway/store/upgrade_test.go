package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// A gateway from before migration 14 keeps its apps and requests: they
// read with no open upgrade, and the new columns then round-trip.
func TestMigrationAddsAppUpgradeColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gw.db")
	all := migrations
	migrations = all[:13]
	old, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	at := fmtTime(time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC))
	if _, err := old.db.Exec(`INSERT INTO apps (id, name, recipe, recipe_version, recipe_revision, recipe_sha256, namespace, size, config_json, state, message, hosts_json, hash_key, created_by, created_at, updated_at)
		VALUES ('a1', 'status', 'uptime-kuma', '2.5.13', 1, 'sha-old', 'app-status', 'small', '{}', 'running', '', '[]', 'k', '', ?, ?)`, at, at); err != nil {
		t.Fatal(err)
	}
	if _, err := old.db.Exec(`INSERT INTO install_requests (id, nonce, action, bundle, set_json, purge, requested_by, key_name, state, created_at, updated_at, kind, app_id, recipe, target, payload_json)
		VALUES ('r1', 'n', 'upgrade', '', '{}', 0, '', '', 'done', ?, ?, 'recipe', 'a1', 'uptime-kuma@2.5.13', 'app:a1', '')`, at, at); err != nil {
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
	a, _, err := s.GetApp("a1")
	if err != nil || a.UpgradeTo != nil || a.RecipeSHA256 != "sha-old" || a.RecipeRevision != 1 {
		t.Fatalf("old app: %+v %v", a, err)
	}
	reqs, err := s.ListInstallRequests(10)
	if err != nil || len(reqs) != 1 || reqs[0].RecipeSHA256 != "" {
		t.Fatalf("old request: %+v %v", reqs, err)
	}

	// The open upgrade, then the move to it, round-trip.
	to := model.AppRevision{Version: "2.5.14", Revision: 1, SHA256: "sha-new"}
	if _, err := s.UpdateApp("a1", func(a *model.App) error { a.UpgradeTo = &to; return nil }); err != nil {
		t.Fatal(err)
	}
	if a, _, _ = s.GetApp("a1"); a.UpgradeTo == nil || *a.UpgradeTo != to || a.RecipeSHA256 != "sha-old" {
		t.Fatalf("with an open upgrade: %+v", a)
	}
	if _, err := s.UpdateApp("a1", func(a *model.App) error {
		a.RecipeVersion, a.RecipeRevision, a.RecipeSHA256, a.UpgradeTo = to.Version, to.Revision, to.SHA256, nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if a, _, _ = s.GetApp("a1"); a.UpgradeTo != nil || a.RecipeVersion != "2.5.14" || a.RecipeSHA256 != "sha-new" {
		t.Fatalf("after the move: %+v", a)
	}
	now := time.Now().UTC()
	if err := s.InsertInstallRequest(model.InstallRequest{ID: "r2", Nonce: "n2", Kind: "recipe", Action: "upgrade", App: "a1",
		Recipe: "uptime-kuma@2.5.14", RecipeSHA256: "sha-new", State: "pending", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if reqs, _ = s.ListInstallRequests(10); reqs[0].ID != "r2" || reqs[0].RecipeSHA256 != "sha-new" {
		t.Fatalf("new request: %+v", reqs[0])
	}
}
