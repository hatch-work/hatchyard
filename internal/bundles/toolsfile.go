package bundles

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"

	"gopkg.in/yaml.v3"
)

// RuleToolsFile is every rule a tools.yaml entry can break.
const RuleToolsFile = "tools-file"

// CustomTool is one hand-written tool from a bundle's tools.yaml: the name
// (snake_case, without the bundle prefix), what it does, its argument schema
// and the raw upstream the gateway's executor of that kind interprets.
type CustomTool struct {
	Name        string
	Description string
	InputSchema json.RawMessage
	Upstream    json.RawMessage
}

var toolNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// ParseTools reads a tools.yaml: a YAML list of {name, description,
// input_schema, upstream}. input_schema is optional and defaults to an object
// with no properties; upstream must be a mapping with a non-empty "kind".
// Errors are Violations with rule tools-file, one per broken entry, by line.
func ParseTools(file string, data []byte) ([]CustomTool, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, Violations{{File: file, Line: yamlLine(err), Rule: RuleYAML, Msg: "the file is not valid YAML: " + err.Error()}}
	}
	if root.Kind == 0 || len(root.Content) == 0 {
		return nil, nil
	}
	list := root.Content[0]
	if list.Kind != yaml.SequenceNode {
		return nil, Violations{{File: file, Line: list.Line, Rule: RuleToolsFile, Msg: "tools.yaml must be a list of tools (each with name, description, input_schema, upstream)"}}
	}
	var vs Violations
	var out []CustomTool
	seen := map[string]int{}
	for _, item := range list.Content {
		var entry struct {
			Name        string         `yaml:"name"`
			Description string         `yaml:"description"`
			InputSchema map[string]any `yaml:"input_schema"`
			Upstream    map[string]any `yaml:"upstream"`
		}
		bad := func(msg string) {
			vs = append(vs, Violation{File: file, Line: item.Line, Rule: RuleToolsFile, Msg: msg})
		}
		if item.Kind != yaml.MappingNode {
			bad("each tool must be a mapping with name, description, input_schema and upstream")
			continue
		}
		if err := item.Decode(&entry); err != nil {
			bad("the tool entry could not be read: " + err.Error())
			continue
		}
		if !toolNamePattern.MatchString(entry.Name) {
			bad(fmt.Sprintf("tool name %q must be snake_case: lower-case letters, digits and underscores, starting with a letter", entry.Name))
			continue
		}
		if line, dup := seen[entry.Name]; dup {
			bad(fmt.Sprintf("tool %q is listed twice (first on line %d)", entry.Name, line))
			continue
		}
		seen[entry.Name] = item.Line
		if entry.Description == "" {
			bad(fmt.Sprintf("tool %q has no description", entry.Name))
			continue
		}
		if entry.Upstream == nil {
			bad(fmt.Sprintf("tool %q has no upstream", entry.Name))
			continue
		}
		if kind, _ := entry.Upstream["kind"].(string); kind == "" {
			bad(fmt.Sprintf("tool %q: upstream needs a \"kind\" (http, openapi, ...)", entry.Name))
			continue
		}
		if entry.InputSchema == nil {
			entry.InputSchema = map[string]any{"type": "object"}
		}
		if t, _ := entry.InputSchema["type"].(string); t != "object" {
			bad(fmt.Sprintf("tool %q: input_schema must have type: object", entry.Name))
			continue
		}
		schema, err := json.Marshal(entry.InputSchema)
		if err != nil {
			bad(fmt.Sprintf("tool %q: input_schema could not be encoded: %v", entry.Name, err))
			continue
		}
		upstream, err := json.Marshal(entry.Upstream)
		if err != nil {
			bad(fmt.Sprintf("tool %q: upstream could not be encoded: %v", entry.Name, err))
			continue
		}
		out = append(out, CustomTool{Name: entry.Name, Description: entry.Description, InputSchema: schema, Upstream: upstream})
	}
	if len(vs) > 0 {
		sort.Slice(vs, func(i, j int) bool { return vs[i].Line < vs[j].Line })
		return nil, vs
	}
	return out, nil
}

// yamlLine pulls a line number out of a yaml.v3 error when it has one.
func yamlLine(err error) int {
	var line int
	fmt.Sscanf(err.Error(), "yaml: line %d:", &line)
	return line
}
