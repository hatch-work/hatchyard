package gateway

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearerTransport struct{ key string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if b.key != "" {
		r.Header.Set("Authorization", "Bearer "+b.key)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func mcpSession(t *testing.T, url, key string) (*mcp.ClientSession, error) {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	transport := &mcp.StreamableClientTransport{Endpoint: url + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport{key}}}
	return client.Connect(context.Background(), transport, nil)
}

func serveTestGateway(t *testing.T) (*Gateway, *httptest.Server, string) {
	t.Helper()
	g := newTestGateway(t)
	ctx := context.Background()
	if err := g.RegisterBundle(ctx, fakeBundle()); err != nil {
		t.Fatal(err)
	}
	reader, _, err := g.CreateKey(ctx, "reader", []string{"fake:read"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)
	return g, srv, reader
}

func toolNames(res *mcp.ListToolsResult) string {
	var names []string
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	return strings.Join(names, ",")
}

func TestHealthzIsOpenAndSaysOnlyOK(t *testing.T) {
	_, srv, _ := serveTestGateway(t)
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := readAll(resp)
	if resp.StatusCode != 200 || strings.TrimSpace(body) != "ok" {
		t.Fatalf("healthz = %d %q", resp.StatusCode, body)
	}
}

func TestMCPRefusesWithoutAKeyAndAuditsIt(t *testing.T) {
	g, srv, _ := serveTestGateway(t)
	if _, err := mcpSession(t, srv.URL, ""); !isStatus(err, "Unauthorized") {
		t.Fatalf("no key: err = %v, want 401", err)
	}
	if _, err := mcpSession(t, srv.URL, "hy_nope"); !isStatus(err, "Unauthorized") {
		t.Fatalf("bad key: err = %v, want 401", err)
	}
	// Anonymous requests are sampled: one row per address per window.
	calls, _ := g.Calls(context.Background(), CallFilter{})
	if len(calls) != 1 || calls[0].Status != StatusUnauthenticated || calls[0].KeyName != "" {
		t.Fatalf("audit rows = %+v", calls)
	}
}

func TestMCPListsOnlyGrantedToolsAndCallsThem(t *testing.T) {
	g, srv, reader := serveTestGateway(t)
	ctx := context.Background()
	cs, err := mcpSession(t, srv.URL, reader)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := toolNames(list); got != "fake.echo" {
		t.Fatalf("reader sees %q", got)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fake.echo", Arguments: map[string]any{"hello": "world"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || len(res.Content) != 1 {
		t.Fatalf("echo result = %+v", res)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(text, `"hello":"world"`) {
		t.Fatalf("echo text = %q", text)
	}
	// A tool outside the grants is refused, as a tool error, and audited.
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "fake.upper", Arguments: map[string]any{"a": 1}})
	if err != nil {
		t.Fatalf("refusal must be a tool error, not a transport error: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "the key reader has no grant for fake.upper") {
		t.Fatalf("refused result = %+v", res)
	}
	res, _ = cs.CallTool(ctx, &mcp.CallToolParams{Name: "nope.tool", Arguments: map[string]any{}})
	if res == nil || !res.IsError {
		t.Fatalf("unknown tool result = %+v", res)
	}
	calls, _ := g.Calls(ctx, CallFilter{KeyName: "reader"})
	var statuses []string
	for _, c := range calls {
		statuses = append(statuses, string(c.Status)+":"+c.Tool)
	}
	joined := strings.Join(statuses, " ")
	for _, want := range []string{"ok:fake.echo", "refused:fake.upper", "not_found:nope.tool"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("audit %q lacks %q", joined, want)
		}
	}
	for _, c := range calls {
		if c.Tool == "fake.echo" && (!strings.Contains(c.ArgsSummary, "world") || c.DurationMS < 0) {
			t.Fatalf("echo row = %+v", c)
		}
	}
}

func TestMCPRevokedKeyIsRefusedOnTheNextCall(t *testing.T) {
	g, srv, reader := serveTestGateway(t)
	ctx := context.Background()
	cs, err := mcpSession(t, srv.URL, reader)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if err := g.RevokeKey(ctx, "reader"); err != nil {
		t.Fatal(err)
	}
	_, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "fake.echo", Arguments: map[string]any{}})
	if !isStatus(err, "Unauthorized") {
		t.Fatalf("revoked call err = %v, want 401", err)
	}
	calls, _ := g.Calls(ctx, CallFilter{})
	if calls[0].Status != StatusRevoked || calls[0].KeyName != "reader" {
		t.Fatalf("audit row = %+v", calls[0])
	}
}

func TestMCPRateLimitAndBodyLimit(t *testing.T) {
	g := newTestGateway(t)
	g.opts.CallsPerMinute = 3
	ctx := context.Background()
	g.RegisterBundle(ctx, fakeBundle())
	reader, _, _ := g.CreateKey(ctx, "reader", []string{"fake:read"})
	srv := httptest.NewServer(g.Handler())
	defer srv.Close()
	cs, err := mcpSession(t, srv.URL, reader)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	var limited bool
	for i := 0; i < 6; i++ {
		if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fake.echo", Arguments: map[string]any{}}); isStatus(err, "Too Many Requests") {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("never rate limited")
	}
	calls, _ := g.Calls(ctx, CallFilter{})
	if calls[0].Status != StatusRateLimited {
		t.Fatalf("audit row = %+v", calls[0])
	}

	big := bytes.Repeat([]byte("a"), (1<<20)+10)
	req, _ := http.NewRequest("POST", srv.URL+"/mcp", bytes.NewReader(big))
	req.Header.Set("Authorization", "Bearer "+reader)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize body status = %d", resp.StatusCode)
	}
}

func readAll(resp *http.Response) (string, error) {
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, err := buf.ReadFrom(resp.Body)
	return buf.String(), err
}

// isStatus reports whether the SDK surfaced the given HTTP status text.
func isStatus(err error, text string) bool {
	return err != nil && strings.Contains(err.Error(), text)
}

// SetToolDone is told each tool call that succeeded, and no other.
func TestToolDoneHearsSucceededCallsOnly(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	if err := g.RegisterBundle(ctx, fakeBundle()); err != nil {
		t.Fatal(err)
	}
	reader, _, err := g.CreateKey(ctx, "reader", []string{"fake:read"})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var done []string
	g.SetToolDone(func(tool string) {
		mu.Lock()
		defer mu.Unlock()
		done = append(done, tool)
	})
	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)
	cs, err := mcpSession(t, srv.URL, reader)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	for _, name := range []string{"fake.echo", "fake.upper", "nope.tool"} {
		if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: map[string]any{"a": 1}}); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(done, ",") != "fake.echo" {
		t.Fatalf("told %v, want only fake.echo", done)
	}
}
