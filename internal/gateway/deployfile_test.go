package gateway

import (
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

// A pod in deploy/ must meet pod security restricted, which the install's
// namespace enforces: one that does not is refused before anything is
// committed, with the setting it lacks. Hatchyard's own rollout passes.
func TestCheckDeployFilePodSecurity(t *testing.T) {
	const rollout = `apiVersion: argoproj.io/v1alpha1
kind: Rollout
metadata: { name: web }
spec:
  template:
    spec:
      securityContext: { runAsNonRoot: true, seccompProfile: { type: RuntimeDefault } }
      containers:
        - name: web
          image: registry.example.com/web:1
          securityContext:
            allowPrivilegeEscalation: false
            capabilities: { drop: [ALL] }
`
	if err := checkDeployFile("deploy/rollout.yaml", []byte(rollout)); err != nil {
		t.Fatalf("a restricted rollout: %v", err)
	}
	root := strings.Replace(rollout, "runAsNonRoot: true, ", "", 1)
	err := checkDeployFile("deploy/rollout.yaml", []byte(root))
	if err == nil || !strings.Contains(err.Error(), "deploy/rollout.yaml: in the Rollout web, container web must set securityContext.runAsNonRoot: true.") ||
		!strings.Contains(err.Error(), "Nothing was committed") {
		t.Fatalf("a root rollout: %v", err)
	}
	// Hatchyard's own deploy files pass, for every shipped template.
	all, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	ts, err := templates.LoadShipped(templatesfs.FS, all, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	for name, tm := range ts {
		for _, c := range tm.BuiltComponents() {
			if c.Expose != nil && c.Expose.Port == 0 {
				e := *c.Expose
				e.Port = templates.DefaultPort
				c.Expose = &e
			}
			files, err := templates.DeployFiles(tm, c, templates.DeployInput{Name: "acme", Namespace: "app-acme", Dir: "deploy", Image: "registry.example.com/acme"})
			if err != nil {
				t.Fatal(err)
			}
			for p, body := range files {
				if err := checkDeployFile(p, []byte(body)); err != nil {
					t.Errorf("%s %s: %v", name, p, err)
				}
			}
		}
	}
	// Outside deploy/, nothing is checked.
	if err := checkDeployFile("k8s/rollout.yaml", []byte(root)); err != nil {
		t.Fatal(err)
	}
}
