package console

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/stripe"
	"github.com/hatch-work/hatchyard/internal/stripe/stripetest"
)

func TestChoosePlanPage(t *testing.T) {
	e := newBillingEnv(t)
	rec := e.admin().do("GET", "/billing/plans", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "form-action 'self' https://checkout.stripe.com https://billing.stripe.com") ||
		!strings.Contains(csp, "script-src 'self';") {
		t.Errorf("CSP %q", csp)
	}
	body := plainText(rec.Body.String())
	for _, want := range []string{plansTitle, plansIntro, "Standard", "$19 a month", "$190 a year", "Plus", "$49 a month",
		"$490 a year", "Room for a handful of apps", "Builds from your repositories", "Monthly", "Yearly",
		"Continue to payment", plansStripeNote} {
		if !strings.Contains(body, want) {
			t.Errorf("Choose a plan lacks %q", want)
		}
	}
	for _, bad := range []string{"Nothing was charged", "GB", "CPU", "memory", "droplet", "trial", "free"} {
		if strings.Contains(body, bad) {
			t.Errorf("Choose a plan shows %q", bad)
		}
	}
	if strings.Contains(withoutConsoleJS(rec.Body.String()), "<script") {
		t.Error("Choose a plan loads a script")
	}
	if body := plainText(e.admin().do("GET", "/billing/plans?cancelled=1", nil).Body.String()); !strings.Contains(body, plansCancelled) {
		t.Error("a cancelled checkout does not say nothing was charged")
	}
}

func TestCheckoutParams(t *testing.T) {
	e := newBillingEnv(t)
	_, team := e.adminTeam()
	b := e.admin()
	// Forwarded headers never change the addresses Stripe gets.
	b.header.Set("X-Forwarded-Host", "evil.example.test")
	b.header.Set("X-Forwarded-Proto", "http")
	b.header.Set("Forwarded", "host=evil.example.test")
	row, sess := e.checkout(b, "standard", intervalMonth)
	calls := e.stripeCalls("POST", "/v1/checkout/sessions")
	if len(calls) != 1 {
		t.Fatalf("%d sessions made", len(calls))
	}
	f := calls[0].Form
	want := map[string]string{
		"mode":                                 "subscription",
		"expires_at":                           strconv.FormatInt(e.clock.Now().Add(31*time.Minute).Unix(), 10), // Stripe refuses under 30 minutes
		"success_url":                          testPublicURL + "/billing/return?c=" + row,
		"cancel_url":                           testPublicURL + "/billing/plans?cancelled=1",
		"client_reference_id":                  row,
		"line_items[0][price]":                 e.prices["hatchyard_standard_month"],
		"line_items[0][quantity]":              "1",
		"metadata[team_id]":                    strconv.FormatInt(team, 10),
		"metadata[checkout_id]":                row,
		"subscription_data[metadata][team_id]": strconv.FormatInt(team, 10),
	}
	for k, v := range want {
		if got := f.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	for k := range f {
		if strings.Contains(k, "trial") || strings.HasPrefix(k, "line_items[1]") {
			t.Errorf("the session has %s", k)
		}
	}
	if calls[0].IdempotencyKey != row {
		t.Errorf("Idempotency-Key %q, want the row id %q", calls[0].IdempotencyKey, row)
	}
	if f.Get("customer") == "" {
		t.Error("no customer on the session")
	}
	cus, err := e.store.BillingCustomer(team)
	if err != nil || cus != f.Get("customer") {
		t.Errorf("stored customer %q (%v), session's %q", cus, err, f.Get("customer"))
	}
	if made := e.stripeCalls("POST", "/v1/customers"); len(made) != 1 || made[0].IdempotencyKey != "customer:"+row ||
		made[0].Form.Get("metadata[team_id]") != strconv.FormatInt(team, 10) {
		t.Errorf("customer calls %+v", made)
	}
	c, err := e.store.Checkout(team, row)
	if err != nil || c.State != checkoutOpen || c.SessionID != sess || c.Plan != "standard" || c.Interval != intervalMonth {
		t.Errorf("checkout row %+v, %v", c, err)
	}

	// A request under another host name never reaches checkout: it is sent
	// to the public address first.
	req := httptest.NewRequest("POST", "https://evil.example.test/billing/checkout", strings.NewReader("plan=standard&interval=month"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, ck := range b.cookies {
		req.AddCookie(&http.Cookie{Name: ck.Name, Value: ck.Value})
	}
	rr := httptest.NewRecorder()
	e.h.ServeHTTP(rr, req)
	if rr.Code != http.StatusPermanentRedirect || rr.Header().Get("Location") != testPublicURL+"/billing/checkout" {
		t.Errorf("other host: %d %q", rr.Code, rr.Header().Get("Location"))
	}
	// A second checkout reuses the customer.
	e.checkout(b, "plus", intervalYear)
	if made := e.stripeCalls("POST", "/v1/customers"); len(made) != 1 {
		t.Errorf("%d customers made for one team", len(made))
	}
	if calls := e.stripeCalls("POST", "/v1/checkout/sessions"); len(calls) != 2 || calls[1].Form.Get("line_items[0][price]") != e.prices["hatchyard_plus_year"] {
		t.Errorf("second session %+v", calls)
	}
}

func TestMissingCustomerRecovered(t *testing.T) {
	e := newBillingEnv(t)
	_, team := e.adminTeam()
	if err := e.store.PutBillingCustomer(team, "cus_gone", e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	row, sess := e.checkout(e.admin(), "standard", intervalMonth)
	calls := e.stripeCalls("POST", "/v1/checkout/sessions")
	if len(calls) != 2 || calls[0].Form.Get("customer") != "cus_gone" || calls[0].IdempotencyKey != row ||
		calls[1].IdempotencyKey != row+":2" {
		t.Fatalf("session calls %+v", calls)
	}
	cus, err := e.store.BillingCustomer(team)
	if err != nil || cus == "cus_gone" || calls[1].Form.Get("customer") != cus {
		t.Errorf("customer %q (%v), second session's %q", cus, err, calls[1].Form.Get("customer"))
	}
	if made := e.stripeCalls("POST", "/v1/customers"); len(made) != 1 || made[0].IdempotencyKey != "customer:"+row+":2" {
		t.Errorf("customer calls %+v", made)
	}
	if c, err := e.store.Checkout(team, row); err != nil || c.SessionID != sess {
		t.Errorf("row %+v, %v", c, err)
	}
}

func TestCheckoutRefusedWhenNoRoom(t *testing.T) {
	e := newBillingEnv(t)
	b := e.admin()
	e.srv.provision.MaxServers = 0
	tok := b.csrf("/billing/plans")
	rec := b.do("POST", "/billing/checkout", url.Values{"csrf": {tok}, "plan": {"standard"}, "interval": {intervalMonth}})
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(plainText(rec.Body.String()), "We can't take new workspaces right now, so nothing was charged.") {
		t.Fatalf("%d %s", rec.Code, plainText(rec.Body.String()))
	}
	if n := len(e.stripeCalls("POST", "/v1/checkout/sessions")); n != 0 {
		t.Errorf("%d sessions made", n)
	}
	if n := e.count("billing_checkouts", "1"); n != 0 {
		t.Errorf("%d checkout rows", n)
	}
	if !strings.Contains(e.log.String(), "level=WARN") || !strings.Contains(e.log.String(), "nothing was charged") {
		t.Errorf("no Warn line: %s", e.log.String())
	}
}

// The other refusals: a plan or interval not in the catalogue, an
// Enterprise team, a team that already pays, and a Stripe price that does
// not match the catalogue.
func TestCheckoutRefusals(t *testing.T) {
	e := newBillingEnv(t)
	acct, team := e.adminTeam()
	b := e.admin()
	post := func(plan, interval string) *httptest.ResponseRecorder {
		t.Helper()
		// Not from /billing/plans: an Enterprise team is sent on to Billing.
		tok := b.csrf("/account")
		return b.do("POST", "/billing/checkout", url.Values{"csrf": {tok}, "plan": {plan}, "interval": {interval}})
	}
	for _, c := range [][2]string{{"gold", intervalMonth}, {"standard", "week"}, {"", ""}} {
		if rec := post(c[0], c[1]); rec.Code != http.StatusBadRequest || !strings.Contains(plainText(rec.Body.String()), plansPickOne) {
			t.Errorf("%v: %d", c, rec.Code)
		}
	}
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = 'enterprise' WHERE id = ?`, team); err != nil {
		t.Fatal(err)
	}
	if rec := post("standard", intervalMonth); rec.Code != http.StatusConflict || !strings.Contains(plainText(rec.Body.String()), enterpriseLine) {
		t.Errorf("enterprise: %d", rec.Code)
	}
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = 'standard' WHERE id = ?`, team); err != nil {
		t.Fatal(err)
	}
	// A price whose amount moved in Stripe: refused, and a problem opens.
	ctx := context.Background()
	prod, err := e.srv.billing.Stripe.CreateProduct(ctx, stripe.ProductParams{Name: "Plus"}, "test-prod")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.billing.Stripe.CreatePrice(ctx, stripe.PriceParams{Product: prod.ID, Currency: "usd", UnitAmount: 3900,
		Interval: intervalMonth, LookupKey: "hatchyard_plus_month", TransferLookupKey: true}, "test-price"); err != nil {
		t.Fatal(err)
	}
	if rec := post("plus", intervalMonth); rec.Code != http.StatusServiceUnavailable || !strings.Contains(plainText(rec.Body.String()), paymentsOffLine) {
		t.Errorf("price mismatch: %d", rec.Code)
	}
	if !e.problemOpen(priceMismatchKey("hatchyard_plus_month")) {
		t.Error("problemPriceMismatch is not open")
	}
	if n := len(e.stripeCalls("POST", "/v1/checkout/sessions")); n != 0 {
		t.Errorf("%d sessions made while refusing", n)
	}
	// A team that pays already goes to Billing; a canceled one may pay again.
	c := billingCheckout{ID: "chk-live", TeamID: team, AccountID: acct, Plan: "standard", Interval: intervalMonth, CreatedAt: e.clock.Now()}
	if err := e.store.CreateCheckout(c); err != nil {
		t.Fatal(err)
	}
	sub := billingSub{TeamID: team, SubscriptionID: "sub_live", Plan: "standard", Interval: intervalMonth, Status: subActive,
		PeriodEnd: e.clock.Now().Add(720 * time.Hour), StripeUpdated: 1}
	if _, err := e.store.ApplyPaidCheckout(c, "cus_live", sub, planStandard, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if rec := post("standard", intervalMonth); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing" {
		t.Errorf("live subscription: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	sub.Status, sub.StripeUpdated = subCanceled, 2
	if _, err := e.store.UpdateSubscription(sub, planStandard, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.store.PutBillingCustomer(team, "cus_gone", e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	e.checkout(b, "standard", intervalMonth)
}

func TestPaidByWebhookAloneMakesOneServer(t *testing.T) {
	e := newBillingEnv(t)
	_, team := e.adminTeam()
	row, sess := e.checkout(e.admin(), "plus", intervalYear)
	if rec := e.pay(sess); rec.Code != http.StatusOK {
		t.Fatalf("webhook: %d %s", rec.Code, rec.Body.String())
	}
	if n := e.do.createdCount(); n != 1 {
		t.Fatalf("%d servers created", n)
	}
	if tier, err := e.store.TeamPlan(team); err != nil || tier != planStandard {
		t.Errorf("teams.plan %q, %v", tier, err)
	}
	if c, err := e.store.Checkout(team, row); err != nil || c.State != checkoutPaid {
		t.Errorf("checkout %+v, %v", c, err)
	}
	sub, err := e.store.Subscription(team)
	if err != nil || sub.Plan != "plus" || sub.Interval != intervalYear || sub.Status != subActive || sub.StripeUpdated != e.clock.Now().Unix() {
		t.Errorf("subscription %+v, %v", sub, err)
	}
	o, err := e.store.OrderByPaidRef(sess)
	if err != nil || o.TeamID != team || o.State != orderBooting {
		t.Errorf("order %+v, %v", o, err)
	}
	if ws, err := e.srv.teamWorkspace(team, RoleAdmin); err != nil || ws.Status != shownLabel(shownSettingUp) {
		t.Errorf("workspace %+v, %v", ws, err)
	}
	// The overview no longer sends the admin to Choose a plan.
	if rec := e.admin().do("GET", "/workspaces", nil); rec.Code != http.StatusOK {
		t.Errorf("/workspaces: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

// Review focus 2: the webhook and the return page at once make one server.
func TestWebhookAndReturnRaceMakeOneServer(t *testing.T) {
	e := newBillingEnv(t)
	_, team := e.adminTeam()
	b := e.admin()
	row, sess := e.checkout(b, "standard", intervalMonth)
	obj := e.completed(sess)
	payload, header := stripetest.SignedEvent(testWebhookSecret, e.clock.Now(),
		stripetest.Event{ID: "evt_race", Type: "checkout.session.completed", Created: e.clock.Now(), Object: obj})
	var cookies []*http.Cookie
	for _, c := range b.cookies {
		cookies = append(cookies, &http.Cookie{Name: c.Name, Value: c.Value})
	}
	var wg sync.WaitGroup
	codes := make(chan string, 10)
	for range 5 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			codes <- "webhook " + strconv.Itoa(e.postRaw(payload, header).Code)
		}()
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("GET", testPublicURL+"/billing/return?c="+row, nil)
			for _, c := range cookies {
				req.AddCookie(c)
			}
			rec := httptest.NewRecorder()
			e.h.ServeHTTP(rec, req)
			codes <- "return " + strconv.Itoa(rec.Code) + " " + rec.Header().Get("Location")
		}()
	}
	wg.Wait()
	close(codes)
	for c := range codes {
		if c != "webhook 200" && c != "return 303 /workspaces" {
			t.Errorf("answer %q", c)
		}
	}
	if n := e.do.createdCount(); n != 1 {
		t.Fatalf("%d servers created", n)
	}
	if n := e.count("billing_subscriptions", "team_id = ?", team); n != 1 {
		t.Errorf("%d subscription rows", n)
	}
	if n := e.count("orders", "paid_ref = ?", sess); n != 1 {
		t.Errorf("%d orders", n)
	}
}

// §5.5.6: the subscription and the paid checkout are written before the
// server is asked for.
func TestTeamsPlanSetBeforePlaceOrder(t *testing.T) {
	e := newBillingEnv(t)
	_, team := e.adminTeam()
	row, sess := e.checkout(e.admin(), "standard", intervalMonth)
	e.do.started = make(chan struct{})
	e.do.release = make(chan struct{})
	done := make(chan int)
	go func() { done <- e.pay(sess).Code }()
	<-e.do.started
	if n := e.count("billing_subscriptions", "team_id = ? AND status = 'active'", team); n != 1 {
		t.Errorf("CreateDroplet ran with %d subscription rows", n)
	}
	if n := e.count("billing_checkouts", "id = ? AND state = 'paid'", row); n != 1 {
		t.Error("CreateDroplet ran before the checkout was paid")
	}
	close(e.do.release)
	if code := <-done; code != http.StatusOK {
		t.Errorf("webhook %d", code)
	}
}

func TestBillingRoutesOnlyForTeamAdmins(t *testing.T) {
	e := newBillingEnv(t)
	row, _ := e.checkout(e.admin(), "standard", intervalMonth)
	dev, con := e.memberAs(RoleDeveloper), e.memberAs(RoleContributor)
	site, siteID := e.signedInSiteAdmin("site@example.test", "192.0.2.180")
	if _, err := e.store.db.Exec(`DELETE FROM memberships WHERE account_id = ?`, siteID); err != nil {
		t.Fatal(err)
	}
	other, _ := e.signedInBrowser("other@example.test", "192.0.2.181")
	calls := len(e.stripe.Requests())
	is404 := func(who string, rec *httptest.ResponseRecorder, what string) {
		t.Helper()
		body := plainText(rec.Body.String())
		if rec.Code != http.StatusNotFound || !strings.Contains(body, "Page not found") ||
			!strings.Contains(body, "There is no page at this address. Go to the start page.") {
			t.Errorf("%s %s: %d, want the console's 404", who, what, rec.Code)
		}
	}
	for who, b := range map[string]*browser{"developer": dev, "contributor": con, "site admin in no team": site} {
		is404(who, b.do("GET", "/billing/plans", nil), "GET /billing/plans")
		is404(who, b.do("GET", "/billing/plans?cancelled=1", nil), "GET /billing/plans?cancelled=1")
		is404(who, b.do("GET", "/billing/return?c="+row, nil), "GET /billing/return")
		tok := b.csrf("/account")
		is404(who, b.do("POST", "/billing/checkout", url.Values{"csrf": {tok}, "plan": {"standard"}, "interval": {intervalMonth}}), "POST /billing/checkout")
	}
	// An admin of another team does not find this team's checkout.
	is404("other team's admin", other.do("GET", "/billing/return?c="+row, nil), "GET /billing/return")
	if n := len(e.stripe.Requests()); n != calls {
		t.Errorf("%d calls to Stripe from people who are not this team's admins", n-calls)
	}
	if n := e.count("billing_checkouts", "1"); n != 1 {
		t.Errorf("%d checkout rows", n)
	}
	if n := e.count("billing_checkouts", "state = 'open'"); n != 1 {
		t.Error("the checkout changed")
	}
}

func TestReturnSendsBackToClient(t *testing.T) {
	be := newBillingEnv(t)
	e := be.oidc()
	signUp := func(email, ip string) *browser {
		t.Helper()
		b := e.browser(ip)
		tok := b.csrf("/signup?client_id=hatch")
		rec := b.do("POST", "/signup", signUpForm(tok, e.siteInvite(""), func(f url.Values) { f.Set("email", email) }))
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing/plans" {
			t.Fatalf("sign up %s: %d %q", email, rec.Code, rec.Header().Get("Location"))
		}
		if got := e.returnClientOf(b); got != "hatch" {
			t.Fatalf("return_client %q", got)
		}
		return b
	}
	// ssoOnly is b as it comes back from Stripe: the Strict cookies are not
	// sent from another site.
	ssoOnly := func(b *browser) *browser {
		c := e.browser(b.ip)
		c.cookies[ssoCookie] = b.cookies[ssoCookie]
		return c
	}

	b := signUp("baker@example.test", "192.0.2.190")
	row, sess := be.checkout(b, "standard", intervalMonth)
	obj := be.completed(sess) // paid, and the webhook has not come yet
	rec := ssoOnly(b).do("GET", "/billing/return?c="+row, nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != oidcHatch.AfterSignupURI {
		t.Fatalf("return: %d %q %s", rec.Code, rec.Header().Get("Location"), plainText(rec.Body.String()))
	}
	if got := e.returnClientOf(b); got != "" {
		t.Errorf("return_client %q after the return, want cleared", got)
	}
	if n := be.do.createdCount(); n != 1 {
		t.Errorf("the return applied the payment with %d servers", n)
	}
	// The webhook that follows changes nothing.
	if rec := be.post(stripetest.Event{ID: "evt_after", Type: "checkout.session.completed", Object: obj}); rec.Code != http.StatusOK || be.do.createdCount() != 1 {
		t.Errorf("webhook after return: %d, %d servers", rec.Code, be.do.createdCount())
	}

	// Cancelled instead: Choose a plan says nothing was charged, and Hatch
	// is still remembered.
	c := signUp("cook@example.test", "192.0.2.191")
	be.checkout(c, "plus", intervalMonth)
	rec = ssoOnly(c).do("GET", "/billing/plans?cancelled=1", nil)
	if rec.Code != http.StatusOK || !strings.Contains(plainText(rec.Body.String()), plansCancelled) {
		t.Fatalf("cancelled: %d %s", rec.Code, plainText(rec.Body.String()))
	}
	if got := e.returnClientOf(c); got != "hatch" {
		t.Errorf("return_client %q after a cancel, want hatch", got)
	}
}

func TestPlanGateStoresClientOnContinue(t *testing.T) {
	e := newBillingEnv(t).oidc()
	b := e.browser("192.0.2.192")
	b.mustSignIn(memberEmail, memberPassword)
	rec := b.do("GET", authorizeQuery(nil), nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/oauth/continue" {
		t.Fatalf("authorize: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = b.do("GET", "/oauth/continue", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing/plans" {
		t.Fatalf("continue: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if got := e.returnClientOf(b); got != "hatch" {
		t.Errorf("return_client %q", got)
	}
	if n := e.count("oauth_codes"); n != 0 {
		t.Errorf("%d codes issued before a plan", n)
	}
}

func TestPlanGateLeavesExistingTeamsAlone(t *testing.T) {
	e := newBillingEnv(t)
	gate := func(who string, b *browser) {
		t.Helper()
		a := e.accountOf(b)
		m, err := e.store.MembershipOf(a)
		if err != nil {
			t.Fatal(err)
		}
		if got := e.srv.planGate(nil, &reqState{member: &m}, "hatch"); got != "" {
			t.Errorf("%s: planGate = %q", who, got)
		}
		if rec := b.do("GET", "/workspaces", nil); rec.Code != http.StatusOK {
			t.Errorf("%s: /workspaces %d %q", who, rec.Code, rec.Header().Get("Location"))
		}
	}
	// A team from before billing, with a server it connected itself.
	legacy, _ := e.signedInBrowser("legacy@example.test", "192.0.2.193")
	if rec := legacy.addInstall("Production", e.gw.URL(), gwKeyA); rec.Code != http.StatusSeeOther {
		t.Fatalf("add install: %d %s", rec.Code, rec.Body.String())
	}
	gate("team with a server", legacy)
	if body := plainText(legacy.do("GET", "/workspaces", nil).Body.String()); strings.Contains(body, "no hosting plan") {
		t.Error("a team with a server is told it has no plan")
	}
	// An Enterprise team, set by the owner.
	ent, entID := e.signedInBrowser("enterprise@example.test", "192.0.2.194")
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = 'enterprise' WHERE id = ?`, teamOf(t, e.testEnv, entID)); err != nil {
		t.Fatal(err)
	}
	gate("enterprise team", ent)
	// A developer of a team with no plan.
	gate("developer", e.memberAs(RoleDeveloper))
	// A team with a server on its way.
	ordered, orderedID := e.signedInBrowser("ordered@example.test", "192.0.2.195")
	if _, err := e.srv.placeOrder(context.Background(), orderRequest{TeamID: teamOf(t, e.testEnv, orderedID), AccountID: orderedID,
		Email: "ordered@example.test", Name: "Ordered"}); err != nil {
		t.Fatal(err)
	}
	gate("team with an order", ordered)
}

func TestWorkspacesSendsUnplacedAdminToPlans(t *testing.T) {
	e := newBillingEnv(t)
	if rec := e.admin().do("GET", "/workspaces", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing/plans" {
		t.Fatalf("admin: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec := e.memberAs(RoleDeveloper).do("GET", "/workspaces", nil)
	if rec.Code != http.StatusOK || !strings.Contains(plainText(rec.Body.String()), lineNoPlanMember) {
		t.Fatalf("member: %d %s", rec.Code, plainText(rec.Body.String()))
	}
	if body := plainText(e.admin().do("GET", "/", nil).Body.String()); !strings.Contains(body, lineNoPlanAdmin) {
		t.Errorf("the admin's start page lacks the no-plan line: %s", body)
	}
}

// I3: a completed checkout whose payment is still being confirmed shows
// Setting up, and offers no new checkout until the payment is decided.
func TestPaymentBeingConfirmed(t *testing.T) {
	e := newBillingEnv(t)
	_, team := e.adminTeam()
	b := e.admin()
	row, sess := e.checkout(b, "standard", intervalMonth)
	obj := e.completed(sess)
	if err := e.stripe.SetPaymentStatus(sess, "unpaid"); err != nil {
		t.Fatal(err)
	}
	rec := b.do("GET", "/billing/return?c="+row, nil)
	if rec.Code != http.StatusOK || !strings.Contains(plainText(rec.Body.String()), linePaymentPending) {
		t.Fatalf("return: %d %q %s", rec.Code, rec.Header().Get("Location"), plainText(rec.Body.String()))
	}
	if e.do.createdCount() != 0 {
		t.Fatal("a server was made before the payment went through")
	}
	if rec := b.do("GET", "/billing/plans", nil); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "Continue to payment") ||
		!strings.Contains(plainText(rec.Body.String()), linePaymentPending) {
		t.Errorf("Choose a plan while confirming: %d", rec.Code)
	}
	tok := b.csrf("/account")
	if rec := b.do("POST", "/billing/checkout", url.Values{"csrf": {tok}, "plan": {"plus"}, "interval": {intervalMonth}}); rec.Code != http.StatusConflict {
		t.Errorf("a second checkout while confirming: %d", rec.Code)
	}
	if n := len(e.stripeCalls("POST", "/v1/checkout/sessions")); n != 1 {
		t.Errorf("%d sessions made", n)
	}
	if rec := b.do("GET", "/workspaces", nil); rec.Code != http.StatusOK || !strings.Contains(plainText(rec.Body.String()), linePaymentPending) {
		t.Errorf("/workspaces while confirming: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if ws, err := e.srv.teamWorkspace(team, RoleDeveloper); err != nil || ws.Status != shownLabel(shownSettingUp) || ws.Line != linePaymentPending {
		t.Errorf("workspace %+v, %v", ws, err)
	}
	// The payment goes through: applied, and the server is made.
	if rec := e.post(stripetest.Event{ID: "evt_async_ok", Type: evCheckoutAsyncPaid, Object: obj}); rec.Code != http.StatusOK {
		t.Fatalf("async succeeded: %d", rec.Code)
	}
	if c, _ := e.store.Checkout(team, row); c.State != checkoutPaid || e.do.createdCount() != 1 {
		t.Errorf("after the payment went through: %+v, %d servers", c, e.do.createdCount())
	}

	// A delayed payment that fails ends the checkout: Choose a plan again.
	e2 := newBillingEnv(t)
	b2 := e2.admin()
	row2, sess2 := e2.checkout(b2, "standard", intervalMonth)
	obj2 := e2.completed(sess2)
	unpaid := editObject(t, obj2, func(m map[string]any) { m["payment_status"] = "unpaid" })
	e2.post(completedEvent("evt_pending", unpaid))
	if rec := b2.do("GET", "/billing/plans", nil); strings.Contains(rec.Body.String(), "Continue to payment") {
		t.Error("the webhook's unpaid completion did not hold new checkouts")
	}
	if rec := e2.post(stripetest.Event{ID: "evt_async_fail", Type: evCheckoutAsyncFail, Object: unpaid}); rec.Code != http.StatusOK {
		t.Fatalf("async failed: %d", rec.Code)
	}
	_, team2 := e2.adminTeam()
	if c, _ := e2.store.Checkout(team2, row2); c.State != checkoutExpired {
		t.Errorf("after a failed payment: %+v", c)
	}
	if rec := b2.do("GET", "/billing/plans", nil); !strings.Contains(rec.Body.String(), "Continue to payment") {
		t.Error("Choose a plan does not come back after a failed payment")
	}
}
