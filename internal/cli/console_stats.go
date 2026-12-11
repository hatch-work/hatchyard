package cli

import (
	"fmt"
	"os"

	"github.com/hatch-work/hatchyard/internal/console"
)

const consoleStatsUsage = `Usage: hatchyard console stats

Prints counts about the console's database: accounts, teams, ordered
servers by state, and teams named after an email whose short name is not
the one the console gives them today. It prints no names, emails or
addresses, so its output is safe to share.

It uses the console's own database:
  HATCHYARD_CONSOLE_DB                 SQLite file (default /var/lib/hatchyard/console.db)
`

// runConsoleStats is "hatchyard console stats". Like console client,
// it opens only the console's database and never creates one.
func runConsoleStats(args []string, io IO) int {
	fs := newFlagSet("console stats", io)
	fs.Usage = func() { fmt.Fprint(io.Stderr, consoleStatsUsage) }
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		fmt.Fprint(io.Stderr, consoleStatsUsage)
		return 2
	}
	dbPath := envOr("HATCHYARD_CONSOLE_DB", "/var/lib/hatchyard/console.db")
	if _, err := os.Stat(dbPath); err != nil {
		return fail(io, fmt.Errorf("there is no console database at %s; set HATCHYARD_CONSOLE_DB to the console's database", dbPath))
	}
	st, err := console.OpenStore(dbPath)
	if err != nil {
		return fail(io, fmt.Errorf("the console database could not be opened: %v", err))
	}
	defer st.Close()
	stats, err := st.Stats()
	if err != nil {
		return fail(io, fmt.Errorf("the counts could not be read: %v", err))
	}
	fmt.Fprint(io.Stdout, stats.String())
	return 0
}
