package stripe_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/stripe"
)

func TestCreatePriceForm(t *testing.T) {
	c, fake := newClient(t)
	ctx := context.Background()
	p := stripe.PriceParams{
		Product: "prod_x", Currency: "usd", UnitAmount: 19000, Interval: "year",
		LookupKey: "hatchyard_standard_year", TransferLookupKey: true,
	}
	if _, err := c.CreatePrice(ctx, p, ""); !errors.Is(err, stripe.ErrNoIdempotencyKey) {
		t.Fatalf("no idempotency key: err = %v", err)
	}
	if n := len(fake.Requests()); n != 0 {
		t.Fatalf("a refused call reached Stripe: %d requests", n)
	}

	prod, err := c.CreateProduct(ctx, stripe.ProductParams{Name: "Standard", Metadata: map[string]string{"plan": "standard"}}, "product:standard")
	if err != nil || prod.ID == "" || prod.Name != "Standard" || !prod.Active {
		t.Fatalf("CreateProduct = %+v, %v", prod, err)
	}
	p.Product = prod.ID
	old := fake.AddPrice("hatchyard_standard_year", "usd", 15000, "year")
	price, err := c.CreatePrice(ctx, p, "price:hatchyard_standard_year:19000")
	if err != nil {
		t.Fatal(err)
	}
	reqs := fake.Requests()
	last := reqs[len(reqs)-1]
	if last.Method != http.MethodPost || last.Path != "/v1/prices" || last.IdempotencyKey != "price:hatchyard_standard_year:19000" {
		t.Fatalf("request = %+v", last)
	}
	for k, want := range map[string]string{
		"product": prod.ID, "currency": "usd", "unit_amount": "19000", "recurring[interval]": "year",
		"lookup_key": "hatchyard_standard_year", "transfer_lookup_key": "true",
	} {
		if got := last.Form.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if price.UnitAmount == nil || *price.UnitAmount != 19000 || price.Recurring == nil || price.Recurring.Interval != "year" ||
		price.LookupKey != "hatchyard_standard_year" || string(price.Product) != prod.ID {
		t.Fatalf("price = %+v", price)
	}
	// The lookup key moved: checkout now finds the new price, not old.
	found, err := c.PriceByLookupKey(ctx, "hatchyard_standard_year")
	if err != nil || found.ID != price.ID || found.ID == old {
		t.Fatalf("PriceByLookupKey = %+v, %v (old %s)", found, err, old)
	}

	// Without transfer_lookup_key, a lookup key in use is refused, as Stripe does.
	p.TransferLookupKey = false
	if _, err := c.CreatePrice(ctx, p, "price:again"); err == nil {
		t.Fatal("a second price took a lookup key in use without transfer_lookup_key")
	}
	if strings.Contains(fake.Requests()[len(fake.Requests())-1].Form.Encode(), "transfer_lookup_key") {
		t.Fatal("transfer_lookup_key sent when not asked for")
	}
	// Bad params are refused before anything is sent.
	before := len(fake.Requests())
	for _, bad := range []stripe.PriceParams{
		{Currency: "usd", UnitAmount: 1}, {Product: "prod_x", UnitAmount: 1}, {Product: "prod_x", Currency: "usd"},
		{Product: "prod_x", Currency: "usd", UnitAmount: 1, Interval: "week"},
		{Product: "prod_x", Currency: "usd", UnitAmount: 1, TransferLookupKey: true},
	} {
		if _, err := c.CreatePrice(ctx, bad, "k"); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if len(fake.Requests()) != before {
		t.Fatal("refused prices reached Stripe")
	}
}

func TestWebhookEndpointHidesSecret(t *testing.T) {
	c, fake := newClient(t)
	ctx := context.Background()
	events := []string{"invoice.paid", "invoice.payment_failed"}
	ep, err := c.CreateWebhookEndpoint(ctx, "https://console.example.com/api/stripe/webhook", events, "webhook:1")
	if err != nil {
		t.Fatal(err)
	}
	last := fake.Requests()[len(fake.Requests())-1]
	if last.Form.Get("api_version") != stripe.APIVersion || strings.Join(last.Form["enabled_events[]"], ",") != strings.Join(events, ",") ||
		last.Form.Get("url") != "https://console.example.com/api/stripe/webhook" {
		t.Fatalf("form = %v", last.Form)
	}
	if ep.APIVersion != stripe.APIVersion || ep.Status != "enabled" || len(ep.EnabledEvents) != 2 {
		t.Fatalf("endpoint = %v", ep)
	}
	if !strings.HasPrefix(ep.SigningSecret(), "whsec_") {
		t.Fatalf("SigningSecret = %q", ep.SigningSecret())
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	logger.Info("x", "endpoint", ep, "value", *ep)
	slog.New(slog.NewTextHandler(&logs, nil)).Info("x", "endpoint", ep)
	for _, out := range []string{
		fmt.Sprintf("%v", ep), fmt.Sprintf("%+v", ep), fmt.Sprintf("%#v", ep), fmt.Sprint(*ep),
		fmt.Sprintf("%v", *ep), fmt.Sprintf("%+v", *ep), fmt.Sprintf("%#v", *ep), fmt.Sprintf("%v", []stripe.WebhookEndpoint{*ep}),
		logs.String(),
	} {
		if strings.Contains(out, "whsec_") {
			t.Fatalf("the secret shows in %q", out)
		}
	}

	// A list never has the secret; an endpoint left on the account's
	// default version reads as "".
	fake.AddWebhookEndpoint("https://other.example.com/hook", "", []string{"invoice.paid"})
	list, err := c.ListWebhookEndpoints(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %v, %v", list, err)
	}
	if list[0].SigningSecret() != "" || list[0].APIVersion != stripe.APIVersion || list[1].APIVersion != "" {
		t.Fatalf("list = %v", list)
	}
	if last := fake.Requests()[len(fake.Requests())-1]; last.Method != http.MethodGet || last.Form.Get("limit") != "100" {
		t.Fatalf("list request = %+v", last)
	}
	var nilEP *stripe.WebhookEndpoint
	if nilEP.SigningSecret() != "" {
		t.Fatal("nil endpoint has a secret")
	}
}
