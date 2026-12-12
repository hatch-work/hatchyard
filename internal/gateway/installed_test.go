package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestInstalledListsBundlesAndOnlyTheToolsThisKeyCanCall(t *testing.T) {
	g, srv, reader := serveTestGateway(t)
	ctx := context.Background()
	if err := g.RegisterBundle(ctx, InstalledBundle(g)); err != nil {
		t.Fatal(err)
	}
	// A key with no grant on the hatchyard bundle can still call it, and
	// hatchyard.where, since it has a grant elsewhere.
	cs, err := mcpSession(t, srv.URL, reader)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := toolNames(list); got != "fake.echo,hatchyard.installed,hatchyard.where" {
		t.Fatalf("reader sees %q", got)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: InstalledTool, Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("err=%v res=%+v", err, res)
	}
	var out struct {
		Bundles []installedEntry `json:"bundles"`
	}
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
		t.Fatal(err)
	}
	by := map[string]installedEntry{}
	for _, b := range out.Bundles {
		by[b.Name] = b
	}
	if e := by["fake"]; strings.Join(e.Tools, ",") != "fake.echo" {
		t.Fatalf("fake bundle = %+v (the key may not call fake.upper)", e)
	}
	if e := by["hatchyard"]; !e.BuiltIn || strings.Join(e.Tools, ",") != InstalledTool+","+WhereTool {
		t.Fatalf("hatchyard bundle = %+v", e)
	}
}

func TestInstalledShowsTheCatalogVersionOfARealBundle(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	if err := g.RegisterBundle(ctx, Bundle{Name: "argocd", Revision: 2, Tools: []Tool{{Name: "argocd.app_list", Description: "x", InputSchema: json.RawMessage(`{"type":"object"}`), Upstream: json.RawMessage(`{"kind":"http","url":"https://x/"}`)}}, Scopes: map[string][]string{"read": {"argocd.app_list"}}}); err != nil {
		t.Fatal(err)
	}
	_, key, err := g.CreateKey(ctx, "ai", []string{"argocd:read"})
	if err != nil {
		t.Fatal(err)
	}
	list := g.installedFor(key)
	if len(list) != 1 || list[0].Name != "argocd" || list[0].Revision != 2 || list[0].Version == "" || list[0].BuiltIn || len(list[0].Tools) != 1 {
		t.Fatalf("list = %+v", list)
	}
}

// slowExecutor records how long the call was allowed to run.
type slowExecutor struct{ left time.Duration }

func (*slowExecutor) Kind() string { return "slow" }
func (s *slowExecutor) Invoke(ctx context.Context, _ json.RawMessage, _ string, _ json.RawMessage) (json.RawMessage, error) {
	d, _ := ctx.Deadline()
	s.left = time.Until(d)
	return json.RawMessage(`{}`), nil
}

func TestAToolThatWaitsMayAskForALongerLimitButNotUnbounded(t *testing.T) {
	g := newTestGateway(t)
	ex := &slowExecutor{}
	g.RegisterExecutor(ex)
	run := func(up string) time.Duration {
		if _, err := g.Execute(context.Background(), Tool{Name: "x.y", Upstream: json.RawMessage(up)}, nil); err != nil {
			t.Fatal(err)
		}
		return ex.left
	}
	if d := run(`{"kind":"slow"}`); d > DefaultUpstreamTimeout {
		t.Fatalf("default limit = %v", d)
	}
	if d := run(`{"kind":"slow","timeout_seconds":1260}`); d < 20*time.Minute {
		t.Fatalf("long limit = %v", d)
	}
	if d := run(`{"kind":"slow","timeout_seconds":999999}`); d > MaxUpstreamWait {
		t.Fatalf("capped limit = %v", d)
	}
}
