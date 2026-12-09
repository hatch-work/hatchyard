package console

import (
	"net/url"
	"sort"
	"strings"

	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// templateItem is a shipped stack template as a marketplace item.
type templateItem struct {
	t   *templates.Template
	all map[string]*recipes.Recipe
}

func (i templateItem) Kind() string              { return kindTemplate }
func (i templateItem) Name() string              { return i.t.Name }
func (i templateItem) Summary() string           { return i.t.Summary }
func (i templateItem) Version() string           { return "" }
func (i templateItem) Category() string          { return i.t.Category }
func (i templateItem) License() string           { return "" }
func (i templateItem) Homepage() string          { return "" }
func (i templateItem) Verified() bool            { return i.t.Verified() }
func (i templateItem) Listing() *listing.Listing { return i.t.Listing }
func (i templateItem) AssetPrefix() string       { return "templates/" + i.t.Name + "/" }

// UseWhen and Tags make templateItem an itemGuide: when to pick the
// template, and the tags the catalog filters by.
func (i templateItem) UseWhen() string { return i.t.UseWhen }
func (i templateItem) Tags() []string  { return i.t.Tags }
func (i templateItem) Title() string {
	if i.t.Title != "" {
		return i.t.Title
	}
	return i.t.Name
}
func (i templateItem) InstallPath(installID string) string {
	return "/installs/" + installID + "/market/templates/" + url.PathEscape(i.t.Name) + "/install"
}

// builtTitle is what a template's built component is called in plain
// words: the thing the person ends up with.
func builtTitle(t *templates.Template) string {
	if t.Category == "website" {
		return "Your website"
	}
	return "Your app"
}

// templatePlatform is the platform tools ti's workspace runs, by name: see
// templatePlatform in templates_preview.go.
func (s *Server) templatePlatform(ti templateItem) []string {
	return templatePlatform(ti.t, func(n string) bool { _, _, err := s.catalog.Get(n); return err == nil })
}

// templatePlatformTitles is the same list as people read it.
func (s *Server) templatePlatformTitles(ti templateItem) []string {
	var out []string
	for _, n := range s.templatePlatform(ti) {
		out = append(out, platformTitle(n))
	}
	return out
}

// toolWords says what each tool group gives the AI, in plain words.
var toolWords = map[string]string{
	"gitea":   "Read and change the project's code in Gitea: commit, branch, fork.",
	"jenkins": "Start a build and read its result and log.",
	"builds":  "See, start and wait for builds, and read their logs.",
	"argocd":  "Deploy, see what runs, and switch back to an earlier version.",
	"apps":    "Install and manage the workspace's apps.",
}

func (i templateItem) Tools() []string {
	var out []string
	for _, g := range i.t.AI.Tools {
		if w, ok := toolWords[g]; ok {
			out = append(out, w)
		}
	}
	return out
}

func (i templateItem) Components() []component {
	if i.t.AppStack() {
		// Each part is an app of its own, as on the app order page.
		var out []component
		for _, c := range i.t.Components {
			rec := i.all[c.Recipe]
			title := c.Recipe
			if rec != nil && rec.Title != "" {
				title = rec.Title
			}
			out = append(out, component{Name: c.Name, Title: title, Role: kindApp, Recipe: rec,
				Note: "Installed as an app of its own, with its own space, first-run setup, login and backups."})
		}
		return out
	}
	out := []component{{Name: "repository", Title: "Starter repository", Role: "repository",
		Note: "The starter code, pushed to your Gitea. It is yours: edit it, and every push is built, scanned and deployed."}}
	for _, c := range i.t.Components {
		switch {
		case c.Built():
			note := "Built from your repository on your server and deployed by ArgoCD, only into this install's own space."
			if c.Expose != nil {
				note += " It gets a public address."
			}
			out = append(out, component{Name: c.Name, Title: builtTitle(i.t), Role: kindApp, Note: note})
		default:
			rec := i.all[c.Recipe]
			title := c.Recipe
			role := "dependency"
			if rec != nil {
				if rec.Title != "" {
					title = rec.Title
				}
				if rec.Category != "" {
					role = rec.Category
				}
			}
			out = append(out, component{Name: c.Name, Title: title, Role: role, Recipe: rec,
				Note: "Its own copy for this install, not shared, removed with it."})
		}
	}
	return out
}

// templateItems are the shipped templates in name order.
func templateItems(ts map[string]*templates.Template, all map[string]*recipes.Recipe) []marketItem {
	names := make([]string, 0, len(ts))
	for n := range ts {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []marketItem
	for _, n := range names {
		out = append(out, templateItem{t: ts[n], all: all})
	}
	return out
}

// templateNeeds turns a template's credentials into recipe needs, one per
// type, so the app pages' credential pickers, binding and push serve it.
// The values reach the stack as <type>.<field>, which is what the gateway
// keeps for a template install.
func templateNeeds(t *templates.Template) *recipes.Recipe {
	byType := map[string]*recipes.Need{}
	var order []string
	for _, c := range t.Credentials {
		n, ok := byType[c.Type]
		if !ok {
			n = &recipes.Need{Type: c.Type, As: c.Type, Optional: true, Env: map[string]string{}}
			byType[c.Type] = n
			order = append(order, c.Type)
		}
		if c.IsRequired() {
			n.Optional = false
		}
		for k, v := range c.Env {
			n.Env[c.For+"_"+k] = v
		}
	}
	rec := &recipes.Recipe{Name: t.Name}
	for _, typ := range order {
		n := byType[typ]
		// One field read twice is pushed once.
		seen := map[string]bool{}
		for k, v := range n.Env {
			if seen[v] {
				delete(n.Env, k)
			}
			seen[v] = true
		}
		rec.Needs = append(rec.Needs, *n)
	}
	return rec
}

// inputLabel is an input's name in plain words.
func inputLabel(name string) string {
	s := strings.ReplaceAll(name, "_", " ")
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
