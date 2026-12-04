package generate_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/podsecurity"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// While a manual setup waits, the gateway's pod (and only it) may reach
// the one setup port; without SetupPort there is no such rule.
func TestSetupPortOpensOnlyTheGatewayToOnePort(t *testing.T) {
	res := resolve(t, shipped(t)["uptime-kuma"], recipes.Inputs{App: "status"})
	ingress := func(app generate.App) []any {
		objs, err := generate.Generate(res, app)
		if err != nil {
			t.Fatal(err)
		}
		return podsecurity.List(podsecurity.Nested(find(t, objs, "NetworkPolicy", ""), "spec", "ingress"))
	}
	closed := ingress(generate.App{})
	for _, rule := range closed {
		b, _ := json.Marshal(rule)
		if strings.Contains(string(b), "hatchyard-gateway") {
			t.Fatalf("the gateway may reach the app without a setup: %s", b)
		}
	}
	open := ingress(generate.App{SetupPort: 3001})
	if len(open) != len(closed)+1 {
		t.Fatalf("%d rules, want %d", len(open), len(closed)+1)
	}
	b, _ := json.Marshal(open[len(open)-1])
	want := `{"from":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"hatchyard"}},"podSelector":{"matchLabels":{"app.kubernetes.io/name":"hatchyard-gateway"}}}],"ports":[{"port":3001,"protocol":"TCP"}]}`
	if string(b) != want {
		t.Fatalf("setup rule\n got %s\nwant %s", b, want)
	}
	if _, err := generate.Generate(res, generate.App{SetupPort: 70000}); err == nil {
		t.Error("a port past 65535 was accepted")
	}
}
