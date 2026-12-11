package console

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/hatch-work/hatchyard/internal/mail/mailtest"
	"github.com/hatch-work/hatchyard/internal/stripe"
	"github.com/hatch-work/hatchyard/internal/stripe/stripetest"
)

// Fake Stripe secrets: test-mode shapes, never real.
const (
	testStripeKey     = "sk_test_example"
	testWebhookSecret = "whsec_example"
)

// billingEnv is a console with ordering and workspace names on (orderEnv)
// and billing on against a fake Stripe, with every email recorded.
type billingEnv struct {
	*orderEnv
	stripe *stripetest.Server
	mail   *mailtest.Recorder
	// secretFile holds testWebhookSecret.
	secretFile string
	// prices are the fake's price ids by lookup key.
	prices map[string]string

	adminB  *browser
	members int
}

// newBillingEnv starts a fake Stripe that holds a price for each of the
// catalogue's four lookup keys, at the catalogue's cents, and a console
// whose Config.Billing talks to it.
func newBillingEnv(t *testing.T) *billingEnv {
	t.Helper()
	fake := stripetest.New(t, testStripeKey)
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "stripe.key")
	secretFile := filepath.Join(dir, "stripe-webhook.secret")
	if err := os.WriteFile(keyFile, []byte(testStripeKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretFile, []byte(testWebhookSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := stripe.New(stripe.Config{KeyFile: keyFile, BaseURL: fake.URL})
	if err != nil {
		t.Fatal(err)
	}
	hook, err := stripe.NewWebhook(secretFile)
	if err != nil {
		t.Fatal(err)
	}
	prices := map[string]string{}
	for _, p := range billingPlans {
		prices[lookupKey(p.ID, intervalMonth)] = fake.AddPrice(lookupKey(p.ID, intervalMonth), "usd", p.MonthCents, intervalMonth)
		prices[lookupKey(p.ID, intervalYear)] = fake.AddPrice(lookupKey(p.ID, intervalYear), "usd", p.YearCents, intervalYear)
	}
	rec := &mailtest.Recorder{}
	e := newEnvWith(t, "", func(c *Config) {
		// New needs ordering with names for billing; orderEnvOn then puts
		// its own fakes in their place.
		c.Provision = &ProvisionConfig{DO: newFakeDO(), Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64",
			Names: &WorkspaceNames{DNS: newRecordingDNS(), Domain: "example.com"}}
		c.Billing = &BillingConfig{Stripe: client, Webhook: hook}
		c.Mail = rec
	})
	e.srv.allowLoopbackHTTP = true
	fake.SetNow(e.clock.Now)
	return &billingEnv{orderEnv: orderEnvOn(e), stripe: fake, mail: rec, secretFile: secretFile, prices: prices}
}

// admin is a browser signed in as a team admin whose team has no server,
// the same one on every call.
func (e *billingEnv) admin() *browser {
	e.t.Helper()
	if e.adminB == nil {
		e.adminB, _ = e.signedInBrowser("owner@example.test", "192.0.2.150")
	}
	return e.adminB
}

// memberAs is a browser signed in as a new member of admin's team with
// role.
func (e *billingEnv) memberAs(role Role) *browser {
	e.t.Helper()
	e.members++
	n := strconv.Itoa(e.members)
	days := ""
	if role == RoleContributor {
		days = "30"
	}
	b, _ := joinTeam(e.t, e.admin(), "member"+n+"@example.test", string(role), days, "192.0.2."+strconv.Itoa(150+e.members))
	return b
}
