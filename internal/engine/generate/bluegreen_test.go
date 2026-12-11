package generate_test

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/podsecurity"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// A second release soon after the first must fit the quota. The quota has
// room for two copies of each replica (the live version and the next), so
// the Rollout keeps the previous version only for requests in flight, and
// at most one of them: with a ten-minute delay, a release within those
// minutes needed a third copy, was refused "exceeded quota" and stood
// still with nothing said.
func TestBlueGreenReleaseFitsQuota(t *testing.T) {
	for _, replicas := range []int{1, 2} {
		res := resolve(t, shipped(t)["umami"], recipes.Inputs{App: "stats", Deps: map[string]map[string]recipes.Export{
			"db": resolve(t, shipped(t)["postgres"], recipes.Inputs{App: recipes.DependencyApp("stats", "db"), Namespace: "stats"}).Exports}})
		if res.Strategy != "bluegreen" {
			t.Fatalf("umami upgrades %s; the test needs a blue/green recipe", res.Strategy)
		}
		res.Replicas = replicas
		objs, err := generate.Generate(res, generate.App{})
		if err != nil {
			t.Fatal(err)
		}
		ro := find(t, objs, "Rollout", "stats")
		if got := podsecurity.Nested(ro, "spec", "strategy", "blueGreen", "scaleDownDelaySeconds"); got != int64(recipes.ScaleDownDelaySeconds) {
			t.Errorf("scaleDownDelaySeconds = %v, want %d", got, recipes.ScaleDownDelaySeconds)
		}
		if got := podsecurity.Nested(ro, "spec", "strategy", "blueGreen", "scaleDownDelayRevisionLimit"); got != int64(1) {
			t.Errorf("scaleDownDelayRevisionLimit = %v, want 1", got)
		}
		q := quotaOf(t, objs)
		if got := q.Spec.Hard[corev1.ResourcePods]; got.Value() != int64(2*replicas) {
			t.Errorf("%d replicas: quota pods = %s, want %d", replicas, got.String(), 2*replicas)
		}
		// CPU and memory have room for both copies at their limits.
		for name, size := range map[corev1.ResourceName]string{corev1.ResourceLimitsCPU: res.CPU, corev1.ResourceLimitsMemory: res.Memory,
			corev1.ResourceRequestsCPU: res.CPU, corev1.ResourceRequestsMemory: res.Memory} {
			one := resource.MustParse(size)
			need := resource.Quantity{}
			for range 2 * replicas {
				need.Add(one)
			}
			if got := q.Spec.Hard[name]; got.Cmp(need) < 0 {
				t.Errorf("%d replicas: quota %s = %s, below two copies (%s)", replicas, name, got.String(), need.String())
			}
		}
	}
}
