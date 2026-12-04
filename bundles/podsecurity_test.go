package bundles_test

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/podsecurity"
)

// engineBuildGolden is what internal/engine/build renders: the build Job
// and the scan Job.
const engineBuildGolden = "../internal/engine/build/testdata/kaniko-job.golden.yaml"

// kanikoCaps are the capabilities the engine's kaniko container adds back
// after dropping ALL.
var kanikoCaps = []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "SETUID", "SETGID"}

// Every pod the jenkins, argocd and registry bundles run (setup jobs, the
// registry, the kaniko build pods, and the engine's build and scan Jobs as
// their golden file renders them) passes pod-security baseline and pins its
// image by digest: non-root, all capabilities dropped, seccomp
// RuntimeDefault, no privilege escalation, no hostPath, hostNetwork or
// privileged. The rules live in internal/podsecurity, shared with the
// recipe generator's tests. Every pod spec in a file is checked.
func TestBundlePodsAreBaselineAndPinned(t *testing.T) {
	files := []string{
		"jenkins/setup.yaml", "argocd/setup.yaml", "jenkins/image/build/kaniko-pod.yaml",
		"registry/registry.yaml", "registry/setup.yaml", engineBuildGolden,
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		// Template expressions render to quoted strings; stand them in before parsing.
		text := templateExpr.ReplaceAllString(string(raw), `"rendered"`)
		var specs []map[string]any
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
				specs = append(specs, s)
			}
		}
		if len(specs) == 0 {
			t.Fatalf("%s: no pod spec found", f)
		}
		for _, spec := range specs {
			if sa, _ := spec["serviceAccountName"].(string); sa != "" && !strings.Contains(text, "kind: ServiceAccount") {
				t.Errorf("%s: uses service account %s but does not define it", f, sa)
			}
			// kaniko runs as root (it unpacks layers and changes owners).
			// The Jenkins pod keeps the runtime's default capabilities; the
			// engine's build Job drops ALL and adds back only kanikoCaps.
			kaniko := strings.Contains(f, "kaniko")
			o := podsecurity.Options{AllowRoot: kaniko, KeepDefaultCaps: kaniko && f != engineBuildGolden}
			if f == engineBuildGolden {
				o.AllowedAdds = kanikoCaps
			}
			for _, msg := range podsecurity.Check(spec, o) {
				t.Errorf("%s: %s", f, msg)
			}
		}
	}
}

var templateExpr = regexp.MustCompile(`\{\{[^}]*\}\}`)
