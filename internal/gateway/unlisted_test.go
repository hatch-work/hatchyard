package gateway

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

// An unlisted recipe (the console's test page, canary) is left out of the
// recipe list an AI reads, but installs by its exact name over the API.
func TestUnlistedRecipeInstallsByNameOnly(t *testing.T) {
	h := newAppsHarness(t)
	if r, ok := h.g.recipes["canary"]; !ok || !r.Unlisted() {
		t.Fatal("the test needs the shipped unlisted recipe canary")
	}
	if names := h.g.RecipeNames(); slices.Contains(names, "canary") || !slices.Contains(names, "uptime-kuma") {
		t.Fatalf("RecipeNames = %v", names)
	}
	read := appsSession(t, h, "apps:read")
	if text, isErr := callText(t, read, "apps.list", map[string]any{}); isErr || strings.Contains(text, "canary") || !strings.Contains(text, "uptime-kuma") {
		t.Fatalf("apps.list: %s", text)
	}
	// A wrong name's refusal lists what there is, without it.
	if code, _, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "x", "recipe": "nope"}); code != http.StatusBadRequest || strings.Contains(raw, "canary") {
		t.Fatalf("unknown recipe: %d %s", code, raw)
	}

	id := h.createApp(t, "check", "canary")
	if code, m, raw := h.do(t, h.operator, "GET", "/api/apps/"+id, nil); code != http.StatusOK || m["recipe"] != "canary" {
		t.Fatalf("get: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "add", "app": id}); code != http.StatusCreated {
		t.Fatalf("queue the install: %d %s", code, raw)
	}
}
