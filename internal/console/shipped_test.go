package console

import (
	"html/template"
	"maps"
	"sync"
	"testing"

	hb "github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// The tests make hundreds of consoles. Loading the embedded catalog, recipes
// and stack templates and parsing every page for each was a third of the
// run, so the tests load each once and give every console its own copy:
// its own recipe and template maps (tests replace entries in them), and its
// own clone of each page, never executed, as New would have parsed it. The
// bundle catalog is only read, so it is shared.
//
// The clones are shallow: every console shares the same *hb.Catalog,
// *recipes.Recipe and *templates.Template values and the trees under them.
// Tests must not change those values in place; replace a map entry instead.
func init() {
	prodCatalog, prodRecipes, prodTemplates, prodPage := loadShippedCatalog, loadShippedRecipes, loadShippedTemplates, parsePage
	catalogOnce := sync.OnceValues(prodCatalog)
	recipesOnce := sync.OnceValues(prodRecipes)
	templatesOnce := sync.OnceValues(func() (map[string]*templates.Template, error) {
		recs, err := recipesOnce()
		if err != nil {
			return nil, err
		}
		return prodTemplates(recs)
	})
	loadShippedCatalog = func() (*hb.Catalog, error) { return catalogOnce() }
	loadShippedRecipes = func() (map[string]*recipes.Recipe, error) {
		recs, err := recipesOnce()
		return maps.Clone(recs), err
	}
	loadShippedTemplates = func(map[string]*recipes.Recipe) (map[string]*templates.Template, error) {
		ts, err := templatesOnce()
		return maps.Clone(ts), err
	}
	var mu sync.Mutex
	pages := map[string]*template.Template{}
	parsePage = func(page string) (*template.Template, error) {
		mu.Lock()
		defer mu.Unlock()
		master, ok := pages[page]
		if !ok {
			var err error
			if master, err = prodPage(page); err != nil {
				return nil, err
			}
			pages[page] = master
		}
		return master.Clone()
	}
}

// A console's pages are its own: executing or cloning one console's page
// leaves another console's alone.
func TestPagesAreNotShared(t *testing.T) {
	a, b := newEnv(t, ""), newEnv(t, "")
	if a.srv.pages["message"] == b.srv.pages["message"] {
		t.Fatal("two consoles share a page template")
	}
	if rec := a.browser("192.0.2.1").do("GET", "/signin", nil); rec.Code != 200 {
		t.Fatalf("signin: %d", rec.Code)
	}
	if _, err := b.srv.pages["signin"].Clone(); err != nil {
		t.Fatalf("the other console's page was executed too: %v", err)
	}
	a.srv.recipes["only-in-a"] = &recipes.Recipe{Name: "only-in-a"}
	if _, ok := b.srv.recipes["only-in-a"]; ok {
		t.Fatal("two consoles share a recipe map")
	}
}
