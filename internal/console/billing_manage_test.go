package console

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/stripe"
	"github.com/hatch-work/hatchyard/internal/stripe/stripetest"
)

// customerOf is the team's stored Stripe customer.
func (e *billingEnv) customerOf(team int64) string {
	e.t.Helper()
	c, err := e.store.BillingCustomer(team)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

// startCard posts Update card from Billing as b, wanting a 303 to the
// fake's page, and returns the setup session's id.
func (e *billingEnv) startCard(b *browser) string {
	e.t.Helper()
	key := e.keyOn(b, "/billing")
	rec := b.do("POST", "/billing/card", url.Values{"csrf": {b.csrf("/billing")}, "key": {key}})
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, e.stripe.URL+"/pay/") {
		e.t.Fatalf("update card: %d %q %s", rec.Code, loc, plainText(rec.Body.String()))
	}
	return strings.TrimPrefix(loc, e.stripe.URL+"/pay/")
}

// savedCard completes the setup session at the fake, as if the admin
// entered a card, and returns the session as an event carries it and its
// setup intent and payment method.
func (e *billingEnv) savedCard(sessionID string) (raw json.RawMessage, setupIntent, paymentMethod string) {
	e.t.Helper()
	raw = e.completed(sessionID)
	var cs stripe.CheckoutSession
	if err := json.Unmarshal(raw, &cs); err != nil {
		e.t.Fatal(err)
	}
	var si stripe.SetupIntent
	if err := json.Unmarshal(e.stripe.SetupIntentJSON(string(cs.SetupIntent)), &si); err != nil {
		e.t.Fatal(err)
	}
	return raw, si.ID, si.PaymentMethod.ID
}

// defaults are the fake customer's invoice default and the fake
// subscription's default payment method.
func (e *billingEnv) defaults(customer, subID string) (cust, sub string) {
	e.t.Helper()
	var c stripe.Customer
	if err := json.Unmarshal(e.stripe.CustomerJSON(customer), &c); err != nil {
		e.t.Fatal(err)
	}
	var s stripe.Subscription
	if err := json.Unmarshal(e.stripe.SubscriptionJSON(subID), &s); err != nil {
		e.t.Fatal(err)
	}
	return c.InvoiceSettings.DefaultPaymentMethod.ID, s.DefaultPaymentMethod.ID
}

// audits is the number of audit rows of action.
func (e *billingEnv) audits(action string) int {
	return e.count("audit", "action = ?", action)
}

// stripePosts are the fake's POSTs whose path starts with path.
func (e *billingEnv) stripePosts(path string) []stripetest.Request {
	return e.stripeCalls("POST", path)
}

func TestUpdateCardOpensSetupCheckout(t *testing.T) {
	e := newBillingEnv(t)
	team, _ := e.subscribed("standard", intervalMonth)
	b := e.admin()
	// Forwarded headers never move Stripe's addresses off the public one.
	b.header.Set("X-Forwarded-Host", "evil.example.test")
	b.header.Set("Forwarded", "host=evil.example.test")
	page := b.do("GET", "/billing", nil)
	if formsTo(page.Body.String(), "/billing/card") != 1 {
		t.Fatalf("no Update card form:\n%s", plainText(page.Body.String()))
	}
	key := formKeyField.FindStringSubmatch(page.Body.String())[1]
	tok := b.csrf("/billing")
	sessions := len(e.stripePosts("/v1/checkout/sessions"))
	var first string
	for i := 0; i < 2; i++ { // a double click
		rec := b.do("POST", "/billing/card", url.Values{"csrf": {tok}, "key": {key}})
		if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), e.stripe.URL+"/pay/") {
			t.Fatalf("post %d: %d %s", i, rec.Code, rec.Body.String())
		}
		if i == 0 {
			first = rec.Header().Get("Location")
		} else if rec.Header().Get("Location") != first {
			t.Error("a double click opened two card pages")
		}
	}
	calls := e.stripePosts("/v1/checkout/sessions")[sessions:]
	teamID := strconv.FormatInt(team, 10)
	for _, c := range calls {
		if c.IdempotencyKey != "card:"+teamID+":"+key {
			t.Errorf("Idempotency-Key %q", c.IdempotencyKey)
		}
		for k, want := range map[string]string{
			"mode": "setup", "customer": e.customerOf(team), "currency": "usd",
			"success_url":       testPublicURL + "/billing/card/return?s={CHECKOUT_SESSION_ID}",
			"cancel_url":        testPublicURL + "/billing?done=card-kept",
			"metadata[team_id]": teamID, "setup_intent_data[metadata][team_id]": teamID,
		} {
			if got := c.Form.Get(k); got != want {
				t.Errorf("%s = %q, want %q", k, got, want)
			}
		}
		if c.Form.Has("line_items[0][price]") || c.Form.Has("line_items[0][price_data][unit_amount]") {
			t.Errorf("a card page charges something: %v", c.Form)
		}
	}
	if e.audits("billing_card_checkout") != 2 {
		t.Errorf("%d card page audits", e.audits("billing_card_checkout"))
	}
	// Without a form key, or without the CSRF token, nothing reaches Stripe.
	n := len(e.stripe.Requests())
	if rec := b.do("POST", "/billing/card", url.Values{"csrf": {tok}, "key": {"x"}}); rec.Code != http.StatusBadRequest ||
		!strings.Contains(plainText(rec.Body.String()), lineFormExpired) {
		t.Errorf("no key: %d", rec.Code)
	}
	if rec := b.do("POST", "/billing/card", url.Values{"csrf": {tok + "x"}, "key": {key}}); rec.Code != http.StatusForbidden {
		t.Errorf("bad CSRF token: %d", rec.Code)
	}
	if got := len(e.stripe.Requests()); got != n {
		t.Errorf("%d calls to Stripe from refused posts", got-n)
	}
	// Back from Stripe without a card: nothing changed.
	if body := plainText(b.do("GET", "/billing?done=card-kept", nil).Body.String()); !strings.Contains(body, noticeCardKept) {
		t.Errorf("cancelled card page:\n%s", body)
	}
}

func TestCardReturnMakesItTheDefault(t *testing.T) {
	e := newBillingEnv(t)
	team, subID := e.subscribed("standard", intervalMonth)
	cus := e.customerOf(team)
	b := e.admin()
	sess := e.startCard(b)
	e.stripe.SetupCard("mastercard", "4444")
	raw, si, pm := e.savedCard(sess)

	rec := b.do("GET", "/billing/card/return?s="+sess, nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing?done=card" {
		t.Fatalf("return: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if c, s := e.defaults(cus, subID); c != pm || s != pm {
		t.Fatalf("defaults %q %q, want %q", c, s, pm)
	}
	custCalls := e.stripePosts("/v1/customers/" + cus)
	subCalls := e.stripePosts("/v1/subscriptions/" + subID)
	if len(custCalls) != 1 || custCalls[0].IdempotencyKey != "card:"+si+":customer" ||
		custCalls[0].Form.Get("invoice_settings[default_payment_method]") != pm {
		t.Errorf("customer updates %+v", custCalls)
	}
	if len(subCalls) != 1 || subCalls[0].IdempotencyKey != "card:"+si+":subscription" ||
		subCalls[0].Form.Get("default_payment_method") != pm || len(subCalls[0].Form) != 1 {
		t.Errorf("subscription updates %+v", subCalls)
	}
	body := plainText(b.do("GET", "/billing?done=card", nil).Body.String())
	for _, want := range []string{noticeCardUpdated, "Mastercard ending in 4444"} {
		if !strings.Contains(body, want) {
			t.Errorf("Billing lacks %q:\n%s", want, body)
		}
	}
	// The webhook for the same session afterwards changes nothing more.
	if rec := e.post(stripetest.Event{ID: "evt_card_" + sess, Type: "checkout.session.completed", Object: raw}); rec.Code != http.StatusOK {
		t.Fatalf("webhook: %d", rec.Code)
	}
	if len(e.stripePosts("/v1/customers/"+cus)) != 1 || len(e.stripePosts("/v1/subscriptions/"+subID)) != 1 {
		t.Error("the webhook set the card again")
	}
	if e.audits("billing_card_update") != 1 {
		t.Errorf("%d card audits", e.audits("billing_card_update"))
	}
	if n := e.count("audit", "detail LIKE '%4444%' OR detail LIKE '%mastercard%' OR detail LIKE '%"+pm+"%'"); n != 0 {
		t.Errorf("%d audit rows hold card data", n)
	}
	// Nothing about the card is kept in the console's database: Stripe has it.
	if strings.Contains(teamBillingRows(t, e.store.db, team), pm) {
		t.Error("the card is stored")
	}
}

func TestCardByWebhookAlone(t *testing.T) {
	e := newBillingEnv(t)
	team, subID := e.subscribed("plus", intervalYear)
	cus := e.customerOf(team)
	sess := e.startCard(e.admin())
	raw, si, pm := e.savedCard(sess)
	if rec := e.post(stripetest.Event{ID: "evt_card", Type: "checkout.session.completed", Object: raw}); rec.Code != http.StatusOK {
		t.Fatalf("webhook: %d %s", rec.Code, rec.Body.String())
	}
	if c, s := e.defaults(cus, subID); c != pm || s != pm {
		t.Fatalf("defaults %q %q, want %q", c, s, pm)
	}
	if calls := e.stripePosts("/v1/customers/" + cus); len(calls) != 1 || calls[0].IdempotencyKey != "card:"+si+":customer" {
		t.Errorf("customer updates %+v", calls)
	}
	if e.count("audit", "action = 'billing_card_update' AND account_id IS NULL") != 1 {
		t.Error("the webhook's card change is not audited as the console's")
	}
	// A setup session the console did not start (no team) is ignored.
	other := json.RawMessage(strings.Replace(string(raw), `"team_id":"`, `"team_idx":"`, 1))
	if rec := e.post(stripetest.Event{ID: "evt_card_other", Type: "checkout.session.completed", Object: other}); rec.Code != http.StatusOK {
		t.Errorf("foreign session: %d", rec.Code)
	}
}

// A card saved later wins: a late webhook for an earlier card does not put
// it back.
func TestOlderCardNotPutBack(t *testing.T) {
	e := newBillingEnv(t)
	team, subID := e.subscribed("standard", intervalMonth)
	cus := e.customerOf(team)
	b := e.admin()
	first := e.startCard(b)
	second := e.startCard(b)
	rawA, siA, _ := e.savedCard(first)
	e.clock.Advance(time.Minute)
	_, _, pmB := e.savedCard(second)
	if rec := b.do("GET", "/billing/card/return?s="+second, nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("return: %d", rec.Code)
	}
	if rec := e.post(stripetest.Event{ID: "evt_late", Type: "checkout.session.completed", Object: rawA}); rec.Code != http.StatusOK {
		t.Fatalf("late webhook: %d", rec.Code)
	}
	if c, s := e.defaults(cus, subID); c != pmB || s != pmB {
		t.Errorf("defaults %q %q, want the newer %q", c, s, pmB)
	}
	for _, r := range e.stripe.Requests() {
		if strings.HasPrefix(r.IdempotencyKey, "card:"+siA) {
			t.Errorf("the older card was sent: %s %s", r.Method, r.Path)
		}
	}
}

func TestCardRetriesTheUnpaidInvoice(t *testing.T) {
	e := newBillingEnv(t)
	team, subID := e.subscribed("standard", intervalMonth)
	cus := e.customerOf(team)
	inv := e.stripe.AddInvoice(stripetest.InvoiceSpec{Customer: cus, Subscription: subID, Status: "open", Total: 1900})
	e.stripe.SetSubscription(subID, func(s map[string]any) { s["status"] = "past_due"; s["latest_invoice"] = inv })
	e.setSub(team, func(s *billingSub) { s.Status = subPastDue })
	b := e.admin()
	if raw := b.do("GET", "/billing", nil).Body.String(); !strings.Contains(raw, `<button type="submit">Update card</button>`) {
		t.Fatalf("Update card is not the first button:\n%s", plainText(raw))
	}
	sess := e.startCard(b)
	_, si, _ := e.savedCard(sess)
	rec := b.do("GET", "/billing/card/return?s="+sess, nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing?done=card-retry" {
		t.Fatalf("return: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if got := e.stripe.InvoiceStatus(inv); got != "paid" {
		t.Errorf("invoice %s", got)
	}
	if calls := e.stripePosts("/v1/invoices/" + inv + "/pay"); len(calls) != 1 || calls[0].IdempotencyKey != "card:"+si+":pay:"+inv {
		t.Errorf("pay calls %+v", calls)
	}
	if body := plainText(b.do("GET", "/billing?done=card-retry", nil).Body.String()); !strings.Contains(body, noticeCardRetried) {
		t.Errorf("Billing:\n%s", body)
	}
}

func TestCardRefusals(t *testing.T) {
	e := newBillingEnv(t)
	_, _ = e.subscribed("standard", intervalMonth)
	b := e.admin()
	sess := e.startCard(b)
	e.savedCard(sess)
	n := len(e.stripePosts("/v1/"))

	// A team admin whose team has no plan yet chooses one first.
	other, _ := e.signedInBrowser("other@example.test", "192.0.2.199")
	rec := other.do("POST", "/billing/card", url.Values{"csrf": {other.csrf("/account")}, "key": {formKey()}})
	if rec.Code != http.StatusConflict || !strings.Contains(plainText(rec.Body.String()), lineChooseFirst) {
		t.Errorf("no plan: %d %s", rec.Code, plainText(rec.Body.String()))
	}
	// Someone else's card session is not found, by another admin or by
	// address games.
	for _, p := range []string{"/billing/card/return?s=" + sess, "/billing/card/return?s=x", "/billing/card/return"} {
		if rec := other.do("GET", p, nil); rec.Code != http.StatusNotFound {
			t.Errorf("other admin %s: %d", p, rec.Code)
		}
	}
	if rec := b.do("GET", "/billing/card/return?s=cs_test_none", nil); rec.Code != http.StatusNotFound {
		t.Errorf("unknown session: %d", rec.Code)
	}
	// Members who are not admins never see the routes.
	for _, role := range []Role{RoleDeveloper, RoleContributor} {
		m := e.memberAs(role)
		tok := m.csrf("/account")
		for _, p := range []struct{ method, path string }{
			{"POST", "/billing/card"}, {"GET", "/billing/card/return?s=" + sess}, {"GET", "/billing/cancel"},
			{"POST", "/billing/cancel"}, {"POST", "/billing/resume"}, {"GET", "/billing/plan?plan=plus&interval=year"}, {"POST", "/billing/plan"},
		} {
			var form url.Values
			if p.method == "POST" {
				form = url.Values{"csrf": {tok}, "key": {formKey()}, "plan": {"plus"}, "interval": {"year"}}
			}
			if rec := m.do(p.method, p.path, form); rec.Code != http.StatusNotFound {
				t.Errorf("%s %s %s: %d", role, p.method, p.path, rec.Code)
			}
		}
	}
	if got := len(e.stripePosts("/v1/")); got != n {
		t.Errorf("%d writes to Stripe from refused requests", got-n)
	}
	// Enterprise teams arrange billing directly.
	_, team := e.adminTeam()
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = 'enterprise' WHERE id = ?`, team); err != nil {
		t.Fatal(err)
	}
	if rec := b.do("POST", "/billing/card", url.Values{"csrf": {b.csrf("/account")}, "key": {formKey()}}); rec.Code != http.StatusConflict {
		t.Errorf("enterprise: %d", rec.Code)
	}
}

func TestCancelAtPeriodEndAndUndo(t *testing.T) {
	e := newBillingEnv(t)
	team, subID := e.subscribed("plus", intervalYear)
	ends := e.sub(team).PeriodEnd.Format(billingDate)
	b := e.admin()
	tok := b.csrf("/billing")

	page := b.do("GET", "/billing/cancel", nil)
	text := plainText(page.Body.String())
	for _, want := range []string{cancelTitle, "Plus, $490 a year", "Ends on", ends, cancelNothingMore, cancelKeptNote, cancelButton, "Back to Billing"} {
		if !strings.Contains(text, want) {
			t.Errorf("Cancel plan lacks %q:\n%s", want, text)
		}
	}
	if !strings.Contains(page.Body.String(), "card-danger") || len(e.stripePosts("/v1/subscriptions/")) != 0 {
		t.Error("Cancel plan is not a confirmation")
	}
	key := formKeyField.FindStringSubmatch(page.Body.String())[1]
	if rec := b.do("POST", "/billing/cancel", url.Values{"csrf": {tok}}); rec.Code != http.StatusBadRequest {
		t.Errorf("no key: %d", rec.Code)
	}
	for i := 0; i < 2; i++ { // a double click
		rec := b.do("POST", "/billing/cancel", url.Values{"csrf": {tok}, "key": {key}})
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing?done=cancel" {
			t.Fatalf("cancel %d: %d %q %s", i, rec.Code, rec.Header().Get("Location"), plainText(rec.Body.String()))
		}
	}
	calls := e.stripePosts("/v1/subscriptions/" + subID)
	if len(calls) != 1 || calls[0].Form.Get("cancel_at_period_end") != "true" || len(calls[0].Form) != 1 ||
		calls[0].IdempotencyKey != "billing_cancel:"+subID+":"+key {
		t.Fatalf("cancel calls %+v", calls)
	}
	// Stored copy not updated yet: Updating.
	if body := plainText(b.do("GET", "/billing?done=cancel", nil).Body.String()); !strings.Contains(body, noticeUpdating) {
		t.Errorf("before the event:\n%s", body)
	}
	e.subEvent("evt_cancel", "customer.subscription.updated", subID, e.clock.Now())
	raw := b.do("GET", "/billing?done=cancel", nil).Body.String()
	body := plainText(raw)
	if !strings.Contains(body, "Your plan ends on "+ends+".") || strings.Contains(body, noticeUpdating) ||
		formsTo(raw, "/billing/resume") != 1 || strings.Contains(raw, `href="/billing/cancel"`) || strings.Contains(body, "Renews on") {
		t.Errorf("after the event:\n%s", body)
	}
	if rec := b.do("GET", "/billing/cancel", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing" {
		t.Errorf("Cancel plan while set to end: %d", rec.Code)
	}

	// Undo, while the cancel is pending.
	key = e.keyOn(b, "/billing")
	rec := b.do("POST", "/billing/resume", url.Values{"csrf": {tok}, "key": {key}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing?done=resume" {
		t.Fatalf("resume: %d %s", rec.Code, plainText(rec.Body.String()))
	}
	calls = e.stripePosts("/v1/subscriptions/" + subID)
	if len(calls) != 2 || calls[1].Form.Get("cancel_at_period_end") != "false" || calls[1].IdempotencyKey != "billing_resume:"+subID+":"+key {
		t.Fatalf("resume calls %+v", calls)
	}
	if body := plainText(b.do("GET", "/billing?done=resume", nil).Body.String()); !strings.Contains(body, noticeUpdating) {
		t.Errorf("before the resume event:\n%s", body)
	}
	e.clock.Advance(time.Second)
	e.subEvent("evt_resume", "customer.subscription.updated", subID, e.clock.Now())
	raw = b.do("GET", "/billing?done=resume", nil).Body.String()
	if body := plainText(raw); !strings.Contains(body, "Renews on "+ends+".") || strings.Contains(body, noticeUpdating) ||
		formsTo(raw, "/billing/resume") != 0 || !strings.Contains(raw, `href="/billing/cancel"`) {
		t.Errorf("after the resume event:\n%s", body)
	}
	// Nothing to undo now: refused, and Stripe is not asked to change.
	rec = b.do("POST", "/billing/resume", url.Values{"csrf": {tok}, "key": {formKey()}})
	if rec.Code != http.StatusConflict || !strings.Contains(plainText(rec.Body.String()), lineNothingToUndo) {
		t.Errorf("resume with nothing to undo: %d", rec.Code)
	}
	if len(e.stripePosts("/v1/subscriptions/"+subID)) != 2 {
		t.Error("an undo with nothing to undo reached Stripe")
	}
	// Bad CSRF tokens change nothing.
	for _, p := range []string{"/billing/cancel", "/billing/resume"} {
		if rec := b.do("POST", p, url.Values{"csrf": {tok + "x"}, "key": {formKey()}}); rec.Code != http.StatusForbidden {
			t.Errorf("%s with a bad token: %d", p, rec.Code)
		}
	}
	if len(e.stripePosts("/v1/subscriptions/"+subID)) != 2 {
		t.Error("a post with a bad token reached Stripe")
	}
	if e.audits("billing_cancel") != 1 || e.audits("billing_resume") != 1 {
		t.Errorf("audits: cancel %d, resume %d", e.audits("billing_cancel"), e.audits("billing_resume"))
	}
}

func TestSwitchPlanNeedsCSRF(t *testing.T) {
	e := newBillingEnv(t)
	e.subscribed("standard", intervalMonth)
	b := e.admin()
	rec := b.do("POST", "/billing/plan", url.Values{"csrf": {"x"}, "plan": {"plus"}, "interval": {"year"}, "key": {formKey()}})
	if rec.Code != http.StatusForbidden || len(e.stripePosts("/v1/subscriptions/")) != 0 {
		t.Errorf("bad token: %d", rec.Code)
	}
}

// A dearer plan on the same interval is paid now, so it waits for the
// payment; a cheaper one is credited and only waits for Stripe's event.
func TestSwitchNoticeBeforeSync(t *testing.T) {
	cur := billingSub{Plan: "standard", Interval: intervalMonth, Status: subActive}
	q := url.Values{"plan": {"plus"}, "interval": {intervalMonth}}
	if got := doneNotice(donePlan, q, cur); got != lineChangePending+" "+noticeUpdating {
		t.Errorf("up: %q", got)
	}
	cur.Plan, q["plan"] = "plus", []string{"standard"}
	if got := doneNotice(donePlan, q, cur); got != noticeUpdating {
		t.Errorf("down: %q", got)
	}
}

// rowsOf counts the invoice rows on Billing.
func rowsOf(raw string) int {
	return strings.Count(raw, `<td class="inv-links">`)
}

func TestInvoicesListAndLoadMore(t *testing.T) {
	e := newBillingEnv(t)
	team, subID := e.subscribed("standard", intervalMonth)
	cus := e.customerOf(team)
	start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	var ids []string // oldest first
	for i := range 25 {
		at := start.AddDate(0, i, 0)
		spec := stripetest.InvoiceSpec{Customer: cus, Subscription: subID, Total: 1900, Created: at, PeriodStart: at, PeriodEnd: at.AddDate(0, 1, 0)}
		switch i {
		case 24:
			spec.Status = "open"
		case 23:
			spec.Status, spec.Total = "void", 4900
		}
		ids = append(ids, e.stripe.AddInvoice(spec))
	}
	e.stripe.AddInvoice(stripetest.InvoiceSpec{Customer: cus, Status: "draft", Total: 777, Created: start.AddDate(3, 0, 0)})
	e.stripe.AddInvoice(stripetest.InvoiceSpec{Customer: "cus_test_someone_else", Total: 9999, Created: start.AddDate(3, 0, 0)})
	b := e.admin()

	rec := b.do("GET", "/billing", nil)
	raw := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("%d", rec.Code)
	}
	if n := rowsOf(raw); n != invoicePageSize-1 {
		// The newest page of 20 holds the draft, which is never listed.
		t.Errorf("%d rows on the first page", n)
	}
	body := plainText(raw)
	for _, want := range []string{"Invoices", "Date", "Period", "Amount", "Status", "1 Jan 2027", "1 Jan 2027 to 1 Feb 2027", "Due", "Cancelled", "Paid", "$19", "$49", "Load more"} {
		if !strings.Contains(body, want) {
			t.Errorf("Billing lacks %q", want)
		}
	}
	for _, bad := range []string{"$7.77", "$99.99", "Draft"} {
		if strings.Contains(body, bad) {
			t.Errorf("Billing shows %q", bad)
		}
	}
	newest := ids[24]
	for _, want := range []string{
		`<a href="https://invoice.stripe.com/i/` + newest + `" target="_blank" rel="noopener noreferrer">View`,
		`<a href="https://pay.stripe.com/invoice/` + newest + `/pdf" target="_blank" rel="noopener noreferrer">PDF`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("Billing lacks %s", want)
		}
	}
	list := e.stripeCalls("GET", "/v1/invoices")
	if last := list[len(list)-1]; last.Form.Get("customer") != cus || last.Form.Get("limit") != strconv.Itoa(invoicePageSize) || last.Form.Has("starting_after") {
		t.Errorf("list sent %v", last.Form)
	}
	// The 20th listed is the 19th non-draft: ids[6]. Load more starts after it.
	more := "/billing?after=" + ids[6] + "#h-invoices"
	if !strings.Contains(raw, `<a class="btn btn-secondary" href="`+more+`">Load more</a>`) {
		t.Fatalf("no Load more to %s:\n%s", more, raw)
	}
	// Browsers never send the #fragment.
	raw = b.do("GET", strings.TrimSuffix(more, "#h-invoices"), nil).Body.String()
	if n := rowsOf(raw); n != 6 {
		t.Errorf("%d rows on the second page", n)
	}
	if strings.Contains(raw, "Load more") || !strings.Contains(raw, `href="/billing#h-invoices">Newest invoices</a>`) {
		t.Errorf("second page links:\n%s", plainText(raw))
	}
	if !strings.Contains(plainText(raw), "1 Jan 2025 to 1 Feb 2025") {
		t.Error("the oldest invoice is not on the last page")
	}
	if last := e.stripeCalls("GET", "/v1/invoices"); last[len(last)-1].Form.Get("starting_after") != ids[6] {
		t.Error("Load more did not ask for the invoices after the last one shown")
	}
	// An address that is not an invoice id is the first page.
	if raw := b.do("GET", "/billing?after="+url.QueryEscape("in_x'--"), nil).Body.String(); rowsOf(raw) != invoicePageSize-1 {
		t.Error("a bad after is not the first page")
	}
	if last := e.stripeCalls("GET", "/v1/invoices"); last[len(last)-1].Form.Has("starting_after") {
		t.Error("a bad after reached Stripe")
	}
	// Stripe cannot be read: the page still opens, and says so.
	e.stripe.FailNext(http.StatusInternalServerError, "api_error", "", "Something went wrong.")
	e.stripe.FailNext(http.StatusInternalServerError, "api_error", "", "Something went wrong.")
	rec = b.do("GET", "/billing", nil)
	if body := plainText(rec.Body.String()); rec.Code != http.StatusOK || !strings.Contains(body, lineInvoicesOff) || !strings.Contains(body, "Renews on") {
		t.Errorf("Stripe down: %d\n%s", rec.Code, body)
	}
}

func TestInvoiceRows(t *testing.T) {
	in := stripe.Invoice{ID: "in_test1", Number: "TEST-1", Status: "paid", Total: -950, Currency: "usd", Created: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Unix(),
		HostedInvoiceURL: "https://invoice.stripe.com/i/acct_1/test", InvoicePDF: "https://pay.stripe.com/invoice/acct_1/test/pdf"}
	row, ok := invoiceRowOf(in)
	if !ok || row.Amount != "-$9.50" || row.Date != (localDate{ISO: "2026-12-01T00:00:00Z", Text: "1 Dec 2026"}) || row.Status != "Paid" || row.Tone != "" || row.View == "" || row.PDF == "" || row.From != nil {
		t.Errorf("row %+v", row)
	}
	for _, bad := range []string{"http://invoice.stripe.com/i/x", "https://stripe.com.example.com/i/x", "https://evil.example.com/stripe.com",
		"javascript:alert(1)", "https://user@invoice.stripe.com/x", ""} {
		in.HostedInvoiceURL, in.InvoicePDF = bad, bad
		if row, _ := invoiceRowOf(in); row.View != "" || row.PDF != "" {
			t.Errorf("%q is linked", bad)
		}
	}
	// Stripe tried an open invoice and the payment did not go through.
	in.Status = "open"
	if row, _ := invoiceRowOf(in); row.Status != "Due" || row.Tone != "" {
		t.Errorf("an open invoice not tried yet: %+v", row)
	}
	in.AttemptCount = 1
	if row, _ := invoiceRowOf(in); row.Status != "Not paid" || row.Tone != "bad" {
		t.Errorf("an open invoice whose payment did not go through: %+v", row)
	}
	in.Status = "draft"
	if _, ok := invoiceRowOf(in); ok {
		t.Error("a draft is listed")
	}
	if got := money(123456, "eur"); got != "1234.56 EUR" {
		t.Errorf("euros: %s", got)
	}
	if got := money(1900, "usd"); got != "$19" {
		t.Errorf("dollars: %s", got)
	}
}
