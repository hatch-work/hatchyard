// Package client talks to a gateway's operator API. The CLI verbs and the
// bundle installer use it; nothing else reaches the gateway's store directly.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// ErrNotFound is a secret, key or bundle the gateway does not have.
var ErrNotFound = errors.New("not found")

// Client is one gateway and one operator key.
type Client struct {
	url  string
	key  string
	http *http.Client
}

// Option tunes a Client.
type Option func(*Client)

// WithHTTPClient replaces the HTTP client (tests, custom timeouts).
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// New makes a client for the gateway at url with the operator key.
func New(url, key string, opts ...Option) *Client {
	c := &Client{url: strings.TrimRight(url, "/"), key: key, http: &http.Client{Timeout: 60 * time.Second}}
	for _, o := range opts {
		o(c)
	}
	return c
}

// URL is the gateway's base URL.
func (c *Client) URL() string { return c.url }

// apiError carries the gateway's sentence and status.
type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return e.Message }

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("the gateway could not be reached: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := strings.TrimSpace(string(data))
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &e) == nil && e.Error != "" {
			msg = e.Error
		}
		if msg == "" {
			msg = fmt.Sprintf("the gateway answered with status %d", resp.StatusCode)
		}
		if resp.StatusCode == http.StatusNotFound {
			return fmt.Errorf("%w: %s", ErrNotFound, msg)
		}
		return &apiError{Status: resp.StatusCode, Message: msg}
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// Health checks the open /healthz route.
func (c *Client) Health(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, "GET", c.url+"/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("the gateway could not be reached: %w", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("the gateway answered %d on /healthz", resp.StatusCode)
	}
	return nil
}

// CreateKey makes a client key and returns its plain value, shown once.
func (c *Client) CreateKey(ctx context.Context, name string, grants []string) (string, gateway.Key, error) {
	var out struct {
		Key    string   `json:"key"`
		Name   string   `json:"name"`
		Grants []string `json:"grants"`
	}
	if err := c.do(ctx, "POST", "/api/keys", map[string]any{"name": name, "grants": grants}, &out); err != nil {
		return "", gateway.Key{}, err
	}
	return out.Key, gateway.Key{Name: out.Name, Grants: out.Grants}, nil
}

// ListKeys lists keys without their values.
func (c *Client) ListKeys(ctx context.Context) ([]gateway.Key, error) {
	var out []gateway.Key
	err := c.do(ctx, "GET", "/api/keys", nil, &out)
	return out, err
}

// RevokeKey revokes a key. Revoking an already revoked key is fine; a key that
// never existed is ErrNotFound.
func (c *Client) RevokeKey(ctx context.Context, name string) error {
	return c.do(ctx, "DELETE", "/api/keys/"+url.PathEscape(name), nil, nil)
}

// RegisterBundle registers or replaces a bundle's tools and scopes.
func (c *Client) RegisterBundle(ctx context.Context, b gateway.Bundle) error {
	return c.do(ctx, "POST", "/api/bundles", b, nil)
}

// ListBundles lists the registered bundles.
func (c *Client) ListBundles(ctx context.Context) ([]gateway.Bundle, error) {
	var out []gateway.Bundle
	err := c.do(ctx, "GET", "/api/bundles", nil, &out)
	return out, err
}

// DeleteBundle unregisters a bundle; ErrNotFound when it is not registered.
func (c *Client) DeleteBundle(ctx context.Context, name string) error {
	return c.do(ctx, "DELETE", "/api/bundles/"+url.PathEscape(name), nil, nil)
}

// PutSecret stores a bundle secret in the gateway.
func (c *Client) PutSecret(ctx context.Context, bundle, name string, value []byte) error {
	return c.do(ctx, "PUT", "/api/secrets/"+url.PathEscape(bundle)+"/"+url.PathEscape(name), map[string]string{"value": string(value)}, nil)
}

// GetSecret reads a bundle secret; ErrNotFound when absent.
func (c *Client) GetSecret(ctx context.Context, bundle, name string) ([]byte, error) {
	var out struct {
		Value string `json:"value"`
	}
	if err := c.do(ctx, "GET", "/api/secrets/"+url.PathEscape(bundle)+"/"+url.PathEscape(name), nil, &out); err != nil {
		return nil, err
	}
	return []byte(out.Value), nil
}

// DeleteSecret removes a bundle secret.
func (c *Client) DeleteSecret(ctx context.Context, bundle, name string) error {
	return c.do(ctx, "DELETE", "/api/secrets/"+url.PathEscape(bundle)+"/"+url.PathEscape(name), nil, nil)
}

// Calls reads the audit log, newest first.
func (c *Client) Calls(ctx context.Context, f gateway.CallFilter) ([]gateway.Call, error) {
	q := url.Values{}
	if f.KeyName != "" {
		q.Set("client", f.KeyName)
	}
	if !f.Since.IsZero() {
		q.Set("since", f.Since.UTC().Format(time.RFC3339))
	}
	if f.Limit > 0 {
		q.Set("limit", strconv.Itoa(f.Limit))
	}
	path := "/api/calls"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out []gateway.Call
	err := c.do(ctx, "GET", path, nil, &out)
	return out, err
}
