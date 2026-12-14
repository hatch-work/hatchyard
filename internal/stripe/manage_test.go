package stripe_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/stripe"
	"github.com/hatch-work/hatchyard/internal/stripe/stripetest"
)

// subscribed is a customer with a paid monthly subscription at the fake.
func subscribed(t *testing.T, c *stripe.Client, fake *stripetest.Server) (*stripe.Customer, *stripe.Subscription) {
	t.Helper()
	ctx := context.Background()
	price := fake.AddPrice("hatchyard_basic_month", "usd", 1900, "month")
	cus, err := c.CreateCustomer(ctx, stripe.CustomerParams{Email: "owner@example.com"}, "cus-1")
	if err != nil {
		t.Fatal(err)
	}
	cs, err := c.CreateCheckoutSession(ctx, stripe.CheckoutSessionParams{
		Mode: "subscription", Customer: cus.ID, SuccessURL: "https://console.example.com/ok", CancelURL: "https://console.example.com/no",
		LineItems: []stripe.LineItem{{Price: price, Quantity: 1}},
	}, "chk-1")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := fake.CompleteCheckout(cs.ID)
	if err != nil {
		t.Fatal(err)
	}
	var paid stripe.CheckoutSession
	if err := json.Unmarshal(raw, &paid); err != nil {
		t.Fatal(err)
	}
	sub, err := c.GetSubscription(ctx, string(paid.Subscription))
	if err != nil {
		t.Fatal(err)
	}
	return cus, sub
}

func TestSetupCheckoutSavesACard(t *testing.T) {
	c, fake := newClient(t)
	ctx := context.Background()
	cus, sub := subscribed(t, c, fake)

	// Setup mode takes no line items, and needs a customer and a currency.
	for name, p := range map[string]stripe.CheckoutSessionParams{
		"no customer": {Mode: "setup", Currency: "usd"},
		"no currency": {Mode: "setup", Customer: cus.ID},
		"line items": {Mode: "setup", Customer: cus.ID, Currency: "usd",
			LineItems: []stripe.LineItem{{PriceData: &stripe.PriceData{Currency: "usd", UnitAmount: 100, ProductName: "x"}, Quantity: 1}}},
	} {
		p.SuccessURL, p.CancelURL = "https://console.example.com/ok", "https://console.example.com/no"
		if _, err := c.CreateCheckoutSession(ctx, p, "setup-bad"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	before := len(fake.Requests())
	cs, err := c.CreateCheckoutSession(ctx, stripe.CheckoutSessionParams{
		Mode: "setup", Customer: cus.ID, Currency: "usd",
		SuccessURL: "https://console.example.com/billing/card/return?s={CHECKOUT_SESSION_ID}", CancelURL: "https://console.example.com/billing",
		Metadata: map[string]string{"team_id": "7"}, SetupIntentMetadata: map[string]string{"team_id": "7"},
	}, "card-1")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(fake.Requests()) - before; n != 1 {
		t.Fatalf("%d requests", n)
	}
	req := fake.Requests()[len(fake.Requests())-1]
	for k, want := range map[string]string{
		"mode": "setup", "customer": cus.ID, "currency": "usd", "metadata[team_id]": "7", "setup_intent_data[metadata][team_id]": "7",
	} {
		if got := req.Form.Get(k); got != want {
			t.Errorf("setup checkout sent %s=%q, want %q", k, got, want)
		}
	}
	if req.Form.Has("line_items[0][price]") || req.IdempotencyKey != "card-1" {
		t.Errorf("setup checkout sent %v key %q", req.Form, req.IdempotencyKey)
	}
	if cs.Mode != "setup" || cs.Status != "open" || cs.SetupIntent != "" {
		t.Fatalf("session = %+v", cs)
	}

	fake.SetupCard("mastercard", "4444")
	if _, err := fake.CompleteCheckout(cs.ID); err != nil {
		t.Fatal(err)
	}
	done, err := c.GetCheckoutSession(ctx, cs.ID)
	if err != nil || done.Status != "complete" || done.SetupIntent == "" {
		t.Fatalf("done = %+v, %v", done, err)
	}
	si, err := c.GetSetupIntent(ctx, string(done.SetupIntent))
	if err != nil || si.Status != "succeeded" || string(si.Customer) != cus.ID || si.PaymentMethod.ID == "" ||
		si.PaymentMethod.Object == nil || si.PaymentMethod.Object.Card == nil || si.PaymentMethod.Object.Card.Last4 != "4444" {
		t.Fatalf("setup intent = %+v, %v", si, err)
	}
	if r := fake.Requests()[len(fake.Requests())-1]; r.Form.Get("expand[]") != "payment_method" {
		t.Errorf("setup intent read sent %v", r.Form)
	}
	pm := si.PaymentMethod.ID

	got, err := c.GetCustomer(ctx, cus.ID)
	if err != nil || got.InvoiceSettings.DefaultPaymentMethod.ID != "" {
		t.Fatalf("customer before = %+v, %v", got, err)
	}
	if _, err := c.SetCustomerPaymentMethod(ctx, cus.ID, pm, "card-default-1"); err != nil {
		t.Fatal(err)
	}
	if r := fake.Requests()[len(fake.Requests())-1]; r.Form.Get("invoice_settings[default_payment_method]") != pm || r.Path != "/v1/customers/"+cus.ID {
		t.Errorf("customer update sent %s %v", r.Path, r.Form)
	}
	got, err = c.GetCustomer(ctx, cus.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d := got.InvoiceSettings.DefaultPaymentMethod; d.ID != pm || d.Object == nil || d.Object.Card.Brand != "mastercard" || d.Object.Created == 0 {
		t.Fatalf("default payment method = %+v", d)
	}
	if r := fake.Requests()[len(fake.Requests())-1]; r.Form.Get("expand[]") != "invoice_settings.default_payment_method" {
		t.Errorf("customer read sent %v", r.Form)
	}

	changed, err := c.SetSubscriptionPaymentMethod(ctx, sub.ID, pm, "card-sub-1")
	if err != nil || changed.DefaultPaymentMethod.ID != pm {
		t.Fatalf("subscription = %+v, %v", changed, err)
	}
	if r := fake.Requests()[len(fake.Requests())-1]; r.Form.Get("default_payment_method") != pm || len(r.Form) != 1 {
		t.Errorf("subscription update sent %v", r.Form)
	}
	// A card that is not the customer's is refused, as by Stripe.
	var se *stripe.Error
	if _, err := c.SetCustomerPaymentMethod(ctx, cus.ID, "pm_test_other", "card-default-2"); !errors.As(err, &se) {
		t.Errorf("someone else's card: %v", err)
	}
}

func TestCancelAtPeriodEndAndUndo(t *testing.T) {
	c, fake := newClient(t)
	ctx := context.Background()
	_, sub := subscribed(t, c, fake)
	for i, cancel := range []bool{true, false} {
		got, err := c.SetCancelAtPeriodEnd(ctx, sub.ID, cancel, "cancel-"+string(rune('a'+i)))
		if err != nil || got.CancelAtPeriodEnd != cancel || got.Status != "active" {
			t.Fatalf("cancel %t = %+v, %v", cancel, got, err)
		}
		r := fake.Requests()[len(fake.Requests())-1]
		if r.Path != "/v1/subscriptions/"+sub.ID || len(r.Form) != 1 {
			t.Errorf("cancel %t sent %s %v", cancel, r.Path, r.Form)
		}
		want := "false"
		if cancel {
			want = "true"
		}
		if r.Form.Get("cancel_at_period_end") != want {
			t.Errorf("cancel %t sent %v", cancel, r.Form)
		}
	}
}

func TestListInvoicesPages(t *testing.T) {
	c, fake := newClient(t)
	ctx := context.Background()
	cus, sub := subscribed(t, c, fake)
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var ids []string // oldest first
	for i := range 5 {
		at := day.AddDate(0, i, 0)
		ids = append(ids, fake.AddInvoice(stripetest.InvoiceSpec{Customer: cus.ID, Subscription: sub.ID, Total: 1900,
			Created: at, PeriodStart: at, PeriodEnd: at.AddDate(0, 1, 0)}))
	}
	fake.AddInvoice(stripetest.InvoiceSpec{Customer: "cus_test_other", Total: 4900, Created: day})

	if _, err := c.ListInvoices(ctx, cus.ID, 0, ""); err == nil {
		t.Error("a page of 0 was asked for")
	}
	if _, err := c.ListInvoices(ctx, cus.ID, stripe.MaxInvoicePage+1, ""); err == nil {
		t.Error("a page of 101 was asked for")
	}
	if _, err := c.ListInvoices(ctx, "", 10, ""); err == nil {
		t.Error("invoices of no customer were asked for")
	}
	first, err := c.ListInvoices(ctx, cus.ID, 2, "")
	if err != nil || len(first.Data) != 2 || !first.HasMore || first.Data[0].ID != ids[4] || first.Data[1].ID != ids[3] {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	r := fake.Requests()[len(fake.Requests())-1]
	if r.Form.Get("customer") != cus.ID || r.Form.Get("limit") != "2" || r.Form.Has("starting_after") {
		t.Errorf("list sent %v", r.Form)
	}
	in := first.Data[0]
	if in.Total != 1900 || in.Status != "paid" || in.Currency != "usd" || in.HostedInvoiceURL == "" || in.InvoicePDF == "" ||
		in.Number == "" || in.SubscriptionID() != sub.ID {
		t.Errorf("invoice = %+v", in)
	}
	if start, end, ok := in.ServicePeriod(); !ok || start != day.AddDate(0, 4, 0).Unix() || end != day.AddDate(0, 5, 0).Unix() {
		t.Errorf("service period %d %d %t", start, end, ok)
	}
	last, err := c.ListInvoices(ctx, cus.ID, 3, first.Data[1].ID)
	if err != nil || len(last.Data) != 3 || last.HasMore || last.Data[2].ID != ids[0] {
		t.Fatalf("last page = %+v, %v", last, err)
	}
	if r := fake.Requests()[len(fake.Requests())-1]; r.Form.Get("starting_after") != first.Data[1].ID {
		t.Errorf("list sent %v", r.Form)
	}
}

func TestServicePeriodIsTheLatestLine(t *testing.T) {
	var in stripe.Invoice
	if err := json.Unmarshal([]byte(`{"id":"in_test1","period_start":100,"period_end":100,"lines":{"data":[
		{"id":"il_1","amount":-950,"period":{"start":100,"end":200}},
		{"id":"il_2","amount":49000,"period":{"start":100,"end":400}},
		{"id":"il_3","amount":10,"period":{"start":150,"end":200}}]}}`), &in); err != nil {
		t.Fatal(err)
	}
	if start, end, ok := in.ServicePeriod(); !ok || start != 100 || end != 400 {
		t.Errorf("%d %d %t", start, end, ok)
	}
	if _, _, ok := (&stripe.Invoice{}).ServicePeriod(); ok {
		t.Error("an invoice without lines has a period")
	}
}

func TestPayInvoice(t *testing.T) {
	c, fake := newClient(t)
	ctx := context.Background()
	cus, sub := subscribed(t, c, fake)
	id := fake.AddInvoice(stripetest.InvoiceSpec{Customer: cus.ID, Subscription: sub.ID, Status: "open", Total: 1900})
	paid, err := c.PayInvoice(ctx, id, "pay-1")
	if err != nil || paid.Status != "paid" || paid.AmountPaid != 1900 {
		t.Fatalf("pay = %+v, %v", paid, err)
	}
	if r := fake.Requests()[len(fake.Requests())-1]; r.Path != "/v1/invoices/"+id+"/pay" || r.IdempotencyKey != "pay-1" {
		t.Errorf("pay sent %s %q", r.Path, r.IdempotencyKey)
	}
	// The same key again is Stripe's stored answer, not a second payment.
	if again, err := c.PayInvoice(ctx, id, "pay-1"); err != nil || again.Status != "paid" {
		t.Fatalf("replay = %+v, %v", again, err)
	}
	var se *stripe.Error
	if _, err := c.PayInvoice(ctx, id, "pay-2"); !errors.As(err, &se) {
		t.Errorf("paying a paid invoice: %v", err)
	}
}

func TestPaymentMethodRefDecodes(t *testing.T) {
	for raw, want := range map[string]string{`"pm_test1"`: "pm_test1", `null`: "", `{"id":"pm_test2","card":{"brand":"visa","last4":"4242"}}`: "pm_test2"} {
		var r stripe.PaymentMethodRef
		if err := json.Unmarshal([]byte(raw), &r); err != nil || r.ID != want {
			t.Errorf("%s: %+v %v", raw, r, err)
		}
		if (r.Object != nil) != (raw[0] == '{') {
			t.Errorf("%s: object %v", raw, r.Object)
		}
	}
}
