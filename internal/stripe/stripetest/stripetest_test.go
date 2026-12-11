package stripetest

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

const fakeKey = "sk_test_example"

// post sends a form POST to the fake with the key and an idempotency key.
func post(t *testing.T, s *Server, path, idem string, form url.Values) map[string]any {
	t.Helper()
	req, err := http.NewRequest("POST", s.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+fakeKey)
	req.Header.Set("Idempotency-Key", idem)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return send(t, req)
}

func get(t *testing.T, s *Server, path string) map[string]any {
	t.Helper()
	req, err := http.NewRequest("GET", s.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+fakeKey)
	return send(t, req)
}

func send(t *testing.T, req *http.Request) map[string]any {
	t.Helper()
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var m map[string]any
	if err := json.NewDecoder(res.Body).Decode(&m); err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("%s %s: %d %v", req.Method, req.URL.Path, res.StatusCode, m)
	}
	return m
}

func decode(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// paidSubscription is a subscription made by paying a checkout for a new
// monthly price, and the session's id.
func paidSubscription(t *testing.T, s *Server) (subID, sessionID string) {
	t.Helper()
	price := s.AddPrice("hatchyard_standard_month", "usd", 1900, "month")
	cs := post(t, s, "/v1/checkout/sessions", "idem-cs", url.Values{
		"mode": {"subscription"}, "success_url": {"https://example.com/ok"}, "cancel_url": {"https://example.com/no"},
		"line_items[0][price]": {price}, "line_items[0][quantity]": {"1"},
	})
	sessionID = cs["id"].(string)
	raw, err := s.CompleteCheckout(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	return decode(t, raw)["subscription"].(string), sessionID
}

func TestFakeSetSubscriptionShowsInReads(t *testing.T) {
	s := New(t, fakeKey)
	subID, _ := paidSubscription(t, s)
	plus := s.AddPrice("hatchyard_plus_month", "usd", 4900, "month")
	s.SetSubscription(subID, func(sub map[string]any) {
		sub["status"] = "past_due"
		items := sub["items"].(map[string]any)["data"].([]map[string]any)
		items[0]["price"] = map[string]any{"id": plus, "lookup_key": "hatchyard_plus_month"}
	})
	for name, m := range map[string]map[string]any{
		"GET":              get(t, s, "/v1/subscriptions/"+subID),
		"SubscriptionJSON": decode(t, s.SubscriptionJSON(subID)),
	} {
		if m["status"] != "past_due" || m["id"] != subID {
			t.Errorf("%s: %v", name, m)
		}
		item := m["items"].(map[string]any)["data"].([]any)[0].(map[string]any)
		if item["price"].(map[string]any)["lookup_key"] != "hatchyard_plus_month" {
			t.Errorf("%s: the item's price is %v", name, item["price"])
		}
	}
}

func TestFakeInvoiceJSONNamesItsSubscription(t *testing.T) {
	s := New(t, fakeKey)
	subID, _ := paidSubscription(t, s)
	inv := decode(t, s.InvoiceJSON(subID, "in_example1"))
	parent := inv["parent"].(map[string]any)
	if inv["id"] != "in_example1" || inv["object"] != "invoice" || inv["status"] != "paid" ||
		parent["subscription_details"].(map[string]any)["subscription"] != subID || inv["amount_due"] != float64(1900) {
		t.Errorf("invoice: %v", inv)
	}
	s.SetSubscription(subID, func(sub map[string]any) { sub["status"] = "past_due" })
	if inv := decode(t, s.InvoiceJSON(subID, "in_example2")); inv["status"] != "open" || inv["amount_paid"] != float64(0) {
		t.Errorf("a past_due subscription's invoice: %v", inv)
	}
}

func TestFakeExpireCheckout(t *testing.T) {
	s := New(t, fakeKey)
	price := s.AddPrice("hatchyard_standard_month", "usd", 1900, "month")
	cs := post(t, s, "/v1/checkout/sessions", "idem-open", url.Values{
		"mode": {"subscription"}, "success_url": {"https://example.com/ok"}, "cancel_url": {"https://example.com/no"},
		"line_items[0][price]": {price},
	})
	id := cs["id"].(string)
	m := decode(t, s.ExpireCheckout(id))
	if m["status"] != "expired" || m["id"] != id {
		t.Errorf("expired session: %v", m)
	}
	for k := range m {
		if strings.HasPrefix(k, "_") {
			t.Errorf("the session shows the fake's private field %s", k)
		}
	}
	if got := get(t, s, "/v1/checkout/sessions/"+id); got["status"] != "expired" {
		t.Errorf("GET after expiry: %v", got["status"])
	}
	// A paid session is not expired.
	_, paid := paidSubscription(t, s)
	if m := decode(t, s.ExpireCheckout(paid)); m["status"] != "complete" {
		t.Errorf("a paid session after ExpireCheckout: %v", m["status"])
	}
}

func TestFakeUnknownIDsPanic(t *testing.T) {
	s := New(t, fakeKey)
	for name, f := range map[string]func(){
		"SetSubscription":  func() { s.SetSubscription("sub_none", func(map[string]any) {}) },
		"SubscriptionJSON": func() { s.SubscriptionJSON("sub_none") },
		"InvoiceJSON":      func() { s.InvoiceJSON("sub_none", "in_none") },
		"ExpireCheckout":   func() { s.ExpireCheckout("cs_none") },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s of an unknown id did not panic", name)
				}
			}()
			f()
		}()
	}
}
