package generate

// An app reached only through the private network (model.AllowTunnel), on
// k3s. Once the gateway knows the workspace's block (model.App
// TunnelWorkspace and TunnelBlock), every Ingress of the app is moved off
// the public entry point onto Traefik's tunnel entry point
// (netpeers.TunnelEntryPoint), never both, so no public router is left.
// Every one of them names, first, a copy of the workspace's tunnel allow
// list (netpeers.TunnelAllowListName) made in the app's own namespace:
// Traefik's cross-namespace references stay off, so an app's namespace
// could not name another's Middleware. On the tunnel entry point Traefik
// checks the PROXY header's client, the device's private address, so only
// the workspace's own devices get through; the door's middlewares follow.
//
// While the block is not known (the network was never set up, or the
// tunnel could not be read), Reach renders the app as before: on the
// public entry point, with an allow list nobody matches. A tunnel router
// is never rendered without the allow list.

import (
	"fmt"
	"net/netip"
	"regexp"

	"github.com/hatch-work/hatchyard/internal/ingress"
	"github.com/hatch-work/hatchyard/internal/netpeers"
)

// TunnelBlockBits is the size of a workspace's block: one /24
// (tunnel.WorkspaceBits; a test holds the two together).
const TunnelBlockBits = 24

// Tunnel is where an app reached only through the private network is
// routed: its workspace's key in the tunnel (the gateway's namespace) and
// the workspace's block, as the gateway gives them. Block empty means not
// known yet.
type Tunnel struct {
	Workspace string
	Block     string
}

// workspaceRe is a workspace key: a namespace name.
var workspaceRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// known reports whether the block is given at all. A workspace without a
// block is not known; a block without a workspace is refused.
func (t Tunnel) known() bool { return t.Block != "" }

// TunnelAllowList builds the copy of the workspace's tunnel allow list in
// an app's namespace ns, and the name its Ingresses give it. The block
// must be a masked IPv4 /TunnelBlockBits and the workspace a namespace
// name; anything else is refused, so a bad record never opens an app.
func TunnelAllowList(ns, app string, t Tunnel) (Object, string, error) {
	if ns == "" {
		return Object{}, "", fmt.Errorf("tunnel allow list: no namespace")
	}
	if !workspaceRe.MatchString(t.Workspace) {
		return Object{}, "", fmt.Errorf("%s was not changed: the private network gave a team name (%q) Hatchyard does not use, so its address range can't be trusted. The app stays as it was, and nobody outside the private network can reach it; Hatchyard tries again by itself within a few minutes", app, t.Workspace)
	}
	p, err := netip.ParsePrefix(t.Block)
	if err != nil || !p.Addr().Is4() || p.Bits() != TunnelBlockBits || p != p.Masked() {
		return Object{}, "", fmt.Errorf("%s was not changed: the private network's address range (%q) is not one Hatchyard gives a team, so it can't be trusted. The app stays as it was, and nobody outside the private network can reach it; Hatchyard tries again by itself within a few minutes", app, t.Block)
	}
	name := netpeers.TunnelAllowListName(t.Workspace)
	o := Object{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1",
		"kind":       "Middleware",
		"metadata": map[string]any{
			"name":      name,
			"namespace": ns,
			"labels": map[string]any{
				"app.kubernetes.io/managed-by": "hatchyard",
				LabelApp:                       labelValue(app),
			},
		},
		"spec": map[string]any{
			"ipAllowList": map[string]any{"sourceRange": []any{p.String()}},
		},
	}}
	return o, MiddlewareRef(ns, name), nil
}

// onTunnelEntryPoint puts every Ingress in objs on the tunnel entry point
// alone. Its TLS hosts and certificate annotations stay: the entry point
// serves TLS.
func onTunnelEntryPoint(objs []Object) {
	for i := range objs {
		o := &objs[i]
		if o.GetKind() != "Ingress" {
			continue
		}
		ann := o.GetAnnotations()
		if ann == nil {
			ann = map[string]string{}
		}
		ann[ingress.EntrypointsAnnotation] = netpeers.TunnelEntryPoint
		o.SetAnnotations(ann)
	}
}
