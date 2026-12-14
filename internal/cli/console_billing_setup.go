package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/hatch-work/hatchyard/internal/console"
	"github.com/hatch-work/hatchyard/internal/secretfile"
	"github.com/hatch-work/hatchyard/internal/stripe"
)

const consoleBillingSetupUsage = `Usage: hatchyard console billing-setup [--live]

Puts the console's plans and its webhook into Stripe, so billing can run.
Run it once before turning billing on, and again after a plan's price
changes. Running it again creates nothing new.

For each plan, monthly and yearly, it keeps the Stripe price that already
has the plan's lookup key and the right amount. It creates the price when
there is none, and when the amount changed it creates a new price and moves
the lookup key to it. Customers already paying stay on their old price.

It creates the webhook endpoint at <public URL>/api/stripe/webhook when
there is none, and writes its signing secret to the webhook secret file.
The secret is never printed.

It runs in Stripe's test mode: a live key is refused unless --live is given.

It reads:
  HATCHYARD_CONSOLE_STRIPE_KEY_FILE    a file holding the Stripe secret key
                                       (default <data>/secrets/stripe-key)
  HATCHYARD_CONSOLE_STRIPE_KEY         the Stripe secret key itself, instead of a file
                                       (setting both is an error)
  HATCHYARD_CONSOLE_PUBLIC_URL         the console's https address
  HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE
                                       where the webhook signing secret is written, if that file
                                       does not exist yet (default <data>/secrets/stripe-webhook-secret;
                                       the secrets folder is made, mode 0700, when missing)
  HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET
                                       when set, no file is written: you keep this variable
                                       matching the endpoint's signing secret in the Stripe dashboard
                                       (setting it and the _FILE variable is an error)
  HATCHYARD_CONSOLE_DB                 the console database; <data> is its folder
                                       (default /var/lib/hatchyard)

Run as root, it gives the folder and the file it makes to the owner of the
console database, so the console can read them.
`

// billingSetupStripeBase overrides Stripe's address. Tests point it at
// stripetest; "" is Stripe itself.
var billingSetupStripeBase = ""

// runConsoleBillingSetup is `hatchyard console billing-setup`. It never
// prints the Stripe key or the webhook signing secret.
func runConsoleBillingSetup(ctx context.Context, args []string, io IO) int {
	fs := newFlagSet("console billing-setup", io)
	fs.Usage = func() { fmt.Fprint(io.Stderr, consoleBillingSetupUsage) }
	live := fs.Bool("live", false, "")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return fail(io, errors.New("console billing-setup takes only --live (see hatchyard console billing-setup -h)"))
	}
	dir := consoleSecretsDir()
	key, err := stripeKeySetting()
	if err != nil {
		return fail(io, err)
	}
	if !key.Set() {
		return fail(io, fmt.Errorf("put the Stripe secret key in %s (readable only by its owner: chmod 600), set %s to a file holding it, or set %s to the key", key.Default, envStripeKeyFile, envStripeKey))
	}
	// The webhook secret may sit in a variable; then no file is written.
	if err := secretfile.OnlyOne(envStripeWebhookFile, os.Getenv(envStripeWebhookFile), envStripeWebhook, os.Getenv(envStripeWebhook)); err != nil {
		return fail(io, err)
	}
	secretInEnv := strings.TrimSpace(os.Getenv(envStripeWebhook)) != ""
	publicURL := os.Getenv("HATCHYARD_CONSOLE_PUBLIC_URL")
	if publicURL == "" {
		return fail(io, errors.New("set HATCHYARD_CONSOLE_PUBLIC_URL to the console's https address, such as https://console.example.com; the webhook endpoint is made under it"))
	}
	if err := console.CheckPublicURL(publicURL); err != nil {
		return fail(io, err)
	}
	// The secret goes to the file the console reads: the variable's, or the
	// default in the secrets folder, which is made when it is missing.
	secretFile := strings.TrimSpace(os.Getenv(envStripeWebhookFile))
	inSecretsDir := secretFile == ""
	if inSecretsDir {
		secretFile = filepath.Join(dir, stripeWebhookName)
	}
	client, err := newStripeClient(key, billingSetupStripeBase)
	if err != nil {
		return fail(io, err)
	}
	if client.Live() && !*live {
		return fail(io, fmt.Errorf("%s holds a live Stripe key, but billing-setup runs in test mode by default. Use a test key (sk_test_), or add --live to set up real payments. Nothing was changed in Stripe.", key.Source()))
	}
	mode := "test mode"
	if client.Live() {
		mode = "live mode"
	}
	fmt.Fprintf(io.Stdout, "Setting up billing in Stripe (%s).\n", mode)
	// Every key this run sends ends in a nonce of its own. Stripe keeps a
	// key's answer for 24 hours, so a key reused by a later run would get
	// back an object deleted since, and nothing would be made. Runs never
	// need to share keys: each reads what Stripe has before making anything.
	run, err := runNonce()
	if err != nil {
		return fail(io, err)
	}

	// Read the webhook endpoint first, so a refusal changes nothing.
	hookURL := strings.TrimRight(publicURL, "/") + console.StripeWebhookPath
	endpoints, err := client.ListWebhookEndpoints(ctx)
	if err != nil {
		return fail(io, fmt.Errorf("the webhook endpoints could not be read from Stripe: %w", err))
	}
	var existing *stripe.WebhookEndpoint
	for i := range endpoints {
		if endpoints[i].URL == hookURL {
			existing = &endpoints[i]
			break
		}
	}
	if existing != nil && existing.APIVersion != stripe.APIVersion {
		version := existing.APIVersion
		if version == "" {
			version = "your account's default"
		}
		return fail(io, fmt.Errorf("The webhook endpoint uses API version %s; this console needs %s. Delete that endpoint in Stripe, then run billing-setup again.", version, stripe.APIVersion))
	}

	if err := setUpPrices(ctx, client, io, run); err != nil {
		return fail(io, err)
	}

	events := console.StripeWebhookEvents()
	if existing != nil {
		fmt.Fprintf(io.Stdout, "Webhook endpoint %s: kept.\n", hookURL)
		var absent []string
		for _, e := range events {
			if !slices.Contains(existing.EnabledEvents, e) && !slices.Contains(existing.EnabledEvents, "*") {
				absent = append(absent, e)
			}
		}
		if len(absent) > 0 {
			fmt.Fprintf(io.Stdout, "It does not send %s. Add them to the endpoint in the Stripe dashboard.\n", strings.Join(absent, ", "))
		}
		if existing.Status != "" && existing.Status != "enabled" {
			fmt.Fprintf(io.Stdout, "It is %s in Stripe. Turn it on in the Stripe dashboard, or Stripe sends the console nothing.\n", existing.Status)
		}
	} else {
		ep, err := client.CreateWebhookEndpoint(ctx, hookURL, events, "webhook:"+hookURL+":"+run)
		if err != nil {
			return fail(io, fmt.Errorf("the webhook endpoint could not be made in Stripe: %w", err))
		}
		// Believe the account, not the answer: only an endpoint the account
		// lists sends events.
		after, err := client.ListWebhookEndpoints(ctx)
		if err != nil {
			return fail(io, fmt.Errorf("the webhook endpoint was made, but the endpoints could not be read back from Stripe to check it: %w. Run billing-setup again.", err))
		}
		if !slices.ContainsFunc(after, func(e stripe.WebhookEndpoint) bool { return e.ID == ep.ID && e.URL == hookURL }) {
			return fail(io, fmt.Errorf("Stripe answered that the webhook endpoint %s was made, but it is not in the account. Nothing was written to the webhook secret file. Run billing-setup again.", hookURL))
		}
		fmt.Fprintf(io.Stdout, "Webhook endpoint %s: created.\n", hookURL)
		var writeErr error
		if !secretInEnv {
			writeErr = writeNewSecretFile(secretFile, ep.SigningSecret(), consoleDBPath(), inSecretsDir)
		}
		switch err := writeErr; {
		case secretInEnv:
			fmt.Fprintf(io.Stdout, "%s is already set, so the signing secret was not written to a file. Keep that variable the same as the new endpoint's signing secret in the Stripe dashboard.\n", envStripeWebhook)
		case errors.Is(err, os.ErrExist):
			fmt.Fprintln(io.Stdout, "The webhook secret file already exists; it was kept. Put the new endpoint's secret in it from the Stripe dashboard.")
		case err != nil:
			return fail(io, fmt.Errorf("the webhook signing secret could not be written to %s (%v). Copy the new endpoint's secret into that file from the Stripe dashboard.", secretFile, err))
		default:
			fmt.Fprintf(io.Stdout, "Saved the webhook signing secret to %s.\n", secretFile)
		}
	}
	fmt.Fprintln(io.Stdout, `One setting must be made by hand, as Stripe's API cannot set it: in the Stripe dashboard, under Billing, Revenue recovery, Retries, set what happens after all retries fail to "mark the subscription as unpaid".`)
	return 0
}

// setUpPrices makes Stripe hold every price of the catalogue under its
// lookup key, and prints what it did with each.
func setUpPrices(ctx context.Context, c *stripe.Client, io IO, run string) error {
	prices := console.StripePrices()
	found := make([]*stripe.Price, len(prices))
	// The product of each plan: the one its prices already name, if any.
	products := map[string]string{}
	for i, p := range prices {
		pr, err := c.PriceByLookupKey(ctx, p.LookupKey)
		switch {
		case errors.Is(err, stripe.ErrPriceNotFound):
		case err != nil:
			return fmt.Errorf("the price %s could not be read from Stripe: %w", p.LookupKey, err)
		default:
			found[i] = pr
			if products[p.PlanID] == "" && pr.Product != "" {
				products[p.PlanID] = string(pr.Product)
			}
		}
	}
	tw := tabwriter.NewWriter(io.Stdout, 0, 4, 2, ' ', 0)
	defer tw.Flush()
	for i, p := range prices {
		pr := found[i]
		if pr != nil && samePrice(pr, p) {
			fmt.Fprintf(tw, "%s\t%s\t%s\tkept\n", p.LookupKey, p.PlanName, dollars(p.Cents, p.Interval))
			continue
		}
		if products[p.PlanID] == "" {
			prod, err := c.CreateProduct(ctx, stripe.ProductParams{Name: p.PlanName, Metadata: map[string]string{"hatchyard_plan": p.PlanID}}, "product:"+p.PlanID+":"+run)
			if err != nil {
				return fmt.Errorf("the product for the %s plan could not be made in Stripe: %w", p.PlanName, err)
			}
			products[p.PlanID] = prod.ID
		}
		made, err := c.CreatePrice(ctx, stripe.PriceParams{
			Product: products[p.PlanID], Currency: "usd", UnitAmount: p.Cents, Interval: p.Interval,
			LookupKey: p.LookupKey, TransferLookupKey: pr != nil,
		}, fmt.Sprintf("price:%s:%d:%s", p.LookupKey, p.Cents, run))
		if err != nil {
			return fmt.Errorf("the price %s could not be made in Stripe: %w", p.LookupKey, err)
		}
		// Checkout finds the price by its lookup key, so check that the key
		// now names the price just made.
		now, err := c.PriceByLookupKey(ctx, p.LookupKey)
		if err != nil && !errors.Is(err, stripe.ErrPriceNotFound) {
			return fmt.Errorf("the price %s was made, but could not be read back from Stripe to check it: %w. Run billing-setup again.", p.LookupKey, err)
		}
		if err != nil || now.ID != made.ID {
			return fmt.Errorf("Stripe answered that the price %s was made, but its lookup key does not name it. Run billing-setup again.", p.LookupKey)
		}
		if pr == nil {
			fmt.Fprintf(tw, "%s\t%s\t%s\tcreated\n", p.LookupKey, p.PlanName, dollars(p.Cents, p.Interval))
		} else {
			fmt.Fprintf(tw, "%s\t%s\t%s\tmoved from %s\n", p.LookupKey, p.PlanName, dollars(p.Cents, p.Interval), stripePriceWords(pr))
		}
	}
	return nil
}

// runNonce is a random word that ends every idempotency key of one run.
func runNonce() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("no random run number could be made: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// samePrice reports whether Stripe's price is the catalogue's: the same
// amount, in US dollars, billed every month or every year.
func samePrice(pr *stripe.Price, p console.StripePrice) bool {
	return pr.UnitAmount != nil && *pr.UnitAmount == p.Cents && pr.Currency == "usd" &&
		pr.Recurring != nil && pr.Recurring.Interval == p.Interval && pr.Recurring.IntervalCount <= 1
}

// dollars is an amount in cents with its interval, such as "$19.00 a month".
func dollars(cents int64, interval string) string {
	return fmt.Sprintf("$%d.%02d a %s", cents/100, cents%100, interval)
}

// stripePriceWords describes a price billing-setup replaces.
func stripePriceWords(pr *stripe.Price) string {
	amount := "no amount"
	if pr.UnitAmount != nil {
		amount = fmt.Sprintf("%d.%02d %s", *pr.UnitAmount/100, *pr.UnitAmount%100, strings.ToUpper(pr.Currency))
	}
	interval := "one-off"
	if pr.Recurring != nil {
		interval = "a " + pr.Recurring.Interval
		if pr.Recurring.IntervalCount > 1 {
			interval = fmt.Sprintf("every %d %ss", pr.Recurring.IntervalCount, pr.Recurring.Interval)
		}
	}
	return amount + " " + interval
}

// writeNewSecretFile writes secret to path, readable by its owner only. It
// never replaces a file or follows a symbolic link: when path exists it
// returns an error that is os.ErrExist. With inSecretsDir, path is the
// default file and its folder is made when missing (createSecretFile). Run
// as root, the folder it makes and the file are given to the owner of the
// console database, so the console can read them.
func writeNewSecretFile(path, secret, dbPath string, inSecretsDir bool) error {
	if secret == "" {
		return errors.New("Stripe sent no signing secret")
	}
	return createSecretFile(path, secret+"\n", dbPath, inSecretsDir)
}

// noDataFolder says the folder the secrets folder goes in is missing.
func noDataFolder(dir string) error {
	return fmt.Errorf("the console's data folder %s does not exist; start the console once, or set HATCHYARD_CONSOLE_DB", filepath.Dir(dir))
}

// symlinkRefused refuses a symbolic link where billing-setup writes.
func symlinkRefused(path string) error {
	return fmt.Errorf("%s is a symbolic link; billing-setup writes secrets only into real files and folders. Remove the link and run billing-setup again", path)
}
