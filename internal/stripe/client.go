// Package stripe is a small Stripe REST client for the console's billing:
// customers, Checkout Sessions, billing portal sessions, subscriptions,
// prices by lookup key, payment intents and refunds, plus the webhook
// signature check. It is a port of Hatch's hand-rolled client, written
// against the REST API with the standard library only, so the API version is
// pinned here and moved on purpose.
//
// The secret key is read from a file and only ever sent in the Authorization
// header. It is never logged and never put in an error.
package stripe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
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
	// BaseURL overrides DefaultBaseURL. It must be https, or http to a
	// loopback address (the fake).
	BaseURL string
	// Timeout for each request: 10 to 30 seconds. Zero means 20 seconds.
	Timeout time.Duration
}

// Client calls Stripe. It is safe for concurrent use.
type Client struct {
	key  string
	base string
	live bool
	hc   *http.Client
}

// New reads the secret key and returns a Client.
func New(cfg Config) (*Client, error) {
	key, err := readSecretFile(cfg.KeyFile, "Stripe key")
	if err != nil {
		return nil, err
	}
	live := false
	switch {
	case strings.HasPrefix(key, "sk_live_"), strings.HasPrefix(key, "rk_live_"):
		live = true
	case strings.HasPrefix(key, "sk_test_"), strings.HasPrefix(key, "rk_test_"):
	default:
		return nil, errors.New("stripe: the Stripe key file does not hold a secret key (it should start with sk_test_, sk_live_, rk_test_ or rk_live_)")
	}
	base := cfg.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname()))) {
		return nil, errors.New("stripe: the base URL must be https (or http to 127.0.0.1 for tests)")
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = defaultTimeout
	}
	if timeout < minTimeout || timeout > maxTimeout {
		return nil, fmt.Errorf("stripe: the timeout must be between %s and %s", minTimeout, maxTimeout)
	}
	return &Client{
		key:  key,
		base: strings.TrimRight(base, "/"),
		live: live,
		hc:   &http.Client{Timeout: timeout},
	}, nil
}

// Live reports whether the key is a live-mode key. Webhook events whose
// livemode differs should be ignored.
func (c *Client) Live() bool { return c.live }

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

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
	return strings.ReplaceAll(s, c.key, "[redacted]")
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
	req.Header.Set("Authorization", "Bearer "+c.key)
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
	if resp.StatusCode >= 300 {
		return c.apiError(resp, raw)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("stripe: %s %s: the answer is not the JSON expected", method, path)
	}
	return nil
}

func (c *Client) apiError(resp *http.Response, raw []byte) *Error {
	e := &Error{HTTPStatus: resp.StatusCode, RequestID: resp.Header.Get("Request-Id")}
	var body struct {
		Error struct {
			Type        string `json:"type"`
			Code        string `json:"code"`
			DeclineCode string `json:"decline_code"`
			Param       string `json:"param"`
			Message     string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(bytes.TrimSpace(raw), &body) == nil {
		e.Type = body.Error.Type
		e.Code = body.Error.Code
		e.DeclineCode = body.Error.DeclineCode
		e.Param = body.Error.Param
		e.Message = c.redact(body.Error.Message)
	}
	if e.Message == "" {
		e.Message = fmt.Sprintf("Stripe answered %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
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
