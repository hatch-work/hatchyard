package console

// Tool documentation for the marketplace: what each AI tool a bundle (or a
// template's tool groups) adds is called, what it does, what it takes, which
// right a key needs for it, and an example call. Everything is read from the
// shipped manifests: a bundle's tools.yaml, the gateway's own apps tools, and
// for a bundle whose tools are generated from its OpenAPI document, the
// generated definitions kept in tooldocs/<bundle>.json (made from the pinned
// upstream document by TestToolDocsMatchOpenAPI; see its comment).

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"slices"
	"sort"
	"strconv"
	"strings"

	hb "github.com/hatch-work/hatchyard/internal/bundles"
)

//go:embed tooldocs/*.json
var toolDocFS embed.FS

// docTool is one tool's definition as the gateway registers it, without
// the bundle prefix.
type docTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// toolInput is one row of a tool's inputs table. Child rows are the fields
// of an object input (a request body), named parent.field.
type toolInput struct {
	Name        string
	Type        string
	Required    bool
	Description string
	Child       bool
}

// toolDoc is one tool on a listing page.
type toolDoc struct {
	Name        string // as the AI calls it: bundle.tool
	Anchor      string
	Description string
	// Short is the description's first sentence, for the page's list.
	Short   string
	Scope   string
	Grant   string // bundle:scope
	Write   bool
	Inputs  []toolInput
	Example string
}

// toolGroup is the tools one right opens.
type toolGroup struct {
	Bundle string
	Title  string
	Scope  string
	Grant  string
	// Label says in plain words what the right allows, for a scope whose
	// name alone does not (gitea's propose and merge); else "".
	Label  string
	Anchor string
	Write  bool
	// KeyHas: the template's own key holds this right (templates only).
	KeyHas bool
	Tools  []toolDoc
}

// toolsView is a listing's "Tools your AI gets" section.
type toolsView struct {
	Groups             []toolGroup
	Total, Read, Write int
	// ForTemplate: the groups are a template's tool groups, and KeyGrants
	// is what the template's own key may do.
	ForTemplate bool
	KeyGrants   []string
	// FromApp is set for an app whose own API becomes tools at install:
	// the tools are not known before then.
	FromApp string
}

// scopeRank orders a bundle's scopes from least to most power, as pages
// list them. Unknown scopes go after these, by name. propose and merge are
// gitea's: propose changes a repository only away from its default branch,
// merge lands changes on it.
var scopeRank = []string{"read", "propose", "write", "merge", "build", "publish", "deploy", "admin"}

// scopePlaceRank is the order tools are placed in groups: each tool goes
// under the narrowest scope that opens it. gitea's write holds every tool
// of propose and merge, so both are placed before it.
var scopePlaceRank = []string{"read", "propose", "merge", "write", "build", "publish", "deploy", "admin"}

// scopeLabels says what a scope allows where its name alone does not.
var scopeLabels = map[string]string{
	"propose": "Propose changes (on a branch; cannot change the main branch)",
	"merge":   "Merge changes into the main branch",
}

// scopeLabelOf is the plain label of a scope, or "".
func scopeLabelOf(scope string) string { return scopeLabels[scope] }

// grantLabelOf is the plain label of a grant ("gitea:propose"), or "".
func grantLabelOf(grant string) string {
	_, scope, ok := strings.Cut(grant, ":")
	if !ok {
		return ""
	}
	return scopeLabelOf(scope)
}

func scopeLess(a, b string) bool { return rankLess(scopeRank, a, b) }

func scopePlaceLess(a, b string) bool { return rankLess(scopePlaceRank, a, b) }

func rankLess(rank []string, a, b string) bool {
	ia, ib := slices.Index(rank, a), slices.Index(rank, b)
	switch {
	case ia >= 0 && ib >= 0:
		return ia < ib
	case ia >= 0:
		return true
	case ib >= 0:
		return false
	}
	return a < b
}

// bundleToolDefs is a bundle's tool definitions and scopes, from what ships
// in the binary. "apps" is the gateway's own bundle.
func (s *Server) bundleToolDefs(name string) ([]docTool, map[string][]string, error) {
	if b, ok := gatewayOwnBundle(name); ok {
		var out []docTool
		for _, t := range b.Tools {
			out = append(out, docTool{Name: strings.TrimPrefix(t.Name, name+"."), Description: t.Description, InputSchema: t.InputSchema})
		}
		scopes := map[string][]string{}
		for sc, names := range b.Scopes {
			for _, n := range names {
				scopes[sc] = append(scopes[sc], strings.TrimPrefix(n, name+"."))
			}
		}
		return out, scopes, nil
	}
	m, sub, err := s.catalog.Get(name)
	if err != nil {
		return nil, nil, err
	}
	var out []docTool
	if m.Tools.OpenAPI != nil {
		data, err := toolDocFS.ReadFile("tooldocs/" + name + ".json")
		if err != nil {
			return nil, nil, fmt.Errorf("the %s tools are generated from its OpenAPI document, but tooldocs/%s.json is missing", name, name)
		}
		var gen []docTool
		if err := json.Unmarshal(data, &gen); err != nil {
			return nil, nil, fmt.Errorf("tooldocs/%s.json: %w", name, err)
		}
		out = append(out, gen...)
	}
	if m.Tools.Custom != "" {
		data, err := fs.ReadFile(sub, m.Tools.Custom)
		if err != nil {
			return nil, nil, err
		}
		custom, err := hb.ParseTools(m.Tools.Custom, data)
		if err != nil {
			return nil, nil, err
		}
		for _, c := range custom {
			out = append(out, docTool{Name: c.Name, Description: c.Description, InputSchema: c.InputSchema})
		}
	}
	return out, m.Scopes, nil
}

// bundleTitle is a bundle's name as pages title it: the gateway's own
// tools by their words, a building block by its platform title.
func bundleTitle(name string) string {
	switch name {
	case "apps":
		return "Apps"
	case "builds":
		return "Builds"
	}
	return platformTitle(name)
}

// bundleToolGroups documents a bundle's tools, one group per scope, each
// tool under the least right that opens it. keyGrants, when not nil, marks
// the groups the template's own key holds.
func (s *Server) bundleToolGroups(name string, keyGrants []string) ([]toolGroup, error) {
	defs, scopes, err := s.bundleToolDefs(name)
	if err != nil {
		return nil, err
	}
	byName := map[string]docTool{}
	for _, d := range defs {
		byName[d.Name] = d
	}
	names := make([]string, 0, len(scopes))
	for sc := range scopes {
		names = append(names, sc)
	}
	sort.Slice(names, func(i, j int) bool { return scopePlaceLess(names[i], names[j]) })
	title := bundleTitle(name)
	placed := map[string]bool{}
	var out []toolGroup
	for _, sc := range names {
		g := toolGroup{Bundle: name, Title: title, Scope: sc, Grant: name + ":" + sc, Label: scopeLabelOf(sc),
			Anchor: "tools-" + name + "-" + sc, Write: sc != "read"}
		for _, tn := range scopes[sc] {
			if placed[tn] {
				continue // the apps bundle's scopes include the ones below them
			}
			d, ok := byName[tn]
			if !ok {
				continue // the catalog check refuses a scope naming no tool
			}
			placed[tn] = true
			full := name + "." + tn
			td := toolDoc{Name: full, Anchor: "tool-" + strings.ReplaceAll(full, ".", "-"), Description: d.Description,
				Short: firstSentence(d.Description), Scope: sc, Grant: g.Grant, Write: g.Write}
			td.Inputs = schemaInputs(d.InputSchema)
			td.Example = exampleCall(full, d.InputSchema)
			g.Tools = append(g.Tools, td)
		}
		if len(g.Tools) > 0 {
			g.KeyHas = keyOpens(keyGrants, name, scopes, g)
			out = append(out, g)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return scopeLess(out[i].Scope, out[j].Scope) })
	return out, nil
}

// keyOpens reports whether a key with keyGrants may call every tool of g:
// it holds g's right, or rights of the bundle that open all its tools
// (gitea:write opens what propose and merge do).
func keyOpens(keyGrants []string, bundle string, scopes map[string][]string, g toolGroup) bool {
	if slices.Contains(keyGrants, g.Grant) {
		return true
	}
	if keyGrants == nil {
		return false
	}
	open := map[string]bool{}
	for sc, names := range scopes {
		if slices.Contains(keyGrants, bundle+":"+sc) {
			for _, n := range names {
				open[bundle+"."+n] = true
			}
		}
	}
	for _, t := range g.Tools {
		if !open[t.Name] {
			return false
		}
	}
	return true
}

// toolsViewOf adds up groups into a section.
func toolsViewOf(groups []toolGroup) toolsView {
	v := toolsView{Groups: groups}
	for _, g := range groups {
		v.Total += len(g.Tools)
		if g.Write {
			v.Write += len(g.Tools)
		} else {
			v.Read += len(g.Tools)
		}
	}
	return v
}

// --- inputs from a JSON schema ---

// jsonSchema is the part of a JSON schema the tables read.
type jsonSchema struct {
	Type        any                    `json:"type"`
	Description string                 `json:"description"`
	Title       string                 `json:"title"`
	Properties  map[string]*jsonSchema `json:"properties"`
	Required    []string               `json:"required"`
	Items       *jsonSchema            `json:"items"`
	Enum        []any                  `json:"enum"`
	Format      string                 `json:"format"`
	Ref         string                 `json:"$ref"`
	Defs        map[string]*jsonSchema `json:"$defs"`
	AdditionalP any                    `json:"additionalProperties"`
}

func parseSchema(raw json.RawMessage) *jsonSchema {
	var sc jsonSchema
	if len(raw) == 0 || json.Unmarshal(raw, &sc) != nil {
		return &jsonSchema{}
	}
	return &sc
}

// resolve follows a #/$defs/ reference, once per level.
func (sc *jsonSchema) resolve(defs map[string]*jsonSchema) *jsonSchema {
	for i := 0; sc != nil && sc.Ref != "" && i < 8; i++ {
		d, ok := defs[strings.TrimPrefix(sc.Ref, "#/$defs/")]
		if !ok || d == nil {
			return &jsonSchema{Type: "object"}
		}
		sc = d
	}
	if sc == nil {
		return &jsonSchema{}
	}
	return sc
}

// typeText is a schema's type in plain words: string, integer, one of a,
// b, array of string.
func typeText(sc *jsonSchema, defs map[string]*jsonSchema) string {
	sc = sc.resolve(defs)
	if len(sc.Enum) > 0 {
		var vals []string
		for _, e := range sc.Enum {
			vals = append(vals, fmt.Sprint(e))
		}
		return "one of " + strings.Join(vals, ", ")
	}
	t := ""
	switch v := sc.Type.(type) {
	case string:
		t = v
	case []any:
		var parts []string
		for _, p := range v {
			parts = append(parts, fmt.Sprint(p))
		}
		t = strings.Join(parts, " or ")
	}
	if t == "array" && sc.Items != nil {
		return "array of " + typeText(sc.Items, defs)
	}
	if t == "" && sc.Properties != nil {
		t = "object"
	}
	if t == "" {
		t = "any"
	}
	if sc.Format != "" && t != "object" {
		t += " (" + sc.Format + ")"
	}
	return t
}

// schemaInputs is a tool's inputs table: its top-level properties,
// required ones first, and the fields of each object property under it.
func schemaInputs(raw json.RawMessage) []toolInput {
	root := parseSchema(raw)
	defs := root.Defs
	var out []toolInput
	for _, n := range orderedProps(root) {
		p := root.Properties[n].resolve(defs)
		in := toolInput{Name: n, Type: typeText(root.Properties[n], defs), Required: slices.Contains(root.Required, n), Description: firstNonEmpty(root.Properties[n].Description, p.Description, p.Title)}
		out = append(out, in)
		if len(p.Properties) > 0 {
			for _, cn := range orderedProps(p) {
				c := p.Properties[cn]
				cr := c.resolve(defs)
				out = append(out, toolInput{Name: n + "." + cn, Type: typeText(c, defs), Required: slices.Contains(p.Required, cn),
					Description: firstNonEmpty(c.Description, cr.Description, cr.Title), Child: true})
			}
		}
	}
	return out
}

func orderedProps(sc *jsonSchema) []string {
	names := make([]string, 0, len(sc.Properties))
	for n := range sc.Properties {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool {
		ri, rj := slices.Contains(sc.Required, names[i]), slices.Contains(sc.Required, names[j])
		if ri != rj {
			return ri
		}
		return names[i] < names[j]
	})
	return names
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// --- the example call ---

// exampleCall is an MCP tools/call request for the tool with a placeholder
// for every input, as indented JSON.
func exampleCall(name string, raw json.RawMessage) string {
	root := parseSchema(raw)
	var b bytes.Buffer
	b.WriteString("{\n  \"method\": \"tools/call\",\n  \"params\": {\n    \"name\": ")
	writeJSONString(&b, name)
	b.WriteString(",\n    \"arguments\": ")
	writeExample(&b, root, root.Defs, "    ", 0, "")
	b.WriteString("\n  }\n}")
	return b.String()
}

// maxExampleDepth stops nested objects in an example.
const maxExampleDepth = 2

func writeExample(b *bytes.Buffer, sc *jsonSchema, defs map[string]*jsonSchema, indent string, depth int, key string) {
	sc = sc.resolve(defs)
	if len(sc.Properties) > 0 && depth <= maxExampleDepth {
		names := orderedProps(sc)
		b.WriteString("{")
		for i, n := range names {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString("\n" + indent + "  ")
			writeJSONString(b, n)
			b.WriteString(": ")
			writeExample(b, sc.Properties[n], defs, indent+"  ", depth+1, n)
		}
		b.WriteString("\n" + indent + "}")
		return
	}
	writePlaceholder(b, sc, defs, indent, depth, key)
}

func writePlaceholder(b *bytes.Buffer, sc *jsonSchema, defs map[string]*jsonSchema, indent string, depth int, key string) {
	if len(sc.Enum) > 0 {
		v, _ := json.Marshal(sc.Enum[0])
		b.Write(v)
		return
	}
	t, _ := sc.Type.(string)
	if ts, ok := sc.Type.([]any); ok && len(ts) > 0 {
		t = fmt.Sprint(ts[0])
	}
	switch t {
	case "integer":
		b.WriteString("1")
	case "number":
		b.WriteString("1.5")
	case "boolean":
		b.WriteString("false")
	case "array":
		b.WriteString("[")
		if sc.Items != nil && depth <= maxExampleDepth {
			writeExample(b, sc.Items, defs, indent, depth+1, key)
		}
		b.WriteString("]")
	case "object":
		b.WriteString("{}")
	default:
		ph := key
		if ph == "" {
			ph = "text"
		}
		writeJSONString(b, "<"+ph+">")
	}
}

func writeJSONString(b *bytes.Buffer, s string) {
	enc := json.NewEncoder(b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	b.Truncate(b.Len() - 1) // Encode ends with a newline
}

// plainCount is "1 tool" or "12 tools".
func plainCount(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}
