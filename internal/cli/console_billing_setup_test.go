package cli

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/console"
	"github.com/hatch-work/hatchyard/internal/stripe"
	"github.com/hatch-work/hatchyard/internal/stripe/stripetest"
)

const billingSetupHookURL = "https://console.example.test/api/stripe/webhook"

// billingSetupEnv points billing-setup at a fresh fake that accepts key,
// with the key in a file, and returns the fake and the path of the webhook
// secret file (not made yet).
func billingSetupEnv(t *testing.T, key string) (*stripetest.Server, string) {
	t.Helper()
	fake := stripetest.New(t, key)
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "stripe-key")
	if err := os.WriteFile(keyPath, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	secretPath := filepath.Join(dir, "stripe-webhook-secret")
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY_FILE", keyPath)
	t.Setenv("HATCHYARD_CONSOLE_PUBLIC_URL", "https://console.example.test")
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE", secretPath)
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY", "")
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET", "")
	t.Setenv("HATCHYARD_CONSOLE_DB", filepath.Join(dir, "console.db"))
	old := billingSetupStripeBase
	billingSetupStripeBase = fake.URL
	t.Cleanup(func() { billingSetupStripeBase = old })
	return fake, secretPath
}

// posted counts the POSTs to path.
func posted(fake *stripetest.Server, path string) []stripetest.Request {
	var out []stripetest.Request
	for _, r := range fake.Requests() {
		if r.Method == http.MethodPost && r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

func TestBillingSetupCreatesThenKeeps(t *testing.T) {
	fake, secretPath := billingSetupEnv(t, "sk_test_fakeBillingSetup1")
	code, out, stderr := runCLI("console", "billing-setup")
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(out, "test mode") {
		t.Fatalf("the mode is not said: %q", out)
	}
	prices := posted(fake, "/v1/prices")
	var amounts []string
	for _, r := range prices {
		amounts = append(amounts, r.Form.Get("unit_amount"))
		if r.Form.Get("currency") != "usd" || r.Form.Get("transfer_lookup_key") != "" {
			t.Errorf("price form = %v", r.Form)
		}
	}
	if strings.Join(amounts, ",") != "1900,19000,4900,49000" {
		t.Fatalf("prices created at %v", amounts)
	}
	for i, want := range []string{"hatchyard_standard_month", "hatchyard_standard_year", "hatchyard_plus_month", "hatchyard_plus_year"} {
		if got := prices[i].Form.Get("lookup_key"); got != want {
			t.Errorf("price %d lookup key = %q, want %q", i, got, want)
		}
		if !strings.HasPrefix(prices[i].IdempotencyKey, "price:"+want+":") {
			t.Errorf("price %d idempotency key = %q", i, prices[i].IdempotencyKey)
		}
	}
	if prices[0].Form.Get("recurring[interval]") != "month" || prices[1].Form.Get("recurring[interval]") != "year" {
		t.Fatal("intervals are wrong")
	}
	// One product per plan, shared by its month and year prices.
	if n := len(posted(fake, "/v1/products")); n != 2 {
		t.Fatalf("%d products created, want 2", n)
	}
	if prices[0].Form.Get("product") != prices[1].Form.Get("product") || prices[0].Form.Get("product") == prices[2].Form.Get("product") {
		t.Fatal("prices are not on one product per plan")
	}
	hooks := posted(fake, "/v1/webhook_endpoints")
	if len(hooks) != 1 {
		t.Fatalf("%d webhook endpoints created", len(hooks))
	}
	if f := hooks[0].Form; f.Get("api_version") != stripe.APIVersion || f.Get("url") != billingSetupHookURL || !slices.Equal(f["enabled_events[]"], console.StripeWebhookEvents()) {
		t.Fatalf("webhook form = %v", f)
	}
	for _, want := range []string{"$19.00 a month", "$190.00 a year", "$49.00 a month", "$490.00 a year", "created", "mark the subscription as unpaid"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	secret, err := os.ReadFile(secretPath)
	if err != nil || !strings.HasPrefix(string(secret), "whsec_") {
		t.Fatalf("secret file = %q, %v", secret, err)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(secretPath); fi.Mode().Perm() != 0o600 {
			t.Fatalf("secret file mode = %v", fi.Mode().Perm())
		}
	}
	if strings.Contains(out+stderr, "whsec_") || strings.Contains(out+stderr, "sk_test_") {
		t.Fatal("a secret was printed")
	}

	// A second run keeps everything and makes nothing.
	nPrices, nHooks, nProducts := len(posted(fake, "/v1/prices")), len(posted(fake, "/v1/webhook_endpoints")), len(posted(fake, "/v1/products"))
	code, out, stderr = runCLI("console", "billing-setup")
	if code != 0 {
		t.Fatalf("second run: exit=%d stderr=%q", code, stderr)
	}
	if len(posted(fake, "/v1/prices")) != nPrices || len(posted(fake, "/v1/webhook_endpoints")) != nHooks || len(posted(fake, "/v1/products")) != nProducts {
		t.Fatal("the second run created something")
	}
	if strings.Count(out, "kept") != 5 || strings.Contains(out, "created") || strings.Contains(out, "does not send") {
		t.Fatalf("second run output:\n%s", out)
	}
	if again, _ := os.ReadFile(secretPath); string(again) != string(secret) {
		t.Fatal("the secret file changed")
	}
}

func TestBillingSetupRefusesLiveWithoutFlag(t *testing.T) {
	fake, secretPath := billingSetupEnv(t, "sk_live_fakeBillingSetup1")
	code, out, stderr := runCLI("console", "billing-setup")
	if code != 1 || !strings.Contains(stderr, "live Stripe key") || !strings.Contains(stderr, "--live") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	if n := len(fake.Requests()); n != 0 {
		t.Fatalf("the fake got %d requests", n)
	}
	if _, err := os.Stat(secretPath); !os.IsNotExist(err) {
		t.Fatal("a secret file was written")
	}
	if strings.Contains(out+stderr, "sk_live_") {
		t.Fatal("the key was printed")
	}
	// With --live, it runs.
	code, out, stderr = runCLI("console", "billing-setup", "--live")
	if code != 0 || !strings.Contains(out, "live mode") {
		t.Fatalf("--live: exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
}

func TestBillingSetupMovesChangedPrice(t *testing.T) {
	fake, _ := billingSetupEnv(t, "sk_test_fakeBillingSetup1")
	fake.AddPrice("hatchyard_standard_month", "usd", 1500, "month")
	code, out, stderr := runCLI("console", "billing-setup")
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
	var moved []stripetest.Request
	for _, r := range posted(fake, "/v1/prices") {
		if r.Form.Get("lookup_key") == "hatchyard_standard_month" {
			moved = append(moved, r)
		}
	}
	if len(moved) != 1 || moved[0].Form.Get("unit_amount") != "1900" || moved[0].Form.Get("transfer_lookup_key") != "true" {
		t.Fatalf("standard month posts = %+v", moved)
	}
	if !strings.Contains(out, "moved from 15.00 USD a month") {
		t.Fatalf("output:\n%s", out)
	}
	// The plan's product is the old price's: no product is made for
	// Standard, and its year price goes on the same product.
	if n := len(posted(fake, "/v1/products")); n != 1 {
		t.Fatalf("%d products created, want 1 (Plus only)", n)
	}
	for _, r := range posted(fake, "/v1/prices") {
		if strings.HasPrefix(r.Form.Get("lookup_key"), "hatchyard_standard_") && r.Form.Get("product") != moved[0].Form.Get("product") {
			t.Fatal("the Standard prices are on different products")
		}
	}
	// Run again: the moved price is now kept.
	n := len(posted(fake, "/v1/prices"))
	if code, out, _ := runCLI("console", "billing-setup"); code != 0 || strings.Count(out, "kept") != 5 || len(posted(fake, "/v1/prices")) != n {
		t.Fatalf("second run: exit=%d\n%s", code, out)
	}
}

func TestBillingSetupRefusesOldEndpointVersion(t *testing.T) {
	fake, secretPath := billingSetupEnv(t, "sk_test_fakeBillingSetup1")
	fake.AddWebhookEndpoint(billingSetupHookURL, "2024-06-20", []string{"invoice.paid"})
	code, _, stderr := runCLI("console", "billing-setup")
	want := "The webhook endpoint uses API version 2024-06-20; this console needs 2025-03-31.basil. Delete that endpoint in Stripe, then run billing-setup again."
	if code != 1 || !strings.Contains(stderr, want) {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
	for _, r := range fake.Requests() {
		if r.Method != http.MethodGet {
			t.Fatalf("a refused run changed Stripe: %s %s", r.Method, r.Path)
		}
	}
	if _, err := os.Stat(secretPath); !os.IsNotExist(err) {
		t.Fatal("a secret file was written")
	}
}

func TestBillingSetupKeepsExistingSecretFile(t *testing.T) {
	fake, secretPath := billingSetupEnv(t, "sk_test_fakeBillingSetup1")
	if err := os.WriteFile(secretPath, []byte("whsec_older\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := runCLI("console", "billing-setup")
	if code != 0 || !strings.Contains(out, "The webhook secret file already exists; it was kept. Put the new endpoint's secret in it from the Stripe dashboard.") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	if b, _ := os.ReadFile(secretPath); string(b) != "whsec_older\n" {
		t.Fatalf("the secret file was replaced: %q", b)
	}
	if strings.Contains(out+stderr, "whsec_") {
		t.Fatal("a secret was printed")
	}
	if len(posted(fake, "/v1/webhook_endpoints")) != 1 {
		t.Fatal("the endpoint was not made")
	}
}

func TestBillingSetupNeedsItsSettings(t *testing.T) {
	billingSetupEnv(t, "sk_test_fakeBillingSetup1")
	for _, c := range []struct{ env, want string }{
		{"HATCHYARD_CONSOLE_STRIPE_KEY_FILE", "HATCHYARD_CONSOLE_STRIPE_KEY_FILE"},
		{"HATCHYARD_CONSOLE_PUBLIC_URL", "HATCHYARD_CONSOLE_PUBLIC_URL"},
	} {
		t.Run(c.env, func(t *testing.T) {
			t.Setenv(c.env, "")
			if code, _, stderr := runCLI("console", "billing-setup"); code != 1 || !strings.Contains(stderr, c.want) {
				t.Fatalf("exit=%d stderr=%q", code, stderr)
			}
		})
	}
	if code, _, _ := runCLI("console", "billing-setup", "extra"); code != 1 {
		t.Fatal("an argument was accepted")
	}
}

func TestBillingSetupNoticesStaleWebhookReplay(t *testing.T) {
	fake, secretPath := billingSetupEnv(t, "sk_test_fakeBillingSetup1")
	fake.ReplayStaleNext("/v1/webhook_endpoints")
	code, out, stderr := runCLI("console", "billing-setup")
	if code != 1 || !strings.Contains(stderr, "was made, but it is not in the account") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	if strings.Contains(out, "Webhook endpoint "+billingSetupHookURL+": created") {
		t.Fatal("a stale answer was reported as created")
	}
	if _, err := os.Stat(secretPath); !os.IsNotExist(err) {
		t.Fatal("a stale secret was written")
	}
	if strings.Contains(out+stderr, "whsec_") {
		t.Fatal("a secret was printed")
	}
	// The next run makes the endpoint for real.
	if code, out, stderr := runCLI("console", "billing-setup"); code != 0 || !strings.Contains(out, ": created.") {
		t.Fatalf("rerun: exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
}

func TestBillingSetupNoticesStalePriceReplay(t *testing.T) {
	fake, _ := billingSetupEnv(t, "sk_test_fakeBillingSetup1")
	fake.ReplayStaleNext("/v1/prices")
	code, out, stderr := runCLI("console", "billing-setup")
	if code != 1 || !strings.Contains(stderr, "Stripe answered that the price hatchyard_standard_month was made, but its lookup key does not name it") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	if len(posted(fake, "/v1/webhook_endpoints")) != 0 {
		t.Fatal("it went on after a price it could not find")
	}
}

func TestBillingSetupRemakesDeletedEndpoint(t *testing.T) {
	fake, secretPath := billingSetupEnv(t, "sk_test_fakeBillingSetup1")
	if code, _, stderr := runCLI("console", "billing-setup"); code != 0 {
		t.Fatalf("first run: %q", stderr)
	}
	first := posted(fake, "/v1/webhook_endpoints")[0]
	for _, id := range webhookIDs(t, fake) {
		fake.DeleteWebhookEndpoint(id)
	}
	if err := os.Remove(secretPath); err != nil {
		t.Fatal(err)
	}
	// Within Stripe's 24 hours: a reused key would replay the deleted endpoint.
	code, out, stderr := runCLI("console", "billing-setup")
	if code != 0 || !strings.Contains(out, ": created.") {
		t.Fatalf("rerun: exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	hooks := posted(fake, "/v1/webhook_endpoints")
	if len(hooks) != 2 || hooks[1].IdempotencyKey == first.IdempotencyKey {
		t.Fatalf("the rerun reused idempotency key %q", first.IdempotencyKey)
	}
	if len(webhookIDs(t, fake)) != 1 {
		t.Fatal("the endpoint is not in the account")
	}
}

// webhookIDs lists the fake's endpoints through the client.
func webhookIDs(t *testing.T, fake *stripetest.Server) []string {
	t.Helper()
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "k")
	if err := os.WriteFile(keyPath, []byte(fake.Key), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := stripe.New(stripe.Config{KeyFile: keyPath, BaseURL: fake.URL})
	if err != nil {
		t.Fatal(err)
	}
	eps, err := c.ListWebhookEndpoints(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range eps {
		ids = append(ids, e.ID)
	}
	return ids
}
