package stripe_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hatch-work/hatchyard/internal/stripe"
	"github.com/hatch-work/hatchyard/internal/stripe/stripetest"
)

const testWhsec = "whsec_test_fakeWEBHOOKsecret"

func TestSecretsNeverPrint(t *testing.T) {
	c, _ := newClient(t)
	p := filepath.Join(t.TempDir(), "whsec")
	if err := os.WriteFile(p, []byte(testWhsec), 0o600); err != nil {
		t.Fatal(err)
	}
	w, err := stripe.NewWebhook(p)
	if err != nil {
		t.Fatal(err)
	}
	holder := struct {
		C *stripe.Client
		W *stripe.Webhook
	}{c, w}
	derefC, derefW := *c, *w // values too: the secret sits behind a pointer

	var out bytes.Buffer
	for _, v := range []any{c, w, holder, &holder, derefC, derefW} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			fmt.Fprintf(&out, verb+"\n", v)
		}
	}
	for _, h := range []slog.Handler{slog.NewTextHandler(&out, nil), slog.NewJSONHandler(&out, nil)} {
		l := slog.New(h)
		l.Info("clients", "client", c, "webhook", w, "holder", holder)
		l.Info("values", "client", derefC, "webhook", derefW)
	}
	for _, s := range []string{testKey, testWhsec} {
		if strings.Contains(out.String(), s) {
			t.Fatalf("a secret printed:\n%s", out.String())
		}
	}
	if !strings.Contains(out.String(), "[redacted]") {
		t.Fatalf("expected [redacted] in:\n%s", out.String())
	}
}

func rawServer(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "http://" + ln.Addr().String()
}

func TestRedirectIsNotFollowed(t *testing.T) {
	var followed atomic.Int32
	base := rawServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			followed.Add(1)
			return
		}
		w.Header().Set("Stripe-Should-Retry", "false")
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	})
	c, err := stripe.New(stripe.Config{KeyFile: keyFile(t, testKey), BaseURL: base})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.CreateCustomer(context.Background(), stripe.CustomerParams{Email: "owner@example.com"}, "idem-r")
	var se *stripe.Error
	if !errors.As(err, &se) || se.HTTPStatus != http.StatusTemporaryRedirect {
		t.Fatalf("err = %v", err)
	}
	if se.ShouldRetry == nil || *se.ShouldRetry {
		t.Fatalf("ShouldRetry = %v", se.ShouldRetry)
	}
	if followed.Load() != 0 {
		t.Fatal("the redirect was followed, resending the key and body")
	}
}

func TestDeclinedRenewalCarriesPaymentIntentAndReplays(t *testing.T) {
	c, fake := newClient(t)
	ctx := context.Background()
	p := stripe.PaymentIntentParams{Amount: 1599, Currency: "usd", Customer: "cus_test123", PaymentMethod: "pm_card_declined", OffSession: true, Confirm: true}
	_, err := c.CreatePaymentIntent(ctx, p, "ren_test2")
	var first *stripe.Error
	if !errors.As(err, &first) || first.HTTPStatus != 402 || first.Code != "card_declined" ||
		first.DeclineCode != "generic_decline" || !strings.HasPrefix(first.PaymentIntentID, "pi_") || first.IdempotentReplayed {
		t.Fatalf("decline = %+v", first)
	}
	_, err = c.CreatePaymentIntent(ctx, p, "ren_test2")
	var again *stripe.Error
	if !errors.As(err, &again) || !again.IdempotentReplayed || again.PaymentIntentID != first.PaymentIntentID {
		t.Fatalf("replayed decline = %+v", again)
	}
	if n := len(fake.Requests()); n != 2 {
		t.Fatalf("requests = %d", n)
	}
}

func TestFakeStoresInjectedFailures(t *testing.T) {
	c3, fake := newClient(t)
	ctx := context.Background()
	c2 := stripe.CustomerParams{Email: "owner@example.com"}
	var err error
	fake.FailNext(400, "invalid_request_error", "parameter_invalid_empty", "Bad email.")
	_, err = c3.CreateCustomer(ctx, c2, "idem-x")
	var se *stripe.Error
	if !errors.As(err, &se) || se.IdempotentReplayed {
		t.Fatalf("first: %v", err)
	}
	_, err = c3.CreateCustomer(ctx, c2, "idem-x")
	if !errors.As(err, &se) || !se.IdempotentReplayed || se.Code != "parameter_invalid_empty" {
		t.Fatalf("stored failure not replayed: %+v", se)
	}
	fake.FailNext(500, "api_error", "", "Something went wrong.")
	_, _ = c3.CreateCustomer(ctx, c2, "idem-y")
	if _, err := c3.CreateCustomer(ctx, c2, "idem-y"); err != nil {
		t.Fatalf("a 5xx must not be stored: %v", err)
	}
}

func TestFakeRefusesWhatStripeRefuses(t *testing.T) {
	fake := stripetest.New(t, testKey)
	post := func(path string, form url.Values, idem string) int {
		req, _ := http.NewRequest(http.MethodPost, fake.URL+path, strings.NewReader(form.Encode()))
		req.Header.Set("Authorization", "Bearer "+testKey)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if idem != "" {
			req.Header.Set("Idempotency-Key", idem)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := post("/v1/customers", url.Values{"email": {"owner@example.com"}}, ""); got != 400 {
		t.Fatalf("POST without idempotency key: %d", got)
	}
	confirm := url.Values{"amount": {"100"}, "currency": {"usd"}, "payment_method": {"pm_test123"}, "confirm": {"true"}}
	if got := post("/v1/payment_intents", confirm, "pi-a"); got != 400 {
		t.Fatalf("confirm without return_url or allow_redirects=never: %d", got)
	}
	confirm.Set("return_url", "https://console.example.com/back")
	if got := post("/v1/payment_intents", confirm, "pi-b"); got != 200 {
		t.Fatalf("confirm with return_url: %d", got)
	}
}

func TestParamsCheckedBeforeSending(t *testing.T) {
	c, fake := newClient(t)
	ctx := context.Background()
	long := strings.Repeat("k", 41)
	tooMany := map[string]string{}
	for i := range 51 {
		tooMany[fmt.Sprintf("k%d", i)] = "v"
	}
	ok := stripe.LineItem{Price: "price_test1", Quantity: 1}
	checkout := func(mod func(*stripe.CheckoutSessionParams)) error {
		p := stripe.CheckoutSessionParams{Mode: "payment", SuccessURL: "https://console.example.com/a", CancelURL: "https://console.example.com/b", LineItems: []stripe.LineItem{ok}}
		mod(&p)
		_, err := c.CreateCheckoutSession(ctx, p, "idem-p")
		return err
	}
	pd := func(cur string, amt int64, name string) []stripe.LineItem {
		return []stripe.LineItem{{PriceData: &stripe.PriceData{Currency: cur, UnitAmount: amt, ProductName: name}, Quantity: 1}}
	}
	cases := map[string]error{
		"empty metadata key": checkout(func(p *stripe.CheckoutSessionParams) { p.Metadata = map[string]string{"": "v"} }),
		"bracket in key":     checkout(func(p *stripe.CheckoutSessionParams) { p.Metadata = map[string]string{"a[b]": "v"} }),
		"long key":           checkout(func(p *stripe.CheckoutSessionParams) { p.SubscriptionMetadata = map[string]string{long: "v"} }),
		"long value": checkout(func(p *stripe.CheckoutSessionParams) {
			p.PaymentIntentMetadata = map[string]string{"k": strings.Repeat("v", 501)}
		}),
		"51 keys":         checkout(func(p *stripe.CheckoutSessionParams) { p.Metadata = tooMany }),
		"quantity 0":      checkout(func(p *stripe.CheckoutSessionParams) { p.LineItems = []stripe.LineItem{{Price: "price_test1"}} }),
		"zero amount":     checkout(func(p *stripe.CheckoutSessionParams) { p.LineItems = pd("usd", 0, "example.com") }),
		"no currency":     checkout(func(p *stripe.CheckoutSessionParams) { p.LineItems = pd("", 1499, "example.com") }),
		"no product name": checkout(func(p *stripe.CheckoutSessionParams) { p.LineItems = pd("usd", 1499, "") }),
		"customer metadata": func() error {
			_, err := c.CreateCustomer(ctx, stripe.CustomerParams{Metadata: map[string]string{"]": "v"}}, "i")
			return err
		}(),
		"refund neither": func() error {
			_, err := c.CreateRefund(ctx, stripe.RefundParams{PaymentIntent: "pi_test1"}, "i")
			return err
		}(),
		"refund both": func() error {
			_, err := c.CreateRefund(ctx, stripe.RefundParams{PaymentIntent: "pi_test1", Full: true, Amount: 5}, "i")
			return err
		}(),
		"refund negative": func() error {
			_, err := c.CreateRefund(ctx, stripe.RefundParams{PaymentIntent: "pi_test1", Amount: -5}, "i")
			return err
		}(),
		"payment intent meta": func() error {
			_, err := c.CreatePaymentIntent(ctx, stripe.PaymentIntentParams{Amount: 1, Currency: "usd", Metadata: tooMany}, "i")
			return err
		}(),
	}
	for name, err := range cases {
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if n := len(fake.Requests()); n != 0 {
		t.Fatalf("refused params still reached Stripe: %d requests", n)
	}
	// The limits themselves are allowed.
	edge := map[string]string{strings.Repeat("k", 40): strings.Repeat("v", 500)}
	if _, err := c.CreateCustomer(ctx, stripe.CustomerParams{Metadata: edge}, "idem-edge"); err != nil {
		t.Fatalf("40-character key and 500-character value: %v", err)
	}
}
