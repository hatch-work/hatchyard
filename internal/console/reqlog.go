package console

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/obs"
)

// requestIDHeader names a request's id on the way in, on the answer and on
// every call the console makes to a gateway while serving it.
const requestIDHeader = "X-Request-ID"

type requestIDKey struct{}

// newRequestID is 8 random bytes as 16 lower-case hex characters.
func newRequestID() string {
	b := make([]byte, 8)
	rand.Read(b) // crypto/rand.Read never returns an error
	return hex.EncodeToString(b)
}

// validRequestID says whether id may be reused from an incoming request:
// exactly 16 lower-case hex characters. Anything else is replaced, so a
// client cannot put text of its choosing into the log.
func validRequestID(id string) bool {
	return isLowerHexN(id, 16)
}

func isLowerHexN(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// withRequestID returns a context that carries id, both for requestIDOf and
// as the request_id of every log line written with it.
func withRequestID(ctx context.Context, id string) context.Context {
	ctx = context.WithValue(ctx, requestIDKey{}, id)
	return obs.WithAttrs(ctx, slog.String("request_id", id))
}

// requestIDOf is the id of the request ctx belongs to, or "".
func requestIDOf(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// logFrom is the console's logger bound to ctx: every line it writes carries
// the request's trace_id and request_id, and the account_id, team_id and
// install_id once they are known. Only ids are ever added, never emails.
// s.log.XxxContext(ctx, ...) writes the same lines.
func (s *Server) logFrom(ctx context.Context) *slog.Logger {
	return slog.New(boundHandler{h: s.log.Handler(), ctx: ctx})
}

// boundHandler hands every record to h with the context it was made with.
type boundHandler struct {
	h   slog.Handler
	ctx context.Context
}

func (b boundHandler) Enabled(_ context.Context, l slog.Level) bool {
	return b.h.Enabled(b.ctx, l)
}

func (b boundHandler) Handle(_ context.Context, r slog.Record) error {
	return b.h.Handle(b.ctx, r)
}

func (b boundHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return boundHandler{h: b.h.WithAttrs(attrs), ctx: b.ctx}
}

func (b boundHandler) WithGroup(name string) slog.Handler {
	return boundHandler{h: b.h.WithGroup(name), ctx: b.ctx}
}

// accessLog writes one line per request once it is answered: method, route,
// status, duration, bytes, and (from the context) the trace and request ids.
// A 5xx is a Warn; the handler that failed has logged why. quietPath lists
// what is not logged.
func (s *Server) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if quietPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		lw, ok := w.(*logWriter)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		defer func() {
			// A request cut off after a panic (recovery) is logged too,
			// then the panic goes on to drop the connection.
			v := recover()
			s.logAccess(lw, r, start)
			if v != nil {
				panic(v)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// quietPath says whether a path is left out of the access log: the health
// check and the files every page loads are many and say nothing.
func quietPath(p string) bool {
	if p == "/healthz" || strings.HasPrefix(p, "/favicon.") {
		return true
	}
	for _, prefix := range []string{"/static/", "/marketplace/assets/", "/avatars/"} {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

// logAccess writes the access line for the request lw answered.
func (s *Server) logAccess(lw *logWriter, r *http.Request, start time.Time) {
	status := lw.status
	switch {
	case lw.aborted:
		status = http.StatusInternalServerError
	case status == 0:
		status = http.StatusOK
	}
	level := slog.LevelInfo
	if status >= 500 {
		level = slog.LevelWarn
	}
	s.log.Log(lw.ctx, level, "request",
		"method", r.Method,
		"path", lw.routePath(r),
		"status", status,
		"duration_ms", time.Since(start).Milliseconds(),
		"bytes", lw.bytes)
}

// errText is err's text for a log line, email and IP addresses hidden: a
// gateway's error can quote its address or a person's email.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return obs.HidePII(err.Error())
}

// routePath is what the access log names a request by: the pattern of the
// route that served it (so /invite/{token} hides the token and ids do not
// spread the log), or, for a request no route took, its path without the
// query string.
func (lw *logWriter) routePath(r *http.Request) string {
	if p := lw.pattern; p != "" {
		if _, path, ok := strings.Cut(p, " "); ok {
			return path
		}
		return p
	}
	return loggablePath(r.URL.Path)
}

// requestIDTransport sends the request id of a call's context, when it has
// one, as X-Request-ID, so the gateway's log lines for the call carry it.
type requestIDTransport struct {
	base http.RoundTripper
}

func (t requestIDTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if id := requestIDOf(r.Context()); id != "" && r.Header.Get(requestIDHeader) == "" {
		r = r.Clone(r.Context())
		r.Header.Set(requestIDHeader, id)
	}
	return t.base.RoundTrip(r)
}

// withRequestIDHeader is rt that also sends the request id; rt is returned
// as it is when it already does.
func withRequestIDHeader(rt http.RoundTripper) http.RoundTripper {
	if _, ok := rt.(requestIDTransport); ok {
		return rt
	}
	if rt == nil {
		rt = http.DefaultTransport
	}
	return requestIDTransport{base: rt}
}

// requestIDClient is a copy of c whose calls send the request id.
func requestIDClient(c *http.Client) *http.Client {
	cp := *c
	cp.Transport = withRequestIDHeader(c.Transport)
	return &cp
}
