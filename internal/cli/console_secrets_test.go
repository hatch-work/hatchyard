package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// writeSecret puts v in <data>/secrets/name, readable by its owner only.
func writeSecret(t *testing.T, dir, name, v string) string {
	t.Helper()
	sec := filepath.Join(dir, "secrets")
	if err := os.MkdirAll(sec, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(sec, name)
	if err := os.WriteFile(path, []byte(v+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Fake values in test shapes, never real ones.
const (
	fakeStripeKey = "sk_test_secretsexample"
	fakeWhsec     = "whsec_secretsexample"
	fakeToken     = "fake-registrar-token-secretsexample"
)

// Each feature turns on from its default files alone, with no variables.
func TestConsoleDefaultSecretFilesTurnFeaturesOn(t *testing.T) {
	dir := consoleEnv(t)
	if m, _ := consoleMail(); m != nil {
		t.Fatal("mail on with no files")
	}
	writeSecret(t, dir, "smtp-user", "  smtp-login  ")
	writeSecret(t, dir, "smtp-password", "smtp-pass-example")
	m, err := consoleMail()
	if err != nil || m == nil {
		t.Fatalf("mail from default files: %v %v", m, err)
	}

	writeSecret(t, dir, "stripe-key", fakeStripeKey)
	writeSecret(t, dir, "stripe-webhook-secret", fakeWhsec)
	b, err := consoleBilling()
	if err != nil || b == nil || b.Stripe.Live() {
		t.Fatalf("billing from default files: %v %v", b, err)
	}

	writeSecret(t, dir, "registrar-user", "example")
	writeSecret(t, dir, "registrar-token", fakeToken)
	d, err := consoleDomains(b)
	if err != nil || d == nil || !d.Registrar.Sandbox() {
		t.Fatalf("domains from default files: %v %v", d, err)
	}

	if got := consoleFeatures(true, true, true); got != "features on: billing, mail, domain buying" {
		t.Fatalf("features line = %q", got)
	}
	if got := consoleFeatures(false, false, false); !strings.Contains(got, "none") || !strings.Contains(got, filepath.Join(dir, "secrets")) {
		t.Fatalf("features line = %q", got)
	}
}

// A variable wins over the default file.
func TestConsoleVariableOverridesDefaultSecretFile(t *testing.T) {
	dir := consoleEnv(t)
	writeSecret(t, dir, "stripe-key", fakeStripeKey)
	writeSecret(t, dir, "stripe-webhook-secret", fakeWhsec)
	live := filepath.Join(dir, "live-key")
	if err := os.WriteFile(live, []byte("sk_live_secretsexample\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY_FILE", live)
	b, err := consoleBilling()
	if err != nil || b == nil || !b.Stripe.Live() {
		t.Fatalf("the variable's live key was not used: %v %v", b, err)
	}
	// A variable naming a missing file is an error, even with a default.
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY_FILE", filepath.Join(dir, "absent"))
	if _, err := consoleBilling(); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("missing file named by the variable: %v", err)
	}

	writeSecret(t, dir, "smtp-user", "file-user")
	writeSecret(t, dir, "registrar-user", "file-user")
	writeSecret(t, dir, "registrar-token", fakeToken)
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY_FILE", "")
	b, _ = consoleBilling()
	t.Setenv("HATCHYARD_CONSOLE_REGISTRAR_USER", "env-user")
	d, err := consoleDomains(b)
	if err != nil || d == nil {
		t.Fatalf("domains: %v %v", d, err)
	}
}

// One half alone is refused, and the message names the files.
func TestConsoleRefusesOneHalfOfDefaultSecretFiles(t *testing.T) {
	dir := consoleEnv(t)
	sec := filepath.Join(dir, "secrets")
	key := writeSecret(t, dir, "stripe-key", fakeStripeKey)
	_, err := consoleBilling()
	if err == nil || !strings.Contains(err.Error(), key+" exists") || !strings.Contains(err.Error(), filepath.Join(sec, "stripe-webhook-secret")) {
		t.Fatalf("only the key file: %v", err)
	}
	os.Remove(key)

	pw := writeSecret(t, dir, "smtp-password", "smtp-pass-example")
	if _, err := consoleMail(); err == nil || !strings.Contains(err.Error(), pw) || !strings.Contains(err.Error(), filepath.Join(sec, "smtp-user")) {
		t.Fatalf("only the password file: %v", err)
	}
	os.Remove(pw)

	writeSecret(t, dir, "registrar-user", "example")
	if _, err := consoleDomains(nil); err == nil || !strings.Contains(err.Error(), filepath.Join(sec, "registrar-token")) {
		t.Fatalf("only the registrar user: %v", err)
	}
}

// A default secret file others can read is refused.
func TestConsoleRefusesLooseDefaultSecretFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no group or other permission bits")
	}
	dir := consoleEnv(t)
	key := writeSecret(t, dir, "stripe-key", fakeStripeKey)
	writeSecret(t, dir, "stripe-webhook-secret", fakeWhsec)
	for _, mode := range []os.FileMode{0o640, 0o604, 0o644} {
		if err := os.Chmod(key, mode); err != nil {
			t.Fatal(err)
		}
		_, err := consoleBilling()
		if err == nil || !strings.Contains(err.Error(), "must be readable only by its owner: run chmod 600 "+key) || strings.Contains(err.Error(), fakeStripeKey) {
			t.Fatalf("mode %o: %v", mode, err)
		}
	}
}

// billing-setup writes the webhook secret to the default file, making the
// secrets folder readable by its owner only.
func TestBillingSetupWritesDefaultSecretFile(t *testing.T) {
	_, _ = billingSetupEnv(t, "sk_test_fakeBillingSetup1")
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE", "")
	sec := filepath.Join(filepath.Dir(os.Getenv("HATCHYARD_CONSOLE_DB")), "secrets")
	want := filepath.Join(sec, "stripe-webhook-secret")
	code, out, stderr := runCLI("console", "billing-setup")
	if code != 0 || !strings.Contains(out, "Saved the webhook signing secret to "+want+".") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	if strings.Contains(out+stderr, "whsec_") {
		t.Fatal("a secret was printed")
	}
	b, err := os.ReadFile(want)
	if err != nil || !strings.HasPrefix(string(b), "whsec_") {
		t.Fatalf("secret file = %q, %v", b, err)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(want); fi.Mode().Perm() != 0o600 {
			t.Fatalf("file mode = %v", fi.Mode().Perm())
		}
		if fi, _ := os.Stat(sec); fi.Mode().Perm() != 0o700 {
			t.Fatalf("folder mode = %v", fi.Mode().Perm())
		}
	}
}
