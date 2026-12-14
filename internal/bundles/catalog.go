package bundles

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"text/template/parse"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"gopkg.in/yaml.v3"
)

// Catalog rule ids, checked across all manifests.
const (
	RuleRequiresUnknown   = "requires-unknown"
	RuleRequiresCycle     = "requires-cycle"
	RuleManifestMissing   = "manifest-missing"
	RuleSharedNotOffered  = "shared-not-offered"
	RuleToolNameDuplicate = "tool-name-duplicate"
	RuleFileMissing       = "file-missing"
	// The setup job's own account and rights, and where secrets may go.
	RuleSetupSAUndeclared   = "setup-sa-undeclared"
	RuleSetupRoleTooBroad   = "setup-role-too-broad"
	RuleSecretOutsideSecret = "secret-outside-secret"
)

const manifestName = "hatchyard.yaml"

// Catalog is every bundle found in a file system laid out as
// <name>/hatchyard.yaml.
type Catalog struct {
	fsys      fs.FS
	manifests map[string]*Manifest
	names     []string
	// shipped is true for NewShippedCatalog: the bundles in the binary.
	shipped bool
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
		ws, err := recipes.ReadWithdrawn(fsys, d.Name(), m.Version, m.Revision)
		var wvs recipes.Violations
		switch {
		case errors.As(err, &wvs):
			for _, v := range wvs {
				vs = append(vs, Violation{File: v.File, Line: v.Line, Rule: v.Rule, Msg: v.Msg})
			}
			continue
		case err != nil:
			return nil, fmt.Errorf("bundles: %w", err)
		}
		m.Withdrawn = ws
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
		vs = append(vs, c.checkGrants(n, files[n], roots[n])...)
		rvs, err := c.checkSetupRights(n)
		if err != nil {
			return nil, err
		}
		pvs, err := c.checkSecretPlacement(n)
		if err != nil {
			return nil, err
		}
		vs = append(append(vs, rvs...), pvs...)
		if l := c.manifests[n].Listing; l != nil {
			for _, pr := range listing.CheckFiles(c.fsys, n, l) {
				vs = append(vs, Violation{File: files[n], Line: lineAt(roots[n], append([]string{"listing"}, pr.Loc...)), Rule: RuleListingFile, Msg: pr.Msg})
			}
		}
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
		return nil, nil // checkShared reports the missing file as file-missing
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
	// Tool upstreams name secrets for the gateway to resolve at call time;
	// a value rendered into the file would be stored in the tool itself.
	for _, line := range secretUses(data) {
		vs = append(vs, Violation{
			File: file, Line: line, Rule: RuleSecretInTools,
			Msg: fmt.Sprintf("%s may not use .Secret or .Shared; name the secret in the upstream's auth and the gateway fills it in", path.Base(m.Tools.Custom)),
		})
	}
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

// checkShared finds every use of .Shared in what the installer renders for
// the bundle: the files the manifest names (see Manifest.RenderedFiles) and
// the manifest's templated fields. Other files in the folder, such as a
// vendored chart, are never rendered and are not read. A named file that is
// missing is a file-missing violation. The bundle read from must be in
// requires, and must list the name in its shares. Parse has checked the
// manifest fields for literals and requires already.
func (c *Catalog) checkShared(n, manifestFile string, root *yaml.Node) (Violations, error) {
	m := c.manifests[n]
	var vs Violations
	offered := func(file string, r sharedRef) {
		if b := c.manifests[r.Bundle]; b != nil && !slices.Contains(b.Shares, r.Name) {
			// An unknown bundle is reported as requires-unknown already.
			vs = append(vs, Violation{File: file, Line: r.Line, Rule: RuleSharedNotOffered, Msg: sharedNotOfferedMsg(n, r)})
		}
	}
	for _, rf := range m.renderedFiles() {
		file := path.Join(n, rf.path)
		data, ok, err := c.readBundleFile(file)
		if err != nil {
			return nil, err
		}
		if !ok {
			vs = append(vs, Violation{
				File: manifestFile, Line: lineAt(root, rf.loc), Rule: RuleFileMissing,
				Msg: fmt.Sprintf("%s names %s, which is not in the bundle folder", rf.field, rf.path),
			})
			continue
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

// NewShippedCatalog is NewCatalog for the bundles in the Hatchyard binary
// (bundles.FS at the top of the module). Only these may show the verified
// badge (Catalog.Verified).
func NewShippedCatalog(fsys fs.FS) (*Catalog, error) {
	c, err := NewCatalog(fsys)
	if err != nil {
		return nil, err
	}
	c.shipped = true
	return c, nil
}

// Verified reports whether the marketplace may show the verified badge for
// a bundle: its listing says verified and the catalog ships in the binary.
// A bundle from anywhere else never gets the badge from its own say-so.
func (c *Catalog) Verified(name string) bool {
	m, ok := c.manifests[name]
	return ok && c.shipped && m.Listing != nil && m.Listing.Verified
}

// Shipped reports whether the catalog is the bundles in the Hatchyard
// binary (NewShippedCatalog).
func (c *Catalog) Shipped() bool { return c.shipped }

// ListingFile returns the bytes of one listing file of a bundle (its icon
// or a screenshot). Any name the listing does not declare is
// fs.ErrNotExist.
func (c *Catalog) ListingFile(name, file string) ([]byte, error) {
	m, ok := c.manifests[name]
	if !ok || m.Listing == nil || !m.Listing.Declares(file) || listing.ContentType(file) == "" {
		return nil, fs.ErrNotExist
	}
	return fs.ReadFile(c.fsys, path.Join(name, file))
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

// Consumers returns, in catalog order, the bundles that read a secret
// provider shares: those that require provider and use
// {{ .Shared "<provider>" ... }} in a file the installer renders or in a
// templated manifest field. Re-applying them puts the provider's current
// values in place.
func (c *Catalog) Consumers(provider string) ([]string, error) {
	var out []string
	for _, n := range c.names {
		m := c.manifests[n]
		if n == provider || !slices.Contains(m.Requires, provider) {
			continue
		}
		reads := false
		for _, f := range manifestTemplates(m) {
			refs, _ := sharedRefs(n+"/hatchyard.yaml", f.text)
			reads = reads || slices.ContainsFunc(refs, func(r sharedRef) bool { return r.Bundle == provider })
		}
		for _, p := range m.RenderedFiles() {
			if reads {
				break
			}
			file := path.Join(n, p)
			data, ok, err := c.readBundleFile(file)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			refs, _ := sharedRefs(file, string(data))
			reads = slices.ContainsFunc(refs, func(r sharedRef) bool { return r.Bundle == provider })
		}
		if reads {
			out = append(out, n)
		}
	}
	return out, nil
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

// checkGrants checks every grant of the bundle's grants secrets. A grant is
// scans:report, changes:report (a pipeline that builds outside the gateway
// hands its images to the change queue), or <b>:<scope> where b is a bundle this one requires and
// scope is one of b's scopes. A bundle's own scopes cannot be granted: they
// are registered only after its secrets are made.
func (c *Catalog) checkGrants(n, manifestFile string, root *yaml.Node) Violations {
	m := c.manifests[n]
	var vs Violations
	for i, s := range m.Secrets {
		for j, g := range s.Grants {
			reason := ""
			b, scope, _ := strings.Cut(g, ":")
			switch {
			case g == "scans:report" || g == model.ChangesReportGrant:
				continue
			case b == "scans":
				reason = "the only scans grant a bundle may hold is scans:report"
			case b == n:
				reason = "a bundle cannot grant its own scopes, because they are registered only after its secrets are made"
			case !slices.Contains(m.Requires, b):
				reason = fmt.Sprintf("%s does not require %s", n, b)
			case c.manifests[b] == nil:
				continue // reported as requires-unknown
			default:
				if _, ok := c.manifests[b].Scopes[scope]; ok || slices.Contains(c.manifests[b].GrantOnly, scope) {
					continue
				}
				reason = fmt.Sprintf("%s has no scope %s", b, scope)
			}
			vs = append(vs, Violation{
				File: manifestFile, Line: lineAt(root, []string{"secrets", strconv.Itoa(i), "grants", strconv.Itoa(j)}),
				Rule: RuleGrantNotAllowed, Msg: fmt.Sprintf("grant %s is not allowed: %s", g, reason),
			})
		}
	}
	return vs
}

// secretUses returns the lines of every .Secret or .Shared in tmpl, in any
// spelling ($.Secret, (...).Shared). A template that does not parse gives
// nothing here; checkShared reports it.
func secretUses(data []byte) []int {
	text := string(data)
	t, err := template.New("tools").Funcs(template.FuncMap{"quote": quote}).Parse(text)
	if err != nil {
		return nil
	}
	var lines []int
	seen := map[int]bool{}
	var walk func(n parse.Node)
	walk = func(n parse.Node) {
		if n == nil || reflect.ValueOf(n).IsNil() {
			return
		}
		var last string
		switch n := n.(type) {
		case *parse.ListNode:
			for _, c := range n.Nodes {
				walk(c)
			}
			return
		case *parse.ActionNode:
			walk(n.Pipe)
			return
		case *parse.IfNode:
			walk(n.Pipe)
			walk(n.List)
			walk(n.ElseList)
			return
		case *parse.RangeNode:
			walk(n.Pipe)
			walk(n.List)
			walk(n.ElseList)
			return
		case *parse.WithNode:
			walk(n.Pipe)
			walk(n.List)
			walk(n.ElseList)
			return
		case *parse.TemplateNode:
			walk(n.Pipe)
			return
		case *parse.PipeNode:
			for _, c := range n.Cmds {
				walk(c)
			}
			return
		case *parse.CommandNode:
			for _, a := range n.Args {
				walk(a)
			}
			return
		case *parse.ChainNode:
			walk(n.Node)
			if len(n.Field) > 0 {
				last = n.Field[len(n.Field)-1]
			}
		case *parse.FieldNode:
			last = n.Ident[len(n.Ident)-1]
		case *parse.VariableNode:
			if len(n.Ident) > 1 {
				last = n.Ident[len(n.Ident)-1]
			}
		}
		if last == "Secret" || last == "Shared" {
			line := 1 + strings.Count(text[:min(int(n.Position()), len(text))], "\n")
			if !seen[line] {
				seen[line] = true
				lines = append(lines, line)
			}
		}
	}
	for _, a := range t.Templates() {
		if a.Tree != nil && a.Tree.Root != nil {
			walk(a.Tree.Root)
		}
	}
	sort.Ints(lines)
	return lines
}
