package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/hatch-work/hatchyard/internal/console"
)

const consoleOIDCUsage = `Usage: hatchyard console oidc rotate --now

Makes a new sign-in key for apps that use Sign in with Hatchyard, and takes
every old key out of the published key set at once. Use it when a key may
have been stolen. Everyone signed in to an app through Hatchyard signs in
again. The running console picks up the new key within a minute.

If the console says a sign-in key could not be opened, check the master key;
if it is lost, run rotate --now.

It uses the console's own database and master key:
  HATCHYARD_CONSOLE_DB                 SQLite file (default /var/lib/hatchyard/console.db)
  HATCHYARD_CONSOLE_MASTER_KEY_FILE    master key file (default next to the database)
`

// runConsoleOIDC is `hatchyard console oidc rotate --now`. It accepts
// nothing else. Unlike the console it never creates the database or the
// master key: a wrong path must not quietly make a new one.
func runConsoleOIDC(ctx context.Context, args []string, io IO) int {
	if len(args) != 2 || args[0] != "rotate" || args[1] != "--now" {
		fmt.Fprint(io.Stderr, consoleOIDCUsage)
		return 2
	}
	dbPath := envOr("HATCHYARD_CONSOLE_DB", "/var/lib/hatchyard/console.db")
	keyFile := envOr("HATCHYARD_CONSOLE_MASTER_KEY_FILE", filepath.Join(filepath.Dir(dbPath), "console-master.key"))
	if _, err := os.Stat(dbPath); err != nil {
		return fail(io, fmt.Errorf("there is no console database at %s; set HATCHYARD_CONSOLE_DB to the console's database", dbPath))
	}
	if _, err := os.Stat(keyFile); err != nil {
		return fail(io, fmt.Errorf("there is no master key file at %s; set HATCHYARD_CONSOLE_MASTER_KEY_FILE to the console's master key file", keyFile))
	}
	masterKey, err := console.LoadMasterKey(keyFile)
	if err != nil {
		return fail(io, err)
	}
	sealer, err := console.NewSealer(masterKey)
	if err != nil {
		return fail(io, err)
	}
	st, err := console.OpenStore(dbPath)
	if err != nil {
		return fail(io, fmt.Errorf("the console database could not be opened: %v", err))
	}
	defer st.Close()
	repaired, err := console.RotateSigningKeysNow(ctx, st, sealer)
	if err != nil {
		return fail(io, err)
	}
	fmt.Fprintln(io.Stdout, "New signing key made. Everyone signs in to apps again.")
	if repaired {
		fmt.Fprintf(io.Stdout, "The old key could not be opened with this master key. Restart the console with the master key in %s, or it cannot sign anyone in to apps.\n", keyFile)
	}
	return 0
}
