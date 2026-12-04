package gateway

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestAnExpiringKeyStopsWorking(t *testing.T) {
	g := newTestGateway(t)
	if err := g.RegisterBundle(context.Background(), fakeBundle()); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	g.opts.Now = func() time.Time { return now }
	plain, key, err := g.CreateKeyExpiring(context.Background(), "short", []string{"fake:read"}, 2*time.Hour)
	if err != nil || !key.ExpiresAt.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("create: %v %v", key, err)
	}
	if _, err := g.Authenticate(context.Background(), plain); err != nil {
		t.Fatalf("fresh key refused: %v", err)
	}
	now = now.Add(2 * time.Hour)
	if _, err := g.Authenticate(context.Background(), plain); !errors.Is(err, ErrRevoked) {
		t.Fatalf("expired key: %v", err)
	}
	keys, _ := g.ListKeys(context.Background())
	if len(keys) != 1 || keys[0].ExpiresAt.IsZero() {
		t.Fatalf("list: %+v", keys)
	}
}

func TestTheKeyAPITakesAnExpiry(t *testing.T) {
	h := newAppsHarness(t)
	if code, _, raw := h.do(t, h.operator, "POST", "/api/keys", map[string]any{"name": "too-long", "grants": []string{}, "expires_in_seconds": 31 * 24 * 3600}); code != http.StatusBadRequest {
		t.Fatalf("31 days: %d %s", code, raw)
	}
	code, m, raw := h.do(t, h.operator, "POST", "/api/keys", map[string]any{"name": "two-hours", "grants": []string{}, "expires_in_seconds": 7200})
	if code != http.StatusCreated || m["key"] == "" {
		t.Fatalf("create: %d %s", code, raw)
	}
	k, err := h.g.store.KeyByHash(HashKey(m["key"].(string)))
	if err != nil || k.ExpiresAt.IsZero() {
		t.Fatalf("stored: %+v %v", k, err)
	}
}
