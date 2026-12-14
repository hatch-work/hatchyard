package stripe_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/stripe"
	"github.com/hatch-work/hatchyard/internal/stripe/stripetest"
)

const testKey = "sk_test_fakeSECRETkey123"

func keyFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "stripe-key")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func newClient(t *testing.T) (*stripe.Client, *stripetest.Server) {
	t.Helper()
	fake := stripetest.New(t, testKey)
	c, err := stripe.New(stripe.Config{KeyFile: keyFile(t, testKey+"\n"), BaseURL: fake.URL})
	if err != nil {
		t.Fatal(err)
	}
	return c, fake
}

func noSecret(t *testing.T, err error) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), testKey) {
		t.Fatalf("error holds the secret key: %v", err)
	}
}

func TestNewRefusesBadConfig(t *testing.T) {
	good := keyFile(t, testKey)
	cases := []struct {
		name string
		cfg  stripe.Config
	}{
		{"no key file", stripe.Config{}},
		{"missing key file", stripe.Config{KeyFile: filepath.Join(t.TempDir(), "absent")}},
		{"empty key file", stripe.Config{KeyFile: keyFile(t, " \n")}},
		{"not a secret key", stripe.Config{KeyFile: keyFile(t, "pk_test_fakeSECRETkey123")}},
		{"two lines", stripe.Config{KeyFile: keyFile(t, testKey+"\n"+testKey)}},
		{"plain http to another host", stripe.Config{KeyFile: good, BaseURL: "http://api.example.com"}},
		{"plain http to localhost", stripe.Config{KeyFile: good, BaseURL: "http://localhost:1"}},
		{"plain http to ::1", stripe.Config{KeyFile: good, BaseURL: "http://[::1]:1"}},
		{"a path", stripe.Config{KeyFile: good, BaseURL: "https://api.example.com/v1"}},
		{"a query", stripe.Config{KeyFile: good, BaseURL: "https://api.example.com?x=1"}},
		{"a fragment", stripe.Config{KeyFile: good, BaseURL: "https://api.example.com#x"}},
		{"user info", stripe.Config{KeyFile: good, BaseURL: "https://user:pass@api.example.com"}},
		{"not a URL", stripe.Config{KeyFile: good, BaseURL: "::"}},
		{"timeout too short", stripe.Config{KeyFile: good, Timeout: time.Second}},
		{"timeout too long", stripe.Config{KeyFile: good, Timeout: time.Minute}},
		{"key and key file", stripe.Config{KeyFile: good, Key: testKey}},
		{"key not a secret key", stripe.Config{Key: "pk_test_fakeSECRETkey123"}},
		{"key with a space", stripe.Config{Key: testKey + " " + testKey}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := stripe.New(c.cfg)
			if err == nil {
				t.Fatal("accepted")
			}
			noSecret(t, err)
			if strings.Contains(err.Error(), "pk_test_") {
				t.Fatalf("error echoes the file: %v", err)
			}
		})
	}
	for _, base := range []string{"", "https://api.example.com", "https://api.example.com/", "http://127.0.0.1:1"} {
		if _, err := stripe.New(stripe.Config{KeyFile: good, BaseURL: base, Timeout: 30 * time.Second}); err != nil {
			t.Fatalf("base %q: %v", base, err)
		}
	}
	live, err := stripe.New(stripe.Config{KeyFile: keyFile(t, "sk_live_fake123")})
	if err != nil || !live.Live() {
		t.Fatalf("live key: %v", err)
	}
	// The key itself, instead of a file, works the same way.
	fake := stripetest.New(t, testKey)
	c, err := stripe.New(stripe.Config{Key: " " + testKey + "\n", BaseURL: fake.URL})
	if err != nil || c.Live() {
		t.Fatalf("key value: %v", err)
	}
	if _, err := c.ListWebhookEndpoints(context.Background()); err != nil {
		t.Fatalf("a call with the key value: %v", err)
	}
	if liveValue, err := stripe.New(stripe.Config{Key: "sk_live_fake123"}); err != nil || !liveValue.Live() {
		t.Fatalf("live key value: %v", err)
	}
}

// posts calls every method that changes something in Stripe.
func posts(c *stripe.Client) map[string]func(ctx context.Context, key string) error {
	return map[string]func(ctx context.Context, key string) error{
		"CreateCustomer": func(ctx context.Context, k string) error {
			_, err := c.CreateCustomer(ctx, stripe.CustomerParams{Email: "owner@example.com"}, k)
			return err
		},
		"CreateCheckoutSession": func(ctx context.Context, k string) error {
			_, err := c.CreateCheckoutSession(ctx, stripe.CheckoutSessionParams{
				Mode: "payment", SuccessURL: "https://console.example.com/ok", CancelURL: "https://console.example.com/no",
				LineItems: []stripe.LineItem{{PriceData: &stripe.PriceData{Currency: "usd", UnitAmount: 1499, ProductName: "example.com"}, Quantity: 1}},
			}, k)
			return err
		},
		"CreateCheckoutSession setup": func(ctx context.Context, k string) error {
			_, err := c.CreateCheckoutSession(ctx, stripe.CheckoutSessionParams{
				Mode: "setup", Customer: "cus_test123", Currency: "usd",
				SuccessURL: "https://console.example.com/ok", CancelURL: "https://console.example.com/no",
			}, k)
			return err
		},
		"SetCustomerPaymentMethod": func(ctx context.Context, k string) error {
			_, err := c.SetCustomerPaymentMethod(ctx, "cus_test123", "pm_test123", k)
			return err
		},
		"SetSubscriptionPaymentMethod": func(ctx context.Context, k string) error {
			_, err := c.SetSubscriptionPaymentMethod(ctx, "sub_test123", "pm_test123", k)
			return err
		},
		"SetCancelAtPeriodEnd": func(ctx context.Context, k string) error {
			_, err := c.SetCancelAtPeriodEnd(ctx, "sub_test123", true, k)
			return err
		},
		"PayInvoice": func(ctx context.Context, k string) error {
			_, err := c.PayInvoice(ctx, "in_test123", k)
			return err
		},
		"ChangeSubscriptionPrice": func(ctx context.Context, k string) error {
			_, err := c.ChangeSubscriptionPrice(ctx, "sub_test123", "si_test123", "price_test123", k)
			return err
		},
		"CancelSubscription": func(ctx context.Context, k string) error {
			_, err := c.CancelSubscription(ctx, "sub_test123", k)
			return err
		},
		"CreatePaymentIntent": func(ctx context.Context, k string) error {
			_, err := c.CreatePaymentIntent(ctx, stripe.PaymentIntentParams{Amount: 1499, Currency: "usd", Customer: "cus_test123", PaymentMethod: "pm_test123", OffSession: true, Confirm: true}, k)
			return err
		},
		"CreateRefund": func(ctx context.Context, k string) error {
			_, err := c.CreateRefund(ctx, stripe.RefundParams{PaymentIntent: "pi_test123", Full: true}, k)
			return err
		},
		"CreateProduct": func(ctx context.Context, k string) error {
			_, err := c.CreateProduct(ctx, stripe.ProductParams{Name: "Standard"}, k)
			return err
		},
		"CreatePrice": func(ctx context.Context, k string) error {
			_, err := c.CreatePrice(ctx, stripe.PriceParams{Product: "prod_test123", Currency: "usd", UnitAmount: 1900, Interval: "month"}, k)
			return err
		},
		"CreateWebhookEndpoint": func(ctx context.Context, k string) error {
			_, err := c.CreateWebhookEndpoint(ctx, "https://console.example.com/api/stripe/webhook", []string{"invoice.paid"}, k)
			return err
		},
	}
}

func TestEveryPostNeedsAnIdempotencyKey(t *testing.T) {
	c, fake := newClient(t)
	ctx := context.Background()
	for name, call := range posts(c) {
		for _, k := range []string{"", "   "} {
			if err := call(ctx, k); !errors.Is(err, stripe.ErrNoIdempotencyKey) {
				t.Fatalf("%s with key %q: err = %v", name, k, err)
			}
		}
		if err := call(ctx, strings.Repeat("k", 256)); err == nil {
			t.Fatalf("%s: a 256-character key was accepted", name)
		}
	}
	if n := len(fake.Requests()); n != 0 {
		t.Fatalf("refused calls still reached Stripe: %d requests", n)
	}
}

func TestEveryPostSendsItsIdempotencyKey(t *testing.T) {
	c, fake := newClient(t)
	ctx := context.Background()
	for name, call := range posts(c) {
		key := "idem-" + name
		_ = call(ctx, key) // Many answer "no such object"; only the request matters here.
		reqs := fake.Requests()
		last := reqs[len(reqs)-1]
		if last.Method == http.MethodGet {
			t.Fatalf("%s sent a GET", name)
		}
		if last.IdempotencyKey != key {
			t.Fatalf("%s sent idempotency key %q, want %q", name, last.IdempotencyKey, key)
		}
		if last.StripeVersion != stripe.APIVersion {
			t.Fatalf("%s sent Stripe-Version %q", name, last.StripeVersion)
		}
	}
}

func TestErrorMapping(t *testing.T) {
	c, fake := newClient(t)
	fake.FailNext(402, "card_error", "card_declined", "Your card was declined.")
	_, err := c.CreatePaymentIntent(context.Background(), stripe.PaymentIntentParams{
		Amount: 1499, Currency: "usd", PaymentMethod: "pm_test123", Confirm: true, Metadata: map[string]string{"order": "ord_test1"},
	}, "idem-1")
	var se *stripe.Error
	if !errors.As(err, &se) {
		t.Fatalf("err = %T %v", err, err)
	}
	if se.HTTPStatus != 402 || se.Type != "card_error" || se.Code != "card_declined" ||
		se.Message != "Your card was declined." || !strings.HasPrefix(se.RequestID, "req_") {
		t.Fatalf("mapped = %+v", se)
	}
	for _, s := range []string{"card_error", "card_declined", "Your card was declined.", se.RequestID, "402"} {
		if !strings.Contains(err.Error(), s) {
			t.Fatalf("error %q lacks %q", err, s)
		}
	}
	// The request body is never echoed.
	for _, s := range []string{"ord_test1", "pm_test123", "1499"} {
		if strings.Contains(err.Error(), s) {
			t.Fatalf("error %q echoes the request (%s)", err, s)
		}
	}

	// A missing object maps to resource_missing.
	_, err = c.GetSubscription(context.Background(), "sub_test_absent")
	if !errors.As(err, &se) || se.HTTPStatus != 404 || se.Code != "resource_missing" {
		t.Fatalf("missing: %v", err)
	}
}

func TestErrorWithoutJSON(t *testing.T) {
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Request-Id", "req_test_plain")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<html>upstream said " + r.Header.Get("Authorization") + "</html>"))
	})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	c, err := stripe.New(stripe.Config{KeyFile: keyFile(t, testKey), BaseURL: "http://" + ln.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.GetSubscription(context.Background(), "sub_test123")
	var se *stripe.Error
	if !errors.As(err, &se) || se.HTTPStatus != 502 || se.RequestID != "req_test_plain" {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "upstream") {
		t.Fatalf("error echoes the body: %v", err)
	}
	noSecret(t, err)
}

func TestSecretNeverInErrors(t *testing.T) {
	c, fake := newClient(t)
	ctx := context.Background()
	var errs []error

	// Stripe's own message quoting the key (it masks it; we make sure).
	fake.FailNext(401, "invalid_request_error", "", "Invalid API Key provided: "+testKey)
	_, err := c.CreateCustomer(ctx, stripe.CustomerParams{}, "idem-a")
	errs = append(errs, err)

	// A key the server does not accept.
	other := stripetest.New(t, "sk_test_someoneelse")
	c2, err := stripe.New(stripe.Config{KeyFile: keyFile(t, testKey), BaseURL: other.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c2.GetSubscription(ctx, "sub_test123")
	errs = append(errs, err)

	// Nobody listening.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	c3, err := stripe.New(stripe.Config{KeyFile: keyFile(t, testKey), BaseURL: "http://" + addr})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c3.PriceByLookupKey(ctx, "hatchyard_basic_month")
	errs = append(errs, err)

	// A cancelled context.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = c.CreateCustomer(cctx, stripe.CustomerParams{}, "idem-b")
	errs = append(errs, err)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled context: %v", err)
	}

	// Validation errors and a missing price.
	_, err = c.PriceByLookupKey(ctx, "hatchyard_none_month")
	errs = append(errs, err)
	_, err = c.CreateCheckoutSession(ctx, stripe.CheckoutSessionParams{}, "idem-c")
	errs = append(errs, err)

	for i, err := range errs {
		if err == nil {
			t.Fatalf("case %d: no error", i)
		}
		noSecret(t, err)
	}
}

func TestIdempotentReplay(t *testing.T) {
	c, fake := newClient(t)
	ctx := context.Background()
	p := stripe.CustomerParams{Email: "owner@example.com", Metadata: map[string]string{"team": "team_test1"}}
	a, err := c.CreateCustomer(ctx, p, "idem-same")
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.CreateCustomer(ctx, p, "idem-same")
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != b.ID {
		t.Fatalf("same key made two customers: %s, %s", a.ID, b.ID)
	}
	d, err := c.CreateCustomer(ctx, p, "idem-other")
	if err != nil || d.ID == a.ID {
		t.Fatalf("new key: %v %v", d, err)
	}
	_, err = c.CreateCustomer(ctx, stripe.CustomerParams{Email: "else@example.com"}, "idem-same")
	var se *stripe.Error
	if !errors.As(err, &se) || se.Type != "idempotency_error" {
		t.Fatalf("same key, other params: %v", err)
	}
	if n := len(fake.Requests()); n != 4 {
		t.Fatalf("requests = %d", n)
	}
}

func TestBillingEndToEnd(t *testing.T) {
	c, fake := newClient(t)
	ctx := context.Background()
	basicMonth := fake.AddPrice("hatchyard_basic_month", "usd", 1900, "month")
	proMonth := fake.AddPrice("hatchyard_pro_month", "usd", 4900, "month")

	cus, err := c.CreateCustomer(ctx, stripe.CustomerParams{Email: "owner@example.com", Name: "Example Team", Metadata: map[string]string{"team": "team_test1"}}, "cus-team_test1")
	if err != nil {
		t.Fatal(err)
	}
	if cus.Email != "owner@example.com" || cus.Metadata["team"] != "team_test1" {
		t.Fatalf("customer = %+v", cus)
	}

	price, err := c.PriceByLookupKey(ctx, "hatchyard_basic_month")
	if err != nil || price.ID != basicMonth || price.LookupKey != "hatchyard_basic_month" ||
		price.UnitAmount == nil || *price.UnitAmount != 1900 || price.Recurring == nil || price.Recurring.Interval != "month" {
		t.Fatalf("price = %+v, %v", price, err)
	}
	if _, err := c.PriceByLookupKey(ctx, "hatchyard_none_month"); !errors.Is(err, stripe.ErrPriceNotFound) {
		t.Fatalf("absent lookup key: %v", err)
	}
	last := fake.Requests()[len(fake.Requests())-1]
	if last.Path != "/v1/prices" || last.Form["lookup_keys[]"][0] != "hatchyard_none_month" || last.Form.Get("active") != "true" {
		t.Fatalf("price lookup sent %s %v", last.Path, last.Form)
	}

	expires := time.Now().Add(30 * time.Minute).Truncate(time.Second)
	cs, err := c.CreateCheckoutSession(ctx, stripe.CheckoutSessionParams{
		Mode: "subscription", Customer: cus.ID, ClientReferenceID: "chk_test1",
		SuccessURL: "https://console.example.com/billing/return?session={CHECKOUT_SESSION_ID}",
		CancelURL:  "https://console.example.com/billing/plans",
		LineItems:  []stripe.LineItem{{Price: price.ID, Quantity: 1}},
		ExpiresAt:  expires, Metadata: map[string]string{"checkout": "chk_test1"},
		SubscriptionMetadata: map[string]string{"team": "team_test1"},
	}, "chk_test1")
	if err != nil {
		t.Fatal(err)
	}
	if cs.Status != "open" || cs.URL == "" || string(cs.Customer) != cus.ID || cs.ExpiresAt != expires.Unix() || cs.Metadata["checkout"] != "chk_test1" {
		t.Fatalf("session = %+v", cs)
	}
	req := fake.Requests()[len(fake.Requests())-1]
	for k, want := range map[string]string{
		"mode": "subscription", "line_items[0][price]": price.ID, "line_items[0][quantity]": "1",
		"subscription_data[metadata][team]": "team_test1", "client_reference_id": "chk_test1",
	} {
		if got := req.Form.Get(k); got != want {
			t.Fatalf("checkout sent %s=%q, want %q", k, got, want)
		}
	}

	if _, err := fake.CompleteCheckout(cs.ID); err != nil {
		t.Fatal(err)
	}
	got, err := c.GetCheckoutSession(ctx, cs.ID)
	if err != nil || got.Status != "complete" || got.PaymentStatus != "paid" || got.Subscription == "" || got.AmountTotal != 1900 {
		t.Fatalf("session after pay = %+v, %v", got, err)
	}

	sub, err := c.GetSubscription(ctx, string(got.Subscription))
	if err != nil || sub.Status != "active" || string(sub.Customer) != cus.ID || len(sub.Items.Data) != 1 ||
		sub.Items.Data[0].Price.LookupKey != "hatchyard_basic_month" || sub.Metadata["team"] != "team_test1" ||
		sub.DefaultPaymentMethod.ID == "" || sub.Items.Data[0].CurrentPeriodEnd == 0 {
		t.Fatalf("subscription = %+v, %v", sub, err)
	}

	changed, err := c.ChangeSubscriptionPrice(ctx, sub.ID, sub.Items.Data[0].ID, proMonth, "plan-"+sub.ID+"-pro")
	if err != nil || changed.Items.Data[0].Price.LookupKey != "hatchyard_pro_month" {
		t.Fatalf("plan change = %+v, %v", changed, err)
	}
	req = fake.Requests()[len(fake.Requests())-1]
	if req.Form.Get("proration_behavior") != "create_prorations" || req.Form.Get("payment_behavior") != "pending_if_incomplete" ||
		req.Form.Get("items[0][id]") != sub.Items.Data[0].ID {
		t.Fatalf("plan change sent %v", req.Form)
	}

	canceled, err := c.CancelSubscription(ctx, sub.ID, "cancel-"+sub.ID)
	if err != nil || canceled.Status != "canceled" || canceled.CanceledAt == 0 {
		t.Fatalf("cancel = %+v, %v", canceled, err)
	}
	if r := fake.Requests()[len(fake.Requests())-1]; r.Method != http.MethodDelete {
		t.Fatalf("cancel used %s", r.Method)
	}
	// Stripe ignores idempotency keys on DELETE: a repeat is an error.
	if _, err := c.CancelSubscription(ctx, sub.ID, "cancel-"+sub.ID); err == nil {
		t.Fatal("second cancel succeeded")
	}
}

func TestDomainPaymentEndToEnd(t *testing.T) {
	c, fake := newClient(t)
	ctx := context.Background()
	cus, err := c.CreateCustomer(ctx, stripe.CustomerParams{Email: "owner@example.com"}, "cus-1")
	if err != nil {
		t.Fatal(err)
	}
	cs, err := c.CreateCheckoutSession(ctx, stripe.CheckoutSessionParams{
		Mode: "payment", Customer: cus.ID,
		SuccessURL: "https://console.example.com/domains/done", CancelURL: "https://console.example.com/domains",
		LineItems:             []stripe.LineItem{{PriceData: &stripe.PriceData{Currency: "usd", UnitAmount: 1499, ProductName: "example.com, 1 year"}, Quantity: 1}},
		PaymentIntentMetadata: map[string]string{"order": "dom_test1"},
	}, "dom_test1")
	if err != nil {
		t.Fatal(err)
	}
	req := fake.Requests()[len(fake.Requests())-1]
	if req.Form.Get("line_items[0][price_data][product_data][name]") != "example.com, 1 year" ||
		req.Form.Get("line_items[0][price_data][unit_amount]") != "1499" ||
		req.Form.Get("payment_intent_data[metadata][order]") != "dom_test1" {
		t.Fatalf("payment checkout sent %v", req.Form)
	}
	if _, err := fake.CompleteCheckout(cs.ID); err != nil {
		t.Fatal(err)
	}
	got, err := c.GetCheckoutSession(ctx, cs.ID)
	if err != nil || got.PaymentStatus != "paid" || got.AmountTotal != 1499 || got.Currency != "usd" || got.PaymentIntent == "" {
		t.Fatalf("paid session = %+v, %v", got, err)
	}

	ref, err := c.CreateRefund(ctx, stripe.RefundParams{PaymentIntent: string(got.PaymentIntent), Full: true, Metadata: map[string]string{"order": "dom_test1"}}, "refund-dom_test1")
	if err != nil || ref.Amount != 1499 || ref.Status != "succeeded" || string(ref.PaymentIntent) != string(got.PaymentIntent) {
		t.Fatalf("refund = %+v, %v", ref, err)
	}

	pi, err := c.CreatePaymentIntent(ctx, stripe.PaymentIntentParams{
		Amount: 1599, Currency: "usd", Customer: cus.ID, PaymentMethod: "pm_test123",
		OffSession: true, Confirm: true, Metadata: map[string]string{"order": "ren_test1"},
	}, "ren_test1")
	if err != nil || pi.Status != "succeeded" || pi.AmountReceived != 1599 || pi.Metadata["order"] != "ren_test1" {
		t.Fatalf("payment intent = %+v, %v", pi, err)
	}
	req = fake.Requests()[len(fake.Requests())-1]
	if req.Form.Get("off_session") != "true" || req.Form.Get("confirm") != "true" ||
		req.Form.Get("automatic_payment_methods[enabled]") != "true" ||
		req.Form.Get("automatic_payment_methods[allow_redirects]") != "never" {
		t.Fatalf("payment intent sent %v", req.Form)
	}
	part, err := c.CreateRefund(ctx, stripe.RefundParams{PaymentIntent: pi.ID, Amount: 100}, "refund-ren_test1")
	if err != nil || part.Amount != 100 {
		t.Fatalf("partial refund = %+v, %v", part, err)
	}
	var se *stripe.Error
	_, err = c.CreateRefund(ctx, stripe.RefundParams{PaymentIntent: pi.ID, Amount: 1500}, "refund-ren_test1-b")
	if !errors.As(err, &se) || se.Code != "amount_too_large" {
		t.Fatalf("refund above what is left: %v", err)
	}
	if _, err := c.CreateRefund(ctx, stripe.RefundParams{PaymentIntent: pi.ID, Full: true}, "refund-ren_test1-c"); err != nil {
		t.Fatalf("refund of the rest: %v", err)
	}
	_, err = c.CreateRefund(ctx, stripe.RefundParams{PaymentIntent: pi.ID, Full: true}, "refund-ren_test1-d")
	if !errors.As(err, &se) || se.Code != "charge_already_refunded" {
		t.Fatalf("second full refund: %v", err)
	}
}

func TestIDAcceptsExpandedObjects(t *testing.T) {
	var cs stripe.CheckoutSession
	if err := (&cs.Customer).UnmarshalJSON([]byte(`{"id":"cus_test123","object":"customer"}`)); err != nil || cs.Customer != "cus_test123" {
		t.Fatalf("%q %v", cs.Customer, err)
	}
	if err := (&cs.Customer).UnmarshalJSON([]byte(`null`)); err != nil || cs.Customer != "" {
		t.Fatalf("%q %v", cs.Customer, err)
	}
}
