package podsecurity

import (
	"strings"
	"testing"
)

// RestrictedPod reads a workload's pod template, with its AppArmor
// annotations.
func TestRestrictedPod(t *testing.T) {
	doc := func(ann string) map[string]any {
		pod := strings.ReplaceAll(strings.TrimPrefix(goodPod, "\n"), "\n", "\n      ")
		return spec(t, "kind: Deployment\nspec:\n  template:\n    metadata:\n      annotations: {"+ann+"}\n    spec:\n      "+pod)
	}
	if got := RestrictedPod(doc(`container.apparmor.security.beta.kubernetes.io/web: runtime/default`)); len(got) != 0 {
		t.Fatalf("runtime/default: %v", got)
	}
	got := strings.Join(RestrictedPod(doc(`container.apparmor.security.beta.kubernetes.io/web: unconfined`)), "\n")
	if !strings.Contains(got, "container web's AppArmor annotation must be runtime/default, not unconfined") {
		t.Fatalf("unconfined: %q", got)
	}
	for _, kind := range []string{"ReplicaSet", "StatefulSet", "Rollout"} {
		d := doc("")
		d["kind"] = kind
		if PodSpec(d) == nil {
			t.Errorf("%s: no pod spec", kind)
		}
	}
	if RestrictedPod(map[string]any{"kind": "Service"}) != nil {
		t.Fatal("a Service has a pod")
	}
}
