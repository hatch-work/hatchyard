package cluster

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/hatch-work/hatchyard/internal/cluster/cookieguard"
)

func TestCookieGuardFor(t *testing.T) {
	cases := []struct {
		name       string
		ip         bool
		domain     string
		movingFrom string
		want       *CookieGuard
	}{
		{"workspace", false, "acme.example.com", "", &CookieGuard{Zone: "example.com", Domains: []string{"acme.example.com"}}},
		{"case and trailing dot", false, " Acme.Example.COM. ", "", &CookieGuard{Zone: "example.com", Domains: []string{"acme.example.com"}}},
		{"deeper name", false, "acme.hosted.example.com", "", &CookieGuard{Zone: "hosted.example.com", Domains: []string{"acme.hosted.example.com"}}},
		{"moving within the zone", false, "new.example.com", "old.example.com", &CookieGuard{Zone: "example.com", Domains: []string{"new.example.com", "old.example.com"}}},
		{"moving from another zone", false, "new.example.com", "old.example.net", &CookieGuard{Zone: "example.com", Domains: []string{"new.example.com"}}},
		{"two labels", false, "example.com", "", nil},
		{"one label", false, "localhost", "", nil},
		{"empty", false, "", "", nil},
		{"IP mode", true, "", "", nil},
		{"IP mode with a name", true, "acme.example.com", "", nil},
		{"sslip.io", false, "203.0.113.7.sslip.io", "", nil},
		{"nip.io", false, "203.0.113.7.nip.io", "", nil},
		{"live test name", false, "127.0.0.1.sslip.io", "", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := CookieGuardFor(c.ip, c.domain, c.movingFrom); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("CookieGuardFor(%v, %q, %q) = %+v, want %+v", c.ip, c.domain, c.movingFrom, got, c.want)
			}
		})
	}
}

func testGuard() *CookieGuard {
	return &CookieGuard{Zone: "example.com", Domains: []string{"acme.example.com"}}
}

func TestTraefikACMEWithCookieGuard(t *testing.T) {
	for _, dns := range []*DNSChallenge{nil, testDNS()} {
		out, err := TraefikACME("a@b.com", dns, testGuard())
		if err != nil {
			t.Fatal(err)
		}
		v := traefikValuesOf(t, out)
		vols, _ := v["volumes"].([]any)
		wantVol := map[string]any{"name": "traefik-cookieguard", "mountPath": "/plugins-local/src/" + cookieguard.ModuleName, "type": "configMap"}
		if len(vols) != 1 || !reflect.DeepEqual(vols[0], wantVol) {
			t.Fatalf("volumes = %v", v["volumes"])
		}
		args, _ := v["additionalArguments"].([]any)
		wantArgs := []any{
			"--experimental.localPlugins.cookieguard.moduleName=" + cookieguard.ModuleName,
			"--entryPoints.web.http.middlewares=kube-system-cookieguard@kubernetescrd",
			"--entryPoints.websecure.http.middlewares=kube-system-cookieguard@kubernetescrd",
		}
		if !reflect.DeepEqual(args, wantArgs) {
			t.Fatalf("additionalArguments = %v", v["additionalArguments"])
		}
		if got := dig(t, v, "deployment", "podAnnotations", "hatchyard.dev/cookieguard"); got != cookieguard.Hash() {
			t.Fatalf("pod annotation = %v, want %s", got, cookieguard.Hash())
		}
		// Everything else stays as it was.
		for _, path := range [][]string{
			{"certificatesResolvers", "letsencrypt", "acme", "httpChallenge", "entryPoint"},
			{"ports", "web", "http", "redirections", "entryPoint", "to"},
			{"metrics", "prometheus", "entryPoint"},
			{"persistence", "path"},
		} {
			dig(t, v, path...)
		}
		if dns != nil {
			dig(t, v, "certificatesResolvers", "letsencrypt-dns", "acme", "dnsChallenge", "provider")
			if env, _ := v["env"].([]any); len(env) != 1 {
				t.Fatalf("env = %v", v["env"])
			}
		}
	}
}

func TestTraefikSettingsWithoutCookieGuard(t *testing.T) {
	acme, err := TraefikACME("a@b.com", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ip, err := TraefikIPMode()
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"no zone": acme, "IP mode": ip} {
		v := traefikValuesOf(t, data)
		for _, k := range []string{"volumes", "additionalArguments", "deployment"} {
			if _, ok := v[k]; ok {
				t.Errorf("%s: values have %s: %v", name, k, v[k])
			}
		}
		if strings.Contains(string(data), "cookieguard") {
			t.Errorf("%s: settings name the cookie guard:\n%s", name, data)
		}
	}
}

func TestCookieGuardObjects(t *testing.T) {
	objs := cookieGuardObjects(&CookieGuard{Zone: "example.com", Domains: []string{"new.example.com", "old.example.com"}})
	if len(objs) != 2 {
		t.Fatalf("%d objects", len(objs))
	}
	cm, mw := objs[0], objs[1]
	if cm.GetKind() != "ConfigMap" || cm.GetNamespace() != "kube-system" || cm.GetName() != "traefik-cookieguard" || cm.GetLabels()[ManagedByLabel] != "hatchyard" {
		t.Fatalf("ConfigMap: %v", cm.Object["metadata"])
	}
	data, _ := cm.Object["data"].(map[string]any)
	for name, body := range cookieguard.Files() {
		if data[name] != body {
			t.Errorf("ConfigMap data %s differs from the plugin's file", name)
		}
	}
	if len(data) != 2 {
		t.Errorf("ConfigMap has %d files, want 2", len(data))
	}
	if mw.GetAPIVersion() != "traefik.io/v1alpha1" || mw.GetKind() != "Middleware" || mw.GetNamespace() != "kube-system" || mw.GetName() != "cookieguard" {
		t.Fatalf("Middleware: %s %s %v", mw.GetAPIVersion(), mw.GetKind(), mw.Object["metadata"])
	}
	want := map[string]any{"zone": "example.com", "domains": []any{"new.example.com", "old.example.com"}}
	if got := mw.Object["spec"].(map[string]any)["plugin"].(map[string]any)["cookieguard"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("plugin settings = %v", got)
	}
}

func cookieGuardHarness(t *testing.T, withMiddleware bool) *harness {
	h := traefikHarness(t, true)
	if withMiddleware {
		h.kube.mapper.(*meta.DefaultRESTMapper).Add(schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"}, meta.RESTScopeNamespace)
	}
	return h
}

func TestApplyTraefikACMEWithCookieGuard(t *testing.T) {
	h := cookieGuardHarness(t, true)
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, testGuard(), func(string) {}); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, a := range h.applies() {
		order = append(order, a.Resource+" "+a.Namespace+"/"+a.Name)
	}
	// The plugin and its Middleware exist before Traefik's settings name
	// them.
	want := []string{"configmaps kube-system/traefik-cookieguard", "middlewares kube-system/cookieguard", "helmchartconfigs kube-system/traefik"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("applied %q, want %q", order, want)
	}
	vc, _ := dig(t, h.applies()[2].Body, "spec", "valuesContent").(string)
	if !strings.Contains(vc, "kube-system-cookieguard@kubernetescrd") {
		t.Fatalf("Traefik's settings do not run the middleware:\n%s", vc)
	}
}

func TestApplyTraefikACMEWithCookieGuardIsANoOpTheSecondTime(t *testing.T) {
	h := cookieGuardHarness(t, true)
	data, err := TraefikACME("a@b.com", nil, testGuard())
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := sigsyaml.Unmarshal(data, &obj); err != nil {
		t.Fatal(err)
	}
	existingTraefikValues(h, obj["spec"].(map[string]any)["valuesContent"].(string))
	n := traefikRestarts(h, traefikDeployment(1, 1, 1, 1, 1))
	var logs []string
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, testGuard(), func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 || logs[0] != "HTTPS settings in Traefik are unchanged." || *n != 1 {
		t.Fatalf("logs = %q, %d looks at Traefik: a rerun must not restart it", logs, *n)
	}
}

func TestApplyTraefikACMEWithoutMiddlewareKind(t *testing.T) {
	h := cookieGuardHarness(t, false)
	h.kube.poll = time.Millisecond
	h.kube.kindWait = 5 * time.Millisecond
	err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, testGuard(), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "no Middleware kind") {
		t.Fatalf("err = %v", err)
	}
	if len(h.applies()) != 0 {
		t.Fatalf("applied %d objects; nothing may change when the guard cannot go in", len(h.applies()))
	}
}

func TestApplyTraefikACMEWithoutGuardRemovesOurs(t *testing.T) {
	ours := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "traefik-cookieguard", Namespace: "kube-system", Labels: map[string]string{ManagedByLabel: "hatchyard"}}}
	h := cookieGuardHarness(t, true)
	if _, err := h.typed.CoreV1().ConfigMaps("kube-system").Create(context.Background(), ours, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, nil, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.typed.CoreV1().ConfigMaps("kube-system").Get(context.Background(), "traefik-cookieguard", metav1.GetOptions{}); err == nil {
		t.Fatal("the guard's ConfigMap is still there")
	}
}

func TestApplyTraefikACMEWithoutGuardKeepsOthers(t *testing.T) {
	theirs := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "traefik-cookieguard", Namespace: "kube-system"}}
	h := cookieGuardHarness(t, true)
	if _, err := h.typed.CoreV1().ConfigMaps("kube-system").Create(context.Background(), theirs, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, nil, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.typed.CoreV1().ConfigMaps("kube-system").Get(context.Background(), "traefik-cookieguard", metav1.GetOptions{}); err != nil {
		t.Fatalf("a ConfigMap Hatchyard did not make was removed: %v", err)
	}
}
