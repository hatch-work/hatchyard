package console

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/obs"
)

var traceIDPat = regexp.MustCompile(`^[0-9a-f]{32}$`)

// newObsEnv is newEnv with the console logging through obs, as it does in
// production: JSON lines into the returned buffer, Error records in
// obs.Recent().
func newObsEnv(t *testing.T, adminEmail string) (*testEnv, *bytes.Buffer) {
	t.Helper()
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	var out bytes.Buffer
	logger, shutdown := obs.Setup(obs.Options{Component: "console", Version: "test", Format: "json", Out: &out})
	t.Cleanup(shutdown)
	e := newEnv(t, adminEmail)
	e.srv.log = logger
	e.h = e.srv.Handler()
	return e, &out
}

// logLines decodes the JSON log lines in out.
func logLines(t *testing.T, out *bytes.Buffer) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if l == "" {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("log line is not JSON: %q", l)
		}
		lines = append(lines, m)
	}
	return lines
}

func linesAt(lines []map[string]any, level string) []map[string]any {
	var out []map[string]any
	for _, l := range lines {
		if l["level"] == level {
			out = append(out, l)
		}
	}
	return out
}

// withoutAccess drops the access log's lines.
func withoutAccess(lines []map[string]any) []map[string]any {
	var out []map[string]any
	for _, l := range lines {
		if l["msg"] != "request" {
			out = append(out, l)
		}
	}
	return out
}

func serve(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// Every response, a page, a missing page or a redirect from another address,
// carries a trace ID.
func TestEveryResponseHasTraceID(t *testing.T) {
	e := newEnv(t, "")
	seen := map[string]bool{}
	for _, target := range []string{testPublicURL + "/", testPublicURL + "/no-such-page", testPublicURL + "/signin", "http://old.example.com/signin"} {
		rec := serve(e.h, httptest.NewRequest("GET", target, nil))
		id := rec.Header().Get("X-Trace-Id")
		if !traceIDPat.MatchString(id) {
			t.Fatalf("%s (status %d): X-Trace-Id = %q", target, rec.Code, id)
		}
		if seen[id] {
			t.Fatalf("%s: trace ID %s was used twice", target, id)
		}
		seen[id] = true
	}
}

// A valid incoming traceparent is continued; anything else starts a fresh
// trace and is never echoed.
func TestIncomingTraceparent(t *testing.T) {
	e := newEnv(t, "")
	const id = "4bf92f3577b34da6a3ce929d0e0e4736"
	req := httptest.NewRequest("GET", testPublicURL+"/", nil)
	req.Header.Set("traceparent", "00-"+id+"-00f067aa0ba902b7-01")
	if got := serve(e.h, req).Header().Get("X-Trace-Id"); got != id {
		t.Fatalf("X-Trace-Id = %q, want the incoming %s", got, id)
	}
	for _, bad := range []string{
		"00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01",
		"00-00000000000000000000000000000000-00f067aa0ba902b7-01",
		"00-" + id + "-00f067aa0ba902b7",
		"00-" + id + "-00f067aa0ba902b7-01" + strings.Repeat("x", 10<<10),
		"garbage",
	} {
		req := httptest.NewRequest("GET", testPublicURL+"/", nil)
		req.Header.Set("traceparent", bad)
		got := serve(e.h, req).Header().Get("X-Trace-Id")
		if !traceIDPat.MatchString(got) || got == id || strings.Contains(strings.ToLower(bad), got) {
			t.Fatalf("traceparent %.60q: X-Trace-Id = %q, want a fresh ID", bad, got)
		}
	}
}

// A panic is a plain 500 and one Error record naming the path and the trace
// ID, without the panic's value.
func TestPanicLogsOneErrorWithPathAndTrace(t *testing.T) {
	e, out := newObsEnv(t, "")
	const secret = "the-panic-holds-hunter2-a-secret"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /boom", func(w http.ResponseWriter, r *http.Request) { panic(secret) })
	before := len(obs.Recent())
	rec := serve(e.srv.wrap(mux), httptest.NewRequest("GET", testPublicURL+"/boom", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d", rec.Code)
	}
	recs := obs.Recent()
	if len(recs)-before != 1 {
		t.Fatalf("Error records = %d, want 1: %+v", len(recs)-before, recs)
	}
	r := recs[0]
	if r.TraceID != rec.Header().Get("X-Trace-Id") || r.TraceID == "" {
		t.Fatalf("record trace %q, response %q", r.TraceID, rec.Header().Get("X-Trace-Id"))
	}
	if r.Attrs["path"] != "/boom" {
		t.Fatalf("record attrs %v, want path /boom", r.Attrs)
	}
	if strings.Contains(out.String(), "hunter2") || strings.Contains(r.Message, "hunter2") {
		t.Fatalf("the panic value reached the log: %s", out.String())
	}
	for _, v := range r.Attrs {
		if strings.Contains(v, "hunter2") {
			t.Fatalf("the panic value reached the record: %v", r.Attrs)
		}
	}
}

// A refused form says why in one Warn line: the wrong origin (with both
// origins, which are public), a form that could not be read, or a wrong CSRF
// token. A wrong origin is how a console still set to its old address
// refuses every sign-in on a new one.
func TestRefusedFormLogsWhy(t *testing.T) {
	e, out := newObsEnv(t, "")
	b := e.browser("192.0.2.40")
	tok := b.csrf("/signin")
	cases := []struct {
		reason string
		req    func() *http.Request
	}{
		{"origin", func() *http.Request {
			r := httptest.NewRequest("POST", testPublicURL+"/signin", strings.NewReader(url.Values{"csrf": {tok}}.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Origin", "https://new.example.com")
			r.AddCookie(&http.Cookie{Name: csrfCookie, Value: tok})
			return r
		}},
		{"form", func() *http.Request {
			r := httptest.NewRequest("POST", testPublicURL+"/signin", strings.NewReader("csrf=%zz"))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.AddCookie(&http.Cookie{Name: csrfCookie, Value: tok})
			return r
		}},
		{"csrf", func() *http.Request {
			r := httptest.NewRequest("POST", testPublicURL+"/signin", strings.NewReader(url.Values{"csrf": {"wrong"}}.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.AddCookie(&http.Cookie{Name: csrfCookie, Value: tok})
			return r
		}},
	}
	for _, c := range cases {
		out.Reset()
		rec := serve(e.h, c.req())
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s: status %d", c.reason, rec.Code)
		}
		warns := linesAt(logLines(t, out), "WARN")
		if len(warns) != 1 {
			t.Fatalf("%s: Warn lines = %d: %s", c.reason, len(warns), out.String())
		}
		w := warns[0]
		if w["reason"] != c.reason || w["path"] != "/signin" || w["trace_id"] != rec.Header().Get("X-Trace-Id") {
			t.Fatalf("%s: line %v", c.reason, w)
		}
		if c.reason == "origin" && (w["origin"] != "https://new.example.com" || w["expected_origin"] != testPublicURL) {
			t.Fatalf("origin line does not name both origins: %v", w)
		}
		if strings.Contains(out.String(), tok) {
			t.Fatalf("%s: the CSRF token reached the log", c.reason)
		}
	}
}

// A signed-in request's log lines carry the account's ID, never its email.
func TestSignedInLinesCarryAccountID(t *testing.T) {
	e, out := newObsEnv(t, "")
	id := e.addAccount("owner@example.com", "a long password 1", false)
	b := e.browser("192.0.2.41")
	b.mustSignIn("owner@example.com", "a long password 1")
	out.Reset()
	if rec := b.do("POST", "/signout", url.Values{"csrf": {"wrong"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("status %d", rec.Code)
	}
	warns := linesAt(logLines(t, out), "WARN")
	if len(warns) != 1 || warns[0]["account_id"] != float64(id) {
		t.Fatalf("want one Warn line with account_id %d: %s", id, out.String())
	}
	if strings.Contains(out.String(), "owner@example.com") {
		t.Fatalf("the account's email reached the log: %s", out.String())
	}
}

// A page for a gateway that did not answer (502, 504) is logged at Warn: it
// is about that gateway. Any other 5xx is ours and logged at Error, which
// reaches Sentry. Each line has the trace ID and says why.
func TestServerErrorPageLogsError(t *testing.T) {
	e, out := newObsEnv(t, "")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /bad-gateway", func(w http.ResponseWriter, r *http.Request) {
		e.srv.message(w, http.StatusBadGateway, "The stack cannot be reached", "The gateway did not answer.")
	})
	mux.HandleFunc("GET /gateway-timeout", func(w http.ResponseWriter, r *http.Request) {
		e.srv.message(w, http.StatusGatewayTimeout, "The stack did not answer", "The gateway took too long.")
	})
	mux.HandleFunc("GET /ours", func(w http.ResponseWriter, r *http.Request) {
		e.srv.message(w, http.StatusInternalServerError, "Something went wrong", "The database could not be read.")
	})
	mux.HandleFunc("GET /missing", func(w http.ResponseWriter, r *http.Request) {
		e.srv.message(w, http.StatusNotFound, "Page not found", "There is no page at this address.")
	})
	h := e.srv.wrap(mux)
	for _, c := range []struct {
		path, level, why string
		status           int
	}{
		{"/bad-gateway", "WARN", "The gateway did not answer.", http.StatusBadGateway},
		{"/gateway-timeout", "WARN", "The gateway took too long.", http.StatusGatewayTimeout},
		{"/ours", "ERROR", "The database could not be read.", http.StatusInternalServerError},
	} {
		out.Reset()
		rec := serve(h, httptest.NewRequest("GET", testPublicURL+c.path, nil))
		if rec.Code != c.status {
			t.Fatalf("%s: status %d", c.path, rec.Code)
		}
		lines := withoutAccess(logLines(t, out))
		got := linesAt(lines, c.level)
		if len(got) != 1 || got[0]["status"] != float64(c.status) || got[0]["trace_id"] != rec.Header().Get("X-Trace-Id") || got[0]["detail"] != c.why {
			t.Fatalf("%s: want one %s line with status %d, the trace ID and why: %s", c.path, c.level, c.status, out.String())
		}
		if c.level == "WARN" && len(linesAt(lines, "ERROR")) != 0 {
			t.Fatalf("%s: a gateway that did not answer logged an Error: %s", c.path, out.String())
		}
	}
	out.Reset()
	serve(h, httptest.NewRequest("GET", testPublicURL+"/missing", nil))
	if errs := linesAt(logLines(t, out), "ERROR"); len(errs) != 0 {
		t.Fatalf("a 404 logged an error: %s", out.String())
	}
}

// Without an obs logger, the plain text logger on Config.Log still hides
// secret-named attributes.
func TestFallbackLoggerRedacts(t *testing.T) {
	var buf bytes.Buffer
	l := consoleLogger(Config{Log: &buf})
	l.ErrorContext(context.Background(), "a call failed", "token", "hunter2-token-value")
	if strings.Contains(buf.String(), "hunter2") || !strings.Contains(buf.String(), "token=[hidden]") {
		t.Fatalf("log: %s", buf.String())
	}
	if !strings.Contains(buf.String(), "component=console") {
		t.Fatalf("log lacks the component: %s", buf.String())
	}
}

// The setup notice never names the admin's email.
func TestSetupNoticeHasNoEmail(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	if err := e.srv.PrepareSetup(); err != nil {
		t.Fatal(err)
	}
	if !setupLine.MatchString(e.log.String()) || strings.Contains(e.log.String(), "admin@example.test") {
		t.Fatalf("log: %s", e.log.String())
	}
}

// A long Origin header is cut to 200 bytes in the log.
func TestRefusedOriginIsCapped(t *testing.T) {
	e, out := newObsEnv(t, "")
	r := httptest.NewRequest("POST", testPublicURL+"/signin", strings.NewReader("csrf=x"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "https://"+strings.Repeat("x", 5000)+".example.com")
	if rec := serve(e.h, r); rec.Code != http.StatusForbidden {
		t.Fatalf("status %d", rec.Code)
	}
	warns := linesAt(logLines(t, out), "WARN")
	if len(warns) != 1 {
		t.Fatalf("Warn lines = %d", len(warns))
	}
	if o, _ := warns[0]["origin"].(string); len(o) != maxLoggedOrigin || !strings.HasPrefix(o, "https://xxx") {
		t.Fatalf("logged origin is %d bytes", len(o))
	}
}
