package repo

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"gopkg.in/yaml.v3"
)

var pinnedUses = regexp.MustCompile(`^[\w.-]+/[\w./-]+@[0-9a-f]{40}$`)

func workflowFiles(t *testing.T) []string {
	t.Helper()
	var files []string
	for _, pattern := range []string{"*.yml", "*.yaml"} {
		got, err := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", pattern))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, got...)
	}
	if len(files) == 0 {
		t.Fatal("no workflow files found in .github/workflows")
	}
	return files
}

func parse(t *testing.T, file string) *yaml.Node {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	if len(doc.Content) == 0 {
		t.Fatalf("%s: empty workflow", file)
	}
	return doc.Content[0]
}

// collectUses returns every value of a "uses" key anywhere in the tree.
func collectUses(n *yaml.Node, out *[]string) {
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Value == "uses" && v.Kind == yaml.ScalarNode {
				*out = append(*out, v.Value)
			}
			collectUses(v, out)
		}
		return
	}
	for _, c := range n.Content {
		collectUses(c, out)
	}
}

func TestWorkflowsPinActions(t *testing.T) {
	for _, file := range workflowFiles(t) {
		var uses []string
		collectUses(parse(t, file), &uses)
		for _, u := range uses {
			if len(u) >= 2 && u[:2] == "./" {
				continue
			}
			if !pinnedUses.MatchString(u) {
				t.Errorf("%s: action %q is not pinned to a full 40-character commit", file, u)
			}
		}
	}
}

func TestWorkflowsDeclarePermissions(t *testing.T) {
	for _, file := range workflowFiles(t) {
		root := parse(t, file)
		var perms *yaml.Node
		if root.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(root.Content); i += 2 {
				if root.Content[i].Value == "permissions" {
					perms = root.Content[i+1]
				}
			}
		}
		if perms == nil {
			t.Errorf("%s: no top-level permissions block", file)
			continue
		}
		if perms.Kind != yaml.MappingNode {
			t.Errorf("%s: top-level permissions must be a mapping, not a shorthand", file)
			continue
		}
		for i := 0; i+1 < len(perms.Content); i += 2 {
			k, v := perms.Content[i].Value, perms.Content[i+1].Value
			if k != "contents" || v != "read" {
				t.Errorf("%s: top-level permission %s: %s is not allowed; only contents: read (declare more on the job)", file, k, v)
			}
		}
	}
}
