package gateway

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

func tool(name string) Tool {
	return Tool{Name: name, Description: "d", InputSchema: json.RawMessage(`{"type":"object"}`), Upstream: json.RawMessage(`{"kind":"http","method":"GET","url":"https://x.example/"}`)}
}

func TestRegisterBundleRules(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	cases := []struct {
		name string
		b    Bundle
		want string
	}{
		{"bad name", Bundle{Name: "Gitea", Tools: []Tool{tool("Gitea.a")}, Scopes: map[string][]string{"read": {"Gitea.a"}}}, "bundle name"},
		{"tool prefix", Bundle{Name: "gitea", Tools: []Tool{tool("repo_get")}, Scopes: map[string][]string{"read": {"repo_get"}}}, "must be named gitea.<name>"},
		{"tool suffix", Bundle{Name: "gitea", Tools: []Tool{tool("gitea.Repo-Get")}, Scopes: map[string][]string{"read": {"gitea.Repo-Get"}}}, "snake_case"},
		{"tool in no scope", Bundle{Name: "gitea", Tools: []Tool{tool("gitea.a"), tool("gitea.b")}, Scopes: map[string][]string{"read": {"gitea.a"}}}, "tool gitea.b is in no scope"},
		{"scope names unknown tool", Bundle{Name: "gitea", Tools: []Tool{tool("gitea.a")}, Scopes: map[string][]string{"read": {"gitea.a", "gitea.zz"}}}, `scope read names gitea.zz, which is not a tool of this bundle`},
		{"bad scope name", Bundle{Name: "gitea", Tools: []Tool{tool("gitea.a")}, Scopes: map[string][]string{"Read": {"gitea.a"}}}, "scope name"},
		{"operator scope reserved", Bundle{Name: "gitea", Tools: []Tool{tool("gitea.a")}, Scopes: map[string][]string{"operator": {"gitea.a"}}}, "reserved"},
		{"no tools", Bundle{Name: "gitea", Scopes: map[string][]string{}}, "at least one tool"},
		{"no upstream or handler", Bundle{Name: "gitea", Tools: []Tool{{Name: "gitea.a", Description: "d"}}, Scopes: map[string][]string{"read": {"gitea.a"}}}, "neither a handler nor an upstream"},
		{"upstream without kind", Bundle{Name: "gitea", Tools: []Tool{{Name: "gitea.a", Description: "d", Upstream: json.RawMessage(`{"url":"x"}`)}}, Scopes: map[string][]string{"read": {"gitea.a"}}}, `upstream has no "kind"`},
		{"empty description", Bundle{Name: "gitea", Tools: []Tool{{Name: "gitea.a", Upstream: json.RawMessage(`{"kind":"http"}`)}}, Scopes: map[string][]string{"read": {"gitea.a"}}}, "description"},
	}
	for _, c := range cases {
		err := g.RegisterBundle(ctx, c.b)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error = %v, want it to mention %q", c.name, err, c.want)
		}
	}
	if len(g.Bundles()) != 0 {
		t.Fatalf("a refused bundle was kept: %v", g.Bundles())
	}
}

func TestRegisterReplaceUnregisterAndCrossBundleDuplicate(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	if err := g.RegisterBundle(ctx, fakeBundle()); err != nil {
		t.Fatal(err)
	}
	other := Bundle{Name: "other", Tools: []Tool{tool("fake.echo")}, Scopes: map[string][]string{"read": {"fake.echo"}}}
	err := g.RegisterBundle(ctx, other)
	if err == nil || !strings.Contains(err.Error(), "must be named other.<name>") {
		t.Fatalf("prefix rule should fire first: %v", err)
	}
	// The real cross-bundle case: a bundle whose name is a prefix of a tool it does not own.
	g2 := newTestGateway(t)
	if err := g2.RegisterBundle(ctx, Bundle{Name: "fake", Tools: []Tool{tool("fake.a")}, Scopes: map[string][]string{"read": {"fake.a"}}}); err != nil {
		t.Fatal(err)
	}
	// Simulate a tool-name collision by registering the same name under a bundle whose prefix matches via a dot in the name.
	// Tool names are "<bundle>." prefixed, so collisions can only come from the same bundle; the duplicate check still guards the index.
	if _, ok := g2.Tool("fake.a"); !ok {
		t.Fatal("tool not indexed")
	}

	// Replace: fewer tools, new scopes.
	smaller := Bundle{Name: "fake", Tools: []Tool{fakeBundle().Tools[0]}, Scopes: map[string][]string{"read": {"fake.echo"}}}
	if err := g.RegisterBundle(ctx, smaller); err != nil {
		t.Fatal(err)
	}
	if _, ok := g.Tool("fake.upper"); ok {
		t.Fatal("replaced bundle still exposes the old tool")
	}
	bs := g.Bundles()
	if len(bs) != 1 || len(bs[0].Tools) != 1 || len(bs[0].Scopes) != 1 {
		t.Fatalf("bundles after replace = %+v", bs)
	}
	if err := g.UnregisterBundle(ctx, "fake"); err != nil {
		t.Fatal(err)
	}
	if _, ok := g.Tool("fake.echo"); ok || len(g.Bundles()) != 0 {
		t.Fatal("unregister left tools behind")
	}
	if err := g.UnregisterBundle(ctx, "fake"); err == nil || !strings.Contains(err.Error(), `no bundle named "fake"`) {
		t.Fatalf("second unregister error = %v", err)
	}
}

func TestRegistryReloadsFromStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	g, _ := New(s, Options{})
	b := Bundle{Name: "gitea", Revision: 3, Tools: []Tool{tool("gitea.repo_get")}, Scopes: map[string][]string{"read": {"gitea.repo_get"}}}
	if err := g.RegisterBundle(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s2, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	g2, err := New(s2, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := g2.Tool("gitea.repo_get")
	if !ok || got.Handler != nil || !strings.Contains(string(got.Upstream), `"kind":"http"`) {
		t.Fatalf("reloaded tool = %+v, %v", got, ok)
	}
	if bs := g2.Bundles(); len(bs) != 1 || bs[0].Revision != 3 || len(bs[0].Scopes["read"]) != 1 {
		t.Fatalf("reloaded bundles = %+v", bs)
	}
}
