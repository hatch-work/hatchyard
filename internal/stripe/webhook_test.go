package stripe

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/stripe/stripetest"
)

const testWebhookSecret = "whsec_test_fake_signing_secret"

var webhookNow = time.Unix(1_800_000_000, 0)

func signedEvent(t *testing.T, at time.Time) ([]byte, string) {
	t.Helper()
	return stripetest.SignedEvent(testWebhookSecret, at, stripetest.Event{
		ID: "evt_test123", Type: "customer.subscription.updated", Created: at.Add(-time.Second),
		Object:             json.RawMessage(`{"id":"sub_test123","object":"subscription","status":"past_due"}`),
		PreviousAttributes: json.RawMessage(`{"status":"active"}`),
	})
}

func TestWebhookValid(t *testing.T) {
	payload, header := signedEvent(t, webhookNow)
	ev, err := ConstructEvent(payload, header, []byte(testWebhookSecret), webhookNow)
	if err != nil {
		t.Fatal(err)
	}
	if ev.ID != "evt_test123" || ev.Type != "customer.subscription.updated" || ev.Livemode ||
		ev.Created != webhookNow.Add(-time.Second).Unix() {
		t.Fatalf("event = %+v", ev)
	}
	var sub Subscription
	if err := json.Unmarshal(ev.Data.Object, &sub); err != nil || sub.ID != "sub_test123" || sub.Status != "past_due" {
		t.Fatalf("object = %s (%v)", ev.Data.Object, err)
	}
	if string(ev.Data.PreviousAttributes) != `{"status":"active"}` {
		t.Fatalf("previous_attributes = %s", ev.Data.PreviousAttributes)
	}
}

func TestWebhookRejects(t *testing.T) {
	payload, header := signedEvent(t, webhookNow)
	ts := strconv.FormatInt(webhookNow.Unix(), 10)
	good := stripetest.Signature(payload, testWebhookSecret, webhookNow)
	cases := []struct {
		name    string
		payload []byte
		header  string
		secret  string
		now     time.Time
		want    error
	}{
		{"wrong secret", payload, header, "whsec_test_other", webhookNow, ErrSignatureMismatch},
		{"tampered body", []byte(strings.Replace(string(payload), "past_due", "active!!", 1)), header, testWebhookSecret, webhookNow, ErrSignatureMismatch},
		{"stale", payload, header, testWebhookSecret, webhookNow.Add(5*time.Minute + time.Second), ErrSignatureTimestamp},
		{"future", payload, header, testWebhookSecret, webhookNow.Add(-5*time.Minute - time.Second), ErrSignatureTimestamp},
		{"missing header", payload, "", testWebhookSecret, webhookNow, ErrMissingSignature},
		{"blank header", payload, "  ", testWebhookSecret, webhookNow, ErrMissingSignature},
		{"no t", payload, "v1=" + good, testWebhookSecret, webhookNow, ErrMalformedSignature},
		{"no v1", payload, "t=" + ts, testWebhookSecret, webhookNow, ErrMalformedSignature},
		{"only v0", payload, "t=" + ts + ",v0=" + good, testWebhookSecret, webhookNow, ErrMalformedSignature},
		{"t not a number", payload, "t=abc,v1=" + good, testWebhookSecret, webhookNow, ErrMalformedSignature},
		{"t negative", payload, "t=-5,v1=" + good, testWebhookSecret, webhookNow, ErrMalformedSignature},
		{"two t", payload, "t=" + ts + ",t=" + ts + ",v1=" + good, testWebhookSecret, webhookNow, ErrMalformedSignature},
		{"part without =", payload, "t=" + ts + ",v1=" + good + ",junk", testWebhookSecret, webhookNow, ErrMalformedSignature},
		{"garbage", payload, "garbage", testWebhookSecret, webhookNow, ErrMalformedSignature},
		{"v1 not hex", payload, "t=" + ts + ",v1=zz", testWebhookSecret, webhookNow, ErrSignatureMismatch},
		{"signed body that is not an event", []byte(`{"hello":1}`), stripetest.Sign([]byte(`{"hello":1}`), testWebhookSecret, webhookNow), testWebhookSecret, webhookNow, ErrNotEvent},
		{"signed body that is not JSON", []byte(`nope`), stripetest.Sign([]byte(`nope`), testWebhookSecret, webhookNow), testWebhookSecret, webhookNow, ErrNotEvent},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ev, err := ConstructEvent(c.payload, c.header, []byte(c.secret), c.now)
			if !errors.Is(err, c.want) || ev != nil {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if strings.Contains(err.Error(), testWebhookSecret) || strings.Contains(err.Error(), c.secret) {
				t.Fatalf("error holds the secret: %v", err)
			}
		})
	}
}

func TestWebhookToleranceEdges(t *testing.T) {
	payload, header := signedEvent(t, webhookNow)
	for _, d := range []time.Duration{5 * time.Minute, -5 * time.Minute, 0} {
		if _, err := ConstructEvent(payload, header, []byte(testWebhookSecret), webhookNow.Add(d)); err != nil {
			t.Fatalf("now%+v: %v", d, err)
		}
	}
}

func TestWebhookMultipleV1OneValid(t *testing.T) {
	payload, _ := signedEvent(t, webhookNow)
	ts := strconv.FormatInt(webhookNow.Unix(), 10)
	old := stripetest.Signature(payload, "whsec_test_rolled_secret", webhookNow)
	good := stripetest.Signature(payload, testWebhookSecret, webhookNow)
	for _, h := range []string{
		"t=" + ts + ",v1=" + old + ",v1=" + good,
		"t=" + ts + ", v1=" + good + ", v1=" + old + ", v0=abc",
		"v1=deadbeef,v1=" + good + ",t=" + ts,
	} {
		if _, err := ConstructEvent(payload, h, []byte(testWebhookSecret), webhookNow); err != nil {
			t.Fatalf("%q: %v", h, err)
		}
	}
	if _, err := ConstructEvent(payload, "t="+ts+",v1="+old+",v1="+old, []byte(testWebhookSecret), webhookNow); !errors.Is(err, ErrSignatureMismatch) {
		t.Fatalf("no valid v1: err = %v", err)
	}
}

func TestWebhookFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "whsec")
	if err := os.WriteFile(path, []byte(testWebhookSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w, err := NewWebhook(path)
	if err != nil {
		t.Fatal(err)
	}
	w.Now = func() time.Time { return webhookNow }
	payload, header := signedEvent(t, webhookNow)
	if _, err := w.ConstructEvent(payload, header); err != nil {
		t.Fatal(err)
	}
	w.Now = func() time.Time { return webhookNow.Add(time.Hour) }
	if _, err := w.ConstructEvent(payload, header); !errors.Is(err, ErrSignatureTimestamp) {
		t.Fatalf("err = %v", err)
	}

	bad := filepath.Join(dir, "bad")
	if err := os.WriteFile(bad, []byte("sk_test_fake_not_a_whsec"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = NewWebhook(bad)
	if err == nil || strings.Contains(err.Error(), "sk_test_fake_not_a_whsec") {
		t.Fatalf("err = %v", err)
	}
	if _, err := NewWebhook(filepath.Join(dir, "absent")); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestWebhookFromValue(t *testing.T) {
	w, err := NewWebhookSecret(" " + testWebhookSecret + "\n")
	if err != nil {
		t.Fatal(err)
	}
	w.Now = func() time.Time { return webhookNow }
	payload, header := signedEvent(t, webhookNow)
	if _, err := w.ConstructEvent(payload, header); err != nil {
		t.Fatal(err)
	}
	if _, err := NewWebhookSecret("sk_test_fake_not_a_whsec"); err == nil || strings.Contains(err.Error(), "sk_test_fake_not_a_whsec") {
		t.Fatalf("err = %v", err)
	}
}

func TestWebhookVersionMismatch(t *testing.T) {
	payload, header := stripetest.SignedEvent(testWebhookSecret, webhookNow, stripetest.Event{
		ID: "evt_test_old", Type: "invoice.paid", Created: webhookNow, APIVersion: "2024-06-20",
		Object: json.RawMessage(`{"id":"in_test1","object":"invoice"}`),
	})
	ev, err := ConstructEvent(payload, header, []byte(testWebhookSecret), webhookNow)
	if !errors.Is(err, ErrVersionMismatch) || ev == nil || ev.ID != "evt_test_old" || ev.APIVersion != "2024-06-20" {
		t.Fatalf("ev = %+v, err = %v", ev, err)
	}
	if MaxWebhookBody != 512<<10 {
		t.Fatalf("MaxWebhookBody = %d", MaxWebhookBody)
	}
}

func TestInvoiceSubscriptionUnderBasil(t *testing.T) {
	obj := `{"id":"in_test1","object":"invoice","status":"paid","customer":"cus_test123",
		"amount_due":1900,"amount_paid":1900,"currency":"usd","billing_reason":"subscription_cycle",
		"created":1800000000,"livemode":false,
		"parent":{"type":"subscription_details","subscription_details":{"subscription":"sub_test123","metadata":{}}}}`
	for _, typ := range []string{"invoice.paid", "invoice.payment_failed"} {
		payload, header := stripetest.SignedEvent(testWebhookSecret, webhookNow, stripetest.Event{
			ID: "evt_test_inv", Type: typ, Created: webhookNow, Object: json.RawMessage(obj),
		})
		ev, err := ConstructEvent(payload, header, []byte(testWebhookSecret), webhookNow)
		if err != nil {
			t.Fatal(err)
		}
		var in Invoice
		if err := json.Unmarshal(ev.Data.Object, &in); err != nil {
			t.Fatal(err)
		}
		if in.SubscriptionID() != "sub_test123" || string(in.Customer) != "cus_test123" || in.AmountPaid != 1900 || in.Status != "paid" {
			t.Fatalf("%s: invoice = %+v", typ, in)
		}
	}
	var none Invoice
	if err := json.Unmarshal([]byte(`{"id":"in_test2","parent":null}`), &none); err != nil || none.SubscriptionID() != "" {
		t.Fatalf("no parent: %q %v", none.SubscriptionID(), err)
	}
	// An expanded subscription still gives the id.
	var exp Invoice
	if err := json.Unmarshal([]byte(`{"parent":{"subscription_details":{"subscription":{"id":"sub_test9"}}}}`), &exp); err != nil || exp.SubscriptionID() != "sub_test9" {
		t.Fatalf("expanded: %q %v", exp.SubscriptionID(), err)
	}
}
