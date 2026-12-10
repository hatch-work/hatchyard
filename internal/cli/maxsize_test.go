package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/config"
)

// up --max-size saves it in policy.yaml and gives it to the gateway;
// without it, the policy says nothing about sizes (every size).
func TestUpMaxSize(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	if code, _, errOut := run(t, upArgs(dir, "--max-size", "small", "--retain-days", "7")...); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	pol, err := config.LoadPolicy(filepath.Join(dir, "policy.yaml"))
	if err != nil || pol.MaxSize() != "small" || pol.Audit.RetainDays != 7 {
		t.Fatalf("policy %+v, %v", pol, err)
	}
	gw, err := config.ParsePolicy(f.gatewayOpts.Policy)
	if err != nil || gw.MaxSize() != "small" {
		t.Fatalf("gateway policy %+v, %v", gw, err)
	}

	dir = t.TempDir()
	if code, _, errOut := run(t, upArgs(dir)...); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "policy.yaml"))
	if pol, err := config.ParsePolicy(b); err != nil || pol.MaxSize() != "large" || strings.Contains(string(b), "max_size") {
		t.Fatalf("default policy %q: %v", b, err)
	}
}

// A bad size is refused before anything is touched; on an install that is
// already there up points to upgrade.
func TestUpMaxSizeRefused(t *testing.T) {
	f := installFakeUp(t)
	for _, v := range []string{"", "huge", "Small"} {
		code, _, errOut := run(t, upArgs(t.TempDir(), "--max-size", v)...)
		if code != 2 || !strings.Contains(errOut, "--max-size must be small, medium or large") {
			t.Fatalf("%q: exit %d; stderr %q", v, code, errOut)
		}
	}
	dir := t.TempDir()
	if err := config.SaveInstall(dir, &config.Install{Domain: "example.com"}); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := run(t, upArgs(dir, "--max-size", "medium")...)
	if code != 2 || !strings.Contains(errOut, "run: hatchyard upgrade --max-size medium") {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if calls := f.clusterCalls(); len(calls) != 0 {
		t.Fatalf("cluster was touched: %v", calls)
	}
}

// upgrade --max-size rewrites policy.yaml keeping the rest, gives the
// gateway the new policy, and says that bigger apps keep running.
func TestUpgradeMaxSize(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	policy := "# hosted\naudit:\n    retain_days: 7\n"
	if err := os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := run(t, "upgrade", "--max-size", "small", "--gateway-image", "ghcr.io/hatch-work/hatchyard:v9.9.9", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	if !strings.Contains(out, "Apps already bigger than small keep running at their size") || strings.Contains(out, "will be deleted") {
		t.Fatalf("stdout %q", out)
	}
	saved, _ := os.ReadFile(filepath.Join(dir, "policy.yaml"))
	pol, err := config.ParsePolicy(saved)
	if err != nil || pol.MaxSize() != "small" || pol.Audit.RetainDays != 7 || !strings.Contains(string(saved), "# hosted") {
		t.Fatalf("saved %q: %+v, %v", saved, pol, err)
	}
	if string(f.gatewayOpts.Policy) != string(saved) || f.ensureCalls != 1 {
		t.Fatalf("gateway policy %q (%d calls)", f.gatewayOpts.Policy, f.ensureCalls)
	}
	// large on a server that had small: raised, and nothing said about
	// bigger apps.
	code, out, errOut = run(t, "upgrade", "--max-size", "large", "--gateway-image", "ghcr.io/hatch-work/hatchyard:v9.9.9", "--config-dir", dir)
	if code != 0 || strings.Contains(out, "keep running") {
		t.Fatalf("raised: exit %d stdout %q stderr %q", code, out, errOut)
	}
	if pol, err := config.LoadPolicy(filepath.Join(dir, "policy.yaml")); err != nil || pol.MaxSize() != "large" {
		t.Fatalf("policy %+v, %v", pol, err)
	}
}

// large on a server with no policy file is what it has already: nothing
// is written.
func TestUpgradeMaxSizeSame(t *testing.T) {
	installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	code, out, errOut := run(t, "upgrade", "--max-size", "large", "--gateway-image", "ghcr.io/hatch-work/hatchyard:v9.9.9", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "policy.yaml")); !os.IsNotExist(err) {
		t.Fatalf("the same value wrote the policy: %v", err)
	}
}

// --max-size is for the gateway only, and a bad value changes nothing.
func TestUpgradeMaxSizeRefused(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	code, _, errOut := run(t, "upgrade", "gitea", "--max-size", "small", "--config-dir", dir)
	if code != 2 || !strings.Contains(errOut, "--max-size is for the gateway") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	code, _, errOut = run(t, "upgrade", "--max-size", "tiny", "--config-dir", dir)
	if code != 2 || !strings.Contains(errOut, "small, medium or large") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if f.ensureCalls != 0 || f.connected {
		t.Fatal("a refused upgrade touched the cluster")
	}
	if _, err := os.Stat(filepath.Join(dir, "policy.yaml")); !os.IsNotExist(err) {
		t.Fatalf("a refused upgrade wrote the policy: %v", err)
	}
}
