package templates_test

import (
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"

	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// A second release soon after the first must not wait on the quota. The
// namespace has room for two copies of a blue/green component (the live
// one and the next), so the Rollout may keep the previous version only
// briefly: with a ten-minute delay, a release within those minutes needed
// a third copy, was refused "exceeded quota" and stood still.
func TestBlueGreenReleaseFitsQuota(t *testing.T) {
	p, err := shipped(t)["website"].Plan(templates.PlanInput{Name: "acme", Domain: "acme.example", Installed: []string{"gitea", "registry", "jenkins", "argocd", "rollouts"}, Catalog: catalog(t)})
	if err != nil {
		t.Fatal(err)
	}
	var ns *templates.NamespaceStep
	var rollout string
	for _, s := range p.Steps {
		if s.Namespace != nil {
			ns = s.Namespace
		}
		if s.Repo != nil {
			rollout = s.Repo.Files["deploy/rollout.yaml"]
		}
	}
	if ns == nil || rollout == "" {
		t.Fatal("the plan has no namespace step or no deploy/rollout.yaml")
	}
	var ro struct {
		Spec struct {
			Replicas int `json:"replicas"`
			Strategy struct {
				BlueGreen struct {
					ScaleDownDelaySeconds       *int `json:"scaleDownDelaySeconds"`
					ScaleDownDelayRevisionLimit *int `json:"scaleDownDelayRevisionLimit"`
				} `json:"blueGreen"`
			} `json:"strategy"`
			Template struct {
				Spec struct {
					Containers []struct {
						Resources struct {
							Limits   map[string]string `json:"limits"`
							Requests map[string]string `json:"requests"`
						} `json:"resources"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(rollout), &ro); err != nil {
		t.Fatal(err)
	}
	bg := ro.Spec.Strategy.BlueGreen
	if bg.ScaleDownDelaySeconds == nil || *bg.ScaleDownDelaySeconds != recipes.ScaleDownDelaySeconds {
		t.Errorf("scaleDownDelaySeconds = %v, want %d", bg.ScaleDownDelaySeconds, recipes.ScaleDownDelaySeconds)
	}
	if bg.ScaleDownDelayRevisionLimit == nil || *bg.ScaleDownDelayRevisionLimit != 1 {
		t.Errorf("scaleDownDelayRevisionLimit = %v, want 1", bg.ScaleDownDelayRevisionLimit)
	}
	replicas := max(ro.Spec.Replicas, 1)
	if ns.QuotaPods != 2*replicas {
		t.Errorf("quota pods = %d, want %d: room for the live copy and the next", ns.QuotaPods, 2*replicas)
	}
	// Memory and CPU have room for both copies at their limits.
	if len(ro.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("containers: %d", len(ro.Spec.Template.Spec.Containers))
	}
	lim := ro.Spec.Template.Spec.Containers[0].Resources.Limits
	for _, c := range []struct{ name, quota string }{{"memory", ns.QuotaMemory}, {"cpu", ns.QuotaCPU}} {
		one := resource.MustParse(lim[c.name])
		need := resource.Quantity{}
		for range 2 * replicas {
			need.Add(one)
		}
		if q := resource.MustParse(c.quota); q.Cmp(need) < 0 {
			t.Errorf("quota %s = %s, below two copies at their limit (%s)", c.name, q.String(), need.String())
		}
	}
}
