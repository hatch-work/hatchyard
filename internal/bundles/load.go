package bundles

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/tools/openapi"
	"github.com/hatch-work/hatchyard/internal/upstream"
)

// Rule ids. They are stable: tests and callers match on them.
const (
	RuleYAML              = "yaml"
	RuleSchema            = "schema"
	RuleNameFormat        = "name-format"
	RuleNameMatchesFolder = "name-matches-folder"
	RuleToolNameUnknown   = "tool-name-unknown"
	RuleSecretUndeclared  = "secret-undeclared"
	RuleDuplicateSecret   = "duplicate-secret"
	RuleHostPortRange     = "host-port-range"
	RuleShareUndeclared   = "share-undeclared"
	RuleNameReserved      = "name-reserved"
	// Parse checks RuleSharedNotRequired in the manifest's templated fields;
	// NewCatalog checks it in the bundle's other files.
	RuleSharedNotRequired = "shared-not-required"
	RuleSharedNotLiteral  = "shared-not-literal"
	RulePathOutsideBundle = "path-outside-bundle"
	RuleDuplicateShare    = "duplicate-share"
	RuleTemplateParse     = "template-parse"
	RuleSecretShape       = "secret-shape"
	RuleSecretName        = "secret-name"
	RuleInternalShape     = "internal-shape"
	RuleListing           = "listing"
	RuleUpdate            = "update"
	// NewCatalog checks RuleListingFile: the icon a listing names.
	RuleListingFile = "listing-file"
	// NewCatalog checks these two, because they need other files.
	RuleGrantNotAllowed = "grant-not-allowed"
	RuleSecretInTools   = "secret-in-tools"
	// RuleLogin: a login block whose paths are not plain paths, or a
	// bundle with one but no host to sign in on.
	RuleLogin = "login"
)

//go:embed schema.json
var schemaJSON []byte

var (
	nameRe      = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	secretRefRe = regexp.MustCompile(`\{\{\s*\.Secret\s+"([^"]+)"\s*\}\}`)
	lineRe      = regexp.MustCompile(`line (\d+)`)
	printer     = message.NewPrinter(language.English)
)

var compiledSchema = sync.OnceValues(func() (*jsonschema.Schema, error) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaJSON))
	if err != nil {
		return nil, fmt.Errorf("bundles: read schema.json: %w", err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("schema.json", doc); err != nil {
		return nil, fmt.Errorf("bundles: add schema.json: %w", err)
	}
	sch, err := c.Compile("schema.json")
	if err != nil {
		return nil, fmt.Errorf("bundles: compile schema.json: %w", err)
	}
	return sch, nil
})

// Parse decodes and validates one manifest. file is the manifest's path
// relative to the bundles directory, such as "gitea/hatchyard.yaml"; it is
// used in violations and for the name-matches-folder rule, which is skipped
// when file has no directory. When any rule fails the error is Violations,
// holding every violation found, and the manifest is nil.
func Parse(file string, data []byte) (*Manifest, error) {
	p := &parser{file: file}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		p.add(lineOf(err.Error(), 1), RuleYAML, strings.TrimPrefix(err.Error(), "yaml: "))
		return nil, p.vs
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		p.add(1, RuleSchema, "the manifest is empty")
		return nil, p.vs
	}
	p.root = doc.Content[0]

	if err := p.validateSchema(); err != nil {
		return nil, err
	}

	var m Manifest
	if err := p.root.Decode(&m); err != nil {
		var te *yaml.TypeError
		if !errors.As(err, &te) {
			p.add(lineOf(err.Error(), 1), RuleSchema, err.Error())
			return nil, p.vs
		}
		// The schema reports most type mistakes already; keep only decode
		// errors on lines it said nothing about.
		schemaLines := map[int]bool{}
		for _, v := range p.vs {
			schemaLines[v.Line] = true
		}
		for _, e := range te.Errors {
			line := lineOf(e, 1)
			if !schemaLines[line] {
				p.add(line, RuleSchema, strings.TrimPrefix(e, fmt.Sprintf("line %d: ", line)))
			}
		}
	}

	p.checkRules(&m)
	p.checkUpdate(&m)
	if m.Listing != nil {
		for _, pr := range listing.Check(m.Listing) {
			p.add(lineAt(p.root, append([]string{"listing"}, pr.Loc...)), RuleListing, pr.Msg)
		}
		if len(m.Listing.Screenshots) > 0 || m.Listing.Scan != nil {
			p.add(lineAt(p.root, []string{"listing"}), RuleListing, "a bundle listing has an icon, publisher and links; screenshots and scans are for recipes")
		}
	}

	if len(p.vs) > 0 {
		sort.SliceStable(p.vs, func(i, j int) bool { return p.vs[i].Line < p.vs[j].Line })
		return nil, p.vs
	}
	return &m, nil
}

type parser struct {
	file string
	root *yaml.Node
	vs   Violations
}

func (p *parser) add(line int, rule, msg string) {
	p.vs = append(p.vs, Violation{File: p.file, Line: line, Rule: rule, Msg: msg})
}

// validateSchema checks the document against schema.json and records one
// violation per failing leaf. It returns an error only when the schema itself
// cannot be used.
func (p *parser) validateSchema() error {
	sch, err := compiledSchema()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(toJSONValue(p.root))
	if err != nil {
		return fmt.Errorf("bundles: convert %s to JSON: %w", p.file, err)
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("bundles: convert %s to JSON: %w", p.file, err)
	}
	err = sch.Validate(inst)
	if err == nil {
		return nil
	}
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return fmt.Errorf("bundles: validate %s: %w", p.file, err)
	}
	seen := map[string]bool{}
	for _, leaf := range leaves(ve) {
		if ap, ok := leaf.ErrorKind.(*kind.AdditionalProperties); ok {
			// Point at each unknown key, not at the mapping holding it.
			for _, prop := range ap.Properties {
				loc := append(slices.Clone(leaf.InstanceLocation), prop)
				p.addOnce(seen, lineAt(p.root, loc), fmt.Sprintf("%s: unknown field %q", where(leaf.InstanceLocation), prop))
			}
			continue
		}
		p.addOnce(seen, lineAt(p.root, leaf.InstanceLocation),
			fmt.Sprintf("%s: %s", where(leaf.InstanceLocation), leaf.ErrorKind.LocalizedString(printer)))
	}
	return nil
}

func (p *parser) addOnce(seen map[string]bool, line int, msg string) {
	key := strconv.Itoa(line) + "\x00" + msg
	if seen[key] {
		return
	}
	seen[key] = true
	p.add(line, RuleSchema, msg)
}

// checkUpdate checks the update: block the update bot reads.
func (p *parser) checkUpdate(m *Manifest) {
	u := m.Update
	if u == nil {
		return
	}
	for _, pr := range upstream.Check(u) {
		p.add(lineAt(p.root, append([]string{"update"}, pr.Loc...)), RuleUpdate, pr.Msg)
	}
	if u.Chart != nil && m.Install.Helm == nil {
		p.add(lineAt(p.root, []string{"update", "chart"}), RuleUpdate, "chart is for bundles installed with Helm; this bundle has no install.helm")
	}
	if len(u.Images) == 0 && u.Chart == nil {
		p.add(lineAt(p.root, []string{"update"}), RuleUpdate, "update needs images (the pinned images to move), chart (to move the Helm chart), or both")
	}
	if u.Watch == upstream.WatchRegistry && len(u.Images) == 0 {
		p.add(lineAt(p.root, []string{"update"}), RuleUpdate, "watch: registry-tags reads the tags of the first image, so update needs images")
	}
}

func (p *parser) checkRules(m *Manifest) {
	p.checkLogin(m)
	if _, _, ok := find(p.root, "name"); ok {
		line := lineAt(p.root, []string{"name"})
		if !nameRe.MatchString(m.Name) {
			p.add(line, RuleNameFormat, fmt.Sprintf("name %q must be lowercase letters, digits and dashes, starting with a letter", m.Name))
		}
		if dir := path.Dir(filepath.ToSlash(p.file)); dir != "." && path.Base(dir) != m.Name {
			p.add(line, RuleNameMatchesFolder, fmt.Sprintf("name %q does not match its folder %q", m.Name, path.Base(dir)))
		}
		// The bundle name is its namespace; mirror cluster.EnsureNamespace.
		if m.Name == "hatchyard" || m.Name == "default" || strings.HasPrefix(m.Name, "kube-") {
			p.add(line, RuleNameReserved, fmt.Sprintf("%s is a name Hatchyard or Kubernetes uses for itself; choose another bundle name", m.Name))
		}
	}

	// Secrets: duplicates, then references to undeclared ones.
	declared := map[string]bool{}
	for i, s := range m.Secrets {
		if declared[s.Name] {
			p.add(lineAt(p.root, []string{"secrets", strconv.Itoa(i), "name"}), RuleDuplicateSecret,
				fmt.Sprintf("secret %q is declared more than once", s.Name))
		}
		declared[s.Name] = true
		if (s.Length > 0) == (len(s.Grants) > 0) {
			p.add(lineAt(p.root, []string{"secrets", strconv.Itoa(i)}), RuleSecretShape,
				fmt.Sprintf("secret %q needs either a length (a random value) or grants (a gateway key), and not both", s.Name))
		}
		// A grants secret is a gateway key named <bundle>-<name>, and key
		// names are lower-case letters, digits and dashes.
		if key := m.Name + "-" + s.Name; len(s.Grants) > 0 && !nameRe.MatchString(key) {
			p.add(lineAt(p.root, []string{"secrets", strconv.Itoa(i), "name"}), RuleSecretName,
				fmt.Sprintf("secret %q holds a gateway key named %s, and key names may use only lower-case letters, digits and dashes", s.Name, key))
		}
	}
	if m.Setup != nil {
		for _, o := range m.Setup.Outputs {
			declared[o] = true
		}
	}
	shared := map[string]bool{}
	for i, s := range m.Shares {
		if shared[s] {
			p.add(lineAt(p.root, []string{"shares", strconv.Itoa(i)}), RuleDuplicateShare,
				fmt.Sprintf("%q is listed more than once in shares", s))
		}
		shared[s] = true
		if !declared[s] {
			p.add(lineAt(p.root, []string{"shares", strconv.Itoa(i)}), RuleShareUndeclared,
				fmt.Sprintf("shares lists %q, which is not declared in secrets or setup.outputs", s))
		}
	}
	checkRefs := func(loc []string, s string) {
		for _, match := range secretRefRe.FindAllStringSubmatch(s, -1) {
			if !declared[match[1]] {
				p.add(lineAt(p.root, loc), RuleSecretUndeclared,
					fmt.Sprintf("secret %q is used but not declared in secrets or setup.outputs", match[1]))
			}
		}
	}
	checkRefs([]string{"health", "http"}, m.Health.HTTP)
	for _, f := range manifestTemplates(m) {
		line := lineAt(p.root, f.loc)
		refs, vs := sharedRefs(p.file, f.text)
		for _, v := range vs {
			p.add(line, v.Rule, v.Msg)
		}
		for _, r := range refs {
			if !slices.Contains(m.Requires, r.Bundle) {
				p.add(line, RuleSharedNotRequired, sharedNotRequiredMsg(m.Name, r))
			}
		}
	}
	p.checkPaths(m)
	if o := m.Tools.OpenAPI; o != nil {
		checkRefs([]string{"tools", "openapi", "url"}, o.URL)
		if o.Auth.Secret != "" && !declared[o.Auth.Secret] {
			p.add(lineAt(p.root, []string{"tools", "openapi", "auth", "secret"}), RuleSecretUndeclared,
				fmt.Sprintf("auth secret %q is not declared in secrets or setup.outputs", o.Auth.Secret))
		}
	}

	// internal: true is said, not inferred, so a public bundle that forgets
	// its health address is caught rather than silently unchecked.
	if m.ClusterOnly && (len(m.Hosts) > 0 || m.Health.HTTP != "") {
		p.add(lineAt(p.root, []string{"internal"}), RuleInternalShape,
			"an internal bundle has no hosts and no health.http; remove them or remove internal: true")
	}
	if !m.ClusterOnly && m.Health.HTTP == "" {
		p.add(lineAt(p.root, []string{"health"}), RuleInternalShape,
			"health.http is missing; a bundle reached only inside the cluster says internal: true")
	}

	for i, h := range m.Hosts {
		// A port that is not an integer is a schema violation already.
		port, line, ok := find(p.root, "hosts", strconv.Itoa(i), "port")
		if ok && port.ShortTag() == "!!int" && (h.Port < 1 || h.Port > 65535) {
			p.add(line, RuleHostPortRange,
				fmt.Sprintf("host %q port %d is outside 1-65535", h.Name, h.Port))
		}
	}

	// Scope entries must name a tool. The names in tools.custom live in
	// another file, so NewCatalog runs this check for those bundles.
	if m.Tools.Custom == "" {
		p.vs = append(p.vs, unknownScopeTools(p.file, p.root, m, openAPITools(m))...)
	}
}

// manifestField is a templated value inside hatchyard.yaml and where it is.
type manifestField struct {
	loc  []string
	text string
}

// manifestTemplates lists the manifest values that are rendered as templates.
func manifestTemplates(m *Manifest) []manifestField {
	out := []manifestField{{[]string{"health", "http"}, m.Health.HTTP}}
	if m.Tools.OpenAPI != nil {
		out = append(out, manifestField{[]string{"tools", "openapi", "url"}, m.Tools.OpenAPI.URL})
	}
	return out
}

func sharedNotRequiredMsg(bundle string, r sharedRef) string {
	return fmt.Sprintf("%s reads %s's %s, but %s is not in its requires list", bundle, r.Bundle, r.Name, r.Bundle)
}

func sharedNotOfferedMsg(bundle string, r sharedRef) string {
	return fmt.Sprintf("%s reads %s's %s, but %s does not share it", bundle, r.Bundle, r.Name, r.Bundle)
}

// checkLogin checks the login block: plain paths, as for a recipe's, and a
// host to sign in on.
func (p *parser) checkLogin(m *Manifest) {
	l := m.Login
	if l == nil {
		return
	}
	if len(m.Hosts) == 0 {
		p.add(lineAt(p.root, []string{"login"}), RuleLogin, "login needs a host to sign people in on")
	}
	seen := map[string]bool{}
	for i, rp := range l.RedirectPaths {
		if !recipes.LoginRedirectPathOK(rp) || seen[rp] {
			p.add(lineAt(p.root, []string{"login", "redirect_paths", strconv.Itoa(i)}), RuleLogin,
				"a login redirect path starts with /, is listed once, and has no spaces, .., /./, ?, #, % or \\")
		}
		seen[rp] = true
	}
	if l.StartPath != "" && !recipes.LoginRedirectPathOK(l.StartPath) {
		p.add(lineAt(p.root, []string{"login", "start_path"}), RuleLogin, "login.start_path starts with / and has no spaces, .., ?, #, % or \\")
	}
}

// checkPaths makes sure every file the manifest names stays inside the
// bundle folder.
func (p *parser) checkPaths(m *Manifest) {
	check := func(field string, loc []string, v string) {
		if v != "" && (!fs.ValidPath(v) || strings.Contains(v, "..")) {
			p.add(lineAt(p.root, loc), RulePathOutsideBundle, field+" must be a file inside the bundle folder")
		}
	}
	if m.Install.Helm != nil {
		check("install.helm.values", []string{"install", "helm", "values"}, m.Install.Helm.Values)
	}
	for i, f := range m.Install.Manifests {
		check("install.manifests", []string{"install", "manifests", strconv.Itoa(i)}, f)
	}
	for i, f := range m.Install.AfterHelm {
		check("install.afterHelm", []string{"install", "afterHelm", strconv.Itoa(i)}, f)
	}
	if m.Setup != nil {
		check("setup.job", []string{"setup", "job"}, m.Setup.Job)
	}
	check("tools.custom", []string{"tools", "custom"}, m.Tools.Custom)
}

// openAPITools is the set of tool names generated from tools.openapi.include.
func openAPITools(m *Manifest) map[string]bool {
	known := map[string]bool{}
	if m.Tools.OpenAPI != nil {
		for _, op := range m.Tools.OpenAPI.Include {
			known[openapi.SnakeCase(op)] = true
		}
	}
	return known
}

// unknownScopeTools reports every scope entry that is not in known, at its
// line in the manifest whose root node is root.
func unknownScopeTools(file string, root *yaml.Node, m *Manifest, known map[string]bool) Violations {
	var vs Violations
	scopes := make([]string, 0, len(m.Scopes))
	for s := range m.Scopes {
		scopes = append(scopes, s)
	}
	sort.Strings(scopes)
	for _, s := range scopes {
		for i, tool := range m.Scopes[s] {
			if !known[tool] {
				vs = append(vs, Violation{
					File: file, Line: lineAt(root, []string{"scopes", s, strconv.Itoa(i)}), Rule: RuleToolNameUnknown,
					Msg: fmt.Sprintf("scope %q lists %q, which is not a tool of this bundle", s, tool),
				})
			}
		}
	}
	return vs
}

// leaves returns the innermost errors of a validation error tree.
func leaves(e *jsonschema.ValidationError) []*jsonschema.ValidationError {
	if len(e.Causes) == 0 {
		return []*jsonschema.ValidationError{e}
	}
	var out []*jsonschema.ValidationError
	for _, c := range e.Causes {
		out = append(out, leaves(c)...)
	}
	return out
}

// where names an instance location for messages: "hosts.0.port", or
// "manifest" for the top level.
func where(loc []string) string {
	if len(loc) == 0 {
		return "manifest"
	}
	return strings.Join(loc, ".")
}

// lineOf pulls the first "line N" out of a message, or returns def.
func lineOf(msg string, def int) int {
	if m := lineRe.FindStringSubmatch(msg); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return n
		}
	}
	return def
}

func deref(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

// find walks loc (mapping keys and sequence indexes) from n. It returns the
// deepest node reached, its line (the key's line for a mapping entry) and
// whether the whole path exists.
func find(n *yaml.Node, loc ...string) (*yaml.Node, int, bool) {
	cur := deref(n)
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

// lineAt is the line of loc, or of its deepest existing ancestor.
func lineAt(n *yaml.Node, loc []string) int {
	_, line, _ := find(n, loc...)
	return line
}

// toJSONValue converts a YAML node to the plain values encoding/json writes,
// so the document can be checked against the JSON schema.
func toJSONValue(n *yaml.Node) any {
	n = deref(n)
	if n == nil {
		return nil
	}
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) == 0 {
			return nil
		}
		return toJSONValue(n.Content[0])
	case yaml.MappingNode:
		out := make(map[string]any, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			out[n.Content[i].Value] = toJSONValue(n.Content[i+1])
		}
		return out
	case yaml.SequenceNode:
		out := make([]any, len(n.Content))
		for i, c := range n.Content {
			out[i] = toJSONValue(c)
		}
		return out
	}
	switch n.ShortTag() {
	case "!!null":
		return nil
	case "!!bool", "!!int":
		var v any
		if err := n.Decode(&v); err == nil {
			return v
		}
	case "!!float":
		var f float64
		if err := n.Decode(&f); err == nil && !math.IsInf(f, 0) && !math.IsNaN(f) {
			return f
		}
	}
	return n.Value
}
