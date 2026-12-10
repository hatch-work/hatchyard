package console

import (
	"html/template"

	"github.com/hatch-work/hatchyard/bundles"
	hb "github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

// The loaders New reads what is embedded in the binary with. Production
// never changes them, so each New loads and parses everything afresh. They
// are variables only so the tests (shipped_test.go) can load once per run
// and hand each console its own copy, as New would have made it.
var (
	loadShippedCatalog = func() (*hb.Catalog, error) { return hb.NewShippedCatalog(bundles.FS) }
	loadShippedRecipes = func() (map[string]*recipes.Recipe, error) {
		return recipes.LoadShipped(recipesfs.FS, recipes.BuiltinTypes)
	}
	loadShippedTemplates = func(recs map[string]*recipes.Recipe) (map[string]*templates.Template, error) {
		return templates.LoadShipped(templatesfs.FS, recs, recipes.BuiltinTypes)
	}
	parsePage = parseShippedPage
)

// parseShippedPage parses one console page with the shared layout.
func parseShippedPage(page string) (*template.Template, error) {
	return template.New("base.html").Funcs(templateFuncs).ParseFS(templateFS, "templates/base.html", "templates/mapsvg.html", "templates/fit.html", "templates/"+page+".html")
}
