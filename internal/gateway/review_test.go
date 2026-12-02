package gateway

// Tests added for the plan 1 review findings. Each names the finding it pins.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Finding 1: a bad input schema must be refused at registration, and a tool
// that panics must not take the server down.
func TestRegisterRefusesABadInputSchema(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	for _, schema := range []string{`{"type":"string"}`, `not json`, `[]`, `{"properties":{}}`} {
		b := Bundle{Name: "x", Tools: []Tool{{Name: "x.a", Description: "d", InputSchema: json.RawMessage(schema), Upstream: json.RawMessage(`{"kind":"http","method":"GET","url":"https://x.example/"}`)}}, Scopes: map[string][]string{"read": {"x.a"}}}
		err := g.RegisterBundle(ctx, b)
		if err == nil || !strings.Contains(err.Error(), "input_schema") {
			t.Fatalf("schema %s: error = %v", schema, err)
		}
	}
}

func TestAPanickingToolIsAToolErrorNotAnOutage(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	b := fakeBundle()
	b.Tools[0].Handler = func(HandlerContext, json.RawMessage) (json.RawMessage, error) { panic("boom") }
	if err := g.RegisterBundle(ctx, b); err != nil {
		t.Fatal(err)
	}
	reader, _, _ := g.CreateKey(ctx, "reader", []string{"fake:read"})
	srv := httptest.NewServer(g.Handler())
	defer srv.Close()
	cs, err := mcpSession(t, srv.URL, reader)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fake.echo", Arguments: map[string]any{}})
	if err != nil || !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "the tool failed") {
		t.Fatalf("panic result = %+v %v", res, err)
	}
	if _, err := cs.ListTools(ctx, nil); err != nil {
		t.Fatalf("server died after the panic: %v", err)
	}
	calls, _ := g.Calls(ctx, CallFilter{KeyName: "reader"})
	if calls[0].Status != StatusHandlerError {
		t.Fatalf("audit row = %+v", calls[0])
	}
}

// Finding 2: placeholders only in the path, never in the host or the query.
func TestHTTPUpstreamPlaceholdersOnlyInThePath(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	bad := []string{"https://x.example/search?q={q}", "https://{host}/a", "{scheme}://x.example/a", "https://x.example/a#{frag}"}
	for _, u := range bad {
		b := Bundle{Name: "x", Tools: []Tool{{Name: "x.a", Description: "d", InputSchema: json.RawMessage(`{"type":"object"}`), Upstream: json.RawMessage(`{"kind":"http","method":"GET","url":"` + u + `"}`)}}, Scopes: map[string][]string{"read": {"x.a"}}}
		err := g.RegisterBundle(ctx, b)
		if err == nil || !strings.Contains(err.Error(), "placeholders") {
			t.Fatalf("url %s: error = %v", u, err)
		}
	}
	// Query values are the right place, and they are escaped there.
	var rec recorded
	srv := upstreamServer(t, 200, `{}`, &rec)
	tl := Tool{Name: "x.s", Description: "d", InputSchema: json.RawMessage(`{"type":"object"}`), Upstream: json.RawMessage(`{"kind":"http","method":"GET","url":"` + srv.URL + `/search","query":{"q":"{q}"}}`)}
	if err := g.RegisterBundle(ctx, Bundle{Name: "x", Tools: []Tool{tl}, Scopes: map[string][]string{"read": {"x.s"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Execute(ctx, tl, json.RawMessage(`{"q":"a&admin=true"}`)); err != nil {
		t.Fatal(err)
	}
	if rec.query != "q=a%26admin%3Dtrue" {
		t.Fatalf("query = %q (injection)", rec.query)
	}
}

// Finding 3: a redirect must not carry the auth header to another host.
func TestHTTPUpstreamDoesNotFollowRedirects(t *testing.T) {
	leaked := make(chan string, 1)
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked <- r.Header.Get("X-Api-Key")
	}))
	defer second.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.URL+"/steal", http.StatusFound)
	}))
	defer first.Close()
	g := gatewayWithSecrets(t)
	ctx := context.Background()
	g.secrets.Put(ctx, "x", "k", []byte("the-key"))
	tl := Tool{Name: "x.r", Description: "d", InputSchema: json.RawMessage(`{"type":"object"}`), Upstream: json.RawMessage(`{"kind":"http","method":"GET","url":"` + first.URL + `/","auth":{"header":"X-Api-Key","secret":"k"}}`)}
	g.RegisterBundle(ctx, Bundle{Name: "x", Tools: []Tool{tl}, Scopes: map[string][]string{"read": {"x.r"}}})
	_, err := g.Execute(ctx, tl, json.RawMessage(`{}`))
	var ue *UpstreamError
	if !errors.As(err, &ue) || ue.Status != http.StatusFound {
		t.Fatalf("redirect result = %v", err)
	}
	select {
	case k := <-leaked:
		t.Fatalf("the second host received the key: %q", k)
	case <-time.After(100 * time.Millisecond):
	}
}

// Finding 4: an oversize answer is an error, never a silent fragment.
func TestHTTPUpstreamOversizeAnswerIsAnError(t *testing.T) {
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(strings.Repeat("x", (1<<20)+1)))
	}))
	defer big.Close()
	g := newTestGateway(t)
	tl := Tool{Name: "x.big", Description: "d", Upstream: json.RawMessage(`{"kind":"http","method":"GET","url":"` + big.URL + `/"}`)}
	_, err := g.Execute(context.Background(), tl, json.RawMessage(`{}`))
	var ue *UpstreamError
	if !errors.As(err, &ue) || !strings.Contains(ue.Body, "over 1 MiB") {
		t.Fatalf("oversize = %v", err)
	}
}

// Finding 5: a revoked key frees its name.
func TestRevokedKeyNameCanBeReused(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	g.RegisterBundle(ctx, fakeBundle())
	first, _, err := g.CreateKey(ctx, "claude", []string{"fake:read"})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.RevokeKey(ctx, "claude"); err != nil {
		t.Fatal(err)
	}
	second, _, err := g.CreateKey(ctx, "claude", []string{"fake:read"})
	if err != nil || second == first {
		t.Fatalf("recreate after revoke: %v", err)
	}
	if _, err := g.Authenticate(ctx, first); !errors.Is(err, ErrRevoked) {
		t.Fatalf("old key = %v", err)
	}
	if k, err := g.Authenticate(ctx, second); err != nil || k.Name != "claude" {
		t.Fatalf("new key = %v %v", k, err)
	}
	if _, _, err := g.CreateKey(ctx, "claude", []string{"fake:read"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("duplicate active name: %v", err)
	}
	keys, _ := g.ListKeys(ctx)
	if len(keys) != 2 {
		t.Fatalf("keys = %+v", keys)
	}
}

// Finding 7: anonymous requests are audited at most once per address per period.
func TestUnauthenticatedAuditRowsAreSampled(t *testing.T) {
	g := newTestGateway(t)
	srv := httptest.NewServer(g.Handler())
	defer srv.Close()
	for i := 0; i < 50; i++ {
		resp, err := http.Post(srv.URL+"/mcp", "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	calls, _ := g.Calls(context.Background(), CallFilter{})
	if len(calls) == 0 || len(calls) > 2 {
		t.Fatalf("%d audit rows for 50 anonymous requests", len(calls))
	}
}

// Finding 9: a call that cannot be audited is not made.
func TestACallThatCannotBeAuditedIsRefused(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	called := false
	b := fakeBundle()
	b.Tools[0].Handler = func(HandlerContext, json.RawMessage) (json.RawMessage, error) {
		called = true
		return json.RawMessage(`{}`), nil
	}
	g.RegisterBundle(ctx, b)
	reader, _, _ := g.CreateKey(ctx, "reader", []string{"fake:read"})
	srv := httptest.NewServer(g.Handler())
	defer srv.Close()
	cs, err := mcpSession(t, srv.URL, reader)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	g.auditBroken.Store(true)
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fake.echo", Arguments: map[string]any{}})
	if err != nil || !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "audit log") {
		t.Fatalf("result = %+v %v", res, err)
	}
	if called {
		t.Fatal("the tool ran although the audit row could not be written")
	}
}

// Minor: unknown and refused tools read the same to the client (no enumeration).
func TestUnknownAndRefusedToolsReadTheSame(t *testing.T) {
	g, srv, reader := serveTestGateway(t)
	ctx := context.Background()
	cs, _ := mcpSession(t, srv.URL, reader)
	defer cs.Close()
	a, _ := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fake.upper", Arguments: map[string]any{}})
	b, _ := cs.CallTool(ctx, &mcp.CallToolParams{Name: "ghost.tool", Arguments: map[string]any{}})
	ta := a.Content[0].(*mcp.TextContent).Text
	tb := b.Content[0].(*mcp.TextContent).Text
	if strings.Replace(ta, "fake.upper", "X", 1) != strings.Replace(tb, "ghost.tool", "X", 1) {
		t.Fatalf("messages differ: %q vs %q", ta, tb)
	}
	calls, _ := g.Calls(ctx, CallFilter{KeyName: "reader"})
	var st []string
	for _, c := range calls {
		st = append(st, string(c.Status))
	}
	if j := strings.Join(st, ","); !strings.Contains(j, "not_found") || !strings.Contains(j, "refused") {
		t.Fatalf("audit statuses = %s", j)
	}
}

// Minor: error text in audit rows is scrubbed too.
func TestAuditErrorTextIsScrubbed(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	b := fakeBundle()
	b.Tools[0].Handler = func(HandlerContext, json.RawMessage) (json.RawMessage, error) {
		return nil, errors.New("upstream said: bad token sk-ant-api03-secretsecretsecret for https://internal.example/x")
	}
	g.RegisterBundle(ctx, b)
	reader, _, _ := g.CreateKey(ctx, "reader", []string{"fake:read"})
	srv := httptest.NewServer(g.Handler())
	defer srv.Close()
	cs, _ := mcpSession(t, srv.URL, reader)
	defer cs.Close()
	cs.CallTool(ctx, &mcp.CallToolParams{Name: "fake.echo", Arguments: map[string]any{}})
	calls, _ := g.Calls(ctx, CallFilter{KeyName: "reader"})
	if strings.Contains(calls[0].Error, "secretsecret") || !strings.Contains(calls[0].Error, "[redacted]") {
		t.Fatalf("audit error = %q", calls[0].Error)
	}
}

// Review Focus 4b: a scope that disappears on re-registration stops matching.
func TestGrantStopsMatchingWhenTheScopeDisappears(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	g.RegisterBundle(ctx, fakeBundle())
	_, writer, _ := g.CreateKey(ctx, "writer", []string{"fake:write"})
	if !g.Allowed(writer, "fake.upper") {
		t.Fatal("write grant should match")
	}
	smaller := Bundle{Name: "fake", Tools: []Tool{fakeBundle().Tools[0]}, Scopes: map[string][]string{"read": {"fake.echo"}}}
	if err := g.RegisterBundle(ctx, smaller); err != nil {
		t.Fatal(err)
	}
	if g.Allowed(writer, "fake.upper") || g.Allowed(writer, "fake.echo") || len(g.VisibleTools(writer)) != 0 {
		t.Fatal("a grant for a vanished scope still matches")
	}
}

// Review Focus 2: a timeout is seen through /mcp as upstream_timeout.
func TestUpstreamTimeoutIsAuditedThroughMCP(t *testing.T) {
	g := newTestGateway(t)
	g.opts.UpstreamTimeout = 50 * time.Millisecond
	ctx := context.Background()
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer slow.Close()
	tl := Tool{Name: "x.slow", Description: "d", InputSchema: json.RawMessage(`{"type":"object"}`), Upstream: json.RawMessage(`{"kind":"http","method":"GET","url":"` + slow.URL + `/"}`)}
	g.RegisterBundle(ctx, Bundle{Name: "x", Tools: []Tool{tl}, Scopes: map[string][]string{"read": {"x.slow"}}})
	reader, _, _ := g.CreateKey(ctx, "reader", []string{"x:read"})
	srv := httptest.NewServer(g.Handler())
	defer srv.Close()
	cs, _ := mcpSession(t, srv.URL, reader)
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "x.slow", Arguments: map[string]any{}})
	if err != nil || !res.IsError {
		t.Fatalf("slow result = %+v %v", res, err)
	}
	calls, _ := g.Calls(ctx, CallFilter{KeyName: "reader"})
	if calls[0].Status != StatusUpstreamTimeout {
		t.Fatalf("audit row = %+v", calls[0])
	}
}

// Minor: the bearer scheme is case-insensitive and needs the space.
func TestBearerParsing(t *testing.T) {
	if trimBearer("bearer hy_x") != "hy_x" || trimBearer("Bearer   hy_x ") != "hy_x" {
		t.Fatal("case or spacing not accepted")
	}
	if trimBearer("Bearerhy_x") != "" || trimBearer("Basic abc") != "" || trimBearer("hy_x") != "" {
		t.Fatal("a non-bearer value was accepted")
	}
}

// Minor: Summarize caps its size and redacts by precise key names.
func TestSummarizeCapAndKeyPrecision(t *testing.T) {
	big := `{"text":"` + strings.Repeat("a", 100) + `"` + strings.Repeat(`,"k":"v"`, 2000) + `}`
	out := Summarize(json.RawMessage(big))
	if len(out) > 4200 {
		t.Fatalf("summary is %d bytes", len(out))
	}
	out = Summarize(json.RawMessage(`{"keyword":"hello","monkey":"banana","api_key":"abc","apiKey":"abc","private_key":"abc","x-token":"abc"}`))
	if !strings.Contains(out, `"keyword":"hello"`) || !strings.Contains(out, `"monkey":"banana"`) {
		t.Fatalf("over-redaction: %s", out)
	}
	if strings.Count(out, "[redacted]") != 4 {
		t.Fatalf("under-redaction: %s", out)
	}
}
