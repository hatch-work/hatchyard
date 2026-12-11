package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type apiHarness struct {
	g        *Gateway
	srv      *httptest.Server
	operator string
	reader   string
}

func newAPIHarness(t *testing.T) apiHarness {
	t.Helper()
	g := gatewayWithSecrets(t)
	ctx := context.Background()
	if err := g.RegisterBundle(ctx, fakeBundle()); err != nil {
		t.Fatal(err)
	}
	operator, _, err := g.CreateKey(ctx, "ops", []string{OperatorGrant})
	if err != nil {
		t.Fatal(err)
	}
	reader, _, _ := g.CreateKey(ctx, "reader", []string{"fake:read"})
	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)
	return apiHarness{g: g, srv: srv, operator: operator, reader: reader}
}

func (h apiHarness) do(t *testing.T, key, method, path string, body any) (int, map[string]any, string) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	req, _ := http.NewRequest(method, h.srv.URL+path, &buf)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := readAll(resp)
	var m map[string]any
	json.Unmarshal([]byte(raw), &m)
	return resp.StatusCode, m, raw
}

func TestAPIRequiresAnOperatorKey(t *testing.T) {
	h := newAPIHarness(t)
	code, m, _ := h.do(t, h.reader, "GET", "/api/keys", nil)
	if code != http.StatusForbidden || m["error"] != "this key is not an operator key" {
		t.Fatalf("reader on the API: %d %v", code, m)
	}
	code, _, _ = h.do(t, "hy_nope", "GET", "/api/keys", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("unknown key on the API: %d", code)
	}
}

func TestAPIKeysLifecycle(t *testing.T) {
	h := newAPIHarness(t)
	code, m, _ := h.do(t, h.operator, "POST", "/api/keys", map[string]any{"name": "claude", "grants": []string{"fake:read"}})
	if code != http.StatusCreated || !strings.HasPrefix(m["key"].(string), "hy_") || m["name"] != "claude" {
		t.Fatalf("create key: %d %v", code, m)
	}
	code, m, _ = h.do(t, h.operator, "POST", "/api/keys", map[string]any{"name": "claude", "grants": []string{"fake:fly"}})
	if code != http.StatusBadRequest || !strings.Contains(m["error"].(string), "valid scopes for fake") {
		t.Fatalf("bad grant: %d %v", code, m)
	}
	code, _, raw := h.do(t, h.operator, "GET", "/api/keys", nil)
	if code != 200 || !strings.Contains(raw, `"name":"claude"`) || strings.Contains(raw, "hy_") {
		t.Fatalf("list keys: %d %s", code, raw)
	}
	code, _, _ = h.do(t, h.operator, "DELETE", "/api/keys/claude", nil)
	if code != http.StatusNoContent {
		t.Fatalf("revoke: %d", code)
	}
	code, m, _ = h.do(t, h.operator, "DELETE", "/api/keys/ghost", nil)
	if code != http.StatusNotFound || !strings.Contains(m["error"].(string), "ghost") {
		t.Fatalf("revoke missing: %d %v", code, m)
	}
}

func TestAPIBundlesLifecycle(t *testing.T) {
	h := newAPIHarness(t)
	body := map[string]any{
		"name": "gitea",
		"tools": []map[string]any{{"name": "gitea.repo_get", "description": "Read a repository", "input_schema": map[string]any{"type": "object"},
			"upstream": map[string]any{"kind": "http", "method": "GET", "url": "https://gitea.example/api/v1/repos/{owner}/{repo}"}}},
		"scopes": map[string][]string{"read": {"gitea.repo_get"}},
	}
	code, m, _ := h.do(t, h.operator, "POST", "/api/bundles", body)
	if code != http.StatusCreated {
		t.Fatalf("register: %d %v", code, m)
	}
	body["scopes"] = map[string][]string{"read": {"gitea.nope"}}
	code, m, _ = h.do(t, h.operator, "POST", "/api/bundles", body)
	if code != http.StatusBadRequest || !strings.Contains(m["error"].(string), "gitea.nope") {
		t.Fatalf("bad bundle: %d %v", code, m)
	}
	code, _, raw := h.do(t, h.operator, "GET", "/api/bundles", nil)
	if code != 200 || !strings.Contains(raw, `"gitea.repo_get"`) || !strings.Contains(raw, `"fake.echo"`) {
		t.Fatalf("list: %d %s", code, raw)
	}
	code, _, _ = h.do(t, h.operator, "DELETE", "/api/bundles/gitea", nil)
	if code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if _, ok := h.g.Tool("gitea.repo_get"); ok {
		t.Fatal("tool survived the delete")
	}
	code, _, _ = h.do(t, h.operator, "DELETE", "/api/bundles/gitea", nil)
	if code != http.StatusNotFound {
		t.Fatalf("delete missing: %d", code)
	}
}

func TestAPISecretsAndCalls(t *testing.T) {
	h := newAPIHarness(t)
	code, _, _ := h.do(t, h.operator, "PUT", "/api/secrets/gitea/api-token", map[string]any{"value": "tok-123"})
	if code != http.StatusNoContent {
		t.Fatalf("put secret: %d", code)
	}
	code, m, _ := h.do(t, h.operator, "GET", "/api/secrets/gitea/api-token", nil)
	if code != 200 || m["value"] != "tok-123" {
		t.Fatalf("get secret: %d %v", code, m)
	}
	code, _, _ = h.do(t, h.operator, "GET", "/api/secrets/gitea/missing", nil)
	if code != http.StatusNotFound {
		t.Fatalf("missing secret: %d", code)
	}
	code, _, _ = h.do(t, h.operator, "DELETE", "/api/secrets/gitea/api-token", nil)
	if code != http.StatusNoContent {
		t.Fatalf("delete secret: %d", code)
	}
	code, _, raw := h.do(t, h.operator, "GET", "/api/calls?client=ops&limit=10", nil)
	if code != 200 || !strings.Contains(raw, `"tool":"secrets.get"`) || strings.Contains(raw, "tok-123") {
		t.Fatalf("calls: %d %s", code, raw)
	}
	code, _, _ = h.do(t, h.operator, "GET", "/api/calls?since=not-a-time", nil)
	if code != http.StatusBadRequest {
		t.Fatalf("bad since: %d", code)
	}
	code, _, _ = h.do(t, h.operator, "GET", "/api/nothing", nil)
	if code != http.StatusNotFound {
		t.Fatalf("unknown route: %d", code)
	}
}

// Key and secret changes each leave a call row naming the acting key and
// what was changed, never a secret's value or a key's token.
func TestAPIKeyAndSecretChangesAreAudited(t *testing.T) {
	h := newAPIHarness(t)
	_, m, _ := h.do(t, h.operator, "POST", "/api/keys", map[string]any{"name": "claude", "grants": []string{"fake:read"}})
	token, _ := m["key"].(string)
	if token == "" {
		t.Fatalf("create key: %v", m)
	}
	h.do(t, h.operator, "POST", "/api/keys", map[string]any{"name": "bad", "grants": []string{"fake:fly"}})
	h.do(t, h.operator, "DELETE", "/api/keys/claude", nil)
	h.do(t, h.operator, "DELETE", "/api/keys/ghost", nil)
	h.do(t, h.operator, "PUT", "/api/secrets/gitea/api-token", map[string]any{"value": "tok-123"})
	h.do(t, h.operator, "DELETE", "/api/secrets/gitea/api-token", nil)

	code, _, raw := h.do(t, h.operator, "GET", "/api/calls?client=ops&limit=50", nil)
	if code != 200 {
		t.Fatalf("calls: %d %s", code, raw)
	}
	if strings.Contains(raw, "tok-123") || strings.Contains(raw, token) {
		t.Fatalf("a secret or a token reached the call record: %s", raw)
	}
	var calls []Call
	if err := json.Unmarshal([]byte(raw), &calls); err != nil {
		t.Fatalf("calls: %v %s", err, raw)
	}
	type row struct {
		tool, args string
		status     Status
	}
	got := map[row]bool{}
	for _, c := range calls {
		if c.KeyName != "ops" {
			t.Errorf("row %+v: key %q, want ops", c, c.KeyName)
		}
		got[row{c.Tool, c.ArgsSummary, c.Status}] = true
	}
	for _, want := range []row{
		{"keys.create", `{"name":"claude"}`, StatusOK},
		{"keys.create", `{"name":"bad"}`, StatusHandlerError},
		{"keys.revoke", `{"name":"claude"}`, StatusOK},
		{"keys.revoke", `{"name":"ghost"}`, StatusHandlerError},
		{"secrets.put", `{"bundle":"gitea","name":"api-token"}`, StatusOK},
		{"secrets.delete", `{"bundle":"gitea","name":"api-token"}`, StatusOK},
	} {
		if !got[want] {
			t.Errorf("no row %+v in %s", want, raw)
		}
	}
}

func TestNameSummaryEscapesAndCuts(t *testing.T) {
	if got := nameSummary("name", `a"b`); got != `{"name":"a\"b"}` {
		t.Errorf("got %s", got)
	}
	got := nameSummary("name", strings.Repeat("x", 500))
	var m map[string]string
	if err := json.Unmarshal([]byte(got), &m); err != nil || len(m["name"]) != maxAuditName {
		t.Errorf("got %s (%v)", got, err)
	}
}
