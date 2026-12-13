package bundles

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/upstream"
	"gopkg.in/yaml.v3"
)

// Manifest is a decoded bundles/<name>/hatchyard.yaml. The format is defined
// in section 4 of docs/specs/2026-12-02-hatchyard-design.md.
type Manifest struct {
	Name     string `yaml:"name"`
	Version  string `yaml:"version"`
	Revision int    `yaml:"revision"`
	Summary  string `yaml:"summary"`
	// UseWhen is one plain sentence on when a workspace needs this tool,
	// and Tags are short lower-case words people and AIs filter by.
	UseWhen  string   `yaml:"use_when"`
	Tags     []string `yaml:"tags"`
	Requires []string `yaml:"requires"`
	// ClusterAccess names cluster-wide capabilities from the closed list the
	// installer knows (see cluster.Capabilities). It is the only way a
	// bundle gets access outside its namespace.
	ClusterAccess []string `yaml:"clusterAccess"`
	Install       struct {
		Helm      *HelmSpec `yaml:"helm"`
		Manifests []string  `yaml:"manifests"`
		// AfterHelm are manifests applied after the chart, every install
		// and upgrade, for kinds the chart's own CRDs define. Same rules
		// as manifests; they go with the bundle's namespace on remove.
		AfterHelm    []string `yaml:"afterHelm"`
		IngressClass string   `yaml:"ingressClass"`
	} `yaml:"install"`
	Secrets []SecretSpec        `yaml:"secrets"`
	Shares  []string            `yaml:"shares"`
	Setup   *SetupSpec          `yaml:"setup"`
	Health  HealthSpec          `yaml:"health"`
	Hosts   []HostSpec          `yaml:"hosts"`
	Tools   ToolsSpec           `yaml:"tools"`
	Scopes  map[string][]string `yaml:"scopes"`
	// GrantOnly names scopes that list no tools: a key may be granted them
	// and the gateway checks the right itself (registry:push).
	GrantOnly []string       `yaml:"grantOnly"`
	Policy    map[string]any `yaml:"policy"`
	// ClusterOnly is internal: true, a bundle reached only inside the
	// cluster. The loader requires it to have no hosts and no health
	// address, and every other bundle to have a health address.
	ClusterOnly bool `yaml:"internal"`
	// Listing is what the marketplace shows: icon, publisher and links.
	Listing *listing.Listing `yaml:"listing"`
	// Backup is how the tool's data is backed up; nil means it keeps
	// nothing worth a backup.
	Backup *BackupSpec `yaml:"backup"`
	// Update is where the update bot watches for upstream releases
	// (docs/catalog-updates.md); nil when nobody watches.
	Update *upstream.Update `yaml:"update"`
	// Withdrawn are the older revisions marked withdrawn in the
	// withdrawn.yaml next to hatchyard.yaml (recipes.WithdrawnFile, the
	// same format as a recipe's). NewCatalog reads it; Parse leaves it
	// empty.
	Withdrawn []recipes.Withdrawal `yaml:"-"`
	// Login is how the tool signs people in with Hatchyard (personal
	// sign-in): the paths on its first host the console may send people
	// back to, and where a sign-in starts. Only a bundle with one may use
	// .Signin in its templates; nil means it cannot sign people in.
	Login *LoginSpec `yaml:"login"`
}

// LoginSpec is a bundle's personal sign-in (Manifest.Login).
type LoginSpec struct {
	RedirectPaths []string `yaml:"redirect_paths"`
	StartPath     string   `yaml:"start_path"`
}

// BackupSpec says how a platform tool's data is backed up: a dump from a
// command run in its pod (Hook), or a file copy of one of its volumes
// (Files). Pod is the pod's label selector (key=value) in the bundle's
// namespace; Container is the container the hook runs in.
type BackupSpec struct {
	Pod       string           `yaml:"pod"`
	Container string           `yaml:"container"`
	Hook      *BackupHookSpec  `yaml:"hook"`
	Files     *BackupFilesSpec `yaml:"files"`
}

// BackupHookSpec is a command that writes a consistent dump to stdout, and
// the dump's file name in a snapshot.
type BackupHookSpec struct {
	Command []string `yaml:"command"`
	Name    string   `yaml:"name"`
}

// BackupFilesSpec is a volume (by claim name) copied file by file as User,
// leaving out the Exclude patterns (paths relative to the volume).
type BackupFilesSpec struct {
	Claim   string   `yaml:"claim"`
	User    int64    `yaml:"user"`
	Exclude []string `yaml:"exclude"`
}

// Internal reports whether the bundle says it is reached only inside the
// cluster (internal: true): the installer makes no Ingress and skips the
// public health check. The registry bundle is one.
func (m *Manifest) Internal() bool { return m.ClusterOnly }

// HelmSpec names the chart a bundle installs and its values template.
type HelmSpec struct {
	Repo    string `yaml:"repo"`
	Chart   string `yaml:"chart"`
	Version string `yaml:"version"`
	Values  string `yaml:"values"`
}

// SecretSpec is a secret the installer makes and keeps in the gateway's
// store. It has either a Length, for a random value of that many letters and
// digits, or Grants, for a gateway client key named "<bundle>-<name>" with
// those grants ("<bundle>:<scope>" or "scans:report"). Never both.
type SecretSpec struct {
	Name   string   `yaml:"name"`
	Length int      `yaml:"length"`
	Grants []string `yaml:"grants"`
}

// SetupSpec is the job that runs once the pods are ready, and the keys it
// writes back for the gateway.
type SetupSpec struct {
	Job     string   `yaml:"job"`
	Outputs []string `yaml:"outputs"`
}

// HealthSpec says when an installed bundle is ready.
type HealthSpec struct {
	HTTP    string   `yaml:"http"`
	Timeout Duration `yaml:"timeout"`
}

// HostSpec is one host name the bundle serves, routed to a service port.
type HostSpec struct {
	Name    string `yaml:"name"`
	Service string `yaml:"service"`
	Port    int    `yaml:"port"`
}

// ToolsSpec says where a bundle's MCP tools come from.
type ToolsSpec struct {
	OpenAPI *OpenAPISpec `yaml:"openapi"`
	Custom  string       `yaml:"custom"`
}

// OpenAPISpec is the tool's OpenAPI document and the operations exposed from it.
type OpenAPISpec struct {
	URL     string   `yaml:"url"`
	Auth    AuthSpec `yaml:"auth"`
	Include []string `yaml:"include"`
}

// AuthSpec says how the gateway authenticates to the tool's API: the header
// to set, an optional prefix, and the name of the secret holding the token.
type AuthSpec struct {
	Header string `yaml:"header"`
	Prefix string `yaml:"prefix"`
	Secret string `yaml:"secret"`
}

// Duration is a time.Duration written in YAML as a Go duration string ("10m").
type Duration time.Duration

// UnmarshalYAML parses a Go duration string. A bad value is reported as a
// *yaml.TypeError so decoding carries on and the line is kept.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if n.Kind == yaml.ScalarNode {
		s = n.Value
	}
	v, err := time.ParseDuration(s)
	if n.Kind != yaml.ScalarNode || err != nil {
		return &yaml.TypeError{Errors: []string{
			fmt.Sprintf("line %d: %q is not a duration such as 10m or 30s", n.Line, s),
		}}
	}
	*d = Duration(v)
	return nil
}

// MarshalYAML writes the duration as a Go duration string.
func (d Duration) MarshalYAML() (any, error) {
	return time.Duration(d).String(), nil
}

// Violation is one broken rule in a manifest. Rule is a stable id.
type Violation struct {
	File string
	Line int
	Rule string
	Msg  string
}

func (v Violation) Error() string {
	return fmt.Sprintf("%s:%d: %s: %s", v.File, v.Line, v.Rule, v.Msg)
}

// Violations is every rule a manifest breaks, sorted by line.
type Violations []Violation

func (vs Violations) Error() string {
	lines := make([]string, len(vs))
	for i, v := range vs {
		lines[i] = v.Error()
	}
	return strings.Join(lines, "\n")
}

// renderedFile is a file the manifest names for the installer to render: the
// field that names it, where that field is, and the path in the bundle folder.
type renderedFile struct {
	field string
	loc   []string
	path  string
}

// renderedFiles lists the files the installer renders, in install order, each
// path once (the first field that names it wins).
func (m *Manifest) renderedFiles() []renderedFile {
	var out []renderedFile
	seen := map[string]bool{}
	add := func(field string, loc []string, p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, renderedFile{field: field, loc: loc, path: p})
		}
	}
	if m.Install.Helm != nil {
		add("install.helm.values", []string{"install", "helm", "values"}, m.Install.Helm.Values)
	}
	for i, f := range m.Install.Manifests {
		add("install.manifests", []string{"install", "manifests", strconv.Itoa(i)}, f)
	}
	for i, f := range m.Install.AfterHelm {
		add("install.afterHelm", []string{"install", "afterHelm", strconv.Itoa(i)}, f)
	}
	if m.Setup != nil {
		add("setup.job", []string{"setup", "job"}, m.Setup.Job)
	}
	add("tools.custom", []string{"tools", "custom"}, m.Tools.Custom)
	return out
}

// RenderedFiles returns the paths, relative to the bundle folder, of every
// file the installer renders as a template: install.helm.values, each
// install.manifests entry, setup.job and tools.custom, in that order and
// each path once. The manifest's own templated fields are not included.
func (m *Manifest) RenderedFiles() []string {
	files := m.renderedFiles()
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.path
	}
	return out
}
