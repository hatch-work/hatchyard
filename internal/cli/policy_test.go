package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/config"
)

func TestPolicyApplyReappliesPolicyUsersAndRestarts(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{
		"gitea":   {Version: "1.22.6", Revision: 3},
		"jenkins": {Version: "x", Revision: 1, Set: map[string]string{"a": "b"}},
	})
	if err := os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte("scans:\n  block_on: high\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := run(t, "policy", "apply", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "Applied the policy to: jenkins\n") {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	if got := strings.Join(f.ops.calls, ","); got != "add jenkins,restart jenkins" {
		t.Fatalf("calls %s", got)
	}
	if len(f.ops.healthChecks) != 1 || f.ops.healthChecks[0] != "jenkins after restart jenkins" {
		t.Fatalf("health %v", f.ops.healthChecks)
	}
	if f.ops.in.Policy.Scans.BlockOn != "high" {
		t.Fatalf("installer policy %+v", f.ops.in.Policy)
	}
	rec := loadBundles(t, dir)["jenkins"]
	if rec.Set["a"] != "b" || rec.Rendered == "" {
		t.Fatalf("record %+v", rec)
	}
}

func TestPolicyApplyNoUsers(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"gitea": {Version: "1.22.6", Revision: 3}})
	code, out, _ := run(t, "policy", "apply", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "No installed tool uses the policy.") || len(f.ops.calls) != 0 {
		t.Fatalf("exit %d stdout %q calls %v", code, out, f.ops.calls)
	}
}

func TestPolicyApplyBadFileStops(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"jenkins": {Version: "x", Revision: 1}})
	if err := os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte("scans:\n  block_on: sometimes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := run(t, "policy", "apply", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "policy.yaml: scans.block_on must be critical, high or none (found \"sometimes\")") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if len(f.ops.calls) != 0 || f.connected {
		t.Fatalf("a bad policy touched the cluster: %v", f.ops.calls)
	}
}

func TestPolicyApplyWaitsForTheLock(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"jenkins": {Version: "x", Revision: 1}})
	if err := os.WriteFile(filepath.Join(dir, lockFile), []byte("pid 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := run(t, "policy", "apply", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "another hatchyard command is already running") || len(f.ops.calls) != 0 {
		t.Fatalf("exit %d stderr %q calls %v", code, errOut, f.ops.calls)
	}
}

func TestUpgradeReappliesWhenRenderChanged(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"gitea": {Version: "1.22.6", Revision: 3, Rendered: "old"}})
	code, out, errOut := run(t, "upgrade", "gitea", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "gitea: its settings changed; applying them.") {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	if strings.Join(f.ops.calls, ",") != "add gitea" {
		t.Fatalf("calls %v", f.ops.calls)
	}
	if got := loadBundles(t, dir)["gitea"].Rendered; got != fakeRender(bundles.Target{}) {
		t.Fatalf("stored hash %q", got)
	}
	// Run again: the stored hash now matches.
	f.ops.calls = nil
	code, out, _ = run(t, "upgrade", "gitea", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "already up to date") || len(f.ops.calls) != 0 {
		t.Fatalf("second run: exit %d out %q calls %v", code, out, f.ops.calls)
	}
}

func TestUpgradeUpToDateWhenRenderSame(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"gitea": {Version: "1.22.6", Revision: 3, Rendered: fakeRender(bundles.Target{})}})
	code, out, errOut := run(t, "upgrade", "gitea", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "gitea is already up to date") {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	if len(f.ops.calls) != 0 || f.connected {
		t.Fatalf("touched the cluster: %v", f.ops.calls)
	}
}

func TestUpgradeDecidesUnderTheLock(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"gitea": {Version: "1.22.6", Revision: 3, Rendered: fakeRender(bundles.Target{})}})
	if err := os.WriteFile(filepath.Join(dir, lockFile), []byte("pid 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := run(t, "upgrade", "gitea", "--config-dir", dir)
	if code != 1 || strings.Contains(out, "up to date") || !strings.Contains(errOut, "already running") || len(f.ops.calls) != 0 {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
}

func TestPolicyApplyKeepsWhatAnotherCommandRecorded(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"jenkins": {Version: "x", Revision: 1}})
	// A second command records gitea after this one read the install (the
	// gateway client is made at the end of openInstall) and before it takes
	// the lock.
	saved := installDeps.newGateway
	installDeps.newGateway = func(url, key string) gatewayAPI {
		in, err := config.LoadInstall(dir)
		if err != nil {
			t.Fatal(err)
		}
		in.Bundles["gitea"] = config.Installed{Version: "1.22.6", Revision: 2}
		if err := config.SaveInstall(dir, in); err != nil {
			t.Fatal(err)
		}
		return saved(url, key)
	}
	code, out, errOut := run(t, "policy", "apply", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	_ = f
	if _, ok := loadBundles(t, dir)["gitea"]; !ok {
		t.Fatalf("the record another command saved was dropped: %v", loadBundles(t, dir))
	}
}

// recordOtherBundle makes a second command record gitea after this one read
// the install (the gateway client is made at the end of openInstall) and
// before it takes the lock.
func recordOtherBundle(t *testing.T, dir string) {
	t.Helper()
	saved := installDeps.newGateway
	installDeps.newGateway = func(url, key string) gatewayAPI {
		in, err := config.LoadInstall(dir)
		if err != nil {
			t.Fatal(err)
		}
		in.Bundles["gitea"] = config.Installed{Version: "1.22.6", Revision: 2}
		if err := config.SaveInstall(dir, in); err != nil {
			t.Fatal(err)
		}
		return saved(url, key)
	}
}

func TestAddKeepsWhatAnotherCommandRecorded(t *testing.T) {
	installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	recordOtherBundle(t, dir)
	code, out, errOut := run(t, "add", "jenkins", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	got := loadBundles(t, dir)
	if _, ok := got["gitea"]; !ok {
		t.Fatalf("the record another command saved was dropped: %v", got)
	}
	if _, ok := got["jenkins"]; !ok {
		t.Fatalf("jenkins was not recorded: %v", got)
	}
}

func TestRemoveKeepsWhatAnotherCommandRecorded(t *testing.T) {
	installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"jenkins": {Version: "x", Revision: 1}})
	recordOtherBundle(t, dir)
	code, out, errOut := run(t, "remove", "jenkins", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	got := loadBundles(t, dir)
	if _, ok := got["gitea"]; !ok {
		t.Fatalf("the record another command saved was dropped: %v", got)
	}
	if _, ok := got["jenkins"]; ok {
		t.Fatalf("jenkins is still recorded: %v", got)
	}
}
