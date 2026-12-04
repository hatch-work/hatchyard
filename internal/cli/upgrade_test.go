package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
)

func TestUpgradeNoop(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"gitea": {Version: "1.22.6", Revision: 2}})
	code, out, errOut := run(t, "upgrade", "gitea", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "gitea is already up to date") {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	if len(f.ops.calls) != 0 || f.connected {
		t.Fatalf("an up-to-date bundle touched the cluster: %v", f.ops.calls)
	}
}

func TestUpgradeNewerRevision(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"gitea": {Version: "1.21.0", Revision: 0}})
	code, out, errOut := run(t, "upgrade", "gitea", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "gitea upgraded to 1.22.6 (revision 2)") {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	if strings.Join(f.ops.calls, ",") != "add gitea" {
		t.Fatalf("calls %v", f.ops.calls)
	}
	if got := loadBundles(t, dir)["gitea"]; got.Version != "1.22.6" || got.Revision != 2 {
		t.Fatalf("record %+v", got)
	}
}

func TestUpgradeNotInstalled(t *testing.T) {
	installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	code, _, errOut := run(t, "upgrade", "gitea", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "gitea is not installed. Install it with: hatchyard add gitea") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
}

func TestUpgradeGateway(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstallClass(t, dir, "nginx", map[string]config.Installed{
		"gitea":  {Version: "1.21.0", Revision: 0},
		"argocd": {Version: "3.1.0", Revision: 1},
	})
	policy := []byte("scans:\n  block_on: high\n")
	if err := os.WriteFile(filepath.Join(dir, "policy.yaml"), policy, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := run(t, "upgrade", "--gateway-image", "ghcr.io/hatch-work/hatchyard:v9.9.9", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	o := f.gatewayOpts
	if f.ensureCalls != 1 || o.Domain != "example.com" || o.Image != "ghcr.io/hatch-work/hatchyard:v9.9.9" ||
		o.IngressClass != "nginx" || string(o.Policy) != string(policy) {
		t.Fatalf("gateway opts %+v (%d calls)", o, f.ensureCalls)
	}
	if f.waitedFor != "https://yard.example.com" {
		t.Fatalf("waited for %q", f.waitedFor)
	}
	if !strings.Contains(out, "run: hatchyard upgrade gitea") || strings.Contains(out, "upgrade argocd") {
		t.Fatalf("stdout %q", out)
	}
	if len(f.ops.calls) != 0 {
		t.Fatalf("upgrade without a name changed bundles: %v", f.ops.calls)
	}
}

func TestUpgradeGatewayDevBuildNeedsImage(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	saved := Version
	Version = "dev"
	t.Cleanup(func() { Version = saved })
	code, _, errOut := run(t, "upgrade", "--config-dir", dir)
	if code != 2 || !strings.Contains(errOut, "--gateway-image") || f.ensureCalls != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
}

func TestUpgradeGatewayNeverPrintsKey(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	f.ensureKey = fakeOperatorKey
	f.created = true
	code, out, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 1 {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	assertNoKey(t, out, errOut)
	if !strings.Contains(errOut, "not expected") {
		t.Fatalf("stderr does not say this was unexpected: %q", errOut)
	}
	if f.waitedFor != "" {
		t.Fatal("went on after an unexpected new key")
	}
}

func TestUpgradeGatewayOldConfigUsesTraefik(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	code, _, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 0 || f.gatewayOpts.IngressClass != "traefik" {
		t.Fatalf("exit %d class %q stderr %q", code, f.gatewayOpts.IngressClass, errOut)
	}
}

func TestUpgradeReleasesLockOnFailure(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	f.ensureErr = errors.New("the cluster said no")
	code, _, _ := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 1 || fileExists(filepath.Join(dir, "hatchyard.lock")) {
		t.Fatalf("exit %d; lock left behind: %v", code, fileExists(filepath.Join(dir, "hatchyard.lock")))
	}
}

// writeInstallK3s is writeInstall for a box that hatchyard up put on k3s.
func writeInstallK3s(t *testing.T, dir string) {
	t.Helper()
	writeInstall(t, dir, nil)
	in, err := config.LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	in.Kubeconfig = cluster.K3sKubeconfig
	if err := config.SaveInstall(dir, in); err != nil {
		t.Fatal(err)
	}
}

func TestUpgradeGatewayRefreshesTraefikOnK3s(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstallK3s(t, dir)
	code, _, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if strings.Join(f.order, ",") != "traefik,ensureGateway" || len(f.traefikMail) != 1 || f.traefikMail[0] != "me@example.com" {
		t.Fatalf("order %v, emails %v", f.order, f.traefikMail)
	}
	if !strings.Contains(errOut, "Refreshing HTTPS settings in Traefik") {
		t.Fatalf("stderr %q", errOut)
	}
}

func TestUpgradeGatewaySkipsTraefikWithKubeconfig(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	code, _, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 0 || len(f.traefikMail) != 0 {
		t.Fatalf("exit %d, traefik calls %v, stderr %q", code, f.traefikMail, errOut)
	}
}

func TestUpgradeGatewayTraefikFailureStops(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstallK3s(t, dir)
	f.traefikErr = errors.New("Traefik did not finish restarting.")
	code, _, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "Fix this, then run again: hatchyard upgrade") || f.ensureCalls != 0 {
		t.Fatalf("exit %d, ensure calls %d, stderr %q", code, f.ensureCalls, errOut)
	}
	if fileExists(filepath.Join(dir, "hatchyard.lock")) {
		t.Fatal("lock left behind")
	}
}
