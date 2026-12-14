package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// openAIValue is a credential value no answer may ever hold.
const openAIValue = "sk-test-credential-value-0123456789abcdef"

type appsHarness struct {
	apiHarness
	agent string
}

func newAppsHarness(t *testing.T) appsHarness {
	t.Helper()
	h := newAPIHarness(t)
	agent, hash := NewKey()
	if err := h.g.BootstrapAgentKey(context.Background(), hash); err != nil {
		t.Fatal(err)
	}
	if err := h.g.RegisterBundle(context.Background(), AppsBundle(h.g)); err != nil {
		t.Fatal(err)
	}
	return appsHarness{apiHarness: h, agent: agent}
}

func (h appsHarness) createApp(t *testing.T, name, recipe string) string {
	t.Helper()
	code, m, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": name, "recipe": recipe, "size": "small"})
	if code != http.StatusCreated {
		t.Fatalf("create %s: %d %s", name, code, raw)
	}
	return m["id"].(string)
}

// noValue fails when raw holds a credential or generated value.
func noValue(t *testing.T, what, raw string, values ...string) {
	t.Helper()
	for _, v := range append(values, openAIValue) {
		if strings.Contains(raw, v) {
			t.Fatalf("%s shows a value: %s", what, raw)
		}
	}
}

func TestAppsCreateListGetDelete(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "status", "uptime-kuma")
	code, m, raw := h.do(t, h.operator, "GET", "/api/apps/"+id, nil)
	if code != 200 || m["name"] != "status" || m["namespace"] != "app-status" || m["state"] != "new" || m["recipe_sha256"] == "" {
		t.Fatalf("get: %d %s", code, raw)
	}
	if strings.Contains(raw, "hash_key") {
		t.Fatalf("the hash key is shown: %s", raw)
	}
	code, _, raw = h.do(t, h.operator, "GET", "/api/apps", nil)
	if code != 200 || !strings.Contains(raw, `"status"`) || strings.Contains(raw, "hash_key") {
		t.Fatalf("list: %d %s", code, raw)
	}
	// The same name twice is a conflict.
	if code, _, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "status", "recipe": "uptime-kuma"}); code != http.StatusConflict {
		t.Fatalf("second create: %d %s", code, raw)
	}
	if code, _, _ := h.do(t, h.operator, "DELETE", "/api/apps/"+id, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if code, _, _ := h.do(t, h.operator, "GET", "/api/apps/"+id, nil); code != http.StatusNotFound {
		t.Fatalf("get after delete: %d", code)
	}
}

func TestAppsCreateRefusesBadInput(t *testing.T) {
	h := newAppsHarness(t)
	for _, tc := range []struct {
		body map[string]any
		want string
	}{
		{map[string]any{"name": "Bad_Name", "recipe": "uptime-kuma"}, "app name"},
		{map[string]any{"name": strings.Repeat("a", MaxAppName+1), "recipe": "uptime-kuma"}, "app name"},
		{map[string]any{"name": "yard", "recipe": "uptime-kuma"}, "keeps for itself"},
		{map[string]any{"name": "x", "recipe": "nope"}, "no recipe named nope"},
		{map[string]any{"name": "x", "recipe": "uptime-kuma", "size": "huge"}, "no size"},
		{map[string]any{"name": "x", "recipe": "uptime-kuma", "config": map[string]string{"nope": "1"}}, "no setting"},
		{map[string]any{"name": "x", "recipe": "open-webui", "config": map[string]string{"enable_signup": "maybe"}}, "enable_signup"},
	} {
		code, _, raw := h.do(t, h.operator, "POST", "/api/apps", tc.body)
		if code != http.StatusBadRequest || !strings.Contains(raw, tc.want) {
			t.Errorf("%v: %d %s, want 400 with %q", tc.body, code, raw, tc.want)
		}
	}
}

func TestAppCredentialsGoInNeverOutExceptToTheAgent(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "chat", "open-webui")
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/apps/"+id+"/secrets/openai.key", map[string]string{"value": openAIValue}); code != http.StatusNoContent {
		t.Fatalf("put: %d %s", code, raw)
	}
	// A field the recipe does not read is refused.
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/apps/"+id+"/secrets/openai.org", map[string]string{"value": "x"}); code != http.StatusBadRequest {
		t.Fatalf("put of an unread field: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/apps/"+id+"/secrets/openai.key", map[string]string{"value": strings.Repeat("a", maxAppValue+1)}); code != http.StatusBadRequest {
		t.Fatalf("put of a huge value: %d %s", code, raw)
	}
	// The record names the field, never the value.
	_, m, raw := h.do(t, h.operator, "GET", "/api/apps/"+id, nil)
	noValue(t, "get", raw)
	if creds, _ := m["credentials"].([]any); len(creds) != 1 || creds[0] != "openai.key" {
		t.Fatalf("credentials = %v", m["credentials"])
	}
	// The operator key cannot read the values back, by any route.
	for _, path := range []string{"/api/apps/" + id + "/secrets", "/api/secrets/app/" + id, "/api/secrets/app%2F" + id + "/cred.openai.key"} {
		code, _, raw := h.do(t, h.operator, "GET", path, nil)
		if code == http.StatusOK {
			t.Fatalf("operator GET %s: %d %s", path, code, raw)
		}
		noValue(t, "operator GET "+path, raw)
	}
	// An AI key cannot either.
	if code, _, raw := h.do(t, h.reader, "GET", "/api/apps/"+id+"/secrets", nil); code != http.StatusForbidden {
		t.Fatalf("reader: %d %s", code, raw)
	}
	// The agent key can, and only that.
	code, m, raw := h.do(t, h.agent, "GET", "/api/apps/"+id+"/secrets", nil)
	if code != 200 || !strings.Contains(raw, openAIValue) || m["hash_key"] == "" {
		t.Fatalf("agent: %d %s", code, raw)
	}
	for _, path := range []string{"/api/apps", "/api/keys", "/api/installs/next"} {
		if code, _, _ := h.do(t, h.agent, "GET", path, nil); code != http.StatusForbidden {
			t.Fatalf("agent key on %s: %d, want 403", path, code)
		}
	}
	// No audit row holds the value.
	calls, _ := h.g.Calls(context.Background(), CallFilter{Limit: 1000})
	for _, c := range calls {
		noValue(t, "audit row", c.ArgsSummary+c.Error)
	}
	var sawFetch bool
	for _, c := range calls {
		sawFetch = sawFetch || (c.Tool == "apps.secrets.get" && c.KeyName == AgentKeyName)
	}
	if !sawFetch {
		t.Fatal("the agent's read was not audited")
	}
}

func TestAgentGrantCannotBeMadeThroughTheAPI(t *testing.T) {
	h := newAppsHarness(t)
	code, _, raw := h.do(t, h.operator, "POST", "/api/keys", map[string]any{"name": "sneaky", "grants": []string{AgentGrant}})
	if code == http.StatusCreated {
		t.Fatalf("an operator made an agent key: %s", raw)
	}
}

func TestBootstrapAgentKeyReplacesTheOldOne(t *testing.T) {
	h := newAppsHarness(t)
	ctx := context.Background()
	if err := h.g.BootstrapAgentKey(ctx, HashKey(h.agent)); err != nil {
		t.Fatalf("same hash again: %v", err)
	}
	fresh, hash := NewKey()
	if err := h.g.BootstrapAgentKey(ctx, hash); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.Authenticate(ctx, h.agent); err == nil {
		t.Fatal("the old agent key still works")
	}
	k, err := h.g.Authenticate(ctx, fresh)
	if err != nil || !IsAgent(k) || k.IsOperator() {
		t.Fatalf("new agent key: %+v %v", k, err)
	}
}

func TestQueueRecipeNeedsBoundCredentials(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "chat", "open-webui")
	body := map[string]any{"kind": "recipe", "action": "add", "app": id}
	code, _, raw := h.do(t, h.operator, "POST", "/api/installs", body)
	if code != http.StatusBadRequest || !strings.Contains(raw, "openai.key") || !strings.Contains(raw, "console") {
		t.Fatalf("queue without credentials: %d %s", code, raw)
	}
	h.do(t, h.operator, "PUT", "/api/apps/"+id+"/secrets/openai.key", map[string]string{"value": openAIValue})
	code, m, raw := h.do(t, h.operator, "POST", "/api/installs", body)
	if code != http.StatusCreated || m["kind"] != "recipe" || m["app"] != id || m["recipe"] != "open-webui@0.13.5" {
		t.Fatalf("queue: %d %s", code, raw)
	}
	noValue(t, "queued request", raw)
	// One open request per app.
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", body); code != http.StatusConflict {
		t.Fatalf("second request: %d %s", code, raw)
	}
	// Settings come from the record, never the request.
	other := h.createApp(t, "status", "uptime-kuma")
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "add", "app": other, "set": map[string]string{"a": "b"}}); code != http.StatusBadRequest {
		t.Fatalf("set on a recipe request: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "add", "app": "0123456789abcdef0123456789abcdef"}); code != http.StatusNotFound {
		t.Fatalf("unknown app: %d %s", code, raw)
	}
	// The agent gets the request with its kind.
	code, m, raw = h.do(t, h.operator, "GET", "/api/installs/next?wait=0s", nil)
	if code != 200 || m["kind"] != "recipe" || m["app"] != id {
		t.Fatalf("next: %d %s", code, raw)
	}
	// A running app cannot be deleted.
	if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", map[string]any{"state": "running", "hosts": []string{"chat.example.com"}}); code != 200 {
		t.Fatalf("status: %d %s", code, raw)
	}
	if code, _, _ := h.do(t, h.operator, "DELETE", "/api/apps/"+id, nil); code != http.StatusConflict {
		t.Fatalf("delete of a running app: %d", code)
	}
}

func TestReportAppRemovedDropsValues(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "chat", "open-webui")
	h.do(t, h.operator, "PUT", "/api/apps/"+id+"/secrets/openai.key", map[string]string{"value": openAIValue})
	if code, _, raw := h.do(t, h.agent, "PUT", "/api/apps/"+id+"/generated/chat-d-db.password", map[string]string{"value": "generated-password-value"}); code != http.StatusNoContent {
		t.Fatalf("generated: %d %s", code, raw)
	}
	// Only the agent may store generated values or report state.
	if code, _, _ := h.do(t, h.operator, "PUT", "/api/apps/"+id+"/generated/chat.session_key", map[string]string{"value": "x"}); code != http.StatusForbidden {
		t.Fatalf("operator generated: %d", code)
	}
	if code, _, _ := h.do(t, h.operator, "POST", "/api/apps/"+id+"/status", map[string]any{"state": "running"}); code != http.StatusForbidden {
		t.Fatalf("operator status: %d", code)
	}
	if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", map[string]any{"state": "bogus"}); code != http.StatusBadRequest {
		t.Fatalf("bad state: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", map[string]any{"state": "running", "hosts": []string{"bad host"}}); code != http.StatusBadRequest {
		t.Fatalf("bad host: %d %s", code, raw)
	}
	// Removed without purge: credentials go, generated values stay for the kept data.
	h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", map[string]any{"state": "removed"})
	_, m, raw := h.do(t, h.agent, "GET", "/api/apps/"+id+"/secrets", nil)
	if strings.Contains(raw, openAIValue) || !strings.Contains(raw, "generated-password-value") {
		t.Fatalf("after remove: %s", raw)
	}
	_ = m
	// Purged: everything goes.
	h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", map[string]any{"state": "removed", "purged": true})
	if _, _, raw := h.do(t, h.agent, "GET", "/api/apps/"+id+"/secrets", nil); strings.Contains(raw, "generated-password-value") {
		t.Fatalf("after purge: %s", raw)
	}
	// A removed app can be deleted, with its values.
	if code, _, _ := h.do(t, h.operator, "DELETE", "/api/apps/"+id, nil); code != http.StatusNoContent {
		t.Fatalf("delete removed app: %d", code)
	}
}

// appsSession is an MCP session for a box key with grants that acts as an
// admin, so what it asks for goes live at once (heldSession is one whose
// changes wait for approval).
func appsSession(t *testing.T, h appsHarness, grants ...string) *mcp.ClientSession {
	t.Helper()
	return keySession(t, h, model.ChangeModeAdmin, grants...)
}

// heldSession is an MCP session for a box key with grants whose changes
// wait for approval.
func heldSession(t *testing.T, h appsHarness, grants ...string) *mcp.ClientSession {
	t.Helper()
	return keySession(t, h, model.ChangeModeRequest, grants...)
}

func keySession(t *testing.T, h appsHarness, mode string, grants ...string) *mcp.ClientSession {
	t.Helper()
	name := "ai-" + strings.ReplaceAll(strings.Join(grants, "-"), ":", "-")
	if mode == model.ChangeModeRequest {
		name = "held-" + name
	}
	key, _, err := h.g.CreateKey(context.Background(), name, grants)
	if err != nil {
		t.Fatal(err)
	}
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

func callText(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}

func TestAppsToolsFollowScopes(t *testing.T) {
	h := newAppsHarness(t)
	ctx := context.Background()
	read := appsSession(t, h, "apps:read")
	list, err := read.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := toolNames(list); !strings.Contains(got, "apps.get,apps.incidents,apps.list") || strings.Contains(got, "apps.install") {
		t.Fatalf("read sees %q", got)
	}
	if text, isErr := callText(t, read, "apps.install", map[string]any{"recipe": "uptime-kuma", "name": "status"}); !isErr || !strings.Contains(text, "no grant") {
		t.Fatalf("read installs: %q", text)
	}

	deploy := appsSession(t, h, "apps:deploy")
	text, isErr := callText(t, deploy, "apps.install", map[string]any{"recipe": "uptime-kuma", "name": "status", "size": "small"})
	if isErr || !strings.Contains(text, "queued") {
		t.Fatalf("deploy installs: %q", text)
	}
	if text, isErr := callText(t, deploy, "apps.remove", map[string]any{"name": "status"}); !isErr || !strings.Contains(text, "no grant") {
		t.Fatalf("deploy removes: %q", text)
	}
	// The AI cannot bind a credential: a recipe that needs one is refused
	// until a person binds it in the console, and the tool has no field for it.
	text, isErr = callText(t, deploy, "apps.install", map[string]any{"recipe": "open-webui", "name": "chat", "config": map[string]any{"enable_signup": "false"}})
	if !isErr || !strings.Contains(text, "console") {
		t.Fatalf("install without a bound credential: %q", text)
	}
	text, isErr = callText(t, deploy, "apps.install", map[string]any{"recipe": "uptime-kuma", "name": "other", "credentials": map[string]any{"openai": openAIValue}})
	if !isErr {
		t.Fatalf("extra arguments were taken: %q", text)
	}

	// Once a person bound it (the record and the value come from the console), the AI may deploy it.
	app, err := h.g.AppByName(ctx, "chat")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.PutAppCredential(ctx, "ops", app.ID, "openai.key", []byte(openAIValue)); err != nil {
		t.Fatal(err)
	}
	text, isErr = callText(t, deploy, "apps.install", map[string]any{"recipe": "open-webui", "name": "chat"})
	if isErr {
		t.Fatalf("install after binding: %q", text)
	}
	noValue(t, "apps.install", text)
	text, _ = callText(t, read, "apps.get", map[string]any{"name": "chat"})
	if !strings.Contains(text, `"credentials_bound":["openai"]`) {
		t.Fatalf("apps.get: %q", text)
	}
	noValue(t, "apps.get", text)
	text, _ = callText(t, read, "apps.list", map[string]any{})
	noValue(t, "apps.list", text)
	if strings.Contains(text, app.ID) {
		t.Fatalf("apps.list shows the app id: %q", text)
	}

	admin := appsSession(t, h, "apps:admin")
	if text, isErr := callText(t, admin, "apps.remove", map[string]any{"name": "status"}); isErr {
		// The add for status is still open; a remove waits its turn.
		if !strings.Contains(text, "already waiting") {
			t.Fatalf("admin removes: %q", text)
		}
	}
	calls, _ := h.g.Calls(ctx, CallFilter{Limit: 1000})
	for _, c := range calls {
		noValue(t, "audit row", c.ArgsSummary+c.Error)
	}
}

// apps.list leaves out an app removed with its data, and shows one whose
// data is kept with no deletion day: an older agent's day is not true any
// more, so it is worded away.
func TestAppsListLeavesOutPurgedApps(t *testing.T) {
	h := newAppsHarness(t)
	kept := h.createApp(t, "kept", "uptime-kuma")
	purged := h.createApp(t, "purged", "uptime-kuma")
	for id, body := range map[string]map[string]any{
		kept:   {"state": "removed", "data_kept": true, "message": "removed; the data is kept until 2026-12-18"},
		purged: {"state": "removed", "purged": true, "message": "removed with its data"},
	} {
		if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", body); code != http.StatusOK {
			t.Fatalf("report: %d %s", code, raw)
		}
	}
	read := appsSession(t, h, "apps:read")
	text, isErr := callText(t, read, "apps.list", map[string]any{})
	if isErr || strings.Contains(text, `"purged"`) || !strings.Contains(text, `"name":"kept"`) ||
		!strings.Contains(text, `"data_kept":true`) || strings.Contains(text, "data_kept_until") || strings.Contains(text, "2026-12-18") ||
		!strings.Contains(text, "removed; its data is kept until you delete it") {
		t.Fatalf("apps.list: %s", text)
	}
	if text, isErr := callText(t, read, "apps.get", map[string]any{"name": "purged"}); !isErr || !strings.Contains(text, "removed with its data") {
		t.Fatalf("apps.get of a purged app: %s", text)
	}
}
