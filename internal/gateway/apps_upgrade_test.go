package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	recipesfs "github.com/hatch-work/hatchyard/recipes"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

func TestCheckUpgradeRules(t *testing.T) {
	const shaA, shaB = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	app := func(v string, rev int, sha string) App {
		return App{Name: "status", Recipe: "uptime-kuma", RecipeVersion: v, RecipeRevision: rev, RecipeSHA256: sha}
	}
	to := AppRevision{Version: "2.5.13", Revision: 2, SHA256: shaB}
	cases := []struct {
		name string
		app  App
		to   AppRevision
		in   AppUpgradeInput
		want string // "" accepts; otherwise a piece of the refusal
		code int
	}{
		{"a newer revision", app("2.5.13", 1, shaA), to, AppUpgradeInput{}, "", 0},
		{"a newer patch version", app("2.5.12", 5, shaA), to, AppUpgradeInput{}, "", 0},
		{"a newer major version", app("1.0", 9, shaA), to, AppUpgradeInput{}, "", 0},
		{"versions that are not numbers but differ", app("latest", 1, shaA), AppRevision{Version: "stable", Revision: 1, SHA256: shaB}, AppUpgradeInput{}, "", 0},
		{"the expected version and digest", app("2.5.13", 1, shaA), to, AppUpgradeInput{To: "2.5.13", SHA256: strings.ToUpper(shaB)}, "", 0},
		{"the same version written another way", app("2.5", 1, shaA), AppRevision{Version: "2.5.0", Revision: 2, SHA256: shaB}, AppUpgradeInput{To: "v2.5"}, "", 0},

		{"equal", app("2.5.13", 2, shaB), to, AppUpgradeInput{}, "already runs", http.StatusConflict},
		{"equal, written another way", app("2.5.13.0", 2, shaB), AppRevision{Version: "2.5.13.0", Revision: 2, SHA256: shaB}, AppUpgradeInput{}, "already runs", http.StatusConflict},
		{"tampered: same version and revision, other bytes", app("2.5.13", 2, shaA), to, AppUpgradeInput{}, "other contents", http.StatusConflict},
		{"an older revision", app("2.5.13", 3, shaA), to, AppUpgradeInput{}, "does not move an app back", http.StatusConflict},
		{"an older version", app("3.0.0", 1, shaA), to, AppUpgradeInput{}, "does not move an app back", http.StatusConflict},
		{"a foreign recipe (other bytes than the shipped one)", app("2.5.13", 1, shaA), to, AppUpgradeInput{SHA256: shaA}, "not the uptime-kuma recipe built into this Hatchyard", http.StatusConflict},
		{"a digest that is not one", app("2.5.13", 1, shaA), to, AppUpgradeInput{SHA256: "../../etc"}, "64 hex characters", http.StatusBadRequest},
		{"a version this gateway does not carry", app("2.5.13", 1, shaA), to, AppUpgradeInput{To: "2.6.0"}, "carries uptime-kuma version 2.5.13", http.StatusConflict},
		{"a template install", App{Name: "site", Template: "static-site"}, to, AppUpgradeInput{}, "template install", http.StatusBadRequest},
	}
	for _, c := range cases {
		err := checkUpgrade(c.app, c.to, c.in)
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: refused: %v", c.name, err)
			}
			continue
		}
		var qe *queueError
		if err == nil || !strings.Contains(err.Error(), c.want) || !errors.As(err, &qe) || qe.status != c.code {
			t.Errorf("%s: got %v, want %d with %q", c.name, err, c.code, c.want)
		}
	}
}

var revisionLine = regexp.MustCompile(`(?m)^revision: \d+$`)

// bumped is the shipped catalog with recipe name at revision rev.
func bumped(t *testing.T, name string, rev int) fs.FS {
	t.Helper()
	m := fstest.MapFS{}
	err := fs.WalkDir(recipesfs.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(recipesfs.FS, p)
		if err != nil {
			return err
		}
		if p == path.Join(name, recipes.FileName) {
			b = revisionLine.ReplaceAll(b, []byte("revision: "+strconv.Itoa(rev)))
		}
		m[p] = &fstest.MapFile{Data: b, Mode: 0o644}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// carry makes the gateway carry fsys as its built-in catalog, as a newer
// Hatchyard would.
func carry(t *testing.T, g *Gateway, fsys fs.FS) {
	t.Helper()
	all, err := recipes.LoadAll(fsys, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	g.recipeFS, g.recipes = fsys, all
}

// installed records uptime-kuma as app status and reports it running.
func (h appsHarness) installed(t *testing.T) string {
	t.Helper()
	id := h.createApp(t, "status", "uptime-kuma")
	if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", AppStatus{State: "running", Hosts: []string{"status.example.com"}}); code != 200 {
		t.Fatalf("report running: %d %s", code, raw)
	}
	return id
}

// take hands the next queued request to the agent's side.
func (h appsHarness) take(t *testing.T, want string) InstallRequest {
	t.Helper()
	req, ok, err := h.g.NextInstall(context.Background(), AgentKeyName, time.Second)
	if err != nil || !ok || req.ID != want {
		t.Fatalf("next request: %+v %v %v, want %s", req, ok, err, want)
	}
	return req
}

func (h appsHarness) upgrade(t *testing.T, id string, in AppUpgradeInput) (int, AppUpgrade, string) {
	t.Helper()
	code, _, raw := h.do(t, h.operator, "POST", "/api/apps/"+id+"/upgrade", in)
	var u AppUpgrade
	if code == http.StatusAccepted {
		if err := json.Unmarshal([]byte(raw), &u); err != nil {
			t.Fatal(err)
		}
	}
	return code, u, raw
}

func (h appsHarness) audited(t *testing.T, tool string) []Call {
	t.Helper()
	calls, err := h.g.Calls(context.Background(), CallFilter{Tool: tool})
	if err != nil {
		t.Fatal(err)
	}
	return calls
}

func TestUpgradeAppMovesTheRecordOnlyOnSuccess(t *testing.T) {
	h := newAppsHarness(t)
	id := h.installed(t)
	old, _ := h.g.GetApp(context.Background(), id)

	// This Hatchyard carries nothing newer yet.
	if code, _, raw := h.upgrade(t, id, AppUpgradeInput{}); code != http.StatusConflict || !strings.Contains(raw, "already runs") {
		t.Fatalf("upgrade to the same revision: %d %s", code, raw)
	}

	carry(t, h.g, bumped(t, "uptime-kuma", old.RecipeRevision+1))
	newSHA, _ := recipes.Digest(h.g.recipeFS, "uptime-kuma")
	code, u, raw := h.upgrade(t, id, AppUpgradeInput{To: old.RecipeVersion, SHA256: newSHA, RequestedBy: "ana"})
	if code != http.StatusAccepted {
		t.Fatalf("upgrade: %d %s", code, raw)
	}
	if u.From.SHA256 != old.RecipeSHA256 || u.To.SHA256 != newSHA || u.To.Revision != old.RecipeRevision+1 || u.Strategy != "recreate" || u.BackupRequired {
		t.Fatalf("answer: %+v", u)
	}
	// The record stays on what runs, and notes where it is going.
	if u.App.RecipeSHA256 != old.RecipeSHA256 || u.App.UpgradeTo == nil || u.App.UpgradeTo.SHA256 != newSHA {
		t.Fatalf("record while upgrading: %+v", u.App)
	}
	if u.Request.Action != "upgrade" || u.Request.RecipeSHA256 != newSHA || u.Request.Recipe != "uptime-kuma@"+old.RecipeVersion || u.Request.RequestedBy != "ana" {
		t.Fatalf("request: %+v", u.Request)
	}
	// One request at a time: a second upgrade is refused and changes nothing.
	if code, _, raw := h.upgrade(t, id, AppUpgradeInput{}); code != http.StatusConflict || !strings.Contains(raw, "already waiting or running") {
		t.Fatalf("second upgrade: %d %s", code, raw)
	}
	if a, _ := h.g.GetApp(context.Background(), id); a.UpgradeTo == nil || a.UpgradeTo.SHA256 != newSHA {
		t.Fatalf("the refused second upgrade changed the record: %+v", a)
	}
	req := h.take(t, u.Request.ID)
	if req.RecipeSHA256 != newSHA {
		t.Fatalf("the agent got %+v", req)
	}
	// A report naming some other recipe is refused.
	if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", AppStatus{State: "running", RecipeSHA256: strings.Repeat("c", 64)}); code != http.StatusConflict {
		t.Fatalf("report of another recipe: %d %s", code, raw)
	}
	// Installing: nothing moves yet.
	h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", AppStatus{State: "installing", Message: "upgrade started"})
	if a, _ := h.g.GetApp(context.Background(), id); a.RecipeSHA256 != old.RecipeSHA256 || a.UpgradeTo == nil {
		t.Fatalf("record while installing: %+v", a)
	}
	// Success: the record moves.
	if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", AppStatus{State: "running", Message: "ready", RecipeSHA256: newSHA}); code != 200 {
		t.Fatalf("report success: %d %s", code, raw)
	}
	a, _ := h.g.GetApp(context.Background(), id)
	if a.RecipeSHA256 != newSHA || a.RecipeRevision != old.RecipeRevision+1 || a.UpgradeTo != nil || a.State != "running" {
		t.Fatalf("record after success: %+v", a)
	}
	if _, err := h.g.ReportInstall(context.Background(), AgentKeyName, req.ID, InstallUpdate{State: "done"}); err != nil {
		t.Fatal(err)
	}
	if n := len(h.audited(t, "apps.upgrade.done")); n != 1 {
		t.Fatalf("%d apps.upgrade.done entries", n)
	}
	// Newest first: the refused second upgrade, the upgrade, the refused
	// upgrade to the same revision.
	if c := h.audited(t, "apps.upgrade"); len(c) != 3 || c[0].Status != StatusRefused || c[1].Status != StatusOK || !strings.Contains(c[1].ArgsSummary, newSHA) || c[2].Status != StatusRefused {
		t.Fatalf("apps.upgrade entries: %+v", c)
	}

	// Failure: the record stays on the revision that runs.
	carry(t, h.g, bumped(t, "uptime-kuma", old.RecipeRevision+2))
	failSHA, _ := recipes.Digest(h.g.recipeFS, "uptime-kuma")
	code, u, raw = h.upgrade(t, id, AppUpgradeInput{})
	if code != http.StatusAccepted {
		t.Fatalf("second upgrade: %d %s", code, raw)
	}
	req = h.take(t, u.Request.ID)
	h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", AppStatus{State: "failed", Message: "it did not become ready", RecipeSHA256: failSHA})
	a, _ = h.g.GetApp(context.Background(), id)
	if a.RecipeSHA256 != newSHA || a.UpgradeTo != nil || a.State != "failed" {
		t.Fatalf("record after a failed upgrade: %+v", a)
	}
	h.g.ReportInstall(context.Background(), AgentKeyName, req.ID, InstallUpdate{State: "failed", Message: "it did not become ready"})
	if c := h.audited(t, "apps.upgrade.failed"); len(c) != 1 || c[0].Error != "it did not become ready" {
		t.Fatalf("apps.upgrade.failed: %+v", c)
	}

	// An upgrade from failed is allowed (it may be the fix). The request
	// fails before the app reports anything (a backup that had to
	// succeed did not): the record stays.
	_, u, _ = h.upgrade(t, id, AppUpgradeInput{})
	req = h.take(t, u.Request.ID)
	h.g.ReportInstall(context.Background(), AgentKeyName, req.ID, InstallUpdate{State: "failed", Message: "nothing was changed, because the backup taken first failed"})
	if a, _ = h.g.GetApp(context.Background(), id); a.RecipeSHA256 != newSHA || a.UpgradeTo != nil {
		t.Fatalf("record after a refused backup: %+v", a)
	}

	// The request ends done, but the agent never said the app runs the new
	// revision (an agent too old to know upgrades deploys what the record
	// says): the record stays, and the log says why.
	_, u, _ = h.upgrade(t, id, AppUpgradeInput{})
	req = h.take(t, u.Request.ID)
	h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", AppStatus{State: "running", Message: "ready"})
	h.g.ReportInstall(context.Background(), AgentKeyName, req.ID, InstallUpdate{State: "done"})
	if a, _ = h.g.GetApp(context.Background(), id); a.RecipeSHA256 != newSHA || a.UpgradeTo != nil {
		t.Fatalf("record after done without the app's report: %+v", a)
	}
	if c := h.audited(t, "apps.upgrade.failed"); len(c) != 3 || !strings.Contains(c[0].Error, "never said the app runs version") {
		t.Fatalf("apps.upgrade.failed: %+v", c)
	}
	// Then it works.
	_, u, _ = h.upgrade(t, id, AppUpgradeInput{})
	h.take(t, u.Request.ID)
	h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", AppStatus{State: "running", RecipeSHA256: failSHA})
	if a, _ = h.g.GetApp(context.Background(), id); a.RecipeSHA256 != failSHA || a.UpgradeTo != nil {
		t.Fatalf("record after the second try: %+v", a)
	}
}

func TestUpgradeAppRefusals(t *testing.T) {
	h := newAppsHarness(t)
	ctx := context.Background()
	fresh := h.createApp(t, "fresh", "uptime-kuma")
	carry(t, h.g, bumped(t, "uptime-kuma", 9))
	if code, _, raw := h.upgrade(t, fresh, AppUpgradeInput{}); code != http.StatusConflict || !strings.Contains(raw, "not installed yet") {
		t.Fatalf("upgrade of a new app: %d %s", code, raw)
	}
	if code, _, _ := h.upgrade(t, strings.Repeat("0", 32), AppUpgradeInput{}); code != http.StatusNotFound {
		t.Fatalf("unknown app: %d", code)
	}
	if code, _, _ := h.upgrade(t, "../x", AppUpgradeInput{}); code != http.StatusNotFound && code != http.StatusBadRequest {
		t.Fatalf("bad id: %d", code)
	}
	// Only operator keys.
	if code, _, _ := h.do(t, h.reader, "POST", "/api/apps/"+fresh+"/upgrade", AppUpgradeInput{}); code != http.StatusForbidden {
		t.Fatalf("reader: %d", code)
	}
	if code, _, _ := h.do(t, h.agent, "POST", "/api/apps/"+fresh+"/upgrade", AppUpgradeInput{}); code == http.StatusAccepted {
		t.Fatalf("the agent key queued an upgrade")
	}
	// A recipe no longer built in.
	a, _ := h.g.GetApp(ctx, fresh)
	delete(h.g.recipes, "uptime-kuma")
	if _, err := h.g.UpgradeApp(ctx, "ops", a.ID, AppUpgradeInput{}); err == nil || !strings.Contains(err.Error(), "no longer in the catalog") {
		t.Fatalf("recipe gone: %v", err)
	}
	if c := h.audited(t, "apps.upgrade"); len(c) == 0 || c[0].Status != StatusRefused {
		t.Fatalf("a refusal is not audited: %+v", c)
	}
}

// An app whose recipe was taken out of the catalog stays listed, with a
// note, and removable; changes that need its recipe are refused plainly.
func TestAppNotInCatalog(t *testing.T) {
	h := newAppsHarness(t)
	ctx := context.Background()
	id := h.createApp(t, "flows", "uptime-kuma")
	delete(h.g.recipes, "uptime-kuma")

	code, _, raw := h.do(t, h.operator, "GET", "/api/apps", nil)
	if code != 200 || !strings.Contains(raw, `"flows"`) || !strings.Contains(raw, `"not_in_catalog":true`) {
		t.Fatalf("list: %d %s", code, raw)
	}
	a, err := h.g.GetApp(ctx, id)
	if err != nil || !a.NotInCatalog {
		t.Fatalf("get: %+v %v", a, err)
	}
	if a, err := h.g.AppByName(ctx, "flows"); err != nil || !a.NotInCatalog {
		t.Fatalf("by name: %+v %v", a, err)
	}
	// Install again, upgrade and publish need the recipe.
	for _, action := range []string{"add", "upgrade", "publish"} {
		code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": action, "app": id})
		if code == http.StatusCreated || !strings.Contains(raw, "no longer in the catalog") || !strings.Contains(raw, "remove it or keep it") {
			t.Fatalf("%s: %d %s", action, code, raw)
		}
	}
	// Removing it is queued.
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "remove", "app": id}); code != http.StatusCreated {
		t.Fatalf("remove: %d %s", code, raw)
	}
}
