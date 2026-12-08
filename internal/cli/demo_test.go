package cli

import (
	"errors"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/config"
)

// Every add and upgrade of argocd closes its default project after the
// chart; other bundles do not.
func TestArgocdIsFencedAfterAddAndUpgrade(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"gitea": {Version: "1.22.6", Revision: 3}, "argocd": {Version: "3.1.0", Revision: 3}})
	code, out, errOut := run(t, "upgrade", "argocd", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if strings.Join(f.fenced, ",") != "example.com" || !strings.Contains(out, "fenced") {
		t.Fatalf("fenced %v, out %q", f.fenced, out)
	}
	if run(t, "upgrade", "gitea", "--config-dir", dir); len(f.fenced) != 1 {
		t.Fatalf("gitea fenced argocd: %v", f.fenced)
	}
}

// When an application cannot be moved, the install is recorded without its
// hash, so the next upgrade applies and fences again.
func TestArgocdFenceFailureIsRetried(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"gitea": {Version: "1.22.6", Revision: 3}, "argocd": {Version: "3.1.0", Revision: 3}})
	f.fenceErr = errors.New("ArgoCD's default project was left open, because application blog names no single repository")
	code, _, errOut := run(t, "upgrade", "argocd", "--config-dir", dir)
	if code == 0 || !strings.Contains(errOut, "left open") || !strings.Contains(errOut, "hatchyard upgrade argocd") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if got := loadBundles(t, dir)["argocd"]; got.Revision != 5 || got.Rendered != "" {
		t.Fatalf("recorded %+v", got)
	}
	f.fenceErr = nil
	if code, out, errOut := run(t, "upgrade", "argocd", "--config-dir", dir); code != 0 || strings.Contains(out, "already up to date") {
		t.Fatalf("retry: exit %d, out %q, stderr %q", code, out, errOut)
	}
	if len(f.fenced) != 2 {
		t.Fatalf("fenced %v", f.fenced)
	}
}

func TestDemo(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"gitea": {Version: "1.22.6", Revision: 3}})
	if code, _, errOut := run(t, "demo", "--config-dir", dir); code == 0 || !strings.Contains(errOut, "hatchyard add argocd") {
		t.Fatalf("without argocd: exit %d, stderr %q", code, errOut)
	}
	writeInstall(t, dir, map[string]config.Installed{"argocd": {Version: "3.1.0", Revision: 5}})
	code, out, errOut := run(t, "demo", "--config-dir", dir)
	if code != 0 || strings.Join(f.demoFor, ",") != "example.com" || !strings.Contains(out, "https://site.example.com") {
		t.Fatalf("exit %d, out %q, stderr %q, demo %v", code, out, errOut, f.demoFor)
	}
	f.demoErr = errors.New("site.example.com is already served by something else on this stack, so the demo cannot have it")
	if code, _, errOut := run(t, "demo", "--config-dir", dir); code == 0 || !strings.Contains(errOut, "already served") || !strings.Contains(errOut, "safe to run hatchyard demo again") {
		t.Fatalf("taken: exit %d, stderr %q", code, errOut)
	}
}
