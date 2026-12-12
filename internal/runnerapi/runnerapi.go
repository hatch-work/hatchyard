// Package runnerapi is the runner's runtime socket (section 6.3 of
// docs/specs/2026-12-12-docker-edition.md): the reads and controls the
// gateway needs of apps on Docker, served by the runner on a unix socket in
// the run volume and called by standalone. The runner has no network, so
// this socket and the agent socket are its only ways in and out.
//
//	GET  /v1/apps/{id}/status          the app's state and containers (JSON)
//	GET  /v1/apps/{id}/logs?lines=N    the app container's last N lines
//	POST /v1/apps/{id}/{restart|stop|start}
//
// Only the peer the runner allows may call (AllowPeer: standalone's user,
// by the socket's peer credentials). Every app id is checked; nothing
// else of Docker is reachable through it.
package runnerapi

import (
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

	"github.com/hatch-work/hatchyard/internal/dockerapi"
	"github.com/hatch-work/hatchyard/internal/dockerruntime"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

// DefaultSocket is the runtime socket's path in standalone and the runner.
const DefaultSocket = "/run/hatchyard/runtime.sock"

// MaxLines caps a log read.
const MaxLines = 5000

var appIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Runtime is what the server serves: *dockerruntime.Runtime.
type Runtime interface {
	Status(ctx context.Context, appID string) (dockerruntime.Status, error)
	Logs(ctx context.Context, appID string, lines int) (string, error)
	Control(ctx context.Context, appID string, op dockerruntime.ControlOp) error
}

// Server serves Runtime on the runtime socket.
type Server struct {
	RT Runtime
	// AllowPeer says whether a connection may be served; nil allows none.
	AllowPeer func(net.Conn) bool
	// OnRefused, when set, is told of a refused connection.
	OnRefused func(error)
	// Blocked, when set and not "", is why no app may be started now (the
	// egress rules are not in place): start and restart are refused with
	// it. Stop is always allowed.
	Blocked func() string
}

// Handler is the API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/apps/{id}/status", func(w http.ResponseWriter, r *http.Request) {
		id, ok := appID(w, r)
		if !ok {
			return
		}
		st, err := s.RT.Status(r.Context(), id)
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(st)
	})
	mux.HandleFunc("GET /v1/apps/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		id, ok := appID(w, r)
		if !ok {
			return
		}
		n := 200
		if v := r.URL.Query().Get("lines"); v != "" {
			k, err := strconv.Atoi(v)
			if err != nil || k < 1 {
				http.Error(w, "lines must be a whole number from 1", http.StatusBadRequest)
				return
			}
			n = min(k, MaxLines)
		}
		out, err := s.RT.Logs(r.Context(), id, n)
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, out)
	})
	mux.HandleFunc("GET /v1/egress", func(w http.ResponseWriter, r *http.Request) {
		var out Egress
		if s.Blocked != nil {
			out.Blocked = s.Blocked()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("POST /v1/apps/{id}/{op}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := appID(w, r)
		if !ok {
			return
		}
		op := dockerruntime.ControlOp(r.PathValue("op"))
		switch op {
		case dockerruntime.Restart, dockerruntime.Stop, dockerruntime.Start:
		default:
			http.Error(w, "the operation is restart, stop or start", http.StatusNotFound)
			return
		}
		if op != dockerruntime.Stop && s.Blocked != nil {
			if why := s.Blocked(); why != "" {
				http.Error(w, why, http.StatusConflict)
				return
			}
		}
		if err := s.RT.Control(r.Context(), id, op); err != nil {
			fail(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

func appID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if !appIDRe.MatchString(id) {
		http.Error(w, "that is not an app id", http.StatusBadRequest)
		return "", false
	}
	return id, true
}

func fail(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	if errors.Is(err, dockerapi.ErrNotFound) {
		code = http.StatusNotFound
	}
	http.Error(w, err.Error(), code)
}

// Serve serves the API on ln, refusing every connection AllowPeer does
// not allow, until ctx ends.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: time.Minute}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	err := srv.Serve(&peerListener{Listener: ln, s: s})
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

type peerListener struct {
	net.Listener
	s *Server
}

func (l *peerListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.s.AllowPeer != nil && l.s.AllowPeer(c) {
			return c, nil
		}
		if l.s.OnRefused != nil {
			l.s.OnRefused(errors.New("a connection from a process that may not use the runtime socket was closed"))
		}
		c.Close()
	}
}

// Client calls the runtime socket.
type Client struct {
	hc *http.Client
}

// New is a client of the runtime socket at socket.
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
	return &Client{hc: &http.Client{Transport: tr, Timeout: 2 * time.Minute}}
}

func (c *Client) do(ctx context.Context, method, path string, q url.Values) ([]byte, error) {
	u := "http://runner" + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach the runner: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("%w: %s", dockerapi.ErrNotFound, strings.TrimSpace(string(b)))
	case resp.StatusCode >= 300:
		return nil, fmt.Errorf("the runner: %s", strings.TrimSpace(string(b)))
	}
	return b, nil
}

func checkID(id string) error {
	if !appIDRe.MatchString(id) {
		return fmt.Errorf("%q is not an app id", id)
	}
	return nil
}

// Status is the app's state on Docker.
func (c *Client) Status(ctx context.Context, appID string) (dockerruntime.Status, error) {
	var st dockerruntime.Status
	if err := checkID(appID); err != nil {
		return st, err
	}
	b, err := c.do(ctx, http.MethodGet, "/v1/apps/"+appID+"/status", nil)
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(b, &st)
}

// Logs is the app container's last lines.
func (c *Client) Logs(ctx context.Context, appID string, lines int) (string, error) {
	if err := checkID(appID); err != nil {
		return "", err
	}
	b, err := c.do(ctx, http.MethodGet, "/v1/apps/"+appID+"/logs", url.Values{"lines": {strconv.Itoa(min(max(lines, 1), MaxLines))}})
	return string(b), err
}

// Control restarts, stops or starts the app.
func (c *Client) Control(ctx context.Context, appID string, op dockerruntime.ControlOp) error {
	if err := checkID(appID); err != nil {
		return err
	}
	_, err := c.do(ctx, http.MethodPost, "/v1/apps/"+appID+"/"+string(op), nil)
	return err
}

// Egress is whether the runner's egress rules are in place.
type Egress struct {
	// Blocked is why the runner starts no apps now, or "".
	Blocked string `json:"blocked"`
}

// Egress asks the runner why it starts no apps now: "" when its egress
// rules are in place. It is the gateway's gateway.EgressSource.
func (c *Client) Egress(ctx context.Context) (string, error) {
	b, err := c.do(ctx, http.MethodGet, "/v1/egress", nil)
	if err != nil {
		return "", err
	}
	var e Egress
	if err := json.Unmarshal(b, &e); err != nil {
		return "", fmt.Errorf("the runner's answer is not readable: %v", err)
	}
	return e.Blocked, nil
}

// AppLogs is the gateway's app log source (gateway.SetAppLogs) on Docker:
// each app has one container, which stands for its pod.
type AppLogs struct{ C *Client }

// AppPods lists the app's container, when it is there.
func (a AppLogs) AppPods(ctx context.Context, _, appID, _ string) ([]gateway.AppPod, error) {
	st, err := a.C.Status(ctx, appID)
	if errors.Is(err, dockerapi.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []gateway.AppPod
	for _, c := range st.Containers {
		if c.Role == "app" {
			out = append(out, gateway.AppPod{Name: c.Name, Running: c.State == "running"})
		}
	}
	return out, nil
}

// PodLog reads the container's last lines. Following and the previous
// instance are not offered on Docker: the log is read once.
func (a AppLogs) PodLog(ctx context.Context, _, appID, pod string, o gateway.PodLogOptions) (io.ReadCloser, error) {
	if pod != "hy-"+appID {
		return nil, fmt.Errorf("%s is not app %s's container", pod, appID)
	}
	if o.Previous {
		return io.NopCloser(strings.NewReader("")), nil
	}
	n := o.Tail
	if n <= 0 {
		n = MaxLines
	}
	s, err := a.C.Logs(ctx, appID, n)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(strings.NewReader(s)), nil
}
