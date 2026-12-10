package cluster

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
)

// The gateway reads the policy only when it starts, so its pods carry the
// policy's digest: a changed policy changes the pod template (and the
// gateway restarts); the same policy leaves it as it was.
func TestGatewayPodTemplateFollowsThePolicy(t *testing.T) {
	sum := func(policy string) string {
		o := testGatewayOpts()
		o.Policy = []byte(policy)
		docs, _ := gatewayDocs(t, o)
		var dep appsv1.Deployment
		decodeDoc(t, docs, "Deployment/hatchyard-gateway", &dep)
		return dep.Spec.Template.Annotations[gatewayPolicyAnnotation]
	}
	a := sum("audit:\n    retain_days: 90\n")
	if len(a) != 64 {
		t.Fatalf("policy digest %q", a)
	}
	if b := sum("audit:\n    retain_days: 90\n"); b != a {
		t.Fatalf("the same policy gave %q and %q", a, b)
	}
	if c := sum("audit:\n    retain_days: 7\n"); c == a {
		t.Fatal("a changed policy left the pod template as it was")
	}
}
