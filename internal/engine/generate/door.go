package generate

// The front door of a private app, on k3s. Who may open it is the
// gateway's (model.AccessAllows, gateway/door.go); this is only how the
// k8s renderer routes a private app's requests through it:
//
//   - a Middleware hatchyard-door (forwardAuth) in the app's namespace
//     asks the gateway's /api/door/check, on the gateway's in-cluster
//     name, before every request. Traefik sets X-Forwarded-Host, -Uri,
//     -Method and -For itself (trustForwardHeader off) and sends only the
//     Accept and Cookie headers; the gateway's X-Hatchyard-User and
//     X-Hatchyard-Role go on to the app.
//   - a Middleware hatchyard-door-strip (the doorstrip plugin,
//     internal/cluster/doorstrip) then removes the door's cookies from the
//     request and drops any Set-Cookie the app sends for them.
//
// Both are named on every Ingress of the app, after the ipAllowList, in
// that order, set explicitly. The door's own pages (/.hatchyard/door/)
// are routed by the gateway's door Ingress, which carries neither.
//
// DoorRouting is the one engine-neutral seam: it says which middlewares a
// private app needs, and the renderer of each engine turns them into its
// own objects. A Docker edition's Caddy asks the same check with
// forward_auth.

import (
	"fmt"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// The door's Middlewares in a private app's namespace, and the plugin the
// strip one runs.
const (
	DoorAuthName  = "hatchyard-door"
	DoorStripName = "hatchyard-door-strip"
	// DoorStripPlugin is the strip plugin's name in Traefik's static
	// settings (internal/cluster/doorstrip.go).
	DoorStripPlugin = "doorstrip"
	// DoorCookiePrefix starts the name of every cookie of the door.
	DoorCookiePrefix = "__Host-hatchyard-door"
)

// DoorAuthHeaders are what the door passes on to a private app.
var DoorAuthHeaders = []string{"X-Hatchyard-User", "X-Hatchyard-Role"}

// DoorRouting is a private app's door on k3s: the Middlewares it needs in
// namespace ns and the names its Ingresses give them, in the order they
// must run. An app open to anyone needs none.
func DoorRouting(ns, app, access string) ([]Object, []string, error) {
	if access != model.AccessMembers {
		return nil, nil, nil
	}
	if ns == "" {
		return nil, nil, fmt.Errorf("door: no namespace")
	}
	labels := map[string]any{"app.kubernetes.io/managed-by": "hatchyard", LabelApp: labelValue(app)}
	headers := make([]any, 0, len(DoorAuthHeaders))
	for _, h := range DoorAuthHeaders {
		headers = append(headers, h)
	}
	auth := Object{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1",
		"kind":       "Middleware",
		"metadata":   map[string]any{"name": DoorAuthName, "namespace": ns, "labels": labels},
		"spec": map[string]any{"forwardAuth": map[string]any{
			"address":             model.DoorCheckURL,
			"trustForwardHeader":  false,
			"authRequestHeaders":  []any{"Accept", "Cookie"},
			"authResponseHeaders": headers,
		}},
	}}
	strip := Object{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1",
		"kind":       "Middleware",
		"metadata":   map[string]any{"name": DoorStripName, "namespace": ns, "labels": labels},
		"spec": map[string]any{"plugin": map[string]any{DoorStripPlugin: map[string]any{
			"cookiePrefix": DoorCookiePrefix,
		}}},
	}}
	return []Object{auth, strip}, []string{MiddlewareRef(ns, DoorAuthName), MiddlewareRef(ns, DoorStripName)}, nil
}

// Reach puts who can reach and open an app on a set of its objects: the
// allow list when mode is restricted (model.Restricted: "networks" with
// its list), the door when access is "members". An app reached only
// through the private network ("tunnel") is moved onto the tunnel entry
// point behind its workspace's tunnel allow list once tun is known
// (tunnel.go); until then it gets the allow list with nobody on it, so
// nobody reaches it on the public entry point.
// Their Middlewares go first in the first set (so they exist before any
// Ingress names them), and every Ingress of every set names them in this
// order: ipAllowList, forwardAuth, strip, then any it named before. sets
// is changed in place.
func Reach(ns, app, mode string, cidrs []string, access string, tun Tunnel, sets [][]Object) ([][]Object, error) {
	if len(sets) == 0 {
		return sets, nil
	}
	var objs []Object
	var refs []string
	tunnel := mode == model.AllowTunnel && tun.known()
	switch {
	case tunnel:
		mw, ref, err := TunnelAllowList(ns, app, tun)
		if err != nil {
			return nil, err
		}
		objs, refs = append(objs, mw), append(refs, ref)
	case model.Restricted(mode):
		if mode == model.AllowTunnel {
			cidrs = nil
		}
		mw, ref, err := AllowList(ns, app, cidrs)
		if err != nil {
			return nil, err
		}
		objs, refs = append(objs, mw), append(refs, ref)
	}
	door, doorRefs, err := DoorRouting(ns, app, access)
	if err != nil {
		return nil, err
	}
	objs, refs = append(objs, door...), append(refs, doorRefs...)
	if len(refs) == 0 {
		return sets, nil
	}
	for i := range sets {
		setMiddlewares(sets[i], refs)
		if tunnel {
			onTunnelEntryPoint(sets[i])
		}
	}
	sets[0] = append(objs, sets[0]...)
	return sets, nil
}

// setMiddlewares makes refs the first middlewares of every Ingress in
// objs, in that order, keeping any other middleware named there after
// them.
func setMiddlewares(objs []Object, refs []string) {
	for i := range objs {
		o := &objs[i]
		if o.GetKind() != "Ingress" {
			continue
		}
		ann := o.GetAnnotations()
		if ann == nil {
			ann = map[string]string{}
		}
		list := append([]string{}, refs...)
		for _, m := range strings.Split(ann[MiddlewaresAnnotation], ",") {
			if m = strings.TrimSpace(m); m != "" && !contains(refs, m) {
				list = append(list, m)
			}
		}
		ann[MiddlewaresAnnotation] = strings.Join(list, ",")
		o.SetAnnotations(ann)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
