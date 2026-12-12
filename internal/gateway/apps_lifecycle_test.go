package gateway

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestDeleteAppFollowsWhatIsOnTheBox(t *testing.T) {
	h := newAppsHarness(t)
	status := func(id string, body map[string]any) {
		t.Helper()
		if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", body); code != 200 {
			t.Fatalf("status %v: %d %s", body, code, raw)
		}
	}
	del := func(id string) (int, string) {
		code, _, raw := h.do(t, h.operator, "DELETE", "/api/apps/"+id, nil)
		return code, raw
	}

	// Failed before its namespace was made: nothing on the box, so it goes.
	a := h.createApp(t, "early", "uptime-kuma")
	status(a, map[string]any{"state": "installing"})
	status(a, map[string]any{"state": "failed", "message": "the host is taken"})
	if code, raw := del(a); code != http.StatusNoContent {
		t.Fatalf("delete failed-unplaced: %d %s", code, raw)
	}

	// Failed after its namespace was made: remove it first.
	b := h.createApp(t, "late", "uptime-kuma")
	status(b, map[string]any{"state": "installing", "placed": true})
	status(b, map[string]any{"state": "failed"})
	if code, raw := del(b); code != http.StatusConflict || !strings.Contains(raw, "remove it first") {
		t.Fatalf("delete failed-placed: %d %s", code, raw)
	}

	// Removed with kept data: only a purge (by this app's id) lets it go.
	status(b, map[string]any{"state": "removed", "data_kept": true})
	_, m, _ := h.do(t, h.operator, "GET", "/api/apps/"+b, nil)
	if m["data_kept"] != true || m["placed"] != false {
		t.Fatalf("after remove: %v", m)
	}
	if code, raw := del(b); code != http.StatusConflict || !strings.Contains(raw, "purge") {
		t.Fatalf("delete with kept data: %d %s", code, raw)
	}
	status(b, map[string]any{"state": "removed", "purged": true})
	if code, raw := del(b); code != http.StatusNoContent {
		t.Fatalf("delete after purge: %d %s", code, raw)
	}

	// An app removed with its data kept is purged later by a remove with
	// purge: over the API, and with apps.remove over MCP. Nothing else
	// deletes its data.
	d := h.createApp(t, "keeper", "uptime-kuma")
	status(d, map[string]any{"state": "installing", "placed": true})
	status(d, map[string]any{"state": "removed", "data_kept": true})
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "remove", "app": d, "purge": true}); code != http.StatusCreated || !strings.Contains(raw, `"purge":true`) {
		t.Fatalf("purge a removed app with kept data: %d %s", code, raw)
	}

	// A failed app can be queued for removal.
	c := h.createApp(t, "third", "uptime-kuma")
	status(c, map[string]any{"state": "failed"})
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "remove", "app": c}); code != http.StatusCreated {
		t.Fatalf("remove a failed app: %d %s", code, raw)
	}
}

// A new app may not take the name of a removed app whose data is kept
// (it would never get that data anyway): the refusal says why and how to
// free the name. The same app installed again keeps its data.
func TestKeptDataHoldsTheName(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "status", "uptime-kuma")
	for _, st := range []map[string]any{{"state": "installing", "placed": true}, {"state": "removed", "data_kept": true}} {
		if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", st); code != http.StatusOK {
			t.Fatalf("status %v: %d %s", st, code, raw)
		}
	}
	code, _, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "status", "recipe": "open-webui", "size": "small"})
	if code != http.StatusConflict || !strings.Contains(raw, "its data is kept") || !strings.Contains(raw, "remove status again with purge") {
		t.Fatalf("create over kept data: %d %s", code, raw)
	}
	// It names the command that installs the app again over its data,
	// and the request that command sends.
	if !strings.Contains(raw, "hatchyard app install uptime-kuma --name status --use-kept-data") || !strings.Contains(raw, `\"action\":\"add\",\"app\":\"`+id+`\"`) {
		t.Fatalf("create over kept data does not say how to install it again: %s", raw)
	}
	deploy := appsSession(t, h, "apps:deploy")
	text, isErr := callText(t, deploy, "apps.install", map[string]any{"recipe": "open-webui", "name": "status"})
	if !isErr || !strings.Contains(text, "its data is kept") || !strings.Contains(text, "purge") || !strings.Contains(text, "call apps.install with recipe uptime-kuma and name status") {
		t.Fatalf("apps.install over kept data: %s", text)
	}
	// The API's way, as the refusal says: the removed app installed again.
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "add", "app": id}); code != http.StatusCreated {
		t.Fatalf("install over kept data: %d %s", code, raw)
	}
}

func TestAppsAreCapped(t *testing.T) {
	h := newAppsHarness(t)
	// The ceiling is no plan limit, only a guard against runaway installs.
	if got := h.g.maxApps(); got != DefaultMaxApps || DefaultMaxApps != 200 {
		t.Fatalf("the default ceiling is %d (DefaultMaxApps %d), want 200", got, DefaultMaxApps)
	}
	// An operator may set another (HATCHYARD_MAX_APPS); a small one keeps
	// the test quick.
	const ceiling = 4
	h.g.opts.MaxApps = ceiling
	for i := 0; i < ceiling; i++ {
		h.createApp(t, fmt.Sprintf("app%d", i), "uptime-kuma")
	}
	code, _, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "onemore", "recipe": "uptime-kuma"})
	want := "This workspace has reached its limit of 4 apps, which guards against runaway installs. An operator can raise it."
	if code != http.StatusConflict || !strings.Contains(raw, want) {
		t.Fatalf("app %d: %d %s", ceiling+1, code, raw)
	}
}
