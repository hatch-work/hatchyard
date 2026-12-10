package stripe

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
)

// WebhookTolerance is how far a signature's timestamp may be from now, in
// either direction.
const WebhookTolerance = 5 * time.Minute

// Webhook verification errors. Answer all of them with 400 and change
// nothing.
var (
	ErrMissingSignature   = errors.New("stripe: webhook has no Stripe-Signature header")
	ErrMalformedSignature = errors.New("stripe: webhook Stripe-Signature header is malformed")
	ErrSignatureMismatch  = errors.New("stripe: webhook signature does not match")
	ErrSignatureTimestamp = errors.New("stripe: webhook signature is more than 5 minutes from now")
	ErrNotEvent           = errors.New("stripe: webhook body is not a Stripe event")
)

// Event is a verified webhook event. Created is Stripe's time for the event
// (Unix seconds); use it to keep an older event from replacing newer state.
type Event struct {
	ID         string    `json:"id"`
	Type       string    `json:"type"`
	Created    int64     `json:"created"`
	Livemode   bool      `json:"livemode"`
	APIVersion string    `json:"api_version"`
	Data       EventData `json:"data"`
}

// EventData holds the event's object as raw JSON, to decode into the type
// that matches Event.Type, and, for *.updated events, the fields that
// changed with their old values.
type EventData struct {
	Object             json.RawMessage `json:"object"`
	PreviousAttributes json.RawMessage `json:"previous_attributes,omitempty"`
}

// Webhook checks webhook signatures with a signing secret read from a file
// (HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE).
type Webhook struct {
	secret []byte
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// NewWebhook reads the signing secret (whsec_...) from a file.
func NewWebhook(secretFile string) (*Webhook, error) {
	s, err := readSecretFile(secretFile, "Stripe webhook secret")
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(s, "whsec_") {
		return nil, errors.New("stripe: the Stripe webhook secret file does not hold a signing secret (it should start with whsec_)")
	}
	return &Webhook{secret: []byte(s)}, nil
}

// ConstructEvent checks the signature on the raw body and returns the event.
func (w *Webhook) ConstructEvent(payload []byte, sigHeader string) (*Event, error) {
	now := time.Now()
	if w.Now != nil {
		now = w.Now()
	}
	return ConstructEvent(payload, sigHeader, w.secret, now)
}

// ConstructEvent checks a Stripe-Signature header ("t=<unix>,v1=<hex>[,v1=...]")
// against HMAC-SHA256 of "<t>.<payload>" with the signing secret, in constant
// time against every v1 value, requires t within WebhookTolerance of now, and
// parses the event. Errors never hold the secret.
func ConstructEvent(payload []byte, sigHeader string, secret []byte, now time.Time) (*Event, error) {
	if strings.TrimSpace(sigHeader) == "" {
		return nil, ErrMissingSignature
	}
	var ts string
	var sigs [][]byte
	haveTS := false
	for _, part := range strings.Split(sigHeader, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return nil, ErrMalformedSignature
		}
		switch k {
		case "t":
			if haveTS {
				return nil, ErrMalformedSignature
			}
			haveTS, ts = true, v
		case "v1":
			if b, err := hex.DecodeString(v); err == nil && len(b) == sha256.Size {
				sigs = append(sigs, b)
			} else {
				// A v1 that is not a SHA-256 hex digest can never match; keep
				// it so the header still counts as having a v1.
				sigs = append(sigs, nil)
			}
		}
	}
	if !haveTS || len(sigs) == 0 {
		return nil, ErrMalformedSignature
	}
	t, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || t <= 0 {
		return nil, ErrMalformedSignature
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(ts))
	mac.Write([]byte{'.'})
	mac.Write(payload)
	want := mac.Sum(nil)
	match := false
	for _, s := range sigs {
		if s != nil && hmac.Equal(s, want) {
			match = true
		}
	}
	if !match {
		return nil, ErrSignatureMismatch
	}
	d := now.Sub(time.Unix(t, 0))
	if d > WebhookTolerance || d < -WebhookTolerance {
		return nil, ErrSignatureTimestamp
	}
	var ev Event
	if err := json.Unmarshal(payload, &ev); err != nil || ev.ID == "" || ev.Type == "" || ev.Created <= 0 || len(ev.Data.Object) == 0 {
		return nil, ErrNotEvent
	}
	return &ev, nil
}
