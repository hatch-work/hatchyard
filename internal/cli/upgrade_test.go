package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

func TestUpgradeNoop(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"gitea": {Version: "1.22.6", Revision: 6, Rendered: fakeRender(bundles.Target{})}})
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
	if code != 0 || !strings.Contains(out, "gitea upgraded to 1.22.6 (revision 6)") {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	if strings.Join(f.ops.calls, ",") != "add gitea" {
		t.Fatalf("calls %v", f.ops.calls)
	}
	if got := loadBundles(t, dir)["gitea"]; got.Version != "1.22.6" || got.Revision != 6 {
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
		"argocd": {Version: "3.1.0", Revision: 7},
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
	if !strings.Contains(errOut, "Gateway image: ghcr.io/hatch-work/hatchyard:v9.9.9\n") {
		t.Fatalf("stderr does not name the gateway image: %q", errOut)
	}
	if f.waitedFor != "https://yard.example.com" {
		t.Fatalf("waited for %q", f.waitedFor)
	}
	// The platform upgrade then upgrades the building block with a newer
	// version, and leaves the current one alone.
	if !strings.Contains(out, "gitea upgraded to 1.22.6 (revision 6)") || strings.Contains(out, "argocd upgraded") {
		t.Fatalf("stdout %q", out)
	}
	if strings.Join(f.ops.calls, ",") != "add gitea" {
		t.Fatalf("building block upgrades: %v", f.ops.calls)
	}
	if got := loadBundles(t, dir)["gitea"]; got.Version != "1.22.6" || got.Revision != 6 {
		t.Fatalf("record %+v", got)
	}
}

// readBlockReport reads what the last platform upgrade did to the
// building blocks.
func readBlockReport(t *testing.T, dir string) []gateway.BlockUpgrade {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, blockUpgradeFile))
	if err != nil {
		t.Fatal(err)
	}
	var list []gateway.BlockUpgrade
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	return list
}

// The platform upgrade upgrades each building block with a newer version,
// one at a time, a block after the ones it requires. A block that fails
// is reported and keeps its version; the others go on and the upgrade
// still succeeds. Run again, it upgrades only what is still behind.
func TestUpgradeGatewayUpgradesBuildingBlocks(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{
		"jenkins": {Version: "0.0.1", Revision: 1},
		"gitea":   {Version: "1.21.0", Revision: 1},
		"argocd":  {Version: "3.1.0", Revision: 7},
	})
	f.ops.addErrs = map[string]error{"gitea": errors.New("the chart did not install")}
	code, out, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("a failed building block failed the platform upgrade: exit %d stdout %q stderr %q", code, out, errOut)
	}
	if got := strings.Join(f.ops.calls, ","); got != "add gitea,add jenkins" {
		t.Fatalf("order: %s", got)
	}
	if !strings.Contains(out, "but these building blocks were not: gitea") || !strings.Contains(errOut, "Building block gitea was not upgraded: the chart did not install.") {
		t.Fatalf("stdout %q stderr %q", out, errOut)
	}
	rep := readBlockReport(t, dir)
	if len(rep) != 2 || rep[0].Bundle != "gitea" || rep[0].State != "failed" || rep[0].From != "1.21.0 revision 1" || rep[0].To != "1.22.6 revision 6" ||
		!strings.Contains(rep[0].Message, "hatchyard upgrade gitea") || rep[1].Bundle != "jenkins" || rep[1].State != "upgraded" || rep[1].Message != "" {
		t.Fatalf("report %+v", rep)
	}
	if got := loadBundles(t, dir)["gitea"]; got.Version != "1.21.0" {
		t.Fatalf("the failed block's record changed: %+v", got)
	}

	// Again, with the cause fixed: only gitea is still behind.
	f.ops.addErrs, f.ops.calls = nil, nil
	if code, out, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir); code != 0 {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	if got := strings.Join(f.ops.calls, ","); got != "add gitea" {
		t.Fatalf("second run: %s", got)
	}
	if rep := readBlockReport(t, dir); len(rep) != 1 || rep[0].Bundle != "gitea" || rep[0].State != "upgraded" {
		t.Fatalf("second report %+v", rep)
	}

	// And once more: nothing is behind, nothing changes.
	f.ops.calls = nil
	code, out, _ = run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 0 || len(f.ops.calls) != 0 || !strings.Contains(out, "All installed building blocks are up to date.") {
		t.Fatalf("third run: exit %d calls %v stdout %q", code, f.ops.calls, out)
	}
	if rep := readBlockReport(t, dir); len(rep) != 0 {
		t.Fatalf("third report %+v", rep)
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
	if strings.Join(f.order, ",") != "traefik,ensureGateway,cookieGuard" || len(f.traefikMail) != 1 || f.traefikMail[0] != "me@example.com" {
		t.Fatalf("order %v, emails %v", f.order, f.traefikMail)
	}
	if strings.Contains(errOut, "Refreshing HTTPS settings") {
		t.Fatalf("stderr %q: the cluster step says what it did, the caller must not pre-announce it", errOut)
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

// installedAll is gitea, argocd and jenkins at the catalog's revisions.
func installedAll() map[string]config.Installed {
	return map[string]config.Installed{
		"gitea":   {Version: "1.22.6", Revision: 6},
		"argocd":  {Version: "3.1.0", Revision: 3},
		"jenkins": {Version: "2.580.3", Revision: 3, Set: map[string]string{"x": "y"}},
	}
}

func TestUpgradeRotateRefreshesConsumers(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, installedAll())
	code, out, errOut := run(t, "upgrade", "gitea", "--rotate", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	// Up to date, but --rotate runs anyway: gitea first, then its consumers
	// in catalog order, each re-applied, restarted, then checked.
	if got := strings.Join(f.ops.calls, ","); got != "add gitea,add argocd,restart argocd,add jenkins,restart jenkins" {
		t.Fatalf("calls %s", got)
	}
	if got := strings.Join(f.ops.healthChecks, ","); got != "argocd after restart argocd,jenkins after restart jenkins" {
		t.Errorf("health checks %s", got)
	}
	if !f.ops.targets[0].Rotate || f.ops.targets[1].Rotate || f.ops.targets[2].Rotate {
		t.Errorf("want only gitea rotated: %+v", f.ops.targets)
	}
	if f.ops.targets[2].Set["x"] != "y" {
		t.Errorf("jenkins was re-applied without its saved settings: %+v", f.ops.targets[2])
	}
	if !strings.Contains(out, "Refreshed: argocd, jenkins (restarted)") {
		t.Errorf("stdout %q", out)
	}

	// Only installed consumers are refreshed.
	f = installFakes(t)
	dir = t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"gitea": {Version: "1.22.6", Revision: 6}, "argocd": {Version: "3.1.0", Revision: 3}})
	code, out, errOut = run(t, "upgrade", "gitea", "--rotate", "--config-dir", dir)
	if code != 0 || strings.Join(f.ops.calls, ",") != "add gitea,add argocd,restart argocd" || !strings.Contains(out, "Refreshed: argocd (restarted)\n") {
		t.Fatalf("exit %d calls %v stdout %q stderr %q", code, f.ops.calls, out, errOut)
	}
}

func TestUpgradeRotateConsumerFailureNamesTheRest(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, installedAll())
	f.ops.addErrs = map[string]error{"argocd": errors.New("the chart did not install")}
	code, out, errOut := run(t, "upgrade", "gitea", "--rotate", "--config-dir", dir)
	if code != 1 {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	if strings.Join(f.ops.calls, ",") != "add gitea,add argocd" {
		t.Fatalf("went on after argocd failed: %v", f.ops.calls)
	}
	for _, want := range []string{"the chart did not install", "argocd, jenkins",
		"argocd: hatchyard add argocd && kubectl -n argocd rollout restart deployment,statefulset",
		"jenkins: hatchyard add jenkins && kubectl -n jenkins rollout restart deployment,statefulset",
		"hatchyard upgrade gitea --rotate again"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr does not contain %q: %q", want, errOut)
		}
	}

	// A restart that fails counts as a failed refresh, and a consumer that
	// does not answer afterwards too.
	f = installFakes(t)
	dir = t.TempDir()
	writeInstall(t, dir, installedAll())
	f.ops.restartErrs = map[string]error{"jenkins": errors.New("could not restart stateful set jenkins")}
	code, out, errOut = run(t, "upgrade", "gitea", "--rotate", "--config-dir", dir)
	if code != 1 || !strings.Contains(out, "Refreshed: argocd (restarted)") || !strings.Contains(errOut, "jenkins: hatchyard add jenkins") || strings.Contains(errOut, "argocd: hatchyard add") {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	f = installFakes(t)
	dir = t.TempDir()
	writeInstall(t, dir, installedAll())
	f.ops.health["argocd"] = errors.New("argocd does not answer")
	code, _, errOut = run(t, "upgrade", "gitea", "--rotate", "--config-dir", dir)
	if code != 1 || strings.Contains(strings.Join(f.ops.calls, ","), "jenkins") || !strings.Contains(errOut, "argocd does not answer") {
		t.Fatalf("exit %d calls %v stderr %q", code, f.ops.calls, errOut)
	}
}

// The provider fails after its setup step (here: it does not answer): the
// tokens are re-issued already, so the consumers are refreshed, then the
// provider's failure is reported with its command.
func TestUpgradeRotateProviderFailsAfterSetup(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, installedAll())
	f.ops.addErrs = map[string]error{"gitea": &bundles.NotAnsweringError{Bundle: "gitea", Host: "gitea.example.com"}}
	code, out, errOut := run(t, "upgrade", "gitea", "--rotate", "--config-dir", dir)
	if code != 1 {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	if got := strings.Join(f.ops.calls, ","); got != "add gitea,add argocd,restart argocd,add jenkins,restart jenkins" {
		t.Fatalf("calls %s", got)
	}
	if !strings.Contains(out, "Refreshed: argocd, jenkins (restarted)") ||
		!strings.Contains(errOut, "does not answer yet") || !strings.Contains(errOut, "then run: hatchyard add gitea") || !strings.Contains(errOut, "were refreshed") {
		t.Fatalf("stdout %q stderr %q", out, errOut)
	}

	// And a consumer fails too: both are reported.
	f = installFakes(t)
	dir = t.TempDir()
	writeInstall(t, dir, installedAll())
	f.ops.addErrs = map[string]error{
		"gitea":   &bundles.NotAnsweringError{Bundle: "gitea", Host: "gitea.example.com"},
		"jenkins": errors.New("the chart did not install"),
	}
	code, _, errOut = run(t, "upgrade", "gitea", "--rotate", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "then run: hatchyard add gitea.\nAlso, refreshing jenkins failed") || !strings.Contains(errOut, "jenkins: hatchyard add jenkins") || strings.Contains(errOut, "argocd: hatchyard add") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
}

func TestUpgradeRotateArgocdRefused(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, installedAll())
	code, _, errOut := run(t, "upgrade", "argocd", "--rotate", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "argocd's tokens cannot be rotated") || !strings.Contains(errOut, "Nothing was changed") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if len(f.ops.calls) != 0 || f.connected {
		t.Fatalf("touched the cluster: %v", f.ops.calls)
	}
}

// The provider fails in or before its setup step: no new tokens were
// stored, so nothing is refreshed and the message says so.
func TestUpgradeRotateProviderFailureRefreshesNothing(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, installedAll())
	f.ops.addErrs = map[string]error{"gitea": errors.New("the setup job failed")}
	code, _, errOut := run(t, "upgrade", "gitea", "--rotate", "--config-dir", dir)
	if code != 1 || strings.Join(f.ops.calls, ",") != "add gitea" || !strings.Contains(errOut, "the setup job failed") ||
		!strings.Contains(errOut, "nothing was rotated and no tool was refreshed") || !strings.Contains(errOut, "run again: hatchyard upgrade gitea --rotate") {
		t.Fatalf("exit %d calls %v stderr %q", code, f.ops.calls, errOut)
	}
}

func TestUpgradeRotateNoOutputs(t *testing.T) {
	f := installFakes(t)
	saved := catalogFS
	t.Cleanup(func() { catalogFS = saved })
	catalogFS = fstest.MapFS{"notes/hatchyard.yaml": &fstest.MapFile{Data: []byte(
		"name: notes\nversion: 1.0.0\nrevision: 1\nsummary: Notes.\ninstall: {}\nhealth:\n  http: https://{{ .Host }}/\n")}}
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"notes": {Version: "1.0.0", Revision: 1}})
	code, out, errOut := run(t, "upgrade", "notes", "--rotate", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "notes has no setup outputs, so there is nothing to rotate") {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	if len(f.ops.calls) != 0 || f.connected {
		t.Fatalf("touched the cluster: %v", f.ops.calls)
	}
}

func TestUpgradeWithoutRotateKeepsTokens(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	all := installedAll()
	all["gitea"] = config.Installed{Version: "1.21.0", Revision: 0}
	writeInstall(t, dir, all)
	code, out, errOut := run(t, "upgrade", "gitea", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	if strings.Join(f.ops.calls, ",") != "add gitea" || f.ops.targets[0].Rotate || strings.Contains(out, "Refreshed") {
		t.Fatalf("calls %v targets %+v stdout %q", f.ops.calls, f.ops.targets, out)
	}
}

func TestUpgradeRotateNeedsToolName(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	code, _, errOut := run(t, "upgrade", "--rotate", "--config-dir", dir)
	if code != 2 || !strings.Contains(errOut, "hatchyard upgrade gitea --rotate") || f.ensureCalls != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
}

func TestUpgradeSaysPlainlyWhenTheCheckFails(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"gitea": {Version: "1.22.6", Revision: 6, Rendered: "x"}})
	f.ops.renderErr = errors.New("could not read gitea/admin-password from the gateway")
	code, out, errOut := run(t, "upgrade", "gitea", "--config-dir", dir)
	if code != 1 || strings.Contains(out, "settings changed") || len(f.ops.calls) != 0 ||
		!strings.Contains(errOut, "could not check whether gitea is up to date: could not read gitea/admin-password from the gateway.") ||
		!strings.Contains(errOut, "run again: hatchyard upgrade gitea") {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
}

func TestUpgradeRotateRecordsTheProvidersHash(t *testing.T) {
	installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, installedAll())
	code, _, errOut := run(t, "upgrade", "gitea", "--rotate", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	b := loadBundles(t, dir)
	for _, n := range []string{"gitea", "argocd", "jenkins"} {
		if b[n].Rendered == "" {
			t.Errorf("%s has no recorded hash after --rotate: %+v", n, b[n])
		}
	}
}
