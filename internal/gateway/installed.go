package gateway

import (
	"context"
	"encoding/json"
	"io/fs"
	"path"

	"gopkg.in/yaml.v3"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
)

// InstalledTool is the built-in that tells an AI what this gateway holds.
// Any key may call it: it shows only the tools that key can already call.
const InstalledTool = "hatchyard.installed"

// InstalledBundle is the built-in bundle with hatchyard.installed and
// hatchyard.where (where.go). Its read scope exists so the tools are
// grantable and listed; allowed() also lets every key call
// hatchyard.installed, and every key with a grant call hatchyard.where.
func InstalledBundle(g *Gateway) Bundle {
	return Bundle{
		Name: "hatchyard",
		Tools: []Tool{{
			Name:        InstalledTool,
			Description: "List the building blocks installed on this gateway with their version and revision, and the tool names this key can call in each.",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Handler: func(ctx HandlerContext, _ json.RawMessage) (json.RawMessage, error) {
				var key Key
				if c, ok := ctx.(context.Context); ok {
					key, _ = keyFrom(c)
				}
				return json.Marshal(map[string]any{"bundles": g.installedFor(key)})
			},
		}, whereTool(g)},
		Scopes: map[string][]string{"read": {InstalledTool, WhereTool}},
	}
}

type installedEntry struct {
	Name     string   `json:"name"`
	Version  string   `json:"version,omitempty"`
	Revision int      `json:"revision,omitempty"`
	BuiltIn  bool     `json:"built_in,omitempty"`
	Tools    []string `json:"tools"`
}

// installedFor lists every registered bundle with the tools key may call.
func (g *Gateway) installedFor(key Key) []installedEntry {
	out := []installedEntry{}
	for _, b := range g.Bundles() {
		e := installedEntry{Name: b.Name, Revision: b.Revision, BuiltIn: !g.catalog[b.Name], Tools: []string{}}
		if !e.BuiltIn {
			e.Version = catalogVersion(b.Name)
		}
		for _, t := range b.Tools {
			if g.Allowed(key, t.Name) {
				e.Tools = append(e.Tools, t.Name)
			}
		}
		out = append(out, e)
	}
	return out
}

// catalogToolless reports whether the bundle's manifest in this binary
// declares no tools, no scopes and no grant-only scopes: a controller such
// as rollouts.
func catalogToolless(name string) bool {
	data, err := fs.ReadFile(bundlesfs.FS, path.Join(name, "hatchyard.yaml"))
	if err != nil {
		return false
	}
	var m struct {
		Tools     yaml.Node           `yaml:"tools"`
		Scopes    map[string][]string `yaml:"scopes"`
		GrantOnly []string            `yaml:"grantOnly"`
	}
	if yaml.Unmarshal(data, &m) != nil {
		return false
	}
	return m.Tools.Kind == 0 && len(m.Scopes) == 0 && len(m.GrantOnly) == 0
}

// catalogVersion is the version the bundle's manifest in this binary names.
func catalogVersion(name string) string {
	data, err := fs.ReadFile(bundlesfs.FS, path.Join(name, "hatchyard.yaml"))
	if err != nil {
		return ""
	}
	var m struct {
		Version string `yaml:"version"`
	}
	if yaml.Unmarshal(data, &m) != nil {
		return ""
	}
	return m.Version
}
