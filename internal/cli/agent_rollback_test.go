package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rollbackCase is a program folder with a new hatchyard and the one from
// before, a config folder, and check-upgrade running as hatchyard-previous.
func rollbackCase(t *testing.T) (bin, dir string) {
	t.Helper()
	saved := agentDeps
	t.Cleanup(func() { agentDeps = saved })
	bin, dir = t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "hatchyard"), []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, previousProgram), []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	agentDeps.executable = func() (string, error) { return filepath.Join(bin, previousProgram), nil }
	return bin, dir
}

// Without a marker the check does nothing.
func TestCheckUpgradeWithoutMarker(t *testing.T) {
	bin, dir := rollbackCase(t)
	code, out, errOut := run(t, "agent", "check-upgrade", "--config-dir", dir)
	if code != 0 || out != "" || errOut != "" || readText(t, filepath.Join(bin, "hatchyard")) != "new" {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
}

// The check counts the starts; at the third, a new program that never
// reached the gateway is replaced by the one from before.
func TestCheckUpgradePutsTheProgramBackAtTheThirdStart(t *testing.T) {
	bin, dir := rollbackCase(t)
	if err := writeUpgradeMarker(dir, upgradeMarker{Version: "v0.3.12", Backup: filepath.Join(bin, previousProgram)}); err != nil {
		t.Fatal(err)
	}
	for start := 1; start <= 2; start++ {
		code, out, _ := run(t, "agent", "check-upgrade", "--config-dir", dir)
		if code != 0 || !strings.Contains(out, "hatchyard v0.3.12 is starting after an upgrade (start "+string(rune('0'+start))+")") {
			t.Fatalf("start %d: exit %d stdout %q", start, code, out)
		}
		if m, _ := loadUpgradeMarker(dir); m == nil || m.Tries != start || readText(t, filepath.Join(bin, "hatchyard")) != "new" {
			t.Fatalf("start %d: marker %+v", start, m)
		}
	}
	code, out, _ := run(t, "agent", "check-upgrade", "--config-dir", dir)
	want := "hatchyard v0.3.12 did not reach the gateway after 2 starts, so the hatchyard from before was put back in " + filepath.Join(bin, "hatchyard") + ". See why with: journalctl -u hatchyard-agent. Fix the cause, then send the upgrade again.\n"
	if code != 0 || out != want {
		t.Fatalf("exit %d stdout %q", code, out)
	}
	if readText(t, filepath.Join(bin, "hatchyard")) != "old" || fileExists(filepath.Join(bin, previousProgram)) || fileExists(filepath.Join(dir, upgradeMarkerFile)) {
		t.Fatal("the program from before was not put back, or the marker is left")
	}
}

// The check puts nothing back unless it runs as hatchyard-previous, and a
// damaged marker is dropped; the start goes on either way.
func TestCheckUpgradeRefusesToGuess(t *testing.T) {
	bin, dir := rollbackCase(t)
	agentDeps.executable = func() (string, error) { return filepath.Join(bin, "hatchyard"), nil }
	writeUpgradeMarker(dir, upgradeMarker{Version: "v0.3.12", Tries: 2})
	code, _, errOut := run(t, "agent", "check-upgrade", "--config-dir", dir)
	if code != 0 || !strings.Contains(errOut, "this check does not run as hatchyard-previous, so nothing was put back") ||
		readText(t, filepath.Join(bin, "hatchyard")) != "new" || fileExists(filepath.Join(dir, upgradeMarkerFile)) {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	os.WriteFile(filepath.Join(dir, upgradeMarkerFile), []byte("{"), 0o600)
	code, _, errOut = run(t, "agent", "check-upgrade", "--config-dir", dir)
	if code != 0 || !strings.Contains(errOut, "is not valid") || fileExists(filepath.Join(dir, upgradeMarkerFile)) {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
}

// With the program in its own folder, the unit may write that folder
// only, and runs the start check from the program before; elsewhere the
// program's folder stays read-only and there is no check.
func TestAgentUnitForTheProgramFolder(t *testing.T) {
	unit := agentUnit("/usr/local/lib/hatchyard/hatchyard", "/etc/hatchyard")
	for _, want := range []string{
		"ExecStartPre=-/usr/local/lib/hatchyard/hatchyard-previous agent check-upgrade --config-dir /etc/hatchyard\nExecStart=/usr/local/lib/hatchyard/hatchyard agent --config-dir /etc/hatchyard\n",
		"ReadWritePaths=/etc/hatchyard /usr/local/lib/hatchyard\n",
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("unit lacks %q:\n%s", want, unit)
		}
	}
	old := agentUnit("/usr/local/bin/hatchyard", "/etc/hatchyard")
	if strings.Contains(old, "ExecStartPre") || !strings.Contains(old, "ReadWritePaths=/etc/hatchyard\n") {
		t.Fatalf("unit for /usr/local/bin:\n%s", old)
	}
}
