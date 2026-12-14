// Package templates reads stack templates and plans their install.
//
// A template (template.yaml) is a whole working project, not one program: a
// starter repository pushed into the team's Gitea, the platform pieces that
// build and deploy it (Gitea, Jenkins, ArgoCD, Argo Rollouts), the
// off-the-shelf parts it uses (recipes, such as postgres), how those parts
// are wired together, the credentials it needs from the team's vault, and
// the MCP tools the AI gets. It adds no Kubernetes objects of its own: it
// composes bundles, recipes and a starter repo.
//
// Parse validates one template with line-numbered violations, the way
// recipes are validated; CheckCatalog checks it against the recipes it
// names; Plan turns it into an ordered, pure install plan; DeployFiles
// writes the deploy/ folder of a built component in Go; Import drafts a
// template from a docker-compose file.
//
// A template with kind: app-stack is an app stack instead: a few ready-made
// apps installed in one go, each as an ordinary app of its own (its own
// space, first-run setup, admin login, credentials, address and backups).
// It has recipe components only: no starter code, no build and no platform
// tools. Its plan is one StepApp per component.
//
// The format is docs/specs/2026-12-04-hatchyard-templates.md.
package templates

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/upstream"
)

// Format is the template format version this package reads.
const Format = 1

// FileName is the name of a template file inside its folder.
const FileName = "template.yaml"

// Template is a decoded template.yaml.
type Template struct {
	Format int    `yaml:"template"`
	Name   string `yaml:"name"`
	// Kind is empty for a project (starter code, build, deploy) or
	// KindAppStack for an app stack: recipe components only, each
	// installed as an app of its own.
	Kind string `yaml:"kind"`
	// Version is the template's own version, up to three dotted numbers
	// such as 1.0.0, and Revision counts changes at one version. They only
	// change what new installs get: the team owns its repository after
	// install. Required for templates shipped with Hatchyard.
	Version  string `yaml:"version"`
	Revision int    `yaml:"revision"`
	Title    string `yaml:"title"`
	Summary  string `yaml:"summary"`
	// Headline is a plain outcome phrase for the marketplace card, such as
	// "Your own website"; required for templates shipped with Hatchyard.
	Headline string `yaml:"headline"`
	// SearchTerms are up to three names people may search for: matched by search only and never shown on any page (no other company's
	// brand names appear in the console).
	SearchTerms []string `yaml:"search_terms"`
	Category    string   `yaml:"category"`
	// UseWhen is one plain sentence on when to pick this template over
	// the others; required for templates shipped with Hatchyard.
	UseWhen string `yaml:"use_when"`
	// Tags are short lower-case words people and AIs filter templates by.
	Tags []string `yaml:"tags"`
	// Listing is the recipes' listing: block (icon, screenshots,
	// publisher, links); verified may not be set here.
	Listing *listing.Listing `yaml:"listing"`

	// NeedsPlatform are the platform bundles the template runs on. Missing
	// ones are installed first.
	NeedsPlatform []string `yaml:"needs_platform"`
	// PlatformNotes are short notes drawn on the template's map beside the
	// platform tools it needs, such as gitea: "your code lives here". A key
	// must be in NeedsPlatform; see Component.Note for the limits.
	PlatformNotes map[string]string `yaml:"platform_notes"`
	Source        *Source           `yaml:"source"`
	Inputs        map[string]Input  `yaml:"inputs"`
	Components    []Component       `yaml:"components"`
	// Wiring sets a component's environment or a recipe's settings:
	// "<component>.env.<VAR>" or "<component>.config.<name>" -> a value that
	// may use ${dep.<component>.<export>}, ${input.<name>} and
	// ${host.<component>}.
	Wiring      map[string]string `yaml:"wiring"`
	Credentials []Credential      `yaml:"credentials"`
	Pipeline    Pipeline          `yaml:"pipeline"`
	AI          AI                `yaml:"ai"`
	// Upgrade is what to know before moving to this revision.
	Upgrade Upgrade `yaml:"upgrade"`
	// Update is where the update bot watches for new releases of the
	// starter's base images (docs/catalog-updates.md). The bot moves the
	// images and raises the template's revision; the template's own
	// version stays.
	Update *upstream.Update `yaml:"update"`

	// WiringOrder is the wiring keys in file order.
	WiringOrder []string `yaml:"-"`
	// InputOrder is the input names in file order.
	InputOrder []string `yaml:"-"`

	file    string
	root    *yaml.Node
	shipped bool
}

// File is the path the template was read from.
func (t *Template) File() string { return t.file }

func (t *Template) line(loc ...string) int {
	if t.root == nil {
		return 1
	}
	_, line, _ := find(t.root, loc...)
	return line
}

// Verified reports whether the marketplace may show the verified badge:
// only templates shipped in the Hatchyard binary (LoadShipped) are. A
// template cannot say it is verified (Ruling I7). An app stack is never
// verified yet: it is a community entry until the catalog's smoke job
// installs stacks too.
func (t *Template) Verified() bool { return t.shipped && !t.AppStack() }

// The kinds of template. KindAppStack is written in template.yaml;
// KindTemplate is how a project (kind left out) is reported to clients,
// such as templates.find.
const (
	// KindTemplate is a project: starter code, a build and a deploy,
	// installed with templates.install.
	KindTemplate = "template"
	// KindAppStack is an app stack: ready-made apps, each installed as an
	// app of its own.
	KindAppStack = "app-stack"
)

// AppStack reports whether the template is an app stack: a few ready-made
// apps, each installed as an app of its own.
func (t *Template) AppStack() bool { return t.Kind == KindAppStack }

// KindName is the template's kind as clients see it: KindAppStack or
// KindTemplate.
func (t *Template) KindName() string {
	if t.AppStack() {
		return KindAppStack
	}
	return KindTemplate
}

// InputLabel is an input's (or any snake_case name's) name in plain
// words: underscores become spaces and the first letter is upper case,
// so site_title is "Site title". Every place that shows a name as a label
// uses it.
func InputLabel(name string) string {
	s := strings.ReplaceAll(name, "_", " ")
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// Shipped reports whether the template came with the binary.
func (t *Template) Shipped() bool { return t.shipped }

// Source is the starter code pushed into the team's Gitea at install:
// exactly one of Starter (a folder next to template.yaml) or Git (a public
// https repository at a pinned commit).
type Source struct {
	Starter string `yaml:"starter"`
	Git     string `yaml:"git"`
	Ref     string `yaml:"ref"`
	// RepoName is the repository in the team's yard organisation; empty
	// means the install's name.
	RepoName string `yaml:"repo_name"`
	// OwnRepo says an install may bring the team's own public repository
	// instead of the starter (templates.install's source_repo and
	// source_ref): it is copied into Gitea and gets only the starter's
	// build files and the deploy files it lacks. It needs Starter, or
	// OwnDockerfile.
	OwnRepo bool `yaml:"own_repo"`
	// StaticSite says the repository is a website served as files: an
	// upload or a copied repository that looks like a server app is
	// refused (ServerShape), and the answer points to ServerTemplate.
	StaticSite *StaticSite `yaml:"static_site"`
	// OwnDockerfile says the code the team brings holds its own
	// Dockerfile, which the build uses as it is: the template has no
	// starter and adds no build files, and an install must bring code
	// (uploaded files or source_repo). Code without a Dockerfile is
	// refused (RefuseCode). It needs OwnRepo.
	OwnDockerfile bool `yaml:"own_dockerfile"`
}

// StaticSite is source.static_site.
type StaticSite struct {
	// ServerTemplate is the template the refusal suggests instead: one
	// that runs the team's server.
	ServerTemplate string `yaml:"server_template"`
}

// Input is a value asked for at install. A secret input is never shown
// again and never part of the template; it goes into the component's
// Secret.
type Input struct {
	Default  *string `yaml:"default"`
	Secret   bool    `yaml:"secret"`
	Describe string  `yaml:"describe"`
	Pattern  string  `yaml:"pattern"`
}

// Component is one running part: a recipe from the catalog, or an image
// built from the starter repository and deployed by ArgoCD.
type Component struct {
	Name   string `yaml:"name"`
	Recipe string `yaml:"recipe"`
	// Version constrains the recipe's version, like a recipe's requires.
	Version string            `yaml:"version"`
	Build   *ComponentBuild   `yaml:"build"`
	Size    string            `yaml:"size"`
	Config  map[string]string `yaml:"config"`
	Expose  *Expose           `yaml:"expose"`
	Health  *Health           `yaml:"health"`
	// Setup is how a recipe component is set up after its first start:
	// "recipe" runs the recipe's own bootstrap: block (the recipe-bootstrap
	// format), "none" skips it. Empty means recipe when the recipe has one.
	Setup string `yaml:"setup"`
	// Note is a short plain note drawn on the template's map beside this
	// part, such as "your data": at most MaxNote characters, letters,
	// digits, spaces and simple punctuation.
	Note string `yaml:"note"`
	// Replicas of a built component; 0 means 1.
	Replicas int `yaml:"replicas"`
	// Run is how a built component's container runs, with a recipe's
	// run fields of the same names.
	Run *ComponentRun `yaml:"run"`
	// Wire, in an app stack only, fills values of this app from an app
	// written before it, so the person installing is not asked for them:
	// "<need>.<field>" (a field of a credential the recipe needs) or
	// "<setting>" (one of the recipe's settings) -> "<component>.<value>",
	// where value is one of that app's bootstrap outputs (api_token…) or
	// url, host or port: its address inside the cluster. The rules of what
	// may go where are recipes.CheckWire's.
	Wire map[string]string `yaml:"wire"`
	// Says is how this app's link to each app its wire: takes values from
	// reads, keyed by the giving component's name: the console draws a
	// link between two apps only when it has these words.
	Says map[string]WireSays `yaml:"says"`
}

// WireSays is how a link reads, from each side: Uses "sends email through",
// UsedBy "sends the email for". Each is plain words, at most MaxSays
// characters.
type WireSays struct {
	Uses   string `yaml:"uses"`
	UsedBy string `yaml:"used_by"`
}

// ComponentRun is the run settings of a built component.
type ComponentRun struct {
	// User is the uid the image runs as; it must not be 0. Unset means the
	// image's own USER, which must then be numeric.
	User         *int64   `yaml:"user"`
	ReadOnlyRoot bool     `yaml:"readOnlyRoot"`
	Tmp          []string `yaml:"tmp"`
}

// Built reports whether the component is built from the starter repo.
func (c Component) Built() bool { return c.Build != nil }

// ComponentBuild builds an image from the starter repository.
type ComponentBuild struct {
	From       string `yaml:"from"` // "source": the template's starter repo
	Dockerfile string `yaml:"dockerfile"`
	Context    string `yaml:"context"`
}

// Expose gives a component a public hostname: <host>.<stack domain>.
type Expose struct {
	// Host is the host label; empty means the install's name.
	Host string `yaml:"host"`
	// Port is the port the program listens on. Left out, in a template
	// whose source says own_dockerfile only, the port comes from the
	// team's code: the input PortInput when it is given, else the first
	// TCP port the component's Dockerfile EXPOSEs (CodePorts).
	Port int `yaml:"port"`
	// PortInput names the input that gives the port when Port is left
	// out; it wins over the Dockerfile's EXPOSE.
	PortInput string `yaml:"port_input"`
}

// FromCode reports whether the port comes from the team's code (Port is
// left out).
func (e *Expose) FromCode() bool { return e != nil && e.Port == 0 }

// Health is how a built component is checked on its exposed port: an
// HTTP GET of Path, which must answer 200-399, or with TCP only that the
// port takes a connection. Exactly one of them.
type Health struct {
	Path string `yaml:"path"`
	TCP  bool   `yaml:"tcp"`
}

// Credential asks the team's vault for a credential by type. For a built
// component, Env maps variables to the credential's fields; for a recipe
// component the recipe's own needs say where it goes.
type Credential struct {
	Type     string            `yaml:"type"`
	For      string            `yaml:"for"`
	Required *bool             `yaml:"required"`
	Env      map[string]string `yaml:"env"`
}

// IsRequired is Required with its default, true.
func (c Credential) IsRequired() bool { return c.Required == nil || *c.Required }

// Pipeline is what happens when code is pushed.
type Pipeline struct {
	// OnPush is the steps a push runs, from build, scan and deploy. Absent
	// means all three; [] turns the pipeline off.
	OnPush   []string `yaml:"on_push"`
	Strategy string   `yaml:"strategy"` // bluegreen (default) or recreate

	onPushSet bool
}

// UnmarshalYAML tells an absent on_push from an empty one.
func (p *Pipeline) UnmarshalYAML(n *yaml.Node) error {
	type plain Pipeline
	var q plain
	if err := n.Decode(&q); err != nil {
		return err
	}
	*p = Pipeline(q)
	_, _, p.onPushSet = find(n, "on_push")
	return nil
}

// Steps is OnPush with its default.
func (p Pipeline) Steps() []string {
	if !p.onPushSet && len(p.OnPush) == 0 {
		return []string{"build", "scan", "deploy"}
	}
	return p.OnPush
}

// StrategyOrDefault is Strategy with its default, bluegreen.
func (p Pipeline) StrategyOrDefault() string {
	if p.Strategy == "" {
		return "bluegreen"
	}
	return p.Strategy
}

// AI is what the team's AI gets: the tool groups opened for this project
// and the first things to ask it.
type AI struct {
	Tools   []string `yaml:"tools"`
	Prompts []string `yaml:"first_prompt_suggestions"`
}

// Upgrade is what to know before moving to a template's revision.
type Upgrade struct {
	// Notes says in plain words what to do before upgrading, at most
	// listing.MaxUpgradeNotes characters.
	Notes string `yaml:"notes"`
}

// Platform pieces a template may name, in an order they can be installed
// in: each after the pieces its bundle requires (argocd requires gitea and
// rollouts; jenkins requires gitea, argocd and registry).
var Platform = []string{"gitea", "registry", "rollouts", "argocd", "jenkins"}

// ToolGroups are the gateway tool groups a template may open for the AI.
var ToolGroups = []string{"gitea", "builds", "jenkins", "argocd", "apps"}

func (t *Template) component(name string) (Component, bool) {
	for _, c := range t.Components {
		if c.Name == name {
			return c, true
		}
	}
	return Component{}, false
}

// Violation is one broken rule in a template. Rule is a stable id.
type Violation struct {
	File string
	Line int
	Rule string
	Msg  string
}

func (v Violation) Error() string {
	return fmt.Sprintf("%s:%d: %s: %s", v.File, v.Line, v.Rule, v.Msg)
}

// Violations is every rule a template breaks, sorted by line.
type Violations []Violation

func (vs Violations) Error() string {
	lines := make([]string, len(vs))
	for i, v := range vs {
		lines[i] = v.Error()
	}
	return strings.Join(lines, "\n")
}
