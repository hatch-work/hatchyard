// Package dockerapi is the small Docker Engine API client the runner uses
// (section 6.2 of docs/specs/2026-12-12-docker-edition.md). It is written
// by hand instead of importing the Docker SDK: only the calls Hatchyard
// means to make exist here, and it adds no dependencies.
//
// It is strict on purpose:
//
//   - Every container create goes through dockerguard.Check first; there
//     is no other way to create a container (CreateContainer is the only
//     caller of POST /containers/create, and a test holds it to that).
//   - Every object it makes carries dockerguard.LabelManaged, and it reads,
//     changes and removes only objects that carry it. Other containers,
//     networks and volumes on the box are never listed, changed or removed.
//   - Every call has a deadline: the caller's, or the client's default.
//
// It speaks API version 1.44 (Docker Engine 25) over the daemon's unix
// socket.
package dockerapi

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
	"regexp"
	"strconv"
	"strings"
	"time"
)

// APIVersion is the Docker Engine API version every call names. 1.44 is
// Docker Engine 25, the oldest the Docker edition supports.
const APIVersion = "1.44"

// DefaultSocket is where the Docker daemon listens on Linux and macOS.
const DefaultSocket = "/var/run/docker.sock"

// Defaults for deadlines.
const (
	DefaultTimeout     = 30 * time.Second
	DefaultPullTimeout = 20 * time.Minute
	// maxJSON caps any JSON answer the client reads.
	maxJSON = 8 << 20
	// maxError caps an error answer.
	maxError = 64 << 10
)

// ErrNotFound is a 404 from the daemon: the object does not exist.
var ErrNotFound = errors.New("not found")

// ErrNotManaged is an object that exists but does not carry Hatchyard's
// label, so the client will not touch it.
var ErrNotManaged = errors.New("not made by Hatchyard")

// APIError is an error answer from the daemon.
type APIError struct {
	Op      string
	Status  int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("docker %s: %s (HTTP %d)", e.Op, e.Message, e.Status)
}

// Is makes a 404 match ErrNotFound.
func (e *APIError) Is(target error) bool {
	return target == ErrNotFound && e.Status == http.StatusNotFound
}

// Client talks to one Docker daemon.
type Client struct {
	hc   *http.Client
	base string
	// dial opens a raw connection to the daemon, for the one call that
	// takes over the connection: an exec's stdin and output (exec.go).
	dial func(ctx context.Context) (net.Conn, error)
	// Timeout is the deadline of a call whose context has none.
	Timeout time.Duration
	// PullTimeout is the deadline of an image pull whose context has none.
	PullTimeout time.Duration
}

// New is a client for the daemon at socket, a unix socket path such as
// DefaultSocket (a "unix://" prefix is allowed). Windows named pipes are
// not supported: the runner always runs in a Linux container, where the
// socket is mounted.
func New(socket string) (*Client, error) {
	if socket == "" {
		socket = DefaultSocket
	}
	if strings.HasPrefix(socket, "npipe:") || strings.HasPrefix(socket, `\\.\pipe\`) {
		return nil, fmt.Errorf("the Docker daemon at %s is a Windows named pipe, which Hatchyard does not support; the runner runs in a Linux container with %s mounted", socket, DefaultSocket)
	}
	socket = strings.TrimPrefix(socket, "unix://")
	if strings.Contains(socket, "://") {
		return nil, fmt.Errorf("the Docker daemon address %q is not a unix socket path", socket)
	}
	dial := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx)
		},
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: 0, // the call's context bounds it
		DisableCompression:    true,
	}
	// The host part is never resolved: every request is dialled to the socket.
	c := newHTTP("http://docker", &http.Client{Transport: tr})
	c.dial = dial
	return c, nil
}

// newHTTP is a client for a daemon at base, an http URL. Tests use it with
// an httptest server.
func newHTTP(base string, hc *http.Client) *Client {
	c := &Client{hc: hc, base: strings.TrimSuffix(base, "/") + "/v" + APIVersion, Timeout: DefaultTimeout, PullTimeout: DefaultPullTimeout}
	if u, err := url.Parse(base); err == nil {
		c.dial = func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", u.Host)
		}
	}
	return c
}

// idRe is an object id or name Hatchyard passes in a URL path.
var idRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$`)

func checkID(what, id string) error {
	if !idRe.MatchString(id) {
		return fmt.Errorf("%q is not a %s name or id", id, what)
	}
	return nil
}

// withDeadline gives ctx the client's default deadline when it has none.
func (c *Client) withDeadline(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

// request sends one call and returns the answer, which the caller closes.
// An error answer is returned as *APIError.
func (c *Client) request(ctx context.Context, op, method, path string, q url.Values, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("docker %s: %w", op, err)
		}
		rd = bytes.NewReader(b)
	}
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, fmt.Errorf("docker %s: %w", op, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker %s: could not reach the Docker daemon: %w", op, err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxError))
		var m struct {
			Message string `json:"message"`
		}
		msg := strings.TrimSpace(string(b))
		if json.Unmarshal(b, &m) == nil && m.Message != "" {
			msg = m.Message
		}
		return nil, &APIError{Op: op, Status: resp.StatusCode, Message: msg}
	}
	return resp, nil
}

// call sends one call with the default deadline and decodes the answer
// into out, when out is not nil.
func (c *Client) call(ctx context.Context, op, method, path string, q url.Values, body, out any) error {
	ctx, cancel := c.withDeadline(ctx, c.Timeout)
	defer cancel()
	resp, err := c.request(ctx, op, method, path, q, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxJSON))
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSON)).Decode(out); err != nil {
		return fmt.Errorf("docker %s: could not read the answer: %w", op, err)
	}
	return nil
}

// labelFilter is the filters query that matches managed objects with the
// given labels too.
func labelFilter(labels map[string]string) (string, error) {
	f := []string{managedLabel + "=" + managedValue}
	for k, v := range labels {
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, '\x00') {
			return "", fmt.Errorf("%q is not a label filter", k)
		}
		if k == managedLabel {
			continue
		}
		f = append(f, k+"="+v)
	}
	b, err := json.Marshal(map[string][]string{"label": f})
	return string(b), err
}

// hasLabels reports whether have carries the managed label and every
// label in want.
func hasLabels(have, want map[string]string) bool {
	if have[managedLabel] != managedValue {
		return false
	}
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

// Version is the daemon's version.
type Version struct {
	Version       string `json:"Version"`
	APIVersion    string `json:"ApiVersion"`
	MinAPIVersion string `json:"MinAPIVersion"`
	Os            string `json:"Os"`
	Arch          string `json:"Arch"`
	KernelVersion string `json:"KernelVersion"`
}

// Ping checks the daemon answers.
func (c *Client) Ping(ctx context.Context) error {
	return c.call(ctx, "ping", http.MethodGet, "/_ping", nil, nil, nil)
}

// Version reads the daemon's version, and refuses a daemon older than
// APIVersion with a message that says what to do.
func (c *Client) Version(ctx context.Context) (Version, error) {
	var v Version
	if err := c.call(ctx, "version", http.MethodGet, "/version", nil, nil, &v); err != nil {
		return v, err
	}
	if !versionAtLeast(v.APIVersion, APIVersion) {
		return v, fmt.Errorf("this Docker (Engine %s, API %s) is too old; Hatchyard needs Docker Engine 25 or newer (API %s): upgrade Docker and start Hatchyard again", v.Version, v.APIVersion, APIVersion)
	}
	return v, nil
}

// versionAtLeast compares two "major.minor" API versions.
func versionAtLeast(have, want string) bool {
	parse := func(s string) (int, int, bool) {
		a, b, ok := strings.Cut(s, ".")
		if !ok {
			return 0, 0, false
		}
		x, err1 := strconv.Atoi(a)
		y, err2 := strconv.Atoi(b)
		return x, y, err1 == nil && err2 == nil
	}
	h1, h2, ok1 := parse(have)
	w1, w2, ok2 := parse(want)
	if !ok1 || !ok2 {
		return false
	}
	return h1 > w1 || h1 == w1 && h2 >= w2
}
