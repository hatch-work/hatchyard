package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeBlocks is the agent's building block installer: it notes each call
// in the cluster's calls, so the order against the app's objects shows.
type fakeBlocks struct {
	c   *fakeCluster
	got []string
	err error
}

func (b *fakeBlocks) EnsureBlock(ctx context.Context, name string) (bool, error) {
	b.got = append(b.got, name)
	b.c.note("block " + name)
	return b.err == nil, b.err
}

// Umami upgrades blue/green, so its objects hold an Argo Rollout, which a
// cluster without Argo Rollouts refuses. Installing it on such a cluster
// installs Argo Rollouts first and waits for it, before anything of the
// app is applied, so the first try works.
func TestDeployInstallsRolloutsBeforeABlueGreenApp(t *testing.T) {
	app := sharedApp(t, "stats", "umami", "postgres")
	h := newHarness(t, app)
	b := &fakeBlocks{c: h.c}
	h.e.Blocks = b
	// Umami's first-run setup is not faked here, so the run ends there;
	// what matters is what came before it.
	_, _ = h.e.Run(context.Background(), request("add", app))
	if len(b.got) != 1 || b.got[0] != "rollouts" {
		t.Fatalf("blocks %v, want rollouts", b.got)
	}
	calls := strings.Join(h.c.calls, "\n")
	iBlock, iNS, iApp := strings.Index(calls, "block rollouts"), strings.Index(calls, "namespace app-stats"), strings.Index(calls, "apply app-stats")
	if iBlock < 0 || iNS < iBlock || iApp < iBlock {
		t.Fatalf("Argo Rollouts was not installed before the app:\n%s", calls)
	}
	rollout := false
	for _, k := range h.c.appliedIn("app-stats") {
		rollout = rollout || strings.HasPrefix(k, "Rollout/")
	}
	if !rollout {
		t.Fatal("umami was not applied as a Rollout; this test needs a blue/green app")
	}
	if !strings.Contains(h.logs.String(), "Installed Argo Rollouts first") {
		t.Errorf("logs do not say Argo Rollouts was installed first:\n%s", h.logs)
	}
}

// An app that upgrades by recreate runs on no building block.
func TestDeployRecreateAppInstallsNoBlock(t *testing.T) {
	app := sharedApp(t, "stats", "open-webui", "postgres")
	h := newHarness(t, app)
	b := &fakeBlocks{c: h.c}
	h.e.Blocks = b
	if _, err := h.e.Run(context.Background(), request("add", app)); err != nil {
		t.Fatalf("run: %v\nlogs:\n%s", err, h.logs)
	}
	for _, k := range h.c.appliedIn("app-stats") {
		if strings.HasPrefix(k, "Rollout/") {
			t.Skip("open-webui upgrades blue/green now; pick another recreate app")
		}
	}
	if len(b.got) != 0 {
		t.Fatalf("blocks %v for an app that recreates", b.got)
	}
}

// When Argo Rollouts cannot be installed, nothing of the app is applied and
// the reason says what it needed.
func TestDeployStopsWhenABlockFails(t *testing.T) {
	app := sharedApp(t, "stats", "umami", "postgres")
	h := newHarness(t, app)
	h.e.Blocks = &fakeBlocks{c: h.c, err: errors.New("the chart did not install")}
	_, err := h.e.Run(context.Background(), request("add", app))
	if err == nil || !strings.Contains(err.Error(), "needs Argo Rollouts on the server") || !strings.Contains(err.Error(), "the chart did not install") {
		t.Fatalf("err %v", err)
	}
	if len(h.c.applies) != 0 {
		t.Fatalf("applied %d times before Argo Rollouts was there", len(h.c.applies))
	}
}
