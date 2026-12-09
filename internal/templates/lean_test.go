package templates_test

import (
	"strings"
	"testing"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// A server starts with no building blocks: none is installed up front. On
// such a server every shipped template that runs on building blocks plans
// all of them it needs, with what their bundles require, each before what
// needs it; an app-only setup plans none.
func TestPlanOnServerWithNoBlocks(t *testing.T) {
	bc, err := bundles.NewCatalog(bundlesfs.FS)
	if err != nil {
		t.Fatal(err)
	}
	requires := map[string][]string{}
	for _, n := range bc.Names() {
		m, _, err := bc.Get(n)
		if err != nil {
			t.Fatal(err)
		}
		requires[n] = m.Requires
	}
	all := shipped(t)
	if len(all) == 0 {
		t.Fatal("no shipped templates")
	}
	for name, tp := range all {
		p, err := tp.Plan(templates.PlanInput{Name: "acme", Domain: "acme.example.com", Available: bc.Names(), Requires: requires, Catalog: catalog(t)})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var blocks []string
		for _, s := range p.Steps {
			if s.Kind != templates.StepPlatform {
				continue
			}
			if s.Blocked != "" {
				t.Errorf("%s: %s is blocked: %s", name, s.Bundle, s.Blocked)
			}
			blocks = append(blocks, s.Bundle)
		}
		got := strings.Join(blocks, " ")
		switch {
		case tp.AppStack():
			if got != "" {
				t.Errorf("%s is app-only but plans building blocks: %s", name, got)
			}
		case len(tp.NeedsPlatform) > 0:
			if got != "gitea registry rollouts argocd jenkins" {
				t.Errorf("%s: building blocks %q, want gitea registry rollouts argocd jenkins", name, got)
			}
		}
	}
	for _, n := range []string{"marketing-kit", "ad-studio", "automation-hub", "private-ai-workspace"} {
		if all[n] == nil || !all[n].AppStack() {
			t.Errorf("%s is not a shipped app-only setup", n)
		}
	}
}
