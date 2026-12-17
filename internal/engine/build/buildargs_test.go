package build

import (
	"strings"
	"testing"
)

// Build args reach kaniko as separate arguments, after its own flags, and
// never through a shell.
func TestJobBuildArgs(t *testing.T) {
	r, err := Validate(Request{Repo: GiteaCloneBase + "/yard/site.git", Ref: strings.Repeat("a", 40), Image: "registry.registry.svc.cluster.local:5000/yard/site:v1",
		Internal: true, BuildArgs: []string{"API_URL=https://example.com/api; rm -rf /", "MODE=prod"}})
	if err != nil {
		t.Fatal(err)
	}
	k := Job(r, "build-x", false).Spec.Template.Spec.Containers[0]
	if len(k.Command) != 0 {
		t.Fatal("kaniko must run its own entrypoint, not a shell")
	}
	n := len(k.Args)
	if n < 2 || k.Args[n-2] != "--build-arg=API_URL=https://example.com/api; rm -rf /" || k.Args[n-1] != "--build-arg=MODE=prod" {
		t.Fatalf("args %q", k.Args)
	}
	if _, err := Validate(Request{Repo: GiteaCloneBase + "/yard/site.git", Ref: strings.Repeat("a", 40), Image: "registry.registry.svc.cluster.local:5000/yard/site:v1",
		Internal: true, BuildArgs: []string{"bad name=1"}}); err == nil {
		t.Fatal("a bad build arg name was taken")
	}
}
