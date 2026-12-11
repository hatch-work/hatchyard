package console

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
	// hatchSecret is Hatch's client secret once hatchTokens added it.
	hatchSecret string
}

// newBillingEnv starts a fake Stripe that holds a price for each of the
// catalogue's four lookup keys, at the catalogue's cents, and a console
// whose Config.Billing talks to it. tweaks change the Config after that,
// before New.
func newBillingEnv(t *testing.T, tweaks ...func(*Config)) *billingEnv {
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
		for _, tw := range tweaks {
			tw(c)
		}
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

// oidc is the billing console as the sign-in tests see it: Hatch is a
// registered client, and memberEmail is an account, the admin of its own
// team (which has no plan).
func (e *billingEnv) oidc() *oidcEnv {
	e.t.Helper()
	e.addClient(oidcHatch)
	return &oidcEnv{testEnv: e.testEnv, acct: e.addAccount(memberEmail, memberPassword, false)}
}

// adminTeam is the account and team of admin().
func (e *billingEnv) adminTeam() (acct, team int64) {
	e.t.Helper()
	e.admin()
	a, err := e.store.AccountByEmail("owner@example.test")
	if err != nil {
		e.t.Fatal(err)
	}
	return a.ID, teamOf(e.t, e.testEnv, a.ID)
}

// checkout chooses plan and interval on Choose a plan as b and posts it,
// wanting a 303 to the fake's payment page. It returns the checkout row's
// id and its Checkout Session's.
func (e *billingEnv) checkout(b *browser, plan, interval string) (rowID, sessionID string) {
	e.t.Helper()
	tok := b.csrf("/billing/plans")
	rec := b.do("POST", "/billing/checkout", url.Values{"csrf": {tok}, "plan": {plan}, "interval": {interval}})
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, e.stripe.URL+"/pay/") {
		e.t.Fatalf("checkout: %d %q %s", rec.Code, loc, rec.Body.String())
	}
	sessionID = strings.TrimPrefix(loc, e.stripe.URL+"/pay/")
	c, err := e.store.CheckoutBySession(sessionID)
	if err != nil {
		e.t.Fatalf("no checkout row for %s: %v", sessionID, err)
	}
	return c.ID, sessionID
}

// completed marks the session paid at the fake, as if the admin paid, and
// returns the session as the event carries it.
func (e *billingEnv) completed(sessionID string) json.RawMessage {
	e.t.Helper()
	raw, err := e.stripe.CompleteCheckout(sessionID)
	if err != nil {
		e.t.Fatal(err)
	}
	return raw
}

// pay completes the session at the fake and posts the signed
// checkout.session.completed event to the webhook.
func (e *billingEnv) pay(sessionID string) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.post(stripetest.Event{ID: "evt_" + sessionID, Type: "checkout.session.completed", Object: e.completed(sessionID)})
}

// post signs ev with the webhook secret now and posts it to the webhook. A
// zero Created is now.
func (e *billingEnv) post(ev stripetest.Event) *httptest.ResponseRecorder {
	e.t.Helper()
	if ev.Created.IsZero() {
		ev.Created = e.clock.Now()
	}
	payload, header := stripetest.SignedEvent(testWebhookSecret, e.clock.Now(), ev)
	return e.postRaw(payload, header)
}

// postRaw posts payload to the webhook with the Stripe-Signature header
// ("" sends none), from Stripe's side: no cookie, no form.
func (e *billingEnv) postRaw(payload []byte, header string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", testPublicURL+StripeWebhookPath, bytes.NewReader(payload))
	req.RemoteAddr = "198.51.100.7:443"
	req.Header.Set("Content-Type", "application/json")
	if header != "" {
		req.Header.Set("Stripe-Signature", header)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

// count is the number of rows of table where the condition holds.
func (e *billingEnv) count(table, where string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM `+table+` WHERE `+where, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// stripeCalls are the fake's requests to path with method.
func (e *billingEnv) stripeCalls(method, path string) []stripetest.Request {
	var out []stripetest.Request
	for _, r := range e.stripe.Requests() {
		if r.Method == method && strings.HasPrefix(r.Path, path) {
			out = append(out, r)
		}
	}
	return out
}

// accountOf is the account b is signed in as.
func (e *billingEnv) accountOf(b *browser) int64 {
	e.t.Helper()
	se, err := e.store.SessionByHash(hashToken(b.cookies[sessionCookie].Value))
	if err != nil {
		e.t.Fatal(err)
	}
	return se.AccountID
}
