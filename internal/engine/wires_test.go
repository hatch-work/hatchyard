package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

func TestAppIDLabelIsTheClusters(t *testing.T) {
	if generate.LabelAppID != cluster.AppIDLabel {
		t.Fatalf("generate.LabelAppID %q, cluster.AppIDLabel %q", generate.LabelAppID, cluster.AppIDLabel)
	}
}

// The app's wires and the apps that take values from it reach its
// NetworkPolicy: one rule per peer and port, on the app itself only.
func TestDeployOpensTheWiresPorts(t *testing.T) {
	giver, taker := strings.Repeat("a", 32), strings.Repeat("b", 32)
	app := testApp(t, "chat", "open-webui")
	app.Wires = []gateway.AppWire{
		{To: "openai.key", From: giver, Value: "api_token", Port: 3001},
		{To: "config.openai_base_url", From: giver, Value: "url", Port: 3001},
	}
	app.ReachedBy = []gateway.AppPeer{{App: taker, Port: 8080}}
	h := newHarness(t, app)
	h.g.secrets.Outputs = setUp("chat")
	if _, err := h.e.Run(context.Background(), request("upgrade", app)); err != nil {
		t.Fatalf("run: %v\nlogs:\n%s", err, h.logs)
	}
	var policies []string
	for _, a := range h.c.applies {
		for _, d := range a.docs {
			if d["kind"] == "NetworkPolicy" {
				policies = append(policies, d["metadata"].(map[string]any)["name"].(string)+": "+toString(d))
			}
		}
	}
	var mine, dep bool
	for _, p := range policies {
		switch {
		case strings.HasPrefix(p, "chat: "):
			mine = true
			if strings.Count(p, giver) != 1 || strings.Count(p, taker) != 1 {
				t.Fatalf("the app's policy: %s", p)
			}
		case strings.Contains(p, giver) || strings.Contains(p, taker):
			t.Fatalf("a dependency may reach another app: %s", p)
		default:
			dep = true
		}
	}
	if !mine || !dep {
		t.Fatalf("policies %v", policies)
	}
}
