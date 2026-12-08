package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"testing/fstest"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

func TestAppOnAWithdrawnRevisionSaysSo(t *testing.T) {
	h := newAppsHarness(t)
	id := h.installed(t)
	old, _ := h.g.GetApp(context.Background(), id)
	if old.Withdrawn != nil {
		t.Fatalf("a fresh install is withdrawn: %+v", old.Withdrawn)
	}

	// A newer Hatchyard ships the next revision and withdraws the one the
	// app runs.
	fsys := bumped(t, "uptime-kuma", old.RecipeRevision+1).(fstest.MapFS)
	fsys["uptime-kuma/"+recipes.WithdrawnFile] = &fstest.MapFile{Data: []byte("withdrawn:\n  - version: \"" + old.RecipeVersion + "\"\n    revision: " + strconv.Itoa(old.RecipeRevision) +
		"\n    date: 2026-12-08\n    reason: The upstream release was compromised.\n    action: Rotate the keys this app could read.\n")}
	carry(t, h.g, fsys)
	newSHA, _ := recipes.Digest(fsys, "uptime-kuma")

	code, _, raw := h.do(t, h.operator, "GET", "/api/apps/"+id, nil)
	var a App
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &a) != nil {
		t.Fatalf("get: %d %s", code, raw)
	}
	want := AppWithdrawn{Version: old.RecipeVersion, Revision: old.RecipeRevision, Date: "2026-12-08",
		Reason: "The upstream release was compromised.", Action: "Rotate the keys this app could read.",
		UpgradeTo: AppRevision{Version: old.RecipeVersion, Revision: old.RecipeRevision + 1, SHA256: newSHA}}
	if a.Withdrawn == nil || *a.Withdrawn != want {
		t.Fatalf("withdrawn %+v, want %+v", a.Withdrawn, want)
	}
	// The mark changes nothing about the record: it runs the same digest.
	if a.RecipeSHA256 != old.RecipeSHA256 {
		t.Fatal("the record's digest changed")
	}
	apps, _ := h.g.ListApps(context.Background())
	if len(apps) != 1 || apps[0].Withdrawn == nil {
		t.Fatalf("list: %+v", apps)
	}

	// The upgrade it names is the way off it.
	code, u, raw := h.upgrade(t, id, AppUpgradeInput{To: want.UpgradeTo.Version, SHA256: want.UpgradeTo.SHA256})
	if code != http.StatusAccepted {
		t.Fatalf("upgrade: %d %s", code, raw)
	}
	h.take(t, u.Request.ID)
	if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", AppStatus{State: "running", RecipeSHA256: newSHA}); code != 200 {
		t.Fatalf("report: %d %s", code, raw)
	}
	if a, _ := h.g.GetApp(context.Background(), id); a.Withdrawn != nil || a.RecipeSHA256 != newSHA {
		t.Fatalf("after the upgrade: %+v", a)
	}
}
