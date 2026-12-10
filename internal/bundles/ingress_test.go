package bundles

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	sigsyaml "sigs.k8s.io/yaml"
)

// twoHosts gives the git test bundle a second host.
func twoHosts(files map[string]string) {
	files["git/hatchyard.yaml"] = strings.Replace(files["git/hatchyard.yaml"],
		"    port: 3000\n", "    port: 3000\n  - name: pages\n    service: git-pages\n    port: 8080\n", 1)
}

// ingresses decodes the Ingresses in a multi-document YAML, strictly, into
// the Kubernetes type.
func ingresses(t *testing.T, doc string) []networkingv1.Ingress {
	t.Helper()
	var out []networkingv1.Ingress
	for _, part := range strings.Split(doc, "\n---\n") {
		var ing networkingv1.Ingress
		if err := sigsyaml.UnmarshalStrict([]byte(part), &ing); err != nil {
			t.Fatalf("not an Ingress: %v\n%s", err, part)
		}
		out = append(out, ing)
	}
	return out
}

func TestAddAppliesHostIngresses(t *testing.T) {
	e := newEnv(t, testFS(twoHosts))
	tg := target
	tg.IngressClass = "nginx"
	if err := e.in.Add(context.Background(), "git", tg, nil); err != nil {
		t.Fatal(err)
	}
	// One Apply, right after the chart.
	calls := e.rec.all()
	i := slices.Index(calls, "helm.UpgradeInstall git/git chart=git")
	if i < 0 || i+1 >= len(calls) || calls[i+1] != "kube.Apply git Ingress/git-git,Ingress/git-pages" {
		t.Fatalf("the Ingresses were not applied right after the chart:\n%s", strings.Join(calls, "\n"))
	}
	// applied[0] is the bundle's own manifest, applied before the chart.
	got := ingresses(t, e.kube.applied[1])
	if len(got) != 2 {
		t.Fatalf("want one Ingress per host, got %d", len(got))
	}
	wantAnn := map[string]string{
		"traefik.ingress.kubernetes.io/router.tls.certresolver": "letsencrypt",
		"traefik.ingress.kubernetes.io/router.entrypoints":      "websecure",
	}
	for j, w := range []struct {
		name, host, svc string
		port            int32
	}{{"git-git", "git.example.com", "git-http", 3000}, {"git-pages", "pages.example.com", "git-pages", 8080}} {
		ing := got[j]
		if ing.APIVersion != "networking.k8s.io/v1" || ing.Kind != "Ingress" || ing.Name != w.name || ing.Namespace != "" {
			t.Errorf("%d: %s %s name %s namespace %q", j, ing.APIVersion, ing.Kind, ing.Name, ing.Namespace)
		}
		if ing.Spec.IngressClassName == nil || *ing.Spec.IngressClassName != "nginx" {
			t.Errorf("%s: ingressClassName = %v, want nginx", w.name, ing.Spec.IngressClassName)
		}
		if !maps.Equal(ing.Annotations, wantAnn) {
			t.Errorf("%s: annotations = %v", w.name, ing.Annotations)
		}
		if len(ing.Spec.TLS) != 1 || !slices.Equal(ing.Spec.TLS[0].Hosts, []string{w.host}) || ing.Spec.TLS[0].SecretName != "" {
			t.Errorf("%s: tls = %+v", w.name, ing.Spec.TLS)
		}
		if len(ing.Spec.Rules) != 1 || ing.Spec.Rules[0].Host != w.host || ing.Spec.Rules[0].HTTP == nil {
			t.Fatalf("%s: rules = %+v", w.name, ing.Spec.Rules)
		}
		p := ing.Spec.Rules[0].HTTP.Paths
		if len(p) != 1 || p[0].Path != "/" || p[0].PathType == nil || *p[0].PathType != networkingv1.PathTypePrefix ||
			p[0].Backend.Service == nil || p[0].Backend.Service.Name != w.svc || p[0].Backend.Service.Port.Number != w.port {
			t.Errorf("%s: paths = %+v", w.name, p)
		}
	}
}

func TestAddWithoutHostsAppliesNoIngress(t *testing.T) {
	e := newEnv(t, testFS(func(files map[string]string) {
		files["git/hatchyard.yaml"] = strings.Replace(files["git/hatchyard.yaml"],
			"hosts:\n  - name: git\n    service: git-http\n    port: 3000\n", "", 1)
	}))
	e.mustAdd("git")
	if e.rec.has("kube.Apply git Ingress/git-") {
		t.Errorf("an Ingress was applied for a bundle without hosts: %q", e.rec.all())
	}
}

// The chart is gone after a plain remove, so its routes go too.
func TestRemoveDeletesHostIngresses(t *testing.T) {
	for _, purge := range []bool{false, true} {
		e := newEnv(t, testFS(twoHosts))
		e.mustAdd("git")
		e.rec.calls = nil
		if err := e.remove("git", purge, "git"); err != nil {
			t.Fatal(err)
		}
		if !e.rec.has("kube.Delete git Ingress/git-git,Ingress/git-pages") {
			t.Errorf("purge %v: the Ingresses were not deleted: %q", purge, e.rec.all())
		}
	}
}

func TestHostIngressesRefuseOddNames(t *testing.T) {
	m := &Manifest{Name: "git", Hosts: []HostSpec{{Name: "Git Web", Service: "git-http", Port: 3000}}}
	if _, err := hostIngresses(m, "example.com", "traefik", ""); err == nil || !strings.Contains(err.Error(), `"Git Web"`) {
		t.Errorf("host name: got %v", err)
	}
	m.Hosts[0] = HostSpec{Name: "git", Service: "git http", Port: 3000}
	if _, err := hostIngresses(m, "example.com", "traefik", ""); err == nil || !strings.Contains(err.Error(), `"git http"`) {
		t.Errorf("service: got %v", err)
	}
}
