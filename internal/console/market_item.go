package console

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// The marketplace lists three kinds of thing. Templates (whole stacks:
// starter code, builds, deploys, a database, a domain, credentials and AI
// tools) come first; single apps from recipes are building blocks; the
// platform tools come last. A template or an app has its own page, drawn
// from the marketItem interface, so both share one listing page and one
// "What it can access" box, computed from their components.

// Item kinds.
const (
	kindTemplate = "template"
	kindApp      = "app"
)

// marketItem is anything with its own marketplace page.
type marketItem interface {
	// Kind is kindTemplate or kindApp; Name is its address in the
	// marketplace (unique within its kind).
	Kind() string
	Name() string
	Title() string
	Summary() string
	Version() string
	Category() string
	// License is the upstream licence; the listing's own wins when set.
	License() string
	Homepage() string
	// Listing is the shared listing: block (icon, screenshots, publisher,
	// verified, links, scan); nil when the item has none. AssetPrefix is
	// where its files are served below /marketplace/assets/.
	Listing() *listing.Listing
	AssetPrefix() string
	// Verified is the badge, honoured only for items that ship in the
	// binary (or, later, the signed index).
	Verified() bool
	// Components are everything installing it creates, the item itself
	// first for an app. "What it can access" lists every one.
	Components() []component
	// Tools are the AI tools installing it adds, in plain words.
	Tools() []string
	// InstallPath is the form that installs it on the stack.
	InstallPath(installID string) string
}

// component is one part of what an item installs. Recipe is set for a part
// that runs from a recipe (an app or its database); its image, user, data
// and network facts are read from it. Other parts (a Gitea repository, a
// build pipeline, a domain) say what they are in Note.
type component struct {
	Name   string
	Title  string
	Role   string // "app", "database", "repository", "pipeline", "domain", ...
	Note   string
	Recipe *recipes.Recipe
}

// recipeItem is a recipe as a marketplace item.
type recipeItem struct {
	rec *recipes.Recipe
	all map[string]*recipes.Recipe
}

func (i recipeItem) Kind() string     { return kindApp }
func (i recipeItem) Name() string     { return i.rec.Name }
func (i recipeItem) Summary() string  { return i.rec.Summary }
func (i recipeItem) Version() string  { return i.rec.Version }
func (i recipeItem) Category() string { return i.rec.Category }
func (i recipeItem) License() string  { return i.rec.License }
func (i recipeItem) Homepage() string { return i.rec.Homepage }
func (i recipeItem) Verified() bool   { return i.rec.Verified() }
func (i recipeItem) Listing() *listing.Listing {
	return i.rec.Listing
}
func (i recipeItem) AssetPrefix() string { return i.rec.Name + "/" }
func (i recipeItem) Title() string {
	if i.rec.Title != "" {
		return i.rec.Title
	}
	return i.rec.Name
}
func (i recipeItem) InstallPath(installID string) string {
	return "/installs/" + installID + "/apps/new?recipe=" + url.QueryEscape(i.rec.Name)
}
func (i recipeItem) Tools() []string {
	var out []string
	for _, c := range i.Components() {
		if c.Recipe != nil && c.Recipe.Tools.OpenAPI != nil {
			out = append(out, c.Title+" offers its API ("+c.Recipe.Tools.OpenAPI.Path+") to your AI as tools through the gateway.")
		}
	}
	return out
}
func (i recipeItem) Components() []component {
	out := []component{{Name: i.rec.Name, Title: i.Title(), Role: kindApp, Recipe: i.rec}}
	for _, q := range i.rec.Requires {
		dep, ok := i.all[q.Recipe]
		if !ok {
			continue
		}
		title := dep.Title
		if title == "" {
			title = dep.Name
		}
		role := "dependency"
		if dep.Category != "" {
			role = dep.Category
		}
		out = append(out, component{Name: dep.Name, Title: title, Role: role, Recipe: dep, Note: partNote(dep, "Your app")})
	}
	return out
}

// partNote is what the customer gets from a part that comes with an app or
// a template install (whose: "Your app", "This install"): what it is for
// them, never how we run it (shared, or a copy of its own).
func partNote(rec *recipes.Recipe, whose string) string {
	if rec != nil && rec.Category == "database" {
		if rec.Backup != nil {
			return whose + "'s database, included in your workspace's backups."
		}
		return whose + "'s database: set up and kept running for you."
	}
	return "Part of " + strings.ToLower(whose[:1]) + whose[1:] + ": set up and kept running for you."
}

// marketItemOf finds an item by kind and name. An unlisted recipe is not
// in the marketplace.
func (s *Server) marketItemOf(kind, name string) (marketItem, bool) {
	if kind == kindTemplate {
		for _, t := range s.templates {
			if t.Name() == name {
				return t, true
			}
		}
		return nil, false
	}
	rec, ok := s.marketRecipe(name)
	if !ok {
		return nil, false
	}
	return recipeItem{rec: rec, all: s.recipes}, true
}

// marketRecipe is the recipe a member may install by name: one in the
// marketplace, so not an unlisted one (such as the hourly test
// customer's), even asked for by its exact name.
func (s *Server) marketRecipe(name string) (*recipes.Recipe, bool) {
	rec, ok := s.recipes[name]
	if !ok || rec.Unlisted() {
		return nil, false
	}
	return rec, true
}

// --- what a listing shows ---

type shotRow struct {
	URL string
	Alt string
}

type credNeedRow struct {
	Title    string
	Type     string
	Optional bool
	For      string
}

type volumeRow struct {
	Path string
	Size string
}

// imageScan is the last recorded scan of a component's image.
type imageScan struct {
	Scanner  string
	Date     string
	Critical int
	High     int
	Medium   int
	Low      int
	Clean    bool
}

// listingInfo is a card's or a page's listing facts beyond its name and
// summary.
type listingInfo struct {
	Icon          string
	Publisher     string
	PublisherURL  string
	Verified      bool
	SourceURL     string
	DocsURL       string
	Homepage      string
	License       string
	IconCredit    string
	IconCreditURL string
}

func (s *Server) listingInfoOf(l *listing.Listing, assetPrefix string, verified bool) listingInfo {
	if l == nil {
		return listingInfo{}
	}
	li := listingInfo{Publisher: l.Publisher.Name, PublisherURL: l.Publisher.URL, Verified: verified,
		SourceURL: l.SourceURL, DocsURL: l.DocsURL, License: l.License}
	if l.Icon != "" {
		li.Icon = s.assetURL(assetPrefix + l.Icon)
	}
	if c := l.IconCredit; c != nil {
		li.IconCredit, li.IconCreditURL = c.Name, c.URL
	}
	return li
}

// cardRow is one item on the marketplace page.
type cardRow struct {
	Kind        string
	Name        string
	Title       string
	Summary     string
	Version     string
	Category    string
	Root        bool
	Needs       []string
	Parts       []string
	Href        string
	InstallHref string
	listingInfo
}

func (s *Server) cardOf(it marketItem, installID string) cardRow {
	c := cardRow{Kind: it.Kind(), Name: it.Name(), Title: it.Title(), Summary: it.Summary(), Version: it.Version(), Category: it.Category(),
		Href: itemHref(installID, it), InstallHref: it.InstallPath(installID), listingInfo: s.listingInfoOf(it.Listing(), it.AssetPrefix(), it.Verified())}
	seen := map[string]bool{}
	for i, comp := range it.Components() {
		if i > 0 || it.Kind() == kindTemplate {
			c.Parts = append(c.Parts, comp.Title)
		}
		if comp.Recipe == nil {
			continue
		}
		c.Root = c.Root || comp.Recipe.RunsAsRoot()
		for _, n := range comp.Recipe.Needs {
			if !seen[n.Type] {
				seen[n.Type] = true
				t := s.typeTitle(n.Type)
				if n.Optional {
					t += " (optional)"
				}
				c.Needs = append(c.Needs, t)
			}
		}
	}
	if ti, ok := it.(templateItem); ok {
		c.Parts = append(c.Parts, s.templatePlatformTitles(ti)...)
	}
	return c
}

func itemHref(installID string, it marketItem) string {
	base := "/installs/" + installID + "/market/"
	if it.Kind() == kindTemplate {
		base += "templates/"
	}
	return base + url.PathEscape(it.Name())
}

// componentView is one component on an item's page: what it is, what it
// can reach and how it is fenced in.
type componentView struct {
	Name         string
	Title        string
	Role         string
	Note         string
	Href         string
	Icon         string
	Runs         bool // from a recipe: the facts below are set
	Public       bool
	Hosts        []string
	Volumes      []volumeRow
	Generated    []string
	Image        string
	Digest       string
	DigestShort  string
	Build        bool
	User         string
	Root         bool
	ReadOnlyRoot bool
	Scan         *imageScan
}

// itemView is an item's own page.
type itemView struct {
	Kind        string
	Name        string
	Title       string
	Summary     string
	Version     string
	Category    string
	InstallHref string
	listingInfo
	Shots          []shotRow
	Components     []componentView
	CredNeeds      []credNeedRow
	SecretSettings []string
	Public         bool
	Sizes          []sizeRow
	// ShowSizes says the reader sees app sizes: the docs, and a team whose
	// plan shows them (plan.go). Install then asks for a size.
	ShowSizes bool
	Tools     []string
	AnyRoot   bool
	// Preview is the stack a template sets up, drawn like the Stack map;
	// nil for an app.
	Preview *stackMap
	// Mkt is the rest of the page: tool documentation, setup facts and
	// the Import or Install button (marketplace.go).
	Mkt *mktItemView
}

func (s *Server) itemViewOf(it marketItem, installID string) itemView {
	v := itemView{Kind: it.Kind(), Name: it.Name(), Title: it.Title(), Summary: it.Summary(), Version: it.Version(), Category: it.Category(),
		Tools:       it.Tools(),
		listingInfo: s.listingInfoOf(it.Listing(), it.AssetPrefix(), it.Verified())}
	if installID != "" {
		v.InstallHref = it.InstallPath(installID)
	}
	v.Homepage = it.Homepage()
	if v.License == "" {
		v.License = it.License()
	}
	if l := it.Listing(); l != nil {
		for i, f := range l.Screenshots {
			v.Shots = append(v.Shots, shotRow{URL: s.assetURL(it.AssetPrefix() + f),
				Alt: v.Title + " screenshot " + strconv.Itoa(i+1) + " of " + strconv.Itoa(len(l.Screenshots))})
		}
	}
	seen := map[string]bool{}
	for i, comp := range it.Components() {
		cv := componentView{Name: comp.Name, Title: comp.Title, Role: comp.Role, Note: comp.Note}
		rec := comp.Recipe
		if rec != nil {
			cv.Runs = true
			if i > 0 || it.Kind() == kindTemplate {
				if installID == "" {
					cv.Href = "/marketplace/apps/" + url.PathEscape(rec.Name)
				} else {
					cv.Href = "/installs/" + installID + "/market/" + url.PathEscape(rec.Name)
				}
			}
			cv.Icon = s.listingInfoOf(rec.Listing, rec.Name+"/", false).Icon
			s.fillComponent(&cv, rec)
			v.Public = v.Public || cv.Public
			v.AnyRoot = v.AnyRoot || cv.Root
			if i == 0 {
				v.Sizes = sizeRowsOf(rec, "")
			}
			for _, n := range rec.Needs {
				if !seen[n.Type] {
					seen[n.Type] = true
					v.CredNeeds = append(v.CredNeeds, credNeedRow{Title: s.typeTitle(n.Type), Type: n.Type, Optional: n.Optional, For: comp.Title})
				}
			}
			v.SecretSettings = append(v.SecretSettings, rec.SecretSettings()...)
		}
		v.Components = append(v.Components, cv)
	}
	return v
}

// fillComponent reads a recipe's network, data and image facts.
func (s *Server) fillComponent(cv *componentView, rec *recipes.Recipe) {
	for _, p := range rec.Run.Ports {
		cv.Public = cv.Public || p.Public
	}
	if cv.Public {
		// Each hosts entry names a public port; without one, the first
		// public port answers at the app's own name.
		for _, h := range rec.Hosts {
			cv.Hosts = append(cv.Hosts, h.Prefix)
		}
		if len(cv.Hosts) == 0 {
			cv.Hosts = []string{"<app name>"}
		}
	}
	for _, vol := range rec.Run.Volumes {
		cv.Volumes = append(cv.Volumes, volumeRow{Path: vol.Path, Size: volumeSizeText(rec, vol.Size)})
	}
	for _, sc := range rec.Secrets {
		cv.Generated = append(cv.Generated, strings.ReplaceAll(sc.Name, "_", " "))
	}
	cv.Image = rec.ImageName()
	cv.Digest = rec.ImageDigest()
	if len(cv.Digest) > len("sha256:")+12 {
		cv.DigestShort = cv.Digest[:len("sha256:")+12]
	}
	cv.Build = rec.Source.Build != nil
	if rec.Run.User != nil {
		cv.User = strconv.FormatInt(*rec.Run.User, 10)
	}
	cv.Root = rec.RunsAsRoot()
	cv.ReadOnlyRoot = rec.Run.ReadOnlyRoot
	if rec.Listing != nil && rec.Listing.Scan != nil {
		sc := rec.Listing.Scan
		cv.Scan = &imageScan{Scanner: sc.Scanner, Date: sc.Date, Critical: sc.Critical, High: sc.High, Medium: sc.Medium, Low: sc.Low,
			Clean: sc.Critical == 0 && sc.High == 0}
	}
}

// volumeSizeText says how big a volume is: a fixed size, or per size.
func volumeSizeText(rec *recipes.Recipe, size string) string {
	if size != "${size.storage}" {
		return quantityText(size)
	}
	var parts []string
	for _, n := range recipes.SizeNames {
		if sz, ok := rec.Sizes[n]; ok && sz.Storage != "" {
			parts = append(parts, quantityText(sz.Storage)+" on "+n)
		}
	}
	return strings.Join(parts, ", ")
}

// --- one item's page ---

func (s *Server) marketAppPage(w http.ResponseWriter, r *http.Request, in *Install) {
	s.marketItemPage(w, r, in, kindApp, r.PathValue("recipe"))
}

func (s *Server) marketTemplatePage(w http.ResponseWriter, r *http.Request, in *Install) {
	s.marketItemPage(w, r, in, kindTemplate, r.PathValue("template"))
}

func (s *Server) marketItemPage(w http.ResponseWriter, r *http.Request, in *Install, kind, name string) {
	it, ok := s.marketItemOf(kind, name)
	if !ok {
		s.message(w, http.StatusNotFound, "Not in the marketplace", "There is nothing by that name in the marketplace. Go back and pick one.")
		return
	}
	st := stateOf(r)
	row := rowOf(*in)
	v := s.itemViewOf(it, in.ID)
	v.ShowSizes = s.teamSeesSizes(r)
	s.mktItemOf(it, &v)
	v.Mkt.Mode, v.Mkt.ImportHref, v.Mkt.BackHref = "stack", v.InstallHref, "/installs/"+in.ID+"/market"
	if ti, ok := it.(templateItem); ok {
		v.Preview = s.templatePreviewFor(r, in, ti.t)
		v.Preview.addReadme(v.Mkt.DocsHref)
		// Inside a workspace, a platform tool is installed from the
		// workspace's own marketplace.
		for i, b := range v.Mkt.Blocks {
			if b.Tool != "" {
				v.Mkt.Blocks[i].Href = "/installs/" + in.ID + "/market#tool-" + url.PathEscape(b.Tool)
			}
		}
	}
	p := page{Title: v.Title, Account: st.account, CSRF: st.session.CSRF, Install: &row, Item: &v, CanDeploy: s.canDeploy(r),
		Wide: true, OwnHead: true}
	s.render(w, http.StatusOK, "market_app", p)
}
