package bundles_test

import (
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
)

// Deploys are blue/green: argocd needs the rollouts bundle, which installs
// Argo Rollouts from a pinned chart, and the argocd tools include the
// promote and abort operations at the deploy scope.
func TestArgocdIsBlueGreen(t *testing.T) {
	c, err := bundles.NewCatalog(bundlesfs.FS)
	if err != nil {
		t.Fatal(err)
	}
	argo, _, err := c.Get("argocd")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(argo.Requires, "rollouts") {
		t.Errorf("argocd requires %v, want rollouts", argo.Requires)
	}
	for _, tool := range []string{"app_promote", "app_abort", "deploy_and_wait"} {
		if !slices.Contains(argo.Scopes["deploy"], tool) {
			t.Errorf("%s is not in the deploy scope", tool)
		}
	}
	ro, _, err := c.Get("rollouts")
	if err != nil {
		t.Fatal(err)
	}
	h := ro.Install.Helm
	if h == nil || h.Chart != "argo-rollouts" || !strings.HasPrefix(h.Repo, "https://") || !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(h.Version) {
		t.Fatalf("rollouts chart = %+v", h)
	}
	vals, err := fs.ReadFile(bundlesfs.FS, "rollouts/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		PodSecurityContext       map[string]any `yaml:"podSecurityContext"`
		ContainerSecurityContext map[string]any `yaml:"containerSecurityContext"`
	}
	if err := yaml.Unmarshal(vals, &v); err != nil {
		t.Fatal(err)
	}
	if v.PodSecurityContext["runAsNonRoot"] != true || v.ContainerSecurityContext["runAsNonRoot"] != true ||
		v.ContainerSecurityContext["allowPrivilegeEscalation"] != false || v.ContainerSecurityContext["readOnlyRootFilesystem"] != true {
		t.Errorf("the controller's security contexts are not set: %v %v", v.PodSecurityContext, v.ContainerSecurityContext)
	}
	if caps, _ := v.ContainerSecurityContext["capabilities"].(map[string]any); fmt.Sprint(caps["drop"]) != "[ALL]" {
		t.Errorf("capabilities = %v, want drop ALL", caps)
	}
	for _, sc := range []map[string]any{v.PodSecurityContext, v.ContainerSecurityContext} {
		if p, _ := sc["seccompProfile"].(map[string]any); p["type"] != "RuntimeDefault" {
			t.Errorf("seccompProfile = %v, want RuntimeDefault", sc["seccompProfile"])
		}
	}
	if !regexp.MustCompile(`tag: "v\d+\.\d+\.\d+@sha256:[0-9a-f]{64}"`).Match(vals) {
		t.Error("the controller image must be pinned by digest")
	}
	rbac, err := fs.ReadFile(bundlesfs.FS, "argocd/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rbac), "action/argoproj.io/Rollout/promote-full") || !strings.Contains(string(rbac), "action/argoproj.io/Rollout/abort") || strings.Contains(string(rbac), "Rollout/*") {
		t.Error("the hatchyard account must be allowed the Rollout actions")
	}
}
