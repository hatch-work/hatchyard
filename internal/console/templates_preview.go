package console

// The stack preview: a template's page draws the stack it will set up, with
// the Stack map's own diagram, before anything is installed. The map is
// built from the template alone (its platform tools, its built component
// and the recipes it uses), then each box is told whether it is already on
// the stack or will be added.

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// ownToolCounts are how many tools the gateway's own tool groups give the
// AI, used when neither the stack nor the console's counts say: apps.list,
// get, install and remove; builds.list, get, log, start, wait and cancel.
var ownToolCounts = map[string]int{"apps": 4, "builds": 6}

// templatePreview is the map of what installing t sets up. have is the
// bundles registered on the stack and read whether reading them worked.
// toolCounts is the catalog's tool count per bundle; a bundle missing from
// it is not in the catalog (the registry is drawn only when it is).
func templatePreview(t *templates.Template, all map[string]*recipes.Recipe, have map[string]bool, read bool, toolCounts map[string]int) *stackMap {
	in := mapInput{Stack: t.Name, Reached: true, BundlesRead: true, Platform: map[string]platformInfo{}}
	need := templatePlatform(t, func(n string) bool { _, ok := toolCounts[n]; return ok })
	for _, n := range need {
		b := gateway.Bundle{Name: n}
		if slices.Contains(t.AI.Tools, n) {
			b.Tools = make([]gateway.Tool, toolCounts[n])
		}
		in.Bundles = append(in.Bundles, b)
	}
	for _, g := range gatewayBundles {
		if !slices.Contains(t.AI.Tools, g) {
			continue
		}
		n := toolCounts[g]
		if n == 0 {
			n = ownToolCounts[g]
		}
		in.Bundles = append(in.Bundles, gateway.Bundle{Name: g, Tools: make([]gateway.Tool, n)})
	}
	if t.AppStack() {
		// Nothing is built from source: each component is a ready-made app,
		// drawn as the Stack map draws one installed from its recipe.
		for _, c := range t.Components {
			in.Apps = append(in.Apps, stackAppPreview(c, all))
		}
	}
	var deps []mapDepIn
	for _, c := range t.Components {
		if t.AppStack() {
			break
		}
		if c.Built() {
			continue
		}
		title := c.Recipe
		if rec := all[c.Recipe]; rec != nil && rec.Title != "" {
			title = rec.Title
		}
		deps = append(deps, mapDepIn{As: c.Name, Title: title})
	}
	for _, c := range t.Components {
		if !c.Built() {
			continue
		}
		a := mapAppIn{App: gateway.App{Name: builtTitle(t), State: "new"}, Title: builtTitle(t), Public: c.Expose != nil, Deps: deps}
		if c.Expose != nil {
			host := c.Expose.Host
			if host == "" {
				host = "<install name>"
			}
			a.Prefixes = []string{host}
		}
		in.Apps = append(in.Apps, a)
	}
	in.AppsRead = true

	m := buildStackMap(in)
	platforms, apps, services := 0, 0, 0
	for _, n := range m.Nodes {
		switch n.Kind {
		case "gateway":
			n.State, n.Tone = "already here", "ok"
		case "platform":
			platforms++
			switch {
			case !read:
				n.State, n.Tone = "installed if missing", "neutral"
			case have[strings.TrimPrefix(n.Key, "platform:")]:
				n.State, n.Tone = "already here", "ok"
			default:
				n.State, n.Tone = "will be installed", "warn"
			}
		case "app", "dep":
			if n.Kind == "app" {
				apps++
			} else {
				services++
			}
			n.State, n.Tone = "will be created", "warn"
		}
		// A template's own note wins; a dependency keeps "shared on this
		// server" or "its own" otherwise.
		if note := templateNote(t, n.Key); note != "" || n.Kind != "dep" {
			n.Note = note
		}
		n.TitleText = n.tooltip()
	}
	title := t.Title
	if title == "" {
		title = t.Name
	}
	m.Label = fmt.Sprintf("What the %s template sets up: the gateway your AI connects to, %s, %s and %s, with the lines between them.",
		mapCut(title, 60), plural(platforms, "platform tool", "platform tools"), plural(apps, "app", "apps"), plural(services, "service it brings along", "services they bring along"))
	m.Bare = true
	return m
}

// stackAppPreview is one app of an app stack as the map draws it: its
// recipe's title, its public hosts, and the services its recipe brings along.
// Its services are keyed by the component, so two apps keep their own.
func stackAppPreview(c templates.Component, all map[string]*recipes.Recipe) mapAppIn {
	title := c.Recipe
	rec := all[c.Recipe]
	if rec != nil && rec.Title != "" {
		title = rec.Title
	}
	a := mapAppIn{App: gateway.App{Name: shorten(title), Recipe: c.Recipe, State: "new"}, Title: shorten(title)}
	if rec == nil {
		return a
	}
	a.Public = len(rec.Hosts) > 0
	for _, h := range rec.Hosts {
		a.Prefixes = append(a.Prefixes, h.Prefix)
	}
	for _, q := range rec.Requires {
		qt := q.Recipe
		if qr := all[q.Recipe]; qr != nil && qr.Title != "" {
			qt = qr.Title
		}
		shared, words := depWordsIn(all, q.Recipe, q.Dedicated)
		a.Deps = append(a.Deps, mapDepIn{As: c.Name + "-" + q.As, Title: qt, Shared: shared, Words: words})
	}
	return a
}

// templatePreviewFor reads what the stack already has and draws t's preview.
// A stack that cannot be read is no error here: the boxes say "if missing".
func (s *Server) templatePreviewFor(r *http.Request, in *Install, t *templates.Template) *stackMap {
	counts := s.catalogToolCounts()
	have, read := map[string]bool{}, false
	if c, ok := s.installClient(in); ok {
		ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
		defer cancel()
		if bundles, err := c.ListBundles(ctx); err == nil {
			read = true
			for _, b := range bundles {
				have[b.Name] = true
				if slices.Contains(gatewayBundles, b.Name) {
					counts[b.Name] = len(b.Tools)
				}
			}
		}
	}
	return templatePreview(t, s.recipes, have, read, counts)
}

// catalogToolCounts is how many AI tools each catalog bundle gives (the
// tools its scopes open), and the gateway's own apps and builds tools.
func (s *Server) catalogToolCounts() map[string]int {
	counts := map[string]int{}
	for _, n := range append(s.catalog.Names(), gatewayBundles...) {
		groups, err := s.bundleToolGroups(n, nil)
		if err != nil {
			continue
		}
		counts[n] = toolsViewOf(groups).Total
	}
	return counts
}

// templatePlatform is every platform tool a template's workspace runs:
// those it names, and the registry its builds push to when it builds
// (with Jenkins or the gateway's build queue) and the catalog has a
// registry. Jenkins is in the list only when the template names it; the
// gateway's own tool groups (apps, builds) never are. The map, the page's
// building blocks, the card's count and the doc all read this one list.
func templatePlatform(t *templates.Template, inCatalog func(string) bool) []string {
	var need []string
	for _, n := range t.NeedsPlatform {
		if !slices.Contains(gatewayBundles, n) {
			need = append(need, n)
		}
	}
	builds := slices.Contains(need, "jenkins") || slices.Contains(t.AI.Tools, "builds")
	for _, c := range t.Components {
		builds = builds || c.Built()
	}
	if builds && inCatalog("registry") && !slices.Contains(need, "registry") {
		need = append(need, "registry")
	}
	return need
}

// defaultPlatformNotes are the map notes of platform tools a template does
// not name itself, such as the registry its builds push to.
var defaultPlatformNotes = map[string]string{
	"registry": "keeps the images each build makes",
}

// templateNote is the short note a template gives the part drawn under key:
// a platform tool's from platform_notes, a component's own note.
func templateNote(t *templates.Template, key string) string {
	if name, ok := strings.CutPrefix(key, "platform:"); ok {
		if note := t.PlatformNotes[name]; note != "" {
			return note
		}
		return defaultPlatformNotes[name]
	}
	if _, as, ok := strings.Cut(key, ":dep:"); ok {
		for _, c := range t.Components {
			if !c.Built() && c.Name == as {
				return c.Note
			}
		}
		return ""
	}
	if strings.HasPrefix(key, "app:") {
		for _, c := range t.Components {
			if c.Built() {
				return c.Note
			}
		}
	}
	return ""
}
