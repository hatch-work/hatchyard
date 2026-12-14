package console

import (
	"bytes"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/stripe"
)

// testBillingConfig is a BillingConfig with fake secrets, for checks that
// never call Stripe.
func testBillingConfig(t *testing.T) *BillingConfig {
	t.Helper()
	dir := t.TempDir()
	keyFile, secretFile := filepath.Join(dir, "key"), filepath.Join(dir, "secret")
	if err := os.WriteFile(keyFile, []byte(testStripeKey), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretFile, []byte(testWebhookSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := stripe.New(stripe.Config{KeyFile: keyFile, BaseURL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	hook, err := stripe.NewWebhook(secretFile)
	if err != nil {
		t.Fatal(err)
	}
	return &BillingConfig{Stripe: client, Webhook: hook}
}

// newWith is New on a fresh store with tweak applied.
func newWith(t *testing.T, tweak func(*Config)) (*Server, error) {
	t.Helper()
	st, err := OpenStore(freshStorePath(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sealer, err := NewSealer(bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Store: st, Sealer: sealer, PublicURL: testPublicURL, Entries: shippedEntries(t)}
	tweak(&cfg)
	return New(cfg)
}

func TestBillingNeedsOrdering(t *testing.T) {
	_, err := newWith(t, func(c *Config) { c.Billing = testBillingConfig(t) })
	if err == nil || !strings.Contains(err.Error(), "HATCHYARD_CONSOLE_DO_TOKEN_FILE") {
		t.Fatalf("billing without ordering: %v, want an error naming HATCHYARD_CONSOLE_DO_TOKEN_FILE", err)
	}
	// Ordering without workspace names: every paid server needs its name.
	_, err = newWith(t, func(c *Config) {
		c.Billing = testBillingConfig(t)
		c.Provision = &ProvisionConfig{DO: newFakeDO(), Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64"}
	})
	if err == nil || !strings.Contains(err.Error(), "HATCHYARD_WORKSPACE_DOMAIN") {
		t.Fatalf("billing without names: %v, want an error naming HATCHYARD_WORKSPACE_DOMAIN", err)
	}
	// Half a config is refused, never half on.
	_, err = newWith(t, func(c *Config) {
		c.Billing = &BillingConfig{Stripe: testBillingConfig(t).Stripe}
		c.Provision = &ProvisionConfig{DO: newFakeDO(), Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64",
			Names: &WorkspaceNames{DNS: newRecordingDNS(), Domain: "example.com"}}
	})
	if err == nil || !strings.Contains(err.Error(), "HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE") {
		t.Fatalf("billing without a webhook secret: %v", err)
	}
}

// billingPaths are the addresses billing serves (Tasks 6 to 8) and Stripe
// calls. With billing off, every one is the catch-all's 404.
var billingPaths = []struct{ method, path string }{
	{"GET", "/billing"}, {"GET", "/billing/plans"}, {"POST", "/billing/checkout"}, {"GET", "/billing/return"},
	{"GET", "/billing/plan"}, {"POST", "/billing/plan"}, {"POST", "/billing/card"}, {"GET", "/billing/card/return"},
	{"GET", "/billing/cancel"}, {"POST", "/billing/cancel"}, {"POST", "/billing/resume"}, {"POST", "/api/stripe/webhook"},
}

func TestBillingOffChangesNothing(t *testing.T) {
	e := newTokenEnv(t)
	if e.srv.billingOn() {
		t.Fatal("billing is on in the default console")
	}
	e.srv.routes(func(pattern string, _ func(http.ResponseWriter, *http.Request)) {
		_, path, _ := strings.Cut(pattern, " ")
		if path == "" {
			path = pattern
		}
		if path == "/billing" || strings.HasPrefix(path, "/billing/") || path == "/api/stripe/webhook" {
			t.Errorf("billing route %q registered with billing off", pattern)
		}
	})
	signedOut := e.browser("192.0.2.60")
	for _, p := range billingPaths {
		for name, b := range map[string]*browser{"admin": e.b, "signed out": signedOut} {
			if name == "signed out" && p.method == "POST" && p.path != "/api/stripe/webhook" {
				// A form post without a session fails the CSRF check
				// before routing, at any address.
				continue
			}
			var form url.Values
			if p.method == "POST" {
				form = url.Values{"csrf": {e.b.csrf("/account")}}
			}
			rec := b.do(p.method, p.path, form)
			if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "Page not found") {
				t.Errorf("%s %s %s: %d, want the 404 page", name, p.method, p.path, rec.Code)
			}
		}
	}
	tb := e.signInTokens()
	m := jsonMap(t, e.workspace(tb.AccessToken))
	if v, ok := m["plan"]; !ok || v != nil {
		t.Errorf("plan = %v (present %t), want null", v, ok)
	}
	if links, _ := m["links"].(map[string]any); links["billing"] != nil {
		t.Errorf("links %v carry billing", links)
	}
	for _, page := range []string{"/workspaces", "/team", "/account"} {
		if body := e.b.do("GET", page, nil).Body.String(); strings.Contains(body, `href="/billing`) {
			t.Errorf("%s links to billing", page)
		}
	}
	m2, err := e.store.MembershipOf(e.acct)
	if err != nil {
		t.Fatal(err)
	}
	if p, err := e.srv.teamPlan(m2.TeamID); p != nil || err != nil {
		t.Errorf("teamPlan = %v, %v; want nil", p, err)
	}
}

// guardedHandler is the console's handler with one more route,
// GET /billing-guard-check, behind requireBillingAdmin.
func (e *billingEnv) guardedHandler() http.Handler {
	mux := http.NewServeMux()
	e.srv.routes(func(pattern string, h func(http.ResponseWriter, *http.Request)) { mux.HandleFunc(pattern, h) })
	mux.HandleFunc("GET /billing-guard-check", e.srv.requireBillingAdmin(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("for team admins"))
	}))
	return e.srv.wrap(mux)
}

func TestRequireBillingAdmin(t *testing.T) {
	e := newBillingEnv(t)
	e.h = e.guardedHandler()
	admin := e.admin()
	if rec := admin.do("GET", "/billing-guard-check", nil); rec.Code != http.StatusOK || rec.Body.String() != "for team admins" {
		t.Fatalf("team admin: %d %s", rec.Code, rec.Body.String())
	}
	for _, role := range []Role{RoleDeveloper, RoleContributor} {
		rec := e.memberAs(role).do("GET", "/billing-guard-check", nil)
		body := rec.Body.String()
		if rec.Code != http.StatusNotFound || !strings.Contains(body, "Page not found") ||
			!strings.Contains(body, "There is no page at this address. Go to the start page.") {
			t.Errorf("%s: %d %s, want the console's 404", role, rec.Code, body)
		}
		if strings.Contains(body, "for team admins") || strings.Contains(strings.ToLower(body), "admins only") {
			t.Errorf("%s: the page shows it exists: %s", role, body)
		}
	}
	// A second admin of the team is a team admin too.
	if rec := e.memberAs(RoleAdmin).do("GET", "/billing-guard-check", nil); rec.Code != http.StatusOK {
		t.Errorf("second admin: %d", rec.Code)
	}
	// Not signed in: the sign-in page, as on every page that needs one.
	rec := e.browser("192.0.2.70").do("GET", "/billing-guard-check", nil)
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/signin") {
		t.Errorf("signed out: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestTeamPlan(t *testing.T) {
	e := newBillingEnv(t)
	if !e.srv.billingOn() {
		t.Fatal("billing is off")
	}
	e.admin()
	acct, err := e.store.AccountByEmail("owner@example.test")
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.store.MembershipOf(acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	team := m.TeamID
	plan := func() workspacePlan {
		t.Helper()
		p, err := e.srv.teamPlan(team)
		if err != nil || p == nil {
			t.Fatalf("teamPlan = %v, %v", p, err)
		}
		return *p
	}
	if got := plan(); got != (workspacePlan{Status: planNone}) {
		t.Errorf("no subscription: %+v", got)
	}
	if links := e.srv.adminLinks(m); links["billing"] != testPublicURL+"/billing" {
		t.Errorf("admin links %v, want billing", links)
	}

	now := e.clock.Now()
	c := billingCheckout{ID: "chk1", TeamID: team, AccountID: acct.ID, Plan: "plus", Interval: intervalYear, State: checkoutOpen, CreatedAt: now}
	if err := e.store.CreateCheckout(c); err != nil {
		t.Fatal(err)
	}
	sub := billingSub{TeamID: team, SubscriptionID: "sub_1", Plan: "plus", Interval: intervalYear, Status: subActive,
		PeriodEnd: now.Add(365 * 24 * time.Hour), StripeUpdated: 1}
	if applied, err := e.store.ApplyPaidCheckout(c, "cus_1", sub, planStandard, now); err != nil || !applied {
		t.Fatalf("apply: %v %v", applied, err)
	}
	if got := plan(); got != (workspacePlan{Status: subActive, Name: "Plus"}) {
		t.Errorf("paid for Plus: %+v", got)
	}
	sub.Status, sub.StripeUpdated = subPastDue, 2
	if written, err := e.store.UpdateSubscription(sub, planStandard, now); err != nil || !written {
		t.Fatalf("update: %v %v", written, err)
	}
	if got := plan(); got != (workspacePlan{Status: subPastDue, Name: "Plus"}) {
		t.Errorf("past due: %+v", got)
	}
	// Enterprise is set by the owner and wins over any subscription.
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = 'enterprise' WHERE id = ?`, team); err != nil {
		t.Fatal(err)
	}
	if got := plan(); got != (workspacePlan{Status: subActive, Name: "Enterprise"}) {
		t.Errorf("enterprise: %+v", got)
	}
}

// The webhook checks signatures against the console's clock, and the fake
// holds a price for every lookup key at the catalogue's cents.
func TestBillingEnvWiring(t *testing.T) {
	e := newBillingEnv(t)
	if e.srv.billing.Webhook.Now == nil || !e.srv.billing.Webhook.Now().Equal(e.clock.Now()) {
		t.Fatal("the webhook clock is not the console's")
	}
	e.clock.Advance(time.Hour)
	if !e.srv.billing.Webhook.Now().Equal(e.clock.Now()) {
		t.Fatal("the webhook clock does not follow the console's")
	}
	if len(e.prices) != 2*len(billingPlans) {
		t.Fatalf("prices %v", e.prices)
	}
	if e.srv.mail != e.mail {
		t.Fatal("the console's mail is not the recorder")
	}
	raw, err := os.ReadFile(e.secretFile)
	if err != nil || strings.TrimSpace(string(raw)) != testWebhookSecret {
		t.Fatalf("secret file: %q %v", raw, err)
	}
}
