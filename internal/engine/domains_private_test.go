package engine

import (
	"context"
	"strings"
	"testing"
)

// While its setup is pending, an app's own domains get no Ingress either.
func TestPrivateAppGetsNoOwnDomain(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	app.ExtraHosts = []string{"status.acme.org"}
	h := newHarness(t, app)
	res, err := h.e.Run(context.Background(), request("add", app))
	if err != nil || len(res.Hosts) != 0 {
		t.Fatalf("run: %v hosts %v", err, res.Hosts)
	}
	for i := range h.c.applies {
		if hasKind(kinds(h, i), "Ingress") {
			t.Fatal("an Ingress was applied while the app is private")
		}
	}
	for k := range h.c.kept {
		if strings.HasPrefix(k, "Ingress/") {
			t.Fatalf("the prune keeps %s", k)
		}
	}
}
