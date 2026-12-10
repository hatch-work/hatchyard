package gateway

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

// prefixOf creates an app through the API and returns its kept prefix for
// port http.
func (h appsHarness) prefixOf(t *testing.T, body map[string]any) string {
	t.Helper()
	code, m, raw := h.do(t, h.operator, "POST", "/api/apps", body)
	if code != http.StatusCreated {
		t.Fatalf("create %v: %d %s", body["name"], code, raw)
	}
	p, _ := m["prefixes"].(map[string]any)
	s, _ := p["http"].(string)
	return s
}

// A second app of a recipe gets an address of its own: the records, the
// cluster's Ingresses and the wish it came with all count, and the record
// keeps what was chosen.
func TestCreateAppChoosesAFreeAddress(t *testing.T) {
	h := newAppsHarness(t)
	h.g.opts.Domain = "box.example.com"
	var ingress []string
	var ingressErr error
	h.g.SetHostsInUse(func(context.Context) ([]string, error) { return ingress, ingressErr })

	if p := h.prefixOf(t, map[string]any{"name": "stats", "recipe": "umami"}); p != "stats" {
		t.Fatalf("first umami: %q, want the recipe's stats", p)
	}
	// Not deployed yet, so stats.box.example.com is in no Ingress: the
	// first one's record says it is taken.
	if p := h.prefixOf(t, map[string]any{"name": "shop", "recipe": "umami"}); p != "shop" {
		t.Fatalf("second umami: %q, want its name", p)
	}
	// A wish that is free is kept; one that is taken is not.
	if p := h.prefixOf(t, map[string]any{"name": "docs", "recipe": "umami", "prefixes": map[string]string{"http": "docs-stats"}}); p != "docs-stats" {
		t.Fatalf("free wish: %q", p)
	}
	if p := h.prefixOf(t, map[string]any{"name": "news", "recipe": "umami", "prefixes": map[string]string{"http": "shop"}}); p != "news" {
		t.Fatalf("taken wish: %q", p)
	}
	// Ingresses serve the recipe's address and the app's name: the next
	// numbered one.
	ingress = []string{"lists.box.example.com", "wild.box.example.com"}
	if p := h.prefixOf(t, map[string]any{"name": "wild", "recipe": "listmonk"}); p != "lists-2" {
		t.Fatalf("listmonk with lists taken: %q, want lists-2", p)
	}
	// When the cluster cannot be read, the records still count.
	ingressErr = errors.New("the cluster did not answer")
	if p := h.prefixOf(t, map[string]any{"name": "more", "recipe": "umami"}); p != "more" {
		t.Fatalf("with the cluster unread: %q", p)
	}
	// The record keeps it.
	a, err := h.g.store.AppByName("shop")
	if err != nil || a.Prefixes["http"] != "shop" {
		t.Fatalf("stored: %v %v", a.Prefixes, err)
	}
}
