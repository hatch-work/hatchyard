package bundles

import (
	"bytes"
	"fmt"

	"github.com/hatch-work/hatchyard/internal/ingress"
)

// hostIngresses builds one networking.k8s.io/v1 Ingress per hosts entry:
// <bundle>-<host> routes https://<host>.<domain>/ to the entry's service
// and port, with a Let's Encrypt certificate from Traefik, the same way the
// gateway is published. The Ingress itself comes from internal/ingress,
// shared with recipe apps. It gives nil when the bundle has no hosts. The
// domain and class must be checked already (config.ValidateDomain,
// ValidIngressClass). wildcard is the domain when wildcard certificates
// are on, so every host shares its one certificate; empty otherwise.
func hostIngresses(m *Manifest, domain, class, wildcard string) ([]byte, error) {
	var buf bytes.Buffer
	for i, h := range m.Hosts {
		if !ValidIngressClass(h.Name) {
			return nil, fmt.Errorf("%s has a host named %q; host names must be lowercase letters, digits and '-'. This is a bug in the %s bundle", m.Name, h.Name, m.Name)
		}
		if !ValidIngressClass(h.Service) {
			return nil, fmt.Errorf("%s routes %s to a service named %q, which is not a valid service name. This is a bug in the %s bundle", m.Name, h.Name, h.Service, m.Name)
		}
		host := h.Name + "." + domain
		b, err := ingress.YAML(ingress.Build(ingress.Spec{
			Name: m.Name + "-" + h.Name, Host: host, Service: h.Service, Port: int32(h.Port), Class: class, Wildcard: wildcard,
		}))
		if err != nil {
			return nil, fmt.Errorf("could not build the route for %s: %v", host, err)
		}
		if i > 0 {
			buf.WriteString("---\n")
		}
		buf.Write(b)
	}
	return buf.Bytes(), nil
}
