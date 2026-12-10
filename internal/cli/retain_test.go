package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/config"
)

// up --retain-days saves it in policy.yaml and gives it to the gateway.
func TestUpRetainDays(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	code, _, errOut := run(t, upArgs(dir, "--retain-days", "7")...)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	pol, err := config.LoadPolicy(filepath.Join(dir, "policy.yaml"))
	if err != nil || pol.Audit.RetainDays != 7 {
		t.Fatalf("policy %+v, %v", pol, err)
	}
	gw, err := config.ParsePolicy(f.gatewayOpts.Policy)
	if err != nil || gw.Audit.RetainDays != 7 || len(gw.Scans.Notify) != 1 {
		t.Fatalf("gateway policy %+v, %v", gw, err)
	}
}

// Without the flag, up keeps the default.
func TestUpRetainDaysDefault(t *testing.T) {
	installFakeUp(t)
	dir := t.TempDir()
	if code, _, errOut := run(t, upArgs(dir)...); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	pol, err := config.LoadPolicy(filepath.Join(dir, "policy.yaml"))
	if err != nil || pol.Audit.RetainDays != 90 {
		t.Fatalf("policy %+v, %v", pol, err)
	}
}

// A bad value is refused before anything is touched; on an install that
// is already there up points to upgrade.
func TestUpRetainDaysRefused(t *testing.T) {
	f := installFakeUp(t)
	for _, v := range []string{"0", "-2", "3651"} {
		code, _, errOut := run(t, upArgs(t.TempDir(), "--retain-days", v)...)
		if code != 2 || !strings.Contains(errOut, "--retain-days must be a whole number of days from 1 to 3650") {
			t.Fatalf("%s: exit %d; stderr %q", v, code, errOut)
		}
	}
	dir := t.TempDir()
	if err := config.SaveInstall(dir, &config.Install{Domain: "example.com"}); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := run(t, upArgs(dir, "--retain-days", "7")...)
	if code != 2 || !strings.Contains(errOut, "To change how long tool call records are kept, run: hatchyard upgrade --retain-days 7") {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if calls := f.clusterCalls(); len(calls) != 0 {
		t.Fatalf("cluster was touched: %v", calls)
	}
}

// upgrade --retain-days rewrites policy.yaml (keeping the rest), gives the
// gateway the new policy, and says plainly when records will be moved to the archive.
func TestUpgradeRetainDaysLowered(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	policy := "# hosted\nscans:\n    block_on: high\naudit:\n    retain_days: 90\n"
	if err := os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := run(t, "upgrade", "--retain-days", "7", "--gateway-image", "ghcr.io/hatch-work/hatchyard:v9.9.9", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	if !strings.Contains(out, "Tool call records older than 7 days will be moved to the call archive, as usage metadata only, and deleted from the database.\n") {
		t.Fatalf("stdout %q", out)
	}
	saved, err := os.ReadFile(filepath.Join(dir, "policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	pol, err := config.ParsePolicy(saved)
	if err != nil || pol.Audit.RetainDays != 7 || pol.Scans.BlockOn != "high" || !strings.Contains(string(saved), "# hosted") {
		t.Fatalf("saved %q: %+v, %v", saved, pol, err)
	}
	if string(f.gatewayOpts.Policy) != string(saved) || f.ensureCalls != 1 {
		t.Fatalf("gateway policy %q (%d calls)", f.gatewayOpts.Policy, f.ensureCalls)
	}
}

// Raising it, or giving the value it already has, deletes nothing and
// says nothing about deleting; a policy file that is not there yet is
// made.
func TestUpgradeRetainDaysRaisedOrSame(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	code, out, errOut := run(t, "upgrade", "--retain-days", "90", "--gateway-image", "ghcr.io/hatch-work/hatchyard:v9.9.9", "--config-dir", dir)
	if code != 0 || strings.Contains(out, "call archive") {
		t.Fatalf("same: exit %d stdout %q stderr %q", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "policy.yaml")); !os.IsNotExist(err) {
		t.Fatalf("the same value wrote the policy: %v", err)
	}
	code, out, errOut = run(t, "upgrade", "--retain-days", "365", "--gateway-image", "ghcr.io/hatch-work/hatchyard:v9.9.9", "--config-dir", dir)
	if code != 0 || strings.Contains(out, "call archive") {
		t.Fatalf("raised: exit %d stdout %q stderr %q", code, out, errOut)
	}
	pol, err := config.LoadPolicy(filepath.Join(dir, "policy.yaml"))
	if err != nil || pol.Audit.RetainDays != 365 {
		t.Fatalf("policy %+v, %v", pol, err)
	}
	gw, err := config.ParsePolicy(f.gatewayOpts.Policy)
	if err != nil || gw.Audit.RetainDays != 365 {
		t.Fatalf("gateway policy %+v, %v", gw, err)
	}
}

// --retain-days is for the gateway only, and a bad value changes nothing.
func TestUpgradeRetainDaysRefused(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	code, _, errOut := run(t, "upgrade", "gitea", "--retain-days", "7", "--config-dir", dir)
	if code != 2 || !strings.Contains(errOut, "--retain-days is for the gateway") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	code, _, errOut = run(t, "upgrade", "--retain-days", "0", "--config-dir", dir)
	if code != 2 || !strings.Contains(errOut, "from 1 to 3650") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if f.ensureCalls != 0 || f.connected {
		t.Fatal("a refused upgrade touched the cluster")
	}
	if _, err := os.Stat(filepath.Join(dir, "policy.yaml")); !os.IsNotExist(err) {
		t.Fatalf("a refused upgrade wrote the policy: %v", err)
	}
}
