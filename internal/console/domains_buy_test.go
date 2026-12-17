package console

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/registrar"
	"github.com/hatch-work/hatchyard/internal/registrar/registrartest"
	"github.com/hatch-work/hatchyard/internal/stripe"
	"github.com/hatch-work/hatchyard/internal/stripe/stripetest"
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

// shopSiteApp is the app on the placed team's workspace.
const shopSiteApp = "app-site"

// place gives admin's team a named workspace, pinned to the env's fake
// gateway, with one app, so the team has hosting and an app to point a
// domain at. It returns the install's console id.
func (e *domainsEnv) place() string {
	e.t.Helper()
	id := e.admin().mustAddInstall("Shop box", e.gw.URL(), gwKeyA)
	port := e.gw.URL()[strings.LastIndex(e.gw.URL(), ":"):]
	if _, err := e.store.db.Exec(`UPDATE installs SET url = ?, pin_ip = '127.0.0.1' WHERE id = ?`, "http://yard."+wsDomain+port, id); err != nil {
		e.t.Fatal(err)
	}
	e.gw.mu.Lock()
	e.gw.apps = append(e.gw.apps, gateway.App{ID: shopSiteApp, Name: "site", Recipe: "uptime-kuma"})
	e.gw.mu.Unlock()
	return id
}

// otherAdmin is a browser signed in as the admin of a second team, and
// that team's id.
func (e *domainsEnv) otherAdmin() (*browser, int64) {
	e.t.Helper()
	b, acct := e.signedInBrowser("other@example.test", "192.0.2.181")
	return b, teamOf(e.t, e.testEnv, acct)
}

// order stores an order of team for name in state, as if made earlier.
func (e *domainsEnv) order(team int64, name, state string) domainOrder {
	e.t.Helper()
	id, err := newRowID()
	if err != nil {
		e.t.Fatal(err)
	}
	now := e.clock.Now()
	o := domainOrder{ID: id, TeamID: team, Kind: domainKindBuy, Domain: name, Years: 1, CostCents: 1099, PriceCents: 1599,
		State: state, CreatedAt: now, UpdatedAt: now}
	if err := e.store.CreateDomainOrder(o); err != nil {
		e.t.Fatal(err)
	}
	return o
}

// bought records name as bought by team.
func (e *domainsEnv) bought(team int64, name string) {
	e.t.Helper()
	o := e.order(team, name, domainRegistered)
	if _, err := e.store.db.Exec(`INSERT INTO bought_domains (name, team_id, order_id, expires_at, created_at) VALUES (?, ?, ?, ?, ?)`,
		name, team, o.ID, ts(e.clock.Now().AddDate(1, 0, 0)), ts(e.clock.Now())); err != nil {
		e.t.Fatal(err)
	}
}

// buyForm is a filled-in buy form for name at shown cents, pointing at app.
func buyForm(csrf, name string, shown int64, app string) url.Values {
	return url.Values{"csrf": {csrf}, "name": {name}, "shown_cents": {strconv.FormatInt(shown, 10)}, "app": {app},
		"first_name": {"Ada"}, "last_name": {"Example"}, "email": {"ada@example.com"}, "phone": {"+44 20 7946 0000"},
		"address1": {"1 Example Street"}, "city": {"Exampleton"}, "state": {"Example"}, "postal_code": {"EX1 1EX"}, "country": {"gb"}}
}

// buy posts the buy form as b.
func (e *domainsEnv) buy(b *browser, form url.Values) *httptest.ResponseRecorder {
	e.t.Helper()
	return b.do("POST", "/domains/checkout", form)
}

// offered reports whether body offers name for sale.
func offered(body, name string) bool {
	return strings.Contains(body, `href="/domains/buy?name=`+url.QueryEscape(name)+`"`)
}

func TestDomainSearchFiltersAndPrices(t *testing.T) {
	e := newDomainsEnv(t)
	// No workspace domain here: only the console's own name is held back.
	e.srv.names.Store(nil)
	e.reg.SetPrice("example.com", registrartest.Price{Purchase: "10.99", Renewal: "12.99"})
	e.reg.SetPrice("example.org", registrartest.Price{Purchase: "2500", Renewal: "2500", Premium: true})
	e.reg.SetPrice("example.net", registrartest.Price{Unavailable: true, Reason: "Domain is not available."})
	e.reg.SetPrice("example.test", registrartest.Price{Purchase: "10.99"})
	e.reg.SetPrice("example.example", registrartest.Price{Purchase: "10.99"})
	e.reg.SetPrice("pending.example", registrartest.Price{Purchase: "10.99"})
	_, other := e.otherAdmin()
	e.bought(other, "example.example")
	e.order(other, "pending.example", domainPendingPayment)

	rec := e.admin().do("GET", "/domains/search?q=example", nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !offered(body, "example.com") {
		t.Fatalf("search: %d, example.com not offered: %s", rec.Code, plainText(body))
	}
	if !strings.Contains(plainText(body), "$15.99 a year") {
		t.Errorf("example.com is not shown at $15.99 a year: %s", plainText(body))
	}
	for _, n := range []string{"example.org", "example.net", "example.test", "example.example", "pending.example"} {
		if offered(body, n) {
			t.Errorf("%s is offered", n)
		}
	}
	if strings.Contains(strings.ToLower(plainText(body)), "premium") {
		t.Error("the page says premium")
	}
	// Nothing free: the empty words.
	rec = e.admin().do("GET", "/domains/search?q=nothing-here", nil)
	if rec.Code != http.StatusOK || !strings.Contains(plainText(rec.Body.String()), domainSearchNone) {
		t.Errorf("empty search: %d %s", rec.Code, plainText(rec.Body.String()))
	}
	// The registrar not answering.
	e.reg.FailNext("domains:search", http.StatusServiceUnavailable, `{"message":"Service Unavailable"}`)
	rec = e.admin().do("GET", "/domains/search?q=example", nil)
	if rec.Code != http.StatusBadGateway || !strings.Contains(plainText(rec.Body.String()), domainSearchDown) {
		t.Errorf("outage: %d %s", rec.Code, plainText(rec.Body.String()))
	}
}

func TestDomainSearchRateLimited(t *testing.T) {
	e := newDomainsEnv(t)
	e.reg.SetPrice("example.org", registrartest.Price{Purchase: "10.99"})
	b := e.admin()
	for i := 0; i < domainSearchesPerWindow; i++ {
		if rec := b.do("GET", "/domains/search?q=example", nil); rec.Code != http.StatusOK {
			t.Fatalf("search %d: %d", i+1, rec.Code)
		}
		e.clock.Advance(time.Second)
	}
	rec := b.do("GET", "/domains/search?q=example", nil)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(plainText(rec.Body.String()), "Too many searches. Wait a few minutes and try again.") {
		t.Errorf("search 31: %d %s", rec.Code, plainText(rec.Body.String()))
	}
	if n := e.reg.Count("domains:search"); n != domainSearchesPerWindow {
		t.Errorf("the registrar saw %d searches, want %d", n, domainSearchesPerWindow)
	}
	e.clock.Advance(domainSearchWindow)
	if rec := b.do("GET", "/domains/search?q=example", nil); rec.Code != http.StatusOK {
		t.Errorf("after the window: %d", rec.Code)
	}
}

func TestDomainSearchNeverUnderWorkspaceDomain(t *testing.T) {
	e := newDomainsEnv(t)
	if e.srv.workspaceDomain() != "example.com" {
		t.Fatalf("workspace domain %q", e.srv.workspaceDomain())
	}
	for _, n := range []string{"example.com", "shop.example.com", "example.org"} {
		e.reg.SetPrice(n, registrartest.Price{Purchase: "10.99"})
	}
	b := e.admin()
	body := b.do("GET", "/domains/search?q=example.com", nil).Body.String()
	if offered(body, "example.com") || offered(body, "shop.example.com") {
		t.Errorf("a name at or under the workspace domain is offered: %s", plainText(body))
	}
	if !offered(body, "example.org") {
		t.Errorf("example.org is not offered: %s", plainText(body))
	}
	for name, want := range map[string]bool{
		"example.com": false, "a.example.com": false, "com": false, "EXAMPLE.COM.": false,
		"console.example.test": false, "example.test": false, "x.console.example.test": false,
		"example.org": true, "example-com.org": true,
	} {
		if got := e.srv.zoneAllowed(name); got != want {
			t.Errorf("zoneAllowed(%q) = %v, want %v", name, got, want)
		}
	}
	e.place()
	if rec := b.do("GET", "/domains/buy?name=shop.example.com", nil); rec.Code != http.StatusBadRequest ||
		!strings.Contains(plainText(rec.Body.String()), "shop.example.com can't be bought here. Try another name.") {
		t.Errorf("buy page under the workspace domain: %d", rec.Code)
	}
	if rec := e.buy(b, buyForm(b.csrf("/domains"), "example.com", 1599, "")); rec.Code != http.StatusBadRequest {
		t.Errorf("checkout of the workspace domain: %d", rec.Code)
	}
	if n := e.count("domain_orders", "1"); n != 0 {
		t.Errorf("%d orders", n)
	}
}

func TestDomainCheckoutParams(t *testing.T) {
	e := newDomainsEnv(t)
	in := e.place()
	_, team := e.adminTeam()
	e.reg.SetPrice("example.org", registrartest.Price{Purchase: "10.99", Renewal: "12.99"})
	b := e.admin()
	b.header.Set("X-Forwarded-Host", "evil.example.test")
	b.header.Set("X-Forwarded-Proto", "http")
	b.header.Set("Forwarded", "host=evil.example.test")

	page := b.do("GET", "/domains/buy?name=example.org", nil)
	text := plainText(page.Body.String())
	if page.Code != http.StatusOK || !strings.Contains(text, "You're buying example.org for $15.99 a year, for Years 1 year ($15.99) 2 years ($31.98) 3 years ($47.97) 4 years ($63.96) 5 years ($79.95) . After that it renews every year for $17.99 a year, unless you turn auto-renew off. It will point at") {
		t.Fatalf("buy page: %d %s", page.Code, text)
	}
	for _, want := range []string{"No app", `<optgroup label="Shop box">`, `>site</option>`, domainRegistryNote, "Continue to payment"} {
		if !strings.Contains(page.Body.String(), want) {
			t.Errorf("the buy page lacks %q", want)
		}
	}
	if !strings.Contains(page.Body.String(), `name="shown_cents" value="1599"`) {
		t.Error("the buy page does not carry the price shown")
	}
	if csp := page.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self' https://checkout.stripe.com") {
		t.Errorf("CSP %q", csp)
	}

	rec := e.buy(b, buyForm(b.csrf("/domains"), "Example.ORG", 1599, in+"/"+shopSiteApp))
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, e.stripe.URL+"/pay/") {
		t.Fatalf("checkout: %d %q %s", rec.Code, loc, plainText(rec.Body.String()))
	}
	sess := strings.TrimPrefix(loc, e.stripe.URL+"/pay/")
	o, err := e.store.DomainOrderBySession(sess)
	if err != nil {
		t.Fatal(err)
	}
	calls := e.stripeCalls("POST", "/v1/checkout/sessions")
	if len(calls) != 1 {
		t.Fatalf("%d sessions made", len(calls))
	}
	f := calls[0].Form
	for k, v := range map[string]string{
		"mode":                                           "payment",
		"line_items[0][price_data][unit_amount]":         "1599",
		"line_items[0][price_data][currency]":            "usd",
		"line_items[0][price_data][product_data][name]":  "example.org (1 year)",
		"line_items[0][quantity]":                        "1",
		"expires_at":                                     strconv.FormatInt(e.clock.Now().Add(checkoutExpiry).Unix(), 10),
		"success_url":                                    testPublicURL + "/domains/return?o=" + o.ID,
		"cancel_url":                                     testPublicURL + "/domains?cancelled=1",
		"client_reference_id":                            o.ID,
		"metadata[domain_order_id]":                      o.ID,
		"metadata[team_id]":                              strconv.FormatInt(team, 10),
		"payment_intent_data[metadata][domain_order_id]": o.ID,
	} {
		if got := f.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if calls[0].IdempotencyKey != o.ID {
		t.Errorf("Idempotency-Key %q, want the order id %q", calls[0].IdempotencyKey, o.ID)
	}
	if made := e.stripeCalls("POST", "/v1/customers"); len(made) != 1 || made[0].IdempotencyKey != "customer:dom:"+o.ID {
		t.Errorf("customer calls %+v", made)
	}
	if cus, err := e.store.BillingCustomer(team); err != nil || cus != f.Get("customer") {
		t.Errorf("stored customer %q (%v), session's %q", cus, err, f.Get("customer"))
	}
	if o.TeamID != team || o.State != domainPendingPayment || o.Domain != "example.org" || o.CostCents != 1099 || o.PriceCents != 1599 ||
		o.StackID != in || o.AppID != shopSiteApp || o.Years != 1 || o.Kind != domainKindBuy {
		t.Errorf("order %+v", o)
	}
	if strings.Contains(string(o.SealedContact), "ada@example.com") {
		t.Error("the contact is stored in the clear")
	}
	c, err := e.srv.openContact(o.ID, o.SealedContact)
	if err != nil || c.Email != "ada@example.com" || c.Phone != "+442079460000" || c.Country != "GB" {
		t.Errorf("sealed contact %+v, %v", c, err)
	}

	// The return applies through the session and always goes to /domains.
	ret := b.do("GET", "/domains/return?o="+o.ID, nil)
	if ret.Code != http.StatusSeeOther || ret.Header().Get("Location") != "/domains" {
		t.Errorf("return: %d %q", ret.Code, ret.Header().Get("Location"))
	}
	if gets := e.stripeCalls("GET", "/v1/checkout/sessions/"+sess); len(gets) != 1 {
		t.Errorf("%d session reads on return", len(gets))
	}
	if rec := b.do("GET", "/domains/return?o=nope", nil); rec.Code != http.StatusNotFound {
		t.Errorf("unknown order: %d", rec.Code)
	}
	if body := plainText(b.do("GET", "/domains?cancelled=1", nil).Body.String()); !strings.Contains(body, "Nothing was charged.") {
		t.Errorf("cancelled: %s", body)
	}
	// The name has an open order: search no longer offers it.
	if body := b.do("GET", "/domains/search?q=example.org", nil).Body.String(); offered(body, "example.org") {
		t.Error("a name being bought is offered")
	}
	// Stripe's expiry closes the order and frees the name.
	exp := e.post(stripetest.Event{ID: "evt_exp_" + sess, Type: "checkout.session.expired",
		Object: []byte(`{"id":"` + sess + `","object":"checkout.session","mode":"payment","status":"expired"}`)})
	if exp.Code != http.StatusOK {
		t.Fatalf("expired event: %d", exp.Code)
	}
	if o, err := e.store.DomainOrder(o.ID); err != nil || o.State != domainExpired || o.SealedContact != nil {
		t.Errorf("after expiry: %+v, %v", o, err)
	}
}

func TestDomainCheckoutPriceChangedShowsNewPrice(t *testing.T) {
	e := newDomainsEnv(t)
	in := e.place()
	e.reg.SetPrice("example.org", registrartest.Price{Purchase: "10.99"})
	b := e.admin()
	e.reg.SetPrice("example.org", registrartest.Price{Purchase: "12.99"})
	rec := e.buy(b, buyForm(b.csrf("/domains"), "example.org", 1599, in+"/"+shopSiteApp))
	text := plainText(rec.Body.String())
	if rec.Code != http.StatusConflict || !strings.Contains(text, "The price of example.org is now $17.99 a year. Check it and continue.") {
		t.Fatalf("price moved: %d %s", rec.Code, text)
	}
	if !strings.Contains(rec.Body.String(), `name="shown_cents" value="1799"`) {
		t.Error("the page drawn again does not carry the new price")
	}
	if n := len(e.stripeCalls("POST", "/v1/checkout/sessions")); n != 0 {
		t.Errorf("%d sessions made", n)
	}
	if n := e.count("domain_orders", "1"); n != 0 {
		t.Errorf("%d orders", n)
	}
	// At the new price it goes through.
	if rec := e.buy(b, buyForm(b.csrf("/domains"), "example.org", 1799, "")); rec.Code != http.StatusSeeOther {
		t.Errorf("at the new price: %d", rec.Code)
	}
}

func TestDomainCheckoutClientPriceNeverCharged(t *testing.T) {
	e := newDomainsEnv(t)
	e.place()
	e.reg.SetPrice("example.org", registrartest.Price{Purchase: "10.99"})
	b := e.admin()
	for _, shown := range []string{"1", "0", "-1599", "abc", "", "1599.00", "159900"} {
		f := buyForm(b.csrf("/domains"), "example.org", 0, "")
		f.Set("shown_cents", shown)
		if rec := e.buy(b, f); rec.Code != http.StatusConflict {
			t.Errorf("shown_cents %q: %d", shown, rec.Code)
		}
	}
	if n := len(e.stripeCalls("POST", "/v1/checkout/sessions")); n != 0 {
		t.Errorf("%d sessions made for prices that were not the quote", n)
	}
	if n := e.count("domain_orders", "1"); n != 0 {
		t.Errorf("%d orders", n)
	}
	if rec := e.buy(b, buyForm(b.csrf("/domains"), "example.org", 1599, "")); rec.Code != http.StatusSeeOther {
		t.Fatalf("the quoted price: %d", rec.Code)
	}
	for _, c := range e.stripeCalls("POST", "/v1/checkout/sessions") {
		if c.Form.Get("line_items[0][price_data][unit_amount]") != "1599" {
			t.Errorf("a session for %s cents", c.Form.Get("line_items[0][price_data][unit_amount]"))
		}
	}
}

func TestDomainCheckoutNameBusy(t *testing.T) {
	e := newDomainsEnv(t)
	e.place()
	e.reg.SetPrice("example.org", registrartest.Price{Purchase: "10.99"})
	_, other := e.otherAdmin()
	e.order(other, "example.org", domainPendingPayment)
	b := e.admin()
	rec := e.buy(b, buyForm(b.csrf("/domains"), "example.org", 1599, ""))
	if rec.Code != http.StatusConflict || !strings.Contains(plainText(rec.Body.String()), "Someone is already buying example.org, or it is taken. Try another name.") {
		t.Errorf("busy: %d %s", rec.Code, plainText(rec.Body.String()))
	}
	if n := len(e.stripeCalls("POST", "/v1/checkout/sessions")); n != 0 {
		t.Errorf("%d sessions made", n)
	}
	if n := e.count("domain_orders", "1"); n != 1 {
		t.Errorf("%d orders", n)
	}
}

func TestDomainCheckoutForeignApp(t *testing.T) {
	e := newDomainsEnv(t)
	e.place()
	e.reg.SetPrice("example.org", registrartest.Price{Purchase: "10.99"})
	ob, _ := e.otherAdmin()
	og := newFakeGateway(t, gwKeyB, "fedcba9876543210fedcba9876543210")
	og.apps = []gateway.App{{ID: "app-theirs", Name: "theirs", Recipe: "uptime-kuma"}}
	theirs := ob.mustAddInstall("Their box", og.URL(), gwKeyB)
	b := e.admin()
	for _, app := range []string{theirs + "/app-theirs", theirs + "/" + shopSiteApp, "nope/" + shopSiteApp, "garbage"} {
		rec := e.buy(b, buyForm(b.csrf("/domains"), "example.org", 1599, app))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("app %q: %d", app, rec.Code)
		}
	}
	if n := e.count("domain_orders", "1"); n != 0 {
		t.Errorf("%d orders", n)
	}
	if n := len(e.stripeCalls("POST", "/v1/checkout/sessions")); n != 0 {
		t.Errorf("%d sessions made", n)
	}
	// A contact the registry would refuse: the page again, with the reason.
	f := buyForm(b.csrf("/domains"), "example.org", 1599, "")
	f.Set("phone", "12")
	rec := e.buy(b, f)
	if rec.Code != http.StatusBadRequest || !strings.Contains(plainText(rec.Body.String()), "The registrant's phone must be in international form") {
		t.Errorf("bad phone: %d %s", rec.Code, plainText(rec.Body.String()))
	}
}

func TestDomainCheckoutUnplacedTeam(t *testing.T) {
	e := newDomainsEnv(t)
	e.reg.SetPrice("example.org", registrartest.Price{Purchase: "10.99"})
	b := e.admin()
	rec := e.buy(b, buyForm(b.csrf("/domains"), "example.org", 1599, ""))
	if rec.Code != http.StatusConflict || !strings.Contains(plainText(rec.Body.String()), "Choose a hosting plan before buying a domain.") {
		t.Errorf("unplaced checkout: %d %s", rec.Code, plainText(rec.Body.String()))
	}
	if !strings.Contains(rec.Body.String(), `href="/billing/plans"`) {
		t.Error("no link to Choose a plan")
	}
	if rec := b.do("GET", "/domains/buy?name=example.org", nil); rec.Code != http.StatusConflict {
		t.Errorf("unplaced buy page: %d", rec.Code)
	}
	if n := e.count("domain_orders", "1"); n != 0 {
		t.Errorf("%d orders", n)
	}
	if n := len(e.stripe.Requests()); n != 0 {
		t.Errorf("%d calls to Stripe", n)
	}
}

func TestDomainRoutesOnlyForTeamAdmins(t *testing.T) {
	e := newDomainsEnv(t)
	e.place()
	e.reg.SetPrice("example.org", registrartest.Price{Purchase: "10.99"})
	admin := e.admin()
	rec := e.buy(admin, buyForm(admin.csrf("/domains"), "example.org", 1599, ""))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("checkout: %d", rec.Code)
	}
	o, err := e.store.DomainOrderBySession(strings.TrimPrefix(rec.Header().Get("Location"), e.stripe.URL+"/pay/"))
	if err != nil {
		t.Fatal(err)
	}
	if body := admin.do("GET", "/workspaces", nil).Body.String(); !strings.Contains(body, `href="/domains"`) {
		t.Error("a team admin has no Domains link")
	}
	dev, con := e.memberAs(RoleDeveloper), e.memberAs(RoleContributor)
	site, siteID := e.signedInSiteAdmin("site@example.test", "192.0.2.180")
	if _, err := e.store.db.Exec(`DELETE FROM memberships WHERE account_id = ?`, siteID); err != nil {
		t.Fatal(err)
	}
	other, _ := e.otherAdmin()
	stripeCalls, regCalls := len(e.stripe.Requests()), len(e.reg.Requests())
	is404 := func(who string, rec *httptest.ResponseRecorder, what string) {
		t.Helper()
		body := plainText(rec.Body.String())
		if rec.Code != http.StatusNotFound || !strings.Contains(body, "Page not found") ||
			!strings.Contains(body, "There is no page at this address. Go to the start page.") {
			t.Errorf("%s %s: %d, want the console's 404", who, what, rec.Code)
		}
	}
	for who, b := range map[string]*browser{"developer": dev, "contributor": con, "site admin in no team": site} {
		for _, path := range []string{"/domains", "/domains?cancelled=1", "/domains/search?q=example", "/domains/buy?name=example.org", "/domains/return?o=" + o.ID} {
			is404(who, b.do("GET", path, nil), "GET "+path)
		}
		is404(who, e.buy(b, buyForm(b.csrf("/account"), "example.org", 1599, "")), "POST /domains/checkout")
		if body := b.do("GET", "/account", nil).Body.String(); strings.Contains(body, `href="/domains"`) {
			t.Errorf("%s has a Domains link", who)
		}
	}
	// An admin of another team does not find this team's order.
	is404("other team's admin", other.do("GET", "/domains/return?o="+o.ID, nil), "GET /domains/return")
	if n := len(e.stripe.Requests()); n != stripeCalls {
		t.Errorf("%d calls to Stripe from people who are not this team's admins", n-stripeCalls)
	}
	if n := len(e.reg.Requests()); n != regCalls {
		t.Errorf("%d calls to the registrar from people who are not this team's admins", n-regCalls)
	}
	if n := e.count("domain_orders", "1"); n != 1 {
		t.Errorf("%d orders", n)
	}
	if got, err := e.store.DomainOrder(o.ID); err != nil || got.State != domainPendingPayment {
		t.Errorf("the order changed: %+v, %v", got, err)
	}
}

// domainPaths are the addresses domain buying serves, filled in with a
// name and an order id. With domain buying off, every one is the
// catch-all's 404.
func domainPaths(name, order string) []struct{ method, path string } {
	return []struct{ method, path string }{
		{"GET", "/domains"}, {"GET", "/domains?cancelled=1"}, {"GET", "/domains/search?q=x"},
		{"GET", "/domains/buy?name=" + name}, {"GET", "/domains/return?o=" + order}, {"GET", "/domains/" + name},
		{"POST", "/domains/checkout"}, {"POST", "/domains/" + name + "/app"},
	}
}

func TestDomainsOffEveryDomainPathIs404(t *testing.T) {
	billingOn := newBillingEnv(t)
	bothOff := newInstallEnv(t)
	offAdmin, _ := bothOff.signedInBrowser("owner@example.test", "192.0.2.170")
	for name, c := range map[string]struct {
		e          *testEnv
		b          *browser
		workspaces int
	}{
		"billing on, domains off": {billingOn.testEnv, billingOn.admin(), http.StatusSeeOther},
		"both off":                {bothOff, offAdmin, http.StatusOK},
	} {
		if c.e.srv.domainsOn() {
			t.Fatalf("%s: domain buying is on", name)
		}
		for _, p := range domainPaths("example.com", "0123456789abcdef0123456789abcdef") {
			var form url.Values
			if p.method == "POST" {
				form = buyForm(c.b.csrf("/account"), "example.com", 1599, "")
			}
			rec := c.b.do(p.method, p.path, form)
			if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "Page not found") {
				t.Errorf("%s: team admin %s %s: %d, want the 404 page", name, p.method, p.path, rec.Code)
			}
		}
		// As before: with billing on, a team admin with no plan is sent to
		// choose one; with billing off, the page renders.
		rec := c.b.do("GET", "/workspaces", nil)
		if rec.Code != c.workspaces || (rec.Code == http.StatusSeeOther && rec.Header().Get("Location") != "/billing/plans") {
			t.Errorf("%s: /workspaces: %d %q, want %d", name, rec.Code, rec.Header().Get("Location"), c.workspaces)
		}
		if strings.Contains(rec.Body.String(), `href="/domains`) {
			t.Errorf("%s: /workspaces links to domain buying", name)
		}
		var n int
		if err := c.e.store.db.QueryRow(`SELECT count(*) FROM domain_orders`).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s: %d domain orders, %v", name, n, err)
		}
	}
	if n := len(billingOn.stripe.Requests()); n != 0 {
		t.Errorf("%d calls to Stripe with domain buying off", n)
	}
}

// The signed-out and cross-account route sweep, over a console with domain
// buying on: no /domains route answers 200 signed out, and another team's
// admin never reaches this team's domains, orders, Stripe or the registrar.
func TestSweepEveryRouteWithDomainsOn(t *testing.T) {
	e := newDomainsEnv(t)
	install := e.place()
	e.reg.SetPrice("example.org", registrartest.Price{Purchase: "10.99"})
	_, team := e.adminTeam()
	admin := e.admin()
	const bought, pending = "example.net", "example.info"
	e.bought(team, bought)
	o := e.order(team, pending, domainPendingPayment)
	app := install + "/" + shopSiteApp

	// Each domain route's concrete path, with this team's name and order.
	// ids marks the routes that carry one: another team gets 404 on them.
	fill := map[string]string{
		"GET /domains":               "/domains",
		"GET /domains/search":        "/domains/search?q=example",
		"GET /domains/buy":           "/domains/buy?name=example.org",
		"POST /domains/checkout":     "/domains/checkout",
		"GET /domains/return":        "/domains/return?o=" + o.ID,
		"GET /domains/{name}":        "/domains/" + bought,
		"POST /domains/{name}/app":   "/domains/" + bought + "/app",
		"POST /domains/{name}/renew": "/domains/" + bought + "/renew",
	}
	ids := map[string]bool{"GET /domains/return": true, "GET /domains/{name}": true, "POST /domains/{name}/app": true,
		"POST /domains/{name}/renew": true}
	var routes []string
	for _, p := range registeredRoutes(e.srv) {
		if !domainRoute(p) {
			continue
		}
		if _, ok := fill[p]; !ok {
			t.Fatalf("domain route %s is not in the sweep: add it", p)
		}
		routes = append(routes, p)
	}
	if len(routes) != len(fill) {
		t.Fatalf("the console registers %d domain routes, the sweep lists %d", len(routes), len(fill))
	}

	// The paths are real: this team's admin reaches every page.
	for _, p := range routes {
		if method, _, _ := strings.Cut(p, " "); method != "GET" || p == "GET /domains/return" {
			continue // the return page sends the browser on
		}
		if rec := admin.do("GET", fill[p], nil); rec.Code != http.StatusOK {
			t.Fatalf("the team admin gets %d on %s: %s", rec.Code, fill[p], plainText(rec.Body.String()))
		}
	}

	stripeCalls, regCalls := len(e.stripe.Requests()), len(e.reg.Requests())
	calls := func(who, p string) {
		t.Helper()
		if n := len(e.stripe.Requests()); n != stripeCalls {
			t.Errorf("%s %s called Stripe", who, p)
		}
		if n := len(e.reg.Requests()); n != regCalls {
			t.Errorf("%s %s called the registrar", who, p)
		}
	}

	// Signed out.
	anon := e.browser("192.0.2.190")
	anonTok := anon.csrf("/signin")
	for _, p := range routes {
		method, _, _ := strings.Cut(p, " ")
		var form url.Values
		if method == "POST" {
			form = buyForm(anonTok, "example.com", 1599, app)
		}
		before := dbSnapshot(t, e.store.db)
		rec := anon.do(method, fill[p], form)
		if rec.Code != http.StatusNotFound && (rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/signin")) {
			t.Errorf("signed out %s: %d location %q, want a redirect to /signin or 404", p, rec.Code, rec.Header().Get("Location"))
		}
		if dbSnapshot(t, e.store.db) != before {
			t.Errorf("signed out %s changed the database", p)
		}
		calls("signed out", p)
	}

	// Another team's admin, with this team's name, order and app.
	other, _ := e.otherAdmin()
	// teamRows is this team's orders and bought domains, every column.
	teamRows := func() string {
		snap := dbSnapshot(t, e.store.db)
		var keep []string
		in := false
		for _, line := range strings.Split(snap, "\n") {
			if strings.HasPrefix(line, "== ") {
				in = line == "== domain_orders" || line == "== bought_domains"
			}
			if in && (strings.HasPrefix(line, "== ") || strings.Contains(line, "team_id="+strconv.FormatInt(team, 10)+" ")) {
				keep = append(keep, line)
			}
		}
		return strings.Join(keep, "\n")
	}
	if rows := teamRows(); !strings.Contains(rows, "name="+bought) || !strings.Contains(rows, "id="+o.ID) {
		t.Fatalf("teamRows misses this team's domains: %s", rows)
	}
	for _, p := range routes {
		method, _, _ := strings.Cut(p, " ")
		var form url.Values
		if method == "POST" {
			form = buyForm(other.csrf("/account"), bought, 1599, app)
		}
		before, beforeTeam := dbSnapshot(t, e.store.db), teamRows()
		rec := other.do(method, fill[p], form)
		body := rec.Body.String()
		if strings.Contains(body, bought) && p != "POST /domains/checkout" || strings.Contains(body, pending) || strings.Contains(body, o.ID) || strings.Contains(body, "Shop box") {
			t.Errorf("another team's admin %s sees this team's domains: %s", p, plainText(body))
		}
		if teamRows() != beforeTeam {
			t.Errorf("another team's admin %s changed this team's domains", p)
		}
		if ids[p] {
			if rec.Code != http.StatusNotFound && rec.Code != http.StatusForbidden {
				t.Errorf("another team's admin %s with this team's ids: %d, want 404 or 403", p, rec.Code)
			}
			if dbSnapshot(t, e.store.db) != before {
				t.Errorf("another team's admin %s changed the database", p)
			}
		}
		if p != "GET /domains/search" && p != "GET /domains/buy" {
			calls("another team's admin", p)
		}
		stripeCalls, regCalls = len(e.stripe.Requests()), len(e.reg.Requests())
	}
	if n := e.count("domain_orders", "team_id != ?", team); n != 0 {
		t.Errorf("another team has %d domain orders", n)
	}
}
