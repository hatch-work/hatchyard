package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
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

// Two template installs planned at once that want one host: the claim is
// taken with the app's record, under the lock every create takes and a
// unique index, so exactly one is recorded and the others are told who
// has the address.
func TestTemplateInstallsClaimAHostOnce(t *testing.T) {
	h, _ := templateHarness(t)
	const host = "shop.d.example"
	names := []string{"one", "two", "three", "four"}
	errs := make([]error, len(names))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, n := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = h.g.CreateApp(context.Background(), "console", AppInput{Name: n, Template: "website", CreatedBy: "console", Hosts: []string{host}})
		}()
	}
	close(start)
	wg.Wait()
	winner := ""
	for i, err := range errs {
		if err == nil {
			if winner != "" {
				t.Fatalf("%s and %s both claimed %s", winner, names[i], host)
			}
			winner = names[i]
		}
	}
	if winner == "" {
		t.Fatalf("no install claimed %s: %v", host, errs)
	}
	want := fmt.Sprintf("The address %s is already used by %s; choose another name.", host, winner)
	for i, err := range errs {
		if names[i] == winner {
			continue
		}
		var qe *queueError
		if !errors.As(err, &qe) || qe.status != http.StatusConflict || qe.msg != want {
			t.Errorf("%s: %v, want %q", names[i], err, want)
		}
		if _, err := h.g.store.AppByName(names[i]); err == nil {
			t.Errorf("%s was recorded", names[i])
		}
	}
	// The claim counts for a later plan, and goes with the app's record.
	taken, err := h.g.recordedHosts(nil)
	if err != nil || !slices.Contains(taken, host) {
		t.Fatalf("recorded hosts %v %v", taken, err)
	}
	a, err := h.g.store.AppByName(winner)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.store.DeleteApp(a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.CreateApp(context.Background(), "console", AppInput{Name: "five", Template: "website", Hosts: []string{host}}); err != nil {
		t.Fatalf("after the record went: %v", err)
	}
}

// The store's unique claim holds without the gateway's lock too.
func TestStoreHostClaimIsUnique(t *testing.T) {
	h, _ := templateHarness(t)
	now := time.Now().UTC()
	app := func(name string) App {
		return App{ID: randomHex(16), Name: name, Template: "website", Namespace: AppNamespace(name), State: "new", CreatedAt: now, UpdatedAt: now}
	}
	if err := h.g.store.InsertAppClaiming(app("one"), randomHex(24), []string{"x.d.example"}); err != nil {
		t.Fatal(err)
	}
	var taken *store.HostTakenError
	err := h.g.store.InsertAppClaiming(app("two"), randomHex(24), []string{"y.d.example", "x.d.example"})
	if !errors.As(err, &taken) || taken.Host != "x.d.example" || taken.App != "one" {
		t.Fatalf("second claim: %v", err)
	}
	if _, err := h.g.store.AppByName("two"); err == nil {
		t.Fatal("the refused app was recorded")
	}
	if claims, err := h.g.store.HostClaims(); err != nil || len(claims) != 1 || claims["x.d.example"] != "one" {
		t.Fatalf("claims %v %v", claims, err)
	}
}

// Only a template install gives its hosts; a recipe app's are chosen, and
// a template's must be host names under the server's domain, each once.
func TestCreateAppHostsAreChecked(t *testing.T) {
	h, _ := templateHarness(t)
	ctx := context.Background()
	if _, err := h.g.CreateApp(ctx, "console", AppInput{Name: "stats", Recipe: "umami", Hosts: []string{"stats.d.example"}}); err == nil {
		t.Fatal("a recipe app gave its own hosts")
	}
	for _, hs := range [][]string{{"shop.elsewhere.example"}, {"not a host"}, {"a.d.example", "A.d.example"}} {
		if _, err := h.g.CreateApp(ctx, "console", AppInput{Name: "shop", Template: "website", Hosts: hs}); err == nil {
			t.Errorf("hosts %v were claimed", hs)
		}
	}
}
