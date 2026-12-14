package generate

import (
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// Until the workspace's block is known, an app reached only through the
// private network is reachable by nobody on the public entrypoint: its allow list
// names only the range no client comes from, whatever its record lists
// (design §10, fail closed).
func TestTunnelAppIsNotRoutedPublicly(t *testing.T) {
	for _, cidrs := range [][]string{nil, {"203.0.113.0/24"}} {
		for name, run := range map[string]func() ([][]Object, error){
			"reach": func() ([][]Object, error) {
				return Reach("app-wiki", "wiki", model.AllowTunnel, cidrs, model.AccessAnyone, Tunnel{}, [][]Object{{doorIngress("web", "")}})
			},
			"restrict": func() ([][]Object, error) {
				return Restrict("app-wiki", "wiki", model.AllowTunnel, cidrs, [][]Object{{doorIngress("web", "")}})
			},
		} {
			sets, err := run()
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if len(sets[0]) != 2 || sets[0][0].GetName() != AllowListName {
				t.Fatalf("%s %v: no allow list: %v", name, cidrs, sets)
			}
			ip, _, _ := unstructuredMap(sets[0][0].Object, "spec", "ipAllowList")
			if got := toStrings(ip["sourceRange"]); len(got) != 1 || got[0] != NobodyRange {
				t.Fatalf("%s %v: sourceRange %v", name, cidrs, got)
			}
			if got := sets[0][1].GetAnnotations()[MiddlewaresAnnotation]; got != "app-wiki-hatchyard-allow@kubernetescrd" {
				t.Fatalf("%s: the Ingress does not name the allow list: %q", name, got)
			}
		}
	}
}
