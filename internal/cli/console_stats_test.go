package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConsoleStatsCommand(t *testing.T) {
	dir := consoleEnv(t)
	code, _, stderr := runCLI("console", "stats")
	if code != 1 || !strings.Contains(stderr, "no console database") {
		t.Fatalf("no database: exit=%d stderr=%q", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "console.db")); !os.IsNotExist(err) {
		t.Fatal("stats made a database")
	}
	consoleKids(t) // starts a console once, which makes the database
	code, out, stderr := runCLI("console", "stats")
	if code != 0 || !strings.Contains(out, "accounts: ") || !strings.Contains(out, "ordered servers: 0\n") {
		t.Fatalf("stats: exit=%d out=%q stderr=%q", code, out, stderr)
	}
	if code, _, _ := runCLI("console", "stats", "extra"); code != 2 {
		t.Fatalf("extra argument: exit=%d, want 2", code)
	}
}
