package cli

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Fake values in test shapes, never real ones.
const (
	fakeEnvStripeKey = "sk_test_envexample"
	fakeEnvLiveKey   = "sk_live_envexample"
	fakeEnvWhsec     = "whsec_envexample"
)

// noValue fails when s holds any of the fake secrets.
func noValue(t *testing.T, what, s string) {
	t.Helper()
	for _, v := range []string{fakeEnvStripeKey, fakeEnvLiveKey, fakeEnvWhsec, fakeStripeKey, fakeWhsec} {
		if strings.Contains(s, v) {
			t.Fatalf("%s holds a secret: %q", what, s)
		}
	}
}

// The key and the signing secret may be variables holding the values.
// Order: the _FILE variable, then the value variable, then the default file.
func TestConsoleStripeSecretsFromVariables(t *testing.T) {
	dir := consoleEnv(t)

	// The value variables alone turn billing on.
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY", fakeEnvStripeKey)
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET", fakeEnvWhsec)
	b, err := consoleBilling()
	if err != nil || b == nil || b.Stripe == nil || b.Webhook == nil || b.Stripe.Live() {
		t.Fatalf("billing from the variables: %v %v", b, err)
	}

	// The value variable wins over the default file.
	writeSecret(t, dir, "stripe-key", fakeEnvLiveKey)
	writeSecret(t, dir, "stripe-webhook-secret", fakeWhsec)
	if b, err := consoleBilling(); err != nil || b == nil || b.Stripe.Live() {
		t.Fatalf("the default file won over the variable: %v %v", b, err)
	}
	// Without it, the default file is used.
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY", "")
	if b, err := consoleBilling(); err != nil || b == nil || !b.Stripe.Live() {
		t.Fatalf("the default file was not used: %v %v", b, err)
	}
	// The _FILE variable wins over the default file.
	keyFile := filepath.Join(dir, "named-key")
	if err := os.WriteFile(keyFile, []byte(fakeEnvStripeKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY_FILE", keyFile)
	if b, err := consoleBilling(); err != nil || b == nil || b.Stripe.Live() {
		t.Fatalf("the _FILE variable was not used: %v %v", b, err)
	}

	// Both variables for one secret: an error that names both, never a value.
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY", fakeEnvStripeKey)
	_, err = consoleBilling()
	if err == nil || !strings.Contains(err.Error(), "HATCHYARD_CONSOLE_STRIPE_KEY_FILE and HATCHYARD_CONSOLE_STRIPE_KEY are both set") {
		t.Fatalf("both key variables: %v", err)
	}
	noValue(t, "the error", err.Error())
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY_FILE", "")
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE", filepath.Join(dir, "secrets", "stripe-webhook-secret"))
	_, err = consoleBilling()
	if err == nil || !strings.Contains(err.Error(), "HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE and HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET are both set") {
		t.Fatalf("both webhook variables: %v", err)
	}
	noValue(t, "the error", err.Error())
	// The console itself stops, and says so without a value.
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"console"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "are both set") {
		t.Fatalf("console with both: exit=%d stderr=%q", code, stderr.String())
	}
	noValue(t, "the console's output", stdout.String()+stderr.String())
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE", "")

	// Values that are not a key or a signing secret: errors name the
	// variable, never the value.
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY", "pk_test_envexample")
	if _, err := consoleBilling(); err == nil || !strings.Contains(err.Error(), "HATCHYARD_CONSOLE_STRIPE_KEY:") || strings.Contains(err.Error(), "pk_test_envexample") {
		t.Fatalf("not a key: %v", err)
	}
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY", fakeEnvStripeKey)
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET", "sk_test_notasecret")
	if _, err := consoleBilling(); err == nil || !strings.Contains(err.Error(), "HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET:") || strings.Contains(err.Error(), "sk_test_notasecret") {
		t.Fatalf("not a signing secret: %v", err)
	}

	// One half alone, from a variable, names the missing half's variables.
	if err := os.Remove(filepath.Join(dir, "secrets", "stripe-webhook-secret")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET", "")
	_, err = consoleBilling()
	if err == nil || !strings.Contains(err.Error(), "HATCHYARD_CONSOLE_STRIPE_KEY is set but neither HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE nor HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET is set") {
		t.Fatalf("only the key: %v", err)
	}
	noValue(t, "the error", err.Error())
}

// billing-setup takes the key from HATCHYARD_CONSOLE_STRIPE_KEY.
func TestBillingSetupKeyFromVariable(t *testing.T) {
	fake, secretPath := billingSetupEnv(t, fakeEnvStripeKey)
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY_FILE", "")
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY", fakeEnvStripeKey)
	code, out, stderr := runCLI("console", "billing-setup")
	if code != 0 || !strings.Contains(out, "test mode") || !strings.Contains(out, "Saved the webhook signing secret to "+secretPath+".") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	noValue(t, "the output", out+stderr)
	if strings.Contains(out+stderr, "whsec_") {
		t.Fatal("the new endpoint's signing secret was printed")
	}
	if len(posted(fake, "/v1/webhook_endpoints")) != 1 {
		t.Fatal("the endpoint was not made")
	}

	// Both key variables: refused before Stripe is called, naming both.
	before := len(fake.Requests())
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY_FILE", secretPath)
	code, out, stderr = runCLI("console", "billing-setup")
	if code != 1 || !strings.Contains(stderr, "HATCHYARD_CONSOLE_STRIPE_KEY_FILE and HATCHYARD_CONSOLE_STRIPE_KEY are both set") {
		t.Fatalf("both: exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	noValue(t, "the output", out+stderr)
	if len(fake.Requests()) != before {
		t.Fatal("a refused run called Stripe")
	}
}

// A live key from the variable is refused without --live, as from a file.
func TestBillingSetupRefusesLiveKeyFromVariable(t *testing.T) {
	fake, secretPath := billingSetupEnv(t, fakeEnvLiveKey)
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY_FILE", "")
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY", fakeEnvLiveKey)
	code, out, stderr := runCLI("console", "billing-setup")
	if code != 1 || !strings.Contains(stderr, "HATCHYARD_CONSOLE_STRIPE_KEY holds a live Stripe key") || !strings.Contains(stderr, "--live") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	noValue(t, "the output", out+stderr)
	if n := len(fake.Requests()); n != 0 {
		t.Fatalf("the fake got %d requests", n)
	}
	if _, err := os.Stat(secretPath); !os.IsNotExist(err) {
		t.Fatal("a secret file was written")
	}
	code, out, stderr = runCLI("console", "billing-setup", "--live")
	if code != 0 || !strings.Contains(out, "live mode") {
		t.Fatalf("--live: exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	noValue(t, "the output", out+stderr)
}

// With HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET set, billing-setup writes no
// file and says the owner keeps the variable matching the endpoint.
func TestBillingSetupWebhookSecretInVariable(t *testing.T) {
	fake, secretPath := billingSetupEnv(t, fakeEnvStripeKey)
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET", fakeEnvWhsec)

	// With the _FILE variable too: refused before Stripe is called.
	code, out, stderr := runCLI("console", "billing-setup")
	if code != 1 || !strings.Contains(stderr, "HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE and HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET are both set") {
		t.Fatalf("both: exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	noValue(t, "the output", out+stderr)
	if n := len(fake.Requests()); n != 0 {
		t.Fatalf("the fake got %d requests", n)
	}

	t.Setenv("HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE", "")
	code, out, stderr = runCLI("console", "billing-setup")
	want := "HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET is already set, so the signing secret was not written to a file. Keep that variable the same as the new endpoint's signing secret in the Stripe dashboard."
	if code != 0 || !strings.Contains(out, want) || !strings.Contains(out, "mark the subscription as unpaid") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	noValue(t, "the output", out+stderr)
	if strings.Contains(out+stderr, "whsec_") {
		t.Fatal("the new endpoint's signing secret was printed")
	}
	if len(posted(fake, "/v1/webhook_endpoints")) != 1 {
		t.Fatal("the endpoint was not made")
	}
	defaultFile := filepath.Join(filepath.Dir(os.Getenv("HATCHYARD_CONSOLE_DB")), "secrets", "stripe-webhook-secret")
	for _, p := range []string{secretPath, defaultFile} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s was written", p)
		}
	}
}

// The key set before billing-setup has written the webhook secret (the
// usual order) starts the console with billing off and one Warn, never a
// stop; a both-set mistake still stops it.
func TestConsoleStartsWithHalfSetBilling(t *testing.T) {
	consoleEnv(t)
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY", fakeEnvStripeKey)
	var buf bytes.Buffer
	b, err := startupBilling(slog.New(slog.NewTextHandler(&buf, nil)))
	if err != nil || b != nil {
		t.Fatalf("half-set billing: %v %v", b, err)
	}
	log := buf.String()
	if strings.Count(log, "level=WARN") != 1 || !strings.Contains(log, "billing is off") || !strings.Contains(log, "billing-setup") {
		t.Fatalf("log: %s", log)
	}
	noValue(t, "log", log)

	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY_FILE", filepath.Join(t.TempDir(), "key"))
	if _, err := startupBilling(slog.New(slog.NewTextHandler(&buf, nil))); err == nil {
		t.Fatal("both key settings started the console")
	}
}
