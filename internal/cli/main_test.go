package cli

import (
	"context"
	"errors"
	"os"
	"testing"
)

// realSnapshotTool is the tool backup a purge or upgrade takes, kept for
// the tests of it; every other test runs with none.
var realSnapshotTool = snapshotTool

// TestMain keeps every test off a real cluster's backups: the backup
// environment is a stub that says backups cannot run, unless a test puts
// its own fake in (withFakeBackups), and tools are not backed up before a
// purge unless a test asks for it.
func TestMain(m *testing.M) {
	newBackupEnv = func(string, func(string)) (*backupEnv, error) {
		return nil, errors.New("backups do not run in tests")
	}
	snapshotTool = func(context.Context, string, string, string, bool, func(string)) error { return nil }
	os.Exit(m.Run())
}
