// Package caddyadmin is the Docker edition's client for Caddy's admin API
// (section 2.3 of docs/specs/2026-12-12-docker-edition.md). Caddy listens
// for it on a unix socket in a volume only Caddy and the runner mount, so
// routes change without a network port and without Caddy ever seeing the
// Docker socket.
//
// Hatchyard owns one route per public host: a host matcher and a reverse
// proxy to the app's container and port on the app's network. Each route
// carries an @id that names the app and the host, so the client changes
// and removes only its own routes; the console and gateway routes from the
// starting Caddyfile are never touched.
//
// AskHandler is the other half: the on-demand TLS "ask" endpoint, which
// lets Caddy fetch a certificate only for a host Hatchyard serves.
package caddyadmin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

// DefaultSocket is the admin socket's path in the runner (compose.yaml).
const DefaultSocket = "/run/caddy/admin.sock"

// DefaultTimeout bounds a call whose context has no deadline.
const DefaultTimeout = 15 * time.Second

const (
	maxJSON = 8 << 20
	// idPrefix starts the @id of every route Hatchyard makes:
	// idPrefix + app + "_" + host. An app id and a host have no "_".
	idPrefix = "hy-route_"
)

// ErrNotFound is a route that is not there.
var ErrNotFound = errors.New("not found")

var (
	hostRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	// appRe is an app id, or shared-<instance>.
	appRe = regexp.MustCompile(`^([0-9a-f]{32}|shared-[a-z0-9]{1,30})$`)
	// upstreamRe is a container Hatchyard made and a port.
	upstreamRe = regexp.MustCompile(`^hy-[a-z0-9][a-z0-9.-]{0,126}:[1-9][0-9]{0,4}$`)
	serverRe   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// ValidHost reports whether h is a host name Hatchyard routes: lower case
// letters, digits, dashes and dots, at most 253 characters.
func ValidHost(h string) bool { return len(h) <= 253 && hostRe.MatchString(h) }

// Route is one public host of an app.
type Route struct {
	// App is the app's id.
	App string
	// Host is the public host name, such as status.example.com.
	Host string
	// Upstream is the app's container and port on its network, such as
	// hy-<app id>:3001.
	Upstream string
}

func (r Route) id() string { return idPrefix + r.App + "_" + r.Host }

func (r Route) check() error {
	if !appRe.MatchString(r.App) {
		return fmt.Errorf("%q is not an app id", r.App)
	}
	if !ValidHost(r.Host) {
		return fmt.Errorf("%q is not a host name Hatchyard serves", r.Host)
	}
	if !upstreamRe.MatchString(r.Upstream) {
		return fmt.Errorf("%q is not an app container and port", r.Upstream)
	}
	return nil
}

// caddyRoute is a route in Caddy's JSON config.
type caddyRoute struct {
	ID       string           `json:"@id,omitempty"`
	Match    []map[string]any `json:"match,omitempty"`
	Handle   []map[string]any `json:"handle,omitempty"`
	Terminal bool             `json:"terminal,omitempty"`
}

func toCaddy(r Route) caddyRoute {
	return caddyRoute{
		ID:    r.id(),
		Match: []map[string]any{{"host": []string{r.Host}}},
		Handle: []map[string]any{{
			"handler":   "reverse_proxy",
			"upstreams": []map[string]string{{"dial": r.Upstream}},
		}},
		Terminal: true,
	}
}

// fromCaddy reads back a route Hatchyard made; ok is false for any other.
func fromCaddy(c caddyRoute) (Route, bool) {
	rest, ok := strings.CutPrefix(c.ID, idPrefix)
	if !ok {
		return Route{}, false
	}
	app, host, ok := strings.Cut(rest, "_")
	if !ok {
		return Route{}, false
	}
	r := Route{App: app, Host: host}
	if len(c.Handle) == 1 {
		if ups, ok := c.Handle[0]["upstreams"].([]any); ok && len(ups) == 1 {
			if u, ok := ups[0].(map[string]any); ok {
				r.Upstream, _ = u["dial"].(string)
			}
		}
	}
	return r, true
}

// Client talks to one Caddy's admin API.
type Client struct {
	hc   *http.Client
	base string
	// Server is the name of Caddy's HTTP server that gets the routes. Empty
	// finds it: the only server, or the one that listens on :443.
	Server string
	// Timeout bounds a call whose context has no deadline.
	Timeout time.Duration
}

// New is a client for the admin API on the unix socket at socket.
func New(socket string) *Client {
	if socket == "" {
		socket = DefaultSocket
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
		MaxIdleConns:    2,
		IdleConnTimeout: 30 * time.Second,
	}
	// Over a unix socket Caddy accepts the Host values "", 127.0.0.1 and
	// ::1 only. The address is never dialled: every request goes to the
	// socket.
	return newHTTP("http://127.0.0.1", &http.Client{Transport: tr})
}

func newHTTP(base string, hc *http.Client) *Client {
	return &Client{hc: hc, base: strings.TrimSuffix(base, "/"), Timeout: DefaultTimeout}
}

// apiError is an error answer of the admin API.
type apiError struct {
	Op      string
	Status  int
	Message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("caddy %s: %s (HTTP %d)", e.Op, e.Message, e.Status)
}

func (e *apiError) Is(target error) bool {
	return target == ErrNotFound && e.Status == http.StatusNotFound
}

func (c *Client) call(ctx context.Context, op, method, path string, body, out any) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("caddy %s: could not reach Caddy's admin API: %w", op, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxJSON))
	if err != nil {
		return fmt.Errorf("caddy %s: %w", op, err)
	}
	if resp.StatusCode >= 400 {
		var m struct {
			Error string `json:"error"`
		}
		msg := strings.TrimSpace(string(b))
		if json.Unmarshal(b, &m) == nil && m.Error != "" {
			msg = m.Error
		}
		// Caddy answers a missing @id or path with 404 on newer versions
		// and with 400 "unknown object ID" or "invalid traversal path" on
		// older ones.
		if resp.StatusCode == http.StatusBadRequest && (strings.Contains(msg, "unknown object ID") || strings.Contains(msg, "invalid traversal path")) {
			return &apiError{Op: op, Status: http.StatusNotFound, Message: msg}
		}
		return &apiError{Op: op, Status: resp.StatusCode, Message: msg}
	}
	if out != nil && len(bytes.TrimSpace(b)) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			return fmt.Errorf("caddy %s: could not read the answer: %w", op, err)
		}
	}
	return nil
}

// server is the name of the HTTP server that holds the routes.
func (c *Client) server(ctx context.Context) (string, error) {
	if c.Server != "" {
		if !serverRe.MatchString(c.Server) {
			return "", fmt.Errorf("%q is not a Caddy server name", c.Server)
		}
		return c.Server, nil
	}
	var servers map[string]struct {
		Listen []string `json:"listen"`
	}
	if err := c.call(ctx, "read servers", http.MethodGet, "/config/apps/http/servers", nil, &servers); err != nil {
		return "", err
	}
	var names, https []string
	for n, s := range servers {
		if !serverRe.MatchString(n) {
			continue
		}
		names = append(names, n)
		if slices.ContainsFunc(s.Listen, func(l string) bool { return strings.HasSuffix(l, ":443") }) {
			https = append(https, n)
		}
	}
	switch {
	case len(names) == 1:
		return names[0], nil
	case len(https) == 1:
		return https[0], nil
	}
	slices.Sort(names)
	return "", fmt.Errorf("Caddy has %d HTTP servers (%s) and none is the one for apps; check the Caddyfile in compose.yaml", len(names), strings.Join(names, ", "))
}

// PutRoute adds the route of r.Host, or replaces it when it is there. A
// host another app holds is refused: one host, one app.
func (c *Client) PutRoute(ctx context.Context, r Route) error {
	if err := r.check(); err != nil {
		return err
	}
	all, err := c.Routes(ctx)
	if err != nil {
		return err
	}
	for _, have := range all {
		if have.Host == r.Host && have.App != r.App {
			return fmt.Errorf("the host %s is another app's", r.Host)
		}
		if have == r {
			return nil
		}
	}
	cr := toCaddy(r)
	err = c.call(ctx, "replace route "+r.Host, http.MethodPatch, "/id/"+r.id(), cr, nil)
	if err == nil || !errors.Is(err, ErrNotFound) {
		return err
	}
	srv, err := c.server(ctx)
	if err != nil {
		return err
	}
	path := "/config/apps/http/servers/" + srv + "/routes"
	var routes *[]json.RawMessage
	if err := c.call(ctx, "read routes", http.MethodGet, path, nil, &routes); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	switch {
	case routes == nil:
		// No routes yet: PUT makes the list.
		return c.call(ctx, "add route "+r.Host, http.MethodPut, path, []caddyRoute{cr}, nil)
	case len(*routes) == 0:
		// An empty list: PATCH replaces it (PUT refuses a key that exists).
		return c.call(ctx, "add route "+r.Host, http.MethodPatch, path, []caddyRoute{cr}, nil)
	}
	// First, so an app's host is matched before any catch-all route of
	// the starting config.
	return c.call(ctx, "add route "+r.Host, http.MethodPut, path+"/0", cr, nil)
}

// RemoveRoute removes the route of host for app. A route that is not
// there is fine.
func (c *Client) RemoveRoute(ctx context.Context, app, host string) error {
	r := Route{App: app, Host: host, Upstream: "hy-x:1"}
	if err := r.check(); err != nil {
		return err
	}
	err := c.call(ctx, "remove route "+host, http.MethodDelete, "/id/"+r.id(), nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// RemoveApp removes every route of app.
func (c *Client) RemoveApp(ctx context.Context, app string) error {
	all, err := c.Routes(ctx)
	if err != nil {
		return err
	}
	for _, r := range all {
		if r.App == app {
			if err := c.RemoveRoute(ctx, r.App, r.Host); err != nil {
				return err
			}
		}
	}
	return nil
}

// Routes lists the routes Hatchyard made, in Caddy's order.
func (c *Client) Routes(ctx context.Context) ([]Route, error) {
	srv, err := c.server(ctx)
	if err != nil {
		return nil, err
	}
	var routes []caddyRoute
	if err := c.call(ctx, "read routes", http.MethodGet, "/config/apps/http/servers/"+srv+"/routes", nil, &routes); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var out []Route
	for _, cr := range routes {
		if r, ok := fromCaddy(cr); ok {
			out = append(out, r)
		}
	}
	return out, nil
}

// AskHandler is the on-demand TLS ask endpoint
// (GET /internal/tls-ask?domain=<name>): 200 when allowed says Hatchyard
// serves the name, 404 when it does not or the name is not a host name,
// and 503 when allowed cannot tell (Caddy then fetches nothing). Caddy
// asks before every certificate it would fetch on demand, so Let's
// Encrypt's limits are spent only on names Hatchyard serves.
func AskHandler(allowed func(ctx context.Context, host string) (bool, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		host := strings.TrimSuffix(strings.ToLower(r.URL.Query().Get("domain")), ".")
		if !ValidHost(host) || !strings.Contains(host, ".") {
			http.NotFound(w, r)
			return
		}
		ok, err := allowed(r.Context(), host)
		switch {
		case err != nil:
			http.Error(w, "cannot tell now", http.StatusServiceUnavailable)
		case ok:
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	})
}

// HostSet is a fixed set of hosts, such as console.<domain> and
// yard.<domain>, plus whatever more says yes: the hosts of published apps
// and checked custom domains.
type HostSet struct {
	Fixed []string
	More  func(ctx context.Context, host string) (bool, error)
}

// Allowed is a function for AskHandler.
func (s HostSet) Allowed(ctx context.Context, host string) (bool, error) {
	if slices.Contains(s.Fixed, host) {
		return true, nil
	}
	if s.More == nil {
		return false, nil
	}
	return s.More(ctx, host)
}

// RouteHosts says yes to the hosts that have a route in Caddy now: the
// More of a HostSet for a process that holds the admin socket.
func (c *Client) RouteHosts(ctx context.Context, host string) (bool, error) {
	all, err := c.Routes(ctx)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(all, func(r Route) bool { return r.Host == host }), nil
}
