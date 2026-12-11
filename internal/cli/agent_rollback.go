package cli

// Where the hatchyard program lives, and the check that puts the one from
// before back when a new one does not start.
//
// install.sh puts the program in /usr/local/lib/hatchyard, a folder only
// root may change, and links /usr/local/bin/hatchyard to it; the agent's
// service may write that folder and no other program folder. An upgrade
// request keeps the program it replaces there as hatchyard-previous.
//
// After an upgrade request put a new program in place, the agent writes
// upgrade-check.json in its config folder and stops, and systemd starts
// the new program. Before each start the unit runs hatchyard-previous
// agent check-upgrade (ExecStartPre), the program from before, which
// counts the starts in that file. The new agent removes the file once it
// has reached the gateway. If it has not by the third start, the check
// puts hatchyard-previous back in place of the program, so the agent
// starts with the one that worked.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// programLayout is where install.sh puts hatchyard. Tests replace it.
var programLayout = struct {
	// dir holds the program; only root may change it.
	dir string
	// legacy is where older installs put the program, and where the link
	// to it is now.
	legacy string
}{
	dir:    "/usr/local/lib/hatchyard",
	legacy: "/usr/local/bin/hatchyard",
}

const (
	// previousProgram is the program an upgrade request replaced, kept in
	// the program's folder.
	previousProgram = "hatchyard-previous"
	// upgradeMarkerFile, in the config folder, says a new program is
	// starting after an upgrade request and how often it started.
	upgradeMarkerFile = "upgrade-check.json"
	// upgradeStartTries is the start at which the program from before is
	// put back when the new one has not reached the gateway.
	upgradeStartTries = 3
)

// upgradeMarker is upgradeMarkerFile.
type upgradeMarker struct {
	Version string `json:"version"`
	Backup  string `json:"backup"`
	Tries   int    `json:"tries"`
}

func writeUpgradeMarker(dir string, m upgradeMarker) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return writeFile0600(filepath.Join(dir, upgradeMarkerFile), append(b, '\n'))
}

// loadUpgradeMarker reads the marker; nil when there is none.
func loadUpgradeMarker(dir string) (*upgradeMarker, error) {
	b, err := os.ReadFile(filepath.Join(dir, upgradeMarkerFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m upgradeMarker
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s is not valid: %v", filepath.Join(dir, upgradeMarkerFile), err)
	}
	return &m, nil
}

// clearUpgradeMarker removes the marker and reports whether there was one.
func clearUpgradeMarker(dir string) (bool, error) {
	err := os.Remove(filepath.Join(dir, upgradeMarkerFile))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// agentCheckUpgrade is hatchyard agent check-upgrade, which the agent's
// unit runs from hatchyard-previous before each start. Without a marker it
// does nothing. It never fails the start: whatever happens, it exits 0.
func agentCheckUpgrade(args []string, io IO) int {
	fs := newFlagSet("agent check-upgrade", io)
	var f installFlags
	f.bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	dir := f.dir
	m, err := loadUpgradeMarker(dir)
	if err != nil {
		fmt.Fprintf(io.Stderr, "hatchyard agent check-upgrade: %s It is removed, and the agent starts as it is.\n", sentence(err))
		clearUpgradeMarker(dir)
		return 0
	}
	if m == nil {
		return 0
	}
	m.Tries++
	if m.Tries < upgradeStartTries {
		if err := writeUpgradeMarker(dir, *m); err != nil {
			fmt.Fprintf(io.Stderr, "hatchyard agent check-upgrade: could not count this start: %s\n", sentence(err))
		}
		fmt.Fprintf(io.Stdout, "hatchyard %s is starting after an upgrade (start %d). If it has not reached the gateway by start %d, the hatchyard from before is put back.\n", m.Version, m.Tries, upgradeStartTries)
		return 0
	}
	own, err := agentDeps.executable()
	if err != nil || filepath.Base(own) != previousProgram {
		fmt.Fprintf(io.Stderr, "hatchyard agent check-upgrade: hatchyard %s did not reach the gateway after %d starts, but this check does not run as %s, so nothing was put back. Upgrade this server by hand.\n", m.Version, m.Tries-1, previousProgram)
		clearUpgradeMarker(dir)
		return 0
	}
	program := filepath.Join(filepath.Dir(own), "hatchyard")
	if err := os.Rename(own, program); err != nil {
		fmt.Fprintf(io.Stderr, "hatchyard agent check-upgrade: hatchyard %s did not reach the gateway after %d starts, and the hatchyard from before could not be put back (%v). On the server, run: sudo mv %s %s\n", m.Version, m.Tries-1, err, own, program)
		clearUpgradeMarker(dir)
		return 0
	}
	clearUpgradeMarker(dir)
	fmt.Fprintf(io.Stdout, "hatchyard %s did not reach the gateway after %d starts, so the hatchyard from before was put back in %s. See why with: journalctl -u %s. Fix the cause, then send the upgrade again.\n", m.Version, m.Tries-1, program, agentUnitName)
	return 0
}
