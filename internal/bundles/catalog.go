package bundles

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Catalog rule ids, checked across all manifests.
const (
	RuleRequiresUnknown = "requires-unknown"
	RuleRequiresCycle   = "requires-cycle"
	RuleManifestMissing = "manifest-missing"
)

const manifestName = "hatchyard.yaml"

// Catalog is every bundle found in a file system laid out as
// <name>/hatchyard.yaml.
type Catalog struct {
	fsys      fs.FS
	manifests map[string]*Manifest
	names     []string
}

// NewCatalog parses every */hatchyard.yaml in fsys. Every broken rule, in
// every manifest, is returned together as Violations.
func NewCatalog(fsys fs.FS) (*Catalog, error) {
	dirs, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("bundles: read the bundle folders: %w", err)
	}
	c := &Catalog{fsys: fsys, manifests: map[string]*Manifest{}}
	var vs Violations
	files := map[string]string{}
	lines := map[string]map[string]int{}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		file := path.Join(d.Name(), manifestName)
		data, err := fs.ReadFile(fsys, file)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				vs = append(vs, Violation{
					File: file, Rule: RuleManifestMissing,
					Msg: fmt.Sprintf("%s has no hatchyard.yaml, so it is not a bundle; add one or remove the folder", d.Name()),
				})
				continue
			}
			return nil, fmt.Errorf("bundles: read %s: %w", file, err)
		}
		m, err := Parse(file, data)
		if err != nil {
			if pv, ok := err.(Violations); ok {
				vs = append(vs, pv...)
				continue
			}
			return nil, err
		}
		c.manifests[m.Name] = m
		files[m.Name] = file
		lines[m.Name] = requiresLines(data)
	}
	for n := range c.manifests {
		c.names = append(c.names, n)
	}
	sort.Strings(c.names)

	vs = append(vs, c.checkRequires(files, lines)...)
	if len(vs) > 0 {
		return nil, vs
	}
	return c, nil
}

// requiresLines maps each entry of the manifest's requires list to its line,
// and "" to the line of the requires key itself.
func requiresLines(data []byte) map[string]int {
	out := map[string]int{}
	var doc yaml.Node
	if yaml.Unmarshal(data, &doc) != nil || len(doc.Content) == 0 {
		return out
	}
	root := doc.Content[0]
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value != "requires" {
			continue
		}
		out[""] = root.Content[i].Line
		for _, e := range root.Content[i+1].Content {
			out[e.Value] = e.Line
		}
	}
	return out
}

func (c *Catalog) checkRequires(files map[string]string, lines map[string]map[string]int) Violations {
	var vs Violations
	line := func(from, to string) int {
		if l, ok := lines[from][to]; ok {
			return l
		}
		return lines[from][""]
	}
	for _, n := range c.names {
		for _, r := range c.manifests[n].Requires {
			if _, ok := c.manifests[r]; !ok {
				vs = append(vs, Violation{
					File: files[n], Line: line(n, r), Rule: RuleRequiresUnknown,
					Msg: fmt.Sprintf("%s requires %q, but there is no bundle with that name", n, r),
				})
			}
		}
	}

	const (
		visiting = 1
		done     = 2
	)
	state := map[string]int{}
	var stack []string
	var visit func(n string)
	visit = func(n string) {
		state[n] = visiting
		stack = append(stack, n)
		for _, r := range c.manifests[n].Requires {
			if _, ok := c.manifests[r]; !ok {
				continue
			}
			switch state[r] {
			case 0:
				visit(r)
			case visiting:
				i := len(stack) - 1
				for stack[i] != r {
					i--
				}
				cyc := append(append([]string{}, stack[i:]...), r)
				parts := make([]string, 0, len(cyc)-1)
				for j := 0; j+1 < len(cyc); j++ {
					if j == 0 {
						parts = append(parts, fmt.Sprintf("%s requires %s", cyc[j], cyc[j+1]))
					} else {
						parts = append(parts, fmt.Sprintf("which requires %s", cyc[j+1]))
					}
				}
				vs = append(vs, Violation{
					File: files[r], Line: line(r, cyc[1]), Rule: RuleRequiresCycle,
					Msg: strings.Join(parts, ", "),
				})
			}
		}
		stack = stack[:len(stack)-1]
		state[n] = done
	}
	for _, n := range c.names {
		if state[n] == 0 {
			visit(n)
		}
	}
	return vs
}

// Names returns the bundle names, sorted.
func (c *Catalog) Names() []string { return append([]string(nil), c.names...) }

// Get returns a bundle's manifest and a file system rooted at its folder.
func (c *Catalog) Get(name string) (*Manifest, fs.FS, error) {
	m, ok := c.manifests[name]
	if !ok {
		return nil, nil, fmt.Errorf("There is no bundle called %q. Available: %s", name, strings.Join(c.names, ", "))
	}
	sub, err := fs.Sub(c.fsys, name)
	if err != nil {
		return nil, nil, fmt.Errorf("bundles: open %s: %w", name, err)
	}
	return m, sub, nil
}

type indexEntry struct {
	Name     string `yaml:"name"`
	Version  string `yaml:"version"`
	Revision int    `yaml:"revision"`
	Summary  string `yaml:"summary"`
}

// Index returns the marketplace index as YAML, sorted by name.
func (c *Catalog) Index() []byte {
	entries := make([]indexEntry, 0, len(c.names))
	for _, n := range c.names {
		m := c.manifests[n]
		entries = append(entries, indexEntry{m.Name, m.Version, m.Revision, m.Summary})
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	err := enc.Encode(struct {
		Bundles []indexEntry `yaml:"bundles"`
	}{entries})
	if err == nil {
		err = enc.Close()
	}
	if err != nil {
		panic(fmt.Sprintf("bundles: marshal index: %v", err)) // plain strings and ints cannot fail
	}
	return buf.Bytes()
}
