package client_test

import (
	"context"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

func TestClientHealthAndIncidents(t *testing.T) {
	c, _ := harness(t)
	ctx := context.Background()
	a, err := c.CreateApp(ctx, gateway.AppInput{Name: "status", Recipe: "uptime-kuma", Size: "small"})
	if err != nil {
		t.Fatal(err)
	}
	h, err := c.AppHealth(ctx, a.ID)
	if err != nil || h.State != model.HealthUnknown || h.UnknownUntil != nil {
		t.Fatalf("health of an app not running %+v %v", h, err)
	}
	if got, err := c.App(ctx, a.ID); err != nil || got.Health == nil || got.Health.State != model.HealthUnknown {
		t.Fatalf("app %+v %v", got.Health, err)
	}
	inc, err := c.Incidents(ctx, a.ID, true)
	if err != nil || len(inc) != 0 {
		t.Fatalf("incidents %+v %v", inc, err)
	}
	if inc, err := c.Incidents(ctx, "", false); err != nil || len(inc) != 0 {
		t.Fatalf("all incidents %+v %v", inc, err)
	}
}
