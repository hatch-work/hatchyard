package engine

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	recipesfs "github.com/hatch-work/hatchyard/recipes"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// liveGateway is the engine's gateway over a real in-process gateway, as
// the agent's.
type liveGateway struct{ g *gateway.Gateway }

func (l *liveGateway) App(ctx context.Context, id string) (gateway.App, error) {
	return l.g.GetApp(ctx, id)
}
func (l *liveGateway) AppSecrets(ctx context.Context, id string) (gateway.AppSecrets, error) {
	return l.g.AppSecretsFor(ctx, gateway.AgentKeyName, id)
}
func (l *liveGateway) PutAppGenerated(ctx context.Context, id, name string, v []byte) error {
	return l.g.PutAppGenerated(ctx, gateway.AgentKeyName, id, name, v)
}
func (l *liveGateway) PutAppOutput(ctx context.Context, id, name string, v []byte) error {
	return l.g.PutAppOutput(ctx, gateway.AgentKeyName, id, name, v)
}
func (l *liveGateway) ReportApp(ctx context.Context, id string, st gateway.AppStatus) (gateway.App, error) {
	return l.g.ReportApp(ctx, gateway.AgentKeyName, id, st)
}

// box is a gateway and the engine of the agent beside it.
type box struct {
	t     *testing.T
	st    *store.Store
	sec   *gateway.Secrets
	gw    *liveGateway
	e     *Engine
	c     *fakeCluster
	snaps *fakeSnapshots
	logs  *strings.Builder
}

func newBox(t *testing.T) *box {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "gw.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sec, err := gateway.NewSecrets(st, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	b := &box{t: t, st: st, sec: sec, gw: &liveGateway{}, c: &fakeCluster{ready: true}, snaps: &fakeSnapshots{taken: true}, logs: &strings.Builder{}}
	b.e = &Engine{Cluster: b.c, Gateway: b.gw, Domain: "example.com", Snapshots: b.snaps,
		Log:  func(s string) { b.logs.WriteString(s + "\n") },
		Poll: time.Millisecond, Progress: time.Millisecond, MaxWait: 200 * time.Millisecond}
	b.carry(recipesfs.FS)
	return b
}

// carry restarts the gateway and the agent with fsys as the catalog built
// into both, as updating Hatchyard on the box does.
func (b *box) carry(fsys fs.FS) {
	b.t.Helper()
	g, err := gateway.New(b.st, gateway.Options{Secrets: b.sec, RecipeFS: fsys, Domain: "example.com"})
	if err != nil {
		b.t.Fatal(err)
	}
	b.gw.g, b.e.Recipes = g, fsys
}

// run takes the queued request q as the agent does, runs it and reports
// its end.
func (b *box) run(q gateway.InstallRequest) error {
	b.t.Helper()
	ctx := context.Background()
	req, ok, err := b.gw.g.NextInstall(ctx, gateway.AgentKeyName, time.Second)
	if err != nil || !ok || req.ID != q.ID {
		b.t.Fatalf("next request: %+v %v %v", req, ok, err)
	}
	_, runErr := b.e.Run(ctx, req)
	u := gateway.InstallUpdate{State: "done"}
	if runErr != nil {
		u = gateway.InstallUpdate{State: "failed", Message: runErr.Error()}
	}
	if _, err := b.gw.g.ReportInstall(ctx, gateway.AgentKeyName, req.ID, u); err != nil {
		b.t.Fatal(err)
	}
	return runErr
}

func (b *box) app(id string) gateway.App {
	b.t.Helper()
	a, err := b.gw.g.GetApp(context.Background(), id)
	if err != nil {
		b.t.Fatal(err)
	}
	return a
}

var revisionRe = regexp.MustCompile(`(?m)^revision: \d+$`)

// withRevision is the shipped catalog with recipe name at revision rev.
func withRevision(t *testing.T, name string, rev int) fs.FS {
	t.Helper()
	m := fstest.MapFS{}
	err := fs.WalkDir(recipesfs.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(recipesfs.FS, p)
		if err != nil {
			return err
		}
		if p == path.Join(name, recipes.FileName) {
			data = revisionRe.ReplaceAll(data, []byte("revision: "+strconv.Itoa(rev)))
		}
		m[p] = &fstest.MapFile{Data: data, Mode: 0o644}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// Postgres requires a good backup before an upgrade (upgrade.backup).
func TestUpgradeToANewerRevision(t *testing.T) {
	ctx := context.Background()
	b := newBox(t)
	app, err := b.gw.g.CreateApp(ctx, "ops", gateway.AppInput{Name: "db", Recipe: "postgres", Size: "small"})
	if err != nil {
		t.Fatal(err)
	}
	q, err := b.gw.g.QueueInstall(ctx, "ops", gateway.InstallInput{Kind: "recipe", Action: "add", App: app.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.run(q); err != nil {
		t.Fatalf("install: %v", err)
	}
	old := b.app(app.ID)
	if old.State != "running" || !old.Placed {
		t.Fatalf("after install: %+v", old)
	}

	// Hatchyard is updated: it carries the next revision.
	b.carry(withRevision(t, "postgres", old.RecipeRevision+1))
	newSHA, _ := recipes.Digest(b.e.Recipes, "postgres")

	// The plain upgrade the console queued before cannot run, and says
	// what to do.
	q, err = b.gw.g.QueueInstall(ctx, "ops", gateway.InstallInput{Kind: "recipe", Action: "upgrade", App: app.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.run(q); err == nil || !strings.Contains(err.Error(), "hatchyard app upgrade db") {
		t.Fatalf("plain upgrade on the old record: %v", err)
	}
	b.snaps.reasons = nil

	// The backup that must succeed fails: nothing changes.
	b.snaps.err = errors.New("the bucket is gone")
	u, err := b.gw.g.UpgradeApp(ctx, "ops", app.ID, gateway.AppUpgradeInput{})
	if err != nil {
		t.Fatal(err)
	}
	if !u.BackupRequired || u.Strategy != "recreate" {
		t.Fatalf("answer: %+v", u)
	}
	applies := len(b.c.applies)
	if err := b.run(u.Request); err == nil || !strings.Contains(err.Error(), "backup taken first failed") {
		t.Fatalf("upgrade after a failed backup: %v", err)
	}
	if a := b.app(app.ID); a.RecipeSHA256 != old.RecipeSHA256 || a.UpgradeTo != nil || len(b.c.applies) != applies {
		t.Fatalf("after the refused backup: %+v, %d applies", a, len(b.c.applies)-applies)
	}

	// The new revision does not become ready: the record stays.
	b.snaps.err = nil
	b.c.ready = false
	u, err = b.gw.g.UpgradeApp(ctx, "ops", app.ID, gateway.AppUpgradeInput{})
	if err != nil {
		t.Fatal(err)
	}
	err = b.run(u.Request)
	if err == nil || !strings.Contains(err.Error(), "stays recorded on version") {
		t.Fatalf("failed upgrade: %v", err)
	}
	if a := b.app(app.ID); a.RecipeSHA256 != old.RecipeSHA256 || a.RecipeRevision != old.RecipeRevision || a.UpgradeTo != nil || a.State != "failed" {
		t.Fatalf("after the failed upgrade: %+v", a)
	}

	// It works: backed up first, then the record moves.
	b.c.ready = true
	b.snaps.reasons = nil
	u, err = b.gw.g.UpgradeApp(ctx, "ops", app.ID, gateway.AppUpgradeInput{To: old.RecipeVersion, SHA256: newSHA})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.run(u.Request); err != nil {
		t.Fatalf("upgrade: %v\n%s", err, b.logs)
	}
	a := b.app(app.ID)
	if a.RecipeSHA256 != newSHA || a.RecipeRevision != old.RecipeRevision+1 || a.UpgradeTo != nil || a.State != "running" {
		t.Fatalf("after the upgrade: %+v", a)
	}
	if len(b.snaps.reasons) != 1 || b.snaps.reasons[0] != "pre-upgrade" {
		t.Fatalf("backups: %v", b.snaps.reasons)
	}
	if !strings.Contains(b.logs.String(), "now runs version") || !strings.Contains(b.logs.String(), "Backed up db") {
		t.Fatalf("logs:\n%s", b.logs)
	}
	// A plain redeploy now works on the new record.
	q, _ = b.gw.g.QueueInstall(ctx, "ops", gateway.InstallInput{Kind: "recipe", Action: "upgrade", App: app.ID})
	if err := b.run(q); err != nil {
		t.Fatalf("redeploy after the upgrade: %v", err)
	}
}

func TestUpgradeTargetChecks(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	app.RecipeRevision = 1
	to := &gateway.AppRevision{Version: app.RecipeVersion, Revision: 2, SHA256: strings.Repeat("b", 64)}
	req := request("upgrade", app)
	req.RecipeSHA256 = to.SHA256

	// No open upgrade on the record: stale.
	if _, err := upgradeTarget(req, app); err == nil || !strings.Contains(err.Error(), "queue the upgrade again") {
		t.Fatalf("no open upgrade: %v", err)
	}
	app.UpgradeTo = to
	got, err := upgradeTarget(req, app)
	if err != nil || got.RecipeSHA256 != to.SHA256 || got.RecipeRevision != 2 || got.UpgradeTo != nil {
		t.Fatalf("target: %+v %v", got, err)
	}
	// Only an upgrade request may name another revision.
	add := req
	add.Action = "add"
	if _, err := upgradeTarget(add, app); err == nil {
		t.Fatal("an add request named another revision")
	}
	// Never back to an older one, even if the record says so.
	app.UpgradeTo = &gateway.AppRevision{Version: app.RecipeVersion, Revision: 0, SHA256: to.SHA256}
	if _, err := upgradeTarget(req, app); err == nil || !strings.Contains(err.Error(), "not newer") {
		t.Fatalf("older target: %v", err)
	}

	// The engine loads the target only when the box carries those bytes.
	app.UpgradeTo = to
	h := newHarness(t, app)
	if _, err := h.e.Run(context.Background(), req); err == nil || !strings.Contains(err.Error(), "not the one") || len(h.c.applies) != 0 {
		t.Fatalf("a target this box does not carry: %v", err)
	}
	if len(h.g.reports) != 0 {
		t.Fatalf("reports: %+v", h.g.reports)
	}
}
