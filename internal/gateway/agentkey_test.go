package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestAgentKeyNameIsKept(t *testing.T) {
	h := newAppsHarness(t)
	code, _, raw := h.do(t, h.operator, "POST", "/api/keys", map[string]any{"name": AgentKeyName, "grants": []string{"fake:read"}})
	if code != http.StatusBadRequest || !strings.Contains(raw, "kept for the box's agent") {
		t.Fatalf("create: %d %s", code, raw)
	}
	code, _, raw = h.do(t, h.operator, "DELETE", "/api/keys/"+AgentKeyName, nil)
	if code != http.StatusBadRequest || !strings.Contains(raw, "--rotate-agent-key") {
		t.Fatalf("revoke: %d %s", code, raw)
	}
	if _, err := h.g.Authenticate(context.Background(), h.agent); err != nil {
		t.Fatalf("the agent key stopped working: %v", err)
	}
}

func TestBootstrapAgentKeyProblemsAreNotFatal(t *testing.T) {
	h := newAppsHarness(t)
	ctx := context.Background()
	// The key behind the hash was revoked (by an older build, or the store):
	// the bootstrap says so, and the gateway goes on.
	if err := h.g.store.RevokeKey(AgentKeyName); err != nil {
		t.Fatal(err)
	}
	err := h.g.BootstrapAgentKey(ctx, HashKey(h.agent))
	if err == nil || !strings.Contains(err.Error(), "--rotate-agent-key") {
		t.Fatalf("err %v", err)
	}
	// A new hash makes a new key even so.
	fresh, hash := NewKey()
	if err := h.g.BootstrapAgentKey(ctx, hash); err != nil {
		t.Fatal(err)
	}
	if k, err := h.g.Authenticate(ctx, fresh); err != nil || !IsAgent(k) {
		t.Fatalf("%+v %v", k, err)
	}
}

func TestBootstrapAgentKeyTakesItsNameBack(t *testing.T) {
	h := newAppsHarness(t)
	ctx := context.Background()
	if err := h.g.RevokeAgentKeys(ctx); err != nil {
		t.Fatal(err)
	}
	// A key that took the name before it was kept.
	_, impostorHash := NewKey()
	if _, err := h.g.store.InsertKey(AgentKeyName, impostorHash, []string{OperatorGrant}); err != nil {
		t.Fatal(err)
	}
	fresh, hash := NewKey()
	if err := h.g.BootstrapAgentKey(ctx, hash); err != nil {
		t.Fatal(err)
	}
	if k, err := h.g.Authenticate(ctx, fresh); err != nil || !IsAgent(k) || k.IsOperator() {
		t.Fatalf("%+v %v", k, err)
	}
	if h.g.AgentKeyLive(impostorHash) {
		t.Fatal("the impostor is live")
	}
}

func TestNoAgentHashRevokesTheAgentKey(t *testing.T) {
	h := newAppsHarness(t)
	ctx := context.Background()
	if err := h.g.RevokeAgentKeys(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.Authenticate(ctx, h.agent); err == nil {
		t.Fatal("the agent key still works")
	}
}

func TestAgentKeyStatusRoute(t *testing.T) {
	h := newAppsHarness(t)
	code, m, raw := h.do(t, h.operator, "GET", "/api/agent-key?sha256="+HashKey(h.agent), nil)
	if code != 200 || m["active"] != true {
		t.Fatalf("%d %s", code, raw)
	}
	_, other := NewKey()
	if _, m, _ := h.do(t, h.operator, "GET", "/api/agent-key?sha256="+other, nil); m["active"] != false {
		t.Fatalf("unknown key reported active: %v", m)
	}
	if code, _, _ := h.do(t, h.reader, "GET", "/api/agent-key?sha256="+other, nil); code != http.StatusForbidden {
		t.Fatalf("reader: %d", code)
	}
}
