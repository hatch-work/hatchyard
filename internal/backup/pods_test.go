package backup

import (
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"

	"github.com/hatch-work/hatchyard/internal/backup/iopod"
)

// The I/O pod is exactly the size app quotas keep room for, with every
// resource set, so the namespace's LimitRange defaults (1Gi ephemeral
// storage) never make it bigger than the room.
func TestIOPodIsTheSizeQuotasKeepRoomFor(t *testing.T) {
	for _, write := range []bool{false, true} {
		p := ioPod("app-kuma", 0, []mount{{claim: "data", dir: "data"}}, write)
		if got := p.Spec.Containers[0].Resources; !equality.Semantic.DeepEqual(got, iopod.Resources()) {
			t.Errorf("write=%v: the I/O pod asks for %v, but quotas keep room for %v", write, got, iopod.Resources())
		}
	}
}

// Argo Rollouts is on every stack and its chart gives it cluster-wide
// rights it cannot do without; it is trusted, and nothing else is added.
func TestTrustedNamespaces(t *testing.T) {
	want := []string{"kube-system", "kube-public", "kube-node-lease", "hatchyard", "argocd", "rollouts", Namespace}
	if !slices.Equal(TrustedNamespaces, want) {
		t.Errorf("TrustedNamespaces = %v, want %v; a change here is a security review", TrustedNamespaces, want)
	}
}
