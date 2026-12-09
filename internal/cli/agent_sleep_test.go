package cli

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/backup"
	"github.com/hatch-work/hatchyard/internal/gateway"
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
