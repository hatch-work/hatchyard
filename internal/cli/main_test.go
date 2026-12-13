package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/hatch-work/hatchyard/internal/config"
)

// realSnapshotTool is the tool backup a purge or upgrade takes, kept for
// the tests of it; every other test runs with none.
var realSnapshotTool = snapshotTool

// realACMEEmailCheck is the Let's Encrypt email check, kept for the tests
// of it; every other test accepts any valid address, me@example.com too.
var realACMEEmailCheck = acmeEmailCheck

// TestMain keeps every test off a real cluster's backups and databases: the backup
// environment is a stub that says backups cannot run, unless a test puts
// its own fake in (withFakeBackups), and tools are not backed up before a
// purge unless a test asks for it.
//
// It also keeps every server a test starts on this machine only: with the
// listen addresses unset, the gateway and console would take :8080, every
// network interface, and Windows would ask the person running the tests to
// let cli.test through its firewall.
func TestMain(m *testing.M) {
	os.Setenv("HATCHYARD_LISTEN", "127.0.0.1:0")
	os.Setenv("HATCHYARD_CONSOLE_LISTEN", "127.0.0.1:0")
	os.Unsetenv("PORT")
	newBackupEnv = func(string, func(string)) (*backupEnv, error) {
		return nil, errors.New("backups do not run in tests")
	}
	snapshotTool = func(context.Context, string, string, string, bool, func(string)) error { return nil }
	// Nor does the agent count a real cluster's database connections.
	newConnsEnv = func(string) (*connsEnv, error) {
		return nil, errors.New("connection counts do not run in tests")
	}
	newEnvAgentEnv = func(string) (*envAgentEnv, error) {
		return nil, errors.New("environment settings are not kept in tests")
	}
	newRetireEnv = func(string, string, string) (*retireEnv, error) {
		return nil, errors.New("shared databases are not retired in tests")
	}
	// Nor does hatchyard upgrade ask a real systemd about the agent.
	agentRestartDeps.service = &fakeAgentService{}
	// Nor are the tests' example.com addresses refused (realACMEEmailCheck).
	acmeEmailCheck = config.ValidateEmail
	os.Exit(m.Run())
}

// No test in this package may point a listen address at every interface,
// or clear it so the :8080 default applies (see TestMain).
func TestTestsListenOnLoopbackOnly(t *testing.T) {
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	bad := regexp.MustCompile(`Setenv\("(HATCHYARD_LISTEN|HATCHYARD_CONSOLE_LISTEN)", "(|:[0-9]*|0\.0\.0\.0:[0-9]*|\[::\]:[0-9]*)"\)`)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range bad.FindAll(b, -1) {
			t.Errorf("%s: %s opens a port on every network interface; use 127.0.0.1", f, m)
		}
	}
}
