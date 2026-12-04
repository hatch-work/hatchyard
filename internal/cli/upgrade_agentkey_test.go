package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func upgradeAgentArgs(dir string, extra ...string) []string {
	return append([]string{"upgrade", "--gateway-image", "img:1", "--config-dir", dir}, extra...)
}

func writeSavedAgentKey(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, agentKeyFile), []byte("hy_existing\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestUpgradeMakesTheAgentKeyAnOlderInstallLacks(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	code, out, errOut := run(t, upgradeAgentArgs(dir)...)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if got := readAgentKey(t, dir); got != "hy_agentkeyfortests" {
		t.Fatalf("agent.key %q", got)
	}
	if len(f.agentRotations) != 1 || f.agentRotations[0] {
		t.Fatalf("rotations %v", f.agentRotations)
	}
	if strings.Contains(out+errOut, "hy_agentkey") {
		t.Fatal("the agent key was printed")
	}
}

func TestUpgradeLeavesALiveAgentKeyAlone(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	writeSavedAgentKey(t, dir)
	if code, _, errOut := run(t, upgradeAgentArgs(dir)...); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if len(f.agentRotations) != 0 || readAgentKey(t, dir) != "hy_existing" {
		t.Fatalf("a live key was replaced: %v", f.agentRotations)
	}
}

func TestUpgradeReplacesAnAgentKeyTheGatewayDoesNotKnow(t *testing.T) {
	f := installFakes(t)
	f.agentInactive = true
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	writeSavedAgentKey(t, dir)
	if code, _, errOut := run(t, upgradeAgentArgs(dir)...); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if len(f.agentRotations) != 1 || !f.agentRotations[0] || readAgentKey(t, dir) != "hy_agentkeyrotated" {
		t.Fatalf("rotations %v", f.agentRotations)
	}
}

func TestUpgradeRotatesTheAgentKeyWhenAsked(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	writeSavedAgentKey(t, dir)
	code, out, errOut := run(t, upgradeAgentArgs(dir, "--rotate-agent-key")...)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if len(f.agentRotations) != 1 || !f.agentRotations[0] || readAgentKey(t, dir) != "hy_agentkeyrotated" {
		t.Fatalf("rotations %v", f.agentRotations)
	}
	if strings.Contains(out+errOut, "hy_agentkey") {
		t.Fatal("the agent key was printed")
	}
}
