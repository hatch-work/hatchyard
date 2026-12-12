package store

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "gw.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestAppsRoundTrip(t *testing.T) {
	s := openTestStore(t)
	at := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	a := model.App{ID: "a1", Name: "status", Recipe: "uptime-kuma", RecipeVersion: "2.5.13", RecipeRevision: 1, RecipeSHA256: "abc",
		Namespace: "app-status", Size: "small", Config: map[string]string{"k": "v"}, State: "new", CreatedAt: at, UpdatedAt: at}
	if err := s.InsertApp(a, "hash-key"); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertApp(model.App{ID: "a2", Name: "status", Namespace: "app-other", CreatedAt: at, UpdatedAt: at}, "k"); !errors.Is(err, ErrAppTaken) {
		t.Fatalf("same name: %v", err)
	}
	got, key, err := s.GetApp("a1")
	if err != nil || key != "hash-key" || got.Config["k"] != "v" || got.Name != "status" || len(got.Hosts) != 0 {
		t.Fatalf("get: %+v %q %v", got, key, err)
	}
	if err := s.PutSecret(AppSecretScope("a1"), AppCredentialPrefix+"openai.key", []byte("sealed")); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSecret(AppSecretScope("a1"), AppGeneratedPrefix+"status.pw", []byte("sealed")); err != nil {
		t.Fatal(err)
	}
	got, err = s.AppByName("status")
	if err != nil || len(got.Credentials) != 1 || got.Credentials[0] != "openai.key" {
		t.Fatalf("by name: %+v %v", got, err)
	}
	up, err := s.UpdateApp("a1", func(a *model.App) error { a.State, a.Hosts = "running", []string{"status.example.com"}; return nil })
	if err != nil || up.State != "running" || up.Hosts[0] != "status.example.com" {
		t.Fatalf("update: %+v %v", up, err)
	}
	if err := s.DeleteSecretsWithPrefix(AppSecretScope("a1"), AppCredentialPrefix); err != nil {
		t.Fatal(err)
	}
	if names, _ := s.SecretNames(AppSecretScope("a1")); len(names) != 1 || names[0] != AppGeneratedPrefix+"status.pw" {
		t.Fatalf("after dropping credentials: %v", names)
	}
	if err := s.DeleteApp("a1"); err != nil {
		t.Fatal(err)
	}
	if names, _ := s.SecretNames(AppSecretScope("a1")); len(names) != 0 {
		t.Fatalf("values left after delete: %v", names)
	}
	if _, _, err := s.GetApp("a1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get after delete: %v", err)
	}
}

func TestOneOpenRequestPerAppAndPerBundle(t *testing.T) {
	s := openTestStore(t)
	at := time.Now()
	req := func(id, kind, bundle, app string) model.InstallRequest {
		return model.InstallRequest{ID: id, Nonce: id, Kind: kind, Action: "add", Bundle: bundle, App: app, State: "pending", CreatedAt: at}
	}
	if err := s.InsertInstallRequest(req("r1", "bundle", "gitea", "")); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertInstallRequest(req("r2", "recipe", "", "a1")); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertInstallRequest(req("r3", "recipe", "", "a2")); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertInstallRequest(req("r4", "recipe", "", "a1")); !errors.Is(err, ErrOpenRequest) {
		t.Fatalf("second open request for an app: %v", err)
	}
	if err := s.InsertInstallRequest(req("r5", "bundle", "gitea", "")); !errors.Is(err, ErrOpenRequest) {
		t.Fatalf("second open request for a bundle: %v", err)
	}
	list, err := s.ListInstallRequests(10)
	if err != nil || len(list) != 3 || list[1].Kind != "recipe" || list[1].App != "a1" {
		t.Fatalf("list: %+v %v", list, err)
	}
}

func TestClearAppDependencies(t *testing.T) {
	s := openTestStore(t)
	at := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	a := model.App{ID: "a1", Name: "stats", Recipe: "umami", Namespace: "app-stats", CreatedAt: at, UpdatedAt: at,
		Dependencies: []model.AppDependency{{As: "db", Recipe: "postgres", Shared: true, Instance: "postgres"}}}
	if err := s.InsertApp(a, "k"); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearAppDependencies("a1"); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.GetApp("a1")
	if err != nil || got.Dependencies != nil {
		t.Fatalf("after clear: %+v %v", got.Dependencies, err)
	}
	if err := s.ClearAppDependencies("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown app: %v", err)
	}
}

func TestAppAllowRoundTrip(t *testing.T) {
	s := openTestStore(t)
	a := model.App{ID: "0123456789abcdef0123456789abcdef", Name: "soap", Recipe: "r", Namespace: "app-soap", State: "new"}
	if err := s.InsertApp(a, "k"); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.GetApp(a.ID)
	if err != nil || got.AllowMode != model.AllowAnyone || got.AllowFrom == nil || len(got.AllowFrom) != 0 {
		t.Fatalf("a new app: %q %v %v", got.AllowMode, got.AllowFrom, err)
	}
	// Restricted with nothing listed: kept as locked, not as anyone.
	got, err = s.UpdateApp(a.ID, func(x *model.App) error { x.AllowMode, x.AllowFrom = model.AllowNetworks, nil; return nil })
	if err != nil || got.AllowMode != model.AllowNetworks {
		t.Fatalf("locked: %q %v", got.AllowMode, err)
	}
	if got, _, _ = s.GetApp(a.ID); got.AllowMode != model.AllowNetworks || got.AllowFrom == nil || len(got.AllowFrom) != 0 {
		t.Fatalf("locked read back: %q %v", got.AllowMode, got.AllowFrom)
	}
	list := []model.AllowEntry{{CIDR: "203.0.113.0/24", Label: "Head office"}, {CIDR: "2001:db8::/32"}}
	if _, err = s.UpdateApp(a.ID, func(x *model.App) error { x.AllowFrom = list; return nil }); err != nil {
		t.Fatal(err)
	}
	if got, _, _ = s.GetApp(a.ID); got.AllowMode != model.AllowNetworks || !slices.Equal(got.AllowFrom, list) {
		t.Fatalf("list read back: %q %v", got.AllowMode, got.AllowFrom)
	}
	if _, err = s.UpdateApp(a.ID, func(x *model.App) error { x.AllowMode, x.AllowFrom = model.AllowAnyone, nil; return nil }); err != nil {
		t.Fatal(err)
	}
	if got, _, _ = s.GetApp(a.ID); got.AllowMode != model.AllowAnyone || len(got.AllowFrom) != 0 {
		t.Fatalf("anyone read back: %q %v", got.AllowMode, got.AllowFrom)
	}
}
