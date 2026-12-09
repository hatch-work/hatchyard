package gateway

// Shared databases (lean servers, internal/shareddb): when an app is
// recorded, each recipe it requires is decided once, a database of its own
// on the server's shared instance or an instance of its own, and the
// decision is kept with the app, so a later hatchyard never moves an
// installed app's data by itself.

import (
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

// legacyDependencyNote is the note on a database requirement of an app
// recorded before shared databases existed, or one a later revision of its
// recipe added.
const legacyDependencyNote = "It was installed with an instance of its own, and keeps it."

// decideDependencies is how each requirement of r is met, for a new app.
func (g *Gateway) decideDependencies(r *recipes.Recipe) []AppDependency {
	var out []AppDependency
	for _, q := range r.Requires {
		c := shareddb.Decide(q, g.recipes)
		out = append(out, AppDependency{As: q.As, Recipe: q.Recipe, Shared: c.Shared, Instance: c.Instance, Note: c.Note})
	}
	return out
}

// fillDependencies lists every requirement of the app's recipe on a, in
// recipe order: the decision kept with the app, or, for one with none
// kept, an instance of its own. An app whose recipe is no longer in the
// catalog keeps the list it has.
func (g *Gateway) fillDependencies(a *App) {
	r, ok := g.recipes[a.Recipe]
	if !ok || a.Template != "" {
		return
	}
	kept := map[string]AppDependency{}
	for _, d := range a.Dependencies {
		kept[d.As] = d
	}
	var out []AppDependency
	for _, q := range r.Requires {
		d, ok := kept[q.As]
		if !ok || d.Recipe != q.Recipe {
			d = AppDependency{As: q.As, Recipe: q.Recipe}
			if _, db := shareddb.ByRecipe(q.Recipe); db {
				d.Note = legacyDependencyNote
			}
		}
		if !d.Shared {
			d.Instance = ""
		}
		out = append(out, d)
	}
	a.Dependencies = out
}
