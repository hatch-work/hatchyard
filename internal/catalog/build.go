package catalog

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sort"

	"k8s.io/apimachinery/pkg/api/resource"

	shippedbundles "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
	shippedrecipes "github.com/hatch-work/hatchyard/recipes"
	shippedtemplates "github.com/hatch-work/hatchyard/templates"
)

// Set is what entries are built from: loaded recipes, templates and
// bundles, and the file systems the recipes and templates were read from
// (an entry's SHA-256 is of its manifest's bytes).
type Set struct {
	Recipes    map[string]*recipes.Recipe
	RecipeFS   fs.FS
	Templates  map[string]*templates.Template
	TemplateFS fs.FS
	Bundles    *bundles.Catalog
}

// LoadShipped loads the recipes, templates and bundles built into the
// Hatchyard binary and builds their entries. types is the credential
// registry the recipes and templates are checked against.
func LoadShipped(types recipes.CredentialTypes) ([]Entry, error) {
	recs, err := recipes.LoadShipped(shippedrecipes.FS, types)
	if err != nil {
		return nil, fmt.Errorf("the recipes built into Hatchyard do not load: %w", err)
	}
	tpls, err := templates.LoadShipped(shippedtemplates.FS, recs, types)
	if err != nil {
		return nil, fmt.Errorf("the templates built into Hatchyard do not load: %w", err)
	}
	bs, err := bundles.NewShippedCatalog(shippedbundles.FS)
	if err != nil {
		return nil, fmt.Errorf("the platform tools built into Hatchyard do not load: %w", err)
	}
	return Build(Set{Recipes: recs, RecipeFS: shippedrecipes.FS, Templates: tpls, TemplateFS: shippedtemplates.FS, Bundles: bs})
}

// Build makes an entry for every template, listed recipe and bundle in s:
// templates first, then apps, then tools, each in name order, the order
// the marketplace lists them in. An unlisted recipe (listed: false) gets no
// entry: the marketplace offers it nowhere.
func Build(s Set) ([]Entry, error) {
	var out []Entry
	for _, n := range sortedKeys(s.Templates) {
		e, err := FromTemplate(s.Templates[n], s.Recipes, s.TemplateFS, s.Bundles)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	for _, n := range sortedKeys(s.Recipes) {
		if s.Recipes[n].Unlisted() {
			continue
		}
		e, err := FromRecipe(s.Recipes[n], s.Recipes, s.RecipeFS)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if s.Bundles != nil {
		for _, n := range s.Bundles.Names() {
			e, err := FromBundle(s.Bundles, n)
			if err != nil {
				return nil, err
			}
			out = append(out, e)
		}
	}
	return out, nil
}

// trustOf is section 2.3: shipped and verified is verified; shipped but
// not verified is community, reviewed without the badge. Anything not
// shipped is built here only as a team's private entry: index entries are
// built from the signed index, never from a manifest's own say-so.
func trustOf(shipped, verified bool) (Trust, Origin) {
	switch {
	case shipped && verified:
		return TrustVerified, OriginShipped
	case shipped:
		return TrustCommunity, OriginShipped
	}
	return TrustPrivate, OriginTeam
}

// FromRecipe is the entry of an app. all is the catalog the recipe's
// requires are found in, and fsys the file system it was loaded from.
func FromRecipe(r *recipes.Recipe, all map[string]*recipes.Recipe, fsys fs.FS) (Entry, error) {
	if fsys == nil {
		return Entry{}, errors.New("catalog: no file system to read the recipe from")
	}
	digest, err := recipes.Digest(fsys, r.Name)
	if err != nil {
		return Entry{}, fmt.Errorf("catalog: %s: %w", r.Name, err)
	}
	e := Entry{
		Kind: KindApp, Name: r.Name, Title: orName(r.Title, r.Name), Summary: r.Summary,
		Headline: r.Headline, SearchTerms: slices.Clone(r.SearchTerms), UseWhen: r.UseWhen, Category: r.Category, Tags: slices.Clone(r.Tags),
		Homepage: r.Homepage, License: licenseOf(r.Listing, r.License), Listing: copyListing(r.Listing),
		Version: r.Version, Revision: r.Revision, SHA256: digest, UpgradeNotes: r.Upgrade.Notes,
		Withdrawn: slices.Clone(r.Withdrawn),
	}
	e.Trust, e.Origin = trustOf(r.Shipped(), r.Verified())

	// The app first, then its own copy of each recipe it requires.
	e.Components = []Component{{Name: r.Name, Title: e.Title, Role: string(KindApp), Recipe: r.Name}}
	for _, q := range r.Requires {
		dep, ok := all[q.Recipe]
		if !ok {
			continue
		}
		e.Components = append(e.Components, Component{Name: dep.Name, Title: orName(dep.Title, dep.Name), Role: orName(dep.Category, "dependency"),
			Recipe: dep.Name, Note: "Its own copy, not shared with other apps, removed with it."})
	}

	var p parts
	smallest := smallestSize(r)
	p.addRecipe(r, all, smallest, 0)
	p.finish(&e)
	e.AITools = AITools{Groups: []string{}, FromAppAPI: p.fromAppAPI}
	return e, nil
}

// FromTemplate is the entry of a template. all is the recipe catalog its
// components come from, fsys the file system it was loaded from, and
// tools the platform tools whose AI tools it opens.
func FromTemplate(t *templates.Template, all map[string]*recipes.Recipe, fsys fs.FS, tools *bundles.Catalog) (Entry, error) {
	if fsys == nil {
		return Entry{}, errors.New("catalog: no file system to read the template from")
	}
	data, err := fs.ReadFile(fsys, t.File())
	if err != nil {
		return Entry{}, fmt.Errorf("catalog: %s: %w", t.Name, err)
	}
	e := Entry{
		Kind: KindTemplate, Name: t.Name, Title: orName(t.Title, t.Name), Summary: t.Summary,
		Headline: t.Headline, SearchTerms: slices.Clone(t.SearchTerms), UseWhen: t.UseWhen, Category: t.Category, Tags: slices.Clone(t.Tags),
		License: licenseOf(t.Listing, ""), Listing: copyListing(t.Listing),
		Version: t.Version, Revision: t.Revision, SHA256: sha256Hex(data), UpgradeNotes: t.Upgrade.Notes,
		NeedsPlatform: slices.Clone(t.NeedsPlatform),
	}

	if t.AppStack() {
		return fromAppStack(e, t, all, tools), nil
	}

	// A shipped template is verified only when every recipe it runs is.
	verified := t.Verified()
	var p parts
	rw := t.RepoWords()
	e.Components = []Component{{Name: "repository", Title: rw.Title, Role: "repository", Note: rw.Note}}
	for _, c := range t.Components {
		size := orName(c.Size, "small")
		if c.Built() {
			note := "Built from your repository by Hatchyard on every push and deployed by ArgoCD, only into this install's own space."
			if c.Expose != nil {
				note += " It gets a public address."
			}
			e.Components = append(e.Components, Component{Name: c.Name, Title: builtTitle(t), Role: string(KindApp), Note: note})
			p.addBuilt(c, size)
			continue
		}
		rec := all[c.Recipe]
		title, role := c.Recipe, "dependency"
		if rec != nil {
			title, role = orName(rec.Title, c.Recipe), orName(rec.Category, "dependency")
			p.addRecipe(rec, all, size, 0)
		}
		e.Components = append(e.Components, Component{Name: c.Name, Title: title, Role: role, Recipe: c.Recipe,
			Note: "Its own copy for this install, not shared, removed with it."})
	}
	e.Trust, e.Origin = trustOf(t.Shipped(), verified && !p.unverified)

	// The credentials its recipes need (added above), then those the
	// template asks for its built components.
	for _, c := range t.Credentials {
		p.addCredential(c.Type, c.IsRequired())
	}
	p.finish(&e)

	e.AITools = AITools{Groups: []string{}}
	for _, g := range t.AI.Tools {
		scopes, ok := toolScopes(tools, g)
		if !ok {
			continue // a group the catalog does not ship
		}
		read, write := toolCounts(scopes)
		e.AITools.Groups = append(e.AITools.Groups, g)
		e.AITools.Read += read
		e.AITools.Write += write
	}
	e.AITools.Count = e.AITools.Read + e.AITools.Write
	return e, nil
}

// fromAppStack fills the entry of an app stack: each component is an app
// of its own, followed by its own copy of each recipe it requires, as an
// app's entry lists them. Resources, images, credentials and facts are
// summed over the apps at the sizes the stack gives them; the AI tools are
// the groups the stack opens (apps), and whether any app's own API
// becomes tools. Trust is never verified yet (Template.Verified).
func fromAppStack(e Entry, t *templates.Template, all map[string]*recipes.Recipe, tools *bundles.Catalog) Entry {
	var p parts
	e.Components = []Component{}
	for _, c := range t.Components {
		rec := all[c.Recipe]
		if rec == nil {
			continue // CheckCatalog refuses this before an entry is built
		}
		title := orName(rec.Title, c.Recipe)
		e.Components = append(e.Components, Component{Name: c.Name, Title: title, Role: string(KindApp), Recipe: c.Recipe,
			Note: "Installed as an app of its own, with its own space, first-run setup, login and backups."})
		for _, q := range rec.Requires {
			dep, ok := all[q.Recipe]
			if !ok {
				continue
			}
			e.Components = append(e.Components, Component{Name: c.Name + "-" + q.As, Title: orName(dep.Title, dep.Name), Role: orName(dep.Category, "dependency"),
				Recipe: dep.Name, Note: "Its own copy for " + title + ", not shared with the other apps, removed with it."})
		}
		p.addRecipe(rec, all, orName(c.Size, "small"), 0)
	}
	e.Trust, e.Origin = trustOf(t.Shipped(), t.Verified() && !p.unverified)
	p.finish(&e)
	e.AITools = AITools{Groups: []string{}, FromAppAPI: p.fromAppAPI}
	for _, g := range t.AI.Tools {
		scopes, ok := toolScopes(tools, g)
		if !ok {
			continue
		}
		read, write := toolCounts(scopes)
		e.AITools.Groups = append(e.AITools.Groups, g)
		e.AITools.Read += read
		e.AITools.Write += write
	}
	e.AITools.Count = e.AITools.Read + e.AITools.Write
	return e
}

// FromBundle is the entry of the platform tool name in c.
func FromBundle(c *bundles.Catalog, name string) (Entry, error) {
	m, sub, err := c.Get(name)
	if err != nil {
		return Entry{}, err
	}
	data, err := fs.ReadFile(sub, "hatchyard.yaml")
	if err != nil {
		return Entry{}, fmt.Errorf("catalog: %s: %w", name, err)
	}
	e := Entry{
		Kind: KindTool, Name: m.Name, Title: platformTitle(m.Name), Summary: m.Summary,
		UseWhen: m.UseWhen, Category: listing.PlatformCategory, Tags: slices.Clone(m.Tags),
		License: licenseOf(m.Listing, ""), Listing: copyListing(m.Listing),
		Version: m.Version, Revision: m.Revision, SHA256: sha256Hex(data),
		Withdrawn: slices.Clone(m.Withdrawn),
		Images:    []Image{}, Credentials: []Credential{},
		Components: []Component{{Name: m.Name, Title: platformTitle(m.Name), Role: "platform tool",
			Note: "Installed once per workspace and shared by every app."}},
		Facts: Facts{KeepsData: m.Backup != nil, PublicWeb: !m.Internal() && len(m.Hosts) > 0},
	}
	e.Trust, e.Origin = trustOf(c.Shipped(), c.Verified(name))
	e.AITools = AITools{Groups: []string{}}
	if read, write := toolCounts(m.Scopes); read+write > 0 {
		e.AITools = AITools{Groups: []string{m.Name}, Count: read + write, Read: read, Write: write}
	}
	return e, nil
}

// parts adds up the recipes and built components an entry runs.
type parts struct {
	images               []Image
	scans                []*listing.Scan
	unscanned            bool
	cpu, memory, storage resource.Quantity
	size                 string
	creds                []Credential
	root, build, data    bool
	web, fromAppAPI      bool
	// unverified: some recipe it runs is not verified.
	unverified bool
}

// maxDepth stops a requires chain, as recipes.Digest does.
const maxDepth = 8

// addRecipe adds one running copy of r at size, and its own copy of each
// recipe it requires, at the size the engine gives it: the require's own
// size, or the same size, or small when the recipe has no such size.
func (p *parts) addRecipe(r *recipes.Recipe, all map[string]*recipes.Recipe, size string, depth int) {
	if depth > maxDepth {
		return
	}
	p.unverified = p.unverified || !r.Verified()
	sz, ok := r.Sizes[size]
	if !ok {
		size, sz = "small", r.Sizes["small"]
	}
	p.useSize(size)
	copies := int64(max(r.Run.Replicas, 1))
	addQuantity(&p.cpu, sz.CPU, copies)
	addQuantity(&p.memory, sz.Memory, copies)
	for _, v := range r.Run.Volumes {
		if v.Size == "${size.storage}" {
			addQuantity(&p.storage, sz.Storage, 1)
		} else {
			addQuantity(&p.storage, v.Size, 1)
		}
	}
	if d := r.ImageDigest(); d != "" {
		img := Image{Ref: r.ImageName(), Digest: d}
		if !slices.Contains(p.images, img) {
			p.images = append(p.images, img)
			if r.Listing != nil && r.Listing.Scan != nil && r.Listing.Scan.Digest == d {
				p.scans = append(p.scans, r.Listing.Scan)
			} else {
				p.unscanned = true
			}
		}
	}
	for _, n := range r.Needs {
		p.addCredential(n.Type, !n.Optional)
	}
	p.root = p.root || r.RunsAsRoot()
	p.build = p.build || r.Source.Build != nil
	p.data = p.data || len(r.Run.Volumes) > 0
	for _, pt := range r.Run.Ports {
		p.web = p.web || pt.Public
	}
	p.fromAppAPI = p.fromAppAPI || r.Tools.OpenAPI != nil
	for _, q := range r.Requires {
		dep, ok := all[q.Recipe]
		if !ok {
			continue
		}
		depSize := q.Size
		if depSize == "" || depSize == "inherit" {
			depSize = size
		}
		p.addRecipe(dep, all, depSize, depth+1)
	}
}

// addBuilt adds a template's built component at size.
func (p *parts) addBuilt(c templates.Component, size string) {
	cpu, memory, ok := templates.BuiltSize(size)
	if !ok {
		size = "small"
		cpu, memory, _ = templates.BuiltSize(size)
	}
	p.useSize(size)
	copies := int64(max(c.Replicas, 1))
	addQuantity(&p.cpu, cpu, copies)
	addQuantity(&p.memory, memory, copies)
	p.build = true
	p.web = p.web || c.Expose != nil
}

// useSize keeps the largest size any part runs at.
func (p *parts) useSize(size string) {
	if slices.Index(recipes.SizeNames, size) > slices.Index(recipes.SizeNames, p.size) {
		p.size = size
	}
}

// addCredential records a credential type; it is required when anything
// requires it.
func (p *parts) addCredential(typ string, required bool) {
	for i, c := range p.creds {
		if c.Type == typ {
			p.creds[i].Required = c.Required || required
			return
		}
	}
	p.creds = append(p.creds, Credential{Type: typ, Required: required})
}

// finish writes the sums into e.
func (p *parts) finish(e *Entry) {
	e.Images = append([]Image{}, p.images...)
	e.Credentials = append([]Credential{}, p.creds...)
	e.Resources = Resources{Size: p.size, CPU: quantityText(p.cpu), Memory: quantityText(p.memory), Storage: quantityText(p.storage)}
	e.Facts = Facts{RunsAsRoot: p.root, BuildsFromSource: p.build, KeepsData: p.data, PublicWeb: p.web}
	if !p.unscanned && len(p.scans) > 0 {
		worst := *p.scans[0]
		for _, s := range p.scans[1:] {
			if worse(s, &worst) {
				worst = *s
			}
		}
		e.Scan = &worst
	}
}

// worse reports whether scan a is worse than b: more critical findings,
// then more high, medium and low.
func worse(a, b *listing.Scan) bool {
	for _, d := range [][2]int{{a.Critical, b.Critical}, {a.High, b.High}, {a.Medium, b.Medium}, {a.Low, b.Low}} {
		if d[0] != d[1] {
			return d[0] > d[1]
		}
	}
	return false
}

// smallestSize is the smallest size a recipe offers: the size the install
// form starts at.
func smallestSize(r *recipes.Recipe) string {
	for _, n := range recipes.SizeNames {
		if _, ok := r.Sizes[n]; ok {
			return n
		}
	}
	return "small"
}

func addQuantity(sum *resource.Quantity, v string, times int64) {
	if v == "" {
		return
	}
	q, err := resource.ParseQuantity(v)
	if err != nil {
		return // the recipe validator refuses these
	}
	for range times {
		sum.Add(q)
	}
}

func quantityText(q resource.Quantity) string {
	if q.IsZero() {
		return ""
	}
	return q.String()
}

// scopeRank orders a bundle's scopes from least to most power; unknown
// scopes go after these, by name. The console's tool documentation orders
// them the same way (internal/console/tooldocs.go).
var scopeRank = []string{"read", "write", "build", "deploy", "admin"}

func scopeLess(a, b string) bool {
	ia, ib := slices.Index(scopeRank, a), slices.Index(scopeRank, b)
	switch {
	case ia >= 0 && ib >= 0:
		return ia < ib
	case ia >= 0:
		return true
	case ib >= 0:
		return false
	}
	return a < b
}

// toolCounts counts a tool group's tools, each under the least right that
// opens it: read is what the read right opens, write the rest.
func toolCounts(scopes map[string][]string) (read, write int) {
	names := make([]string, 0, len(scopes))
	for sc := range scopes {
		names = append(names, sc)
	}
	sort.Slice(names, func(i, j int) bool { return scopeLess(names[i], names[j]) })
	placed := map[string]bool{}
	for _, sc := range names {
		for _, tool := range scopes[sc] {
			if placed[tool] {
				continue
			}
			placed[tool] = true
			if sc == "read" {
				read++
			} else {
				write++
			}
		}
	}
	return read, write
}

// toolScopes is a tool group's scopes: the gateway's own apps tools, or a
// platform tool's.
func toolScopes(tools *bundles.Catalog, group string) (map[string][]string, bool) {
	if group == "apps" {
		return gateway.AppsBundle(nil).Scopes, true
	}
	if tools == nil {
		return nil, false
	}
	m, _, err := tools.Get(group)
	if err != nil {
		return nil, false
	}
	return m.Scopes, true
}

// platformTitles are the platform tools' names as people read them. The
// console has the same list (internal/console/stackmap.go).
var platformTitles = map[string]string{"registry": "Registry", "jenkins": "Jenkins", "gitea": "Gitea", "argocd": "ArgoCD", "rollouts": "Argo Rollouts"}

func platformTitle(name string) string {
	if t := platformTitles[name]; t != "" {
		return t
	}
	return name
}

// builtTitle is what a template's built component is called: the thing
// the person ends up with.
func builtTitle(t *templates.Template) string {
	if t.Category == "website" {
		return "Your website"
	}
	return "Your app"
}

func licenseOf(l *listing.Listing, manifest string) string {
	if l != nil && l.License != "" {
		return l.License
	}
	return manifest
}

func copyListing(l *listing.Listing) *listing.Listing {
	if l == nil {
		return nil
	}
	c := *l
	return &c
}

func orName(v, name string) string {
	if v != "" {
		return v
	}
	return name
}

func sha256Hex(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
