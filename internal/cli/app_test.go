package cli

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

type fakeAppAPI struct {
	url, key   string
	created    []gateway.AppInput
	queued     []gateway.InstallInput
	apps       []gateway.App
	upgraded   []gateway.AppUpgradeInput
	upgradeErr error
	installs   []gateway.InstallRequest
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

func (f *fakeAppAPI) UpgradeApp(ctx context.Context, id string, in gateway.AppUpgradeInput) (gateway.AppUpgrade, error) {
	f.upgraded = append(f.upgraded, in)
	if f.upgradeErr != nil {
		return gateway.AppUpgrade{}, f.upgradeErr
	}
	a := f.apps[0]
	return gateway.AppUpgrade{App: a, Request: gateway.InstallRequest{ID: "req2"}, Strategy: "recreate", BackupRequired: true,
		From:  gateway.AppRevision{Version: "2.5.13", Revision: 1},
		To:    gateway.AppRevision{Version: "2.5.14", Revision: 1},
		Notes: "Read the release notes first."}, nil
}

func (f *fakeAppAPI) ListInstalls(ctx context.Context, limit int) ([]gateway.InstallRequest, error) {
	return f.installs, nil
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

func TestAppListSaysWhetherARemovedAppKeptItsData(t *testing.T) {
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	f := useFakeAppAPI(t)
	f.apps = []gateway.App{
		{ID: testAppID, Name: "status", Recipe: "uptime-kuma", RecipeVersion: "2.5.13", Size: "small", State: "removed", DataKept: true},
		{ID: "f" + testAppID[1:], Name: "old", Recipe: "uptime-kuma", RecipeVersion: "2.5.13", Size: "small", State: "removed"},
	}
	code, out, _ := run(t, "app", "list", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "removed, data kept") || !strings.Contains(out, "removed, no data kept") {
		t.Fatalf("list %d:\n%s", code, out)
	}
}

func TestAppInstallUseKeptData(t *testing.T) {
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	f := useFakeAppAPI(t)
	f.apps = []gateway.App{
		{ID: testAppID, Name: "status", Recipe: "uptime-kuma", RecipeVersion: "2.5.13", Size: "medium", State: "removed", DataKept: true},
		{ID: "f" + testAppID[1:], Name: "old", Recipe: "uptime-kuma", State: "removed"},
		{ID: "e" + testAppID[1:], Name: "web", Recipe: "uptime-kuma", State: "running"},
	}
	code, out, errOut := run(t, "app", "install", "uptime-kuma", "--name", "status", "--use-kept-data", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	// The removed app's own record is installed again: nothing new is
	// recorded, so its volumes, settings and size are the ones it had.
	if len(f.created) != 0 || len(f.queued) != 1 || f.queued[0].Action != "add" || f.queued[0].App != testAppID || f.queued[0].Kind != "recipe" {
		t.Fatalf("created %+v queued %+v", f.created, f.queued)
	}
	if !strings.Contains(out, "Queued the install of status (uptime-kuma 2.5.13, medium) over its kept data") {
		t.Fatalf("out %q", out)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"uptime-kuma", "--name", "status", "--size", "large"}, "leave out --set and --size"},
		{[]string{"open-webui", "--name", "status"}, "hatchyard app install uptime-kuma --name status --use-kept-data"},
		{[]string{"uptime-kuma", "--name", "old"}, "removed with its data"},
		{[]string{"uptime-kuma", "--name", "web"}, "is running, not removed"},
		{[]string{"uptime-kuma", "--name", "nope"}, "no app named nope"},
	} {
		f.queued = nil
		args := append(append([]string{"app", "install"}, c.args...), "--use-kept-data", "--config-dir", dir)
		if code, _, errOut := run(t, args...); code == 0 || !strings.Contains(errOut, c.want) || len(f.queued) != 0 {
			t.Errorf("%v: exit %d: %s", c.args, code, errOut)
		}
	}
}

func TestAppUpgrade(t *testing.T) {
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	f := useFakeAppAPI(t)
	f.apps = []gateway.App{{ID: testAppID, Name: "status", Recipe: "uptime-kuma", RecipeVersion: "2.5.13", RecipeRevision: 1, State: "running"}}
	code, out, errOut := run(t, "app", "upgrade", "status", "--to", "2.5.14", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if len(f.upgraded) != 1 || f.upgraded[0].To != "2.5.14" || f.upgraded[0].RequestedBy != "cli" {
		t.Fatalf("upgraded %+v", f.upgraded)
	}
	for _, want := range []string{
		"from version 2.5.13 revision 1 to version 2.5.14 revision 1 as request req2",
		"the app stops, then starts on the new version",
		"backs up status, with the apps it requires, before it changes anything. If that backup fails, the upgrade stops",
		"Upgrade notes: Read the release notes first.",
		"stays recorded on version 2.5.13 revision 1",
		"hatchyard app list",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the output does not say %q:\n%s", want, out)
		}
	}
	assertNoKey(t, out, errOut)

	// --wait says how it went, with what the agent wrote.
	saved := appWaitPoll
	appWaitPoll = time.Millisecond
	t.Cleanup(func() { appWaitPoll = saved })
	f.installs = []gateway.InstallRequest{{ID: "req2", State: "done", Message: "Backed up status.\nstatus now runs version 2.5.14 revision 1."}}
	code, out, errOut = run(t, "app", "upgrade", "status", "--wait", "1m", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "The upgrade is done") || !strings.Contains(out, "Backed up status.") {
		t.Fatalf("wait done: %d %q %q", code, out, errOut)
	}
	f.installs = []gateway.InstallRequest{{ID: "req2", State: "failed", Message: "nothing was changed, because the backup taken first failed"}}
	code, _, errOut = run(t, "app", "upgrade", "status", "--wait", "1m", "--config-dir", dir)
	if code == 0 || !strings.Contains(errOut, "stays recorded on version 2.5.13 revision 1") || !strings.Contains(errOut, "backup taken first failed") {
		t.Fatalf("wait failed: %d %q", code, errOut)
	}

	// The gateway's refusal is shown as it is.
	f.upgradeErr = errors.New("app status already runs uptime-kuma version 2.5.13 revision 1, the newest this Hatchyard carries")
	if code, _, errOut := run(t, "app", "upgrade", "status", "--config-dir", dir); code == 0 || !strings.Contains(errOut, "the newest this Hatchyard carries") {
		t.Fatalf("refused: %d %q", code, errOut)
	}
	if code, _, errOut := run(t, "app", "upgrade", "nope", "--config-dir", dir); code == 0 || !strings.Contains(errOut, "no app named nope") {
		t.Fatalf("unknown app: %d %q", code, errOut)
	}
	if code, _, _ := run(t, "app", "upgrade", "--config-dir", dir); code != 2 {
		t.Fatalf("no name: %d", code)
	}
}
