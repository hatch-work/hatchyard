package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hatch-work/hatchyard/internal/console"
	"github.com/hatch-work/hatchyard/internal/mail"
	"github.com/hatch-work/hatchyard/internal/obs"
	"github.com/hatch-work/hatchyard/internal/registrar"
	"github.com/hatch-work/hatchyard/internal/secretfile"
	"github.com/hatch-work/hatchyard/internal/stripe"
)

func init() {
	Register(Command{Name: "console", Summary: "Run the hosted web console", Run: runConsole})
}

// newConsole builds the console server. Tests replace it.
var newConsole = console.New

func runConsole(args []string, io IO) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runConsoleContext(ctx, args, io)
}

// consoleListen is the address to listen on: PORT (set by container hosts)
// wins over the port of HATCHYARD_CONSOLE_LISTEN, which defaults to :8080.
// The host part of HATCHYARD_CONSOLE_LISTEN is kept, so 127.0.0.1 stays on
// this machine only (and a test never opens a port on every network).
func consoleListen() string {
	listen := envOr("HATCHYARD_CONSOLE_LISTEN", ":8080")
	if port := os.Getenv("PORT"); port != "" {
		host, _, err := net.SplitHostPort(listen)
		if err != nil {
			host = ""
		}
		return net.JoinHostPort(host, port)
	}
	return listen
}

// consoleProxyHops is how many trusted proxies stand in front of the console:
// 0 unless HATCHYARD_CONSOLE_TRUST_PROXY=1, then HATCHYARD_CONSOLE_TRUST_PROXY_HOPS
// (default 1).
func consoleProxyHops() (int, error) {
	if os.Getenv("HATCHYARD_CONSOLE_TRUST_PROXY") != "1" {
		return 0, nil
	}
	raw := envOr("HATCHYARD_CONSOLE_TRUST_PROXY_HOPS", "1")
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 10 {
		return 0, fmt.Errorf("HATCHYARD_CONSOLE_TRUST_PROXY_HOPS must be the number of proxies in front of the console, from 1 to 10 (got %q)", raw)
	}
	return n, nil
}

// consoleAllowPrivateGateways reads HATCHYARD_CONSOLE_ALLOW_PRIVATE_GATEWAYS:
// unset, empty or 0 is off, 1 is on, anything else is a mistake.
func consoleAllowPrivateGateways() (bool, error) {
	switch v := os.Getenv("HATCHYARD_CONSOLE_ALLOW_PRIVATE_GATEWAYS"); v {
	case "", "0":
		return false, nil
	case "1":
		return true, nil
	default:
		return false, fmt.Errorf("HATCHYARD_CONSOLE_ALLOW_PRIVATE_GATEWAYS must be 1 (allow gateways on private networks) or 0 (got %q)", v)
	}
}

// consoleTestRuns reads the test run settings: HATCHYARD_CONSOLE_TESTRUNS
// (on, the default, or off), HATCHYARD_CONSOLE_TESTRUN_HOUR (the UTC hour
// of the nightly run, default 4) and HATCHYARD_CONSOLE_TESTRUN_SIZE (the
// test server's size, default s-4vcpu-8gb).
func consoleTestRuns() (console.TestRunConfig, error) {
	cfg := console.TestRunConfig{Hour: 4, Size: envOr("HATCHYARD_CONSOLE_TESTRUN_SIZE", "s-4vcpu-8gb")}
	switch v := os.Getenv("HATCHYARD_CONSOLE_TESTRUNS"); v {
	case "", "on":
	case "off":
		cfg.Off = true
	default:
		return cfg, fmt.Errorf("HATCHYARD_CONSOLE_TESTRUNS must be on or off (got %q)", v)
	}
	if raw := os.Getenv("HATCHYARD_CONSOLE_TESTRUN_HOUR"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > 23 {
			return cfg, fmt.Errorf("HATCHYARD_CONSOLE_TESTRUN_HOUR must be the UTC hour of the nightly test run, from 0 to 23 (got %q)", raw)
		}
		cfg.Hour = n
	}
	if !testRunSizeShape.MatchString(cfg.Size) {
		return cfg, fmt.Errorf("HATCHYARD_CONSOLE_TESTRUN_SIZE must be a DigitalOcean size such as s-4vcpu-8gb (got %q)", cfg.Size)
	}
	return cfg, nil
}

// testRunSizeShape is a DigitalOcean size slug.
var testRunSizeShape = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,40}$`)

// consoleOIDCDevClients reads HATCHYARD_CONSOLE_OIDC_DEV_CLIENTS: unset,
// empty or 0 is off, 1 accepts dev sign-in clients, anything else is a
// mistake.
func consoleOIDCDevClients() (bool, error) {
	switch v := os.Getenv("HATCHYARD_CONSOLE_OIDC_DEV_CLIENTS"); v {
	case "", "0":
		return false, nil
	case "1":
		return true, nil
	default:
		return false, fmt.Errorf("HATCHYARD_CONSOLE_OIDC_DEV_CLIENTS must be 1 (accept dev sign-in clients) or 0 (got %q)", v)
	}
}

// consoleDefaultDB is the console database when HATCHYARD_CONSOLE_DB is
// unset.
const consoleDefaultDB = "/var/lib/hatchyard/console.db"

// consoleDBPath is the console database file.
func consoleDBPath() string { return envOr("HATCHYARD_CONSOLE_DB", consoleDefaultDB) }

// consoleSecretsDir is the folder of the console's secret files: secrets
// next to the database. A feature turns on when its files are there, so a
// production console needs no variables for billing, mail or domains.
func consoleSecretsDir() string { return filepath.Join(filepath.Dir(consoleDBPath()), "secrets") }

// The default secret files, in consoleSecretsDir.
const (
	stripeKeyName        = "stripe-key"
	stripeWebhookName    = "stripe-webhook-secret"
	registrarUserName    = "registrar-user"
	registrarTokenName   = "registrar-token"
	envStripeKeyFile     = "HATCHYARD_CONSOLE_STRIPE_KEY_FILE"
	envStripeKey         = "HATCHYARD_CONSOLE_STRIPE_KEY"
	envStripeWebhookFile = "HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE"
	envStripeWebhook     = "HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET"
	envRegistrarUser     = "HATCHYARD_CONSOLE_REGISTRAR_USER"
	envRegistrarToken    = "HATCHYARD_CONSOLE_REGISTRAR_TOKEN_FILE"
)

// stripeKeySetting finds the Stripe secret key, in this order: the file
// HATCHYARD_CONSOLE_STRIPE_KEY_FILE names, the key HATCHYARD_CONSOLE_STRIPE_KEY
// holds, then stripe-key in the secrets folder when it exists. Setting both
// variables is an error. The console and billing-setup both use it.
func stripeKeySetting() (secretfile.Setting, error) {
	return secretfile.PathOrSecret(envStripeKeyFile, os.Getenv(envStripeKeyFile), envStripeKey, os.Getenv(envStripeKey),
		filepath.Join(consoleSecretsDir(), stripeKeyName))
}

// stripeWebhookSetting finds the webhook signing secret the same way:
// HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE, then
// HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET, then stripe-webhook-secret in the
// secrets folder.
func stripeWebhookSetting() (secretfile.Setting, error) {
	return secretfile.PathOrSecret(envStripeWebhookFile, os.Getenv(envStripeWebhookFile), envStripeWebhook, os.Getenv(envStripeWebhook),
		filepath.Join(consoleSecretsDir(), stripeWebhookName))
}

// newStripeClient makes a Stripe client with the key from stripeKeySetting.
// base is Stripe's address, "" for Stripe itself. Errors name the variable
// or the file, never the key.
func newStripeClient(key secretfile.Setting, base string) (*stripe.Client, error) {
	v, inline := key.Secret()
	if !inline {
		return stripe.New(stripe.Config{KeyFile: key.Value, BaseURL: base})
	}
	c, err := stripe.New(stripe.Config{Key: v, BaseURL: base})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", envStripeKey, err)
	}
	return c, nil
}

// newStripeWebhook makes the webhook signature check with the secret from
// stripeWebhookSetting. Errors never hold the secret.
func newStripeWebhook(secret secretfile.Setting) (*stripe.Webhook, error) {
	v, inline := secret.Secret()
	if !inline {
		return stripe.NewWebhook(secret.Value)
	}
	w, err := stripe.NewWebhookSecret(v)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", envStripeWebhook, err)
	}
	return w, nil
}

// consoleMailConfig reads the SMTP settings (mail.ConfigFromEnv): the user
// and the password from their variables or from smtp-user and smtp-password
// in the secrets folder. The console and mail-test both use it.
func consoleMailConfig() (mail.Config, bool, error) {
	return mail.ConfigFromEnv(os.Getenv, consoleSecretsDir())
}

// consoleMail is the console's mail (consoleMailConfig). With neither user
// nor password it is off (nil, no error); an incomplete or wrong setup is an
// error that says which setting to check.
func consoleMail() (mail.Sender, error) {
	cfg, on, err := consoleMailConfig()
	if err != nil || !on {
		return nil, err
	}
	return mail.New(cfg), nil
}

// startupMail is consoleMail at start-up. An incomplete or wrong mail setup
// does not stop the console: it logs one Warn line naming the setting (never
// a value) and runs with mail off, so emails wait in the outbox. Only the
// mistakes mail.MustStop names stop it.
func startupMail(logger *slog.Logger) (mail.Sender, error) {
	m, err := consoleMail()
	if err == nil {
		return m, nil
	}
	if mail.MustStop(err) {
		return nil, err
	}
	logger.Warn("mail is off: " + err.Error() + ". Emails wait in the outbox until mail is set up; check it with hatchyard console mail-test --to <address>.")
	return nil, nil
}

// billingHalfSet is consoleBilling's answer when only one of the key and
// the webhook secret is set: the usual state between setting the key and
// running billing-setup, which writes the secret.
type billingHalfSet struct{ err error }

func (e billingHalfSet) Error() string { return e.err.Error() }
func (e billingHalfSet) Unwrap() error { return e.err }

// startupBilling is consoleBilling at start-up: a half-set billing (the
// key without its webhook secret, or the other way round) logs one Warn
// and runs with billing off, so the console stays up and billing-setup
// can be run in it. Any other billing error stops the start.
func startupBilling(logger *slog.Logger) (*console.BillingConfig, error) {
	b, err := consoleBilling()
	var half billingHalfSet
	if errors.As(err, &half) {
		logger.Warn("billing is off: " + half.Error() + " Run hatchyard console billing-setup to finish it.")
		return nil, nil
	}
	return b, err
}

// consoleBilling reads the billing settings: the Stripe key
// (stripeKeySetting) and the webhook signing secret (stripeWebhookSetting),
// each from a file or a variable. With neither, billing is off (nil); one
// alone is an error. The key decides the mode: sk_live_ and rk_live_ keys
// are live (real cards are charged), test keys are test mode. The key and
// the secret are never printed.
func consoleBilling() (*console.BillingConfig, error) {
	key, err := stripeKeySetting()
	if err != nil {
		return nil, err
	}
	secret, err := stripeWebhookSetting()
	if err != nil {
		return nil, err
	}
	if on, err := secretfile.Pair("billing", key, secret); !on {
		if err != nil {
			return nil, billingHalfSet{err}
		}
		return nil, nil
	}
	client, err := newStripeClient(key, "")
	if err != nil {
		return nil, err
	}
	hook, err := newStripeWebhook(secret)
	if err != nil {
		return nil, err
	}
	return &console.BillingConfig{Stripe: client, Webhook: hook}, nil
}

// warnBilling logs, at start-up, a Warn line when billing charges real
// cards and one when billing is on without mail.
func warnBilling(logger *slog.Logger, billing *console.BillingConfig, mailOn bool) {
	if billing == nil {
		return
	}
	if billing.Stripe.Live() {
		logger.Warn("Stripe is in live mode: real cards are charged.")
	}
	if !mailOn {
		logger.Warn("billing is on but mail is not set up (HATCHYARD_CONSOLE_SMTP_USER and HATCHYARD_CONSOLE_SMTP_PASSWORD_FILE or HATCHYARD_CONSOLE_SMTP_PASSWORD, or smtp-user and smtp-password in " + consoleSecretsDir() + "): billing emails wait in the outbox until SMTP is set up")
	}
}

// consoleFeatures is the start-up line naming the features that are on. It
// holds no secrets.
func consoleFeatures(billing, mail, domains bool) string {
	var on []string
	if billing {
		on = append(on, "billing")
	}
	if mail {
		on = append(on, "mail")
	}
	if domains {
		on = append(on, "domain buying")
	}
	if len(on) == 0 {
		return "features on: none (no secret files in " + consoleSecretsDir() + ")"
	}
	return "features on: " + strings.Join(on, ", ")
}

// consoleDomains reads the domain buying settings: the registrar user and
// token file, from HATCHYARD_CONSOLE_REGISTRAR_USER and
// HATCHYARD_CONSOLE_REGISTRAR_TOKEN_FILE or, when those are unset,
// registrar-user and registrar-token in the secrets folder. With neither,
// domain buying is off (nil); one alone is an error. The registrar's sandbox
// is used unless HATCHYARD_CONSOLE_REGISTRAR_SANDBOX=false. Domains are paid
// for through Stripe, so billing must be on. The token is read from the file
// and never printed.
func consoleDomains(billing *console.BillingConfig) (*console.DomainsConfig, error) {
	dir := consoleSecretsDir()
	user, err := secretfile.Value(envRegistrarUser, os.Getenv(envRegistrarUser), filepath.Join(dir, registrarUserName))
	if err != nil {
		return nil, err
	}
	token, err := secretfile.Path(envRegistrarToken, os.Getenv(envRegistrarToken), filepath.Join(dir, registrarTokenName))
	if err != nil {
		return nil, err
	}
	if on, err := secretfile.Pair("domain buying", token, user); !on {
		return nil, err
	}
	sandbox := true
	switch v := os.Getenv("HATCHYARD_CONSOLE_REGISTRAR_SANDBOX"); v {
	case "", "true":
	case "false":
		sandbox = false
	default:
		return nil, fmt.Errorf("HATCHYARD_CONSOLE_REGISTRAR_SANDBOX must be true (the registrar's sandbox, no real money) or false (register real domains) (got %q)", v)
	}
	if billing == nil {
		return nil, fmt.Errorf("domain buying needs billing, because customers pay for domains through Stripe: put the Stripe key and webhook secret in %s and %s (or set %s and %s, or %s and %s), or remove the registrar settings",
			filepath.Join(dir, stripeKeyName), filepath.Join(dir, stripeWebhookName), envStripeKeyFile, envStripeWebhookFile, envStripeKey, envStripeWebhook)
	}
	client, err := registrar.New(registrar.Config{User: user.Value, TokenFile: token.Value, Production: !sandbox})
	if err != nil {
		return nil, err
	}
	return &console.DomainsConfig{Registrar: client}, nil
}

// consoleProvision reads the ordering settings. With no
// HATCHYARD_CONSOLE_DO_TOKEN_FILE, ordering is off (nil). The token is read
// from the file and never printed.
func consoleProvision() (*console.ProvisionConfig, error) {
	// One of the two name settings alone is a mistake, with ordering on or
	// off.
	if (os.Getenv("HATCHYARD_WORKSPACE_DOMAIN") == "") != (os.Getenv("HATCHYARD_CONSOLE_DO_DNS_TOKEN_FILE") == "") {
		return nil, errors.New("Set both HATCHYARD_WORKSPACE_DOMAIN and HATCHYARD_CONSOLE_DO_DNS_TOKEN_FILE, or neither.")
	}
	path := os.Getenv("HATCHYARD_CONSOLE_DO_TOKEN_FILE")
	if path == "" {
		return nil, nil
	}
	tok, err := console.LoadDOToken(path)
	if err != nil {
		return nil, err
	}
	maxServers, err := envCount("HATCHYARD_CONSOLE_DO_MAX_SERVERS", 10, 10000)
	if err != nil {
		return nil, err
	}
	maxOrders, err := envCount("HATCHYARD_CONSOLE_DO_MAX_ORDERS_PER_HOUR", 10, 10000)
	if err != nil {
		return nil, err
	}
	retention, err := envCount("HATCHYARD_CONSOLE_DO_FAILED_RETENTION_HOURS", 24, 24*90)
	if err != nil {
		return nil, err
	}
	names, err := consoleNames()
	if err != nil {
		return nil, err
	}
	return &console.ProvisionConfig{
		Names:            names,
		DO:               console.NewDigitalOcean(tok),
		Region:           envOr("HATCHYARD_CONSOLE_DO_REGION", "nyc3"),
		Size:             envOr("HATCHYARD_CONSOLE_DO_SIZE", "s-4vcpu-8gb"),
		Image:            envOr("HATCHYARD_CONSOLE_DO_IMAGE", "ubuntu-24-04-x64"),
		Version:          Version,
		MaxServers:       maxServers,
		MaxOrdersPerHour: maxOrders,
		FailedRetention:  time.Duration(retention) * time.Hour,
	}, nil
}

// consoleNames reads the workspace-name settings. Names are on only when both
// HATCHYARD_WORKSPACE_DOMAIN and HATCHYARD_CONSOLE_DO_DNS_TOKEN_FILE are set
// (consoleProvision refuses one alone); otherwise nil. The token is read from the file and never printed.
func consoleNames() (*console.WorkspaceNames, error) {
	domain := os.Getenv("HATCHYARD_WORKSPACE_DOMAIN")
	path := os.Getenv("HATCHYARD_CONSOLE_DO_DNS_TOKEN_FILE")
	if domain == "" || path == "" {
		return nil, nil
	}
	tok, err := console.LoadDOToken(path)
	if err != nil {
		return nil, err
	}
	return &console.WorkspaceNames{DNS: console.NewDigitalOceanDNS(tok), Domain: domain}, nil
}

// envCount reads a whole number from 1 to max, or def when unset.
func envCount(name string, def, max int) (int, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > max {
		return 0, fmt.Errorf("%s must be a whole number from 1 to %d (got %q)", name, max, raw)
	}
	return n, nil
}

// runConsoleContext is console with a caller-controlled lifetime (tests).
// Configuration comes from the environment, so a container host can set it.
func runConsoleContext(ctx context.Context, args []string, io IO) int {
	if len(args) > 0 && args[0] == "oidc" {
		return runConsoleOIDC(ctx, args[1:], io)
	}
	if len(args) > 0 && args[0] == "client" {
		return runConsoleClient(args[1:], io)
	}
	if len(args) > 0 && args[0] == "stats" {
		return runConsoleStats(args[1:], io)
	}
	if len(args) > 0 && args[0] == "import" {
		return runConsoleImport(ctx, args[1:], io)
	}
	if len(args) > 0 && args[0] == "billing-setup" {
		return runConsoleBillingSetup(ctx, args[1:], io)
	}
	if len(args) > 0 && args[0] == "mail-test" {
		return runConsoleMailTest(ctx, args[1:], io)
	}
	logger, shutdown := obs.Setup(obs.OptionsFromEnv("console", Version, io.Stderr))
	defer shutdown()
	fs := newFlagSet("console", io)
	fs.Usage = func() {
		fmt.Fprint(io.Stderr, `Usage: hatchyard console
       hatchyard console oidc rotate --now
       hatchyard console client add|secret|disable|enable|list ...
       hatchyard console stats
       hatchyard console import [--dry-run] [--no-mail] FILE.csv
       hatchyard console billing-setup [--live]
       hatchyard console mail-test --to ADDRESS

Runs the hosted web console. "console oidc rotate --now" replaces the key the
console signs app sign-ins with, at once (see "hatchyard console oidc").
"console client" registers the apps that sign people in with Hatchyard, such
as Hatch, and makes their secrets (see "hatchyard console client").
"console stats" prints counts about the console's database, with no names.
"console import" moves companies and their people from another app, such as
Hatch, into the console as teams and accounts (see "hatchyard console import").
"console billing-setup" puts the plans and the webhook into Stripe before
billing is turned on (see "hatchyard console billing-setup -h").
"console mail-test" sends one test email with the console's mail settings.
The console is configured by environment variables. Billing, mail and domain
buying need none: each turns on when its files are in <data>/secrets, where
<data> is the folder of the database. Secret files must be readable only by
their owner (chmod 600); a variable below overrides its default file.
  HATCHYARD_CONSOLE_PUBLIC_URL         the console's https address (required)
  HATCHYARD_CONSOLE_LISTEN             address to listen on (default :8080; PORT wins)
  HATCHYARD_CONSOLE_DB                 SQLite file (default /var/lib/hatchyard/console.db)
  HATCHYARD_CONSOLE_MASTER_KEY_FILE    master key file, created if missing (default next to the database)
  HATCHYARD_CONSOLE_ADMIN_EMAIL        the first admin's email; a setup token is printed once
  HATCHYARD_CONSOLE_TRUST_PROXY        1 when the console sits behind your container host's proxy:
                                       the client address is then the X-Forwarded-For entry that
                                       proxy appended (the rightmost), never one the client sent
  HATCHYARD_CONSOLE_TRUST_PROXY_HOPS   proxies in that chain (default 1): the entry this many from the right
  HATCHYARD_CONSOLE_ALLOW_PRIVATE_GATEWAYS
                                       1 to let gateway addresses be on private networks (10/8,
                                       192.168/16 and so on), for a console on a LAN; off by default
  HATCHYARD_CONSOLE_DO_TOKEN_FILE      a file holding a DigitalOcean API token; turns on ordering servers
  HATCHYARD_CONSOLE_DO_REGION          the region ordered servers go to (default nyc3)
  HATCHYARD_CONSOLE_DO_SIZE            their size (default s-4vcpu-8gb: the tools and a build need 4 CPUs)
  HATCHYARD_CONSOLE_DO_IMAGE           their image (default ubuntu-24-04-x64)
  HATCHYARD_CONSOLE_DO_MAX_SERVERS     at most this many ordered servers, all accounts together (default 10)
  HATCHYARD_CONSOLE_DO_MAX_ORDERS_PER_HOUR
                                       at most this many orders an hour, all accounts together (default 10)
  HATCHYARD_CONSOLE_DO_FAILED_RETENTION_HOURS
                                       hours a failed or orphaned server is kept before it is deleted (default 24)
  HATCHYARD_WORKSPACE_DOMAIN           the domain (in DigitalOcean) under which ordered workspaces get their own name
  HATCHYARD_CONSOLE_DO_DNS_TOKEN_FILE  file holding a DigitalOcean token with domain:read, domain:create, domain:update and domain:delete
  HATCHYARD_CONSOLE_TESTRUNS           on (the default when ordering is set up) or off: a nightly test server that installs
                                       every catalog app and is deleted again; results on the admin Test runs page
  HATCHYARD_CONSOLE_TESTRUN_HOUR       the UTC hour the nightly test run starts (default 4)
  HATCHYARD_CONSOLE_TESTRUN_SIZE       the test server's size (default s-4vcpu-8gb)
  HATCHYARD_ABUSE_EMAIL                optional: where abuse reports go; published at /.well-known/security.txt
                                       and named in the suspended-workspace banner
  HATCHYARD_CONSOLE_OIDC_DEV_CLIENTS   1 to accept sign-in clients added with --dev (plain http to localhost),
                                       for a console on a developer's machine; never on a console people use
  HATCHYARD_CONSOLE_SMTP_USER          optional: the login for the mail server that sends password reset links
                                       (default: the content of <data>/secrets/smtp-user). Mail is on when the
                                       user and the password are both present. With one alone, or another mail
                                       setting wrong, the console starts with mail off and logs a warning naming
                                       the setting; emails wait in the outbox. Setting both the password and
                                       its file, or a password file every user can read, stops the console.
                                       With neither, the forgotten-password page tells people to ask an admin. The
                                       connection is always encrypted (port 465: TLS from the start; any other
                                       port: STARTTLS). Check it with: hatchyard console mail-test --to <address>
  HATCHYARD_CONSOLE_SMTP_PASSWORD_FILE a file holding the mail server's password (default <data>/secrets/smtp-password)
  HATCHYARD_CONSOLE_SMTP_PASSWORD      the mail server's password itself, instead of a file. Used when
                                       HATCHYARD_CONSOLE_SMTP_PASSWORD_FILE is not set; setting both is an error
  HATCHYARD_CONSOLE_SMTP_REGION        the Amazon SES region (default us-east-2); the mail server is email-smtp.<region>.amazonaws.com
  HATCHYARD_CONSOLE_SMTP_HOST          optional: a different mail server, instead of the one from the region
  HATCHYARD_CONSOLE_SMTP_PORT          optional: the mail server's port (default 587; 465 for TLS from the start)
  HATCHYARD_CONSOLE_SMTP_FROM          optional: the sender address (default noreply@ plus the host of the
                                       console's public address); required if there is no public address
  HATCHYARD_CONSOLE_STRIPE_KEY_FILE    a file holding a Stripe secret key (default <data>/secrets/stripe-key); with
                                       the webhook signing secret, turns on billing (team admins pay for hosting).
                                       Needs ordering servers and workspace names. A test key (sk_test_, rk_test_)
                                       is test mode; a live key (sk_live_, rk_live_) charges real cards
  HATCHYARD_CONSOLE_STRIPE_KEY         the Stripe secret key itself, instead of a file. Used when
                                       HATCHYARD_CONSOLE_STRIPE_KEY_FILE is not set; setting both is an error
  HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE
                                       a file holding the Stripe webhook signing secret (whsec_)
                                       (default <data>/secrets/stripe-webhook-secret; billing-setup writes it)
  HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET
                                       the webhook signing secret itself, instead of a file. Used when
                                       HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE is not set; setting both is an error
  HATCHYARD_CONSOLE_REGISTRAR_USER     the domain registrar's API username (default: the content of
                                       <data>/secrets/registrar-user); with the next one, turns on domain buying
                                       (team admins buy domains). Needs billing
  HATCHYARD_CONSOLE_REGISTRAR_TOKEN_FILE
                                       a file holding the registrar's API token (default <data>/secrets/registrar-token)
  HATCHYARD_CONSOLE_REGISTRAR_SANDBOX  true (the default) uses the registrar's sandbox, where nothing is really
                                       registered; false registers real domains and needs a live Stripe key
  HATCHYARD_SENTRY_ISSUES_URL          optional: your Sentry project's issues address, such as
                                       https://sentry.example.com/organizations/example/issues/; the admin Health page then
                                       links each error to Sentry by its trace ID
`)
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return fail(io, fmt.Errorf("console takes no arguments; it is configured by HATCHYARD_CONSOLE_* environment variables"))
	}
	publicURL := os.Getenv("HATCHYARD_CONSOLE_PUBLIC_URL")
	if publicURL == "" {
		return fail(io, errors.New("set HATCHYARD_CONSOLE_PUBLIC_URL to the console's https address, such as https://console.example.com"))
	}
	dbPath := consoleDBPath()
	keyFile := envOr("HATCHYARD_CONSOLE_MASTER_KEY_FILE", filepath.Join(filepath.Dir(dbPath), "console-master.key"))
	// Check the configuration before touching the volume.
	if err := console.CheckPublicURL(publicURL); err != nil {
		return fail(io, err)
	}
	issuesURL := os.Getenv("HATCHYARD_SENTRY_ISSUES_URL")
	if err := console.CheckSentryIssuesURL(issuesURL); err != nil {
		return fail(io, err)
	}
	sentryDSN := os.Getenv("HATCHYARD_SENTRY_DSN")
	if err := obs.CheckDSN(sentryDSN); err != nil {
		return fail(io, err)
	}
	hops, err := consoleProxyHops()
	if err != nil {
		return fail(io, err)
	}
	allowPrivate, err := consoleAllowPrivateGateways()
	if err != nil {
		return fail(io, err)
	}
	devClients, err := consoleOIDCDevClients()
	if err != nil {
		return fail(io, err)
	}
	provision, err := consoleProvision()
	if err != nil {
		return fail(io, err)
	}
	mailer, err := startupMail(logger)
	if err != nil {
		return fail(io, err)
	}
	billing, err := startupBilling(logger)
	if err != nil {
		return fail(io, err)
	}
	domains, err := consoleDomains(billing)
	if err != nil {
		return fail(io, err)
	}
	testRuns, err := consoleTestRuns()
	if err != nil {
		return fail(io, err)
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		return fail(io, fmt.Errorf("the database folder could not be created: %v", err))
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
	srv, err := newConsole(console.Config{
		Store:      st,
		Sealer:     sealer,
		PublicURL:  publicURL,
		AdminEmail: os.Getenv("HATCHYARD_CONSOLE_ADMIN_EMAIL"),
		AbuseEmail: os.Getenv("HATCHYARD_ABUSE_EMAIL"),
		ProxyHops:  hops,
		Log:        io.Stderr,
		Logger:     logger,

		AllowPrivateGateways: allowPrivate,
		Provision:            provision,
		SentryIssuesURL:      issuesURL,
		SentryDSN:            sentryDSN,
		OIDCDevClients:       devClients,
		Mail:                 mailer,
		Billing:              billing,
		Domains:              domains,
		TestRuns:             testRuns,
	})
	if err != nil {
		return fail(io, err)
	}
	warnBilling(logger, billing, mailer != nil)
	logger.Info(consoleFeatures(billing != nil, mailer != nil, domains != nil))
	if err := srv.PrepareSetup(); err != nil {
		return fail(io, fmt.Errorf("first-admin setup could not be prepared: %v", err))
	}

	listen := consoleListen()
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return fail(io, fmt.Errorf("could not listen on %s: %v", listen, err))
	}
	hs := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	// An Info line through the logger: bare text on stderr is filed by the
	// host at error severity.
	logger.Info(fmt.Sprintf("hatchyard console listening on %s", ln.Addr()))
	// The sweeps stop when the console returns, and it waits for them:
	// none outlives it (it would log or use the store after it).
	ctx, stopSweeps := context.WithCancel(ctx)
	var sweeps sync.WaitGroup
	defer func() {
		stopSweeps()
		sweeps.Wait()
	}()
	background := func(fn func()) {
		sweeps.Add(1)
		go func() {
			defer sweeps.Done()
			fn()
		}()
	}
	background(func() { pruneSessions(ctx, srv, io) })
	background(func() { runTemplates(ctx, srv) })
	if provision != nil {
		background(func() { sweepOrders(ctx, srv) })
		// Test runs (console/testrun.go): a throwaway server on a schedule
		// that tries every catalog app. It runs while turned off too, so a
		// run already going still has its server deleted.
		background(func() { srv.RunTestRuns(ctx) })
	}
	// The email outbox is swept whatever else is set up: every email the
	// console sends goes through it.
	background(func() { sweepMail(ctx, srv) })
	// The domain sweep runs whenever billing is on: with domain buying
	// turned off, orders already paid are still refunded.
	if billing != nil {
		background(func() { sweepDomains(ctx, srv) })
	}
	// The Health sweep runs every console.HealthEvery; its alerts go to
	// Sentry only when HATCHYARD_SENTRY_DSN is set.
	background(func() { srv.SweepHealth(ctx) })
	// The network watch checks every server from the outside every 30
	// seconds and raises console problems, which the Health sweep alerts.
	background(func() { srv.SweepNetwork(ctx) })
	// The issuer sweep tells every hosted server to accept this console's
	// sign-in tokens, every 10 minutes, and removes old MCP sign-ins.
	background(func() { srv.RunIssuerSweep(ctx) })
	// Private app names follow the office connectors (console/privnames.go),
	// every minute and soon after a member changes how an app is reached.
	background(func() { srv.RunPrivateNames(ctx) })
	background(func() { srv.RunCanary(ctx) })
	// The link sweep tells every server where to check in, so a server
	// moved to a new domain is found again (console/checkin.go).
	background(func() { srv.RunLinkSweep(ctx) })
	// The proposal sweep reads the pull requests propose-only callers
	// opened on every server, every 2 minutes, and keeps a review item in
	// the team's Needs you queue until each is merged or closed.
	background(func() { srv.RunProposalSweep(ctx) })
	// The access sweep emails team admins the requests to open private
	// apps (one email per five minutes of them), and takes people off an
	// app when access given for a time ends, every minute.
	background(func() { srv.RunAccessSweep(ctx) })
	// The overview sweep keeps each team's stored read fresh, so the bell,
	// the team overview and search follow the apps without anyone opening
	// the team overview.
	background(func() { srv.RunOverviewSweep(ctx) })
	errc := make(chan error, 1)
	go func() { errc <- hs.Serve(ln) }()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		hs.Shutdown(shutdownCtx)
		return 0
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return 0
		}
		return fail(io, err)
	}
}

// pruneSessions is the console's housekeeping loop. Every minute it reloads
// the sign-in keys, so a rotate --now from the command line reaches the
// running console, removes expired app sign-in requests and refresh grace
// pairs, and writes the summary of failed client sign-ins the audit log did
// not record; at start and every hour it removes expired sessions, app
// tokens and dead app grants, and runs the key sweep (rotation, then
// pruning).
func pruneSessions(ctx context.Context, srv *console.Server, io IO) {
	const hourly = 60 // minutes
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for tick := 0; ; tick++ {
		srv.ReloadSigningKeys(ctx)
		srv.FlushClientAuthAudits()
		if err := srv.PruneAuthRequests(); err != nil {
			fmt.Fprintln(io.Stderr, "hatchyard console: expired app sign-in requests could not be removed: "+err.Error())
		}
		if tick%hourly == 0 {
			if err := srv.PruneSessions(); err != nil {
				fmt.Fprintln(io.Stderr, "hatchyard console: expired sessions could not be removed: "+err.Error())
			}
			srv.SweepSigningKeys(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// sweepOrders runs the ordered-server sweep, then the billing sweep (paid
// orders), at start and every console.SweepEvery. It keeps no state of its
// own, so a restart loses nothing.
func sweepOrders(ctx context.Context, srv *console.Server) {
	t := time.NewTicker(console.SweepEvery)
	defer t.Stop()
	for {
		srv.SweepOrders(ctx)
		srv.SweepBilling(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// sweepMail sends the email outbox's due emails at start and every
// console.SweepEvery. The outbox is in the database, so a restart loses
// nothing.
func sweepMail(ctx context.Context, srv *console.Server) {
	t := time.NewTicker(console.SweepEvery)
	defer t.Stop()
	for {
		srv.SweepMail(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// sweepDomains runs the domain buying sweep (lost payments, registrations
// to try again, refunds) at start and every console.SweepEvery. Everything
// it needs is in the database, so a restart loses nothing.
func sweepDomains(ctx context.Context, srv *console.Server) {
	t := time.NewTicker(console.SweepEvery)
	defer t.Stop()
	for {
		srv.SweepDomains(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// runTemplates moves every running template install one step on, at start
// and every console.TemplateTick. Each install's steps live in the
// console's database, so a restart picks up where it stopped.
func runTemplates(ctx context.Context, srv *console.Server) {
	t := time.NewTicker(console.TemplateTick)
	defer t.Stop()
	for {
		srv.AdvanceTemplates(ctx)
		// Overview keys still to revoke are tried on the same tick.
		srv.RetryOverviewRevokes(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
