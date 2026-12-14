package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// The box's command line (AsOperator) says it is the operator on every
// route that takes acting, and on no other; a client without it says
// nothing.
func TestAsOperatorSendsActingOnActingRoutes(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Method+" "+r.URL.Path] = r.Header.Get(gateway.ActingHeader)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	ctx := context.Background()
	c := New(srv.URL, "k", AsOperator())
	_, _ = c.QueueInstall(ctx, gateway.InstallInput{Kind: "recipe", Action: "add", App: "a1"})
	_ = c.SetAppSleep(ctx, "a1", "never")
	_, _ = c.ListApps(ctx)
	plain := New(srv.URL, "k")
	_ = plain.DeleteApp(ctx, "a2")
	mu.Lock()
	defer mu.Unlock()
	for route, want := range map[string]string{
		"POST /api/installs":  `{"operator":true}`,
		"PATCH /api/apps/a1":  `{"operator":true}`,
		"GET /api/apps":       "",
		"DELETE /api/apps/a2": "",
	} {
		if got, ok := seen[route]; !ok || got != want {
			t.Fatalf("%s: acting %q (called %v), want %q", route, got, ok, want)
		}
	}
}

// The private network's changes take acting; its read does not.
func TestNetworkActingRoutes(t *testing.T) {
	for _, r := range []struct {
		method, path string
		acting       bool
	}{
		{"GET", "/api/network", false},
		{"PUT", "/api/network", true},
		{"POST", "/api/network/connectors", true},
		{"DELETE", "/api/network/connectors/c1", true},
		{"POST", "/api/network/people", true},
		{"DELETE", "/api/network/people/p1", true},
		{"DELETE", "/api/network/people?member=7", true},
		{"PUT", "/api/network/office-targets/c1/192.0.2.10:5432", true},
		{"GET", "/api/network/people", false},
	} {
		if got := actingRoute(r.method, r.path); got != r.acting {
			t.Errorf("%s %s: acting route %v, want %v", r.method, r.path, got, r.acting)
		}
	}
}
