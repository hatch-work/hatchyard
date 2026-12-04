package bundles_test

import (
	"bytes"
	"io"
	"io/fs"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
)

// The argocd bundle fences ArgoCD's default project after every install and
// upgrade, and the demo's project allows one repository into one namespace.
func TestArgocdFencesTheDefaultProject(t *testing.T) {
	man, err := fs.ReadFile(bundlesfs.FS, "argocd/hatchyard.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(man), "afterHelm: [projects.yaml]") {
		t.Fatal("argocd does not apply projects.yaml after the chart")
	}
	raw, err := fs.ReadFile(bundlesfs.FS, "argocd/projects.yaml")
	if err != nil {
		t.Fatal(err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	seen := map[string]map[string]any{}
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if doc["kind"] != "AppProject" {
			t.Fatalf("not an AppProject: %v", doc["kind"])
		}
		seen[doc["metadata"].(map[string]any)["name"].(string)] = doc["spec"].(map[string]any)
	}
	def := seen["default"]
	for _, k := range []string{"sourceRepos", "destinations", "clusterResourceWhitelist"} {
		if l, ok := def[k].([]any); !ok || len(l) != 0 {
			t.Errorf("default project %s = %v, want an empty list", k, def[k])
		}
	}
	site := seen["yard-site"]
	dst, _ := site["destinations"].([]any)
	repos, _ := site["sourceRepos"].([]any)
	if len(dst) != 1 || dst[0].(map[string]any)["namespace"] != "site" || len(repos) != 1 || !strings.HasSuffix(repos[0].(string), "/yard/site.git") {
		t.Errorf("yard-site project %v", site)
	}
}
