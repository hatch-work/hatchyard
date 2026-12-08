package console

// The public marketplace: /marketplace (the catalog) and
// /marketplace/{kind}/{name} (one page per template, app or platform tool),
// open to anyone. Every page is drawn from the shipped manifests and
// listings alone: nothing about a team, a stack, an install, a credential or
// an account is read for a signed-out visitor, and no count comes from
// customers. Someone signed in sees the same content inside the console;
// Import then picks the stack and opens the install flow the stack pages
// already have.

import (
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"unicode"

	hb "github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// kindTool is a platform tool (a bundle) as a marketplace item.
const kindTool = "tool"

// Marketplace address kinds, as they appear in /marketplace/{kind}/{name}.
var mktKinds = []struct{ slug, kind, label, one string }{
	{"templates", kindTemplate, "Templates", "Template"},
	{"apps", kindApp, "Apps", "App"},
	{"tools", kindTool, "Platform tools", "Platform tool"},
}

func kindSlug(kind string) string {
	for _, k := range mktKinds {
		if k.kind == kind {
			return k.slug
		}
	}
	return ""
}

func kindLabel(kind string) string {
	for _, k := range mktKinds {
		if k.kind == kind {
			return k.label
		}
	}
	return ""
}

// kindOne is one item's kind in words: Template, App, Platform tool.
func kindOne(kind string) string {
	for _, k := range mktKinds {
		if k.kind == kind {
			return k.one
		}
	}
	return ""
}

// marketDocsBase is where each item's generated doc lives on GitHub:
// marketDocsBase + kind slug + "/" + name + ".md" (see marketdocs.go).
const marketDocsBase = "https://github.com/hatch-work/hatchyard/blob/main/docs/marketplace/"

// kindWord is one item's kind as a word in a sentence: template, app,
// platform tool.
func kindWord(kind string) string { return strings.ToLower(kindOne(kind)) }

// docsHref is an item's generated doc on GitHub.
func docsHref(it marketItem) string {
	return marketDocsBase + kindSlug(it.Kind()) + "/" + url.PathEscape(it.Name()) + ".md"
}

// publicHref is an item's public page.
func publicHref(it marketItem) string {
	return "/marketplace/" + kindSlug(it.Kind()) + "/" + url.PathEscape(it.Name())
}

// --- platform tools as items ---

// bundleItem is a shipped bundle as a marketplace item.
type bundleItem struct {
	m        *hb.Manifest
	verified bool
}

func (i bundleItem) Kind() string              { return kindTool }
func (i bundleItem) Name() string              { return i.m.Name }
func (i bundleItem) Title() string             { return platformTitle(i.m.Name) }
func (i bundleItem) Summary() string           { return i.m.Summary }
func (i bundleItem) Version() string           { return i.m.Version }
func (i bundleItem) Category() string          { return "platform" }
func (i bundleItem) License() string           { return "" }
func (i bundleItem) Homepage() string          { return "" }
func (i bundleItem) Verified() bool            { return i.verified }
func (i bundleItem) Listing() *listing.Listing { return i.m.Listing }
func (i bundleItem) AssetPrefix() string       { return "tools/" + i.m.Name + "/" }
func (i bundleItem) Tools() []string           { return nil }
func (i bundleItem) InstallPath(installID string) string {
	return "/installs/" + installID + "/market#tool-" + url.PathEscape(i.m.Name)
}
func (i bundleItem) Components() []component {
	return []component{{Name: i.m.Name, Title: i.Title(), Role: "platform tool",
		Note: "Installed once per workspace and shared by every app."}}
}

// allItems is every item in the marketplace: templates, apps, tools.
func (s *Server) allItems() []marketItem {
	out := append([]marketItem(nil), s.templates...)
	for _, n := range s.recipeNames {
		out = append(out, recipeItem{rec: s.recipes[n], all: s.recipes})
	}
	for _, n := range s.catalog.Names() {
		m, _, err := s.catalog.Get(n)
		if err != nil {
			continue
		}
		out = append(out, bundleItem{m: m, verified: s.catalog.Verified(n)})
	}
	return out
}

// marketItemAny finds an item of any kind, platform tools included.
func (s *Server) marketItemAny(kind, name string) (marketItem, bool) {
	if kind != kindTool {
		return s.marketItemOf(kind, name)
	}
	m, _, err := s.catalog.Get(name)
	if err != nil {
		return nil, false
	}
	return bundleItem{m: m, verified: s.catalog.Verified(name)}, true
}

// --- "use this when" and tags ---

// itemGuide is what an item may say about when to pick it: one sentence
// ("Use this when ...") and short tags. Pages and cards draw them only when
// set, and the catalog filters by tag when any item has one.
//
// Hook: templateItem implements it once templates.Template has UseWhen and
// Tags (add the two methods in templates_market.go returning i.t.UseWhen
// and i.t.Tags); nothing else needs to change.
type itemGuide interface {
	UseWhen() string
	Tags() []string
}

func guideOf(it marketItem) (string, []string) {
	if g, ok := it.(itemGuide); ok {
		return strings.TrimSpace(g.UseWhen()), g.Tags()
	}
	return "", nil
}

// --- tool documentation per item ---

// itemTools is the "Tools your AI gets" section of an item.
func (s *Server) itemTools(it marketItem) toolsView {
	switch v := it.(type) {
	case bundleItem:
		groups, err := s.bundleToolGroups(v.m.Name, nil)
		if err != nil {
			panic(err) // the shipped catalog is checked at start and by the tests
		}
		return toolsViewOf(groups)
	case templateItem:
		var groups []toolGroup
		for _, b := range v.t.AI.Tools {
			gs, err := s.bundleToolGroups(b, templateInstallGrants)
			if err != nil {
				continue // a group the catalog does not ship
			}
			groups = append(groups, gs...)
		}
		tv := toolsViewOf(groups)
		if !v.t.AppStack() { // an app stack makes no key of its own
			tv.ForTemplate, tv.KeyGrants = true, templateInstallGrants
		}
		return tv
	case recipeItem:
		for _, c := range v.Components() {
			if c.Recipe != nil && c.Recipe.Tools.OpenAPI != nil {
				return toolsView{FromApp: c.Title + " offers its own API (" + c.Recipe.Tools.OpenAPI.Path + ") as tools. They are read from the running app when it is installed, so they are listed in the workspace, not here."}
			}
		}
	}
	return toolsView{}
}

// --- the catalog ---

// facet is one filter link in the catalog's rail.
type facet struct {
	Label  string
	Value  string
	Count  int
	Href   string
	Active bool
}

// mktCard is one item in the public catalog.
type mktCard struct {
	Kind      string // the address kind: templates, apps or tools
	KindLabel string
	KindOne   string
	Name      string
	Title     string
	Summary   string
	Version   string
	Category  string
	Href      string
	Tools     int
	Parts     []string
	Root      bool
	UseWhen   string
	Tags      []string
	listingInfo
}

// catalogView is the public catalog page. It has two sections: Templates
// (ready-made workspaces), where it opens, and Building blocks (apps and
// platform tools, with those two as a filter inside the section). A
// search with no section asks everything.
type catalogView struct {
	Query    string
	Kind     string // the kind in the address: templates, blocks, apps, tools or ""
	Section  string // templates, blocks, or "" for a search of everything
	Category string
	Verified bool
	// Kinds are the two sections; Sub is the filter inside Building blocks.
	Kinds      []facet
	Sub        []facet
	Categories []facet
	VerifiedF  facet
	AllHref    string
	Cards      []mktCard
	Total      int
	Filtered   bool
}

// kindBlocks is the Building blocks section in an address: apps and
// platform tools together.
const kindBlocks = "blocks"

// maxQuery bounds the search text the catalog reads.
const maxQuery = 100

// catalogFilter is what the query string asks for.
type catalogFilter struct {
	q, kind, category string
	verified          bool
}

func (f catalogFilter) values() url.Values {
	v := url.Values{}
	if f.q != "" {
		v.Set("q", f.q)
	}
	if f.kind != "" {
		v.Set("kind", f.kind)
	}
	if f.category != "" {
		v.Set("category", f.category)
	}
	if f.verified {
		v.Set("verified", "1")
	}
	return v
}

func (f catalogFilter) href() string {
	if q := f.values().Encode(); q != "" {
		return "/marketplace?" + q
	}
	return "/marketplace"
}

// section is the part of the catalog the filter shows: the kind's section,
// Templates when nothing is asked, and everything for a search alone.
func (f catalogFilter) section() string {
	switch f.kind {
	case "templates":
		return "templates"
	case kindBlocks, "apps", "tools":
		return kindBlocks
	}
	if f.q != "" {
		return ""
	}
	return "templates"
}

// kindMatches reports whether a card is in the kind the filter asks for.
func (f catalogFilter) kindMatches(c mktCard) bool {
	switch f.kind {
	case "apps", "tools":
		return c.Kind == f.kind
	}
	switch f.section() {
	case "templates":
		return c.Kind == "templates"
	case kindBlocks:
		return c.Kind == "apps" || c.Kind == "tools"
	}
	return true
}

// matches reports whether a card passes the filter, leaving out the parts
// named in skip ("kind", "category").
func (f catalogFilter) matches(c mktCard, skip string) bool {
	if skip != "kind" && !f.kindMatches(c) {
		return false
	}
	if skip != "category" && f.category != "" && c.Category != f.category {
		return false
	}
	if f.verified && !c.Verified {
		return false
	}
	if f.q != "" {
		hay := strings.ToLower(strings.Join(append([]string{c.Title, c.Name, c.Summary, c.Category, c.Publisher, c.KindLabel, c.UseWhen}, c.Tags...), " "))
		for _, w := range strings.Fields(strings.ToLower(f.q)) {
			if !strings.Contains(hay, w) {
				return false
			}
		}
	}
	return true
}

// cleanQuery keeps a search to printable text of a sane length.
func cleanQuery(q string) string {
	q = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, q)
	q = strings.Join(strings.Fields(q), " ")
	if r := []rune(q); len(r) > maxQuery {
		q = string(r[:maxQuery])
	}
	return q
}

func (s *Server) mktCardOf(it marketItem) mktCard {
	c := s.cardOf(it, "")
	tv := s.itemTools(it)
	useWhen, tags := guideOf(it)
	return mktCard{UseWhen: useWhen, Tags: tags, Kind: kindSlug(it.Kind()), KindLabel: kindLabel(it.Kind()), KindOne: kindOne(it.Kind()), Name: it.Name(), Title: it.Title(), Summary: it.Summary(),
		Version: it.Version(), Category: it.Category(), Href: publicHref(it), Tools: tv.Total, Parts: c.Parts, Root: c.Root,
		listingInfo: c.listingInfo}
}

func (s *Server) catalogOf(r *http.Request) *catalogView {
	q := r.URL.Query()
	f := catalogFilter{q: cleanQuery(q.Get("q")), category: q.Get("category"), verified: q.Get("verified") == "1"}
	switch k := q.Get("kind"); k {
	case "templates", kindBlocks, "apps", "tools":
		f.kind = k
	}
	var all []mktCard
	cats := map[string]bool{}
	for _, it := range s.allItems() {
		c := s.mktCardOf(it)
		all = append(all, c)
		if c.Category != "" {
			cats[c.Category] = true
		}
	}
	if !cats[f.category] {
		f.category = ""
	}
	v := &catalogView{Query: f.q, Kind: f.kind, Section: f.section(), Category: f.category, Verified: f.verified, Total: len(all),
		AllHref: catalogFilter{kind: f.kind}.href()}
	v.Filtered = f.category != "" || f.verified || f.q != ""
	for _, c := range all {
		if f.matches(c, "") {
			v.Cards = append(v.Cards, c)
		}
	}
	// Each facet counts what the other filters leave.
	count := func(g catalogFilter) int {
		n := 0
		for _, c := range all {
			if g.matches(c, "") {
				n++
			}
		}
		return n
	}
	for _, k := range []struct{ kind, label string }{{"templates", "Templates"}, {kindBlocks, "Building blocks"}} {
		g := f
		g.kind = k.kind
		// Building blocks is current only on its all view; on Apps or
		// Platform tools the sub-filter below it is.
		active := v.Section == k.kind && (k.kind != kindBlocks || (f.kind != "apps" && f.kind != "tools"))
		v.Kinds = append(v.Kinds, facet{Label: k.label, Value: k.kind, Count: count(g), Href: g.href(), Active: active})
	}
	if v.Section == kindBlocks {
		for _, k := range []struct{ kind, label string }{{"apps", "Apps"}, {"tools", "Platform tools"}} {
			g := f
			g.kind = k.kind
			v.Sub = append(v.Sub, facet{Label: k.label, Value: k.kind, Count: count(g), Href: g.href(), Active: f.kind == k.kind})
		}
	}
	names := make([]string, 0, len(cats))
	for c := range cats {
		names = append(names, c)
	}
	sort.Strings(names)
	for _, cat := range names {
		n := 0
		for _, c := range all {
			if c.Category == cat && f.matches(c, "category") {
				n++
			}
		}
		if n == 0 && f.category != cat {
			continue // nothing of this category in this section
		}
		g := f
		if f.category == cat {
			g.category = "" // a second click takes the filter off
		} else {
			g.category = cat
		}
		v.Categories = append(v.Categories, facet{Label: categoryLabel(cat), Value: cat, Count: n, Href: g.href(), Active: f.category == cat})
	}
	g := f
	g.verified = !f.verified
	vf := f
	vf.verified = true
	v.VerifiedF = facet{Label: "Verified only", Count: count(vf), Href: g.href(), Active: f.verified}
	return v
}

// categoryLabel is a category as people read it.
func categoryLabel(c string) string {
	switch c {
	case "web-app":
		return "Web app"
	case "ai":
		return "AI"
	case "crm":
		return "CRM"
	}
	return inputLabel(c)
}

// marketplacePage is GET /marketplace.
func (s *Server) marketplacePage(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	p := page{Title: "Marketplace", Market: s.catalogOf(r), Wide: true, OwnHead: true, Next: "/marketplace",
		Description: "Templates and building blocks for Hatchyard: ready-made workspaces, and the apps and platform tools they are made from. Import one into a workspace.",
		Canonical:   s.publicURL + "/marketplace"}
	s.publicRender(w, r, st, "marketplace", p)
}

// publicRender draws a marketplace page for whoever asks: inside the
// console for someone signed in, in the public site's frame for everyone
// else. Only the signed-out answer may be cached.
func (s *Server) publicRender(w http.ResponseWriter, r *http.Request, st *reqState, name string, p page) {
	w.Header().Add("Vary", "Cookie")
	if st.session != nil {
		p.Account, p.CSRF = st.account, st.session.CSRF
		s.render(w, http.StatusOK, name, p)
		return
	}
	p.Landing, p.Public = true, true
	if w.Header().Get("Set-Cookie") == "" {
		w.Header().Set("Cache-Control", "public, max-age=300")
	}
	s.render(w, http.StatusOK, name, p)
}

// --- one item ---

// mktItemView is what the item page adds to itemView for the public page.
type mktItemView struct {
	KindSlug  string
	KindLabel string
	KindOne   string
	KindWord  string
	// Mode is "public" (signed out), "member" (signed in, no stack yet
	// picked) or "stack" (an install's own marketplace).
	Mode       string
	PublicHref string
	ImportHref string
	BackHref   string
	// DocsHref is the item's generated doc on GitHub: everything the page
	// leaves out.
	DocsHref string
	Tools    toolsView
	// Get is "What you get" for an app or a platform tool: one row per
	// part, in one plain sentence. A template's is split: Parts are its
	// own (the starter repository, the app built from it), Blocks are the
	// building blocks it uses, each with its own page.
	Get    []getRow
	Parts  []getRow
	Blocks []getRow
	// SetupLines are the page's Setup section: at most three short lines.
	SetupLines []string
	// The rest is for the doc only (marketdocs.go).
	UseWhen   string
	Tags      []string
	Setup     []setupFact
	SetupMode string // Automatic, Manual or None
	Inputs    []inputFact
	Bundle    *bundleFacts
	Scan      *imageScan
	ScanOf    string
	// Words is a template's own wording (templateWordsOf); nil for apps
	// and tools.
	Words *templateWords
}

// templateWords is everything a template's item page and doc say that
// depends on what kind of template it is: a project (starter code, build,
// deploy) or an app stack (ready-made apps, each installed as an app of
// its own). An empty field adds no line.
type templateWords struct {
	SetupTitle, SetupText string // the Setup fact
	SetupLine             string // the page's first Setup line
	NameAsk               string // the doc's Name line
	Net, Data, Security   string // the doc's access and security lines
}

// templateWordsOf is a template's wording, in one place.
func (s *Server) templateWordsOf(ti templateItem) *templateWords {
	if !ti.t.AppStack() {
		return &templateWords{
			SetupTitle: "Starter code",
			SetupText:  "Install pushes the starter code to a new repository in your Gitea, sets up its build and deploy, and deploys the first build. Every push after that is built, scanned and deployed.",
			SetupLine:  "Automatic: Hatchyard pushes the starter code to your Gitea, builds it and deploys it.",
			NameAsk:    "**Name**: lower-case letters, digits and dashes, starting with a letter. It names the install and its repository, and becomes part of its address.",
			Net:        "your code: built and deployed only into this workspace's own space, at the address the template names",
			Data:       "your code: in its own repository in your Gitea",
			Security:   "- **Your code**: every push is built in your workspace and scanned before it deploys; a critical finding stops the deploy.\n",
		}
	}
	var apps, parts []string
	for _, c := range ti.t.Components {
		apps = append(apps, s.recipeTitle(c.Recipe)+" ("+c.Name+")")
		parts = append(parts, c.Name)
	}
	return &templateWords{
		SetupTitle: "Apps",
		SetupText:  "Installs each app in your workspace: " + strings.Join(apps, ", ") + ". One after the other, each as an app of its own, with its own space, first-run setup, admin login, address and backups.",
		SetupLine:  "Automatic: Hatchyard installs each app in your workspace, one after the other, and does each one's first-run setup.",
		NameAsk:    "**Name**: lower-case letters, digits and dashes, starting with a letter. Each app is called by it and its part, such as " + ti.t.Name + "-" + parts[0] + ".",
	}
}

// getRow is one part of what an item gives you.
type getRow struct {
	Icon  string
	Title string
	Href  string
	Text  string
	// Tool is set for a platform tool: its bundle name.
	Tool string
}

type setupFact struct {
	Title string
	Text  string
}

type inputFact struct {
	Name     string
	Describe string
	Default  string
	Secret   bool
}

// bundleFacts are a platform tool's own access facts.
type bundleFacts struct {
	Hosts         []string
	Internal      bool
	Requires      []linkRow
	Generated     []string
	SetupOutputs  []string
	Shares        []string
	ClusterAccess []string
	SetKeys       []string
	GrantOnly     []string
	HasBackup     bool
	// The pinned Helm chart it installs.
	Chart, ChartVersion, ChartRepo string
}

type linkRow struct {
	Title string
	Href  string
}

// mktItemOf fills the public parts of an item's page.
func (s *Server) mktItemOf(it marketItem, v *itemView) {
	mv := &mktItemView{KindSlug: kindSlug(it.Kind()), KindLabel: kindLabel(it.Kind()), KindOne: kindOne(it.Kind()), KindWord: kindWord(it.Kind()),
		PublicHref: publicHref(it), DocsHref: docsHref(it), Tools: s.itemTools(it)}
	mv.UseWhen, mv.Tags = guideOf(it)
	switch x := it.(type) {
	case templateItem:
		mv.SetupMode = "Automatic"
		mv.Words = s.templateWordsOf(x)
		mv.Setup = append(mv.Setup, setupFact{mv.Words.SetupTitle, mv.Words.SetupText})
		if len(x.t.NeedsPlatform) > 0 {
			mv.Setup = append(mv.Setup, setupFact{"Platform tools", strings.Join(s.templatePlatformTitles(x), ", ") + " are installed first if the workspace does not have them yet."})
		}
		for _, n := range x.t.InputOrder {
			in := x.t.Inputs[n]
			f := inputFact{Name: inputLabel(n), Describe: in.Describe, Secret: in.Secret}
			if in.Default != nil && !in.Secret {
				f.Default = *in.Default
			}
			mv.Inputs = append(mv.Inputs, f)
		}
		if len(x.t.Credentials) > 0 {
			mv.Setup = append(mv.Setup, setupFact{"Credentials", "You pick which of your team's credentials it uses when you install it."})
		}
		for _, c := range x.Components() {
			if c.Recipe != nil {
				mv.Setup = append(mv.Setup, recipeSetupFact(c.Title, c.Recipe))
			}
		}
	case recipeItem:
		f := recipeSetupFact(x.Title(), x.rec)
		mv.Setup = append(mv.Setup, f)
		mv.SetupMode = setupModeOf(x.rec)
		for _, c := range x.Components()[1:] {
			mv.Setup = append(mv.Setup, recipeSetupFact(c.Title, c.Recipe))
		}
	case bundleItem:
		m := x.m
		bf := &bundleFacts{Internal: m.Internal(), Shares: m.Shares, ClusterAccess: m.ClusterAccess, GrantOnly: m.GrantOnly, HasBackup: m.Backup != nil}
		if h := m.Install.Helm; h != nil {
			bf.Chart, bf.ChartVersion, bf.ChartRepo = h.Chart, h.Version, h.Repo
		}
		for _, h := range m.Hosts {
			bf.Hosts = append(bf.Hosts, h.Name)
		}
		for _, q := range m.Requires {
			if rm, _, err := s.catalog.Get(q); err == nil {
				bf.Requires = append(bf.Requires, linkRow{Title: platformTitle(rm.Name), Href: "/marketplace/tools/" + url.PathEscape(rm.Name)})
			}
		}
		for _, sc := range m.Secrets {
			if len(sc.Grants) > 0 {
				bf.Generated = append(bf.Generated, sc.Name+" (a gateway key that may only "+strings.Join(sc.Grants, ", ")+")")
			} else {
				bf.Generated = append(bf.Generated, sc.Name)
			}
		}
		if m.Setup != nil {
			bf.SetupOutputs = m.Setup.Outputs
		}
		if keys, err := s.catalog.SetKeys(m.Name); err == nil {
			bf.SetKeys = keys
		}
		mv.Bundle = bf
		if len(v.Components) > 0 {
			v.Components[0].Icon = v.Icon
		}
		if m.Setup != nil {
			mv.SetupMode = "Automatic"
			mv.Setup = append(mv.Setup, setupFact{"First run", "Once its pods are ready, a setup job makes the limited accounts and keys the gateway uses (" + strings.Join(m.Setup.Outputs, ", ") + "). They stay in the gateway's secret store; your AI never sees them."})
		} else {
			mv.SetupMode = "None"
			mv.Setup = append(mv.Setup, setupFact{"First run", "Nothing to set up: it is ready when its pods are."})
		}
		if len(bf.SetKeys) > 0 {
			mv.Setup = append(mv.Setup, setupFact{"Settings", "Asked when you install it: " + strings.Join(bf.SetKeys, ", ") + "."})
		}
		if l := m.Listing; l != nil && l.Scan != nil {
			sc := l.Scan
			mv.Scan = &imageScan{Scanner: sc.Scanner, Date: sc.Date, Critical: sc.Critical, High: sc.High, Medium: sc.Medium, Low: sc.Low, Clean: sc.Critical == 0 && sc.High == 0}
			mv.ScanOf = v.Title
		}
	}
	if mv.Scan == nil {
		for _, c := range v.Components {
			if c.Scan != nil {
				mv.Scan, mv.ScanOf = c.Scan, c.Title
				break
			}
		}
	}
	if ti, ok := it.(templateItem); ok {
		mv.Parts, mv.Blocks = s.templateRowsOf(ti, v)
	} else {
		mv.Get = getRowsOf(it, v)
	}
	mv.SetupLines = setupLinesOf(it, v, mv)
	v.Mkt = mv
}

// getRowsOf is "What you get": each part with one plain sentence. A part
// that runs from a recipe says what the recipe is; the item itself and the
// other parts say what they are in their note.
func getRowsOf(it marketItem, v *itemView) []getRow {
	var out []getRow
	for i, c := range it.Components() {
		r := getRow{Title: c.Title}
		if i < len(v.Components) {
			r.Icon, r.Href = v.Components[i].Icon, v.Components[i].Href
		}
		self := i == 0 && it.Kind() != kindTemplate
		switch {
		case c.Recipe != nil && !self:
			r.Text = firstSentence(c.Recipe.Summary)
		case c.Note != "":
			r.Text = firstSentence(c.Note)
		default:
			r.Text = "The app itself, in its own space in your workspace."
		}
		out = append(out, r)
	}
	return out
}

// templateRowsOf is a template's "What you get": its own parts, then the
// building blocks it uses (its recipes and the platform tools it needs),
// each linking to its own page.
func (s *Server) templateRowsOf(ti templateItem, v *itemView) (parts, blocks []getRow) {
	for i, c := range ti.Components() {
		r := getRow{Title: c.Title}
		if i < len(v.Components) {
			r.Icon, r.Href = v.Components[i].Icon, v.Components[i].Href
		}
		if c.Recipe != nil {
			r.Text = firstSentence(c.Recipe.Summary)
			blocks = append(blocks, r)
			continue
		}
		r.Text, r.Href = firstSentence(c.Note), ""
		parts = append(parts, r)
	}
	for _, n := range s.templatePlatform(ti) {
		r := getRow{Title: platformTitle(n), Tool: n, Href: "/marketplace/tools/" + url.PathEscape(n)}
		if m, _, err := s.catalog.Get(n); err == nil {
			r.Text = firstSentence(m.Summary)
			r.Icon = s.listingInfoOf(m.Listing, "tools/"+n+"/", false).Icon
		}
		blocks = append(blocks, r)
	}
	return parts, blocks
}

// setupLinesOf is the page's Setup section: how first-run setup happens,
// what installing asks for, and for a template that missing platform tools
// come first. Nothing else.
func setupLinesOf(it marketItem, v *itemView, mv *mktItemView) []string {
	var lines, asks []string
	switch x := it.(type) {
	case templateItem:
		lines = append(lines, mv.Words.SetupLine)
		asks = append(asks, "a name")
		for _, in := range mv.Inputs {
			asks = append(asks, askText(in.Name, in.Default))
		}
		if len(x.t.Credentials) > 0 {
			asks = append(asks, "which of your team's credentials to use")
		}
	case recipeItem:
		switch mv.SetupMode {
		case "Automatic":
			l := "Automatic: Hatchyard does the first-run setup."
			if x.rec.Bootstrap.HasLogin() {
				l = "Automatic: Hatchyard does the first-run setup and shows you the admin login once."
			}
			lines = append(lines, l)
		case "Manual":
			lines = append(lines, "Manual: you finish the app's own setup page, then publish it from the console.")
		default:
			lines = append(lines, "Nothing to set up: it is ready when it starts.")
		}
		asks = append(asks, "a name", "a size")
		for _, k := range x.rec.ConfigOrder {
			c := x.rec.Config[k]
			def := ""
			if c.Default != nil && !c.Secret {
				def = *c.Default
			}
			asks = append(asks, askText(inputLabel(k), def))
		}
		for _, c := range v.CredNeeds {
			a := "which " + c.Title + " to use"
			if c.Optional {
				a += " (optional)"
			}
			asks = append(asks, a)
		}
	case bundleItem:
		if mv.SetupMode == "Automatic" {
			lines = append(lines, "Automatic: a setup job makes the accounts and keys the gateway needs.")
		} else {
			lines = append(lines, "Nothing to set up: it is ready when it starts.")
		}
		if mv.Bundle != nil {
			for _, k := range mv.Bundle.SetKeys {
				asks = append(asks, askText(inputLabel(k), ""))
			}
		}
	default:
		switch mv.SetupMode {
		case "Automatic":
			lines = append(lines, "Automatic: Hatchyard does the first-run setup.")
		case "Manual":
			lines = append(lines, "Manual: you finish the first-run setup yourself.")
		default:
			lines = append(lines, "Nothing to set up by hand.")
		}
	}
	if len(asks) > 0 {
		lines = append(lines, "At install it asks for "+joinWords(asks)+".")
	}
	if ti, ok := it.(templateItem); ok && len(ti.t.NeedsPlatform) > 0 {
		lines = append(lines, "Missing platform tools are installed first.")
	}
	return lines
}

// askText is one thing the install form asks for, in lower case, with its
// default when it has one.
func askText(label, def string) string {
	a := strings.ToLower(label)
	if def != "" {
		a += " (default " + def + ")"
	}
	return a
}

// joinWords is "a", "a and b" or "a, b and c".
func joinWords(w []string) string {
	switch len(w) {
	case 0:
		return ""
	case 1:
		return w[0]
	}
	return strings.Join(w[:len(w)-1], ", ") + " and " + w[len(w)-1]
}

// firstSentence is the first sentence of a text, on one line, cut at its
// first full stop, colon or semicolon when what comes before says enough.
func firstSentence(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	end := len(text)
	for _, sep := range []string{". ", ": ", "; "} {
		if i := strings.Index(text, sep); i >= 12 && i < end {
			end = i
		}
	}
	if end == len(text) {
		return text
	}
	return strings.TrimRight(text[:end], ".") + "."
}

func setupModeOf(rec *recipes.Recipe) string {
	switch b := rec.Bootstrap; {
	case b.Automatic():
		return "Automatic"
	case b != nil && b.Manual:
		return "Manual"
	}
	return "None"
}

func recipeSetupFact(title string, rec *recipes.Recipe) setupFact {
	switch setupModeOf(rec) {
	case "Automatic":
		text := "Automatic first-run setup: Hatchyard runs it inside the workspace before the app gets a public address."
		if rec.Bootstrap.HasLogin() {
			text += " It makes the admin login, which the console shows you once."
		}
		return setupFact{title, text}
	case "Manual":
		return setupFact{title, "Manual first-run setup: it stays private, with no public address, until you finish its own setup page and publish it from the console."}
	}
	return setupFact{title, "No first-run setup: it is ready when it starts."}
}

// marketplaceItemPage is GET /marketplace/{kind}/{name}, one route per
// kind (templates, apps, tools).
func (s *Server) marketplaceItemPage(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		it, ok := s.marketItemAny(kind, r.PathValue("name"))
		if !ok {
			s.message(w, http.StatusNotFound, "Not in the marketplace", "There is nothing by that name in the marketplace. Go back and pick one.")
			return
		}
		s.marketplaceItem(w, r, it)
	}
}

func (s *Server) marketplaceItem(w http.ResponseWriter, r *http.Request, it marketItem) {
	st := stateOf(r)
	v := s.itemViewOf(it, "")
	s.mktItemOf(it, &v)
	if ti, ok := it.(templateItem); ok {
		v.Preview = s.publicTemplatePreview(ti)
		v.Preview.addReadme(v.Mkt.DocsHref)
	}
	v.Mkt.Mode = "public"
	v.Mkt.ImportHref = "/signin?next=" + url.QueryEscape(v.Mkt.PublicHref)
	if st.session != nil {
		v.Mkt.Mode = "member"
		v.Mkt.ImportHref = v.Mkt.PublicHref + "/import"
	}
	v.Mkt.BackHref = "/marketplace"
	p := page{Title: v.Title + " · " + v.Mkt.KindOne, Item: &v, Wide: true, OwnHead: true, Description: v.Summary,
		Canonical: s.publicURL + v.Mkt.PublicHref, Next: v.Mkt.PublicHref}
	s.publicRender(w, r, st, "market_app", p)
}

// publicTemplatePreview draws a template's stack with nothing read from
// any stack: every part says what installing does.
func (s *Server) publicTemplatePreview(ti templateItem) *stackMap {
	m := templatePreview(ti.t, s.recipes, nil, false, s.catalogToolCounts())
	for _, n := range m.Nodes {
		if n.Kind == "gateway" {
			n.State, n.Tone = "comes with every workspace", "ok"
			n.TitleText = n.tooltip()
		}
	}
	return m
}

// marketplaceImport is GET /marketplace/{kind}/{name}/import: sign in
// first, then pick the stack, then the stack's own install flow.
func (s *Server) marketplaceImport(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		it, ok := s.marketItemAny(kind, r.PathValue("name"))
		if !ok {
			s.message(w, http.StatusNotFound, "Not in the marketplace", "There is nothing by that name in the marketplace. Go back and pick one.")
			return
		}
		s.importItem(w, r, it)
	}
}

func (s *Server) importItem(w http.ResponseWriter, r *http.Request, it marketItem) {
	if stateOf(r).session == nil {
		http.Redirect(w, r, "/signin?next="+url.QueryEscape(publicHref(it)), http.StatusSeeOther)
		return
	}
	s.requireSession(func(w http.ResponseWriter, r *http.Request) {
		st := stateOf(r)
		ins, err := s.store.ListInstalls(st.member.TeamID)
		if err != nil {
			panic(err)
		}
		if len(ins) == 1 {
			http.Redirect(w, r, it.InstallPath(ins[0].ID), http.StatusSeeOther)
			return
		}
		sub := strings.TrimPrefix(it.InstallPath("x"), "/installs/x")
		hub := hubInfo{Section: "marketplace", Sub: sub, Lead: "Pick the workspace to import " + it.Title() + " onto."}
		p := page{Title: "Import " + it.Title(), Account: st.account, CSRF: st.session.CSRF, Hub: &hub, TeamAdmin: st.member.Role == RoleAdmin}
		for _, in := range ins {
			p.Installs = append(p.Installs, rowOf(in))
		}
		s.render(w, http.StatusOK, "hub", p)
	})(w, r)
}

// --- sign-in's way back ---

// maxNext bounds the address sign-in returns to.
const maxNext = 512

// safeNext returns next when it is a path on this console, else "". Only a
// relative path that starts with one slash is kept: no scheme, no host, no
// "//" or "/\" (which browsers read as another site), no backslashes and
// no control characters.
func safeNext(next string) string {
	if next == "" || len(next) > maxNext || next[0] != '/' {
		return ""
	}
	if len(next) > 1 && (next[1] == '/' || next[1] == '\\') {
		return ""
	}
	for _, c := range next {
		if c < 0x20 || c == 0x7f || c == '\\' {
			return ""
		}
	}
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" || !strings.HasPrefix(u.Path, "/") {
		return ""
	}
	if slices.Contains([]string{"/signin", "/signout", "/signout-everywhere"}, u.Path) {
		return ""
	}
	return next
}

// --- robots ---

// robotsTxt lets search engines read the homepage and the marketplace and
// nothing else: every other page is behind sign-in.
const robotsTxt = `User-agent: *
Allow: /$
Allow: /marketplace
Allow: /static/
Allow: /favicon.svg
Disallow: /
`

func (s *Server) robots(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write([]byte(robotsTxt))
}
