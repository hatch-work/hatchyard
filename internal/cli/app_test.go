package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

type fakeAppAPI struct {
	url, key string
	created  []gateway.AppInput
	queued   []gateway.InstallInput
	apps     []gateway.App
}

func (f *fakeAppAPI) CreateApp(ctx context.Context, in gateway.AppInput) (gateway.App, error) {
	f.created = append(f.created, in)
	return gateway.App{ID: testAppID, Name: in.Name, Recipe: in.Recipe, RecipeVersion: "2.5.13", Size: in.Size}, nil
}

func (f *fakeAppAPI) ListApps(ctx context.Context) ([]gateway.App, error) { return f.apps, nil }

func (f *fakeAppAPI) QueueInstall(ctx context.Context, in gateway.InstallInput) (gateway.InstallRequest, error) {
	f.queued = append(f.queued, in)
	return gateway.InstallRequest{ID: "req1"}, nil
}

func useFakeAppAPI(t *testing.T) *fakeAppAPI {
	t.Helper()
	f := &fakeAppAPI{}
	saved := newAppAPI
	t.Cleanup(func() { newAppAPI = saved })
	newAppAPI = func(url, key string) appAPI { f.url, f.key = url, key; return f }
	return f
}

func TestAppInstallRecordsThenQueues(t *testing.T) {
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	f := useFakeAppAPI(t)
	code, out, errOut := run(t, "app", "install", "uptime-kuma", "--name", "status", "--size", "medium", "--set", "a=b", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if f.url != "https://yard.example.com" || f.key != fakeOperatorKey {
		t.Fatalf("talked to %s", f.url)
	}
	if len(f.created) != 1 || f.created[0].Name != "status" || f.created[0].Size != "medium" || f.created[0].Config["a"] != "b" {
		t.Fatalf("created %+v", f.created)
	}
	if len(f.queued) != 1 || f.queued[0].Kind != "recipe" || f.queued[0].Action != "add" || f.queued[0].App != testAppID {
		t.Fatalf("queued %+v", f.queued)
	}
	if !strings.Contains(out, "Queued the install of status") {
		t.Fatalf("out %q", out)
	}
	assertNoKey(t, out, errOut)
}

func TestAppListAndRemove(t *testing.T) {
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	f := useFakeAppAPI(t)
	f.apps = []gateway.App{{ID: testAppID, Name: "status", Recipe: "uptime-kuma", RecipeVersion: "2.5.13", Size: "small", State: "running", Hosts: []string{"status.example.com"}}}
	code, out, _ := run(t, "app", "list", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "https://status.example.com") || !strings.Contains(out, "running") {
		t.Fatalf("list %d %q", code, out)
	}
	code, out, errOut := run(t, "app", "remove", "status", "--purge", "--config-dir", dir)
	if code != 0 || len(f.queued) != 1 || f.queued[0].Action != "remove" || !f.queued[0].Purge {
		t.Fatalf("remove %d %q %q %+v", code, out, errOut, f.queued)
	}
	if code, _, errOut := run(t, "app", "remove", "nope", "--config-dir", dir); code == 0 || !strings.Contains(errOut, "no app named nope") {
		t.Fatalf("remove unknown: %d %q", code, errOut)
	}
}
