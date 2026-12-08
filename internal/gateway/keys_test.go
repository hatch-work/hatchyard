package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

func newTestGateway(t *testing.T) *Gateway {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g, err := New(s, Options{})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func fakeBundle() Bundle {
	echo := Tool{Name: "fake.echo", Description: "echo", InputSchema: json.RawMessage(`{"type":"object"}`),
		Handler: func(_ HandlerContext, args json.RawMessage) (json.RawMessage, error) { return args, nil }}
	upper := Tool{Name: "fake.upper", Description: "upper", InputSchema: json.RawMessage(`{"type":"object"}`),
		Handler: func(_ HandlerContext, args json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(strings.ToUpper(string(args))), nil
		}}
	return Bundle{Name: "fake", Tools: []Tool{echo, upper}, Scopes: map[string][]string{
		"read":  {"fake.echo"},
		"write": {"fake.echo", "fake.upper"},
	}}
}

func TestNewKeyFormatAndHash(t *testing.T) {
	plain, hash := NewKey()
	if !strings.HasPrefix(plain, "hy_") || len(plain) < 40 {
		t.Fatalf("plain key = %q", plain)
	}
	if hash != HashKey(plain) || len(hash) != 64 {
		t.Fatalf("hash = %q", hash)
	}
	plain2, _ := NewKey()
	if plain2 == plain {
		t.Fatal("two keys were identical")
	}
}

func TestParseGrant(t *testing.T) {
	cases := []struct {
		in, bundle, scope string
		ok                bool
	}{
		{"gitea:read", "gitea", "read", true},
		{"argo-cd:deploy", "argo-cd", "deploy", true},
		{"operator", "", "operator", true},
		{"gitea", "", "", false},
		{"Gitea:read", "", "", false},
		{"gitea:Read Write", "", "", false},
		{"gitea:", "", "", false},
		{":read", "", "", false},
	}
	for _, c := range cases {
		b, s, err := ParseGrant(c.in)
		if (err == nil) != c.ok || b != c.bundle || s != c.scope {
			t.Errorf("ParseGrant(%q) = %q, %q, %v", c.in, b, s, err)
		}
	}
}

func TestCreateKeyRefusesUnknownScopeAndListsValidOnes(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	if err := g.RegisterBundle(ctx, fakeBundle()); err != nil {
		t.Fatal(err)
	}
	_, _, err := g.CreateKey(ctx, "claude", []string{"fake:fly"})
	if err == nil || !strings.Contains(err.Error(), "valid scopes for fake: read, write") {
		t.Fatalf("error = %v", err)
	}
	_, _, err = g.CreateKey(ctx, "claude", []string{"ghost:read"})
	if err == nil || !strings.Contains(err.Error(), `no building block named "ghost"`) {
		t.Fatalf("error = %v", err)
	}
	_, _, err = g.CreateKey(ctx, "claude", []string{"bad grant"})
	if err == nil {
		t.Fatal("malformed grant accepted")
	}
	_, _, err = g.CreateKey(ctx, "", []string{"fake:read"})
	if err == nil {
		t.Fatal("empty name accepted")
	}
}

func TestCreateAuthenticateRevoke(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	if err := g.RegisterBundle(ctx, fakeBundle()); err != nil {
		t.Fatal(err)
	}
	plain, key, err := g.CreateKey(ctx, "claude", []string{"fake:read", "operator"})
	if err != nil {
		t.Fatal(err)
	}
	if key.Name != "claude" || len(key.Grants) != 2 || !strings.HasPrefix(plain, "hy_") {
		t.Fatalf("key = %+v plain = %q", key, plain)
	}
	if _, err := g.Authenticate(ctx, "hy_wrong"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("wrong key error = %v", err)
	}
	if _, err := g.Authenticate(ctx, ""); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("empty key error = %v", err)
	}
	got, err := g.Authenticate(ctx, plain)
	if err != nil || got.Name != "claude" {
		t.Fatalf("authenticate = %+v, %v", got, err)
	}
	keys, _ := g.ListKeys(ctx)
	if len(keys) != 1 || keys[0].LastUsedAt.IsZero() {
		t.Fatalf("last used not recorded: %+v", keys)
	}
	if err := g.RevokeKey(ctx, "claude"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Authenticate(ctx, plain); !errors.Is(err, ErrRevoked) {
		t.Fatalf("revoked key error = %v", err)
	}
	if err := g.RevokeKey(ctx, "nobody"); err == nil {
		t.Fatal("revoking a missing key succeeded")
	}
}

func TestAllowedAndVisibleToolsFollowGrants(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	if err := g.RegisterBundle(ctx, fakeBundle()); err != nil {
		t.Fatal(err)
	}
	_, reader, _ := g.CreateKey(ctx, "reader", []string{"fake:read"})
	_, writer, _ := g.CreateKey(ctx, "writer", []string{"fake:write"})
	_, operator, _ := g.CreateKey(ctx, "ops", []string{"operator"})

	if !g.Allowed(reader, "fake.echo") || g.Allowed(reader, "fake.upper") || g.Allowed(reader, "nope.tool") {
		t.Fatal("reader grants wrong")
	}
	if !g.Allowed(writer, "fake.echo") || !g.Allowed(writer, "fake.upper") {
		t.Fatal("writer grants wrong")
	}
	if g.Allowed(operator, "fake.echo") {
		t.Fatal("operator grant must not imply tool access")
	}
	names := func(tools []Tool) string {
		var n []string
		for _, t := range tools {
			n = append(n, t.Name)
		}
		return strings.Join(n, ",")
	}
	if got := names(g.VisibleTools(reader)); got != "fake.echo" {
		t.Fatalf("reader sees %q", got)
	}
	if got := names(g.VisibleTools(writer)); got != "fake.echo,fake.upper" {
		t.Fatalf("writer sees %q", got)
	}
	if got := names(g.VisibleTools(operator)); got != "" {
		t.Fatalf("operator sees %q", got)
	}
	if reader.IsOperator() || !operator.IsOperator() {
		t.Fatal("IsOperator wrong")
	}
}
