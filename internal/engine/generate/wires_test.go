package generate_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/podsecurity"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// A wire of an app stack opens one port between two apps, each side its
// half, by the peer's namespace app id; no wire, no rule.
func TestWiresOpenOnePortBetweenTwoApps(t *testing.T) {
	giver := strings.Repeat("a", 32)
	taker := strings.Repeat("b", 32)
	res := resolve(t, shipped(t)["uptime-kuma"], recipes.Inputs{App: "status"})
	rules := func(app generate.App, dir string) []string {
		objs, err := generate.Generate(res, app)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range podsecurity.List(podsecurity.Nested(find(t, objs, "NetworkPolicy", ""), "spec", dir)) {
			b, _ := json.Marshal(r)
			out = append(out, string(b))
		}
		return out
	}
	closedIn, closedOut := rules(generate.App{}, "ingress"), rules(generate.App{}, "egress")
	for _, r := range append(closedIn, closedOut...) {
		if strings.Contains(r, generate.LabelAppID) {
			t.Fatalf("a rule for another app without a wire: %s", r)
		}
	}

	in := rules(generate.App{ReachedBy: []generate.Peer{{AppID: taker, Port: 3001}}}, "ingress")
	if len(in) != len(closedIn)+1 {
		t.Fatalf("%d ingress rules, want %d", len(in), len(closedIn)+1)
	}
	want := `{"from":[{"namespaceSelector":{"matchLabels":{"hatchyard.dev/app-id":"` + taker + `"}},"podSelector":{}}],"ports":[{"port":3001,"protocol":"TCP"}]}`
	if in[len(in)-1] != want {
		t.Fatalf("ingress rule\n got %s\nwant %s", in[len(in)-1], want)
	}

	out := rules(generate.App{Reach: []generate.Peer{{AppID: giver, Port: 8080}}}, "egress")
	if len(out) != len(closedOut)+1 {
		t.Fatalf("%d egress rules, want %d", len(out), len(closedOut)+1)
	}
	want = `{"ports":[{"port":8080,"protocol":"TCP"}],"to":[{"namespaceSelector":{"matchLabels":{"hatchyard.dev/app-id":"` + giver + `"}},"podSelector":{}}]}`
	if out[len(out)-1] != want {
		t.Fatalf("egress rule\n got %s\nwant %s", out[len(out)-1], want)
	}

	for _, bad := range []generate.App{
		{ReachedBy: []generate.Peer{{AppID: taker, Port: 9999}}}, // not the app's port
		{ReachedBy: []generate.Peer{{AppID: "not-an-id", Port: 3001}}},
		{Reach: []generate.Peer{{AppID: giver, Port: 0}}},
		{Reach: []generate.Peer{{AppID: giver + "\"", Port: 80}}},
	} {
		if _, err := generate.Generate(res, bad); err == nil {
			t.Errorf("%+v was accepted", bad)
		}
	}
}
