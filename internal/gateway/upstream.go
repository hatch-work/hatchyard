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
	"slices"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/obs"
)

const (
	// DefaultUpstreamTimeout bounds one tool call to a tool's API.
	DefaultUpstreamTimeout = 60 * time.Second
	// MaxUpstreamBody caps what the gateway accepts back from a tool's API.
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
	// TimeoutSeconds lets a tool that waits for something (a deploy, a build)
	// outlast the default call limit; it is capped at MaxUpstreamWait.
	TimeoutSeconds int `json:"timeout_seconds"`
}

// MaxUpstreamWait is the longest any one tool call may run.
const MaxUpstreamWait = 25 * time.Minute

// Execute runs a tool: its in-process handler when it has one, else the
// executor registered for its upstream kind, with the named secret resolved.
// The call is bounded by Options.UpstreamTimeout unless ctx is shorter.
func (g *Gateway) Execute(ctx context.Context, tool Tool, args json.RawMessage) (json.RawMessage, error) {
	timeout := g.opts.UpstreamTimeout
	if timeout <= 0 {
		timeout = DefaultUpstreamTimeout
	}
	var head upstreamHead
	if tool.Handler != nil && tool.MaxWait > timeout {
		timeout = min(tool.MaxWait, MaxUpstreamWait)
	}
	if tool.Handler == nil {
		if err := json.Unmarshal(tool.Upstream, &head); err != nil || head.Kind == "" {
			return nil, fmt.Errorf("tool %s has no usable upstream", tool.Name)
		}
		if w := time.Duration(head.TimeoutSeconds) * time.Second; w > timeout {
			timeout = min(w, MaxUpstreamWait)
		}
	}
	if err := g.appToolStopped(tool); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if tool.Handler != nil {
		return tool.Handler(ctx, args)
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
			return nil, fmt.Errorf("tool %s: secret %q of building block %s is not available: %w", tool.Name, head.Auth.Secret, bundle, err)
		}
		secret = string(v)
	}
	if head.Kind == "http" {
		args = withOptionalArgs(tool.InputSchema, args)
	}
	return exec.Invoke(ctx, tool.Upstream, secret, args)
}

// appToolStopped refuses a tool of an app's own (its bundle is
// AppToolBundle(name)) while a person has the app stopped (appctl.go): the
// call would reach nothing.
func (g *Gateway) appToolStopped(tool Tool) error {
	bundle, _, _ := strings.Cut(tool.Name, ".")
	name, ok := strings.CutPrefix(bundle, AppToolBundlePrefix)
	if !ok || name == "" {
		return nil
	}
	a, err := g.store.AppByName(name)
	if err == nil && a.State == "stopped" {
		return fmt.Errorf("%s is stopped", a.Name)
	}
	return nil
}

// withOptionalArgs adds an empty string for every argument the schema lists
// but does not require and the caller left out, so an optional {placeholder}
// in a tools.yaml template renders empty instead of refusing the call. The
// required ones stay missing and are reported by the executor.
func withOptionalArgs(schema, args json.RawMessage) json.RawMessage {
	var sc struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if json.Unmarshal(schema, &sc) != nil || len(sc.Properties) == 0 {
		return args
	}
	m := map[string]any{}
	if len(bytes.TrimSpace(args)) > 0 && json.Unmarshal(args, &m) != nil {
		return args
	}
	if m == nil {
		m = map[string]any{}
	}
	changed := false
	for name := range sc.Properties {
		if _, ok := m[name]; ok || slices.Contains(sc.Required, name) {
			continue
		}
		m[name] = ""
		changed = true
	}
	if !changed {
		return args
	}
	out, err := json.Marshal(m)
	if err != nil {
		return args
	}
	return out
}

// httpUpstream is the kind "http": one request described in the manifest's
// tools.yaml. The URL's path and the query values may use {name} placeholders
// filled from the arguments (path-escaped in the path, query-escaped in the
// query); those arguments are not repeated in the body.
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

// noRedirects never follows a redirect: a tool API that redirects would
// otherwise carry the auth header to another host.
var noRedirects = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// validateHTTPUpstream checks what can be checked at registration: a method,
// a URL whose placeholders sit only in the path.
func validateHTTPUpstream(toolName string, raw json.RawMessage) error {
	var up httpUpstream
	if err := json.Unmarshal(raw, &up); err != nil {
		return fmt.Errorf("tool %s: upstream is not valid: %v", toolName, err)
	}
	if up.URL == "" {
		return fmt.Errorf("tool %s: upstream has no url", toolName)
	}
	// Split off scheme://host, then the query and fragment.
	scheme, rest, ok := strings.Cut(up.URL, "://")
	if !ok || (scheme != "https" && scheme != "http") {
		return fmt.Errorf("tool %s: the url must start with https:// or http://; placeholders are not allowed in the scheme", toolName)
	}
	host, path, _ := strings.Cut(rest, "/")
	if strings.ContainsAny(host, "{}") {
		return fmt.Errorf("tool %s: placeholders are not allowed in the host of the url", toolName)
	}
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		if strings.ContainsAny(path[i:], "{}") {
			return fmt.Errorf("tool %s: placeholders are allowed only in the path of the url; put query values under \"query\"", toolName)
		}
	}
	return nil
}

// Invoke builds and sends the request. Non-2xx answers become *UpstreamError
// with the body cut to 500 characters and the secret removed; an answer over
// 1 MiB is an error too; a deadline is returned as context.DeadlineExceeded.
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
	badSegment := false
	rawURL, err := fill(up.URL, func(v string) string {
		if v == "" || v == "." || v == ".." {
			badSegment = true
		}
		return url.PathEscape(v)
	})
	if err != nil {
		return nil, err
	}
	if badSegment {
		return nil, fmt.Errorf("an argument used in the URL path is empty or a dot segment, which is not a valid path segment")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("the tool's URL is not valid")
	}
	q := u.Query()
	for k, tmpl := range up.Query {
		v, err := fill(tmpl, func(s string) string { return s }) // url.Values encodes it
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
		return nil, fmt.Errorf("the request could not be built")
	}
	obs.SetRequestHeader(req)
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
		client = noRedirects
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return nil, context.DeadlineExceeded
		}
		// url.Error text carries the full URL with filled arguments; keep only
		// the cause.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("the tool could not be reached: %s", scrub(err.Error(), secret))
	}
	defer resp.Body.Close()
	// Read a little past the cap so a secret straddling it cannot leave a
	// prefix behind, scrub every answer (a tool that echoes headers would hand
	// the token to the AI), then apply the cap.
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(MaxUpstreamBody+len(secret)+1)))
	if err != nil {
		if ctx.Err() != nil {
			return nil, context.DeadlineExceeded
		}
		return nil, fmt.Errorf("the tool's answer could not be read")
	}
	if secret != "" && bytes.Contains(data, []byte(secret)) {
		data = bytes.ReplaceAll(data, []byte(secret), []byte("[redacted]"))
	}
	if len(data) > MaxUpstreamBody {
		return nil, &UpstreamError{Status: resp.StatusCode, Body: "the tool's answer is over 1 MiB, which the gateway does not pass on; ask for less at a time"}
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
