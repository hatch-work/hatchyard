package console

import "testing"

// TestNetworkMinimumNotBelowActing: the private network's routes come with
// acting (network changes act), so the network's first release is never
// older than acting's. Both must be releases.
func TestNetworkMinimumNotBelowActing(t *testing.T) {
	for _, v := range []string{minNetworkGatewayVersion, minActingGatewayVersion} {
		if _, _, ok := parseRelease(v); !ok {
			t.Fatalf("%q is not a release", v)
		}
	}
	if !versionAtLeast(minNetworkGatewayVersion, minActingGatewayVersion) {
		t.Fatalf("minNetworkGatewayVersion %s is older than minActingGatewayVersion %s", minNetworkGatewayVersion, minActingGatewayVersion)
	}
}
