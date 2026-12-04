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

	// A failed app can be queued for removal.
	c := h.createApp(t, "third", "uptime-kuma")
	status(c, map[string]any{"state": "failed"})
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "remove", "app": c}); code != http.StatusCreated {
		t.Fatalf("remove a failed app: %d %s", code, raw)
	}
}

func TestAppsAreCapped(t *testing.T) {
	h := newAppsHarness(t)
	for i := 0; i < MaxApps; i++ {
		h.createApp(t, fmt.Sprintf("app%d", i), "uptime-kuma")
	}
	code, _, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "onemore", "recipe": "uptime-kuma"})
	if code != http.StatusConflict || !strings.Contains(raw, "the most it may hold") {
		t.Fatalf("app %d: %d %s", MaxApps+1, code, raw)
	}
}
