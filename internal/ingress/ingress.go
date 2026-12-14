// Package ingress builds the Ingress every public Hatchyard host uses:
// https://<host>/ to one Service port, through Traefik's websecure entry
// point, with a Let's Encrypt certificate. Bundles (internal/bundles),
// templates and recipe apps (internal/engine/generate) share it, so a
// change to how hosts are published reaches all of them.
//
// By default each host gets a certificate of its own from the letsencrypt
// resolver, over HTTP-01. When the install has wildcard certificates on (a
// DNS provider for DNS-01, docs/install.md), a host directly under the
// stack's domain uses the letsencrypt-dns resolver instead and asks for
// the one certificate of <domain> and *.<domain>, which all such hosts
// share. A host outside the domain (an app's own domain) keeps HTTP-01.
package ingress

import (
	"strings"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
)

// Traefik's certificate resolvers (internal/cluster, TraefikACME).
const (
	// Resolver gets one certificate per host over HTTP-01.
	Resolver = "letsencrypt"
	// WildcardResolver gets wildcard certificates over DNS-01. Traefik has
	// it only when the install has a DNS provider.
	WildcardResolver = "letsencrypt-dns"
)

// EntrypointsAnnotation names the Traefik entry points an Ingress's router
// listens on. Every public host is on PublicEntryPoint; an app reached only
// through the private network is moved to the tunnel's entry point
// instead (internal/engine/generate), never both.
const (
	EntrypointsAnnotation = "traefik.ingress.kubernetes.io/router.entrypoints"
	PublicEntryPoint      = "websecure"
)

// Traefik's Ingress annotations.
const (
	annResolver    = "traefik.ingress.kubernetes.io/router.tls.certresolver"
	annEntrypoints = EntrypointsAnnotation
	annMain        = "traefik.ingress.kubernetes.io/router.tls.domains.0.main"
	annSANs        = "traefik.ingress.kubernetes.io/router.tls.domains.0.sans"
)

// Covered reports whether the wildcard certificate of zone (zone and
// *.zone) covers host: host is zone itself or exactly one label below it.
// An empty zone covers nothing.
func Covered(host, zone string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	zone = strings.ToLower(strings.TrimSuffix(zone, "."))
	if zone == "" || host == "" {
		return false
	}
	if host == zone {
		return true
	}
	label, ok := strings.CutSuffix(host, "."+zone)
	return ok && label != "" && !strings.ContainsAny(label, ".*")
}

// TLSAnnotations are the Traefik annotations for an Ingress serving hosts.
// With zone empty (wildcard certificates off) every host gets its own
// certificate from Resolver, as before wildcard certificates existed. With
// a zone that covers every one of hosts, Traefik gets the one certificate
// of zone and *.zone from WildcardResolver instead. When any host is
// outside the zone, it is the per-host certificate again, so that host
// still gets one.
//
// The Ingress's TLS hosts stay the hosts it serves either way: Hatchyard
// reads them as the names an Ingress takes (cluster.IngressHosts), and
// Traefik takes the certificate's names from these annotations.
func TLSAnnotations(zone string, hosts ...string) map[string]string {
	out := map[string]string{annEntrypoints: PublicEntryPoint, annResolver: Resolver}
	if zone == "" || len(hosts) == 0 {
		return out
	}
	for _, h := range hosts {
		if !Covered(h, zone) {
			return out
		}
	}
	zone = strings.ToLower(strings.TrimSuffix(zone, "."))
	out[annResolver] = WildcardResolver
	out[annMain] = zone
	out[annSANs] = "*." + zone
	return out
}

// Spec is one public host.
type Spec struct {
	Name      string
	Namespace string // empty lets Kube.Apply set it
	Labels    map[string]string
	Host      string
	Service   string
	Port      int32
	Class     string
	// Wildcard is the zone whose wildcard certificate serves Host: the
	// stack's domain when wildcard certificates are on, empty when off.
	Wildcard string
}

// Build returns the Ingress for s. The caller has checked the names, host
// and class already.
func Build(s Spec) *networkingv1.Ingress {
	ann := TLSAnnotations(s.Wildcard, s.Host)
	return &networkingv1.Ingress{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "Ingress"},
		ObjectMeta: metav1.ObjectMeta{Name: s.Name, Namespace: s.Namespace, Labels: s.Labels, Annotations: ann},
		Spec: networkingv1.IngressSpec{
			IngressClassName: ptr.To(s.Class),
			TLS:              []networkingv1.IngressTLS{{Hosts: []string{s.Host}}},
			Rules: []networkingv1.IngressRule{{
				Host: s.Host,
				IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
					Paths: []networkingv1.HTTPIngressPath{{
						Path:     "/",
						PathType: ptr.To(networkingv1.PathTypePrefix),
						Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
							Name: s.Service, Port: networkingv1.ServiceBackendPort{Number: s.Port},
						}},
					}},
				}},
			}},
		},
	}
}

// YAML writes the Ingress without the empty status and creationTimestamp
// fields the typed object carries.
func YAML(ing *networkingv1.Ingress) ([]byte, error) {
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(ing)
	if err != nil {
		return nil, err
	}
	delete(m, "status")
	if md, ok := m["metadata"].(map[string]any); ok {
		delete(md, "creationTimestamp")
	}
	return yaml.Marshal(m)
}
