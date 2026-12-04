package console

// What a template install's steps call on the stack: the gateway's install
// queue and keys with the install's operator key, and the gateway's tools
// (Gitea, ArgoCD, Jenkins) over MCP with a client key made for the install
// alone. Tests replace it (Server.templateOpsFor).

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// toolTimeout bounds one tool call; build_wait and deploy_and_wait are
// called with shorter waits of their own.
const toolTimeout = 90 * time.Second

// templateOps is the stack as a template install's steps see it.
type templateOps interface {
	QueueInstall(ctx context.Context, in gateway.InstallInput) (gateway.InstallRequest, error)
	ListInstalls(ctx context.Context, limit int) ([]gateway.InstallRequest, error)
	ListApps(ctx context.Context) ([]gateway.App, error)
	ListBundles(ctx context.Context) ([]gateway.Bundle, error)
	DeleteApp(ctx context.Context, id string) error
	CreateKey(ctx context.Context, name string, grants []string) (string, gateway.Key, error)
	RevokeKey(ctx context.Context, name string) error
	// CallTool calls one gateway tool (<bundle>.<operation>) with key and
	// returns its JSON answer.
	CallTool(ctx context.Context, key, name string, args map[string]any) (map[string]any, error)
}

// liveOps is templateOps against a real gateway.
type liveOps struct {
	*client.Client
	url  string
	http *http.Client
}

// templateOpsOf is the stack's templateOps for an install, or false when
// its operator key cannot be opened.
func (s *Server) templateOpsOf(in *Install) (templateOps, bool) {
	if s.templateOpsFor != nil {
		return s.templateOpsFor(in)
	}
	c, ok := s.installClient(in)
	if !ok {
		return nil, false
	}
	h := *s.gatewayHTTP
	if ip, err := netip.ParseAddr(in.PinIP); err == nil {
		h = *s.pinnedHTTP(ip)
	}
	h.Timeout = toolTimeout
	return liveOps{Client: c, url: strings.TrimRight(in.URL, "/"), http: &h}, true
}

type bearerTransport struct {
	key  string
	base http.RoundTripper
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	return b.base.RoundTrip(r)
}

func (o liveOps) CallTool(ctx context.Context, key, name string, args map[string]any) (map[string]any, error) {
	h := *o.http
	h.Transport = bearerTransport{key: key, base: o.http.Transport}
	mc := mcp.NewClient(&mcp.Implementation{Name: "hatchyard-console", Version: "0"}, nil)
	sess, err := mc.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: o.url + "/mcp", HTTPClient: &h}, nil)
	if err != nil {
		return nil, errors.New("the console could not reach the stack's tools")
	}
	defer sess.Close()
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return nil, errors.New("the call to " + name + " did not finish")
	}
	var text string
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			text += t.Text
		}
	}
	if res.IsError {
		return nil, errors.New(text)
	}
	out := map[string]any{}
	if strings.TrimSpace(text) != "" {
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			out = map[string]any{"text": text}
		}
	}
	return out, nil
}
