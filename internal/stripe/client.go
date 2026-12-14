// Package stripe is a small Stripe REST client for the console's billing:
// customers and their cards, Checkout Sessions, setup intents,
// subscriptions, invoices, prices by lookup key, payment intents and
// refunds, plus the webhook
// signature check. It is a port of Hatch's hand-rolled client, written
// against the REST API with the standard library only, so the API version is
// pinned here and moved on purpose.
//
// The secret key is read from a file or given as a value, and only ever sent in the Authorization
// header. It is never logged and never put in an error.
package stripe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// APIVersion is the Stripe-Version sent with every request (the one Hatch
// pins), so object and webhook shapes do not move under us.
const APIVersion = "2025-03-31.basil"

// DefaultBaseURL is Stripe's API. Tests point the client at stripetest.
const DefaultBaseURL = "https://api.stripe.com"

const (
	defaultTimeout = 20 * time.Second
	minTimeout     = 10 * time.Second
	maxTimeout     = 30 * time.Second
	maxBody        = 4 << 20
	maxIdemKey     = 255
)

// ErrNoIdempotencyKey is returned, before anything is sent, when a call that
// changes something in Stripe is given no idempotency key.
var ErrNoIdempotencyKey = errors.New("stripe: an idempotency key is required for every request that changes something")

// Config sets up a Client.
type Config struct {
	// KeyFile is the path to a file holding the secret key (sk_ or rk_),
	// such as the one HATCHYARD_CONSOLE_STRIPE_KEY_FILE names.
	KeyFile string
	// Key is the secret key itself, such as HATCHYARD_CONSOLE_STRIPE_KEY
	// holds, instead of KeyFile. Give one of the two. Never print a Config
	// that holds a Key.
	Key string
	// BaseURL overrides DefaultBaseURL. It must be https, or http to
	// 127.0.0.1 (the fake), with no path, query, fragment or user info.
	BaseURL string
	// Timeout for each request: 10 to 30 seconds. Zero means 20 seconds.
	Timeout time.Duration
}

// Client calls Stripe. It is safe for concurrent use. It prints and logs
// without its key.
type Client struct {
	key  secret
	base string
	live bool
	hc   *http.Client
}

// secret holds a key behind a pointer, so formatting a struct that holds
// one (%v, %+v, %#v) shows an address, never the value.
type secret struct{ v *string }

func newSecret(s string) secret { return secret{v: &s} }

func (s secret) reveal() string {
	if s.v == nil {
		return ""
	}
	return *s.v
}

func (secret) String() string       { return "[redacted]" }
func (secret) GoString() string     { return `"[redacted]"` }
func (secret) LogValue() slog.Value { return slog.StringValue("[redacted]") }

// String describes the client without its key.
func (c *Client) String() string {
	if c == nil {
		return "stripe.Client(nil)"
	}
	return fmt.Sprintf("stripe.Client{base: %s, live: %t, key: [redacted]}", c.base, c.live)
}

// GoString is String, so %#v does not show the key either.
func (c *Client) GoString() string { return c.String() }

// LogValue logs the client without its key.
func (c *Client) LogValue() slog.Value {
	if c == nil {
		return slog.StringValue("stripe.Client(nil)")
	}
	return slog.GroupValue(slog.String("base", c.base), slog.Bool("live", c.live), slog.String("key", "[redacted]"))
}

// New reads the secret key and returns a Client.
func New(cfg Config) (*Client, error) {
	var key string
	switch {
	case cfg.Key != "" && cfg.KeyFile != "":
		return nil, errors.New("stripe: give the Stripe key or a key file, not both")
	case cfg.Key != "":
		key = strings.TrimSpace(cfg.Key)
		if strings.IndexFunc(key, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 {
			return nil, errors.New("stripe: the Stripe key holds more than one line or a space")
		}
	default:
		var err error
		if key, err = readSecretFile(cfg.KeyFile, "Stripe key"); err != nil {
			return nil, err
		}
	}
	live := false
	switch {
	case strings.HasPrefix(key, "sk_live_"), strings.HasPrefix(key, "rk_live_"):
		live = true
	case strings.HasPrefix(key, "sk_test_"), strings.HasPrefix(key, "rk_test_"):
	case cfg.Key != "":
		return nil, errors.New("stripe: the Stripe key is not a secret key (it should start with sk_test_, sk_live_, rk_test_ or rk_live_)")
	default:
		return nil, errors.New("stripe: the Stripe key file does not hold a secret key (it should start with sk_test_, sk_live_, rk_test_ or rk_live_)")
	}
	base := cfg.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") || u.Opaque != "" ||
		(u.Scheme != "https" && !(u.Scheme == "http" && u.Hostname() == "127.0.0.1")) {
		return nil, errors.New("stripe: the base URL must be https://host (or http://127.0.0.1:port for tests), with no path, query or user info")
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = defaultTimeout
	}
	if timeout < minTimeout || timeout > maxTimeout {
		return nil, fmt.Errorf("stripe: the timeout must be between %s and %s", minTimeout, maxTimeout)
	}
	return &Client{
		key:  newSecret(key),
		base: u.Scheme + "://" + u.Host,
		live: live,
		hc: &http.Client{
			Timeout: timeout,
			// Never follow a redirect: it would resend the key and the body.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Live reports whether the key is a live-mode key. Webhook events whose
// livemode differs should be ignored.
func (c *Client) Live() bool { return c.live }

// readSecretFile reads a one-line secret. Errors name the file, never its
// contents.
func readSecretFile(path, what string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("stripe: no %s file given", what)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("stripe: cannot read the %s file: %w", what, err)
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", fmt.Errorf("stripe: the %s file is empty", what)
	}
	for _, r := range s {
		if r <= ' ' || r == 0x7f {
			return "", fmt.Errorf("stripe: the %s file holds more than one line or a space", what)
		}
	}
	return s, nil
}

// Error is an error answer from Stripe. It carries Stripe's own fields and
// never the request body.
type Error struct {
	HTTPStatus  int    // the HTTP status Stripe answered with
	Type        string // e.g. card_error, invalid_request_error, idempotency_error
	Code        string // e.g. resource_missing, card_declined
	DeclineCode string // for card errors
	Param       string // the parameter at fault, if any
	Message     string // Stripe's message, with the key removed if it ever appears
	RequestID   string // Stripe's Request-Id header, for support
	// PaymentIntentID is the payment intent a card error is about (a
	// declined off-session renewal), from error.payment_intent.id.
	PaymentIntentID string
	// IdempotentReplayed is true when Stripe replayed a stored answer for
	// a reused idempotency key (the Idempotent-Replayed header).
	IdempotentReplayed bool
	// ShouldRetry is Stripe's Stripe-Should-Retry header; nil when absent.
	ShouldRetry *bool
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("stripe: ")
	if e.Type != "" {
		b.WriteString(e.Type)
	} else {
		b.WriteString("error")
	}
	if e.Code != "" {
		b.WriteString(" (" + e.Code + ")")
	}
	b.WriteString(": " + e.Message)
	fmt.Fprintf(&b, " [HTTP %d", e.HTTPStatus)
	if e.RequestID != "" {
		b.WriteString(", request " + e.RequestID)
	}
	b.WriteString("]")
	return b.String()
}

// redactedError keeps a cause for errors.Is/As but shows a message with the
// key removed.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

func (c *Client) redact(s string) string {
	return strings.ReplaceAll(s, c.key.reveal(), "[redacted]")
}

// call sends one request. GET params go in the query; other methods send
// them as a form and must carry an idempotency key.
func (c *Client) call(ctx context.Context, method, path string, params map[string]any, idemKey string, out any) error {
	form := encodeForm(params)
	target := c.base + path
	var body io.Reader
	if method == http.MethodGet {
		if form != "" {
			target += "?" + form
		}
	} else {
		if strings.TrimSpace(idemKey) == "" {
			return ErrNoIdempotencyKey
		}
		if len(idemKey) > maxIdemKey || strings.ContainsAny(idemKey, "\r\n") {
			return errors.New("stripe: the idempotency key is longer than 255 characters or holds a line break")
		}
		body = strings.NewReader(form)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return fmt.Errorf("stripe: %s %s: cannot build the request", method, path)
	}
	req.Header.Set("Authorization", "Bearer "+c.key.reveal())
	req.Header.Set("Stripe-Version", APIVersion)
	req.Header.Set("Accept", "application/json")
	if method != http.MethodGet {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return &redactedError{msg: c.redact(fmt.Sprintf("stripe: %s %s: %v", method, path, err)), err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return &redactedError{msg: c.redact(fmt.Sprintf("stripe: %s %s: reading the answer: %v", method, path, err)), err: err}
	}
	if len(raw) > maxBody {
		return fmt.Errorf("stripe: %s %s: the answer is larger than %d bytes", method, path, maxBody)
	}
	if resp.StatusCode >= 300 || resp.StatusCode < 200 {
		return c.apiError(resp, raw)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("stripe: %s %s: the answer is not the JSON expected", method, path)
	}
	return nil
}

func (c *Client) apiError(resp *http.Response, raw []byte) *Error {
	e := &Error{
		HTTPStatus:         resp.StatusCode,
		RequestID:          resp.Header.Get("Request-Id"),
		IdempotentReplayed: resp.Header.Get("Idempotent-Replayed") == "true",
	}
	switch resp.Header.Get("Stripe-Should-Retry") {
	case "true":
		t := true
		e.ShouldRetry = &t
	case "false":
		f := false
		e.ShouldRetry = &f
	}
	var body struct {
		Error struct {
			Type          string `json:"type"`
			Code          string `json:"code"`
			DeclineCode   string `json:"decline_code"`
			Param         string `json:"param"`
			Message       string `json:"message"`
			PaymentIntent *struct {
				ID string `json:"id"`
			} `json:"payment_intent"`
		} `json:"error"`
	}
	if json.Unmarshal(bytes.TrimSpace(raw), &body) == nil {
		e.Type = body.Error.Type
		e.Code = body.Error.Code
		e.DeclineCode = body.Error.DeclineCode
		e.Param = body.Error.Param
		e.Message = c.redact(body.Error.Message)
		if body.Error.PaymentIntent != nil {
			e.PaymentIntentID = c.redact(body.Error.PaymentIntent.ID)
		}
	}
	if e.Message == "" {
		e.Message = fmt.Sprintf("Stripe answered %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	e.DeclineCode = c.redact(e.DeclineCode)
	e.Type = c.redact(e.Type)
	e.Code = c.redact(e.Code)
	e.Param = c.redact(e.Param)
	e.RequestID = c.redact(e.RequestID)
	return e
}

func objectPath(prefix, id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("stripe: no id given for %s", prefix)
	}
	return prefix + "/" + url.PathEscape(id), nil
}
