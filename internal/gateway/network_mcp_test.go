package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// netSession is an MCP session on h for a box key with grants, acting as
// a team admin's key does.
func netSession(t *testing.T, h *netHarness, grants ...string) *mcp.ClientSession {
	t.Helper()
	if _, ok := h.g.Tool(NetworkStatusTool); !ok {
		if err := h.g.RegisterBundle(context.Background(), NetworkBundle(h.g)); err != nil {
			t.Fatal(err)
		}
	}
	name := "ai-" + strings.ReplaceAll(strings.Join(grants, "-"), ":", "-")
	key, _, err := h.g.CreateKey(context.Background(), name, grants)
	if err != nil {
		t.Fatal(err)
	}
	mode := model.ChangeModeAdmin
	if _, err := h.g.SetKeyChange(context.Background(), name, KeyChangePatch{ChangeMode: &mode}); err != nil {
		t.Fatal(err)
	}
	cs, err := mcpSession(t, h.srv.URL, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// network.status shows the network to any member's AI, never a join code;
// adding a connector sends the person to the console.
func TestNetworkStatusTool(t *testing.T) {
	h := newNetHarness(t)
	j := h.addConnector(t, "Head office")
	read := netSession(t, h, "network:read")
	text, isErr := callText(t, read, NetworkStatusTool, map[string]any{})
	if isErr || !strings.Contains(text, `"name":"Head office"`) || !strings.Contains(text, `"enabled":false`) || !strings.Contains(text, "Private network page") {
		t.Fatalf("status: %q", text)
	}
	if strings.Contains(text, j.JoinCode) || strings.Contains(text, "join_code") || strings.Contains(text, "docker run") {
		t.Fatalf("status carries the join: %q", text)
	}
	text, isErr = callText(t, read, NetworkAddConnectorTool, map[string]any{"name": "Branch"})
	if !isErr || !strings.Contains(text, "Private network page") || !strings.Contains(text, "never go through an AI chat") {
		t.Fatalf("add: %q", text)
	}
	if v, _ := h.g.Network(context.Background()); len(v.Connectors) != 1 {
		t.Fatalf("the AI added a connector: %d", len(v.Connectors))
	}
}

// Only network:admin removes a connector or names an office system, by
// the connector's name or id; each is kept in the history.
func TestNetworkAdminTools(t *testing.T) {
	h := newNetHarness(t)
	j := h.addConnector(t, "Head office")
	read := netSession(t, h, "network:read")
	if text, isErr := callText(t, read, NetworkRemoveConnectorTool, map[string]any{"connector": "Head office"}); !isErr {
		t.Fatalf("a read key removed it: %q", text)
	}
	admin := netSession(t, h, "network:admin")
	if text, isErr := callText(t, admin, NetworkNameOfficeSystemTool, map[string]any{"connector": "head office", "target": "10.0.0.5:1433", "name": "Orders database"}); isErr || !strings.Contains(text, "is named Orders database") {
		t.Fatalf("name: %q", text)
	}
	if v, _ := h.g.Network(context.Background()); len(v.OfficeTargets) != 1 || v.OfficeTargets[0].Name != "Orders database" {
		t.Fatalf("office systems: %+v", v.OfficeTargets)
	}
	if text, isErr := callText(t, admin, NetworkRemoveConnectorTool, map[string]any{"connector": "Branch"}); !isErr || !strings.Contains(text, "no connector") {
		t.Fatalf("an unknown connector: %q", text)
	}
	if text, isErr := callText(t, admin, NetworkRemoveConnectorTool, map[string]any{"connector": j.ID}); isErr || !strings.Contains(text, "Head office is removed") {
		t.Fatalf("remove: %q", text)
	}
	if v, _ := h.g.Network(context.Background()); len(v.Connectors) != 0 {
		t.Fatalf("left: %+v", v.Connectors)
	}
	audit := h.auditText(t)
	for _, tool := range []string{"network.connector.remove", "network.office_target.name"} {
		if !strings.Contains(audit, tool) {
			t.Errorf("no history row for %s", tool)
		}
	}
}

// Two connectors with one name: the AI must give the id.
func TestNetworkConnectorNameTaken(t *testing.T) {
	h := newNetHarness(t)
	h.addConnector(t, "Office")
	h.addConnector(t, "Office")
	admin := netSession(t, h, "network:admin")
	if text, isErr := callText(t, admin, NetworkRemoveConnectorTool, map[string]any{"connector": "Office"}); !isErr || !strings.Contains(text, "give the id") {
		t.Fatalf("an ambiguous name: %q", text)
	}
}

// An app is made private only once someone could reach it through the
// network: on, with a connector or a VPN device.
func TestPrivateNetworkUsable(t *testing.T) {
	h := newNetHarness(t)
	ctx := context.Background()
	err := h.g.privateNetworkUsable(ctx)
	if err == nil || !strings.Contains(err.Error(), "nobody could reach the app") {
		t.Fatalf("off, no devices: %v", err)
	}
	h.addConnector(t, "Head office")
	if err := h.g.privateNetworkUsable(ctx); err == nil {
		t.Fatal("a connector but the network off")
	}
	if code, _, raw := h.call(t, "", "PUT", "/api/network", admin5, map[string]any{"enabled": true}); code != http.StatusNoContent && code != http.StatusOK {
		t.Fatalf("on: %d %s", code, raw)
	}
	if err := h.g.privateNetworkUsable(ctx); err != nil {
		t.Fatalf("on with a connector: %v", err)
	}
}

// apps.allow_from speaks private_network for the stored tunnel mode, and
// refuses it while nobody could reach the app that way.
func TestAllowFromPrivateNetwork(t *testing.T) {
	if allowModeWord(AllowTunnel) != AllowPrivateNetworkWord || allowModeWord(AllowNetworks) != AllowNetworks {
		t.Fatal("allowModeWord")
	}
	h := newAppsHarness(t)
	h.installed(t)
	admin := appsSession(t, h, "apps:admin")
	text, isErr := callText(t, admin, "apps.allow_from", map[string]any{"name": "status", "mode": AllowPrivateNetworkWord})
	if !isErr || !strings.Contains(text, "nobody could reach the app through the private network") || !strings.Contains(text, "Nothing was changed") {
		t.Fatalf("private with no network: %q", text)
	}
	// The stored word is no way round it.
	if text, isErr := callText(t, admin, "apps.allow_from", map[string]any{"name": "status", "mode": "Tunnel"}); !isErr || !strings.Contains(text, "nobody could reach the app") {
		t.Fatalf("tunnel with no network: %q", text)
	}
	if a, _ := h.g.AppByName(context.Background(), "status"); a.AllowMode != AllowAnyone {
		t.Fatalf("changed anyway: %q", a.AllowMode)
	}
	tools, err := admin.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(tools.Tools, func(tl *mcp.Tool) bool { return tl.Name == "apps.allow_from" })
	if i < 0 {
		t.Fatal("no apps.allow_from")
	}
	if schema := fmt.Sprint(tools.Tools[i].InputSchema); !strings.Contains(schema, AllowPrivateNetworkWord) {
		t.Fatalf("the schema does not offer %s: %s", AllowPrivateNetworkWord, schema)
	}
}

// A team member's token holding network:admin whose person is not a team
// admin is still refused: the grant and the role are both checked. An
// empty connector names none, and a target must be host:port.
func TestNetworkAdminNeedsAnAdmin(t *testing.T) {
	h := newNetHarness(t)
	h.addConnector(t, "Head office")
	var remove func(HandlerContext, json.RawMessage) (json.RawMessage, error)
	for _, tl := range NetworkBundle(h.g).Tools {
		if tl.Name == NetworkRemoveConnectorTool {
			remove = tl.Handler
		}
	}
	dev := withCaller(context.Background(), model.ChangeActor{Member: "7", Role: model.RoleDeveloper, Key: "member:7", Client: "hatch", Mode: model.ChangeModeAdmin}, "hatch")
	if _, err := remove(dev, json.RawMessage(`{"connector":"Head office"}`)); err == nil || !strings.Contains(err.Error(), "team admin") {
		t.Fatalf("a developer's token removed it: %v", err)
	}
	if v, _ := h.g.Network(context.Background()); len(v.Connectors) != 1 {
		t.Fatal("removed anyway")
	}
	admin := netSession(t, h, "network:admin")
	if text, isErr := callText(t, admin, NetworkRemoveConnectorTool, map[string]any{"connector": "  "}); !isErr || !strings.Contains(text, "no connector") {
		t.Fatalf("an empty connector: %q", text)
	}
	if text, isErr := callText(t, admin, NetworkNameOfficeSystemTool, map[string]any{"connector": "Head office", "target": "not a target", "name": "X"}); !isErr || !strings.Contains(text, "host:port") {
		t.Fatalf("a bad target: %q", text)
	}
}

// Removing the last connector names the apps no office reaches then.
func TestStrandedAppsText(t *testing.T) {
	if got := StrandedAppsText([]string{"crm", "wiki"}, false); !strings.HasPrefix(got, "Nobody can reach these apps now") || !strings.Contains(got, "crm, wiki.") {
		t.Fatalf("nobody: %q", got)
	}
	if got := StrandedAppsText([]string{"crm"}, true); !strings.Contains(got, "only people with a VPN setup") {
		t.Fatalf("people: %q", got)
	}
}
