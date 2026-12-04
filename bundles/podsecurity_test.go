package bundles_test

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/podsecurity"
)

// Every pod the jenkins and argocd bundles run (setup jobs, the kaniko build
// pod) passes pod-security baseline and pins its image by digest: non-root,
// all capabilities dropped, seccomp RuntimeDefault, no privilege escalation,
// no hostPath, hostNetwork or privileged. The rules live in
// internal/podsecurity, shared with the recipe generator's tests.
func TestBundlePodsAreBaselineAndPinned(t *testing.T) {
	files := []string{"jenkins/setup.yaml", "argocd/setup.yaml", "jenkins/image/build/kaniko-pod.yaml"}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		// Template expressions render to quoted strings; stand them in before parsing.
		text := templateExpr.ReplaceAllString(string(raw), `"rendered"`)
		var spec map[string]any
		dec := yaml.NewDecoder(strings.NewReader(text))
		for {
			var doc map[string]any
			if err := dec.Decode(&doc); err != nil {
				if err.Error() == "EOF" {
					break
				}
				t.Fatalf("%s: %v", f, err)
			}
			if s := podsecurity.PodSpec(doc); s != nil {
				spec = s
			}
		}
		if spec == nil {
			t.Fatalf("%s: no pod spec found", f)
		}
		if sa, _ := spec["serviceAccountName"].(string); sa != "" && !strings.Contains(text, "kind: ServiceAccount") {
			t.Errorf("%s: uses service account %s but does not define it", f, sa)
		}
		// kaniko keeps the runtime's default capabilities and runs as root
		// (it unpacks layers and writes into the agent's workspace); nobody
		// adds any capability.
		kaniko := strings.Contains(f, "kaniko")
		for _, msg := range podsecurity.Check(spec, podsecurity.Options{AllowRoot: kaniko, KeepDefaultCaps: kaniko}) {
			t.Errorf("%s: %s", f, msg)
		}
	}
}

var templateExpr = regexp.MustCompile(`\{\{[^}]*\}\}`)
