package templates

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/upstream"
)

// Rule ids. They are stable: tests and callers match on them.
const (
	RuleYAML        = "yaml"
	RuleSchema      = "schema"
	RuleFormat      = "format-version"
	RuleName        = "name-format"
	RuleFolder      = "name-matches-folder"
	RuleRequired    = "required"
	RulePlatform    = "platform"
	RuleSource      = "source"
	RuleComponent   = "component"
	RuleDuplicate   = "duplicate"
	RuleSize        = "size"
	RuleExpose      = "expose"
	RuleHost        = "host-reserved"
	RuleWiring      = "wiring"
	RuleRef         = "ref"
	RuleSecret      = "secret-literal"
	RuleInput       = "input"
	RuleCredential  = "credential"
	RulePipeline    = "pipeline"
	RuleAI          = "ai"
	RuleListing     = "listing"
	RuleTODO        = "todo"
	RuleRecipe      = "recipe-unknown"
	RuleRecipeVer   = "recipe-version"
	RuleExport      = "dep-export"
	RuleRecipeField = "recipe-field"
	RuleStarter     = "starter"
	RuleBaseImage   = "base-image"
	RuleMeta        = "use-when-tags"
	RuleCategory    = "category"
	RuleVersion     = "version"
	RuleUpdate      = "update"
	RuleKind        = "kind"
	RuleAppStack    = "app-stack"
	RuleWire        = "wire"
)

// Limits of v1.
const (
	MaxComponents = 8
	MaxPrompts    = 5
	MaxPromptLen  = 200
	MaxReplicas   = 10
	MaxFile       = 64 << 10
	MaxTitle      = 80
	MaxSummary    = 300
	MaxInputs     = 30
	MaxWiring     = 60
	MaxValue      = 4096
	MaxPattern    = 200
	MaxUseWhen    = listing.MaxUseWhen
	MaxTags       = listing.MaxTags
	// MaxNote is the longest note a part may carry on the template's map:
	// a few words that fit inside its box.
	MaxNote = 24
)

var (
	nameRe    = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$`)
	compRe    = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,14}[a-z0-9])?$`)
	identRe   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
	envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	commitRe  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	// noteRe is a map note: plain words, no markup or template syntax.
	noteRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ,.'/+-]*$`)
)

// Parse decodes and validates one template. file is its path, such as
// "website/template.yaml"; the name-matches-folder rule is skipped when it
// has no directory. types is the credential registry. On any violation the
// error is Violations and the template is nil.
func Parse(file string, data []byte, types recipes.CredentialTypes) (*Template, error) {
	p := &parser{file: file, types: types}
	if len(data) > MaxFile {
		p.add(1, RuleSchema, fmt.Sprintf("the template is %d bytes; at most %d", len(data), MaxFile))
		return nil, p.vs
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		p.add(lineOf(err.Error()), RuleYAML, strings.TrimPrefix(err.Error(), "yaml: "))
		return nil, p.vs
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		p.add(1, RuleSchema, "the template must be a mapping of fields")
		return nil, p.vs
	}
	p.root = doc.Content[0]

	var t Template
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&t); err != nil && !errors.Is(err, io.EOF) {
		var te *yaml.TypeError
		if !errors.As(err, &te) {
			p.add(lineOf(err.Error()), RuleSchema, err.Error())
			return nil, p.sorted()
		}
		for _, e := range te.Errors {
			line := lineOf(e)
			p.add(line, RuleSchema, strings.TrimPrefix(e, fmt.Sprintf("line %d: ", line)))
		}
		return nil, p.sorted()
	}
	t.file, t.root = file, p.root
	t.WiringOrder = mappingKeys(p.root, "wiring")
	t.InputOrder = mappingKeys(p.root, "inputs")
	p.check(&t)
	for _, f := range ScanSecrets(data) {
		p.vs = append(p.vs, secretFinding(file, f))
	}
	if len(p.vs) > 0 {
		return nil, p.sorted()
	}
	return &t, nil
}

// Load reads and validates <dir>/template.yaml in fsys, and checks the
// starter folder it names exists. It is for templates that do not ship
// with Hatchyard, so it refuses the publisher names kept for those
// (ReservedPublisher).
func Load(fsys fs.FS, dir string, types recipes.CredentialTypes) (*Template, error) {
	return load(fsys, dir, types, false)
}

// LoadShippedTemplate is Load for one template built into the binary.
func LoadShippedTemplate(fsys fs.FS, dir string, types recipes.CredentialTypes) (*Template, error) {
	t, err := load(fsys, dir, types, true)
	if err != nil {
		return nil, err
	}
	t.shipped = true
	return t, nil
}

// reservedPublisherRe matches Hatch, Hatch Work and Hatchyard in any case
// or spacing: "hatch-work", "HatchWork", "Hatch  Yard".
var reservedPublisherRe = regexp.MustCompile(`(?i)^hatch[\s._-]*(work|yard)?$`)

// ReservedPublisher reports whether a publisher name is kept for the
// templates that ship with the binary.
func ReservedPublisher(name string) bool {
	return reservedPublisherRe.MatchString(strings.TrimSpace(name))
}

func load(fsys fs.FS, dir string, types recipes.CredentialTypes, shipped bool) (*Template, error) {
	file := path.Join(dir, FileName)
	data, err := fs.ReadFile(fsys, file)
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %w", file, err)
	}
	t, err := Parse(file, data, types)
	if err != nil {
		return nil, err
	}
	var vs Violations
	if shipped && strings.TrimSpace(t.UseWhen) == "" {
		vs = append(vs, Violation{file, t.line("name"), RuleMeta,
			"use_when is required for a template shipped with Hatchyard: one plain sentence on when to pick it over the others"})
	}
	if shipped && strings.TrimSpace(t.Headline) == "" {
		vs = append(vs, Violation{file, t.line("name"), RuleMeta,
			"headline is required for a template shipped with Hatchyard: a short plain phrase that says what someone gets, such as \"Your own website\""})
	}
	if shipped && t.Version == "" {
		vs = append(vs, Violation{file, t.line("name"), RuleVersion,
			"version and revision are required for a template shipped with Hatchyard: the template's own version, such as version: \"1.0.0\" and revision: 1"})
	}
	if t.Listing != nil && !shipped && ReservedPublisher(t.Listing.Publisher.Name) {
		vs = append(vs, Violation{file, t.line("listing", "publisher", "name"), RuleListing,
			fmt.Sprintf("publisher %q is kept for the templates that ship with Hatchyard; use your own name", t.Listing.Publisher.Name)})
	}
	if t.Listing != nil {
		for _, pr := range listing.CheckFiles(fsys, dir, t.Listing) {
			vs = append(vs, Violation{file, t.line(append([]string{"listing"}, pr.Loc...)...), RuleListing, pr.Msg})
		}
	}
	if s := t.Source; s != nil && s.Starter != "" {
		starter := path.Join(dir, s.Starter)
		if st, err := fs.Stat(fsys, starter); err != nil || !st.IsDir() {
			vs = append(vs, Violation{file, t.line("source", "starter"), RuleSource, fmt.Sprintf("the starter folder %s is not next to the template", s.Starter)})
		} else {
			vs = append(vs, checkStarter(fsys, starter, t)...)
		}
	}
	if len(vs) > 0 {
		return nil, vs
	}
	return t, nil
}

// LoadShipped is LoadAll for the templates built into the binary: only
// these are verified.
func LoadShipped(fsys fs.FS, catalog map[string]*recipes.Recipe, types recipes.CredentialTypes) (map[string]*Template, error) {
	all, err := loadAll(fsys, catalog, types, true)
	if err != nil {
		return nil, err
	}
	for _, t := range all {
		t.shipped = true
	}
	return all, nil
}

// LoadAll loads every <name>/template.yaml at the top of fsys and checks
// each against the recipe catalog.
func LoadAll(fsys fs.FS, catalog map[string]*recipes.Recipe, types recipes.CredentialTypes) (map[string]*Template, error) {
	return loadAll(fsys, catalog, types, false)
}

func loadAll(fsys fs.FS, catalog map[string]*recipes.Recipe, types recipes.CredentialTypes, shipped bool) (map[string]*Template, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	out := map[string]*Template{}
	var all Violations
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := fs.Stat(fsys, path.Join(e.Name(), FileName)); err != nil {
			continue
		}
		t, err := load(fsys, e.Name(), types, shipped)
		var vs Violations
		switch {
		case errors.As(err, &vs):
			all = append(all, vs...)
		case err != nil:
			return nil, err
		default:
			all = append(all, CheckCatalog(t, catalog)...)
			out[t.Name] = t
		}
	}
	if len(all) > 0 {
		return nil, all
	}
	return out, nil
}

type parser struct {
	file  string
	types recipes.CredentialTypes
	root  *yaml.Node
	vs    Violations
}

func (p *parser) add(line int, rule, msg string) {
	p.vs = append(p.vs, Violation{File: p.file, Line: line, Rule: rule, Msg: msg})
}

func (p *parser) at(rule, msg string, loc ...string) {
	_, line, _ := find(p.root, loc...)
	p.add(line, rule, msg)
}

func (p *parser) sorted() Violations {
	sort.SliceStable(p.vs, func(i, j int) bool { return p.vs[i].Line < p.vs[j].Line })
	return p.vs
}

func (p *parser) check(t *Template) {
	p.todo(p.root, nil)
	if t.Format != Format {
		p.at(RuleFormat, fmt.Sprintf("template must be %d, the format this Hatchyard reads", Format), "template")
	}
	if !nameRe.MatchString(t.Name) {
		p.at(RuleName, "name must be 1 to 30 lower-case letters, digits and dashes, starting with a letter", "name")
	} else if dir := path.Dir(p.file); dir != "." && dir != "" && path.Base(dir) != t.Name {
		p.at(RuleFolder, fmt.Sprintf("name %s must match its folder %s", t.Name, path.Base(dir)), "name")
	}
	if strings.TrimSpace(t.Title) == "" {
		p.at(RuleRequired, "title is required: the name people see on the marketplace", "title")
	}
	if strings.TrimSpace(t.Summary) == "" {
		p.at(RuleRequired, "summary is required: one sentence that says what the project is", "summary")
	}
	if len(t.Title) > MaxTitle {
		p.at(RuleSchema, fmt.Sprintf("title is at most %d characters", MaxTitle), "title")
	}
	if len(t.Summary) > MaxSummary {
		p.at(RuleSchema, fmt.Sprintf("summary is at most %d characters", MaxSummary), "summary")
	}
	if len(t.Inputs) > MaxInputs {
		p.at(RuleInput, fmt.Sprintf("at most %d inputs", MaxInputs), "inputs")
	}
	if len(t.Wiring) > MaxWiring {
		p.at(RuleWiring, fmt.Sprintf("at most %d wiring entries", MaxWiring), "wiring")
	}
	for _, k := range t.WiringOrder {
		if len(t.Wiring[k]) > MaxValue {
			p.at(RuleWiring, fmt.Sprintf("%s is longer than %d characters", k, MaxValue), "wiring", k)
		}
	}
	p.checkMeta(t)
	p.checkNotes(t)
	p.checkListing(t)
	p.checkSource(t)
	p.checkInputs(t)
	p.checkComponents(t)
	p.checkPlatform(t)
	p.checkWiring(t)
	p.checkCredentials(t)
	p.checkPipeline(t)
	p.checkAI(t)
	p.checkUpdate(t)
	p.checkAppStack(t)
}

// checkAppStack checks the kind, and that an app stack is only a list of
// ready-made apps: each component a recipe, installed as an app of its
// own the way the app order page installs one. Everything that belongs to
// a project (starter code, builds, platform tools, wiring between parts)
// is refused, and so is anything that would change how a single app is
// set up.
func (p *parser) checkAppStack(t *Template) {
	switch t.Kind {
	case "", KindAppStack:
	default:
		p.at(RuleKind, fmt.Sprintf("kind %q is not one Hatchyard knows; leave it out for a project, or write kind: %s for a set of ready-made apps", t.Kind, KindAppStack), "kind")
		return
	}
	if !t.AppStack() {
		for i, c := range t.Components {
			if c.Wire != nil {
				p.at(RuleWire, fmt.Sprintf("wire is for the apps of an app stack; a project sets %s's values in wiring", c.Name), "components", strconv.Itoa(i), "wire")
			}
			if c.Says != nil {
				p.at(RuleWire, fmt.Sprintf("says is for the apps of an app stack, beside wire; leave it out of %s", c.Name), "components", strconv.Itoa(i), "says")
			}
		}
		return
	}
	no := func(what, why string, loc ...string) {
		if _, _, ok := find(p.root, loc...); ok {
			p.at(RuleAppStack, what+" is not for an app stack: "+why, loc...)
		}
	}
	const each = "each app is installed on its own, the way the app order page installs one"
	no("source", "an app stack has no starter code; "+each, "source")
	no("needs_platform", "an app stack runs on no platform tools; "+each, "needs_platform")
	no("platform_notes", "an app stack runs on no platform tools", "platform_notes")
	no("inputs", "there is no code to read them; each app asks for its own settings at install", "inputs")
	no("wiring", "an app takes values from another app of the stack with wire: on its own component", "wiring")
	no("credentials", "each app asks for the credentials its recipe needs at install, as a single install does", "credentials")
	no("pipeline", "an app stack builds nothing", "pipeline")
	no("update", "an app stack has no starter images; each app's recipe is updated on its own", "update")
	for i, c := range t.Components {
		loc := []string{"components", strconv.Itoa(i)}
		if c.Build != nil {
			p.at(RuleAppStack, fmt.Sprintf("component %s is built from starter code; an app stack holds ready-made apps only, each from a recipe", c.Name), append(loc, "build")...)
		}
		if c.Setup != "" {
			p.at(RuleAppStack, fmt.Sprintf("leave setup out of %s: each app runs its recipe's own first-run setup before it gets its address, as a single install does", c.Name), append(loc, "setup")...)
		}
		p.checkWire(t, i, loc)
		p.checkSays(t, i, loc)
	}
}

// Limits of an app stack's wires. MaxSays is the longest side of a says:
// sentence, so the link's label fits on the picture.
const (
	MaxWires = 20
	MaxSays  = 40
)

// checkSays checks component i's says: the words for each link its wire:
// makes. Each key names a component its wire: takes a value from, and both
// sides are short plain words, like a map note.
func (p *parser) checkSays(t *Template, i int, loc []string) {
	c := t.Components[i]
	if c.Says == nil {
		return
	}
	if len(c.Wire) == 0 {
		p.at(RuleWire, fmt.Sprintf("says is the words for %s's links, so it goes beside wire: and needs one", c.Name), append(slices.Clone(loc), "says")...)
		return
	}
	givers := map[string]bool{}
	for _, v := range c.Wire {
		comp, _ := wireSource(v)
		givers[comp] = true
	}
	for _, k := range sortedKeys(c.Says) {
		at := func(msg string, more ...string) {
			p.at(RuleWire, msg, append(append(slices.Clone(loc), "says", k), more...)...)
		}
		if !givers[k] {
			at(fmt.Sprintf("%s's says names %s, but its wire takes no value from %s", c.Name, k, k))
			continue
		}
		for _, side := range []struct{ key, words string }{{"uses", c.Says[k].Uses}, {"used_by", c.Says[k].UsedBy}} {
			switch {
			case side.words == "":
				at(fmt.Sprintf("%s's says for %s needs %s: how the link reads from that side, such as \"sends email through\"", c.Name, k, side.key), side.key)
			case strings.TrimSpace(side.words) != side.words:
				at(fmt.Sprintf("%s's says for %s: %s is a few plain words, with no space at either end", c.Name, k, side.key), side.key)
			case utf8.RuneCountInString(side.words) > MaxSays:
				at(fmt.Sprintf("%s's says for %s: %s is at most %d characters, so it fits beside the link", c.Name, k, side.key, MaxSays), side.key)
			case !noteRe.MatchString(side.words):
				at(fmt.Sprintf("%s's says for %s: %s is plain text: letters, digits, spaces and , . ' / + -", c.Name, k, side.key), side.key)
			}
		}
	}
}

var (
	wireKeyRe   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}(\.[a-z][a-z0-9_]{0,62})?$`)
	wireValueRe = regexp.MustCompile(`^([a-z][a-z0-9-]{0,15})\.([a-z][a-z0-9_]{0,62})$`)
)

// checkWire checks the form of component i's wires: each key a credential
// field or a setting, each value "<component>.<value>" of a component
// written before this one, so the order the apps are written in is the
// order they install in and no two apps wait for each other. What each
// recipe gives and takes is CheckCatalog's.
func (p *parser) checkWire(t *Template, i int, loc []string) {
	c := t.Components[i]
	if len(c.Wire) > MaxWires {
		p.at(RuleWire, fmt.Sprintf("%s takes at most %d values from other apps", c.Name, MaxWires), append(loc, "wire")...)
	}
	for _, k := range sortedKeys(c.Wire) {
		at := func(msg string) { p.at(RuleWire, msg, append(slices.Clone(loc), "wire", k)...) }
		if !wireKeyRe.MatchString(k) {
			at(fmt.Sprintf("%q is not a place a value can go in %s: write <need>.<field> for a field of a credential its recipe needs, or a setting's name", k, c.Name))
			continue
		}
		if need, _, ok := strings.Cut(k, "."); ok && need == recipes.SettingsNeed {
			at(fmt.Sprintf("write the setting's name alone, without %s.", recipes.SettingsNeed))
			continue
		}
		m := wireValueRe.FindStringSubmatch(c.Wire[k])
		if m == nil {
			at(fmt.Sprintf("%s's %s comes from %q, which is not <component>.<value>, such as docs.api_token or docs.url", c.Name, k, c.Wire[k]))
			continue
		}
		j := slices.IndexFunc(t.Components, func(o Component) bool { return o.Name == m[1] })
		switch {
		case m[1] == c.Name:
			at(fmt.Sprintf("%s cannot take a value from itself", c.Name))
		case j < 0:
			at(fmt.Sprintf("%s takes %s from %s, but the stack has no component %s", c.Name, k, m[1], m[1]))
		case j > i:
			at(fmt.Sprintf("%s takes %s from %s, which is written after it; write %s first: apps install in the order written, and an app waits for the apps it takes values from", c.Name, k, m[1], m[1]))
		}
	}
}

// WireTarget is the place a wire key of a component with recipe r names,
// as the gateway names it: a credential field, a secret setting
// (settings.<name>) or a plain setting (config.<name>).
func WireTarget(r *recipes.Recipe, key string) (recipes.WireTarget, error) {
	if strings.Contains(key, ".") {
		return recipes.ParseWireTarget(r, key)
	}
	item, ok := r.Config[key]
	switch {
	case !ok:
		return recipes.WireTarget{}, fmt.Errorf("%s has no setting %s; write <need>.<field> for a field of a credential it needs", r.Name, key)
	case item.Secret:
		return recipes.WireTarget{Need: recipes.SettingsNeed, Field: key}, nil
	}
	return recipes.WireTarget{Setting: key}, nil
}

// wireSource splits a wire's value into its component and value.
func wireSource(v string) (component, value string) {
	component, value, _ = strings.Cut(v, ".")
	return component, value
}

// checkUpdate checks the update: block the update bot reads.
func (p *parser) checkUpdate(t *Template) {
	u := t.Update
	if u == nil {
		return
	}
	for _, pr := range upstream.Check(u) {
		p.at(RuleUpdate, pr.Msg, append([]string{"update"}, pr.Loc...)...)
	}
	if u.Chart != nil {
		p.at(RuleUpdate, "chart is for building blocks installed with Helm; a template moves its starter's base images", "update", "chart")
	}
	if len(u.Images) == 0 {
		p.at(RuleUpdate, "update needs images: the starter's base images to move, such as starter/Dockerfile", "update")
	}
}

// todo refuses the TODO markers the importer leaves where it could not
// fill a value in.
func (p *parser) todo(n *yaml.Node, loc []string) {
	n = deref(n)
	switch n.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			p.todo(n.Content[i+1], append(slices.Clone(loc), n.Content[i].Value))
		}
	case yaml.SequenceNode:
		for i, c := range n.Content {
			p.todo(c, append(slices.Clone(loc), strconv.Itoa(i)))
		}
	case yaml.ScalarNode:
		if strings.HasPrefix(n.Value, "TODO") || strings.Contains(n.Value, "TODO-") {
			p.add(n.Line, RuleTODO, fmt.Sprintf("%s is still a TODO the importer left: %s", strings.Join(loc, "."), n.Value))
		}
	}
}

// checkMeta checks what people and AIs choose a template by: headline,
// search_terms, use_when, tags, upgrade.notes and the category; and the
// template's own version and revision.
func (p *parser) checkMeta(t *Template) {
	for _, pr := range listing.CheckWords(listing.Words{Headline: t.Headline, Summary: t.Summary, SearchTerms: t.SearchTerms, UseWhen: t.UseWhen, Tags: t.Tags, UpgradeNotes: t.Upgrade.Notes}) {
		p.at(RuleMeta, pr.Msg, pr.Loc...)
	}
	if msg := listing.CheckCategory(t.Category); msg != "" {
		p.at(RuleCategory, msg, "category")
	}
	_, _, hasRevision := find(p.root, "revision")
	switch {
	case t.Version != "":
		if _, ok := recipes.ParseVersion(t.Version); !ok || strings.HasPrefix(t.Version, "v") || strings.ContainsAny(t.Version, "-+") {
			p.at(RuleVersion, fmt.Sprintf("version %q must be up to three dotted numbers, such as 1.0.0", t.Version), "version")
		}
		if t.Revision < 1 {
			p.at(RuleVersion, "revision must be 1 or more: it counts changes to the template at one version", "revision")
		}
	case hasRevision:
		p.at(RuleVersion, "revision needs a version: the template's own version, such as version: \"1.0.0\"", "revision")
	}
}

// checkNotes checks the short notes drawn on the template's map: each fits
// in its box, is plain text, and belongs to a part the template has.
func (p *parser) checkNotes(t *Template) {
	bad := func(note string) string {
		switch {
		case strings.TrimSpace(note) != note || note == "":
			return "a note is a few plain words, with no space at either end"
		case utf8.RuneCountInString(note) > MaxNote:
			return fmt.Sprintf("a note is at most %d characters, so it fits on the map", MaxNote)
		case !noteRe.MatchString(note):
			return "a note is plain text: letters, digits, spaces and , . ' / + -"
		}
		return ""
	}
	for i, c := range t.Components {
		if c.Note == "" {
			continue
		}
		if msg := bad(c.Note); msg != "" {
			p.at(RuleMeta, msg, "components", strconv.Itoa(i), "note")
		}
	}
	keys := make([]string, 0, len(t.PlatformNotes))
	for k := range t.PlatformNotes {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if !slices.Contains(t.NeedsPlatform, k) {
			p.at(RuleMeta, fmt.Sprintf("platform_notes has %s, which needs_platform does not list", k), "platform_notes", k)
			continue
		}
		if msg := bad(t.PlatformNotes[k]); msg != "" {
			p.at(RuleMeta, msg, "platform_notes", k)
		}
	}
}

func (p *parser) checkListing(t *Template) {
	l := t.Listing
	if l == nil {
		return
	}
	for _, pr := range listing.Check(l) {
		p.at(RuleListing, pr.Msg, append([]string{"listing"}, pr.Loc...)...)
	}
	if _, _, ok := find(p.root, "listing", "verified"); ok {
		p.at(RuleListing, "a template cannot say it is verified: only templates shipped with Hatchyard are, and the marketplace marks them itself", "listing", "verified")
	}
}

func relPath(s string) bool {
	if s == "" || strings.HasPrefix(s, "/") || strings.Contains(s, "\\") {
		return false
	}
	c := path.Clean(s)
	return c != ".." && !strings.HasPrefix(c, "../")
}

func (p *parser) checkSource(t *Template) {
	s := t.Source
	if s == nil {
		return
	}
	switch {
	case s.OwnDockerfile:
		switch {
		case !s.OwnRepo:
			p.at(RuleSource, "source.own_dockerfile goes with own_repo: the Dockerfile is in the code the team brings", "source", "own_dockerfile")
		case s.Starter != "" || s.Git != "":
			p.at(RuleSource, "source.own_dockerfile has no starter code: an install always brings the team's own code", "source")
		case s.StaticSite != nil:
			p.at(RuleSource, "source.own_dockerfile runs the team's server, so it is not a static_site", "source", "static_site")
		}
	case s.Starter != "" && s.Git != "":
		p.at(RuleSource, "source has both starter and git; keep one", "source")
	case s.Starter == "" && s.Git == "":
		p.at(RuleSource, "source needs starter (a folder next to the template) or git (a public https repository) and ref", "source")
	case s.Starter != "":
		if !relPath(s.Starter) {
			p.at(RuleSource, "source.starter must be a folder inside the template's folder", "source", "starter")
		}
		if s.Ref != "" {
			p.at(RuleSource, "source.ref goes with git, not starter", "source", "ref")
		}
	default:
		if err := checkGitURL(s.Git); err != nil {
			p.at(RuleSource, "source.git "+err.Error(), "source", "git")
		}
		if !commitRe.MatchString(s.Ref) {
			p.at(RuleSource, "source.ref must be a commit, 40 hex characters; a branch or tag can change under the template", "source", "ref")
		}
	}
	if s.OwnRepo && s.Starter == "" && !s.OwnDockerfile {
		p.at(RuleSource, "source.own_repo needs starter: a repository the team brings gets the starter's build files", "source", "own_repo")
	}
	if ss := s.StaticSite; ss != nil {
		switch {
		case !s.OwnRepo:
			p.at(RuleSource, "source.static_site goes with own_repo: it checks the code the team brings", "source", "static_site")
		case !nameRe.MatchString(ss.ServerTemplate):
			p.at(RuleSource, "source.static_site.server_template must name the template that runs a server instead", "source", "static_site", "server_template")
		}
	}
	if s.RepoName != "" && !nameRe.MatchString(s.RepoName) {
		p.at(RuleSource, "repo_name must be lower-case letters, digits and dashes", "source", "repo_name")
	}
}

func (p *parser) checkInputs(t *Template) {
	for _, name := range t.InputOrder {
		in := t.Inputs[name]
		if !identRe.MatchString(name) {
			p.at(RuleInput, fmt.Sprintf("input %q must be lower-case letters, digits and underscores", name), "inputs", name)
		}
		if in.Secret && in.Default != nil {
			p.at(RuleInput, fmt.Sprintf("input %s is secret, so it cannot have a default: a default would be in the template for everyone", name), "inputs", name, "default")
		}
		if !in.Secret && (secretKey.MatchString(name)) {
			p.at(RuleInput, fmt.Sprintf("input %s sounds like a secret; mark it secret: true", name), "inputs", name)
		}
		if in.Default != nil && looksSecret(*in.Default) {
			p.at(RuleSecret, fmt.Sprintf("input %s has a default that looks like a real credential", name), "inputs", name, "default")
		}
		if len(in.Describe) > MaxSummary {
			p.at(RuleInput, fmt.Sprintf("input %s: describe is at most %d characters", name, MaxSummary), "inputs", name, "describe")
		}
		if in.Default != nil && len(*in.Default) > MaxValue {
			p.at(RuleInput, fmt.Sprintf("input %s: default is at most %d characters", name, MaxValue), "inputs", name, "default")
		}
		if len(in.Pattern) > MaxPattern {
			p.at(RuleInput, fmt.Sprintf("input %s: pattern is at most %d characters", name, MaxPattern), "inputs", name, "pattern")
		} else if in.Pattern != "" {
			if _, err := regexp.Compile(in.Pattern); err != nil {
				p.at(RuleInput, fmt.Sprintf("input %s: pattern does not compile: %v", name, err), "inputs", name, "pattern")
			}
		}
	}
}

func (p *parser) checkComponents(t *Template) {
	if len(t.Components) == 0 {
		p.at(RuleComponent, "a template needs at least one component", "components")
	}
	if len(t.Components) > MaxComponents {
		p.at(RuleComponent, fmt.Sprintf("a template may have at most %d components", MaxComponents), "components")
	}
	seen := map[string]bool{}
	hosts := map[string]bool{}
	for i, c := range t.Components {
		loc := []string{"components", strconv.Itoa(i)}
		at := func(rule, msg string, sub ...string) { p.at(rule, msg, append(slices.Clone(loc), sub...)...) }
		if !compRe.MatchString(c.Name) {
			at(RuleComponent, "a component's name must be 1 to 16 lower-case letters, digits and dashes", "name")
		} else if seen[c.Name] {
			at(RuleDuplicate, fmt.Sprintf("there are two components named %s", c.Name), "name")
		}
		seen[c.Name] = true
		switch {
		case c.Recipe != "" && c.Build != nil:
			at(RuleComponent, fmt.Sprintf("component %s has both recipe and build; keep one", c.Name))
		case c.Recipe == "" && c.Build == nil:
			at(RuleComponent, fmt.Sprintf("component %s needs recipe (from the catalog) or build (from the starter repo)", c.Name))
		}
		if c.Size != "" && !slices.Contains(recipes.SizeNames, c.Size) {
			at(RuleSize, "size must be small, medium or large", "size")
		}
		if c.Setup != "" && c.Setup != "recipe" && c.Setup != "none" {
			at(RuleComponent, "setup must be recipe (run the recipe's bootstrap) or none", "setup")
		}
		if c.Build != nil {
			b := c.Build
			if b.From != "source" {
				at(RuleComponent, "build.from must be source: the starter repository is the only thing a template builds", "build", "from")
			}
			if t.Source == nil {
				at(RuleSource, fmt.Sprintf("component %s is built, so the template needs a source", c.Name), "build")
			}
			for k, v := range map[string]string{"dockerfile": b.Dockerfile, "context": b.Context} {
				if v != "" && !relPath(v) {
					at(RuleComponent, "build."+k+" must be a path inside the repository", "build", k)
				}
			}
			if len(c.Config) > 0 {
				at(RuleComponent, "config is for recipe components; set a built component's environment in wiring", "config")
			}
			if c.Setup != "" {
				at(RuleComponent, "setup is for recipe components; a built component sets itself up from its own code", "setup")
			}
			if r := c.Run; r != nil {
				if r.User != nil && *r.User <= 0 {
					at(RuleComponent, "run.user must be a uid above 0: built components never run as root", "run", "user")
				}
				for j, d := range r.Tmp {
					if !strings.HasPrefix(d, "/") || path.Clean(d) != d || d == "/" {
						at(RuleComponent, "run.tmp holds absolute folders, such as /tmp", "run", "tmp", strconv.Itoa(j))
					}
				}
			}
			if c.Replicas < 0 || c.Replicas > MaxReplicas {
				at(RuleComponent, fmt.Sprintf("replicas must be 1 to %d", MaxReplicas), "replicas")
			}
			if c.Expose == nil && c.Health != nil {
				at(RuleComponent, fmt.Sprintf("%s has no expose, so it is a background worker; health checks the exposed port, so leave health out", c.Name), "health")
			}
			if e := c.Expose; e.FromCode() {
				if t.Source == nil || !t.Source.OwnDockerfile {
					at(RuleExpose, "expose.port is needed: only a template whose source says own_dockerfile takes the port from the team's Dockerfile", "expose", "port")
				}
				if e.PortInput != "" {
					if in, ok := t.Inputs[e.PortInput]; !ok || in.Secret {
						at(RuleExpose, fmt.Sprintf("expose.port_input must name one of the template's inputs that is not secret, not %s", e.PortInput), "expose", "port_input")
					}
				}
			} else if e != nil && e.PortInput != "" {
				at(RuleExpose, "expose.port_input goes with expose.port left out: the port comes from the input or the team's Dockerfile", "expose", "port_input")
			}
		} else {
			if c.Recipe != "" && !nameRe.MatchString(c.Recipe) {
				at(RuleComponent, "recipe must be a recipe's name, such as postgres", "recipe")
			}
			if c.Replicas != 0 {
				at(RuleComponent, "replicas is fixed by the recipe", "replicas")
			}
			if c.Health != nil {
				at(RuleComponent, "health is fixed by the recipe", "health")
			}
			if c.Run != nil {
				at(RuleComponent, "run is fixed by the recipe", "run")
			}
			if c.Expose != nil {
				at(RuleExpose, "a recipe's public ports and hosts come from the recipe; expose is for built components", "expose")
			}
		}
		if c.Version != "" && c.Recipe == "" {
			at(RuleComponent, "version goes with recipe", "version")
		}
		if e := c.Expose; e != nil && c.Build != nil {
			switch {
			case e.FromCode():
			case e.Port < 1 || e.Port > 65535:
				at(RuleExpose, "expose.port must be 1 to 65535", "expose", "port")
			case e.Port < MinPort:
				at(RuleExpose, fmt.Sprintf("expose.port must be %d or more: programs run without root and cannot listen below %d", MinPort, MinPort), "expose", "port")
			}
			h := e.Host
			if h != "" {
				switch {
				case !nameRe.MatchString(h):
					at(RuleExpose, "expose.host must be a host label: lower-case letters, digits and dashes", "expose", "host")
				case recipes.IsReservedHost(h):
					at(RuleHost, fmt.Sprintf("%s is a host Hatchyard keeps for itself; leave expose.host out to use the install's name", h), "expose", "host")
				}
			}
			if hosts[h] {
				what := h
				if h == "" {
					what = "of the install's name (set expose.host on one of them)"
				}
				at(RuleExpose, fmt.Sprintf("two components ask for the host %s", what), "expose", "host")
			}
			hosts[h] = true
		}
		if h := c.Health; h != nil {
			switch {
			case h.TCP && h.Path != "":
				at(RuleComponent, "health is a path or tcp, not both", "health")
			case !h.TCP && !strings.HasPrefix(h.Path, "/"):
				at(RuleComponent, "health.path must start with /", "health", "path")
			}
		}
	}
}

// Implied lists the platform bundles the components need: every built
// component needs Gitea, the registry and ArgoCD (the gateway's build
// queue builds it; Jenkins is optional), and blue/green needs Argo
// Rollouts.
func (t *Template) Implied() []string {
	need := map[string]bool{}
	for _, c := range t.Components {
		if c.Built() {
			need["gitea"], need["registry"], need["argocd"] = true, true, true
			if t.Pipeline.StrategyOrDefault() == "bluegreen" {
				need["rollouts"] = true
			}
		}
	}
	var out []string
	for _, b := range Platform {
		if need[b] {
			out = append(out, b)
		}
	}
	return out
}

func (p *parser) checkPlatform(t *Template) {
	seen := map[string]bool{}
	for i, b := range t.NeedsPlatform {
		if !slices.Contains(Platform, b) {
			p.at(RulePlatform, fmt.Sprintf("%s is not a platform piece; use %s", b, strings.Join(Platform, ", ")), "needs_platform", strconv.Itoa(i))
		}
		if seen[b] {
			p.at(RuleDuplicate, fmt.Sprintf("%s is listed twice", b), "needs_platform", strconv.Itoa(i))
		}
		seen[b] = true
	}
	for _, b := range t.Implied() {
		if !seen[b] {
			p.at(RulePlatform, fmt.Sprintf("needs_platform must list %s: %s", b, impliedWhy[b]), "needs_platform")
		}
	}
}

var impliedWhy = map[string]string{
	"gitea":    "a built component's code lives in the team's Gitea",
	"registry": "a built component's image is kept in the stack's registry",
	"argocd":   "ArgoCD deploys a built component",
	"rollouts": "blue/green deploys run on Argo Rollouts",
}

func (p *parser) checkWiring(t *Template) {
	for _, key := range t.WiringOrder {
		val := t.Wiring[key]
		loc := []string{"wiring", key}
		parts := strings.SplitN(key, ".", 3)
		if len(parts) != 3 || (parts[1] != "env" && parts[1] != "config") {
			p.at(RuleWiring, fmt.Sprintf("%s must be <component>.env.<VARIABLE> or <component>.config.<setting>", key), loc...)
			continue
		}
		c, ok := t.component(parts[0])
		if !ok {
			p.at(RuleWiring, fmt.Sprintf("%s sets component %s, which is not in components", key, parts[0]), loc...)
			continue
		}
		switch {
		case parts[1] == "env" && !c.Built():
			p.at(RuleWiring, fmt.Sprintf("%s: %s is a recipe; its environment is the recipe's. Set its settings with %s.config.<setting>", key, c.Name, c.Name), loc...)
		case parts[1] == "env" && !envNameRe.MatchString(parts[2]):
			p.at(RuleWiring, fmt.Sprintf("%s is not an environment variable name", parts[2]), loc...)
		case parts[1] == "env" && parts[2] == PortEnv && t.SetsPort(c):
			p.at(RuleWiring, fmt.Sprintf("%s: Hatchyard sets %s to the port %s is served on; leave it out of wiring", key, PortEnv, c.Name), loc...)
		case parts[1] == "config" && c.Built():
			p.at(RuleWiring, fmt.Sprintf("%s: %s is built; set its environment with %s.env.<VARIABLE>", key, c.Name, c.Name), loc...)
		}
		refs, err := ParseRefs(val)
		if err != nil {
			p.at(RuleRef, fmt.Sprintf("%s: %v", key, err), loc...)
			continue
		}
		for _, r := range refs {
			switch r.Kind {
			case "dep":
				d, ok := t.component(r.Path[0])
				switch {
				case !ok:
					p.at(RuleRef, fmt.Sprintf("%s reads %s, but there is no component %s", key, r, r.Path[0]), loc...)
				case d.Built():
					p.at(RuleRef, fmt.Sprintf("%s reads %s, but %s is built and exports nothing; use ${host.%s}", key, r, d.Name, d.Name), loc...)
				case d.Name == c.Name:
					p.at(RuleRef, fmt.Sprintf("%s reads its own component", key), loc...)
				case parts[1] == "config":
					p.at(RuleRef, fmt.Sprintf("%s: a recipe's settings cannot read another component; recipes reach each other through their own requires", key), loc...)
				}
			case "input":
				if _, ok := t.Inputs[r.Path[0]]; !ok {
					p.at(RuleRef, fmt.Sprintf("%s reads %s, which is not in inputs", key, r), loc...)
				} else if t.Inputs[r.Path[0]].Secret && parts[1] == "config" {
					p.at(RuleRef, fmt.Sprintf("%s: a secret input goes to a built component's environment, never into a recipe's settings", key), loc...)
				}
			case "host", "url":
				if d, ok := t.component(r.Path[0]); !ok || d.Expose == nil {
					p.at(RuleRef, fmt.Sprintf("%s reads %s, but %s has no public host", key, r, r.Path[0]), loc...)
				}
			}
		}
		if len(refs) == 0 && parts[1] == "env" && secretKey.MatchString(parts[2]) && strings.TrimSpace(val) != "" {
			p.at(RuleSecret, fmt.Sprintf("%s holds a fixed value, but its name says it is a secret; use ${input.<name>} with secret: true, a credential, or ${dep...}", key), loc...)
		} else if looksSecret(val) {
			p.at(RuleSecret, fmt.Sprintf("%s looks like a real credential. Never put one in a template", key), loc...)
		}
	}
}

func (p *parser) checkCredentials(t *Template) {
	// An install binds one credential per type, and stores its values as
	// <type>.<field>: two entries of one type would share (and overwrite)
	// those values, so a type is listed once.
	seenType := map[string]int{}
	for i, cr := range t.Credentials {
		loc := []string{"credentials", strconv.Itoa(i)}
		if j, dup := seenType[cr.Type]; dup {
			p.at(RuleCredential, fmt.Sprintf("credentials[%d] is a second %s credential (credentials[%d] is the first); an install binds one credential per type, so list it once", i, cr.Type, j), append(loc, "type")...)
		}
		seenType[cr.Type] = i
		fields, ok := p.types.Fields(cr.Type)
		if !ok {
			p.at(RuleCredential, fmt.Sprintf("%s is not a credential type this Hatchyard knows", cr.Type), append(loc, "type")...)
		}
		c, cok := t.component(cr.For)
		if !cok {
			p.at(RuleCredential, fmt.Sprintf("credentials[%d] is for %q, which is not a component", i, cr.For), append(loc, "for")...)
			continue
		}
		if !c.Built() {
			if len(cr.Env) > 0 {
				p.at(RuleCredential, fmt.Sprintf("%s is a recipe; where the credential goes is the recipe's needs, so leave env out", c.Name), append(loc, "env")...)
			}
			continue
		}
		if len(cr.Env) == 0 {
			p.at(RuleCredential, fmt.Sprintf("%s is built, so say which variables get which fields: env: { VAR: field }", c.Name), loc...)
		}
		for _, v := range sortedKeys(cr.Env) {
			if !envNameRe.MatchString(v) {
				p.at(RuleCredential, fmt.Sprintf("%s is not an environment variable name", v), append(loc, "env", v)...)
			}
			if ok && !slices.Contains(fields, cr.Env[v]) {
				p.at(RuleCredential, fmt.Sprintf("%s has no field %s; it has %s", cr.Type, cr.Env[v], strings.Join(fields, ", ")), append(loc, "env", v)...)
			}
			if _, dup := t.Wiring[c.Name+".env."+v]; dup {
				p.at(RuleCredential, fmt.Sprintf("%s is set by both wiring and this credential", v), append(loc, "env", v)...)
			}
		}
	}
}

func (p *parser) checkPipeline(t *Template) {
	steps := t.Pipeline.Steps()
	for i, s := range steps {
		if s != "build" && s != "scan" && s != "deploy" {
			p.at(RulePipeline, fmt.Sprintf("%s is not a pipeline step; use build, scan and deploy", s), "pipeline", "on_push", strconv.Itoa(i))
		}
	}
	if slices.Contains(steps, "deploy") && !slices.Contains(steps, "scan") {
		p.at(RulePipeline, "deploy needs scan: nothing is deployed that was not scanned", "pipeline", "on_push")
	}
	if slices.Contains(steps, "scan") && !slices.Contains(steps, "build") {
		p.at(RulePipeline, "scan needs build: the scan is of the image just built", "pipeline", "on_push")
	}
	if s := t.Pipeline.Strategy; s != "" && s != "bluegreen" && s != "recreate" {
		p.at(RulePipeline, "strategy must be bluegreen or recreate", "pipeline", "strategy")
	}
}

func (p *parser) checkAI(t *Template) {
	seenTool := map[string]bool{}
	for i, g := range t.AI.Tools {
		if seenTool[g] {
			p.at(RuleDuplicate, fmt.Sprintf("%s is listed twice", g), "ai", "tools", strconv.Itoa(i))
		}
		seenTool[g] = true
		if !slices.Contains(ToolGroups, g) {
			p.at(RuleAI, fmt.Sprintf("%s is not a tool group; use %s", g, strings.Join(ToolGroups, ", ")), "ai", "tools", strconv.Itoa(i))
		} else if g != "apps" && t.AppStack() {
			p.at(RuleAppStack, fmt.Sprintf("an app stack opens only the apps tools to the AI, not %s: it runs on no platform tools", g), "ai", "tools", strconv.Itoa(i))
		} else if g == "builds" && !slices.Contains(t.NeedsPlatform, "registry") {
			// The build queue is part of the gateway, not a building
			// block; it builds into the registry.
			p.at(RuleAI, "the AI gets builds tools, so needs_platform must list registry", "ai", "tools", strconv.Itoa(i))
		} else if g != "apps" && g != "builds" && !slices.Contains(t.NeedsPlatform, g) {
			p.at(RuleAI, fmt.Sprintf("the AI gets %s tools, so needs_platform must list %s", g, g), "ai", "tools", strconv.Itoa(i))
		}
	}
	if len(t.AI.Prompts) > MaxPrompts {
		p.at(RuleAI, fmt.Sprintf("at most %d first prompts", MaxPrompts), "ai", "first_prompt_suggestions")
	}
	for i, s := range t.AI.Prompts {
		if len(s) > MaxPromptLen || strings.TrimSpace(s) == "" {
			p.at(RuleAI, fmt.Sprintf("a first prompt is 1 to %d characters", MaxPromptLen), "ai", "first_prompt_suggestions", strconv.Itoa(i))
		}
	}
}

// CheckCatalog checks what a template cannot check alone: each recipe
// component's recipe exists in the catalog and matches its version, the
// exports wiring reads exist, the settings it sets exist, and credentials
// for a recipe component match one of the recipe's needs.
func CheckCatalog(t *Template, catalog map[string]*recipes.Recipe) Violations {
	var vs Violations
	add := func(rule, msg string, loc ...string) {
		vs = append(vs, Violation{t.file, t.line(loc...), rule, msg})
	}
	for i, c := range t.Components {
		if c.Built() {
			continue
		}
		loc := []string{"components", strconv.Itoa(i)}
		r, ok := catalog[c.Recipe]
		if !ok {
			add(RuleRecipe, fmt.Sprintf("component %s uses recipe %s, which is not in the catalog", c.Name, c.Recipe), append(loc, "recipe")...)
			continue
		}
		if r.Unlisted() {
			add(RuleRecipe, fmt.Sprintf("component %s uses recipe %s, which is not offered in the catalog (listed: false)", c.Name, c.Recipe), append(loc, "recipe")...)
			continue
		}
		if c.Version != "" && !recipes.Satisfies(r.Version, c.Version) {
			add(RuleRecipeVer, fmt.Sprintf("component %s wants %s %s, but the catalog has %s", c.Name, c.Recipe, c.Version, r.Version), append(loc, "version")...)
		}
		if !t.AppStack() && (r.Run.User == nil || *r.Run.User == 0) {
			// A template install's namespace enforces pod security
			// restricted (generate.TemplateNamespaceLabels): a recipe
			// without run.user runs as uid 0 too (generate.podSecurity).
			add(RuleRecipe, fmt.Sprintf("component %s uses recipe %s, which may run as root (its run.user is 0 or not set); a template install runs nothing as root", c.Name, c.Recipe), append(loc, "recipe")...)
		}
		if t.AppStack() {
			if msg := unresolved(r, catalog, 0); msg != "" {
				add(RuleRecipe, fmt.Sprintf("component %s cannot be installed: %s", c.Name, msg), append(loc, "recipe")...)
			}
		}
		for _, k := range sortedKeys(c.Config) {
			if err := checkSetting(r, k); err != nil {
				add(RuleRecipeField, fmt.Sprintf("component %s: %v", c.Name, err), append(loc, "config", k)...)
			}
		}
		if t.AppStack() {
			for _, v := range checkWires(t, c, r, catalog) {
				add(RuleWire, v.msg, append(slices.Clone(loc), v.loc...)...)
			}
		}
	}
	for _, key := range t.WiringOrder {
		parts := strings.SplitN(key, ".", 3)
		if len(parts) == 3 && parts[1] == "config" {
			if c, ok := t.component(parts[0]); ok && !c.Built() {
				if r, ok := catalog[c.Recipe]; ok {
					if err := checkSetting(r, parts[2]); err != nil {
						add(RuleRecipeField, fmt.Sprintf("%s: %v", key, err), "wiring", key)
					}
				}
			}
		}
		refs, _ := ParseRefs(t.Wiring[key])
		for _, ref := range refs {
			if ref.Kind != "dep" {
				continue
			}
			c, ok := t.component(ref.Path[0])
			if !ok || c.Built() {
				continue
			}
			if r, ok := catalog[c.Recipe]; ok {
				if _, ok := r.Exports[ref.Path[1]]; !ok {
					add(RuleExport, fmt.Sprintf("%s reads %s, but %s exports only %s", key, ref, c.Recipe, strings.Join(sortedKeys(r.Exports), ", ")), "wiring", key)
				}
			}
		}
	}
	for i, cr := range t.Credentials {
		c, ok := t.component(cr.For)
		if !ok || c.Built() {
			continue
		}
		r, ok := catalog[c.Recipe]
		if !ok {
			continue
		}
		found := false
		for _, n := range r.Needs {
			found = found || n.Type == cr.Type
		}
		if !found {
			add(RuleCredential, fmt.Sprintf("%s does not ask for a %s credential", c.Recipe, cr.Type), "credentials", strconv.Itoa(i), "type")
		}
	}
	return vs
}

type wireProblem struct {
	msg string
	loc []string
}

// checkWires checks app stack component c's wires (recipe r) against the
// catalog: each value is one the giving app gives (an automatic setup's
// output, or its address), it fits where it goes (recipes.CheckWire: a
// token only into a field of a credential type that takes one, an admin
// login only into an app login, a plain setting only an address), and a
// credential is wired whole, from one app.
func checkWires(t *Template, c Component, r *recipes.Recipe, catalog map[string]*recipes.Recipe) []wireProblem {
	var out []wireProblem
	targets := map[string]string{}
	for _, k := range sortedKeys(c.Wire) {
		loc := []string{"wire", k}
		bad := func(err error) { out = append(out, wireProblem{fmt.Sprintf("%s's %s: %v", c.Name, k, err), loc}) }
		comp, value := wireSource(c.Wire[k])
		src, ok := t.component(comp)
		if !ok || src.Built() {
			continue // the parser said so
		}
		sr, ok := catalog[src.Recipe]
		if !ok {
			continue // the recipe check says so
		}
		tg, err := WireTarget(r, k)
		if err != nil {
			bad(err)
			continue
		}
		if err := recipes.CheckWire(sr, value, r, tg); err != nil {
			bad(err)
			continue
		}
		if _, set := c.Config[tg.Setting]; tg.Setting != "" && set {
			bad(fmt.Errorf("%s is set in config too; keep one", tg.Setting))
			continue
		}
		targets[tg.String()] = comp
	}
	if err := recipes.CheckWireSet(r, targets); err != nil {
		out = append(out, wireProblem{fmt.Sprintf("%s: %v", c.Name, err), []string{"wire"}})
	}
	return out
}

// unresolved says why a recipe's requires cannot all be installed from
// catalog, or "": each app of a stack brings its own copy of what it
// requires, as a single install does, so each must be in the catalog at a
// version that fits.
func unresolved(r *recipes.Recipe, catalog map[string]*recipes.Recipe, depth int) string {
	if depth > maxRequiresDepth {
		return fmt.Sprintf("%s requires a chain of recipes deeper than %d", r.Name, maxRequiresDepth)
	}
	for _, q := range r.Requires {
		dep, ok := catalog[q.Recipe]
		if !ok {
			return fmt.Sprintf("%s requires %s, which is not in the catalog", r.Name, q.Recipe)
		}
		if q.Version != "" && !recipes.Satisfies(dep.Version, q.Version) {
			return fmt.Sprintf("%s requires %s %s, but the catalog has %s", r.Name, q.Recipe, q.Version, dep.Version)
		}
		if msg := unresolved(dep, catalog, depth+1); msg != "" {
			return msg
		}
	}
	return ""
}

// maxRequiresDepth stops a requires chain, as recipes.Digest does.
const maxRequiresDepth = 8

func checkSetting(r *recipes.Recipe, name string) error {
	item, ok := r.Config[name]
	if !ok {
		return fmt.Errorf("recipe %s has no setting %s; it has %s", r.Name, name, strings.Join(r.ConfigOrder, ", "))
	}
	if item.Secret {
		return fmt.Errorf("%s is a secret setting of %s; the person installing sets it, never the template", name, r.Name)
	}
	return nil
}

// lineOf pulls the first "line N" out of a message, or returns 1.
func lineOf(msg string) int {
	if m := lineRe.FindStringSubmatch(msg); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return n
		}
	}
	return 1
}

var lineRe = regexp.MustCompile(`line (\d+)`)

func deref(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

// find walks loc from n and returns the deepest node reached, its line and
// whether the whole path exists.
func find(n *yaml.Node, loc ...string) (*yaml.Node, int, bool) {
	cur := deref(n)
	if cur == nil {
		return nil, 1, false
	}
	line := cur.Line
	for _, tok := range loc {
		switch cur.Kind {
		case yaml.MappingNode:
			found := false
			for i := 0; i+1 < len(cur.Content); i += 2 {
				if cur.Content[i].Value == tok {
					line = cur.Content[i].Line
					cur = deref(cur.Content[i+1])
					found = true
					break
				}
			}
			if !found {
				return cur, line, false
			}
		case yaml.SequenceNode:
			idx, err := strconv.Atoi(tok)
			if err != nil || idx < 0 || idx >= len(cur.Content) {
				return cur, line, false
			}
			cur = deref(cur.Content[idx])
			line = cur.Line
		default:
			return cur, line, false
		}
	}
	return cur, line, true
}

func mappingKeys(root *yaml.Node, loc ...string) []string {
	n, _, ok := find(root, loc...)
	if !ok || n.Kind != yaml.MappingNode {
		return nil
	}
	var out []string
	for i := 0; i+1 < len(n.Content); i += 2 {
		out = append(out, n.Content[i].Value)
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// specialHosts are names that never reach a public server.
var specialHosts = []string{"localhost", "local", "internal", "intranet", "lan", "home", "corp", "private", "arpa", "test", "invalid", "onion"}

// checkGitURL accepts only https to a public DNS name, with no user name,
// password, port, query or fragment: the box clones it, so it must not be
// able to reach the stack's own network.
func checkGitURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("must be an https address, such as https://github.com/owner/repo.git")
	}
	if u.User != nil {
		return fmt.Errorf("must not hold a user name or password: the repository must be public")
	}
	if u.RawQuery != "" || u.Fragment != "" || u.Port() != "" {
		return fmt.Errorf("must have no port, query or fragment")
	}
	h := strings.ToLower(u.Hostname())
	if _, err := netip.ParseAddr(h); err == nil {
		return fmt.Errorf("must name its host, not an IP address")
	}
	if !strings.Contains(h, ".") {
		return fmt.Errorf("must be a public host name with a domain, not %s", h)
	}
	for _, sp := range specialHosts {
		if h == sp || strings.HasSuffix(h, "."+sp) {
			return fmt.Errorf("must be a public host; %s is not", h)
		}
	}
	return nil
}

// checkStarter refuses links and other non-regular files in a starter (a
// link could push a file from outside the folder) and requires every FROM
// in its Dockerfiles to be pinned by digest.
func checkStarter(fsys fs.FS, starter string, t *Template) Violations {
	file := t.file
	var vs Violations
	dockerfiles := map[string]bool{}
	for _, c := range t.Components {
		if c.Build != nil {
			d := c.Build.Dockerfile
			if d == "" {
				d = "Dockerfile"
			}
			dockerfiles[path.Join(starter, d)] = true
		}
	}
	_ = fs.WalkDir(fsys, starter, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			vs = append(vs, Violation{file, t.line("source", "starter"), RuleStarter, fmt.Sprintf("%s cannot be read: %v", p, err)})
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 || (!d.IsDir() && !d.Type().IsRegular()) {
			vs = append(vs, Violation{file, t.line("source", "starter"), RuleStarter, fmt.Sprintf("%s is a link or a special file; a starter holds only folders and regular files", p)})
			return nil
		}
		base := path.Base(p)
		if !d.IsDir() && (base == "Dockerfile" || strings.HasPrefix(base, "Dockerfile.") || strings.HasSuffix(strings.ToLower(base), ".dockerfile")) {
			dockerfiles[p] = true
		}
		return nil
	})
	for _, df := range sortedKeys(dockerfiles) {
		data, err := fs.ReadFile(fsys, df)
		if err != nil {
			vs = append(vs, Violation{file, t.line("components"), RuleBaseImage, fmt.Sprintf("%s is named by a build but is not in the starter", df)})
			continue
		}
		for _, pr := range CheckDockerfile(data) {
			vs = append(vs, Violation{file, t.line("source", "starter"), RuleBaseImage, df + ": " + pr})
		}
	}
	return vs
}

var digestPinRe = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)

// CheckDockerfile requires every FROM to name an image pinned by digest,
// an earlier stage, or scratch.
func CheckDockerfile(data []byte) []string {
	var out []string
	stages := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	line := 0
	for sc.Scan() {
		line++
		f := strings.Fields(sc.Text())
		if len(f) == 0 || !strings.EqualFold(f[0], "FROM") {
			continue
		}
		args := f[1:]
		for len(args) > 0 && strings.HasPrefix(args[0], "--") {
			args = args[1:]
		}
		if len(args) == 0 {
			out = append(out, fmt.Sprintf("line %d: FROM names no image", line))
			continue
		}
		img := args[0]
		// A stage name counts only when an earlier FROM made it, so
		// "FROM node AS node" is checked as the image node.
		switch {
		case strings.EqualFold(img, "scratch"), stages[strings.ToLower(img)] && !strings.Contains(img, "/"):
		case strings.Contains(img, "$"):
			out = append(out, fmt.Sprintf("line %d: FROM %s uses a variable; name the image pinned by digest", line, img))
		case !digestPinRe.MatchString(img):
			out = append(out, fmt.Sprintf("line %d: FROM %s is not pinned by digest; write image:tag@sha256:<digest>", line, img))
		}
		if len(args) >= 3 && strings.EqualFold(args[1], "AS") {
			stages[strings.ToLower(args[2])] = true
		}
	}
	return out
}
