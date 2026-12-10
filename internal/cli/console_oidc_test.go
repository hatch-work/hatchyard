package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/console"
)

// consoleKids starts a console on the configured database and master key,
// the way `hatchyard console` does, and returns the kids in its JWKS.
func consoleKids(t *testing.T) []string {
	t.Helper()
	key, err := console.LoadMasterKey(os.Getenv("HATCHYARD_CONSOLE_MASTER_KEY_FILE"))
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := console.NewSealer(key)
	if err != nil {
		t.Fatal(err)
	}
	st, err := console.OpenStore(os.Getenv("HATCHYARD_CONSOLE_DB"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv, err := console.New(console.Config{Store: st, Sealer: sealer, PublicURL: "https://console.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "https://console.example.test/api/oauth/jwks", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("JWKS: %d", rec.Code)
	}
	var set struct {
		Keys []struct {
			Kid string `json:"kid"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &set); err != nil {
		t.Fatal(err)
	}
	var kids []string
	for _, k := range set.Keys {
		kids = append(kids, k.Kid)
	}
	return kids
}

func TestOIDCRotateNow(t *testing.T) {
	dir := consoleEnv(t)
	before := consoleKids(t)
	if len(before) != 1 {
		t.Fatalf("a new console publishes %v, want one key", before)
	}

	var stdout, stderr bytes.Buffer
	if code := Run([]string{"console", "oidc", "rotate", "--now"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "New signing key made. Everyone signs in to apps again.") || strings.Contains(stdout.String(), "Restart") {
		t.Fatalf("stdout=%q", stdout.String())
	}
	after := consoleKids(t)
	if len(after) != 1 || after[0] == before[0] {
		t.Fatalf("after rotate --now the console publishes %v; the old key was %s", after, before[0])
	}

	// A lost master key: rotate --now with another one still makes a new
	// key, and says to restart the console with that master key.
	other := filepath.Join(dir, "other-master.key")
	if err := os.WriteFile(other, bytes.Repeat([]byte{7}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HATCHYARD_CONSOLE_MASTER_KEY_FILE", other)
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"console", "oidc", "rotate", "--now"}, &stdout, &stderr); code != 0 {
		t.Fatalf("with another master key: exit=%d stderr=%q", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "New signing key made. Everyone signs in to apps again.") || !strings.Contains(out, "Restart the console") || !strings.Contains(out, other) {
		t.Fatalf("with another master key: stdout=%q", out)
	}
	last := consoleKids(t)
	if len(last) != 1 || last[0] == after[0] || last[0] == before[0] {
		t.Fatalf("after rotate --now with another master key the console publishes %v", last)
	}
}

func TestOIDCRotateNeedsNowAndAnExistingConsole(t *testing.T) {
	dir := consoleEnv(t)
	for _, args := range [][]string{{"console", "oidc"}, {"console", "oidc", "rotate"}, {"console", "oidc", "rotate", "--now", "extra"}, {"console", "oidc", "list"}} {
		var stdout, stderr bytes.Buffer
		if code := Run(args, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "Usage: hatchyard console oidc rotate --now") {
			t.Errorf("%v: exit=%d stderr=%q", args, code, stderr.String())
		}
	}
	// No database, no master key file: refused, and nothing is created.
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"console", "oidc", "rotate", "--now"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "HATCHYARD_CONSOLE_DB") {
		t.Fatalf("no database: exit=%d stderr=%q", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "console.db")); !os.IsNotExist(err) {
		t.Fatal("rotate --now created a database")
	}
	consoleKids(t) // makes the database and the master key
	t.Setenv("HATCHYARD_CONSOLE_MASTER_KEY_FILE", filepath.Join(dir, "missing.key"))
	stderr.Reset()
	if code := Run([]string{"console", "oidc", "rotate", "--now"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "HATCHYARD_CONSOLE_MASTER_KEY_FILE") {
		t.Fatalf("no master key: exit=%d stderr=%q", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "missing.key")); !os.IsNotExist(err) {
		t.Fatal("rotate --now made a master key")
	}
}
