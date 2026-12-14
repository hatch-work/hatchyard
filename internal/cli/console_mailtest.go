package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hatch-work/hatchyard/internal/mail"
)

const consoleMailTestUsage = `Usage: hatchyard console mail-test --to ADDRESS

Sends one short test email to ADDRESS with the console's mail settings, the
same ones the console uses, so you can check them before people need a
password reset link. It prints the mail server it used and never prints the
password.

It reads the same settings as the console: HATCHYARD_CONSOLE_SMTP_USER,
HATCHYARD_CONSOLE_SMTP_PASSWORD_FILE or HATCHYARD_CONSOLE_SMTP_PASSWORD (or
smtp-user and smtp-password in <data>/secrets), HATCHYARD_CONSOLE_SMTP_HOST or
HATCHYARD_CONSOLE_SMTP_REGION, HATCHYARD_CONSOLE_SMTP_PORT, and
HATCHYARD_CONSOLE_SMTP_FROM or HATCHYARD_CONSOLE_PUBLIC_URL.
`

// mailTestSubject is the subject of the test email.
const mailTestSubject = "Hatchyard console mail test"

// mailTestAdjust changes the loaded mail settings before sending. Tests use
// it to trust the fake server's certificate; nil changes nothing.
var mailTestAdjust func(*mail.Config)

// runConsoleMailTest is `hatchyard console mail-test --to ADDRESS`.
func runConsoleMailTest(ctx context.Context, args []string, io IO) int {
	fs := newFlagSet("console mail-test", io)
	fs.Usage = func() { fmt.Fprint(io.Stderr, consoleMailTestUsage) }
	to := fs.String("to", "", "")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return fail(io, errors.New("console mail-test takes only --to ADDRESS (see hatchyard console mail-test -h)"))
	}
	addr := strings.TrimSpace(*to)
	if addr == "" {
		return fail(io, errors.New("say where to send the test email: hatchyard console mail-test --to person@example.com"))
	}
	if !mail.ValidAddress(addr) {
		return fail(io, errors.New("--to must be one plain email address, such as person@example.com"))
	}
	cfg, on, err := consoleMailConfig()
	if err != nil {
		return fail(io, err)
	}
	if !on {
		return fail(io, fmt.Errorf("mail is not set up: set %s and %s (or %s), or put smtp-user and smtp-password in %s", mail.EnvUser, mail.EnvPasswordFile, mail.EnvPassword, consoleSecretsDir()))
	}
	if mailTestAdjust != nil {
		mailTestAdjust(&cfg)
	}
	err = mail.New(cfg).Send(ctx, mail.Message{
		To:      addr,
		Subject: mailTestSubject,
		Text:    "This is a test email from the Hatchyard console. Its mail settings work.\n",
	})
	if err != nil {
		return fail(io, fmt.Errorf("the test email was not sent through %s:%s: %v. Check %s, %s and the password (%s or %s), and that %s may send from %s.",
			cfg.Host, cfg.Port, err, mail.EnvHost, mail.EnvPort, mail.EnvPasswordFile, mail.EnvPassword, mail.EnvUser, cfg.From))
	}
	fmt.Fprintf(io.Stdout, "Sent to %s through %s:%s.\n", addr, cfg.Host, cfg.Port)
	return 0
}
