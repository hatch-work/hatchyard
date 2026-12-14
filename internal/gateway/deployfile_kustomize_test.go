package gateway

import (
	"strings"
	"testing"
)

// A document that cannot be checked is refused, and so is a kustomization
// whose output Hatchyard cannot check: a patch on a pod's settings, a file
// that is not deploy/'s own YAML or JSON, or a field that makes objects
// from elsewhere.
func TestCheckDeployFileRefusesWhatItCannotCheck(t *testing.T) {
	const kz = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n"
	cases := []struct {
		name, path, body, want string
	}{
		{"a list that is not a patch", "deploy/x.yaml", "- just\n- a list\n", "not a JSON patch"},
		{"a scalar document", "deploy/x.yaml", "hello\n", "not a Kubernetes object"},
		{"a JSON patch on a pod", "deploy/p.yaml", "- op: replace\n  path: /spec/template/spec/securityContext\n  value: {}\n", "changes /spec/template/spec/securityContext"},
		{"an inline patch on a pod", "deploy/kustomization.yaml", kz + "resources: [rollout.yaml]\npatches:\n  - patch: |\n      kind: Rollout\n      spec: { template: { spec: { securityContext: {} } } }\n", "inline patch in the kustomization's patches changes a pod's settings"},
		{"a patch from a script", "deploy/kustomization.yaml", kz + "patches:\n  - path: patch.sh\n", "names patch.sh"},
		{"a resource from elsewhere", "deploy/kustomization.yaml", kz + "resources: [../other]\n", "names ../other"},
		{"a remote resource", "deploy/kustomization.yaml", kz + "resources: [https://example.com/x.yaml]\n", "names https://example.com/x.yaml"},
		{"a helm chart", "deploy/kustomization.yaml", kz + "helmCharts: [{ name: x }]\n", "uses helmCharts"},
		{"a generator", "deploy/kustomization.yaml", kz + "generators: [gen.yaml]\n", "uses generators"},
		{"an AppArmor annotation", "deploy/rollout.yaml", "apiVersion: argoproj.io/v1alpha1\nkind: Rollout\nmetadata: { name: web }\nspec:\n  template:\n    metadata: { annotations: { container.apparmor.security.beta.kubernetes.io/web: unconfined } }\n    spec:\n      securityContext: { runAsNonRoot: true, seccompProfile: { type: RuntimeDefault } }\n      containers: [{ name: web, image: x, securityContext: { allowPrivilegeEscalation: false, capabilities: { drop: [ALL] } } }]\n", "AppArmor annotation must be runtime/default"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := checkDeployFile(c.path, []byte(c.body))
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "othing was committed") {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
	// A patch on a Service's ports, from deploy/'s own file, is fine.
	ok := kz + "resources: [rollout.yaml, service.yaml]\npatches:\n  - path: service-patch.yaml\n  - patch: |\n      kind: Service\n      metadata: { name: web }\n      spec: { ports: [{ port: 80 }] }\n"
	if err := checkDeployFile("deploy/kustomization.yaml", []byte(ok)); err != nil {
		t.Fatal(err)
	}
}
