package generate

// Who can reach an app, on k3s. The decision is the gateway's model
// (model.NormalizeAllow, model.AllowsAddr); this is only how the k8s
// renderer carries it out: one Traefik Middleware (traefik.io/v1alpha1,
// ipAllowList) in the app's namespace, named on every Ingress of the app
// through the router.middlewares annotation, so every address (the app's
// own and each domain of its own) refuses any other client with 403 before
// the request reaches the app.
//
// Traefik matches sourceRange against the address of the connection, not
// X-Forwarded-For (no ipStrategy is set), so a client cannot claim another
// address. That needs Traefik to see the client's real address: its
// Service keeps it with externalTrafficPolicy Local (internal/cluster).
//
// An app restricted with nothing listed must refuse everyone. Traefik does
// not build an ipAllowList with an empty sourceRange (and a router that
// names a middleware it cannot build is dropped, not closed), so the list
// is then one range no client can come from: the IPv6 discard prefix
// (RFC 6666), which is never a source on the internet.

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// AllowListName names the Middleware in an app's namespace.
const AllowListName = "hatchyard-allow"

// MiddlewaresAnnotation is the Ingress annotation that names a router's
// middlewares, comma-separated, each "<namespace>-<name>@kubernetescrd".
const MiddlewaresAnnotation = "traefik.ingress.kubernetes.io/router.middlewares"

// NobodyRange is the sourceRange of an app restricted with no networks
// listed: the IPv6 discard prefix, where no client comes from.
const NobodyRange = "100::/64"

// AllowList builds the Middleware that lets only the ranges in cidrs reach
// an app in namespace ns, and the name Ingresses give it. Each range must
// be what model.NormalizeAllow keeps; anything else, or a range of every
// address (/0), is refused here too, so a bad record never opens an app.
// No ranges builds the Middleware that refuses everyone.
func AllowList(ns, app string, cidrs []string) (Object, string, error) {
	if ns == "" {
		return Object{}, "", fmt.Errorf("allow list: no namespace")
	}
	ranges := make([]any, 0, len(cidrs))
	for _, c := range cidrs {
		p, err := netip.ParsePrefix(c)
		if err != nil || p.Bits() == 0 || p != p.Masked() || p.Addr().Zone() != "" || p.Addr().Is4In6() {
			return Object{}, "", fmt.Errorf("the network %q of %s is not a range Hatchyard keeps; save the app's networks again", c, app)
		}
		ranges = append(ranges, p.String())
	}
	if len(ranges) == 0 {
		ranges = append(ranges, NobodyRange)
	}
	o := Object{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1",
		"kind":       "Middleware",
		"metadata": map[string]any{
			"name":      AllowListName,
			"namespace": ns,
			"labels": map[string]any{
				"app.kubernetes.io/managed-by": "hatchyard",
				LabelApp:                       labelValue(app),
			},
		},
		"spec": map[string]any{
			"ipAllowList": map[string]any{"sourceRange": ranges},
		},
	}}
	return o, MiddlewareRef(ns, AllowListName), nil
}

// MiddlewareRef is how an Ingress in any namespace names the Middleware
// name in ns.
func MiddlewareRef(ns, name string) string { return ns + "-" + name + "@kubernetescrd" }

// AttachMiddleware adds ref to the router.middlewares annotation of every
// Ingress in objs, first, keeping any middleware already named there.
func AttachMiddleware(objs []Object, ref string) {
	for i := range objs {
		o := &objs[i]
		if o.GetKind() != "Ingress" {
			continue
		}
		ann := o.GetAnnotations()
		if ann == nil {
			ann = map[string]string{}
		}
		list := []string{ref}
		for _, m := range strings.Split(ann[MiddlewaresAnnotation], ",") {
			if m = strings.TrimSpace(m); m != "" && m != ref {
				list = append(list, m)
			}
		}
		ann[MiddlewaresAnnotation] = strings.Join(list, ",")
		o.SetAnnotations(ann)
	}
}

// Restrict puts the allow list on a set of an app's objects when mode is
// restricted (model.Restricted; "tunnel" lists nobody): the Middleware
// first in the first set (so it exists before any Ingress names it), and
// the annotation on every Ingress of every set. It does nothing for any
// other mode. sets is changed in place.
func Restrict(ns, app, mode string, cidrs []string, sets [][]Object) ([][]Object, error) {
	if !model.Restricted(mode) || len(sets) == 0 {
		return sets, nil
	}
	if mode == model.AllowTunnel {
		cidrs = nil
	}
	mw, ref, err := AllowList(ns, app, cidrs)
	if err != nil {
		return nil, err
	}
	for i := range sets {
		AttachMiddleware(sets[i], ref)
	}
	sets[0] = append([]Object{mw}, sets[0]...)
	return sets, nil
}
