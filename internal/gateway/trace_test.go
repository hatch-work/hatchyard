package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/obs"
)

const goodTrace = "4bf92f3577b34da6a3ce929d0e0e4736"

func TestHealthzHasTraceID(t *testing.T) {
	g := newTestGateway(t)
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	id := rec.Header().Get("X-Trace-Id")
	if _, ok := obs.ParseTraceparent("00-" + id + "-00f067aa0ba902b7-01"); !ok {
		t.Fatalf("X-Trace-Id = %q, want 32 lowercase hex digits", id)
	}
}

func TestHandlerContinuesValidTraceparent(t *testing.T) {
	g := newTestGateway(t)
	req := httptest.NewRequest("GET", "/healthz", nil)
	req.Header.Set("traceparent", "00-"+goodTrace+"-00f067aa0ba902b7-01")
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if got := rec.Header().Get("X-Trace-Id"); got != goodTrace {
		t.Fatalf("X-Trace-Id = %q, want %q", got, goodTrace)
	}
}

func TestHandlerNeverEchoesBadTraceparent(t *testing.T) {
	g := newTestGateway(t)
	for _, bad := range []string{
		"00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01",
		"00-00000000000000000000000000000000-00f067aa0ba902b7-01",
		"garbage",
		"00-" + goodTrace + "-00f067aa0ba902b7-01" + repeat("-a", 5000),
	} {
		req := httptest.NewRequest("GET", "/healthz", nil)
		req.Header.Set("traceparent", bad)
		rec := httptest.NewRecorder()
		g.Handler().ServeHTTP(rec, req)
		got := rec.Header().Get("X-Trace-Id")
		if got == "" || got == goodTrace || len(got) != 32 {
			t.Fatalf("traceparent %.40q: X-Trace-Id = %q, want a fresh 32-digit ID", bad, got)
		}
	}
}

func repeat(s string, n int) string {
	b := make([]byte, 0, len(s)*n)
	for i := 0; i < n; i++ {
		b = append(b, s...)
	}
	return string(b)
}

func queueBundle(t *testing.T, g *Gateway, ctx context.Context) InstallRequest {
	t.Helper()
	r, err := g.QueueInstall(ctx, "k", InstallInput{Action: "add", Bundle: "gitea"})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestQueuedInstallKeepsTraceID(t *testing.T) {
	g := newTestGateway(t)
	r := queueBundle(t, g, obs.WithTrace(context.Background(), goodTrace))
	if r.TraceID != goodTrace {
		t.Fatalf("returned TraceID = %q, want %q", r.TraceID, goodTrace)
	}
	list, err := g.ListInstalls(context.Background(), 10)
	if err != nil || len(list) != 1 || list[0].TraceID != goodTrace {
		t.Fatalf("stored = %+v, %v; want trace %q", list, err, goodTrace)
	}
}

func TestQueuedInstallWithoutTraceHasNone(t *testing.T) {
	g := newTestGateway(t)
	if r := queueBundle(t, g, context.Background()); r.TraceID != "" {
		t.Fatalf("TraceID = %q, want empty", r.TraceID)
	}
}

func TestQueuedInstallOverHTTPGetsFreshTrace(t *testing.T) {
	// The middleware's ID reaches the request's context, so a request
	// handler that queues an install stores it.
	var seen string
	h := trace(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = obs.TraceID(r.Context()) }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if seen == "" || seen != rec.Header().Get("X-Trace-Id") {
		t.Fatalf("context trace %q, header %q", seen, rec.Header().Get("X-Trace-Id"))
	}
}

// A panic becomes a plain 500 and one Error line with the path and trace ID,
// and nothing of the request (query, caller address, panic value) is echoed
// or logged.
func TestRecoveryLogsOneErrorAndEchoesNothing(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	var out bytes.Buffer
	_, shutdown := obs.Setup(obs.Options{Component: "gateway", Version: "test", Format: "json", Out: &out})
	t.Cleanup(shutdown)

	const secret = "panic-value-do-not-show"
	h := trace(recovery(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(secret) })))
	req := httptest.NewRequest("GET", "/api/boom?token=query-value-do-not-show", nil)
	req.RemoteAddr = "198.51.100.23:40000"
	req.Header.Set("traceparent", "00-"+goodTrace+"-00f067aa0ba902b7-01")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500", rec.Code)
	}
	for _, leak := range []string{secret, "query-value", "198.51.100.23", "/api/boom"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Fatalf("the answer echoes %q: %q", leak, rec.Body.String())
		}
	}
	var errs []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("log line is not JSON: %q", l)
		}
		if m["level"] == "ERROR" {
			errs = append(errs, m)
		}
	}
	if len(errs) != 1 || errs[0]["path"] != "/api/boom" || errs[0]["trace_id"] != goodTrace {
		t.Fatalf("error lines: %v", errs)
	}
	for _, leak := range []string{secret, "query-value", "198.51.100.23"} {
		if strings.Contains(out.String(), leak) {
			t.Fatalf("the log holds %q: %s", leak, out.String())
		}
	}
}

// Handler wraps its routes in recovery.
func TestHandlerRecoversPanics(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	g := newTestGateway(t)
	operator, _, err := g.CreateKey(context.Background(), "ops", []string{OperatorGrant})
	if err != nil {
		t.Fatal(err)
	}
	g.api = http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })
	req := httptest.NewRequest("GET", "/api/anything", nil)
	req.Header.Set("Authorization", "Bearer "+operator)
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError || rec.Header().Get("X-Trace-Id") == "" {
		t.Fatalf("status %d, X-Trace-Id %q; want 500 with a trace ID", rec.Code, rec.Header().Get("X-Trace-Id"))
	}
}
