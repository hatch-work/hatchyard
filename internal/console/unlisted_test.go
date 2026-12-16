package console

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// An unlisted recipe (the console's test page, canary) is in no list a
// person browses: not the marketplace front, its search, its app pages or
// imports, nor a stack's marketplace. The console still knows the recipe,
// so an app of it shows by name.
func TestUnlistedRecipeIsNotInTheMarketplace(t *testing.T) {
	e, a, _, id := marketSetup(t)
	if rec, ok := e.srv.recipes["canary"]; !ok || !rec.Unlisted() {
		t.Fatal("the test needs the shipped unlisted recipe canary")
	}
	if slices.Contains(e.srv.recipeNames, "canary") {
		t.Error("recipeNames offers the unlisted recipe")
	}
	for _, en := range e.srv.entries() {
		if en.Name == "canary" {
			t.Errorf("the catalog has an entry for the unlisted recipe (%s)", en.Kind)
		}
	}
	anon := e.browser("192.0.2.86")
	seen := func(who *browser, p string) {
		t.Helper()
		body := who.do("GET", p, nil).Body.String()
		if strings.Contains(body, `data-name="canary"`) || strings.Contains(body, "/marketplace/apps/canary") || strings.Contains(body, "Test page") {
			t.Errorf("%s offers the unlisted recipe", p)
		}
	}
	for _, p := range []string{"/marketplace", "/marketplace?q=canary", "/marketplace?q=test+page", "/marketplace?q=busybox",
		"/marketplace?kind=app", "/marketplace?kind=app&page=2", "/marketplace?category=monitoring"} {
		seen(anon, p)
		seen(a, p)
	}
	seen(a, "/installs/"+id+"/market")
	for _, p := range []string{"/marketplace/apps/canary", "/marketplace/apps/canary/import"} {
		if rec := anon.do("GET", p, nil); rec.Code != http.StatusNotFound {
			t.Errorf("signed out GET %s: %d, want 404", p, rec.Code)
		}
		if rec := a.do("GET", p, nil); rec.Code != http.StatusNotFound {
			t.Errorf("signed in GET %s: %d, want 404", p, rec.Code)
		}
	}
	if rec := a.do("GET", "/installs/"+id+"/market/canary", nil); rec.Code != http.StatusNotFound {
		t.Errorf("a stack's marketplace page for the unlisted recipe: %d, want 404", rec.Code)
	}
	// Nor can a member install it by its exact name: not the form, not a
	// hand-made post.
	if rec := a.do("GET", "/installs/"+id+"/apps/new?recipe=canary", nil); rec.Code != http.StatusNotFound {
		t.Errorf("the install form for the unlisted recipe: %d, want 404", rec.Code)
	}
	if code, _ := installApp(a, id, url.Values{"recipe": {"canary"}, "name": {"canary-x"}}); code != http.StatusBadRequest {
		t.Errorf("installing the unlisted recipe: %d, want 400", code)
	}
	// A listed app still answers, so the 404s above are about listing.
	if rec := a.do("GET", "/marketplace/apps/uptime-kuma", nil); rec.Code != http.StatusOK {
		t.Errorf("a listed app's page: %d", rec.Code)
	}
}
