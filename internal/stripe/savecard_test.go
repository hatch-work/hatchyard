package stripe_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/hatch-work/hatchyard/internal/stripe"
)

func TestCheckoutSavesCardAndPaymentIntentReadsIt(t *testing.T) {
	c, fake := newClient(t)
	ctx := context.Background()
	line := []stripe.LineItem{{Quantity: 2, PriceData: &stripe.PriceData{Currency: "usd", UnitAmount: 1599, ProductName: "example.org (1 year)"}}}
	if _, err := c.CreateCheckoutSession(ctx, stripe.CheckoutSessionParams{Mode: "payment", SuccessURL: "https://example.test/ok",
		CancelURL: "https://example.test/no", LineItems: line, SetupFutureUsage: "off_session"}, "no-customer"); err == nil {
		t.Fatal("saving a card without a customer was sent")
	}
	cus, err := c.CreateCustomer(ctx, stripe.CustomerParams{Email: "a@example.test"}, "cus")
	if err != nil {
		t.Fatal(err)
	}
	cs, err := c.CreateCheckoutSession(ctx, stripe.CheckoutSessionParams{Mode: "payment", Customer: cus.ID, SuccessURL: "https://example.test/ok",
		CancelURL: "https://example.test/no", LineItems: line, SetupFutureUsage: "off_session",
		PaymentIntentMetadata: map[string]string{"k": "v"}}, "sess")
	if err != nil {
		t.Fatal(err)
	}
	reqs := fake.Requests()
	f := reqs[len(reqs)-1].Form
	if f.Get("payment_intent_data[setup_future_usage]") != "off_session" || f.Get("payment_intent_data[metadata][k]") != "v" {
		t.Errorf("form %v", f)
	}
	raw, err := fake.CompleteCheckout(cs.ID)
	if err != nil {
		t.Fatal(err)
	}
	var done stripe.CheckoutSession
	if err := json.Unmarshal(raw, &done); err != nil {
		t.Fatal(err)
	}
	pi, err := c.GetPaymentIntent(ctx, string(done.PaymentIntent))
	if err != nil || pi.PaymentMethod == "" || string(pi.Customer) != cus.ID {
		t.Fatalf("payment intent %+v, %v", pi, err)
	}
}
