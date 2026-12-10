package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// regexpHex64 is a stored secret hash.
var regexpHex64 = regexp.MustCompile(`[0-9a-f]{64}`)

// secretAfter is the line after marker in out: the secret printed once.
func secretAfter(t *testing.T, out, marker string) string {
	t.Helper()
	_, rest, ok := strings.Cut(out, marker)
	if !ok {
		t.Fatalf("no %q in %q", marker, out)
	}
	secret := strings.TrimSpace(strings.SplitN(strings.TrimLeft(rest, " \n"), "\n", 2)[0])
	if len(secret) != 43 {
		t.Fatalf("secret %q is not 43 characters", secret)
	}
	if strings.Count(out, secret) != 1 {
		t.Fatal("the secret is printed more than once")
	}
	return secret
}

func TestConsoleClientCommands(t *testing.T) {
	dir := consoleEnv(t)
	// The database must exist: the command never makes one.
	code, _, stderr := runCLI("console", "client", "list")
	if code != 1 || !strings.Contains(stderr, "no console database") {
		t.Fatalf("no database: exit=%d stderr=%q", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "console.db")); !os.IsNotExist(err) {
		t.Fatal("client list made a database")
	}
	consoleKids(t) // starts a console once, which makes the database

	code, out, stderr := runCLI("console", "client", "add", "--id", "hatch", "--name", "Hatch",
		"--redirect", "https://hatch.example.com/api/auth/callback/hatchyard",
		"--logout-redirect", "https://hatch.example.com/",
		"--after-signup", "https://hatch.example.com/auth/hatchyard/start")
	if code != 0 {
		t.Fatalf("add: exit=%d stderr=%q", code, stderr)
	}
	first := secretAfter(t, out, "Client secret (shown once):")

	code, _, stderr = runCLI("console", "client", "add", "--id", "hatch2", "--redirect", "http://hatch.example.com/x",
		"--after-signup", "https://hatch.example.com/auth/hatchyard/start")
	if code != 1 || !strings.Contains(stderr, "Redirect addresses must be https") {
		t.Fatalf("http redirect: exit=%d stderr=%q", code, stderr)
	}
	code, _, stderr = runCLI("console", "client", "add", "--id", "hatch", "--redirect", "https://hatch.example.com/cb",
		"--after-signup", "https://hatch.example.com/start")
	if code != 1 || !strings.Contains(stderr, "already exists") {
		t.Fatalf("duplicate: exit=%d stderr=%q", code, stderr)
	}

	// No --name: the name is the id (spec §4.1's dev example).
	code, out, stderr = runCLI("console", "client", "add", "--id", "hatch-dev", "--dev",
		"--redirect", "http://localhost:3100/api/auth/callback/hatchyard",
		"--after-signup", "http://localhost:3100/auth/hatchyard/start")
	if code != 0 {
		t.Fatalf("dev add: exit=%d stderr=%q", code, stderr)
	}
	secretAfter(t, out, "Client secret (shown once):")

	code, out, stderr = runCLI("console", "client", "secret", "--id", "hatch")
	if code != 0 {
		t.Fatalf("secret: exit=%d stderr=%q", code, stderr)
	}
	if next := secretAfter(t, out, "Client secret (shown once):"); next == first {
		t.Fatal("client secret printed the old secret")
	}
	if !strings.Contains(out, "24 hours") {
		t.Fatalf("secret does not say the old one works for 24 hours: %q", out)
	}
	code, _, stderr = runCLI("console", "client", "secret", "--id", "nobody")
	if code != 1 || !strings.Contains(stderr, "no sign-in client") {
		t.Fatalf("secret for unknown: exit=%d stderr=%q", code, stderr)
	}

	code, out, stderr = runCLI("console", "client", "disable", "--id", "hatch")
	if code != 0 || !strings.Contains(out, "hatch") || !strings.Contains(out, "signed out") {
		t.Fatalf("disable: exit=%d out=%q stderr=%q", code, out, stderr)
	}
	// Enable and disable again: the list below shows it disabled.
	code, out, stderr = runCLI("console", "client", "enable", "--id", "hatch")
	if code != 0 || !strings.Contains(out, "enabled") {
		t.Fatalf("enable: exit=%d out=%q stderr=%q", code, out, stderr)
	}
	if _, out, _ = runCLI("console", "client", "list"); !regexp.MustCompile(`(?m)^hatch\s+Hatch\s+no\s+no\s*$`).MatchString(out) {
		t.Fatalf("after enable the list says %q", out)
	}
	if code, _, stderr = runCLI("console", "client", "enable", "--id", "nobody"); code != 1 || !strings.Contains(stderr, "no sign-in client") {
		t.Fatalf("enable unknown: exit=%d stderr=%q", code, stderr)
	}
	if code, _, stderr = runCLI("console", "client", "disable", "--id", "hatch"); code != 0 {
		t.Fatalf("disable again: exit=%d stderr=%q", code, stderr)
	}

	code, out, stderr = runCLI("console", "client", "list")
	if code != 0 {
		t.Fatalf("list: exit=%d stderr=%q", code, stderr)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 {
		t.Fatalf("list: %q", out)
	}
	if f := strings.Fields(lines[0]); strings.Join(f, " ") != "ID NAME DEV DISABLED" {
		t.Fatalf("header: %q", lines[0])
	}
	if f := strings.Fields(lines[1]); strings.Join(f, " ") != "hatch Hatch no yes" {
		t.Fatalf("hatch row: %q", lines[1])
	}
	if f := strings.Fields(lines[2]); strings.Join(f, " ") != "hatch-dev hatch-dev yes no" {
		t.Fatalf("hatch-dev row: %q", lines[2])
	}
	if strings.Contains(out, first) || regexpHex64.MatchString(out) {
		t.Fatal("list shows a secret or a hash")
	}

	for _, args := range [][]string{
		{"console", "client"},
		{"console", "client", "rename"},
		{"console", "client", "add", "--id", "x1"},
		{"console", "client", "secret"},
		{"console", "client", "disable"},
		{"console", "client", "enable"},
		{"console", "client", "list", "extra"},
	} {
		if code, _, _ := runCLI(args...); code == 0 {
			t.Errorf("%v: exit 0", args)
		}
	}
}

func TestConsoleRefusesABadDevClientsValue(t *testing.T) {
	dir := consoleEnv(t)
	t.Setenv("HATCHYARD_CONSOLE_OIDC_DEV_CLIENTS", "yes")
	code, _, stderr := runCLI("console")
	if code != 1 || !strings.Contains(stderr, "HATCHYARD_CONSOLE_OIDC_DEV_CLIENTS must be 1") {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "console.db")); !os.IsNotExist(err) {
		t.Fatal("the database was created although the setting was refused")
	}
}
