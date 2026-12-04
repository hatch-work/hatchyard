package demo

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The demo site is what the acceptance demo pushes to Gitea. The Jenkins build
// pipeline needs a Dockerfile at the repository root (its DOCKERFILE parameter
// defaults to "Dockerfile") and deploys by setting a kustomize image override
// named <registry>/<org>/<repo> on the ArgoCD application, named after the
// repository. So the repository carries a kustomize folder, deploy/, whose
// deployment uses that exact image name.

const siteDir = "site"

func read(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(siteDir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("the pipeline needs %s: %v", rel, err)
	}
	return string(b)
}

func TestRequiredFilesExist(t *testing.T) {
	for _, f := range []string{"Dockerfile", "index.html", "deploy/kustomization.yaml", "deploy/rollout.yaml", "deploy/service.yaml", "deploy/service-preview.yaml", "deploy/ingress.yaml", "README.md"} {
		read(t, f)
	}
}

func TestDockerfileBasePinnedAndNonRoot(t *testing.T) {
	df := read(t, "Dockerfile")
	from := regexp.MustCompile(`(?m)^FROM\s+(\S+)`).FindAllStringSubmatch(df, -1)
	if len(from) == 0 {
		t.Fatal("no FROM line")
	}
	for _, m := range from {
		if !strings.HasPrefix(m[1], "cgr.dev/chainguard/nginx@") || !regexp.MustCompile(`@sha256:[0-9a-f]{64}$`).MatchString(m[1]) {
			t.Errorf("base image must be cgr.dev/chainguard/nginx pinned by digest, got %s", m[1])
		}
	}
	if !regexp.MustCompile(`(?m)^USER\s+(\d+)`).MatchString(df) || regexp.MustCompile(`(?m)^USER\s+(0|root)\b`).MatchString(df) {
		t.Error("Dockerfile must set a numeric non-root USER")
	}
	if !regexp.MustCompile(`(?m)^COPY\s+index\.html\s+/usr/share/nginx/html/index\.html\s*$`).MatchString(df) {
		t.Error("Dockerfile must copy index.html to /usr/share/nginx/html/index.html")
	}
	if !regexp.MustCompile(`(?m)^EXPOSE\s+8080\s*$`).MatchString(df) {
		t.Error("Dockerfile must expose 8080")
	}
}

func TestIndexHasNoExternalAssets(t *testing.T) {
	html := read(t, "index.html")
	if regexp.MustCompile(`(?i)(src|href)\s*=\s*["']?(https?:)?//`).MatchString(html) {
		t.Error("index.html must not load anything from outside")
	}
}

func parse(t *testing.T, rel string) map[string]any {
	t.Helper()
	var v map[string]any
	if err := yaml.Unmarshal([]byte(read(t, rel)), &v); err != nil {
		t.Fatalf("%s does not parse: %v", rel, err)
	}
	return v
}

func dig(v any, path ...string) any {
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

func TestRolloutRunsNonRoot(t *testing.T) {
	d := parse(t, "deploy/rollout.yaml")
	if d["kind"] != "Rollout" || d["apiVersion"] != "argoproj.io/v1alpha1" {
		t.Fatalf("kind = %v", d["kind"])
	}
	spec := dig(d, "spec", "template", "spec")
	if dig(spec, "securityContext", "runAsNonRoot") != true {
		t.Error("pod must set runAsNonRoot: true")
	}
	if dig(spec, "hostNetwork") == true || dig(spec, "hostPID") == true {
		t.Error("no host namespaces")
	}
	vols, _ := dig(spec, "volumes").([]any)
	for _, v := range vols {
		if dig(v, "hostPath") != nil {
			t.Error("no hostPath volumes")
		}
	}
	cs, _ := dig(spec, "containers").([]any)
	if len(cs) != 1 {
		t.Fatalf("want one container, got %d", len(cs))
	}
	c := cs[0]
	if dig(c, "securityContext", "allowPrivilegeEscalation") != false {
		t.Error("allowPrivilegeEscalation must be false")
	}
	if dig(c, "securityContext", "readOnlyRootFilesystem") != true {
		t.Error("readOnlyRootFilesystem must be true")
	}
	if dig(c, "resources", "requests") == nil || dig(c, "resources", "limits") == nil {
		t.Error("resource requests and limits are required")
	}
	// The deploy step overrides the image named <registry>/yard/<repo>.
	img, _ := dig(c, "image").(string)
	if !regexp.MustCompile(`^registry\.registry\.svc\.cluster\.local:5000/yard/site(:[^/\s@]+)?$`).MatchString(img) {
		t.Errorf("image must be registry.registry.svc.cluster.local:5000/yard/site, got %q", img)
	}
}

// The app deploys blue/green: the Rollout names the live and preview services,
// both exist, and the old version is kept for a switch back.
func TestRolloutIsBlueGreen(t *testing.T) {
	d := parse(t, "deploy/rollout.yaml")
	bg := dig(d, "spec", "strategy", "blueGreen")
	if bg == nil {
		t.Fatal("rollout must use strategy.blueGreen")
	}
	if dig(bg, "activeService") != "site" || dig(bg, "previewService") != "site-preview" {
		t.Errorf("services = %v / %v", dig(bg, "activeService"), dig(bg, "previewService"))
	}
	if dig(bg, "autoPromotionEnabled") != true {
		t.Error("autoPromotionEnabled must be true: the readiness probe is the check")
	}
	if dig(bg, "scaleDownDelaySeconds") != float64(600) {
		t.Errorf("scaleDownDelaySeconds = %v, want 600", dig(bg, "scaleDownDelaySeconds"))
	}
	cs, _ := dig(d, "spec", "template", "spec", "containers").([]any)
	if len(cs) != 1 || dig(cs[0], "readinessProbe", "httpGet") == nil {
		t.Error("the container needs a readiness probe: it is the health check")
	}
	for file, name := range map[string]string{"deploy/service.yaml": "site", "deploy/service-preview.yaml": "site-preview"} {
		s := parse(t, file)
		if s["kind"] != "Service" || dig(s, "metadata", "name") != name {
			t.Errorf("%s must be Service %s", file, name)
		}
	}
	if dig(d, "spec", "selector", "matchLabels", "app") != "site" {
		t.Error("selector must match the services' app: site")
	}
}

func TestKustomizationListsTheManifests(t *testing.T) {
	k := parse(t, "deploy/kustomization.yaml")
	res, _ := k["resources"].([]any)
	got := map[string]bool{}
	for _, r := range res {
		got[r.(string)] = true
	}
	for _, f := range []string{"rollout.yaml", "service.yaml", "service-preview.yaml", "ingress.yaml"} {
		if !got[f] {
			t.Errorf("kustomization must list %s", f)
		}
	}
	s := parse(t, "deploy/service.yaml")
	if s["kind"] != "Service" {
		t.Errorf("service kind = %v", s["kind"])
	}
}

func TestIngressMirrorsTheInstallers(t *testing.T) {
	i := parse(t, "deploy/ingress.yaml")
	if i["kind"] != "Ingress" {
		t.Fatalf("kind = %v", i["kind"])
	}
	if dig(i, "spec", "ingressClassName") != "traefik" {
		t.Error("ingressClassName must be traefik")
	}
	if dig(i, "metadata", "annotations", "traefik.ingress.kubernetes.io/router.entrypoints") != "websecure" {
		t.Error("entrypoints annotation must be websecure")
	}
	if dig(i, "metadata", "annotations", "traefik.ingress.kubernetes.io/router.tls.certresolver") != "letsencrypt" {
		t.Error("certresolver annotation must be letsencrypt")
	}
	tls, _ := dig(i, "spec", "tls").([]any)
	if len(tls) != 1 {
		t.Fatalf("want one tls block, got %d", len(tls))
	}
	hosts, _ := dig(tls[0], "hosts").([]any)
	if len(hosts) != 1 || hosts[0] != "site.example.com" {
		t.Errorf("tls hosts = %v, want [site.example.com]", hosts)
	}
	rules, _ := dig(i, "spec", "rules").([]any)
	if len(rules) != 1 || dig(rules[0], "host") != "site.example.com" {
		t.Fatalf("rule host must be site.example.com")
	}
	paths, _ := dig(rules[0], "http", "paths").([]any)
	if len(paths) != 1 {
		t.Fatalf("want one path")
	}
	svc := dig(paths[0], "backend", "service")
	if dig(svc, "name") != "site" || dig(svc, "port", "number") != float64(80) {
		t.Errorf("backend must be service site port 80, got %v", svc)
	}
	// The ingress must point at the service's port.
	s := parse(t, "deploy/service.yaml")
	ports, _ := dig(s, "spec", "ports").([]any)
	if len(ports) != 1 || dig(ports[0], "port") != float64(80) {
		t.Error("service must expose port 80")
	}
}
