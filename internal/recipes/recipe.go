// Package recipes reads community recipes and resolves them for the engine.
//
// A recipe (recipe.yaml) says how to run one open-source project: the image,
// pinned by digest; its environment, ports and volumes; the settings a user
// may tune; size presets; generated secrets; the credentials it needs, by
// type only; and the recipes it depends on. It has no templates, no
// Kubernetes YAML and no Helm: values may only reference other values with
// ${...} from a closed list (refs.go), and the engine builds every object in
// Go (internal/engine/generate).
//
// Load parses and validates one recipe, CheckCatalog checks requires across
// recipes, and Resolve applies a size, the user's config, generated secrets,
// credentials and dependency exports to give the concrete values the
// generator needs.
//
// The format is section 2 of docs/specs/2026-12-04-hatchyard-engine.md; the
// guide for authors is docs/writing-a-recipe.md.
package recipes

import (
	"fmt"
	"strings"

	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/upstream"
	"gopkg.in/yaml.v3"
)

// Format is the recipe format version this package reads.
const Format = 1

// Recipe is a decoded recipe.yaml.
type Recipe struct {
	// Sleep is how long the app may go without a request before it is
	// stopped to free its memory; the next request starts it again. Empty
	// means DefaultSleep; "never" is for apps that work in the background
	// (ParseSleep).
	Sleep string `yaml:"sleep"`
	// DefaultAccess is who may open a new app of this recipe (the front
	// door, gateway/model/access.go): "members" (the default: the team's
	// members only, after a Hatchyard sign-in) or "anyone", for public
	// sites and apps whose own phone or desktop apps sign in to them
	// directly.
	DefaultAccess string `yaml:"default_access"`
	// OpenPaths are path prefixes of the app that stay reachable without
	// a sign-in when it is private: its webhook receivers, tracking
	// script, public forms. Exact prefixes, no patterns
	// (model.CheckOpenPath).
	OpenPaths []string `yaml:"open_paths"`
	Format    int      `yaml:"recipe"`
	Name      string   `yaml:"name"`
	Version   string   `yaml:"version"`
	Revision  int      `yaml:"revision"`
	Title     string   `yaml:"title"`
	Summary   string   `yaml:"summary"`
	// Headline is a plain outcome phrase for the marketplace card, such as
	// "Your own photo library"; required for a verified recipe.
	Headline string `yaml:"headline"`
	// SearchTerms are up to three names people may search for, such as
	// Google Photos: matched by search only and never shown on any page (no other company's
	// brand names appear in the console).
	SearchTerms []string `yaml:"search_terms"`
	// UseWhen is one plain sentence on when to pick this app; required for
	// a verified recipe.
	UseWhen string `yaml:"use_when"`
	// Tags are short lower-case words people and AIs filter by.
	Tags        []string `yaml:"tags"`
	Category    string   `yaml:"category"`
	Homepage    string   `yaml:"homepage"`
	License     string   `yaml:"license"`
	Maintainers []string `yaml:"maintainers"`
	// Listed says whether the recipe is offered in the lists people and
	// AIs browse: the marketplace, its search, the MCP recipe list and
	// templates. Absent means true. An unlisted recipe still installs by
	// its exact name through the gateway API; ask with Unlisted.
	Listed *bool `yaml:"listed"`

	Source Source                `yaml:"source"`
	Run    Run                   `yaml:"run"`
	Config map[string]ConfigItem `yaml:"config"`
	// ConfigOrder is the config names in the order the recipe lists them,
	// for install forms.
	ConfigOrder []string          `yaml:"-"`
	Sizes       map[string]Size   `yaml:"sizes"`
	Secrets     []SecretSpec      `yaml:"secrets"`
	Needs       []Need            `yaml:"needs"`
	Requires    []Require         `yaml:"requires"`
	Exports     map[string]string `yaml:"exports"`
	Health      Health            `yaml:"health"`
	Hosts       []Host            `yaml:"hosts"`
	Upgrade     Upgrade           `yaml:"upgrade"`
	// Backup says how the app's data is copied consistently (backup.go);
	// nil means a file copy of every volume.
	Backup *Backup `yaml:"backup"`
	Tools  Tools   `yaml:"tools"`
	// Listing is what the marketplace shows beyond the fields above: icon,
	// screenshots, publisher, links and the last image scan. Optional.
	Listing *listing.Listing `yaml:"listing"`
	// Bootstrap is the app's first-run setup (bootstrap.go); nil when the
	// app has none.
	Bootstrap *Bootstrap `yaml:"bootstrap"`
	// Login is how people sign in to the app (login.go); nil means the
	// shared admin login.
	Login *Login `yaml:"login"`
	// Update is where the update bot watches for upstream releases
	// (docs/catalog-updates.md); nil when nobody watches.
	Update *upstream.Update `yaml:"update"`

	// Withdrawn are the older revisions marked withdrawn in the
	// withdrawn.yaml next to the recipe (withdrawn.go). Load and LoadWith
	// read it; Parse, which has only the recipe's bytes, leaves it empty.
	Withdrawn []Withdrawal `yaml:"-"`

	// file and root are where the recipe was read from, for violations
	// found after Parse (CheckCatalog).
	file string
	root *yaml.Node
	// shipped is true for recipes loaded with LoadShipped: those in the
	// Hatchyard binary itself.
	shipped bool
}

// Verified reports whether the marketplace may show the verified badge: the
// listing says verified and the recipe ships in the Hatchyard binary. A
// recipe from anywhere else (a folder, later the community index) never
// gets the badge from its own say-so.
func (r *Recipe) Verified() bool {
	return r.shipped && r.Listing != nil && r.Listing.Verified
}

// Unlisted reports whether the recipe says listed: false, so that no list
// a person or an AI browses offers it. It still installs by exact name.
func (r *Recipe) Unlisted() bool { return r.Listed != nil && !*r.Listed }

// Shipped reports whether the recipe was loaded from the Hatchyard binary.
func (r *Recipe) Shipped() bool { return r.shipped }

// ImageDigest is the sha256 digest the recipe's image is pinned to, or ""
// for a recipe built from source.
func (r *Recipe) ImageDigest() string {
	_, d, ok := strings.Cut(r.Source.Image, "@")
	if !ok {
		return ""
	}
	return d
}

// ImageName is the recipe's image without its digest, such as
// docker.io/louislam/uptime-kuma:2.5.13, or "" for a build.
func (r *Recipe) ImageName() string {
	n, _, _ := strings.Cut(r.Source.Image, "@")
	return n
}

// File is the path the recipe was read from.
func (r *Recipe) File() string { return r.file }

// line is the line of loc in the recipe file, or 1.
func (r *Recipe) line(loc ...string) int {
	if r.root == nil {
		return 1
	}
	return lineAt(r.root, loc)
}

// Source is exactly one of an image pinned by digest or a git build.
type Source struct {
	Image string `yaml:"image"`
	Build *Build `yaml:"build"`
}

// Build is an image the engine builds from a pinned commit (section 4.3).
type Build struct {
	Git        string `yaml:"git"`
	Ref        string `yaml:"ref"`
	Dockerfile string `yaml:"dockerfile"`
	Context    string `yaml:"context"`
	Buildpack  string `yaml:"buildpack"`
}

// Run is how the container runs.
type Run struct {
	Command []string `yaml:"command"`
	Args    []string `yaml:"args"`
	// User is the uid. 0 is allowed (pod security baseline allows it) but
	// shown as "runs as root" and never verified.
	User    *int64            `yaml:"user"`
	Env     map[string]string `yaml:"env"`
	Ports   []Port            `yaml:"ports"`
	Volumes []Volume          `yaml:"volumes"`
	// Tmp lists writable empty directories that last as long as the pod.
	// The generator always adds /tmp.
	Tmp          []string `yaml:"tmp"`
	ReadOnlyRoot bool     `yaml:"readOnlyRoot"`
	// Replicas is fixed per recipe; 0 means 1, and a volume forces 1.
	Replicas int `yaml:"replicas"`
}

// RunsAsRoot reports whether the recipe runs its program as uid 0.
func (r *Recipe) RunsAsRoot() bool { return r.Run.User != nil && *r.Run.User == 0 }

// Port is a port the program listens on. Public ports get a hostname.
type Port struct {
	Name   string `yaml:"name"`
	Port   int    `yaml:"port"`
	Public bool   `yaml:"public"`
}

// Volume is a persistent volume. Size is a quantity or ${size.storage}.
type Volume struct {
	Name string `yaml:"name"`
	Path string `yaml:"path"`
	Size string `yaml:"size"`
}

// ConfigItem is a typed setting shown as a form field at install.
type ConfigItem struct {
	Type    string   `yaml:"type"` // string, int, bool or enum
	Default *string  `yaml:"default"`
	Min     *int64   `yaml:"min"`
	Max     *int64   `yaml:"max"`
	Values  []string `yaml:"values"`
	// Pattern and MaxLength constrain a string, so a value cannot, for
	// example, re-point a URL built from it.
	Pattern   string `yaml:"pattern"`
	MaxLength int    `yaml:"maxLength"`
	Env       string `yaml:"env"`
	Describe  string `yaml:"describe"`
	// Secret marks a setting whose value is a secret (an admin password
	// the user chooses, say). It is never part of the app's settings: the
	// console sends it with the app's credentials, under the need
	// SettingsNeed, and the generator puts it in the app's Secret. A
	// secret setting is a string with no default, and every one is needed.
	Secret bool `yaml:"secret"`
}

// SettingsNeed is the need name secret settings travel under, next to
// credentials: "settings.<config name>". No recipe may use it in needs.
const SettingsNeed = "settings"

// SecretSettings lists the recipe's secret settings in recipe order.
func (r *Recipe) SecretSettings() []string {
	var out []string
	for _, k := range r.ConfigOrder {
		if r.Config[k].Secret {
			out = append(out, k)
		}
	}
	return out
}

// Size is a tuning preset.
type Size struct {
	CPU     string `yaml:"cpu"`
	Memory  string `yaml:"memory"`
	Storage string `yaml:"storage"`
	// Ephemeral is the scratch disk (tmp dirs, writable root, logs) the
	// container may use; DefaultEphemeral gives it per size.
	Ephemeral string `yaml:"ephemeral"`
	// Reserve is the memory the server holds for the app: what it was
	// measured to use, with room to spare. Empty holds half of Memory.
	Reserve string            `yaml:"reserve"`
	Config  map[string]string `yaml:"config"`
}

// SecretSpec is a random value the engine makes once and keeps.
type SecretSpec struct {
	Name   string `yaml:"name"`
	Length int    `yaml:"length"`
	Env    string `yaml:"env"`
}

// Need asks for a credential by type, never by value. As is the name used
// in ${cred.<as>.<field>}; Env maps variables to fields and Files maps
// read-only file paths to fields.
type Need struct {
	Type     string            `yaml:"type"`
	As       string            `yaml:"as"`
	Optional bool              `yaml:"optional"`
	Env      map[string]string `yaml:"env"`
	Files    map[string]string `yaml:"files"`
}

// Require is another recipe installed with this app (Ruling E2: its own
// instance). As is the name used in ${dep.<as>.<export>}.
type Require struct {
	Recipe  string            `yaml:"recipe"`
	As      string            `yaml:"as"`
	Version string            `yaml:"version"`
	Size    string            `yaml:"size"`
	Env     map[string]string `yaml:"env"`
	// Dedicated keeps a database recipe (postgres, mysql) as an instance of
	// the app's own. Without it the app gets a database and a login of its
	// own on the server's shared instance of that engine (lean servers).
	Dedicated bool `yaml:"dedicated"`
}

// Health is one of HTTP, TCP or Exec, with how long the first start may
// take and how often to check.
type Health struct {
	HTTP     *HTTPCheck `yaml:"http"`
	TCP      *TCPCheck  `yaml:"tcp"`
	Exec     []string   `yaml:"exec"`
	Start    string     `yaml:"start"`
	Interval string     `yaml:"interval"`
}

// HTTPCheck is a GET of Path on the named port that must answer 200-399.
type HTTPCheck struct {
	Port string `yaml:"port"`
	Path string `yaml:"path"`
}

// TCPCheck is a TCP connection to the named port.
type TCPCheck struct {
	Port string `yaml:"port"`
}

// Host gives a public port its hostname: <prefix>.<stack domain>.
type Host struct {
	Port   string `yaml:"port"`
	Prefix string `yaml:"prefix"`
}

// Upgrade is how new versions roll out.
type Upgrade struct {
	Strategy string `yaml:"strategy"` // bluegreen or recreate; see Strategy
	Auto     string `yaml:"auto"`     // none, patch or minor
	// Backup true makes a good snapshot before an upgrade mandatory once
	// backups are set up: a failed snapshot refuses the upgrade. A stack
	// with no backup target upgrades anyway and says so.
	Backup       bool   `yaml:"backup"`
	SharedVolume string `yaml:"sharedVolume"` // "safe" lets bluegreen share a volume
	// Notes says in plain words what to do before upgrading to this
	// revision, such as "Take a backup: the database format changes".
	Notes string `yaml:"notes"`
}

// Strategy is the upgrade strategy with Ruling E3's default: bluegreen for
// apps without volumes, recreate for apps with one.
func (r *Recipe) Strategy() string {
	if r.Upgrade.Strategy != "" {
		return r.Upgrade.Strategy
	}
	if len(r.Run.Volumes) > 0 {
		return "recreate"
	}
	return "bluegreen"
}

// RolloutsBlock is the building block (platform bundle) that runs
// blue/green upgrades: an app that upgrades blue/green is an Argo Rollout,
// a kind the cluster only knows once Argo Rollouts is installed.
const RolloutsBlock = "rollouts"

// ScaleDownDelaySeconds is how long every blue/green Rollout Hatchyard
// writes keeps the previous version running after a switch: long enough
// for requests still in flight to finish and for every node to route to
// the new pods (Argo Rollouts' own default). Not longer: the quota leaves
// room for two copies of an app, the live one and the next, so an old
// version kept for minutes would leave no room for a second release in
// that time, and the release would wait without a word.
const ScaleDownDelaySeconds = 30

// Blocks are the building blocks the cluster must have before r can be
// installed: RolloutsBlock when r, or any recipe it requires (read from
// all, at any depth), upgrades blue/green. None for an app whose whole
// tree upgrades by recreate.
func (r *Recipe) Blocks(all map[string]*Recipe) []string {
	seen := map[string]bool{}
	var blueGreen func(x *Recipe) bool
	blueGreen = func(x *Recipe) bool {
		if x == nil || seen[x.Name] {
			return false
		}
		seen[x.Name] = true
		if x.Strategy() == "bluegreen" {
			return true
		}
		for _, q := range x.Requires {
			if blueGreen(all[q.Recipe]) {
				return true
			}
		}
		return false
	}
	if blueGreen(r) {
		return []string{RolloutsBlock}
	}
	return nil
}

// Tools is "none" or an OpenAPI document imported as MCP tools.
type Tools struct {
	None    bool
	OpenAPI *OpenAPI
}

// UnmarshalYAML reads "none" or {openapi: ...}.
func (t *Tools) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		t.None = n.Value == "none"
		return nil
	}
	var m struct {
		OpenAPI *OpenAPI `yaml:"openapi"`
	}
	if err := n.Decode(&m); err != nil {
		return err
	}
	t.OpenAPI = m.OpenAPI
	return nil
}

// OpenAPI is where the app serves its OpenAPI document and how the gateway
// authenticates. Auth.From names a generated secret: "secret.<name>".
type OpenAPI struct {
	Path    string       `yaml:"path"`
	Port    string       `yaml:"port"`
	Auth    *OpenAPIAuth `yaml:"auth"`
	Include []string     `yaml:"include"`
}

// OpenAPIAuth is the header the gateway sends. From is "secret.<name>" of
// a generated secret or "output.<name>" of a bootstrap output.
type OpenAPIAuth struct {
	Header string `yaml:"header"`
	Prefix string `yaml:"prefix"`
	From   string `yaml:"from"`
}

// SizeNames are the size presets, smallest first.
var SizeNames = []string{"small", "medium", "large"}

// DefaultEphemeral is the scratch disk of each size when the recipe does
// not say.
var DefaultEphemeral = map[string]string{"small": "1Gi", "medium": "2Gi", "large": "4Gi"}

// EphemeralOf is the scratch disk of the named size.
func (r *Recipe) EphemeralOf(size string) string {
	if e := r.Sizes[size].Ephemeral; e != "" {
		return e
	}
	return DefaultEphemeral[size]
}

func (r *Recipe) port(name string) (Port, bool) {
	for _, p := range r.Run.Ports {
		if p.Name == name {
			return p, true
		}
	}
	return Port{}, false
}

func (r *Recipe) hasPublicPort() bool {
	for _, p := range r.Run.Ports {
		if p.Public {
			return true
		}
	}
	return false
}

func (r *Recipe) need(as string) (Need, bool) {
	for _, n := range r.Needs {
		if n.As == as {
			return n, true
		}
	}
	return Need{}, false
}

func (r *Recipe) require(as string) (Require, bool) {
	for _, q := range r.Requires {
		if q.As == as {
			return q, true
		}
	}
	return Require{}, false
}

func (r *Recipe) secret(name string) (SecretSpec, bool) {
	for _, s := range r.Secrets {
		if s.Name == name {
			return s, true
		}
	}
	return SecretSpec{}, false
}

// Violation is one broken rule in a recipe. Rule is a stable id.
type Violation struct {
	File string
	Line int
	Rule string
	Msg  string
}

func (v Violation) Error() string {
	return fmt.Sprintf("%s:%d: %s: %s", v.File, v.Line, v.Rule, v.Msg)
}

// Violations is every rule a recipe breaks, sorted by line.
type Violations []Violation

func (vs Violations) Error() string {
	lines := make([]string, len(vs))
	for i, v := range vs {
		lines[i] = v.Error()
	}
	return strings.Join(lines, "\n")
}
