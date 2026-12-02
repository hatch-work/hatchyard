package gateway_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/tools/fake"
)

type bearer struct{ key string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	return http.DefaultTransport.RoundTrip(r)
}

// TestEndToEndWithTheFakeBundle is the whole gateway in one story: an operator
// registers a bundle and hands out a key; an AI connects with the key, sees
// only what it may call, calls it, is refused elsewhere; the log shows it all;
// after revocation the AI is locked out.
func TestEndToEndWithTheFakeBundle(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	secrets, err := gateway.NewSecrets(st, bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	g, err := gateway.New(st, gateway.Options{Secrets: secrets})
	if err != nil {
		t.Fatal(err)
	}
	operatorKey, _, err := g.CreateKey(ctx, "operator", []string{gateway.OperatorGrant})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g.Handler())
	defer srv.Close()

	// The operator side, through the client only.
	op := client.New(srv.URL, operatorKey)
	if err := g.RegisterBundle(ctx, fake.Bundle()); err != nil { // in-process handlers cannot travel over HTTP
		t.Fatal(err)
	}
	aiKey, _, err := op.CreateKey(ctx, "claude", []string{"fake:read"})
	if err != nil {
		t.Fatal(err)
	}

	// The AI side, over MCP.
	mc := mcp.NewClient(&mcp.Implementation{Name: "claude-test", Version: "0"}, nil)
	session, err := mc.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{aiKey}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != 1 || list.Tools[0].Name != "fake.echo" {
		t.Fatalf("the AI sees %v", list.Tools)
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "fake.echo", Arguments: map[string]any{"say": "hello"}})
	if err != nil || res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, `"say":"hello"`) {
		t.Fatalf("echo: %+v %v", res, err)
	}
	res, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "fake.upper", Arguments: map[string]any{"say": "hello"}})
	if err != nil || !res.IsError {
		t.Fatalf("upper should be refused: %+v %v", res, err)
	}

	// The log, through the client.
	calls, err := op.Calls(ctx, gateway.CallFilter{KeyName: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	for _, c := range calls {
		seen = append(seen, string(c.Status)+":"+c.Tool)
	}
	joined := strings.Join(seen, " ")
	if !strings.Contains(joined, "ok:fake.echo") || !strings.Contains(joined, "refused:fake.upper") {
		t.Fatalf("log = %s", joined)
	}

	// Revocation locks the AI out on its next call.
	if err := op.RevokeKey(ctx, "claude"); err != nil {
		t.Fatal(err)
	}
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "fake.echo", Arguments: map[string]any{}}); err == nil || !strings.Contains(err.Error(), "Unauthorized") {
		t.Fatalf("after revoke: %v", err)
	}
}
