package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

const (
	adminPassValue = "generated-admin-password-0123456789"
	apiTokenValue  = "sk-generated-api-token-0123456789abcdef"
)

// bootstrapped makes an anythingllm app whose bootstrap the agent finished,
// and returns its id and reveal token.
func bootstrapped(t *testing.T, h appsHarness) (string, string) {
	t.Helper()
	code, m, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "chat", "recipe": "anythingllm", "size": "small"})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, raw)
	}
	id, token := m["id"].(string), m["reveal_token"].(string)
	if len(token) != 64 {
		t.Fatalf("reveal token %q", token)
	}
	for name, v := range map[string]string{"admin_username": "admin@chat.local", "admin_password": adminPassValue, "api_token": apiTokenValue} {
		if code, _, raw := h.do(t, h.agent, "PUT", "/api/apps/"+id+"/outputs/chat."+name, map[string]string{"value": v}); code != http.StatusNoContent {
			t.Fatalf("output %s: %d %s", name, code, raw)
		}
	}
	if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", map[string]any{"state": "running", "hosts": []string{"chat.example.com"}}); code != 200 {
		t.Fatalf("status: %d %s", code, raw)
	}
	// The token is in the create answer only.
	if _, _, raw := h.do(t, h.operator, "GET", "/api/apps/"+id, nil); strings.Contains(raw, token) || strings.Contains(raw, "reveal_token") {
		t.Fatalf("get shows the token: %s", raw)
	}
	if _, _, raw := h.do(t, h.operator, "GET", "/api/apps", nil); strings.Contains(raw, token) {
		t.Fatalf("list shows the token: %s", raw)
	}
	return id, token
}

func TestAppOutputsOnlyFromTheAgentAndOnlyDeclared(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "chat", "anythingllm")
	put := func(key, name, v string) (int, string) {
		code, _, raw := h.do(t, key, "PUT", "/api/apps/"+id+"/outputs/"+name, map[string]string{"value": v})
		return code, raw
	}
	if code, _ := put(h.operator, "chat.api_token", apiTokenValue); code != http.StatusForbidden {
		t.Fatalf("operator output: %d", code)
	}
	for _, name := range []string{"chat.nothing", "chat-d-db.api_token", "other.api_token", "api_token"} {
		if code, raw := put(h.agent, name, "x"); code != http.StatusBadRequest || !strings.Contains(raw, "not an output") {
			t.Fatalf("%s: %d %s", name, code, raw)
		}
	}
	if code, _ := put(h.agent, "chat.api_token", ""); code != http.StatusBadRequest {
		t.Fatalf("empty output: %d", code)
	}
	// An app without an automatic bootstrap has no outputs.
	kuma := h.createApp(t, "status", "uptime-kuma")
	if code, _, raw := h.do(t, h.agent, "PUT", "/api/apps/"+kuma+"/outputs/status.api_token", map[string]string{"value": "x"}); code != http.StatusBadRequest {
		t.Fatalf("kuma output: %d %s", code, raw)
	}
	if code, _ := put(h.agent, "chat.api_token", apiTokenValue); code != http.StatusNoContent {
		t.Fatalf("output: %d", code)
	}
	// The record names it; the agent reads it back with the app's values.
	_, m, raw := h.do(t, h.operator, "GET", "/api/apps/"+id, nil)
	noValue(t, "get", raw, apiTokenValue)
	if outs, _ := m["outputs"].([]any); len(outs) != 1 || outs[0] != "api_token" || m["login"] != nil {
		t.Fatalf("record %s", raw)
	}
	_, _, raw = h.do(t, h.agent, "GET", "/api/apps/"+id+"/secrets", nil)
	if !strings.Contains(raw, `"chat.api_token":"`+apiTokenValue+`"`) {
		t.Fatalf("agent read %s", raw)
	}
}

func TestAppLoginIsRevealedOnce(t *testing.T) {
	h := newAppsHarness(t)
	id, token := bootstrapped(t, h)
	_, m, raw := h.do(t, h.operator, "GET", "/api/apps/"+id, nil)
	noValue(t, "get", raw, adminPassValue, apiTokenValue)
	if m["login"] != "ready" {
		t.Fatalf("login %v", m["login"])
	}
	// Not for the agent, not for an AI key.
	tok := map[string]string{"token": token}
	if code, _, _ := h.do(t, h.agent, "POST", "/api/apps/"+id+"/login/reveal", tok); code == 200 {
		t.Fatal("the agent key revealed the login")
	}
	if code, _, _ := h.do(t, h.reader, "POST", "/api/apps/"+id+"/login/reveal", tok); code == 200 {
		t.Fatal("a tool key revealed the login")
	}
	// Another operator key without the token cannot use up the reveal.
	for _, bad := range []map[string]string{{}, {"token": ""}, {"token": strings.Repeat("0", 64)}} {
		if code, _, raw := h.do(t, h.operator, "POST", "/api/apps/"+id+"/login/reveal", bad); code != http.StatusForbidden || strings.Contains(raw, adminPassValue) {
			t.Fatalf("reveal with %v: %d %s", bad, code, raw)
		}
	}
	if _, m, _ := h.do(t, h.operator, "GET", "/api/apps/"+id, nil); m["login"] != "ready" {
		t.Fatal("a refused reveal used up the login")
	}
	code, m, raw := h.do(t, h.operator, "POST", "/api/apps/"+id+"/login/reveal", tok)
	if code != 200 || m["username"] != "admin@chat.local" || m["password"] != adminPassValue || !strings.Contains(raw, "https://chat.example.com") {
		t.Fatalf("reveal: %d %s", code, raw)
	}
	if strings.Contains(raw, apiTokenValue) {
		t.Fatal("the reveal shows the API token")
	}
	// Never again.
	code, _, raw = h.do(t, h.operator, "POST", "/api/apps/"+id+"/login/reveal", tok)
	if code != http.StatusGone || strings.Contains(raw, adminPassValue) {
		t.Fatalf("second reveal: %d %s", code, raw)
	}
	if _, m, _ := h.do(t, h.operator, "GET", "/api/apps/"+id, nil); m["login"] != "revealed" {
		t.Fatalf("login after reveal %v", m["login"])
	}
	// The agent still has the outputs, so an upgrade does not set the app up again.
	if _, _, raw := h.do(t, h.agent, "GET", "/api/apps/"+id+"/secrets", nil); !strings.Contains(raw, adminPassValue) {
		t.Fatalf("agent lost the outputs: %s", raw)
	}
	// An app with no login has nothing to reveal.
	kuma := h.createApp(t, "status", "uptime-kuma")
	if code, _, _ := h.do(t, h.operator, "POST", "/api/apps/"+kuma+"/login/reveal", tok); code != http.StatusNotFound {
		t.Fatalf("kuma reveal: %d", code)
	}
	// Removing keeps the outputs (the data and its admin are kept); purging drops them.
	h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", map[string]any{"state": "removed", "data_kept": true})
	if _, m, _ := h.do(t, h.operator, "GET", "/api/apps/"+id, nil); m["login"] != "revealed" {
		t.Fatalf("login after remove %v", m["login"])
	}
	h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", map[string]any{"state": "removed", "purged": true})
	_, m, raw = h.do(t, h.operator, "GET", "/api/apps/"+id, nil)
	if m["login"] != nil || m["outputs"] != nil {
		t.Fatalf("after purge %s", raw)
	}
	if _, _, raw := h.do(t, h.agent, "GET", "/api/apps/"+id+"/secrets", nil); strings.Contains(raw, adminPassValue) {
		t.Fatalf("purge kept the outputs: %s", raw)
	}
}

func TestAppToolTokenIsKeptForTheToolBundle(t *testing.T) {
	h := newAppsHarness(t)
	// A recipe whose tools authenticate with its bootstrap's api_token.
	r := *h.g.recipes["anythingllm"]
	r.Tools = recipes.Tools{OpenAPI: &recipes.OpenAPI{Path: "/openapi.json", Port: "http",
		Auth: &recipes.OpenAPIAuth{Header: "Authorization", Prefix: "Bearer ", From: "output.api_token"}}}
	h.g.recipes["anythingllm"] = &r
	id, _ := bootstrapped(t, h)
	v, err := h.g.secrets.Get(context.Background(), AppToolBundle("chat"), "api_token")
	if err != nil || string(v) != apiTokenValue {
		t.Fatalf("tool secret %q %v", v, err)
	}
	if _, err := h.g.secrets.Get(context.Background(), AppToolBundle("chat"), "admin_password"); err == nil {
		t.Fatal("the admin password is a tool secret")
	}
	h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", map[string]any{"state": "removed", "purged": true})
	if _, err := h.g.secrets.Get(context.Background(), AppToolBundle("chat"), "api_token"); err == nil {
		t.Fatal("purge kept the tool secret")
	}
	// Nobody may register a bundle in the apps' tool names.
	b := fakeBundle()
	b.Name = "app-chat"
	for i := range b.Tools {
		b.Tools[i].Name = "app-chat." + strings.SplitN(b.Tools[i].Name, ".", 2)[1]
	}
	for k, v := range b.Scopes {
		for i := range v {
			v[i] = "app-chat." + strings.SplitN(v[i], ".", 2)[1]
		}
		b.Scopes[k] = v
	}
	if err := h.g.RegisterBundle(context.Background(), b); err == nil || !strings.Contains(err.Error(), "kept for apps") {
		t.Fatalf("register app-chat: %v", err)
	}
}

func TestDeletingTheRecordDropsTheToolToken(t *testing.T) {
	h := newAppsHarness(t)
	r := *h.g.recipes["anythingllm"]
	r.Tools = recipes.Tools{OpenAPI: &recipes.OpenAPI{Path: "/openapi.json", Port: "http",
		Auth: &recipes.OpenAPIAuth{Header: "Authorization", Prefix: "Bearer ", From: "output.api_token"}}}
	h.g.recipes["anythingllm"] = &r
	id, _ := bootstrapped(t, h)
	h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", map[string]any{"state": "removed"})
	if code, _, raw := h.do(t, h.operator, "DELETE", "/api/apps/"+id, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", code, raw)
	}
	if _, err := h.g.secrets.Get(context.Background(), AppToolBundle("chat"), "api_token"); err == nil {
		t.Fatal("the record went, the token stayed")
	}
}

func TestLegacySetupShowsOnTheRecord(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "status", "uptime-kuma")
	if code, _, raw := h.do(t, h.agent, "PUT", "/api/apps/"+id+"/generated/status.setup_legacy", map[string]string{"value": "2026-12-04T00:00:00Z"}); code != http.StatusNoContent {
		t.Fatalf("legacy: %d %s", code, raw)
	}
	if _, m, _ := h.do(t, h.operator, "GET", "/api/apps/"+id, nil); m["setup"] != "legacy" {
		t.Fatalf("record %v", m)
	}
}

func TestNeedsSetupAndPublish(t *testing.T) {
	h := newAppsHarness(t)
	kuma := h.createApp(t, "status", "uptime-kuma")
	body := map[string]any{"kind": "recipe", "action": "publish", "app": kuma}
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", body); code != http.StatusConflict || !strings.Contains(raw, "waiting for its setup") {
		t.Fatalf("publish of a new app: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+kuma+"/status", map[string]any{"state": "needs-setup", "message": "finish the setup"}); code != 200 {
		t.Fatalf("needs-setup: %d %s", code, raw)
	}
	_, m, _ := h.do(t, h.operator, "GET", "/api/apps/"+kuma, nil)
	if m["state"] != "needs-setup" || m["placed"] != true {
		t.Fatalf("record %v", m)
	}
	// It is on the box: its record cannot be deleted.
	if code, _, _ := h.do(t, h.operator, "DELETE", "/api/apps/"+kuma, nil); code != http.StatusConflict {
		t.Fatalf("delete: %d", code)
	}
	if code, m, raw := h.do(t, h.operator, "POST", "/api/installs", body); code != http.StatusCreated || m["action"] != "publish" {
		t.Fatalf("publish: %d %s", code, raw)
	}
	// Publish is for manual setups only, and only for apps.
	chat := h.createApp(t, "chat", "anythingllm")
	h.do(t, h.operator, "PUT", "/api/apps/"+chat+"/secrets/openai.key", map[string]string{"value": openAIValue})
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "publish", "app": chat}); code != http.StatusBadRequest || !strings.Contains(raw, "sets itself up") {
		t.Fatalf("publish of open-webui: %d %s", code, raw)
	}
	if code, _, _ := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"action": "publish", "bundle": "gitea"}); code != http.StatusBadRequest {
		t.Fatalf("publish of a bundle: %d", code)
	}
}
