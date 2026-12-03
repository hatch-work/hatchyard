package bundles

import (
	"fmt"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Manifest is a decoded bundles/<name>/hatchyard.yaml. The format is defined
// in section 4 of docs/specs/2026-12-02-hatchyard-design.md.
type Manifest struct {
	Name     string   `yaml:"name"`
	Version  string   `yaml:"version"`
	Revision int      `yaml:"revision"`
	Summary  string   `yaml:"summary"`
	Requires []string `yaml:"requires"`
	Install  struct {
		Helm         *HelmSpec `yaml:"helm"`
		Manifests    []string  `yaml:"manifests"`
		IngressClass string    `yaml:"ingressClass"`
	} `yaml:"install"`
	Secrets []SecretSpec        `yaml:"secrets"`
	Shares  []string            `yaml:"shares"`
	Setup   *SetupSpec          `yaml:"setup"`
	Health  HealthSpec          `yaml:"health"`
	Hosts   []HostSpec          `yaml:"hosts"`
	Tools   ToolsSpec           `yaml:"tools"`
	Scopes  map[string][]string `yaml:"scopes"`
	Policy  map[string]any      `yaml:"policy"`
}

// HelmSpec names the chart a bundle installs and its values template.
type HelmSpec struct {
	Repo    string `yaml:"repo"`
	Chart   string `yaml:"chart"`
	Version string `yaml:"version"`
	Values  string `yaml:"values"`
}

// SecretSpec is a secret generated at install time.
type SecretSpec struct {
	Name   string `yaml:"name"`
	Length int    `yaml:"length"`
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
