package client_test

import (
	"context"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

func TestClientProblems(t *testing.T) {
	c, g := harness(t)
	ctx := context.Background()
	ps, err := c.Problems(ctx)
	if err != nil || len(ps) != 0 {
		t.Fatalf("no problems yet: %v %v", ps, err)
	}
	g.NoteBuildEnd(model.Build{ID: 7, Repo: "yard/site", State: model.BuildFailed, Message: "the build ran longer than 20m0s"}, true)
	g.HealthTick(ctx)
	ps, err = c.Problems(ctx)
	if err != nil || len(ps) != 1 {
		t.Fatalf("problems %v %v", ps, err)
	}
	p := ps[0]
	if p.Kind != model.ProblemBuildPlatform || p.Install != g.InstallID() || p.ClearedAt != nil || p.ID == "" {
		t.Fatalf("problem %+v", p)
	}
}
