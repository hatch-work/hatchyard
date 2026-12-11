package console

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/registrar"
	"github.com/hatch-work/hatchyard/internal/registrar/registrartest"
	"github.com/hatch-work/hatchyard/internal/stripe"
)

func TestDomainPriceCents(t *testing.T) {
	for cost, want := range map[int64]int64{1099: 1599, 1100: 1599, 1101: 1699, 2600: 3199, 4000: 4799, 1: 599} {
		if got := domainPriceCents(cost); got != want {
			t.Errorf("domainPriceCents(%d) = %d, want %d", cost, got, want)
		}
	}
}

// testRegistrar is a registrar client with a fake token, for checks that
// never call the registrar.
func testRegistrar(t *testing.T, production bool) *registrar.Client {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "registrar.token")
	if err := os.WriteFile(tokenFile, []byte(registrartest.DefaultToken), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := registrar.New(registrar.Config{User: registrartest.DefaultUser, TokenFile: tokenFile, Production: production})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDomainsNeedBilling(t *testing.T) {
	_, err := newWith(t, func(c *Config) { c.Domains = &DomainsConfig{Registrar: testRegistrar(t, false)} })
	if err == nil || !strings.Contains(err.Error(), "HATCHYARD_CONSOLE_STRIPE_KEY_FILE") {
		t.Fatalf("domains without billing: %v, want an error naming HATCHYARD_CONSOLE_STRIPE_KEY_FILE", err)
	}
	// An empty config is refused, never half on.
	if err := checkDomains(&DomainsConfig{}, testBillingConfig(t)); err == nil || !strings.Contains(err.Error(), "HATCHYARD_CONSOLE_REGISTRAR_TOKEN_FILE") {
		t.Fatalf("domains without a registrar: %v", err)
	}
}

func TestDomainsModesMustMatch(t *testing.T) {
	dir := t.TempDir()
	liveKey := filepath.Join(dir, "live")
	// A fake key in live shape; the client never calls Stripe here.
	if err := os.WriteFile(liveKey, []byte("sk_live_example"), 0o600); err != nil {
		t.Fatal(err)
	}
	liveStripe, err := stripe.New(stripe.Config{KeyFile: liveKey})
	if err != nil {
		t.Fatal(err)
	}
	if !liveStripe.Live() {
		t.Fatal("the sk_live_ client is not live")
	}
	test := testBillingConfig(t)
	live := &BillingConfig{Stripe: liveStripe, Webhook: test.Webhook}

	err = checkDomains(&DomainsConfig{Registrar: testRegistrar(t, false)}, live)
	if err == nil || !strings.Contains(err.Error(), "HATCHYARD_CONSOLE_REGISTRAR_SANDBOX") {
		t.Errorf("live Stripe with the registrar sandbox: %v, want an error naming HATCHYARD_CONSOLE_REGISTRAR_SANDBOX", err)
	}
	if err := checkDomains(&DomainsConfig{Registrar: testRegistrar(t, true)}, test); err == nil {
		t.Error("a Stripe test key with the live registrar was accepted")
	}
	if err := checkDomains(&DomainsConfig{Registrar: testRegistrar(t, false)}, test); err != nil {
		t.Errorf("test key with the sandbox: %v", err)
	}
	if err := checkDomains(&DomainsConfig{Registrar: testRegistrar(t, true)}, live); err != nil {
		t.Errorf("live key with the live registrar: %v", err)
	}
}

// domainRoute reports whether a route pattern serves a domain buying page.
func domainRoute(pattern string) bool {
	_, path, _ := strings.Cut(pattern, " ")
	if path == "" {
		path = pattern
	}
	return path == "/domains" || strings.HasPrefix(path, "/domains/")
}

func TestDomainsOffNoRoutes(t *testing.T) {
	e := newBillingEnv(t)
	if e.srv.domainsOn() {
		t.Fatal("domain buying is on with no registrar settings")
	}
	e.srv.routes(func(pattern string, _ func(http.ResponseWriter, *http.Request)) {
		if domainRoute(pattern) {
			t.Errorf("domain route %q registered with domain buying off", pattern)
		}
	})
	admin := e.admin()
	for _, page := range []string{"/workspaces", "/team", "/account"} {
		if body := admin.do("GET", page, nil).Body.String(); strings.Contains(body, `href="/domains`) {
			t.Errorf("%s links to domain buying", page)
		}
	}
	if rec := admin.do("GET", "/domains", nil); rec.Code != http.StatusNotFound {
		t.Errorf("GET /domains: %d, want 404", rec.Code)
	}
	if strings.Contains(e.log.String(), "domain buying") {
		t.Errorf("the log mentions domain buying with it off: %s", e.log.String())
	}
}

func TestDomainsOnLogsMode(t *testing.T) {
	e := newDomainsEnv(t)
	if !e.srv.domainsOn() {
		t.Fatal("domain buying is off with a registrar set")
	}
	logged := e.log.String()
	if !strings.Contains(logged, "domain buying is on (registrar sandbox)") {
		t.Errorf("start log %q lacks the domain buying line", logged)
	}
	if strings.Contains(logged, registrartest.DefaultToken) {
		t.Error("the log shows the registrar token")
	}
}
