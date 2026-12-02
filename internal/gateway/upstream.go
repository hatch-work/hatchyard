package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	// UpstreamTimeout bounds one tool call to a tool's API.
	UpstreamTimeout = 60 * time.Second
	// MaxUpstreamBody caps what the gateway reads back from a tool's API.
	MaxUpstreamBody = 1 << 20
	maxErrorBody    = 500
)

// upstreamHead is the part of every upstream the gateway itself reads.
type upstreamHead struct {
	Kind string `json:"kind"`
	Auth *struct {
		Header string `json:"header"`
		Prefix string `json:"prefix"`
		Secret string `json:"secret"`
	} `json:"auth"`
}

// Execute runs a tool: its in-process handler when it has one, else the
// executor registered for its upstream kind, with the named secret resolved.
// The call is bounded by UpstreamTimeout unless ctx is shorter.
func (g *Gateway) Execute(ctx context.Context, tool Tool, args json.RawMessage) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, UpstreamTimeout)
	defer cancel()
	if tool.Handler != nil {
		return tool.Handler(ctx, args)
	}
	var head upstreamHead
	if err := json.Unmarshal(tool.Upstream, &head); err != nil || head.Kind == "" {
		return nil, fmt.Errorf("tool %s has no usable upstream", tool.Name)
	}
	g.mu.RLock()
	exec, ok := g.executors[head.Kind]
	g.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("no executor for upstream kind %q (tool %s)", head.Kind, tool.Name)
	}
	secret := ""
	if head.Auth != nil && head.Auth.Secret != "" {
		if g.secrets == nil {
			return nil, fmt.Errorf("tool %s needs secret %q but the gateway has no secret store", tool.Name, head.Auth.Secret)
		}
		bundle, _, _ := strings.Cut(tool.Name, ".")
		v, err := g.secrets.Get(ctx, bundle, head.Auth.Secret)
		if err != nil {
			return nil, fmt.Errorf("tool %s: secret %q of bundle %s is not available: %w", tool.Name, head.Auth.Secret, bundle, err)
		}
		secret = string(v)
	}
	return exec.Invoke(ctx, tool.Upstream, secret, args)
}

// httpUpstream is the kind "http": one request described in the manifest's
// tools.yaml. URL and query values may use {name} placeholders filled from the
// arguments; those arguments are not repeated in the body.
type httpUpstream struct {
	upstreamHead
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Query   map[string]string `json:"query"`
	// Body: "args" (default; the remaining arguments as JSON), "none", or a
	// literal template with {name} placeholders.
	Body string `json:"body"`
}

// HTTPExecutor runs kind "http" upstreams. Zero value is ready to use.
type HTTPExecutor struct {
	Client *http.Client
}

// Kind is "http".
func (HTTPExecutor) Kind() string { return "http" }

var placeholder = regexp.MustCompile(`\{([a-zA-Z0-9_]+)\}`)

// Invoke builds and sends the request. Non-2xx answers become *UpstreamError
// with the body cut to 500 characters and the secret removed; a deadline is
// returned as context.DeadlineExceeded.
func (e HTTPExecutor) Invoke(ctx context.Context, upstream json.RawMessage, secret string, args json.RawMessage) (json.RawMessage, error) {
	var up httpUpstream
	if err := json.Unmarshal(upstream, &up); err != nil {
		return nil, fmt.Errorf("upstream is not valid: %v", err)
	}
	if up.Method == "" {
		up.Method = "GET"
	}
	var argMap map[string]any
	if len(bytes.TrimSpace(args)) > 0 {
		if err := json.Unmarshal(args, &argMap); err != nil {
			return nil, fmt.Errorf("arguments must be a JSON object: %v", err)
		}
	}
	if argMap == nil {
		argMap = map[string]any{}
	}
	used := map[string]bool{}
	fill := func(tmpl string, escape func(string) string) (string, error) {
		var missing string
		out := placeholder.ReplaceAllStringFunc(tmpl, func(m string) string {
			name := m[1 : len(m)-1]
			v, ok := argMap[name]
			if !ok {
				if missing == "" {
					missing = name
				}
				return ""
			}
			used[name] = true
			return escape(fmt.Sprint(v))
		})
		if missing != "" {
			return "", fmt.Errorf("argument %q is required", missing)
		}
		return out, nil
	}
	rawURL, err := fill(up.URL, url.PathEscape)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("the tool's URL is not valid: %v", err)
	}
	q := u.Query()
	for k, tmpl := range up.Query {
		v, err := fill(tmpl, func(s string) string { return s })
		if err != nil {
			return nil, err
		}
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()

	var body io.Reader
	contentType := ""
	switch up.Body {
	case "none":
	case "", "args":
		rest := map[string]any{}
		for k, v := range argMap {
			if !used[k] {
				rest[k] = v
			}
		}
		if up.Method != "GET" && up.Method != "HEAD" {
			b, _ := json.Marshal(rest)
			body = bytes.NewReader(b)
			contentType = "application/json"
		}
	default:
		s, err := fill(up.Body, func(s string) string { return s })
		if err != nil {
			return nil, err
		}
		body = strings.NewReader(s)
		contentType = "application/json"
	}

	req, err := http.NewRequestWithContext(ctx, up.Method, u.String(), body)
	if err != nil {
		return nil, fmt.Errorf("build the request: %v", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range up.Headers {
		req.Header.Set(k, v)
	}
	if up.Auth != nil && up.Auth.Header != "" && secret != "" {
		req.Header.Set(up.Auth.Header, up.Auth.Prefix+secret)
	}
	client := e.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return nil, context.DeadlineExceeded
		}
		return nil, fmt.Errorf("the tool could not be reached: %s", scrub(err.Error(), secret))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxUpstreamBody))
	if err != nil {
		if ctx.Err() != nil {
			return nil, context.DeadlineExceeded
		}
		return nil, fmt.Errorf("read the tool's answer: %v", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := scrub(string(data), secret)
		if r := []rune(msg); len(r) > maxErrorBody {
			msg = string(r[:maxErrorBody])
		}
		return nil, &UpstreamError{Status: resp.StatusCode, Body: msg}
	}
	var payload json.RawMessage
	if json.Valid(data) {
		payload = data
	} else {
		payload, _ = json.Marshal(string(data))
	}
	out, _ := json.Marshal(struct {
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body"`
	}{resp.StatusCode, payload})
	return out, nil
}

// scrub removes the secret from text headed for an error or the audit log.
func scrub(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "[redacted]")
}
