package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/backup"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

// fakeWaker is a gateway whose sleeping apps run again after `after`
// looks once woken.
type fakeWaker struct {
	mu    sync.Mutex
	apps  map[string]gateway.App
	woken []string
	after int
	looks int
	fail  string // the state a woken app ends in instead of running
}

func (f *fakeWaker) App(_ context.Context, id string) (gateway.App, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.apps[id]
	if slices.Contains(f.woken, id) && a.State == "sleeping" {
		f.looks++
		if f.looks > f.after {
			a.State = "running"
			if f.fail != "" {
				a.State, a.Message = f.fail, "it crashed"
			}
			f.apps[id] = a
		}
	}
	return a, nil
}

func (f *fakeWaker) WakeApp(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.woken = append(f.woken, id)
	return nil
}

func (f *fakeWaker) ListApps(context.Context) ([]gateway.App, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []gateway.App
	for _, a := range f.apps {
		out = append(out, a)
	}
	return out, nil
}
func (f *fakeWaker) ListBundles(context.Context) ([]gateway.Bundle, error)     { return nil, nil }
func (f *fakeWaker) ReportBackups(context.Context, gateway.BackupStatus) error { return nil }
func (f *fakeWaker) PutBackupKey(context.Context, gateway.BackupKey) error     { return nil }

func fastWake(t *testing.T) {
	t.Helper()
	oldT, oldP := wakeTimeout, wakePoll
	wakeTimeout, wakePoll = time.Second, time.Millisecond
	t.Cleanup(func() { wakeTimeout, wakePoll = oldT, oldP })
}

func TestWakeApp(t *testing.T) {
	fastWake(t)
	ctx := context.Background()
	var lines []string
	log := func(s string) { lines = append(lines, s) }

	f := &fakeWaker{apps: map[string]gateway.App{"a1": {ID: "a1", Name: "chat", State: "running"}}}
	if err := wakeApp(ctx, f, "a1", log); err != nil || len(f.woken) != 0 {
		t.Fatalf("a running app: %v %v", err, f.woken)
	}
	f = &fakeWaker{apps: map[string]gateway.App{"a1": {ID: "a1", Name: "chat", State: "sleeping"}}, after: 3}
	if err := wakeApp(ctx, f, "a1", log); err != nil || len(f.woken) != 1 || f.apps["a1"].State != "running" {
		t.Fatalf("a sleeping app: %v %v %+v", err, f.woken, f.apps["a1"])
	}
	f = &fakeWaker{apps: map[string]gateway.App{"a1": {ID: "a1", Name: "chat", State: "sleeping"}}, fail: "failed"}
	if err := wakeApp(ctx, f, "a1", log); err == nil || !strings.Contains(err.Error(), "it crashed") {
		t.Fatalf("a wake that failed: %v", err)
	}
	f = &fakeWaker{apps: map[string]gateway.App{"a1": {ID: "a1", Name: "chat", State: "sleeping"}}, after: 1 << 30}
	if err := wakeApp(ctx, f, "a1", log); err == nil || !strings.Contains(err.Error(), "did not start") {
		t.Fatalf("a wake that never ends: %v", err)
	}
}

func TestItemApp(t *testing.T) {
	for in, want := range map[string]string{"app:abc": "abc", "app:abc/db": "abc", "gateway": "", "gitea": ""} {
		if got := itemApp(in); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

// A backup round skips the dump of a sleeping app nobody used since its
// last good backup, and starts one that was used.
func TestSleepAwareRound(t *testing.T) {
	fastWake(t)
	ctx := context.Background()
	last := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	f := &fakeWaker{apps: map[string]gateway.App{
		"idle": {ID: "idle", Name: "notes", State: "sleeping", LastRequest: last.Add(-time.Hour)},
		"used": {ID: "used", Name: "chat", State: "sleeping", LastRequest: last.Add(time.Hour)},
		"up":   {ID: "up", Name: "wiki", State: "running"},
	}}
	var lines []string
	env := &backupEnv{gw: f, runner: &backup.Runner{}}
	env.sleepAwareRound(func(s string) { lines = append(lines, s) })
	hook := func(id string) backup.Item { return backup.Item{ID: id, Title: id, Kind: backup.KindHook} }
	if !env.runner.Before(ctx, hook("app:idle/db"), last) {
		t.Fatal("an unchanged sleeping app was dumped")
	}
	if env.runner.Before(ctx, backup.Item{ID: "app:idle", Kind: backup.KindFiles}, last) {
		t.Fatal("a files item was skipped")
	}
	if env.runner.Before(ctx, hook("app:idle"), time.Time{}) {
		t.Fatal("an app never backed up was skipped")
	}
	if env.runner.Before(ctx, hook("app:used"), last) {
		t.Fatal("a used sleeping app was skipped")
	}
	if env.runner.Before(ctx, hook("app:up"), last) || env.runner.Before(ctx, hook("gateway"), last) {
		t.Fatal("a running app or the gateway was skipped")
	}
	if strings.Join(f.woken, ",") != "idle,used" {
		t.Fatalf("woken %v", f.woken)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "Skipped app:idle/db: notes sleeps") {
		t.Fatalf("log %q", lines)
	}
}

// A backup round never starts a stopped app: its files and a dump from
// the shared database instance go as usual, a dump in its own pod is
// skipped.
func TestSleepAwareRoundStoppedApp(t *testing.T) {
	ctx := context.Background()
	stoppedAt := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	f := &fakeWaker{apps: map[string]gateway.App{
		"off": {ID: "off", Name: "crm", State: "stopped", StoppedAt: stoppedAt},
	}}
	var lines []string
	env := &backupEnv{gw: f, runner: &backup.Runner{}}
	env.sleepAwareRound(func(s string) { lines = append(lines, s) })
	own := backup.Item{ID: "app:off/db", Title: "crm (db)", Namespace: "app-crm", Kind: backup.KindHook}
	if !env.runner.Before(ctx, own, stoppedAt.Add(-time.Hour)) || !env.runner.Before(ctx, own, stoppedAt.Add(time.Hour)) {
		t.Fatal("a stopped app's own dump was not skipped")
	}
	if env.runner.Before(ctx, backup.Item{ID: "app:off/db", Namespace: shareddb.Namespace, Kind: backup.KindHook}, stoppedAt) {
		t.Fatal("a dump from the shared instance was skipped")
	}
	if env.runner.Before(ctx, backup.Item{ID: "app:off", Namespace: "app-crm", Kind: backup.KindFiles}, stoppedAt) {
		t.Fatal("a files item was skipped")
	}
	if len(f.woken) != 0 {
		t.Fatalf("a stopped app was started: %v", f.woken)
	}
	log := strings.Join(lines, "\n")
	if !strings.Contains(log, "crm is stopped, and its database dump needs it running") || !strings.Contains(log, "its last backup is from after it stopped") {
		t.Fatalf("log %q", lines)
	}
}

// restoreCluster records scales; a pod is there once the item is scaled
// up. Every other method panics (it is not called).
type restoreCluster struct {
	backup.Cluster
	scales []string
	up     bool
}

func (c *restoreCluster) ScaleDown(_ context.Context, ns, sel string) (map[string]int32, error) {
	c.scales = append(c.scales, "down "+ns+" "+sel)
	return map[string]int32{"Deployment/crm-d-db": 0}, nil
}

func (c *restoreCluster) ScaleTo(_ context.Context, ns string, r map[string]int32) error {
	c.scales = append(c.scales, fmt.Sprintf("to %s %v", ns, r))
	c.up = r["Deployment/crm-d-db"] > 0
	return nil
}

func (c *restoreCluster) PodFor(context.Context, string, string) (string, error) {
	if !c.up {
		return "", errors.New("no pod is running and ready")
	}
	return "crm-d-db-0", nil
}

// A restore of a stopped app's own database starts that database for the
// restore only and stops it after, unless the app was started meanwhile;
// nothing is started for a files item, a shared database, or an app that
// runs; and nothing at all without a request (by hand).
func TestStartStoppedFor(t *testing.T) {
	fastWake(t)
	ctx := context.Background()
	f := &fakeWaker{apps: map[string]gateway.App{
		"off": {ID: "off", Name: "crm", State: "stopped"},
		"up":  {ID: "up", Name: "wiki", State: "running"},
	}}
	c := &restoreCluster{}
	env := &backupEnv{gw: f, runner: &backup.Runner{Cluster: c}, held: true}
	var lines []string
	log := func(s string) { lines = append(lines, s) }
	for _, it := range []backup.Item{
		{ID: "app:off", Namespace: "app-crm", Kind: backup.KindFiles},
		{ID: "app:off/db", Namespace: shareddb.Namespace, Kind: backup.KindHook},
		{ID: "app:up/db", Namespace: "app-wiki", Kind: backup.KindHook},
	} {
		done, started, err := env.startStoppedFor(ctx, it, "the restore", log)
		if err != nil || started {
			t.Fatal(started, err)
		}
		done()
	}
	if len(c.scales) != 0 {
		t.Fatalf("started for nothing: %v", c.scales)
	}
	own := backup.Item{ID: "app:off/db", Title: "crm (db)", Namespace: "app-crm", Selector: "app=crm-d-db", Kind: backup.KindHook}
	byHand := &backupEnv{gw: f, runner: &backup.Runner{Cluster: c}}
	var refused *errStoppedByHand
	if _, _, err := byHand.startStoppedFor(ctx, own, "the restore", log); !errors.As(err, &refused) || !strings.Contains(err.Error(), "from the console") || len(c.scales) != 0 {
		t.Fatalf("by hand: %v %v", err, c.scales)
	}
	done, started, err := env.startStoppedFor(ctx, own, "the restore", log)
	if err != nil || !started {
		t.Fatal(started, err)
	}
	if !c.up {
		t.Fatalf("not started for the restore: %v", c.scales)
	}
	done()
	want := []string{"down app-crm app=crm-d-db", "to app-crm map[Deployment/crm-d-db:1]", "to app-crm map[Deployment/crm-d-db:0]"}
	if !slices.Equal(c.scales, want) || c.up {
		t.Fatalf("scales %v, want %v", c.scales, want)
	}
	if len(f.woken) != 0 {
		t.Fatalf("the app was woken: %v", f.woken)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "crm is stopped; starting crm (db) for the restore only.") {
		t.Fatalf("log %q", lines)
	}

	// Started by a person meanwhile: left running.
	c.scales = nil
	done, _, err = env.startStoppedFor(ctx, own, "the restore", log)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	a := f.apps["off"]
	a.State = "starting"
	f.apps["off"] = a
	f.mu.Unlock()
	done()
	if want := []string{"down app-crm app=crm-d-db", "to app-crm map[Deployment/crm-d-db:1]"}; !slices.Equal(c.scales, want) || !c.up {
		t.Fatalf("scales %v, want %v", c.scales, want)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "crm is starting now, so crm (db) is left running.") {
		t.Fatalf("log %q", lines)
	}
}
