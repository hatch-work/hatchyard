package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/console"
	"github.com/hatch-work/hatchyard/internal/obs"
)

// syncBuffer is a bytes.Buffer safe to read while the console writes to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func consoleEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HATCHYARD_CONSOLE_DB", filepath.Join(dir, "console.db"))
	t.Setenv("HATCHYARD_CONSOLE_MASTER_KEY_FILE", filepath.Join(dir, "console-master.key"))
	t.Setenv("HATCHYARD_CONSOLE_PUBLIC_URL", "https://console.example.test")
	t.Setenv("HATCHYARD_CONSOLE_ADMIN_EMAIL", "admin@example.test")
	t.Setenv("HATCHYARD_CONSOLE_LISTEN", "127.0.0.1:0") // never every interface: Windows asks to allow it
	t.Setenv("HATCHYARD_CONSOLE_TRUST_PROXY", "")
	t.Setenv("HATCHYARD_CONSOLE_ALLOW_PRIVATE_GATEWAYS", "")
	t.Setenv("HATCHYARD_CONSOLE_OIDC_DEV_CLIENTS", "")
	for _, k := range []string{"HATCHYARD_CONSOLE_SMTP_HOST", "HATCHYARD_CONSOLE_SMTP_PORT", "HATCHYARD_CONSOLE_SMTP_USER",
		"HATCHYARD_CONSOLE_SMTP_PASSWORD_FILE", "HATCHYARD_CONSOLE_SMTP_FROM", "HATCHYARD_CONSOLE_SMTP_REGION"} {
		t.Setenv(k, "")
	}
	t.Setenv("PORT", "")
	for _, k := range []string{"HATCHYARD_CONSOLE_DO_TOKEN_FILE", "HATCHYARD_CONSOLE_DO_REGION", "HATCHYARD_CONSOLE_DO_SIZE", "HATCHYARD_CONSOLE_DO_IMAGE",
		"HATCHYARD_CONSOLE_DO_MAX_SERVERS", "HATCHYARD_CONSOLE_DO_MAX_ORDERS_PER_HOUR", "HATCHYARD_CONSOLE_DO_FAILED_RETENTION_HOURS",
		"HATCHYARD_WORKSPACE_DOMAIN", "HATCHYARD_CONSOLE_DO_DNS_TOKEN_FILE",
		"HATCHYARD_CONSOLE_STRIPE_KEY_FILE", "HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE", "HATCHYARD_CONSOLE_STRIPE_KEY", "HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET",
		"HATCHYARD_CONSOLE_REGISTRAR_USER", "HATCHYARD_CONSOLE_REGISTRAR_TOKEN_FILE", "HATCHYARD_CONSOLE_REGISTRAR_SANDBOX"} {
		t.Setenv(k, "")
	}
	return dir
}

// A mail server named without the rest of its settings stops the console
// before it touches the database, and says what is missing.
func TestConsoleRefusesHalfSetMail(t *testing.T) {
	dir := consoleEnv(t)
	t.Setenv("HATCHYARD_CONSOLE_SMTP_USER", "smtp-user")
	var stdout, stderr bytes.Buffer
	code := Run([]string{"console"}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "HATCHYARD_CONSOLE_SMTP_PASSWORD_FILE") {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "console.db")); !os.IsNotExist(err) {
		t.Fatal("the database was created although mail was half set up")
	}
}

func TestConsoleMailOffWithoutUser(t *testing.T) {
	consoleEnv(t)
	m, err := consoleMail()
	if err != nil || m != nil {
		t.Fatalf("consoleMail() = %v, %v; want no sender and no error", m, err)
	}
}

func TestConsoleRefusesAPublicURLThatIsNotHTTPS(t *testing.T) {
	dir := consoleEnv(t)
	t.Setenv("HATCHYARD_CONSOLE_PUBLIC_URL", "http://console.example.test")
	var stdout, stderr bytes.Buffer
	code := Run([]string{"console"}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "https") {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "console.db")); !os.IsNotExist(err) {
		t.Fatal("the database was created although the public URL was refused")
	}
	t.Setenv("HATCHYARD_CONSOLE_PUBLIC_URL", "")
	stderr.Reset()
	if code := Run([]string{"console"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "HATCHYARD_CONSOLE_PUBLIC_URL") {
		t.Fatalf("missing URL: exit=%d stderr=%q", code, stderr.String())
	}
}

func TestConsoleServesWithPortWinningAndPrintsTheSetupTokenOnce(t *testing.T) {
	dir := consoleEnv(t)
	addr := freePort(t)
	_, port, _ := strings.Cut(addr, ":")
	t.Setenv("HATCHYARD_CONSOLE_LISTEN", "127.0.0.1:1")
	t.Setenv("PORT", port)
	stderr := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- runConsoleContext(ctx, nil, IO{Stdout: io.Discard, Stderr: stderr}) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the console did not stop")
		}
	}()
	// Under the race detector, beside other test processes, the console
	// can take many seconds to open its database and listen: wait up to
	// 30 s, but stop at once if it has exited.
	var resp *http.Response
	var err error
	deadline := time.Now().Add(30 * time.Second)
	for {
		resp, err = http.Get("http://127.0.0.1:" + port + "/healthz")
		if err == nil || time.Now().After(deadline) {
			break
		}
		select {
		case code := <-done:
			done <- code
			t.Fatalf("the console exited with %d before it answered (stderr %q)", code, stderr.String())
		case <-time.After(50 * time.Millisecond):
		}
	}
	if err != nil {
		t.Fatalf("healthz: %v (stderr %q)", err, stderr.String())
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.TrimSpace(string(body)) != "ok" {
		t.Fatalf("healthz body %q", body)
	}
	out := stderr.String()
	if strings.Count(out, "Console setup token (shown once): ") != 1 || !strings.Contains(out, "https://console.example.test/setup") {
		t.Fatalf("stderr = %q", out)
	}
	if fi, err := os.Stat(filepath.Join(dir, "console-master.key")); err != nil || fi.Size() != 32 {
		t.Fatalf("master key file: %v", err)
	}
	// The startup line is an Info log line, not bare text on stderr, which
	// the host files at error severity.
	listening := "hatchyard console listening on 127.0.0.1:" + port
	var found bool
	for _, l := range strings.Split(out, "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(l), &m) == nil && m["msg"] == listening {
			found = true
			if m["level"] != "INFO" {
				t.Fatalf("the startup line is at %v: %q", m["level"], l)
			}
		}
		if strings.HasPrefix(l, "hatchyard console listening on") {
			t.Fatalf("the startup line is bare text on stderr: %q", l)
		}
	}
	if !found {
		t.Fatalf("no Info line %q in %q", listening, out)
	}
}

func TestConsoleProxyHops(t *testing.T) {
	consoleEnv(t)
	t.Setenv("HATCHYARD_CONSOLE_TRUST_PROXY_HOPS", "")
	if n, err := consoleProxyHops(); n != 0 || err != nil {
		t.Fatalf("untrusted: %d %v", n, err)
	}
	t.Setenv("HATCHYARD_CONSOLE_TRUST_PROXY", "1")
	if n, err := consoleProxyHops(); n != 1 || err != nil {
		t.Fatalf("default: %d %v", n, err)
	}
	t.Setenv("HATCHYARD_CONSOLE_TRUST_PROXY_HOPS", "2")
	if n, err := consoleProxyHops(); n != 2 || err != nil {
		t.Fatalf("two: %d %v", n, err)
	}
	for _, bad := range []string{"0", "-1", "x", "11"} {
		t.Setenv("HATCHYARD_CONSOLE_TRUST_PROXY_HOPS", bad)
		if _, err := consoleProxyHops(); err == nil || !strings.Contains(err.Error(), "HATCHYARD_CONSOLE_TRUST_PROXY_HOPS") {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"console"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "TRUST_PROXY_HOPS") {
		t.Fatalf("bad hops at start: exit=%d stderr=%q", code, stderr.String())
	}
}

func TestConsoleAllowPrivateGateways(t *testing.T) {
	consoleEnv(t)
	for v, want := range map[string]bool{"": false, "0": false, "1": true} {
		t.Setenv("HATCHYARD_CONSOLE_ALLOW_PRIVATE_GATEWAYS", v)
		if got, err := consoleAllowPrivateGateways(); got != want || err != nil {
			t.Fatalf("%q: %v %v", v, got, err)
		}
	}
	for _, bad := range []string{"yes", "true", "2"} {
		t.Setenv("HATCHYARD_CONSOLE_ALLOW_PRIVATE_GATEWAYS", bad)
		if _, err := consoleAllowPrivateGateways(); err == nil || !strings.Contains(err.Error(), "HATCHYARD_CONSOLE_ALLOW_PRIVATE_GATEWAYS") {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"console"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "ALLOW_PRIVATE_GATEWAYS") {
		t.Fatalf("bad value at start: exit=%d stderr=%q", code, stderr.String())
	}
}

func TestConsoleProvisionSettings(t *testing.T) {
	dir := consoleEnv(t)
	if p, err := consoleProvision(); p != nil || err != nil {
		t.Fatalf("no token file: %+v %v", p, err)
	}
	const tok = "dop_v1_generated_cli_test_token_abcdef"
	path := filepath.Join(dir, "do-token")
	if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HATCHYARD_CONSOLE_DO_TOKEN_FILE", path)
	p, err := consoleProvision()
	if err != nil || p == nil || p.DO == nil || p.Region != "nyc3" || p.Size != "s-4vcpu-8gb" || p.Image != "ubuntu-24-04-x64" {
		t.Fatalf("defaults: %+v %v", p, err)
	}
	if p.MaxServers != 10 || p.MaxOrdersPerHour != 10 || p.FailedRetention != 24*time.Hour {
		t.Fatalf("default limits: %+v", p)
	}
	t.Setenv("HATCHYARD_CONSOLE_DO_REGION", "ams3")
	t.Setenv("HATCHYARD_CONSOLE_DO_MAX_SERVERS", "3")
	t.Setenv("HATCHYARD_CONSOLE_DO_MAX_ORDERS_PER_HOUR", "4")
	t.Setenv("HATCHYARD_CONSOLE_DO_FAILED_RETENTION_HOURS", "72")
	if p, _ := consoleProvision(); p.Region != "ams3" || p.MaxServers != 3 || p.MaxOrdersPerHour != 4 || p.FailedRetention != 72*time.Hour {
		t.Fatalf("settings: %+v", p)
	}
	for _, k := range []string{"HATCHYARD_CONSOLE_DO_MAX_SERVERS", "HATCHYARD_CONSOLE_DO_MAX_ORDERS_PER_HOUR", "HATCHYARD_CONSOLE_DO_FAILED_RETENTION_HOURS"} {
		for _, bad := range []string{"0", "-1", "ten"} {
			t.Setenv(k, bad)
			if _, err := consoleProvision(); err == nil || !strings.Contains(err.Error(), k) {
				t.Fatalf("%s=%s: %v", k, bad, err)
			}
		}
		t.Setenv(k, "")
	}
	t.Setenv("HATCHYARD_CONSOLE_DO_TOKEN_FILE", filepath.Join(dir, "missing"))
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"console"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "DigitalOcean token file") {
		t.Fatalf("missing token file: exit=%d stderr=%q", code, stderr.String())
	}
	t.Setenv("HATCHYARD_CONSOLE_DO_TOKEN_FILE", path)
	t.Setenv("HATCHYARD_CONSOLE_DO_SIZE", "Big One")
	stderr.Reset()
	if code := Run([]string{"console"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "HATCHYARD_CONSOLE_DO_SIZE") || strings.Contains(stderr.String(), tok) {
		t.Fatalf("bad size: exit=%d stderr=%q", code, stderr.String())
	}
}

func TestConsoleBillingSettings(t *testing.T) {
	dir := consoleEnv(t)
	if b, err := consoleBilling(); b != nil || err != nil {
		t.Fatalf("neither set: %v %v", b, err)
	}
	write := func(name, v string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// Fake secrets in test-mode shapes, never real ones.
	const testKey, liveKey, secret = "sk_test_cliexample", "sk_live_cliexample", "whsec_cliexample"
	keyFile, liveFile, secretFile := write("key", testKey), write("live", liveKey), write("secret", secret)

	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY_FILE", keyFile)
	if _, err := consoleBilling(); err == nil || !strings.Contains(err.Error(), "HATCHYARD_CONSOLE_STRIPE_KEY_FILE is set but neither HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE nor HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET is set") {
		t.Fatalf("only the key: %v", err)
	}
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY_FILE", "")
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE", secretFile)
	if _, err := consoleBilling(); err == nil || !strings.Contains(err.Error(), "neither HATCHYARD_CONSOLE_STRIPE_KEY_FILE nor HATCHYARD_CONSOLE_STRIPE_KEY is set") {
		t.Fatalf("only the secret: %v", err)
	}

	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY_FILE", keyFile)
	b, err := consoleBilling()
	if err != nil || b == nil || b.Stripe == nil || b.Webhook == nil || b.Stripe.Live() {
		t.Fatalf("test key: %v %v", b, err)
	}

	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY_FILE", liveFile)
	// A live key is live mode: no other setting. Start-up warns once.
	live, err := consoleBilling()
	if err != nil || live == nil || !live.Stripe.Live() {
		t.Fatalf("live key: %v %v", live, err)
	}
	warned := func(cfg *console.BillingConfig) string {
		var buf bytes.Buffer
		warnBilling(slog.New(slog.NewTextHandler(&buf, nil)), cfg, true)
		return buf.String()
	}
	if out := warned(live); strings.Count(out, "Stripe is in live mode: real cards are charged.") != 1 || strings.Contains(out, liveKey) {
		t.Fatalf("live start-up log: %q", out)
	}
	if out := warned(b); out != "" {
		t.Fatalf("test-mode start-up log: %q", out)
	}

	// A file that does not hold a key: stripe.New's own error, without the
	// file's contents.
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY_FILE", write("notakey", "pk_test_cliexample"))
	_, err = consoleBilling()
	if err == nil || !strings.Contains(err.Error(), "does not hold a secret key") || strings.Contains(err.Error(), "pk_test_cliexample") {
		t.Fatalf("not a key: %v", err)
	}
	// A webhook file that does not hold a signing secret.
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY_FILE", keyFile)
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE", write("notasecret", "sk_test_wrongfile"))
	if _, err := consoleBilling(); err == nil || !strings.Contains(err.Error(), "signing secret") || strings.Contains(err.Error(), "sk_test_wrongfile") {
		t.Fatalf("not a secret: %v", err)
	}

	// Billing without ordering stops the console before it serves, and
	// says what to set.
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE", secretFile)
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"console"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "HATCHYARD_CONSOLE_DO_TOKEN_FILE") ||
		strings.Contains(stderr.String(), testKey) || strings.Contains(stderr.String(), secret) {
		t.Fatalf("billing without ordering: exit=%d stderr=%q", code, stderr.String())
	}
}

func TestConsoleDomainsSettings(t *testing.T) {
	dir := consoleEnv(t)
	// Fake values in test shapes, never real ones.
	const token, stripeKey, secret = "fake-registrar-token-cliexample", "sk_test_cliexample", "whsec_cliexample"
	write := func(name, v string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	tokenFile := write("registrar.token", token)
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY_FILE", write("key", stripeKey))
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE", write("secret", secret))
	billing, err := consoleBilling()
	if err != nil || billing == nil {
		t.Fatalf("billing: %v %v", billing, err)
	}
	noToken := func(what string, err error) {
		t.Helper()
		if err != nil && strings.Contains(err.Error(), token) {
			t.Errorf("%s: the error shows the token: %v", what, err)
		}
	}

	if d, err := consoleDomains(billing); d != nil || err != nil {
		t.Fatalf("neither set: %v %v", d, err)
	}
	t.Setenv("HATCHYARD_CONSOLE_REGISTRAR_USER", "example")
	_, err = consoleDomains(billing)
	if err == nil || !strings.Contains(err.Error(), "HATCHYARD_CONSOLE_REGISTRAR_TOKEN_FILE is not") {
		t.Fatalf("only the user: %v", err)
	}
	t.Setenv("HATCHYARD_CONSOLE_REGISTRAR_USER", "")
	t.Setenv("HATCHYARD_CONSOLE_REGISTRAR_TOKEN_FILE", tokenFile)
	_, err = consoleDomains(billing)
	if err == nil || !strings.Contains(err.Error(), "HATCHYARD_CONSOLE_REGISTRAR_USER is not") {
		t.Fatalf("only the token file: %v", err)
	}
	noToken("only the token file", err)

	t.Setenv("HATCHYARD_CONSOLE_REGISTRAR_USER", "example")
	for _, v := range []string{"", "true"} {
		t.Setenv("HATCHYARD_CONSOLE_REGISTRAR_SANDBOX", v)
		d, err := consoleDomains(billing)
		if err != nil || d == nil || d.Registrar == nil || !d.Registrar.Sandbox() {
			t.Fatalf("SANDBOX=%q: %v %v, want the sandbox", v, d, err)
		}
	}
	t.Setenv("HATCHYARD_CONSOLE_REGISTRAR_SANDBOX", "false")
	if d, err := consoleDomains(billing); err != nil || d == nil || d.Registrar.Sandbox() {
		t.Fatalf("SANDBOX=false: %v %v, want production", d, err)
	}
	t.Setenv("HATCHYARD_CONSOLE_REGISTRAR_SANDBOX", "yes")
	_, err = consoleDomains(billing)
	if err == nil || !strings.Contains(err.Error(), "true") || !strings.Contains(err.Error(), "false") {
		t.Fatalf("SANDBOX=yes: %v, want an error saying true or false", err)
	}
	t.Setenv("HATCHYARD_CONSOLE_REGISTRAR_SANDBOX", "")

	_, err = consoleDomains(nil)
	if err == nil || !strings.Contains(err.Error(), "domain buying needs billing") {
		t.Fatalf("no billing: %v", err)
	}
	noToken("no billing", err)

	// A token file that is empty: the registrar's own error.
	t.Setenv("HATCHYARD_CONSOLE_REGISTRAR_TOKEN_FILE", write("empty.token", ""))
	_, err = consoleDomains(billing)
	if err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("empty token file: %v", err)
	}
	t.Setenv("HATCHYARD_CONSOLE_REGISTRAR_TOKEN_FILE", tokenFile)

	// Domains without billing stops the console before it serves.
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_KEY_FILE", "")
	t.Setenv("HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE", "")
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"console"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "domain buying needs billing") ||
		strings.Contains(stderr.String(), token) {
		t.Fatalf("domains without billing: exit=%d stderr=%q", code, stderr.String())
	}
}

// Workspace names need both their settings: one alone is a mistake, with
// ordering on or off.
func TestConsoleNamesBothOrNeither(t *testing.T) {
	dir := consoleEnv(t)
	tokPath := filepath.Join(dir, "dns-token")
	if err := os.WriteFile(tokPath, []byte("dop_v1_generated_cli_dns_test_token"), 0o600); err != nil {
		t.Fatal(err)
	}
	doPath := filepath.Join(dir, "do-token")
	if err := os.WriteFile(doPath, []byte("dop_v1_generated_cli_test_token_abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	const want = "Set both HATCHYARD_WORKSPACE_DOMAIN and HATCHYARD_CONSOLE_DO_DNS_TOKEN_FILE, or neither."
	for _, ordering := range []string{"", doPath} {
		t.Setenv("HATCHYARD_CONSOLE_DO_TOKEN_FILE", ordering)
		for _, tc := range [][2]string{{"example.com", ""}, {"", tokPath}} {
			t.Setenv("HATCHYARD_WORKSPACE_DOMAIN", tc[0])
			t.Setenv("HATCHYARD_CONSOLE_DO_DNS_TOKEN_FILE", tc[1])
			if _, err := consoleProvision(); err == nil || err.Error() != want {
				t.Fatalf("ordering %q, %q/%q: %v", ordering, tc[0], tc[1], err)
			}
		}
	}
	// And the console does not start.
	t.Setenv("HATCHYARD_CONSOLE_LISTEN", "127.0.0.1:0")
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"console"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), want) {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	t.Setenv("HATCHYARD_WORKSPACE_DOMAIN", "example.com")
	t.Setenv("HATCHYARD_CONSOLE_DO_DNS_TOKEN_FILE", tokPath)
	if p, err := consoleProvision(); err != nil || p.Names == nil || p.Names.Domain != "example.com" {
		t.Fatalf("both: %+v %v", p, err)
	}
}

// The console gets the logger from obs.Setup, and still Log for its
// setup notice.
func TestConsoleLogsThroughObs(t *testing.T) {
	keepSlogDefault(t)
	consoleEnv(t)
	t.Setenv("HATCHYARD_LOG_FORMAT", "json")
	saved := newConsole
	t.Cleanup(func() { newConsole = saved })
	var got console.Config
	newConsole = func(cfg console.Config) (*console.Server, error) {
		got = cfg
		return nil, errors.New("stop here")
	}
	stderr := &syncBuffer{}
	if code := runConsoleContext(context.Background(), nil, IO{Stdout: io.Discard, Stderr: stderr}); code != 1 {
		t.Fatalf("exit %d; stderr %q", code, stderr.String())
	}
	if got.Logger == nil || got.Log != io.Writer(stderr) {
		t.Fatalf("console config Logger %v Log %v", got.Logger, got.Log)
	}
	got.Logger.Error("console probe")
	if r := obs.Recent(); len(r) == 0 || r[0].Message != "console probe" || r[0].Component != "console" {
		t.Fatalf("recent errors %+v", r)
	}
	if !strings.Contains(stderr.String(), `"component":"console"`) {
		t.Fatalf("stderr %q", stderr.String())
	}
}

// HATCHYARD_SENTRY_ISSUES_URL reaches the console, and a bad one stops the
// start with a plain reason.
func TestConsoleSentryIssuesURL(t *testing.T) {
	keepSlogDefault(t)
	consoleEnv(t)
	saved := newConsole
	t.Cleanup(func() { newConsole = saved })
	var got console.Config
	newConsole = func(cfg console.Config) (*console.Server, error) {
		got = cfg
		return nil, errors.New("stop here")
	}
	t.Setenv("HATCHYARD_SENTRY_ISSUES_URL", "https://sentry.example.com/organizations/example/issues/")
	if code := runConsoleContext(context.Background(), nil, IO{Stdout: io.Discard, Stderr: io.Discard}); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if got.SentryIssuesURL != "https://sentry.example.com/organizations/example/issues/" {
		t.Fatalf("SentryIssuesURL = %q", got.SentryIssuesURL)
	}
	t.Setenv("HATCHYARD_SENTRY_ISSUES_URL", "http://sentry.example.com/organizations/example/issues/")
	stderr := &syncBuffer{}
	got = console.Config{}
	if code := runConsoleContext(context.Background(), nil, IO{Stdout: io.Discard, Stderr: stderr}); code != 1 || !strings.Contains(stderr.String(), "HATCHYARD_SENTRY_ISSUES_URL") || got.PublicURL != "" {
		t.Fatalf("bad URL: exit %d, stderr %q", code, stderr.String())
	}
}

// HATCHYARD_SENTRY_DSN reaches the console (which hands it to ordered
// servers), and an unsafe one stops the start without repeating it.
func TestConsoleSentryDSN(t *testing.T) {
	keepSlogDefault(t)
	consoleEnv(t)
	saved := newConsole
	t.Cleanup(func() { newConsole = saved })
	var got console.Config
	newConsole = func(cfg console.Config) (*console.Server, error) {
		got = cfg
		return nil, errors.New("stop here")
	}
	t.Setenv("HATCHYARD_SENTRY_DSN", "https://abc123@o1.ingest.example.com/42")
	if code := runConsoleContext(context.Background(), nil, IO{Stdout: io.Discard, Stderr: io.Discard}); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if got.SentryDSN != "https://abc123@o1.ingest.example.com/42" {
		t.Fatal("SentryDSN did not reach the console")
	}
	t.Setenv("HATCHYARD_SENTRY_DSN", "http://abc123@o1.ingest.example.com/42")
	stderr := &syncBuffer{}
	got = console.Config{}
	if code := runConsoleContext(context.Background(), nil, IO{Stdout: io.Discard, Stderr: stderr}); code != 1 || !strings.Contains(stderr.String(), "HATCHYARD_SENTRY_DSN") || strings.Contains(stderr.String(), "abc123") || got.PublicURL != "" {
		t.Fatalf("bad DSN: exit %d, stderr %q", code, stderr.String())
	}
}

func TestAgentInstallRefusesUnsafeDSN(t *testing.T) {
	s, unit := installFakeSystemd(t, "linux", 0)
	dir := t.TempDir()
	writeK3sInstall(t, dir)
	t.Setenv("HATCHYARD_SENTRY_DSN", "https://abc123@o1.ingest.example.com/4 2")
	code, _, errOut := run(t, "agent", "install", "--config-dir", dir)
	if code == 0 || strings.Contains(errOut, "abc123") || !strings.Contains(errOut, "HATCHYARD_SENTRY_DSN") || len(s.argv) != 0 || fileExists(unit) {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
}
