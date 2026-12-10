package ingress

import (
	"maps"
	"slices"
	"testing"
)

func TestCovered(t *testing.T) {
	for _, c := range []struct {
		host, zone string
		want       bool
	}{
		{"blog.acme.example.com", "acme.example.com", true},
		{"acme.example.com", "acme.example.com", true},
		{"Blog.ACME.example.com.", "acme.example.com", true},
		{"a.blog.acme.example.com", "acme.example.com", false}, // two labels below
		{"blog.other.example.com", "acme.example.com", false},
		{"shop.example.test", "acme.example.com", false},
		{"xacme.example.com", "acme.example.com", false},
		{".acme.example.com", "acme.example.com", false},
		{"*.acme.example.com", "acme.example.com", false},
		{"blog.acme.example.com", "", false},
		{"", "acme.example.com", false},
	} {
		if got := Covered(c.host, c.zone); got != c.want {
			t.Errorf("Covered(%q, %q) = %v, want %v", c.host, c.zone, got, c.want)
		}
	}
}

// Off: exactly the annotations Hatchyard always wrote, and the TLS hosts
// are the one host.
func TestBuildWildcardOff(t *testing.T) {
	ing := Build(Spec{Name: "blog", Host: "blog.acme.example.com", Service: "blog", Port: 80, Class: "traefik"})
	want := map[string]string{
		"traefik.ingress.kubernetes.io/router.tls.certresolver": "letsencrypt",
		"traefik.ingress.kubernetes.io/router.entrypoints":      "websecure",
	}
	if !maps.Equal(ing.Annotations, want) {
		t.Fatalf("annotations = %v", ing.Annotations)
	}
	if len(ing.Spec.TLS) != 1 || !slices.Equal(ing.Spec.TLS[0].Hosts, []string{"blog.acme.example.com"}) || ing.Spec.TLS[0].SecretName != "" {
		t.Fatalf("tls = %+v", ing.Spec.TLS)
	}
}

// On: a host under the zone asks the DNS-01 resolver for the zone's one
// wildcard certificate; the TLS hosts are still the host it serves.
func TestBuildWildcardOn(t *testing.T) {
	for _, host := range []string{"blog.acme.example.com", "acme.example.com"} {
		ing := Build(Spec{Name: "blog", Host: host, Service: "blog", Port: 80, Class: "traefik", Wildcard: "acme.example.com"})
		want := map[string]string{
			"traefik.ingress.kubernetes.io/router.tls.certresolver":   "letsencrypt-dns",
			"traefik.ingress.kubernetes.io/router.entrypoints":        "websecure",
			"traefik.ingress.kubernetes.io/router.tls.domains.0.main": "acme.example.com",
			"traefik.ingress.kubernetes.io/router.tls.domains.0.sans": "*.acme.example.com",
		}
		if !maps.Equal(ing.Annotations, want) {
			t.Fatalf("%s: annotations = %v", host, ing.Annotations)
		}
		if len(ing.Spec.TLS) != 1 || !slices.Equal(ing.Spec.TLS[0].Hosts, []string{host}) {
			t.Fatalf("%s: tls = %+v", host, ing.Spec.TLS)
		}
	}
}

// On, but the host is an app's own domain or too deep for the wildcard:
// it keeps a certificate of its own over HTTP-01.
func TestBuildWildcardOnOutsideZone(t *testing.T) {
	for _, host := range []string{"shop.example.test", "a.blog.acme.example.com"} {
		ing := Build(Spec{Name: "x", Host: host, Service: "x", Port: 80, Class: "traefik", Wildcard: "acme.example.com"})
		if !maps.Equal(ing.Annotations, TLSAnnotations("", host)) {
			t.Fatalf("%s: annotations = %v", host, ing.Annotations)
		}
	}
}

func TestTLSAnnotationsMixedHosts(t *testing.T) {
	got := TLSAnnotations("acme.example.com", "blog.acme.example.com", "shop.example.test")
	if got["traefik.ingress.kubernetes.io/router.tls.certresolver"] != "letsencrypt" || len(got) != 2 {
		t.Fatalf("a mixed Ingress must keep per-host certificates: %v", got)
	}
	got = TLSAnnotations("acme.example.com", "blog.acme.example.com", "yard.acme.example.com")
	if got["traefik.ingress.kubernetes.io/router.tls.certresolver"] != "letsencrypt-dns" {
		t.Fatalf("hosts all in the zone: %v", got)
	}
}
