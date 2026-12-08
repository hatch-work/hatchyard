//go:build live

package livetest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// aiClient calls the gateway's MCP endpoint with one client key, as an AI
// would. Each call opens its own session, so a long test never depends on
// one staying open.
type aiClient struct {
	t  *testing.T
	hc *http.Client
}

func newAI(t *testing.T, caFile, key string) *aiClient {
	hc := testHTTP(t, caFile, 0)
	// deploy_and_wait and build_wait hold a call open for minutes.
	hc.Transport = bearer{key: key, next: hc.Transport}
	hc.Timeout = 11 * time.Minute
	return &aiClient{t: t, hc: hc}
}

func (a *aiClient) session(ctx context.Context) (*mcp.ClientSession, error) {
	mc := mcp.NewClient(&mcp.Implementation{Name: "hatchyard-live-test", Version: "0"}, nil)
	s, err := mc.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: gatewayURL + "/mcp", HTTPClient: a.hc}, nil)
	if err != nil {
		return nil, fmt.Errorf("could not connect to the gateway over MCP: %w", err)
	}
	return s, nil
}

// tools lists the tools the key sees.
func (a *aiClient) tools(ctx context.Context) ([]string, error) {
	s, err := a.session(ctx)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	list, err := s.ListTools(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("could not list the gateway's tools: %w", err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	return names, nil
}

// mustSee fails unless the key sees every tool named.
func (a *aiClient) mustSee(ctx context.Context, want ...string) {
	a.t.Helper()
	names, err := a.tools(ctx)
	if err != nil {
		a.t.Fatal(err)
	}
	for _, w := range want {
		if !contains(names, w) {
			a.t.Fatalf("the client key does not see %s; it sees: %s", w, strings.Join(names, ", "))
		}
	}
}

// call makes one tools/call and returns the answer's text and, when the
// text is a JSON object, that object. A tool's own error comes back as an
// error with its text.
func (a *aiClient) call(ctx context.Context, tool string, args map[string]any) (string, map[string]any, error) {
	s, err := a.session(ctx)
	if err != nil {
		return "", nil, err
	}
	defer s.Close()
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return "", nil, fmt.Errorf("the %s call failed: %w", tool, err)
	}
	var text []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text = append(text, tc.Text)
		}
	}
	all := strings.Join(text, "\n")
	if res.IsError {
		return all, nil, fmt.Errorf("%s answered with an error: %s", tool, redact(all))
	}
	return all, toolAnswer(all), nil
}

// toolAnswer is a tool's JSON answer as a map, read the way the console's
// template runner reads it (internal/console/templates_ops.go): a tool that
// passes an HTTP API's answer on as it is (upstream kind http, such as
// argocd.app_get) answers {"status": <code>, "body": <the answer>}, and the
// body is what is read; a list comes as {"items": [...]}.
func toolAnswer(text string) map[string]any {
	t := strings.TrimSpace(text)
	var keys map[string]json.RawMessage
	if json.Unmarshal([]byte(t), &keys) == nil && len(keys) == 2 && keys["body"] != nil {
		var status int
		if json.Unmarshal(keys["status"], &status) == nil && status >= 200 && status < 300 {
			t = strings.TrimSpace(string(keys["body"]))
		}
	}
	if strings.HasPrefix(t, "[") {
		var list []any
		if json.Unmarshal([]byte(t), &list) == nil {
			return map[string]any{"items": list}
		}
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(t), &m)
	return m
}

// mustCall is call, failing the test on an error.
func (a *aiClient) mustCall(ctx context.Context, tool string, args map[string]any) map[string]any {
	a.t.Helper()
	_, m, err := a.call(ctx, tool, args)
	if err != nil {
		a.t.Fatal(err)
	}
	return m
}

// callGitea makes one MCP tools/call of gitea.repo_search with the client
// key, and fails unless it succeeds.
func callGitea(ctx context.Context, t *testing.T, caFile, key string) {
	t.Helper()
	a := newAI(t, caFile, key)
	a.mustSee(ctx, toolName)
	text, _, err := a.call(ctx, toolName, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s answered with %d bytes", toolName, len(text))
}

type bearer struct {
	key  string
	next http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	return b.next.RoundTrip(r)
}
