package recipes

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
	"gopkg.in/yaml.v3"
)

// FileName is the name of a recipe file inside its folder.
const FileName = "recipe.yaml"

//go:embed schema.json
var schemaJSON []byte

var (
	lineRe  = regexp.MustCompile(`line (\d+)`)
	printer = message.NewPrinter(language.English)
)

var compiledSchema = sync.OnceValues(func() (*jsonschema.Schema, error) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaJSON))
	if err != nil {
		return nil, fmt.Errorf("recipes: read schema.json: %w", err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("schema.json", doc); err != nil {
		return nil, fmt.Errorf("recipes: add schema.json: %w", err)
	}
	sch, err := c.Compile("schema.json")
	if err != nil {
		return nil, fmt.Errorf("recipes: compile schema.json: %w", err)
	}
	return sch, nil
})

// forbiddenKeys are Kubernetes settings people try to put into a recipe.
// They get a plain refusal instead of "unknown field".
var forbiddenKeys = map[string]string{
	"privileged":               "recipes never run privileged containers",
	"hostPath":                 "recipes may not mount paths of the host; use volumes",
	"hostNetwork":              "recipes may not use the host's network",
	"hostPID":                  "recipes may not use the host's processes",
	"hostIPC":                  "recipes may not use the host's IPC",
	"hostPort":                 "recipes may not bind ports on the host; use ports",
	"capabilities":             "recipes run with every Linux capability dropped",
	"allowPrivilegeEscalation": "recipes never allow privilege escalation",
	"securityContext":          "Hatchyard sets the security context; recipes only choose run.user",
	"namespace":                "Hatchyard chooses the namespace; one app is one namespace",
	"storageClass":             "Hatchyard chooses the storage class",
	"nodeSelector":             "recipes may not choose nodes",
	"kind":                     "recipes never name Kubernetes kinds; Hatchyard builds the objects",
	"helm":                     "recipes never use Helm; platform pieces are building blocks",
}

// Parse decodes and validates one recipe. file is the recipe's path, such as
// "postgres/recipe.yaml"; it is used in violations and for the
// name-matches-folder rule, which is skipped when file has no directory.
// types is the credential registry the recipe's credentials are checked
// against. When any rule fails the error is Violations, holding every
// violation found, and the recipe is nil.
func Parse(file string, data []byte, types CredentialTypes) (*Recipe, error) {
	p := &parser{file: file, types: types}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		p.add(lineOf(err.Error(), 1), RuleYAML, strings.TrimPrefix(err.Error(), "yaml: "))
		return nil, p.vs
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		p.add(1, RuleSchema, "the recipe is empty")
		return nil, p.vs
	}
	p.root = doc.Content[0]
	// The schema check walks the node tree, following aliases. Decoding it
	// once first refuses an alias that contains itself (a: &a [*a], which
	// would recurse until the stack overflows) and a document that aliases
	// its way to a huge size (a "billion laughs"), as the YAML library
	// checks both while decoding.
	var probe any
	if err := p.root.Decode(&probe); err != nil {
		var te *yaml.TypeError
		if !errors.As(err, &te) {
			p.add(lineOf(err.Error(), 1), RuleYAML, strings.TrimPrefix(err.Error(), "yaml: "))
			return nil, p.vs
		}
	}

	if err := p.validateSchema(); err != nil {
		return nil, err
	}

	var r Recipe
	if err := p.root.Decode(&r); err != nil {
		var te *yaml.TypeError
		if !errors.As(err, &te) {
			p.add(lineOf(err.Error(), 1), RuleSchema, err.Error())
			return nil, p.sorted()
		}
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

	r.ConfigOrder = mappingKeys(p.root, "config")
	r.file, r.root = p.file, p.root
	p.checkRules(&r)

	if len(p.vs) > 0 {
		return nil, p.sorted()
	}
	return &r, nil
}

// Load reads and validates the recipe at p in fsys against the built-in
// credential types. p is a recipe folder or its recipe.yaml.
func Load(fsys fs.FS, p string) (*Recipe, error) {
	return LoadWith(fsys, p, BuiltinTypes)
}

// LoadWith is Load with a credential registry.
func LoadWith(fsys fs.FS, p string, types CredentialTypes) (*Recipe, error) {
	file := p
	if path.Base(p) != FileName {
		file = path.Join(p, FileName)
	}
	data, err := fs.ReadFile(fsys, file)
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %w", file, err)
	}
	r, err := Parse(file, data, types)
	if err != nil {
		return nil, err
	}
	if vs := r.checkListingFiles(fsys, path.Dir(file)); len(vs) > 0 {
		return nil, vs
	}
	if r.Withdrawn, err = ReadWithdrawn(fsys, path.Dir(file), r.Version, r.Revision); err != nil {
		return nil, err
	}
	return r, nil
}

// checkListingFiles checks the icon and screenshots the listing names in
// the recipe's folder dir.
func (r *Recipe) checkListingFiles(fsys fs.FS, dir string) Violations {
	if r.Listing == nil {
		return nil
	}
	var vs Violations
	for _, pr := range listing.CheckFiles(fsys, dir, r.Listing) {
		vs = append(vs, Violation{r.file, r.line(append([]string{"listing"}, pr.Loc...)...), RuleListingFile, pr.Msg})
	}
	return vs
}

// LoadShipped is LoadAll for the recipes in the Hatchyard binary
// (recipes.FS at the top of the module). Only these may show the verified
// badge (Recipe.Verified).
func LoadShipped(fsys fs.FS, types CredentialTypes) (map[string]*Recipe, error) {
	all, err := LoadAll(fsys, types)
	if err != nil {
		return nil, err
	}
	for _, r := range all {
		r.shipped = true
	}
	return all, nil
}

// ListingFile returns the bytes of one listing file of a recipe in fsys
// (its icon or a screenshot). Any name the listing does not declare is
// fs.ErrNotExist, so a caller serving these can never be led to another
// file.
func ListingFile(fsys fs.FS, r *Recipe, name string) ([]byte, error) {
	if r.Listing == nil || !r.Listing.Declares(name) || listing.ContentType(name) == "" {
		return nil, fs.ErrNotExist
	}
	return fs.ReadFile(fsys, path.Join(r.Name, name))
}

// LoadAll parses every <name>/recipe.yaml at the top of fsys, such as the
// embedded recipes, and checks requires across them (CheckCatalog). It
// returns the recipes by name, or every violation found.
func LoadAll(fsys fs.FS, types CredentialTypes) (map[string]*Recipe, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	out := map[string]*Recipe{}
	var all Violations
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		r, err := LoadWith(fsys, e.Name(), types)
		var vs Violations
		switch {
		case errors.As(err, &vs):
			all = append(all, vs...)
		case err != nil:
			return nil, err
		default:
			out[r.Name] = r
		}
	}
	if len(all) > 0 {
		return nil, all
	}
	if vs := CheckCatalog(out); len(vs) > 0 {
		return nil, vs
	}
	return out, nil
}

type parser struct {
	file  string
	types CredentialTypes
	root  *yaml.Node
	vs    Violations
}

func (p *parser) add(line int, rule, msg string) {
	p.vs = append(p.vs, Violation{File: p.file, Line: line, Rule: rule, Msg: msg})
}

func (p *parser) at(rule, msg string, loc ...string) {
	p.add(lineAt(p.root, loc), rule, msg)
}

func (p *parser) sorted() Violations {
	sort.SliceStable(p.vs, func(i, j int) bool { return p.vs[i].Line < p.vs[j].Line })
	return p.vs
}

// validateSchema checks the document against schema.json and records one
// violation per failing leaf.
func (p *parser) validateSchema() error {
	sch, err := compiledSchema()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(toJSONValue(p.root))
	if err != nil {
		return fmt.Errorf("recipes: convert %s to JSON: %w", p.file, err)
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("recipes: convert %s to JSON: %w", p.file, err)
	}
	err = sch.Validate(inst)
	if err == nil {
		return nil
	}
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return fmt.Errorf("recipes: validate %s: %w", p.file, err)
	}
	seen := map[string]bool{}
	for _, leaf := range leaves(ve) {
		if ap, ok := leaf.ErrorKind.(*kind.AdditionalProperties); ok {
			for _, prop := range ap.Properties {
				loc := append(slices.Clone(leaf.InstanceLocation), prop)
				line := lineAt(p.root, loc)
				if strings.HasPrefix(prop, "x-") {
					p.addOnce(seen, line, RuleForbidden, fmt.Sprintf("%s: x- fields are not allowed; ask for a format change instead", where(loc)))
					continue
				}
				if why, bad := forbiddenKeys[prop]; bad {
					p.addOnce(seen, line, RuleForbidden, fmt.Sprintf("%s: %s", where(loc), why))
					continue
				}
				p.addOnce(seen, line, RuleSchema, fmt.Sprintf("%s: unknown field %q", where(leaf.InstanceLocation), prop))
			}
			continue
		}
		p.addOnce(seen, lineAt(p.root, leaf.InstanceLocation), RuleSchema,
			fmt.Sprintf("%s: %s", where(leaf.InstanceLocation), leaf.ErrorKind.LocalizedString(printer)))
	}
	return nil
}

func (p *parser) addOnce(seen map[string]bool, line int, rule, msg string) {
	key := strconv.Itoa(line) + "\x00" + msg
	if seen[key] {
		return
	}
	seen[key] = true
	p.add(line, rule, msg)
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

// where names an instance location for messages: "run.ports.0.port", or
// "recipe" for the top level.
func where(loc []string) string {
	if len(loc) == 0 {
		return "recipe"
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

// mappingKeys lists the keys of the mapping at loc, in file order.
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
