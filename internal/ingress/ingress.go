// Package ingress builds the Ingress every public Hatchyard host uses:
// https://<host>/ to one Service port, through Traefik's websecure entry
// point, with a Let's Encrypt certificate from the letsencrypt resolver.
// Bundles (internal/bundles) and recipe apps (internal/engine/generate)
// share it, so a change to how hosts are published reaches both.
package ingress

import (
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
)

// Annotations are the Traefik settings on every Ingress.
var Annotations = map[string]string{
	"traefik.ingress.kubernetes.io/router.tls.certresolver": "letsencrypt",
	"traefik.ingress.kubernetes.io/router.entrypoints":      "websecure",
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
}

// Build returns the Ingress for s. The caller has checked the names, host
// and class already.
func Build(s Spec) *networkingv1.Ingress {
	ann := make(map[string]string, len(Annotations))
	for k, v := range Annotations {
		ann[k] = v
	}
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
