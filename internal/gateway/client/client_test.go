package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

func harness(t *testing.T) (*client.Client, *gateway.Gateway) {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	sec, err := gateway.NewSecrets(s, []byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	g, err := gateway.New(s, gateway.Options{Secrets: sec})
	if err != nil {
		t.Fatal(err)
	}
	operator, _, err := g.CreateKey(context.Background(), "ops", []string{gateway.OperatorGrant})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)
	return client.New(srv.URL, operator), g
}

func TestClientRoundTrip(t *testing.T) {
	c, _ := harness(t)
	ctx := context.Background()
	if err := c.Health(ctx); err != nil {
		t.Fatalf("health: %v", err)
	}
	b := gateway.Bundle{Name: "gitea", Tools: []gateway.Tool{{Name: "gitea.repo_get", Description: "Read a repository",
		InputSchema: json.RawMessage(`{"type":"object"}`), Upstream: json.RawMessage(`{"kind":"http","method":"GET","url":"https://gitea.example/{owner}"}`)}},
		Scopes: map[string][]string{"read": {"gitea.repo_get"}}}
	if err := c.RegisterBundle(ctx, b); err != nil {
		t.Fatalf("register: %v", err)
	}
	bundles, err := c.ListBundles(ctx)
	if err != nil || len(bundles) != 1 || bundles[0].Tools[0].Name != "gitea.repo_get" {
		t.Fatalf("list bundles: %v %v", bundles, err)
	}
	if err := c.PutSecret(ctx, "gitea", "api-token", []byte("tok")); err != nil {
		t.Fatal(err)
	}
	v, err := c.GetSecret(ctx, "gitea", "api-token")
	if err != nil || string(v) != "tok" {
		t.Fatalf("get secret: %q %v", v, err)
	}
	if _, err := c.GetSecret(ctx, "gitea", "absent"); !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("absent secret error = %v", err)
	}
	if err := c.DeleteSecret(ctx, "gitea", "api-token"); err != nil {
		t.Fatal(err)
	}
	plain, key, err := c.CreateKey(ctx, "claude", []string{"gitea:read"})
	if err != nil || !strings.HasPrefix(plain, "hy_") || key.Name != "claude" {
		t.Fatalf("create key: %q %+v %v", plain, key, err)
	}
	_, _, err = c.CreateKey(ctx, "claude2", []string{"gitea:fly"})
	if err == nil || !strings.Contains(err.Error(), "valid scopes for gitea: read") {
		t.Fatalf("bad grant error = %v", err)
	}
	keys, err := c.ListKeys(ctx)
	if err != nil || len(keys) != 2 {
		t.Fatalf("list keys: %v %v", keys, err)
	}
	if err := c.RevokeKey(ctx, "claude"); err != nil {
		t.Fatal(err)
	}
	if err := c.RevokeKey(ctx, "claude"); err != nil {
		t.Fatalf("revoking twice must be fine (already revoked): %v", err)
	}
	calls, err := c.Calls(ctx, gateway.CallFilter{KeyName: "ops", Since: time.Now().Add(-time.Hour), Limit: 50})
	if err != nil || len(calls) == 0 || calls[0].KeyName != "ops" {
		t.Fatalf("calls: %v %v", calls, err)
	}
	if err := c.DeleteBundle(ctx, "gitea"); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteBundle(ctx, "gitea"); err == nil || !strings.Contains(err.Error(), "gitea") {
		t.Fatalf("second delete error = %v", err)
	}
}

func TestClientWithWrongKey(t *testing.T) {
	c, _ := harness(t)
	bad := client.New(c.URL(), "hy_wrong")
	err := bad.Health(context.Background())
	if err != nil {
		t.Fatalf("health is open: %v", err)
	}
	if _, err := bad.ListKeys(context.Background()); err == nil || !strings.Contains(err.Error(), "valid key") {
		t.Fatalf("wrong key error = %v", err)
	}
}
