package gateway

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// wireToken is a bootstrap output of the giving app; only the agent may
// ever see it, in the taking app's values.
const wireToken = "anythingllm-api-token-0123456789abcdef"

func (h appsHarness) createWired(t *testing.T, name, recipe string, wires ...map[string]string) (int, map[string]any, string) {
	t.Helper()
	return h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": name, "recipe": recipe, "size": "small", "wires": wires})
}

// A wire takes a value of another app on the stack: the gateway checks it,
// keeps where it comes from and never the value, opens it for the agent
// only, lets nobody overwrite it, and tells the engine which app may reach
// which port.
func TestAppWires(t *testing.T) {
	h := newAppsHarness(t)
	docs := h.createApp(t, "docs", "anythingllm")
	port := 3001 // anythingllm's main port

	code, m, raw := h.createWired(t, "chat", "open-webui", map[string]string{"to": "config.openai_base_url", "from": docs, "value": "url"})
	if code != http.StatusCreated {
		t.Fatalf("chat: %d %s", code, raw)
	}
	chat := m["id"].(string)
	if cfg := m["config"].(map[string]any); cfg["openai_base_url"] != fmt.Sprintf("http://docs.app-docs.svc:%d", port) {
		t.Fatalf("the url setting: %v", cfg)
	}
	code, m, raw = h.createWired(t, "news", "listmonk", map[string]string{"to": "settings.admin_password", "from": docs, "value": "api_token"})
	if code != http.StatusCreated {
		t.Fatalf("mail: %d %s", code, raw)
	}
	mail := m["id"].(string)
	ws, _ := m["wires"].([]any)
	if len(ws) != 1 || ws[0].(map[string]any)["port"] != float64(port) || ws[0].(map[string]any)["from"] != docs {
		t.Fatalf("mail's wires: %s", raw)
	}

	// The giving app names who may reach it, and on which port.
	_, m, raw = h.do(t, h.operator, "GET", "/api/apps/"+docs, nil)
	peers, _ := m["reached_by"].([]any)
	if len(peers) != 2 || !strings.Contains(raw, chat) || !strings.Contains(raw, mail) || peers[0].(map[string]any)["port"] != float64(port) {
		t.Fatalf("docs reached by: %s", raw)
	}
	if code, _, raw := h.do(t, h.operator, "GET", "/api/apps", nil); code != 200 || !strings.Contains(raw, `"reached_by"`) {
		t.Fatalf("list: %d %s", code, raw)
	}

	// Nobody overwrites a wired value; a value the recipe needs is there.
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/apps/"+mail+"/secrets/settings.admin_password", map[string]string{"value": "a-password-of-my-own"}); code != http.StatusConflict || !strings.Contains(raw, "comes from app docs") {
		t.Fatalf("put over a wire: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "add", "app": mail}); code != http.StatusAccepted && code != http.StatusCreated {
		t.Fatalf("queue mail: %d %s", code, raw)
	}

	// Before docs finished its setup the agent is told to wait for it.
	code, _, raw = h.do(t, h.agent, "GET", "/api/apps/"+mail+"/secrets", nil)
	if code != http.StatusConflict || !strings.Contains(raw, "first-run setup has not finished") {
		t.Fatalf("before docs' setup: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.agent, "PUT", "/api/apps/"+docs+"/outputs/docs.api_token", map[string]string{"value": wireToken}); code != http.StatusNoContent {
		t.Fatalf("docs' output: %d %s", code, raw)
	}
	code, m, raw = h.do(t, h.agent, "GET", "/api/apps/"+mail+"/secrets", nil)
	if code != 200 {
		t.Fatalf("agent: %d %s", code, raw)
	}
	if creds := m["creds"].(map[string]any)["settings"].(map[string]any); creds["admin_password"] != wireToken {
		t.Fatalf("the wired value: %s", raw)
	}
	// No other answer holds it.
	for _, path := range []string{"/api/apps/" + mail, "/api/apps/" + docs, "/api/apps", "/api/calls?limit=100"} {
		_, _, raw := h.do(t, h.operator, "GET", path, nil)
		noValue(t, path, raw, wireToken)
	}
	if code, _, raw := h.do(t, h.operator, "GET", "/api/apps/"+mail+"/secrets", nil); code == http.StatusOK {
		t.Fatalf("operator read the values: %s", raw)
	}
}

func TestAppWiresRefused(t *testing.T) {
	h := newAppsHarness(t)
	docs := h.createApp(t, "docs", "anythingllm")
	kuma := h.createApp(t, "status", "uptime-kuma")
	for _, tc := range []struct {
		recipe string
		wires  []map[string]string
		want   string
	}{
		{"listmonk", []map[string]string{{"to": "settings.admin_password", "from": strings.Repeat("0", 32), "value": "api_token"}}, "there is no app"},
		{"listmonk", []map[string]string{{"to": "settings.admin_password", "from": "docs", "value": "api_token"}}, "must be an app id"},
		{"listmonk", []map[string]string{{"to": "settings.admin_password", "from": docs, "value": "admin_password"}}, "admin login goes only"},
		{"listmonk", []map[string]string{{"to": "settings.admin_password", "from": docs, "value": "nothing"}}, "gives no nothing"},
		{"listmonk", []map[string]string{{"to": "config.timezone", "from": docs, "value": "api_token"}}, "takes only an address"},
		{"listmonk", []map[string]string{{"to": "settings.admin_password", "from": kuma, "value": "url"}}, "set up by hand"},
		{"listmonk", []map[string]string{{"to": "settings.admin_password", "from": docs, "value": "api_token"}, {"to": "settings.admin_password", "from": docs, "value": "url"}}, "wired twice"},
		{"ghost", []map[string]string{{"to": "mail.host", "from": docs, "value": "host"}}, "only partly wired"},
		{"open-webui", []map[string]string{{"to": "openai.key", "from": docs, "value": "api_token"}}, "does not fit"},
	} {
		code, _, raw := h.createWired(t, "taker", tc.recipe, tc.wires...)
		if code != http.StatusBadRequest || !strings.Contains(raw, tc.want) {
			t.Errorf("%s %v: %d %s, want 400 with %q", tc.recipe, tc.wires, code, raw, tc.want)
		}
	}

	// Only from an app recorded with it: never from one already installed.
	if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+docs+"/status", map[string]any{"state": "running"}); code != http.StatusOK {
		t.Fatalf("report: %d %s", code, raw)
	}
	code, _, raw := h.createWired(t, "taker", "listmonk", map[string]string{"to": "settings.admin_password", "from": docs, "value": "api_token"})
	if code != http.StatusConflict || !strings.Contains(raw, "already installed") {
		t.Fatalf("from a running app: %d %s", code, raw)
	}
}
