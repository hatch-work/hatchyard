package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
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
