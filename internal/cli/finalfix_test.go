package cli

import (
	"bytes"
	"context"
	"maps"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/config"
)

// I2: purging after a plain remove works, though the bundle is no longer
// recorded. A plain remove of it still says it is not installed.
func TestRemovePurgeAfterPlainRemove(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	code, out, errOut := run(t, "remove", "gitea", "--purge", "--yes", "--config-dir", dir)
	if code != 0 || !f.ops.purge || strings.Join(f.ops.calls, ",") != "remove gitea" {
		t.Fatalf("exit %d purge %v calls %v stderr %q", code, f.ops.purge, f.ops.calls, errOut)
	}
	if !strings.Contains(out, "gitea is removed, with all its data.") {
		t.Fatalf("stdout %q", out)
	}
	if len(loadBundles(t, dir)) != 0 {
		t.Fatal("remove recorded something")
	}

	f.ops.calls = nil
	code, _, errOut = run(t, "remove", "gitea", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "gitea is not installed.") || len(f.ops.calls) != 0 {
		t.Fatalf("plain: exit %d stderr %q calls %v", code, errOut, f.ops.calls)
	}
	code, _, errOut = run(t, "remove", "nope", "--purge", "--yes", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, `There is no bundle called "nope"`) || len(f.ops.calls) != 0 {
		t.Fatalf("unknown: exit %d stderr %q calls %v", code, errOut, f.ops.calls)
	}
}

// I3: add merges new --set values over the saved ones and saves them.
func TestAddMergesSavedSet(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{
		"gitea": {Version: "1.22.6", Revision: 1, Set: map[string]string{"title": "Old", "keep": "k"}},
	})
	code, _, errOut := run(t, "add", "gitea", "--config-dir", dir, "--set", "title=New", "--set", "extra=e")
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	want := map[string]string{"title": "New", "keep": "k", "extra": "e"}
	if !maps.Equal(f.ops.target.Set, want) {
		t.Fatalf("target set %v, want %v", f.ops.target.Set, want)
	}
	if got := loadBundles(t, dir)["gitea"].Set; !maps.Equal(got, want) {
		t.Fatalf("saved set %v, want %v", got, want)
	}
	// Without --set, add keeps using the saved values.
	code, _, _ = run(t, "add", "gitea", "--config-dir", dir)
	if code != 0 || !maps.Equal(f.ops.target.Set, want) {
		t.Fatalf("rerun: exit %d set %v", code, f.ops.target.Set)
	}
}

// I3: upgrade installs the bundle with its saved --set values.
func TestUpgradeUsesSavedSet(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	set := map[string]string{"title": "Mine"}
	writeInstall(t, dir, map[string]config.Installed{"gitea": {Version: "1.21.0", Revision: 0, Set: set}})
	code, _, errOut := run(t, "upgrade", "gitea", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if !maps.Equal(f.ops.target.Set, set) {
		t.Fatalf("target set %v, want %v", f.ops.target.Set, set)
	}
	if got := loadBundles(t, dir)["gitea"]; got.Revision != 6 || !maps.Equal(got.Set, set) {
		t.Fatalf("record %+v", got)
	}
}

// M1: with a folder other than the default, up says to export it too.
func TestUpPrintsConfigDirExport(t *testing.T) {
	installFakeUp(t)
	dir := t.TempDir()
	code, out, errOut := run(t, upArgs(dir)...)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if !strings.Contains(out, "export HATCHYARD_CONFIG_DIR="+shellWord(dir)+"\n") {
		t.Fatalf("stdout lacks the HATCHYARD_CONFIG_DIR export:\n%s", out)
	}

	var buf bytes.Buffer
	printNextSteps(IO{Stdout: &buf}, systemConfigDir, systemConfigDir+"/operator.key", "https://yard.example.com")
	if strings.Contains(buf.String(), "HATCHYARD_CONFIG_DIR") || strings.Contains(buf.String(), "HATCHYARD_OPERATOR_KEY_FILE") {
		t.Fatalf("the default folder needs no export:\n%s", buf.String())
	}
}

// M4: a recorded bundle whose tools the gateway does not have is flagged.
func TestStatusToolsNotRegistered(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, twoBundles())
	f.gw.registered = []string{"argocd"}
	code, out, errOut := run(t, "status", "--config-dir", dir)
	if code != 1 {
		t.Fatalf("exit %d, want 1; stdout %q stderr %q", code, out, errOut)
	}
	if !strings.Contains(out, "tools not registered yet — run: hatchyard add gitea") {
		t.Fatalf("stdout lacks the note:\n%s", out)
	}
	if strings.Contains(out, "hatchyard add argocd") {
		t.Fatalf("argocd is registered:\n%s", out)
	}
	if strings.Contains(out, "public IP") {
		t.Fatalf("a registration problem got the DNS hint:\n%s", out)
	}
}

// M5: after the first Ctrl-C the handler is stopped, so a second one ends
// the process the usual way.
func TestInstallContextStopsAfterFirstSignal(t *testing.T) {
	saved := notifyContext
	t.Cleanup(func() { notifyContext = saved })
	var stopped atomic.Int32
	var signal context.CancelFunc
	notifyContext = func() (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		signal = cancel // stands in for the first Ctrl-C
		return ctx, func() { stopped.Add(1); cancel() }
	}
	ctx, stop := installContext()
	defer stop()
	if stopped.Load() != 0 {
		t.Fatal("stopped before any signal")
	}
	signal()
	<-ctx.Done()
	deadline := time.Now().Add(5 * time.Second)
	for stopped.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if stopped.Load() == 0 {
		t.Fatal("the signal handler was not stopped after the first signal")
	}
}

// M8: the hint names the bundle's own scopes, without admin, sorted.
func TestAddHintNamesRealScopes(t *testing.T) {
	installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"gitea": {Version: "1.22.6", Revision: 1}})
	for name, grant := range map[string]string{"gitea": "gitea:merge,propose,read,write", "argocd": "argocd:deploy,read"} {
		code, out, errOut := run(t, "add", name, "--config-dir", dir)
		if code != 0 {
			t.Fatalf("%s: exit %d stderr %q", name, code, errOut)
		}
		if !strings.Contains(out, "Give an AI access with: hatchyard keys create --name claude --grant "+grant+"\n") {
			t.Errorf("%s: stdout %q", name, out)
		}
	}
}
