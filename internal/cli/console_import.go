package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/hatch-work/hatchyard/internal/console"
)

const consoleImportUsage = `Usage: hatchyard console import [--dry-run] [--no-mail] [--rename-issued] FILE.csv

Moves companies and their people from another app, such as Hatch, into
this console. Run it on the console's host.

Each company becomes a team and each person an account in it, with the
role the file proposes. A person who already has an account keeps it, with
its password and name, and a member who is already in the team keeps their
role. Nobody is made an admin of the console itself. Running the same file
again changes nothing, so it is safe to run twice.

The file is UTF-8 CSV, and its first line must be exactly:
  company_id,company_name,short_name,email,name,hatch_role,delegate,proposed_role
company_id, company_name, email and proposed_role (admin, developer or
contributor) must be filled in. An empty short_name gets one made from the
company's name; a given one is kept exactly, or the company is refused.
hatch_role and delegate are not read. At most 10 MB and 20000 rows.

Each account the import makes gets an email with a link to set its
password, which works for 7 days. After that, or with --no-mail, people use
"Forgot your password?" on the sign-in page, which needs the console's mail
to be set up. An email that fails or is never sent is not sent again by a
later import; the summary counts the failures.

  --dry-run   checks everything and shows what would happen, changing
              nothing and sending no email
  --no-mail   sends no set-your-password emails. Without it, the console's
              mail must be set up, even for --dry-run; to preview a file
              before mail is ready, give both
  --rename-issued  gives a taken-over team the file's short name even if apps have its old one; apps sign in again

The answer, as JSON, goes to standard output: each company's team id and
short name, and each person's sub, the id apps see when they sign in.
Refused rows ("line N: why"), warnings and a summary go to standard error.
Exit status: 0 when every row was imported, 1 when some rows were refused
(the others were still imported), 2 when nothing was changed because of a
problem with the command or the file.

It uses the console's own database and mail settings:
  HATCHYARD_CONSOLE_DB                 SQLite file (default /var/lib/hatchyard/console.db)
  HATCHYARD_CONSOLE_PUBLIC_URL         the console's https address, for the links
  HATCHYARD_CONSOLE_SMTP_*             the mail settings, as for "hatchyard console"
`

// importMailer is the console's mail settings (tests replace it).
var importMailer = consoleMail

// runConsoleImport is `hatchyard console import`. Like console client, it
// opens only the console's database, never the master key, and never
// creates the database.
func runConsoleImport(ctx context.Context, args []string, io IO) int {
	fs := newFlagSet("console import", io)
	fs.Usage = func() { fmt.Fprint(io.Stderr, consoleImportUsage) }
	dryRun := fs.Bool("dry-run", false, "")
	noMail := fs.Bool("no-mail", false, "")
	renameIssued := fs.Bool("rename-issued", false, "")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprint(io.Stderr, consoleImportUsage)
		return 2
	}
	stop := func(err error) int {
		fmt.Fprintln(io.Stderr, "hatchyard: "+err.Error()+" Nothing was changed.")
		return 2
	}
	path := fs.Arg(0)

	opt := console.ImportOptions{DryRun: *dryRun, RenameIssued: *renameIssued}
	if !*noMail {
		mailer, err := importMailer()
		if err != nil {
			return stop(fmt.Errorf("the console's mail settings are not right: %v.", err))
		}
		if mailer == nil {
			return stop(errors.New(`mail is not set up on this console (no HATCHYARD_CONSOLE_SMTP_USER and no HATCHYARD_CONSOLE_SMTP_PASSWORD_FILE or HATCHYARD_CONSOLE_SMTP_PASSWORD), so the set-your-password emails cannot be sent. Set up mail, or run again with --no-mail; people then use "Forgot your password?" on the sign-in page once mail is set up.`))
		}
		publicURL := os.Getenv("HATCHYARD_CONSOLE_PUBLIC_URL")
		if err := console.CheckPublicURL(publicURL); err != nil {
			return stop(fmt.Errorf("set HATCHYARD_CONSOLE_PUBLIC_URL to the console's https address, for the links in the emails (%v).", err))
		}
		opt.Mail, opt.PublicURL = mailer, publicURL
	}

	// The file is checked whole before the database is opened, since
	// opening it brings its tables up to this binary's version.
	data, err := readImportFile(path)
	if err != nil {
		return stop(err)
	}
	parsed, err := console.ParseImport(data)
	if err != nil {
		return stop(fmt.Errorf("%s: %v.", path, err))
	}
	dbPath := envOr("HATCHYARD_CONSOLE_DB", "/var/lib/hatchyard/console.db")
	if _, err := os.Stat(dbPath); err != nil {
		return stop(fmt.Errorf("there is no console database at %s; set HATCHYARD_CONSOLE_DB to the console's database.", dbPath))
	}
	st, err := console.OpenStore(dbPath)
	if err != nil {
		return stop(fmt.Errorf("the console database could not be opened: %v.", err))
	}
	defer st.Close()

	rep, err := console.Import(ctx, st, parsed, opt)
	if err != nil {
		fmt.Fprintln(io.Stderr, "hatchyard: the import could not read the console database: "+err.Error()+". Nothing was imported; run it again.")
		return 2
	}
	out, err := json.MarshalIndent(rep.Answer, "", "  ")
	if err != nil {
		return fail(io, err)
	}
	io.Stdout.Write(append(out, '\n'))
	for _, l := range rep.Refused {
		fmt.Fprintln(io.Stderr, l)
	}
	for _, l := range rep.Warnings {
		fmt.Fprintln(io.Stderr, "warning: "+l)
	}
	for _, l := range rep.Planned {
		fmt.Fprintln(io.Stderr, "dry run: "+l)
	}
	for _, l := range rep.MailFailures {
		fmt.Fprintln(io.Stderr, l)
	}
	fmt.Fprintln(io.Stderr, importSummary(rep, opt))
	if rep.RowsRefused > 0 {
		return 1
	}
	return 0
}

// readImportFile reads the file, refusing one over console.MaxImportBytes
// before reading it all.
func readImportFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("the file could not be opened: %v.", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, console.MaxImportBytes+1))
	if err != nil {
		return nil, fmt.Errorf("the file could not be read: %v.", err)
	}
	if len(data) > console.MaxImportBytes {
		return nil, fmt.Errorf("%s is larger than 10 MB; split it into smaller files.", path)
	}
	return data, nil
}

// importSummary is the one-line summary.
func importSummary(rep *console.ImportReport, opt console.ImportOptions) string {
	ok := rep.Rows - rep.RowsRefused
	if opt.DryRun {
		return fmt.Sprintf("Dry run, nothing was changed: %d of %d rows would be imported, making %s, %s and %s; %s refused.",
			ok, rep.Rows, plural(rep.TeamsMade, "team"), plural(rep.AccountsMade, "account"),
			plural(rep.MembersAdded, "membership for an existing account"), plural(rep.RowsRefused, "row")) + adoptedSummary(rep, "would take over")
	}
	mail := "no set-your-password emails sent (--no-mail)"
	if opt.Mail != nil {
		mail = fmt.Sprintf("%s sent, %d failed", plural(rep.MailSent, "set-your-password email"), len(rep.MailFailures))
	}
	return fmt.Sprintf("Imported %d of %d rows: made %s, %s and %s; %s refused; %s.",
		ok, rep.Rows, plural(rep.TeamsMade, "team"), plural(rep.AccountsMade, "account"),
		plural(rep.MembersAdded, "membership for an existing account"), plural(rep.RowsRefused, "row"), mail) + adoptedSummary(rep, "took over")
}

// adoptedSummary tells how many existing teams the import took over (or
// would), or nothing when none.
func adoptedSummary(rep *console.ImportReport, verb string) string {
	if rep.TeamsAdopted == 0 {
		return ""
	}
	return fmt.Sprintf(" It %s %s that already existed, for their companies.", verb, plural(rep.TeamsAdopted, "team"))
}

func plural(n int, one string) string {
	if n == 1 {
		return "1 " + one
	}
	switch one {
	case "membership for an existing account":
		return fmt.Sprintf("%d memberships for existing accounts", n)
	case "set-your-password email":
		return fmt.Sprintf("%d set-your-password emails", n)
	}
	return fmt.Sprintf("%d %ss", n, one)
}
