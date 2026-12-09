package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/bundles"
)

// The engine asks the agent for Argo Rollouts before an app that upgrades
// blue/green. On a box without it, the agent installs it the way hatchyard
// add does, under the installer lock the recipe request already holds, and
// records it; on a box that has it, nothing is installed again.
func TestAgentBlocksInstallsAMissingBlock(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	unlock, err := fileLock(dir)(bundles.InstallLock)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	var out strings.Builder
	b := agentBlocks{dir: dir, io: IO{Stdout: &out, Stderr: &out}}
	installed, err := b.EnsureBlock(context.Background(), "rollouts")
	if err != nil || !installed {
		t.Fatalf("installed %t, err %v; output %s", installed, err, out.String())
	}
	if len(f.ops.calls) != 1 || f.ops.calls[0] != "add rollouts" {
		t.Fatalf("installer calls %v", f.ops.calls)
	}
	if _, ok := loadBundles(t, dir)["rollouts"]; !ok {
		t.Fatal("rollouts is not recorded on the box")
	}
	installed, err = b.EnsureBlock(context.Background(), "rollouts")
	if err != nil || installed || len(f.ops.calls) != 1 {
		t.Fatalf("second time: installed %t, err %v, calls %v", installed, err, f.ops.calls)
	}
}
