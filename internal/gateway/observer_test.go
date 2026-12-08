package gateway

import (
	"context"
	"net/http"
	"testing"
)

// An observer key reads the audit log, the latest scans, the apps, the
// bundles and the install id, and nothing else: no write, no key list, no
// secret, no app by id.
func TestObserverKeyReadsOnly(t *testing.T) {
	h := newAPIHarness(t)
	ctx := context.Background()
	observer, k, err := h.g.CreateKey(ctx, "console-overview", []string{ObserverGrant, "fake:read"})
	if err != nil {
		t.Fatal(err)
	}
	if !k.IsObserver() || k.IsOperator() {
		t.Fatalf("grants %v", k.Grants)
	}
	for _, path := range []string{"/api/calls", "/api/calls/page", "/api/calls/stats", "/api/scans/latest", "/api/apps", "/api/bundles", "/api/install"} {
		if code, _, raw := h.do(t, observer, "GET", path, nil); code != http.StatusOK {
			t.Errorf("observer GET %s: %d %s", path, code, raw)
		}
	}
	refused := []struct{ method, path string }{
		{"GET", "/api/keys"},
		{"POST", "/api/keys"},
		{"DELETE", "/api/keys/reader"},
		{"GET", "/api/secrets/fake/token"},
		{"PUT", "/api/secrets/fake/token"},
		{"POST", "/api/bundles"},
		{"DELETE", "/api/bundles/fake"},
		{"GET", "/api/installs"},
		{"POST", "/api/installs"},
		{"POST", "/api/apps"},
		{"GET", "/api/apps/0123456789abcdef0123456789abcdef"},
		{"GET", "/api/apps/0123456789abcdef0123456789abcdef/secrets"},
		{"POST", "/api/registry/tokens"},
		{"GET", "/api/calls/"},
		{"POST", "/api/calls"},
	}
	for _, rq := range refused {
		code, _, _ := h.do(t, observer, rq.method, rq.path, map[string]any{"name": "x", "grants": []string{"operator"}})
		if code != http.StatusForbidden && code != http.StatusMethodNotAllowed && code != http.StatusNotFound {
			t.Errorf("observer %s %s: %d, want refused", rq.method, rq.path, code)
		}
		if code == http.StatusOK || code == http.StatusCreated || code == http.StatusNoContent {
			t.Errorf("observer %s %s went through", rq.method, rq.path)
		}
	}
	keys, _ := h.g.ListKeys(ctx)
	if len(keys) != 3 {
		t.Fatalf("the observer made or changed keys: %d keys", len(keys))
	}
	// Observer alone is no tool grant; its bundle read scope is.
	if h.g.Allowed(Key{Grants: []string{ObserverGrant}}, "fake.echo") {
		t.Fatal("the observer grant opened a tool")
	}
	if !h.g.Allowed(k, "fake.echo") || h.g.Allowed(k, "fake.upper") {
		t.Fatal("the observer key's bundle grant is not exactly fake:read")
	}
	// A bundle may not take the name as a scope.
	b := fakeBundle()
	b.Name = "other"
	b.Tools = []Tool{{Name: "other.echo", Description: "echo", Handler: b.Tools[0].Handler}}
	b.Scopes = map[string][]string{ObserverGrant: {"other.echo"}}
	if err := h.g.RegisterBundle(ctx, b); err == nil {
		t.Fatal("a bundle registered the scope observer")
	}
}
