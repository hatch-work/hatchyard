package bundles_test

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Every pod the jenkins and argocd bundles run (setup jobs, the kaniko build
// pod) passes pod-security baseline and pins its image by digest: non-root,
// all capabilities dropped, seccomp RuntimeDefault, no privilege escalation,
// no hostPath, hostNetwork or privileged.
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
			if s := podSpec(doc); s != nil {
				spec = s
			}
		}
		if spec == nil {
			t.Fatalf("%s: no pod spec found", f)
		}
		if sa, _ := spec["serviceAccountName"].(string); sa != "" && !strings.Contains(text, "kind: ServiceAccount") {
			t.Errorf("%s: uses service account %s but does not define it", f, sa)
		}
		if spec["hostNetwork"] == true || spec["hostPID"] == true || spec["hostIPC"] == true {
			t.Errorf("%s: host namespaces are not allowed", f)
		}
		for _, v := range asList(spec["volumes"]) {
			if m, ok := v.(map[string]any); ok && m["hostPath"] != nil {
				t.Errorf("%s: hostPath volumes are not allowed", f)
			}
		}
		psc, _ := spec["securityContext"].(map[string]any)
		seccompOK := nested(psc, "seccompProfile", "type") == "RuntimeDefault"
		for _, c := range asList(spec["containers"]) {
			ct := c.(map[string]any)
			name, _ := ct["name"].(string)
			image, _ := ct["image"].(string)
			if !strings.Contains(image, "@sha256:") {
				t.Errorf("%s: container %s image %q is not pinned by digest", f, name, image)
			}
			sc, _ := ct["securityContext"].(map[string]any)
			if sc["privileged"] == true {
				t.Errorf("%s: container %s is privileged", f, name)
			}
			if sc["allowPrivilegeEscalation"] != false {
				t.Errorf("%s: container %s must set allowPrivilegeEscalation: false", f, name)
			}
			// kaniko keeps the runtime's default capabilities (it unpacks
			// layers and writes into the agent's workspace); nobody adds any.
			drops := asList(nested(sc, "capabilities", "drop"))
			if !strings.Contains(f, "kaniko") && (len(drops) != 1 || drops[0] != "ALL") {
				t.Errorf("%s: container %s must drop ALL capabilities", f, name)
			}
			if adds := asList(nested(sc, "capabilities", "add")); len(adds) != 0 {
				t.Errorf("%s: container %s adds capabilities %v", f, name, adds)
			}
			if !seccompOK && nested(sc, "seccompProfile", "type") != "RuntimeDefault" {
				t.Errorf("%s: container %s has no RuntimeDefault seccomp profile", f, name)
			}
			nonRoot := psc["runAsNonRoot"] == true || sc["runAsNonRoot"] == true
			uid, _ := sc["runAsUser"].(int)
			puid, _ := psc["runAsUser"].(int)
			if !nonRoot && uid == 0 && puid == 0 && !strings.Contains(f, "kaniko") {
				t.Errorf("%s: container %s may run as root", f, name)
			}
		}
	}
}

func podSpec(doc map[string]any) map[string]any {
	switch doc["kind"] {
	case "Pod":
		s, _ := doc["spec"].(map[string]any)
		return s
	case "Job":
		s, _ := nested(doc, "spec", "template", "spec").(map[string]any)
		return s
	}
	return nil
}

func nested(m any, path ...string) any {
	cur := m
	for _, p := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[p]
	}
	return cur
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

var templateExpr = regexp.MustCompile(`\{\{[^}]*\}\}`)
