package bundles

import (
	"bytes"
	"fmt"

	"gopkg.in/yaml.v3"
)

// The Ingress the installer makes for each hosts entry, as typed structs so
// no value is spliced into YAML text.
type ingress struct {
	APIVersion string          `yaml:"apiVersion"`
	Kind       string          `yaml:"kind"`
	Metadata   ingressMetadata `yaml:"metadata"`
	Spec       ingressSpec     `yaml:"spec"`
}

type ingressMetadata struct {
	Name        string            `yaml:"name"`
	Annotations map[string]string `yaml:"annotations"`
}

type ingressSpec struct {
	IngressClassName string        `yaml:"ingressClassName"`
	TLS              []ingressTLS  `yaml:"tls"`
	Rules            []ingressRule `yaml:"rules"`
}

type ingressTLS struct {
	Hosts []string `yaml:"hosts"`
}

type ingressRule struct {
	Host string `yaml:"host"`
	HTTP struct {
		Paths []ingressPath `yaml:"paths"`
	} `yaml:"http"`
}

type ingressPath struct {
	Path     string `yaml:"path"`
	PathType string `yaml:"pathType"`
	Backend  struct {
		Service struct {
			Name string `yaml:"name"`
			Port struct {
				Number int `yaml:"number"`
			} `yaml:"port"`
		} `yaml:"service"`
	} `yaml:"backend"`
}

// hostIngresses builds one networking.k8s.io/v1 Ingress per hosts entry:
// <bundle>-<host> routes https://<host>.<domain>/ to the entry's service
// and port, with a Let's Encrypt certificate from Traefik, the same way the
// gateway is published. It gives nil when the bundle has no hosts. The
// domain and class must be checked already (config.ValidateDomain,
// ValidIngressClass).
func hostIngresses(m *Manifest, domain, class string) ([]byte, error) {
	var buf bytes.Buffer
	for i, h := range m.Hosts {
		if !ValidIngressClass(h.Name) {
			return nil, fmt.Errorf("%s has a host named %q; host names must be lowercase letters, digits and '-'. This is a bug in the %s bundle", m.Name, h.Name, m.Name)
		}
		if !ValidIngressClass(h.Service) {
			return nil, fmt.Errorf("%s routes %s to a service named %q, which is not a valid service name. This is a bug in the %s bundle", m.Name, h.Name, h.Service, m.Name)
		}
		host := h.Name + "." + domain
		ing := ingress{
			APIVersion: "networking.k8s.io/v1",
			Kind:       "Ingress",
			Metadata: ingressMetadata{
				Name: m.Name + "-" + h.Name,
				Annotations: map[string]string{
					"traefik.ingress.kubernetes.io/router.tls.certresolver": "letsencrypt",
					"traefik.ingress.kubernetes.io/router.entrypoints":      "websecure",
				},
			},
			Spec: ingressSpec{
				IngressClassName: class,
				TLS:              []ingressTLS{{Hosts: []string{host}}},
			},
		}
		p := ingressPath{Path: "/", PathType: "Prefix"}
		p.Backend.Service.Name = h.Service
		p.Backend.Service.Port.Number = h.Port
		r := ingressRule{Host: host}
		r.HTTP.Paths = []ingressPath{p}
		ing.Spec.Rules = []ingressRule{r}
		b, err := yaml.Marshal(ing)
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
