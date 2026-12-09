package console

import (
	"reflect"
	"testing"

	"github.com/hatch-work/hatchyard/internal/builds"
)

// The console keeps its own copy of the build queue's tool definitions, so
// it does not link the gateway's Kubernetes client. The copy must match the
// gateway's own: names, descriptions, inputs and scopes.
func TestBuildsBundleMatchesTheGateway(t *testing.T) {
	want := (*builds.Service)(nil).Bundle()
	got := buildsBundle()
	if got.Name != want.Name || !reflect.DeepEqual(got.Scopes, want.Scopes) || len(got.Tools) != len(want.Tools) {
		t.Fatalf("builds bundle: got %s %v (%d tools), want %s %v (%d tools)", got.Name, got.Scopes, len(got.Tools), want.Name, want.Scopes, len(want.Tools))
	}
	for i := range want.Tools {
		g, w := got.Tools[i], want.Tools[i]
		if g.Name != w.Name || g.Description != w.Description || string(g.InputSchema) != string(w.InputSchema) {
			t.Errorf("tool %d: got %s %q %s\nwant %s %q %s", i, g.Name, g.Description, g.InputSchema, w.Name, w.Description, w.InputSchema)
		}
	}
}
