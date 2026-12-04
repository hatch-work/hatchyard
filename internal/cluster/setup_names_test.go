package cluster

import (
	"testing"

	"github.com/hatch-work/hatchyard/internal/engine/generate"
)

// An app's NetworkPolicy lets the gateway reach a manual setup page by the
// gateway's namespace and pod label: they must be the ones installed here.
func TestSetupPolicyNamesTheGatewayPods(t *testing.T) {
	if generate.GatewayNamespace != gatewayNamespace || generate.GatewayPodName != gatewayLabels["app.kubernetes.io/name"] {
		t.Fatalf("generate has %s/%s, the gateway is %s/%s", generate.GatewayNamespace, generate.GatewayPodName, gatewayNamespace, gatewayLabels["app.kubernetes.io/name"])
	}
}
