package cli

import (
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/config"
)

func twoBundles() map[string]config.Installed {
	return map[string]config.Installed{
		"gitea":  {Version: "1.22.6", Revision: 1},
		"argocd": {Version: "3.1.0", Revision: 1},
	}
}

func TestRemoveRefusesWhileRequired(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, twoBundles())
	code, _, errOut := run(t, "remove", "gitea", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "argocd uses gitea. Remove argocd first.") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if len(f.ops.calls) != 0 {
		t.Fatalf("installer ran: %v", f.ops.calls)
	}
	if _, ok := loadBundles(t, dir)["gitea"]; !ok {
		t.Fatal("gitea was dropped from the record")
	}
}

func TestRemoveNotInstalled(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	code, _, errOut := run(t, "remove", "gitea", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "gitea is not installed.") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if len(f.ops.calls) != 0 {
		t.Fatalf("installer ran: %v", f.ops.calls)
	}
}

func TestRemoveDropsRecord(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, twoBundles())
	code, out, errOut := run(t, "remove", "argocd", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if f.ops.purge || strings.Join(f.ops.installed, ",") != "argocd,gitea" {
		t.Fatalf("purge %v installed %v", f.ops.purge, f.ops.installed)
	}
	if got := sortedKeys(loadBundles(t, dir)); strings.Join(got, ",") != "gitea" {
		t.Fatalf("record after remove: %v", got)
	}
	if !strings.Contains(out, "hatchyard remove argocd --purge") {
		t.Fatalf("stdout does not say how to delete the data too: %q", out)
	}
}

func TestRemovePurgeNeedsYesWithoutTerminal(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, twoBundles())
	f.terminal = false
	code, _, errOut := run(t, "remove", "argocd", "--purge", "--config-dir", dir)
	if code != 2 || !strings.Contains(errOut, "--purge needs --yes when not run in a terminal") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if len(f.ops.calls) != 0 {
		t.Fatalf("installer ran: %v", f.ops.calls)
	}

	code, _, errOut = run(t, "remove", "argocd", "--purge", "--yes", "--config-dir", dir)
	if code != 0 || !f.ops.purge {
		t.Fatalf("with --yes: exit %d purge %v stderr %q", code, f.ops.purge, errOut)
	}
}

func TestRemovePurgeTypedConfirm(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, twoBundles())
	f.terminal = true

	f.stdin = "gitea\n"
	code, out, errOut := run(t, "remove", "argocd", "--purge", "--config-dir", dir)
	if code != 1 || !strings.Contains(out, "This deletes argocd and all its data. Type the name to confirm:") {
		t.Fatalf("wrong name: exit %d stdout %q stderr %q", code, out, errOut)
	}
	if !strings.Contains(errOut, "nothing was deleted") || len(f.ops.calls) != 0 {
		t.Fatalf("wrong name went ahead: stderr %q calls %v", errOut, f.ops.calls)
	}

	f.stdin = "argocd\n"
	code, _, errOut = run(t, "remove", "argocd", "--purge", "--config-dir", dir)
	if code != 0 || !f.ops.purge || strings.Join(f.ops.calls, ",") != "remove argocd" {
		t.Fatalf("right name: exit %d purge %v calls %v stderr %q", code, f.ops.purge, f.ops.calls, errOut)
	}
	if _, ok := loadBundles(t, dir)["argocd"]; ok {
		t.Fatal("argocd still recorded")
	}
}
