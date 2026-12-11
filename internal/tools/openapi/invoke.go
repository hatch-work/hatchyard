package openapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/obs"
)

// MaxResponse caps how much of an upstream answer is read back.
const MaxResponse = 1 << 20

const maxErrorBody = 500

// Auth says which header carries the secret named Secret, and its prefix.
type Auth struct {
	Header string `json:"header"`
	Prefix string `json:"prefix"`
	Secret string `json:"secret"`
}

// Upstream is the description the gateway stores for a generated tool.
type Upstream struct {
	Kind    string  `json:"kind"`
	BaseURL string  `json:"base_url"`
	Method  string  `json:"method"`
	Path    string  `json:"path"`
	Params  []Param `json:"params"`
	Auth    *Auth   `json:"auth,omitempty"`
}

// UpstreamFor describes op as an upstream of kind "openapi".
func UpstreamFor(op Operation, baseURL string, auth *Auth) json.RawMessage {
	b, _ := json.Marshal(Upstream{
		Kind: "openapi", BaseURL: baseURL, Method: op.Method, Path: op.Path,
		Params: op.Params, Auth: auth,
	})
	return b
}

// Executor runs generated tools. A nil HTTP uses http.DefaultClient.
type Executor struct{ HTTP *http.Client }

// Kind is "openapi".
func (Executor) Kind() string { return "openapi" }

// Invoke builds and sends the request. Non-2xx answers become
// *model.UpstreamError with the secret removed; a deadline is returned
// so that errors.Is(err, context.DeadlineExceeded) holds.
func (e Executor) Invoke(ctx context.Context, upstream json.RawMessage, secret string, args json.RawMessage) (json.RawMessage, error) {
	var up Upstream
	if err := json.Unmarshal(upstream, &up); err != nil {
		return nil, fmt.Errorf("upstream is not valid: %v", err)
	}
	var argMap map[string]json.RawMessage
	if len(bytes.TrimSpace(args)) > 0 {
		if err := json.Unmarshal(args, &argMap); err != nil {
			return nil, errors.New("arguments must be a JSON object")
		}
	}
	known := map[string]string{}
	for _, p := range up.Params {
		known[p.Name] = p.In
	}
	for name := range argMap {
		if _, ok := known[name]; !ok {
			return nil, fmt.Errorf("unknown argument %q", name)
		}
	}

	// The path is put straight after the base URL, so it must start with "/":
	// otherwise an argument ("{host}" = ".evil.example") could change the
	// host the call, and the secret, goes to.
	if up.Path != "" && !strings.HasPrefix(up.Path, "/") {
		return nil, fmt.Errorf("the tool's path %q does not start with /", up.Path)
	}
	path := up.Path
	query := url.Values{}
	var body []byte
	for _, p := range up.Params {
		switch p.In {
		case "path", "query", "body":
		default:
			return nil, fmt.Errorf("parameter %q is sent as %s, which is not supported", p.Name, p.In)
		}
		if p.In == "path" && !strings.Contains(up.Path, "{"+p.Name+"}") {
			return nil, fmt.Errorf("path parameter %q has no {%s} in the path", p.Name, p.Name)
		}
	}
	for _, p := range up.Params {
		raw, present := argMap[p.Name]
		if present && string(bytes.TrimSpace(raw)) == "null" {
			present = false
		}
		switch p.In {
		case "path":
			if !present {
				return nil, fmt.Errorf("argument %q is required", p.Name)
			}
			v := argText(raw)
			if v == "" || v == "." || v == ".." {
				return nil, fmt.Errorf("argument %q is not a valid path segment", p.Name)
			}
			esc := url.PathEscape(v)
			if keepsSlashes(up.Path, p.Name) {
				// A file path, such as Gitea's {filepath}, may have several
				// parts; each part is escaped on its own.
				var err error
				if esc, err = escapePathParts(v); err != nil {
					return nil, fmt.Errorf("argument %q %v", p.Name, err)
				}
			}
			path = strings.ReplaceAll(path, "{"+p.Name+"}", esc)
		case "query":
			if present {
				query.Set(p.Name, argText(raw))
			}
		case "body":
			if present {
				body = raw
			}
		}
	}
	if err := refuseApproval(up.Method, up.Path, body); err != nil {
		return nil, err
	}
	if i := strings.Index(path, "{"); i >= 0 {
		if j := strings.Index(path[i:], "}"); j > 0 {
			return nil, fmt.Errorf("argument %q is required", path[i+1:i+j])
		}
	}

	u, err := url.Parse(strings.TrimRight(up.BaseURL, "/") + path)
	if err != nil {
		return nil, fmt.Errorf("the tool's URL is not valid: %v", scrub(err.Error(), secret))
	}
	if b, err := url.Parse(up.BaseURL); err != nil || b.Scheme != u.Scheme || b.Host != u.Host || u.User != nil {
		return nil, errors.New("the tool's arguments would send the call to another host")
	}
	u.RawQuery = query.Encode()

	method := up.Method
	if method == "" {
		method = http.MethodGet
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rdr)
	if err != nil {
		return nil, fmt.Errorf("build the request: %v", scrub(err.Error(), secret))
	}
	obs.SetRequestHeader(req)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if up.Auth != nil && up.Auth.Header != "" && secret != "" {
		req.Header.Set(up.Auth.Header, up.Auth.Prefix+secret)
	}

	client := e.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	// Never carry the auth header to another host, whatever its name.
	c := *client
	prev := client.CheckRedirect
	origHost, origScheme := u.Host, u.Scheme
	authHeader := ""
	if up.Auth != nil {
		authHeader = up.Auth.Header
	}
	c.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if authHeader != "" && (r.URL.Host != origHost || r.URL.Scheme != origScheme) {
			r.Header.Del(authHeader)
		}
		if prev != nil {
			return prev(r, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}

	resp, err := c.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("the tool timed out: %w", context.DeadlineExceeded)
		}
		return nil, fmt.Errorf("the tool could not be reached: %s", scrub(err.Error(), secret))
	}
	defer resp.Body.Close()
	// Read past the cap by the secret's length so a secret straddling the
	// boundary is scrubbed whole before the cut.
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(MaxResponse+len(secret)+1)))
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("the tool timed out: %w", context.DeadlineExceeded)
		}
		return nil, fmt.Errorf("read the tool's answer: %s", scrub(err.Error(), secret))
	}
	truncated := len(data) > MaxResponse
	data = []byte(scrub(string(data), secret))
	if len(data) > MaxResponse {
		truncated = true
	}
	if truncated && len(data) > MaxResponse {
		data = data[:MaxResponse]
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := strings.ToValidUTF8(string(data), "")
		if r := []rune(msg); len(r) > maxErrorBody {
			msg = string(r[:maxErrorBody])
		}
		return nil, &model.UpstreamError{Status: resp.StatusCode, Body: msg}
	}
	if truncated {
		out, _ := json.Marshal(struct {
			Truncated bool   `json:"truncated"`
			Body      string `json:"body"`
		}{true, string(data)})
		return out, nil
	}
	if json.Valid(data) {
		var buf bytes.Buffer
		if err := json.Compact(&buf, data); err == nil {
			return buf.Bytes(), nil
		}
	}
	out, _ := json.Marshal(string(data))
	return out, nil
}

// slashParams are the path parameter names that may hold a "/": they name
// a file or folder, such as Gitea's {filepath}. Every other path parameter
// is one segment, with "/" escaped, so that an argument like repo
// "r/keys/5" cannot turn DELETE /repos/{owner}/{repo} into a call on
// another endpoint.
var slashParams = map[string]bool{"filepath": true, "path": true}

// keepsSlashes reports whether the parameter name may hold several parts:
// it must be one of slashParams and fill the last segment of the template
// on its own ("/contents/{filepath}", not "/{path}.json" or "/{path}/x").
func keepsSlashes(template, name string) bool {
	return slashParams[name] && strings.HasSuffix(template, "/{"+name+"}")
}

// escapePathParts escapes each "/"-separated part of v on its own and joins
// them with "/". It refuses an empty, "." or ".." part, which also refuses
// a "/" at the start or end, so the path cannot climb out of its place.
func escapePathParts(v string) (string, error) {
	parts := strings.Split(v, "/")
	for i, s := range parts {
		if s == "" || s == "." || s == ".." {
			return "", errors.New(`is not a valid path: use parts separated by single slashes, with no "." or ".." part and no slash at the start or end`)
		}
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/"), nil
}

// argText is a string argument unquoted, or any other value as its JSON text.
func argText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(bytes.TrimSpace(raw))
}

func scrub(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "[redacted]")
}

// refuseApproval stops an AI from approving a pull request: a review posted
// to .../pulls/{index}/reviews may comment or request changes, but an approval
// has to come from a person.
func refuseApproval(method, path string, body []byte) error {
	if method != http.MethodPost || !strings.HasSuffix(path, "/pulls/{index}/reviews") || body == nil {
		return nil
	}
	var b struct {
		Event string `json:"event"`
	}
	if json.Unmarshal(body, &b) != nil {
		return nil
	}
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(b.Event)), "APPROVE") {
		return errors.New("an AI may not approve a pull request; post a COMMENT or REQUEST_CHANGES review and ask a person to approve")
	}
	return nil
}
