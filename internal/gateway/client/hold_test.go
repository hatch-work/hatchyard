package client_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// QueueHold sets and clears the workspace hold on a real gateway: the
// request comes back done, Install reports the hold, and while it is on
// a building block add is refused with reason workspace_held.
func TestClientQueueHold(t *testing.T) {
	c, g := harness(t)
	ctx := context.Background()
	r, err := c.QueueHold(ctx, gateway.HoldUnpaid, "console:billing")
	if err != nil {
		t.Fatal(err)
	}
	if r.Kind != "policy" || r.State != "done" || r.Set[gateway.PolicyHold] != gateway.HoldUnpaid || r.RequestedBy != "console:billing" || r.FinishedAt.IsZero() {
		t.Fatalf("request %+v", r)
	}
	info, err := c.Install(ctx)
	if err != nil || info.Hold != gateway.HoldUnpaid || g.Hold() != gateway.HoldUnpaid {
		t.Fatalf("%+v, %v", info, err)
	}
	_, err = c.QueueInstall(ctx, gateway.InstallInput{Action: "add", Bundle: "gitea"})
	if !errors.Is(err, client.ErrConflict) || client.Reason(err) != gateway.ReasonWorkspaceHeld || !strings.Contains(err.Error(), gateway.HoldText(gateway.HoldUnpaid)) {
		t.Fatalf("add while held: %v %q", err, client.Reason(err))
	}
	if _, err := c.QueueHold(ctx, "late", "console:billing"); err == nil || !strings.Contains(err.Error(), "hold must be unpaid, ended") {
		t.Fatalf("bad reason: %v", err)
	}
	if _, err := c.QueueHold(ctx, "", "console:billing"); err != nil {
		t.Fatal(err)
	}
	if info, err := c.Install(ctx); err != nil || info.Hold != "" {
		t.Fatalf("%+v, %v", info, err)
	}
	if _, err := c.QueueInstall(ctx, gateway.InstallInput{Action: "add", Bundle: "gitea"}); err != nil {
		t.Fatalf("add after the hold: %v", err)
	}
}
