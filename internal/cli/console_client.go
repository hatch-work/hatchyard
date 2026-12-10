package cli

import (
	"errors"
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	"github.com/hatch-work/hatchyard/internal/console"
)

const consoleClientUsage = `Usage: hatchyard console client add --id ID [--name NAME] --redirect URL [--redirect URL ...]
                                    [--logout-redirect URL ...] --after-signup URL [--dev]
       hatchyard console client secret --id ID
       hatchyard console client disable --id ID
       hatchyard console client enable --id ID
       hatchyard console client list

Registers the apps that sign people in with Hatchyard, such as Hatch.

  add      registers an app and prints its client secret once. Only a hash of
           the secret is kept, so it cannot be shown again. --name defaults to
           the id. Every address must be https and is matched exactly, with no
           wildcards: --redirect is where sign-in returns to, --logout-redirect
           where sign-out may return to, and --after-signup where a person who
           signed up from this app is sent afterwards. The app's terms,
           privacy and acceptable-use pages are /terms, /privacy and
           /acceptable-use on the --after-signup address's site.
           --dev registers a dev client, whose addresses may also be plain
           http to localhost or 127.0.0.1. A console accepts dev clients only
           when started with HATCHYARD_CONSOLE_OIDC_DEV_CLIENTS=1, which a
           console people use must never have.
  secret   makes a new client secret and prints it once. The old secret keeps
           working for 24 hours, so the app can be updated without a gap.
  disable  stops an app from signing anyone in, and signs everyone out of
           it at once.
  enable   lets a disabled app sign people in again. Nobody is signed in to
           it until they sign in afresh.
  list     shows each app's id, name, and whether it is a dev client or
           disabled. It never shows a secret.

It uses the console's own database:
  HATCHYARD_CONSOLE_DB                 SQLite file (default /var/lib/hatchyard/console.db)
`

// runConsoleClient is `hatchyard console client ...`. It opens only the
// console's database, never the master key, and never creates the
// database: a wrong path must not quietly make a new one.
func runConsoleClient(args []string, io IO) int {
	if len(args) == 0 {
		fmt.Fprint(io.Stderr, consoleClientUsage)
		return 2
	}
	fs := newFlagSet("console client "+args[0], io)
	fs.Usage = func() { fmt.Fprint(io.Stderr, consoleClientUsage) }
	var c console.NewClient
	var redirects, logouts stringList
	switch args[0] {
	case "add":
		fs.StringVar(&c.ID, "id", "", "")
		fs.StringVar(&c.Name, "name", "", "")
		fs.Var(&redirects, "redirect", "")
		fs.Var(&logouts, "logout-redirect", "")
		fs.StringVar(&c.AfterSignupURI, "after-signup", "", "")
		fs.BoolVar(&c.Dev, "dev", false, "")
	case "secret", "disable", "enable":
		fs.StringVar(&c.ID, "id", "", "")
	case "list":
	default:
		fmt.Fprint(io.Stderr, consoleClientUsage)
		return 2
	}
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return fail(io, fmt.Errorf("console client %s takes only flags (see hatchyard console client)", args[0]))
	}
	if args[0] != "list" && c.ID == "" {
		return fail(io, fmt.Errorf("console client %s needs --id", args[0]))
	}
	c.RedirectURIs, c.LogoutURIs = redirects, logouts
	if args[0] == "add" {
		// Check before touching the database.
		check := c
		if check.Name == "" {
			check.Name = check.ID
		}
		if err := console.CheckClient(check); err != nil {
			return fail(io, err)
		}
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
	unknown := func(err error) error {
		if errors.Is(err, console.ErrNotFound) {
			return fmt.Errorf("there is no sign-in client %q; hatchyard console client list shows them", c.ID)
		}
		return err
	}
	switch args[0] {
	case "add":
		secret, err := console.AddClient(st, c, time.Now())
		if err != nil {
			return fail(io, err)
		}
		fmt.Fprintf(io.Stdout, "Sign-in client %s added.\n", c.ID)
		fmt.Fprintf(io.Stdout, "Client secret (shown once):\n%s\n", secret)
		fmt.Fprintln(io.Stdout, "Store it in the app's settings now; it cannot be shown again.")
		if c.Dev {
			fmt.Fprintln(io.Stdout, "This is a dev client: only a console started with HATCHYARD_CONSOLE_OIDC_DEV_CLIENTS=1 accepts it.")
		}
	case "secret":
		secret, err := console.NewClientSecret(st, c.ID, time.Now())
		if err != nil {
			return fail(io, unknown(err))
		}
		fmt.Fprintf(io.Stdout, "Client secret (shown once):\n%s\n", secret)
		fmt.Fprintln(io.Stdout, "The old secret keeps working for 24 hours. Update the app before then.")
	case "disable":
		if err := st.SetClientDisabled(c.ID, true, time.Now()); err != nil {
			return fail(io, unknown(err))
		}
		fmt.Fprintf(io.Stdout, "Sign-in client %s is disabled. It can no longer sign anyone in, and everyone signed in to it is signed out.\n", c.ID)
	case "enable":
		if err := st.SetClientDisabled(c.ID, false, time.Now()); err != nil {
			return fail(io, unknown(err))
		}
		fmt.Fprintf(io.Stdout, "Sign-in client %s is enabled. People can sign in to it again.\n", c.ID)
	case "list":
		clients, err := st.ListOAuthClients()
		if err != nil {
			return fail(io, err)
		}
		tw := tabwriter.NewWriter(io.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tNAME\tDEV\tDISABLED")
		for _, cl := range clients {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", cl.ID, cl.Name, yesNo(cl.Dev), yesNo(cl.Disabled))
		}
		tw.Flush()
	}
	return 0
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
