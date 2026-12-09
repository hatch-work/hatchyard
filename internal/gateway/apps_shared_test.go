package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func dependenciesOf(t *testing.T, raw string) []AppDependency {
	t.Helper()
	var a App
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		t.Fatal(err)
	}
	return a.Dependencies
}

// A new app's database requirement is shared and says on which instance;
// the decision is kept and shown on every answer.
func TestAppDependenciesShared(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "stats", "umami")
	code, _, raw := h.do(t, h.operator, "GET", "/api/apps/"+id, nil)
	if code != http.StatusOK {
		t.Fatalf("get: %d %s", code, raw)
	}
	deps := dependenciesOf(t, raw)
	if len(deps) != 1 || deps[0] != (AppDependency{As: "db", Recipe: "postgres", Shared: true, Instance: "postgres"}) {
		t.Fatalf("umami's dependencies: %+v (%s)", deps, raw)
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(raw), &m)
	d := m["dependencies"].([]any)[0].(map[string]any)
	if d["shared"] != true || d["instance"] != "postgres" {
		t.Errorf("JSON fields: %v", d)
	}

	// Temporal makes its own databases: an instance of its own, and why.
	id = h.createApp(t, "flows", "temporal")
	_, _, raw = h.do(t, h.operator, "GET", "/api/apps/"+id, nil)
	deps = dependenciesOf(t, raw)
	if len(deps) != 1 || deps[0].Shared || deps[0].Instance != "" || deps[0].Note == "" {
		t.Fatalf("temporal's dependencies: %+v", deps)
	}
	_ = json.Unmarshal([]byte(raw), &m)
	if d := m["dependencies"].([]any)[0].(map[string]any); d["shared"] != false {
		t.Errorf("shared:false must be in the JSON: %v", d)
	}

	// Ghost: the shared MySQL.
	id = h.createApp(t, "blog", "ghost")
	_, _, raw = h.do(t, h.operator, "GET", "/api/apps/"+id, nil)
	if deps = dependenciesOf(t, raw); len(deps) != 1 || !deps[0].Shared || deps[0].Instance != "mysql" {
		t.Fatalf("ghost's dependencies: %+v", deps)
	}

	// Immich's database is its own recipe: never shared, no note.
	id = h.createApp(t, "photos", "immich")
	_, _, raw = h.do(t, h.operator, "GET", "/api/apps/"+id, nil)
	for _, d := range dependenciesOf(t, raw) {
		if d.Shared || d.Note != "" {
			t.Errorf("immich's %s: %+v", d.As, d)
		}
	}
}

// An app recorded before shared databases keeps an instance of its own.
func TestAppDependenciesLegacy(t *testing.T) {
	h := newAppsHarness(t)
	at := time.Now().UTC()
	old := App{ID: "0123456789abcdef0123456789abcdef", Name: "old", Recipe: "umami", RecipeVersion: "x", RecipeRevision: 1,
		RecipeSHA256: "x", Namespace: "app-old", Size: "small", State: "running", CreatedAt: at, UpdatedAt: at}
	if err := h.g.store.InsertApp(old, "key"); err != nil {
		t.Fatal(err)
	}
	a, err := h.g.GetApp(context.Background(), old.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Dependencies) != 1 || a.Dependencies[0].Shared || a.Dependencies[0].Note != legacyDependencyNote {
		t.Fatalf("legacy dependencies: %+v", a.Dependencies)
	}
	list, _ := h.g.ListApps(context.Background())
	if len(list) != 1 || len(list[0].Dependencies) != 1 || list[0].Dependencies[0].Shared {
		t.Fatalf("list: %+v", list)
	}
}
