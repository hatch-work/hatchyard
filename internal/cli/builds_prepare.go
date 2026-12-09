package cli

import (
	"context"
	"fmt"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/engine/build"
)

// ensureGatewayAndBuilds installs or updates the gateway and, in domain
// mode, sets up the build namespace its build queue runs Jobs in: the
// egress policy with this server's own addresses, the Gitea policy and the
// quota. The gateway only reads these; it may not change them.
func ensureGatewayAndBuilds(ctx context.Context, k *cluster.Kube, o cluster.GatewayOpts) (string, bool, error) {
	key, created, err := cluster.EnsureGateway(ctx, k, o)
	if err != nil || o.IP != "" {
		return key, created, err
	}
	ips, err := build.NodeAddresses(ctx, k.Clientset())
	if err == nil {
		err = build.Prepare(ctx, k.Clientset(), ips)
	}
	if err != nil {
		return key, created, fmt.Errorf("the gateway is installed, but its build namespace could not be set up, so no build will start: %w", err)
	}
	return key, created, nil
}
