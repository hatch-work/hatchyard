package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hatch-work/hatchyard/internal/obs"
)

const goodRequestID = "0123456789abcdef"

// captureLogs makes obs the slog default for the test, writing JSON lines
// into the returned buffer, and puts the old default back after.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	var out bytes.Buffer
	_, shutdown := obs.Setup(obs.Options{Component: "gateway", Version: "test", Format: "json", Out: &out})
	t.Cleanup(shutdown)
	return &out
}

// logLines parses the JSON lines in out.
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

// lineWith returns the first line whose msg is msg, or fails.
func lineWith(t *testing.T, out *bytes.Buffer, msg string) map[string]any {
	t.Helper()
	for _, m := range logLines(t, out) {
		if m["msg"] == msg {
			return m
		}
	}
	t.Fatalf("no line %q in:\n%s", msg, out.String())
	return nil
}

func TestRequestIDAcceptedEchoedOrMade(t *testing.T) {
	g := newTestGateway(t)
	get := func(header string) string {
		req := httptest.NewRequest("GET", "/healthz", nil)
		if header != "" {
			req.Header.Set("X-Request-ID", header)
		}
		rec := httptest.NewRecorder()
		g.Handler().ServeHTTP(rec, req)
		return rec.Header().Get("X-Request-ID")
	}
	if got := get(goodRequestID); got != goodRequestID {
		t.Fatalf("a valid X-Request-ID came back as %q", got)
	}
	made := get("")
	if !obs.ValidRequestID(made) {
		t.Fatalf("no X-Request-ID sent: got %q, want 16 lower-case hex digits", made)
	}
	if again := get(""); again == made {
		t.Fatalf("two requests got the same new ID %q", made)
	}
	for _, bad := range []string{
		strings.ToUpper("0123456789abcdef"),
		"0123456789abcde",
		"0123456789abcdef0",
		"0123456789abcdeg",
		goodRequestID + "\r\nX-Evil: 1",
		"4bf92f3577b34da6a3ce929d0e0e4736",
	} {
		got := get(bad)
		if got == bad || !obs.ValidRequestID(got) {
			t.Fatalf("X-Request-ID %q: answered %q, want a fresh valid ID", bad, got)
		}
	}
}

// The ID rides the context: the handler sees it, and every line it logs
// carries it.
func TestRequestIDReachesHandlerAndLogLines(t *testing.T) {
	out := captureLogs(t)
	g := newTestGateway(t)
	var seen string
	g.SetBuildHook(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = obs.RequestID(r.Context())
		slog.InfoContext(r.Context(), "hook seen")
		w.WriteHeader(http.StatusAccepted)
	}))
	req := httptest.NewRequest("POST", "/hooks/builds/yard/site", nil)
	req.Header.Set("X-Request-ID", goodRequestID)
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if seen != goodRequestID || rec.Header().Get("X-Request-ID") != goodRequestID {
		t.Fatalf("handler saw %q, answer header %q", seen, rec.Header().Get("X-Request-ID"))
	}
	if m := lineWith(t, out, "hook seen"); m["request_id"] != goodRequestID {
		t.Fatalf("line without the request ID: %v", m)
	}
}

// A panic in a handler: a plain 500, and one Error line with the stack
// and the request ID. The gateway keeps serving.
func TestRecoveryLogsStackAndRequestID(t *testing.T) {
	out := captureLogs(t)
	g := newTestGateway(t)
	g.SetBuildHook(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		_ = path[len(path)+1] // out of range: a runtime panic
	}))
	h := g.Handler()
	req := httptest.NewRequest("POST", "/hooks/builds/yard/site", nil)
	req.Header.Set("X-Request-ID", goodRequestID)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError || rec.Header().Get("X-Request-ID") != goodRequestID {
		t.Fatalf("status %d, X-Request-ID %q", rec.Code, rec.Header().Get("X-Request-ID"))
	}
	m := lineWith(t, out, "a request failed unexpectedly")
	if m["level"] != "ERROR" || m["request_id"] != goodRequestID || m["kind"] != "panic" ||
		!strings.Contains(m["stack"].(string), "goroutine") || !strings.Contains(m["stack"].(string), "gateway.recovery") {
		t.Fatalf("panic line: %v", m)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("after the panic /healthz answers %d", rec.Code)
	}
}

// doWithID is apiHarness.do with an X-Request-ID; it returns the status,
// the body and the answer's X-Request-ID.
func doWithID(t *testing.T, h apiHarness, key, method, path, id string, body any) (int, string, string) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	req, _ := http.NewRequest(method, h.srv.URL+path, &buf)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	if id != "" {
		req.Header.Set("X-Request-ID", id)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := readAll(resp)
	return resp.StatusCode, raw, resp.Header.Get("X-Request-ID")
}

// An install request keeps the request ID of the request that queued it;
// the agent gets it with the request, and when the agent reports the
// request failed (sending the same ID), the gateway logs one Error line
// with everything about it, the message scrubbed.
func TestRequestIDCarriedIntoInstallRequestAndItsFailure(t *testing.T) {
	out := captureLogs(t)
	h := newAppsHarness(t)
	id := h.createApp(t, "third", "uptime-kuma")
	h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", map[string]any{"state": "failed"})

	code, raw, echoed := doWithID(t, h.apiHarness, h.operator, "POST", "/api/installs", goodRequestID, map[string]any{"kind": "recipe", "action": "remove", "app": id})
	var queued InstallRequest
	json.Unmarshal([]byte(raw), &queued)
	if code != http.StatusCreated || echoed != goodRequestID || queued.RequestID != goodRequestID {
		t.Fatalf("queue: %d %s (X-Request-ID %q)", code, raw, echoed)
	}
	// The agent's next request carries it.
	_, raw, _ = doWithID(t, h.apiHarness, h.operator, "GET", "/api/installs/next", "", nil)
	var next InstallRequest
	json.Unmarshal([]byte(raw), &next)
	if next.ID != queued.ID || next.RequestID != goodRequestID {
		t.Fatalf("next: %s", raw)
	}
	const token = "ghp_0123456789abcdefABCDEF0123456789abcd"
	code, raw, _ = doWithID(t, h.apiHarness, h.operator, "PATCH", "/api/installs/"+queued.ID, goodRequestID,
		map[string]any{"state": "failed", "message": "the namespace could not be deleted (token " + token + ")"})
	if code != http.StatusOK {
		t.Fatalf("report: %d %s", code, raw)
	}
	m := lineWith(t, out, "an install request failed")
	want := map[string]any{
		"level": "ERROR", "kind": "remove", "app": id, "app_name": "third", "recipe": queued.Recipe,
		"install": h.g.InstallID(), "install_request": queued.ID, "request_id": goodRequestID,
	}
	for k, v := range want {
		if m[k] != v {
			t.Fatalf("%s = %v, want %v; line %v", k, m[k], v, m)
		}
	}
	errText, _ := m["err"].(string)
	if !strings.Contains(errText, "could not be deleted") || strings.Contains(out.String(), token) {
		t.Fatalf("err %q; the log must hold the reason and not the token", errText)
	}
	if !strings.HasPrefix(queued.Recipe, "uptime-kuma@") {
		t.Fatalf("recipe %q", queued.Recipe)
	}
}

// requestIDTransport sends a key and a fixed X-Request-ID.
type requestIDTransport struct{ key, id string }

func (rt requestIDTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+rt.key)
	r.Header.Set("X-Request-ID", rt.id)
	return http.DefaultTransport.RoundTrip(r)
}

// A tool call sees the request ID, so the tools it calls get it; a failed
// call is logged with what it was.
func TestToolCallCarriesRequestIDAndLogsItsFailure(t *testing.T) {
	out := captureLogs(t)
	g := newTestGateway(t)
	ctx := context.Background()
	var seen string
	b := fakeBundle()
	b.Tools = append(b.Tools,
		Tool{Name: "fake.seen", Description: "sees", InputSchema: json.RawMessage(`{"type":"object"}`),
			Handler: func(h HandlerContext, _ json.RawMessage) (json.RawMessage, error) {
				seen = obs.RequestID(ctxOf(h))
				return json.RawMessage(`{}`), nil
			}},
		Tool{Name: "fake.fail", Description: "fails", InputSchema: json.RawMessage(`{"type":"object"}`),
			Handler: func(HandlerContext, json.RawMessage) (json.RawMessage, error) {
				return nil, &UpstreamError{Status: 503, Body: "the upstream is down"}
			}})
	b.Scopes["read"] = append(b.Scopes["read"], "fake.seen", "fake.fail")
	if err := g.RegisterBundle(ctx, b); err != nil {
		t.Fatal(err)
	}
	key, _, err := g.CreateKey(ctx, "claude", []string{"fake:read"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: requestIDTransport{key, goodRequestID}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fake.seen", Arguments: map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	if seen != goodRequestID {
		t.Fatalf("the tool saw request ID %q", seen)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fake.fail", Arguments: map[string]any{}})
	if err != nil || !res.IsError {
		t.Fatalf("fake.fail: %v %v", res, err)
	}
	m := lineWith(t, out, "a tool call failed")
	if m["level"] != "ERROR" || m["request_id"] != goodRequestID || m["kind"] != "tool_call" || m["tool"] != "fake.fail" ||
		m["bundle"] != "fake" || m["caller"] != "claude" || m["install"] != g.InstallID() || !strings.Contains(m["err"].(string), "upstream is down") {
		t.Fatalf("tool failure line: %v", m)
	}
}
