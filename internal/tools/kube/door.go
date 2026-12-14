package kube

// The door Ingress (gateway.DoorCluster): one Ingress in the gateway's
// namespace that routes /.hatchyard/door/ on every private app's address
// to the gateway, with no middleware, above the app's own routes and the
// waker's. The cluster holds the same line as for the waker: the gateway's
// service account may write only this Ingress and the waker, and only
// with routes to the gateway (internal/cluster/gateway.go). The door
// paths of apps reached only through the private network are on a second
// Ingress, hatchyard-door-tunnel, on the tunnel entry point behind the
// workspace's tunnel allow list, never on this one.

import (
	"context"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

const (
	// DoorIngress is the door Ingress's name, in the waker's namespace.
	DoorIngress = "hatchyard-door"
	// DoorTunnelIngress routes the tunnel-only apps' door paths the same
	// way, on the tunnel entry point.
	DoorTunnelIngress = "hatchyard-door-tunnel"
	// doorPriority puts the door's routes above the waker's.
	doorPriority = "1000001"
)

var _ gateway.DoorCluster = Sleep{}

func doorPath() string { return gatewayIngressPath(DoorIngress) }

// DoorHosts lists the hosts the door Ingress routes; none when it is absent.
func (s Sleep) DoorHosts(ctx context.Context) ([]string, error) {
	return s.gatewayIngressHosts(ctx, doorPath())
}

// SetDoorHosts makes the door Ingress route exactly hosts' door paths to
// the gateway; with no hosts it is removed.
func (s Sleep) SetDoorHosts(ctx context.Context, hosts []string) error {
	if len(hosts) == 0 {
		return s.deleteGatewayIngress(ctx, doorPath())
	}
	body, err := DoorManifest(hosts, s.IngressClass, s.Wildcard)
	if err != nil {
		return err
	}
	return s.applyGatewayIngress(ctx, doorPath(), body)
}

// TunnelDoorHosts lists the hosts the door routes on the tunnel entry
// point and the workspace it routes them for; none when its Ingress is
// absent (tunnelIngressRoute).
func (s Sleep) TunnelDoorHosts(ctx context.Context) ([]string, string, error) {
	return s.tunnelIngressRoute(ctx, gatewayIngressPath(DoorTunnelIngress))
}

// SetTunnelDoorHosts makes the door's tunnel Ingress route exactly hosts'
// door paths, the tunnel-only apps', behind workspace's tunnel allow
// list; with no hosts it is removed.
func (s Sleep) SetTunnelDoorHosts(ctx context.Context, workspace string, hosts []string) error {
	path := gatewayIngressPath(DoorTunnelIngress)
	if len(hosts) == 0 {
		return s.deleteGatewayIngress(ctx, path)
	}
	body, err := DoorTunnelManifest(hosts, workspace, s.IngressClass, s.Wildcard)
	if err != nil {
		return err
	}
	return s.applyGatewayIngress(ctx, path, body)
}

// DoorManifest is the door Ingress for hosts, as JSON: one rule per host,
// /.hatchyard/door/ to the gateway's Service, HTTPS through the same
// certificate resolver as the apps' own Ingresses.
func DoorManifest(hosts []string, class, wildcard string) ([]byte, error) {
	return gatewayIngress(gatewayRoute{name: DoorIngress, what: "door", path: model.DoorPrefix, priority: doorPriority}, hosts, class, wildcard)
}

// DoorTunnelManifest is the door's Ingress for tunnel-only apps' hosts: as
// DoorManifest, on the tunnel entry point alone, behind workspace's
// tunnel allow list.
func DoorTunnelManifest(hosts []string, workspace, class, wildcard string) ([]byte, error) {
	return gatewayIngress(gatewayRoute{name: DoorTunnelIngress, what: "door", path: model.DoorPrefix, priority: doorPriority, workspace: workspace, tunnel: true}, hosts, class, wildcard)
}
