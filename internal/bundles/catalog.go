package bundles

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Catalog rule ids, checked across all manifests.
const (
	RuleRequiresUnknown   = "requires-unknown"
	RuleRequiresCycle     = "requires-cycle"
	RuleManifestMissing   = "manifest-missing"
	RuleSharedNotOffered  = "shared-not-offered"
	RuleToolNameDuplicate = "tool-name-duplicate"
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
	roots := map[string]*yaml.Node{}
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
		var doc yaml.Node
		if yaml.Unmarshal(data, &doc) == nil && len(doc.Content) > 0 {
			roots[m.Name] = doc.Content[0]
		}
	}
	for n := range c.manifests {
		c.names = append(c.names, n)
	}
	sort.Strings(c.names)

	vs = append(vs, c.checkRequires(files, lines)...)
	for _, n := range c.names {
		tvs, err := c.checkCustomTools(n, files[n], roots[n])
		if err != nil {
			return nil, err
		}
		svs, err := c.checkShared(n, files[n], roots[n])
		if err != nil {
			return nil, err
		}
		vs = append(append(vs, tvs...), svs...)
	}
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

// readBundleFile reads a file in the bundles file system. A missing file, or
// a path that is not valid there (one that leaves the folder), gives ok false.
func (c *Catalog) readBundleFile(file string) (data []byte, ok bool, err error) {
	data, err = fs.ReadFile(c.fsys, file)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrInvalid) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("bundles: read %s: %w", file, err)
	}
	return data, true, nil
}

// checkCustomTools reads tools.custom, when it is set, and checks the scopes
// against the OpenAPI and tools.yaml names together.
func (c *Catalog) checkCustomTools(n, manifestFile string, root *yaml.Node) (Violations, error) {
	m := c.manifests[n]
	if m.Tools.Custom == "" {
		return nil, nil
	}
	file := path.Join(n, m.Tools.Custom)
	data, ok, err := c.readBundleFile(file)
	if err != nil {
		return nil, err
	}
	if !ok {
		return Violations{{
			File: manifestFile, Line: lineAt(root, []string{"tools", "custom"}), Rule: RuleToolsFile,
			Msg: fmt.Sprintf("tools.custom names %s, but the bundle has no such file", m.Tools.Custom),
		}}, nil
	}
	// The file is read unrendered: its template expressions sit inside
	// quoted strings, so it is valid YAML as it stands.
	tools, err := ParseTools(file, data)
	if err != nil {
		if pv, ok := err.(Violations); ok {
			// The names are unknown while the file is broken, so a scope
			// check now would only repeat the problem.
			return pv, nil
		}
		return nil, err
	}
	var vs Violations
	generated := openAPITools(m)
	known := openAPITools(m)
	entryLines := toolLines(data)
	for _, t := range tools {
		if generated[t.Name] {
			vs = append(vs, Violation{
				File: file, Line: entryLines[t.Name], Rule: RuleToolNameDuplicate,
				Msg: fmt.Sprintf("%s is both an OpenAPI operation and a tool in %s", t.Name, path.Base(m.Tools.Custom)),
			})
		}
		known[t.Name] = true
	}
	return append(vs, unknownScopeTools(manifestFile, root, m, known)...), nil
}

// toolLines maps each tool name in a tools.yaml to the line of its entry.
func toolLines(data []byte) map[string]int {
	out := map[string]int{}
	var doc yaml.Node
	if yaml.Unmarshal(data, &doc) != nil || len(doc.Content) == 0 {
		return out
	}
	for _, item := range doc.Content[0].Content {
		if name, _, ok := find(item, "name"); ok {
			if _, seen := out[name.Value]; !seen {
				out[name.Value] = item.Line
			}
		}
	}
	return out
}

// checkShared finds every use of .Shared in what the bundle renders: each
// file under its folder ending in .yaml or .yml (except hatchyard.yaml), the
// tools.custom file, and the templated fields of the manifest. The bundle
// read from must be in requires, and must list the name in its shares. Parse
// has checked the manifest fields for literals and requires already.
func (c *Catalog) checkShared(n, manifestFile string, root *yaml.Node) (Violations, error) {
	m := c.manifests[n]
	var files []string
	err := fs.WalkDir(c.fsys, n, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		ext := path.Ext(p)
		if !d.IsDir() && (ext == ".yaml" || ext == ".yml") && p != manifestFile {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("bundles: read %s: %w", n, err)
	}
	if m.Tools.Custom != "" {
		if f := path.Join(n, m.Tools.Custom); !slices.Contains(files, f) {
			files = append(files, f)
		}
	}
	var vs Violations
	offered := func(file string, r sharedRef) {
		if b := c.manifests[r.Bundle]; b != nil && !slices.Contains(b.Shares, r.Name) {
			// An unknown bundle is reported as requires-unknown already.
			vs = append(vs, Violation{File: file, Line: r.Line, Rule: RuleSharedNotOffered, Msg: sharedNotOfferedMsg(n, r)})
		}
	}
	for _, file := range files {
		data, ok, err := c.readBundleFile(file)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue // a missing tools.custom file is reported by checkCustomTools
		}
		refs, rvs := sharedRefs(file, string(data))
		vs = append(vs, rvs...)
		for _, r := range refs {
			if !slices.Contains(m.Requires, r.Bundle) {
				vs = append(vs, Violation{File: file, Line: r.Line, Rule: RuleSharedNotRequired, Msg: sharedNotRequiredMsg(n, r)})
				continue
			}
			offered(file, r)
		}
	}
	for _, f := range manifestTemplates(m) {
		refs, _ := sharedRefs(manifestFile, f.text)
		for _, r := range refs {
			if slices.Contains(m.Requires, r.Bundle) {
				r.Line = lineAt(root, f.loc)
				offered(manifestFile, r)
			}
		}
	}
	return vs, nil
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
