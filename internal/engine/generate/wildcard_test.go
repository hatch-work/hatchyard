package generate_test

import (
	"testing"

	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// ingressesOf returns each Ingress's annotations and TLS hosts, by name.
func ingressesOf(t *testing.T, objs []generate.Object) map[string]struct {
	ann   map[string]string
	hosts []string
} {
	t.Helper()
	out := map[string]struct {
		ann   map[string]string
		hosts []string
	}{}
	for _, o := range objs {
		if o.GetKind() != "Ingress" {
			continue
		}
		tls, _ := o.Object["spec"].(map[string]any)["tls"].([]any)
		var hosts []string
		for _, e := range tls {
			for _, h := range e.(map[string]any)["hosts"].([]any) {
				hosts = append(hosts, h.(string))
			}
		}
		out[o.GetName()] = struct {
			ann   map[string]string
			hosts []string
		}{o.GetAnnotations(), hosts}
	}
	return out
}

// With wildcard certificates on, an app's address under the stack's domain
// uses the domain's one certificate; the TLS hosts stay its own address.
// Off, it is the per-host certificate (the golden files hold that).
func TestAppIngressWildcard(t *testing.T) {
	res := resolve(t, shipped(t)["uptime-kuma"], recipes.Inputs{App: "status"})
	for _, c := range []struct {
		wildcard, resolver string
	}{
		{"", "letsencrypt"},
		{"yard.example.com", "letsencrypt-dns"},
		{"other.example.com", "letsencrypt"}, // a zone that does not hold the address
	} {
		objs, err := generate.Generate(res, generate.App{Wildcard: c.wildcard})
		if err != nil {
			t.Fatal(err)
		}
		ings := ingressesOf(t, objs)
		if len(ings) == 0 {
			t.Fatal("no Ingress")
		}
		for name, ing := range ings {
			if got := ing.ann["traefik.ingress.kubernetes.io/router.tls.certresolver"]; got != c.resolver {
				t.Errorf("wildcard %q: %s resolver %q, want %q", c.wildcard, name, got, c.resolver)
			}
			main := ing.ann["traefik.ingress.kubernetes.io/router.tls.domains.0.main"]
			sans := ing.ann["traefik.ingress.kubernetes.io/router.tls.domains.0.sans"]
			if c.resolver == "letsencrypt-dns" {
				if main != c.wildcard || sans != "*."+c.wildcard {
					t.Errorf("%s: main %q sans %q", name, main, sans)
				}
			} else if main != "" || sans != "" {
				t.Errorf("wildcard %q: %s asks for domains %q %q", c.wildcard, name, main, sans)
			}
			if len(ing.hosts) != 1 || ing.hosts[0] != "status.yard.example.com" {
				t.Errorf("wildcard %q: %s TLS hosts %v", c.wildcard, name, ing.hosts)
			}
		}
	}
}
