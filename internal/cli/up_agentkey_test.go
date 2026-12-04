package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readAgentKey(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, agentKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func TestUpMakesTheAgentKeyOnce(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	if code, _, errOut := run(t, upArgs(dir)...); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if got := readAgentKey(t, dir); got != "hy_agentkeyfortests" {
		t.Fatalf("agent.key %q", got)
	}
	if len(f.agentRotations) != 1 || f.agentRotations[0] {
		t.Fatalf("rotations %v", f.agentRotations)
	}
}

func TestUpRotatesTheAgentKeyWhenAsked(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	if code, _, errOut := run(t, upArgs(dir, "--rotate-agent-key")...); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if got := readAgentKey(t, dir); got != "hy_agentkeyrotated" {
		t.Fatalf("agent.key %q", got)
	}
	if len(f.agentRotations) != 1 || !f.agentRotations[0] {
		t.Fatalf("rotations %v", f.agentRotations)
	}
}

func TestUpRotatesTheAgentKeyTheGatewayDoesNotKnow(t *testing.T) {
	f := installFakeUp(t)
	f.agentInactive = true
	dir := t.TempDir()
	code, _, errOut := run(t, upArgs(dir)...)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if got := readAgentKey(t, dir); got != "hy_agentkeyrotated" {
		t.Fatalf("agent.key %q", got)
	}
	if len(f.agentRotations) != 2 || f.agentRotations[0] || !f.agentRotations[1] {
		t.Fatalf("rotations %v", f.agentRotations)
	}
	if !strings.Contains(errOut, "does not know the agent key") {
		t.Fatalf("stderr %q", errOut)
	}
	if strings.Contains(errOut, "hy_agentkey") {
		t.Fatal("the agent key was printed")
	}
}
