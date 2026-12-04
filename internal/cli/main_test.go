package cli

import (
	"errors"
	"os"
	"testing"
)

// TestMain keeps every test off a real cluster's backups: the backup
// environment is a stub that says backups cannot run, unless a test puts
// its own fake in (withFakeBackups).
func TestMain(m *testing.M) {
	newBackupEnv = func(string, func(string)) (*backupEnv, error) {
		return nil, errors.New("backups do not run in tests")
	}
	os.Exit(m.Run())
}
