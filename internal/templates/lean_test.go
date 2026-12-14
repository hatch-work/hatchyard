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
// needs it; an app-only setup plans only what its apps run on (Argo
// Rollouts for an app that upgrades blue/green).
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
		// A template that builds the team's own Dockerfile plans with the
		// code an upload brings.
		ports, err := tp.CodePorts(templates.FileMap{"Dockerfile": []byte("FROM x\nEXPOSE 8080\n")}, nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		p, err := tp.Plan(templates.PlanInput{Name: "acme", Domain: "acme.example.com", Available: bc.Names(), Requires: requires, Catalog: catalog(t),
			Upload: tp.OwnDockerfile(), Ports: ports})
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
			// Only what its apps run on: Argo Rollouts when one of them
			// upgrades blue/green.
			want := ""
			for _, c := range tp.Components {
				if len(catalog(t)[c.Recipe].Blocks(catalog(t))) > 0 {
					want = "rollouts"
				}
			}
			if got != want {
				t.Errorf("%s is app-only and plans building blocks %q, want %q", name, got, want)
			}
		case len(tp.NeedsPlatform) > 0:
			if got != "gitea registry rollouts argocd" {
				t.Errorf("%s: building blocks %q, want gitea registry rollouts argocd", name, got)
			}
		}
	}
	for _, n := range []string{"marketing-kit", "ad-studio", "automation-hub", "private-ai-workspace"} {
		if all[n] == nil || !all[n].AppStack() {
			t.Errorf("%s is not a shipped app-only setup", n)
		}
	}
}
