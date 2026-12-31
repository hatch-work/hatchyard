package cluster

import (
	"context"
	"errors"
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
	"github.com/hatch-work/hatchyard/internal/cluster/doorstrip"
)

func TestCookieGuardFor(t *testing.T) {
	cases := []struct {
		name, zone, domain, movingFrom string
		want                           *CookieGuard
	}{
		{"no zone: never inferred", "", "acme.example.com", "", nil},
		{"zone", "example.com", "acme.example.com", "", &CookieGuard{Zone: "example.com", Domains: []string{"acme.example.com"}}},
		{"moving within the zone", "example.com", "new.example.com", "old.example.com", &CookieGuard{Zone: "example.com", Domains: []string{"new.example.com", "old.example.com"}}},
		{"moving from another zone", "example.com", "new.example.com", "old.example.net", &CookieGuard{Zone: "example.com", Domains: []string{"new.example.com"}}},
		{"no domain", "example.com", "", "", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := CookieGuardFor(c.zone, c.domain, c.movingFrom); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("CookieGuardFor(%q, %q, %q) = %+v, want %+v", c.zone, c.domain, c.movingFrom, got, c.want)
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
		if len(vols) != 2 || !reflect.DeepEqual(vols[1], wantVol) {
			t.Fatalf("volumes = %v", v["volumes"])
		}
		args, _ := v["additionalArguments"].([]any)
		wantArgs := []any{
			"--experimental.localPlugins.doorstrip.moduleName=" + doorstrip.ModuleName,
			"--experimental.localPlugins.cookieguard.moduleName=" + cookieguard.ModuleName,
			"--entryPoints.websecure.http.middlewares=kube-system-doorstrip@kubernetescrd,kube-system-cookieguard@kubernetescrd",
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
		if strings.Contains(string(data), "cookieguard") {
			t.Errorf("%s: settings name the cookie guard:\n%s", name, data)
		}
	}
	// IP mode has no private apps and no plugin at all.
	v := traefikValuesOf(t, ip)
	for _, k := range []string{"volumes", "additionalArguments", "deployment"} {
		if _, ok := v[k]; ok {
			t.Errorf("IP mode: values have %s: %v", k, v[k])
		}
	}
	// With a domain the door strip is always there, alone on the entry
	// point.
	v = traefikValuesOf(t, acme)
	args, _ := v["additionalArguments"].([]any)
	want := []any{"--experimental.localPlugins.doorstrip.moduleName=" + doorstrip.ModuleName, "--entryPoints.websecure.http.middlewares=kube-system-doorstrip@kubernetescrd"}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("no zone: additionalArguments = %v", args)
	}
	if got := dig(t, v, "deployment", "podAnnotations", "hatchyard.dev/doorstrip"); got != doorstrip.Hash() {
		t.Errorf("no zone: pod annotation = %v", got)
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
	if !withMiddleware {
		m := testMapper().(*meta.DefaultRESTMapper)
		m.Add(schema.GroupVersionKind{Group: "helm.cattle.io", Version: "v1", Kind: "HelmChartConfig"}, meta.RESTScopeNamespace)
		h.kube.mapper = m
	}
	return h
}

// valuesFor is the valuesContent TraefikACME gives a@b.com with guard.
func valuesFor(t *testing.T, guard *CookieGuard) string {
	t.Helper()
	data, err := TraefikACME("a@b.com", nil, guard)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := sigsyaml.Unmarshal(data, &obj); err != nil {
		t.Fatal(err)
	}
	return obj["spec"].(map[string]any)["valuesContent"].(string)
}

// appliedNames are the objects applied, in order.
func appliedNames(h *harness) []string {
	var out []string
	for _, a := range h.applies() {
		out = append(out, a.Resource+" "+a.Namespace+"/"+a.Name)
	}
	return out
}

// traefikPod adds a running Traefik pod, whose log the guard reads.
func traefikPod(t *testing.T, h *harness) {
	t.Helper()
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "traefik-abc", Namespace: "kube-system", Labels: map[string]string{"app.kubernetes.io/name": "traefik"}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:  "traefik",
			Image: "traefik:v3",
			Args:  []string{"--experimental.localPlugins.cookieguard.moduleName=" + cookieguard.ModuleName},
		}}},
	}
	if _, err := h.typed.CoreV1().Pods("kube-system").Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// The log lines of a Traefik that loads the plugin and builds the filter
// for testGuard, with the colour codes of its default format.
const (
	logStart      = "\x1b[90m2026-12-10T10:00:00Z\x1b[0m \x1b[32mINF\x1b[0m Loading plugins... plugins=[\"cookieguard\"]\n\x1b[90m2026-12-10T10:00:00Z\x1b[0m \x1b[32mINF\x1b[0m Plugins loaded. plugins=[\"cookieguard\"]\n"
	logRace       = "\x1b[90m2026-12-10T10:00:01Z\x1b[0m \x1b[31mERR\x1b[0m \x1b[36merror=\x1b[0m\x1b[31m\x1b[1m\"middleware \\\"kube-system-cookieguard@kubernetescrd\\\" does not exist\"\x1b[0m\x1b[0m \x1b[36mentryPointName=\x1b[0mweb \x1b[36mrouterName=\x1b[0mweb-to-443@internal\n"
	logBuilt      = "cookieguard kube-system-cookieguard@kubernetescrd: on for zone example.com, workspace domains acme.example.com\n"
	logDisabled   = "2026-12-10T10:00:00Z ERR Plugins are disabled because an error has occurred. error=\"github.com/hatch-work/cookieguard: failed to read manifest\" plugins=[\"cookieguard\"]\n"
	logPluginFail = "2026-12-10T10:00:02Z ERR error=\"plugin: failed to import plugin code \\\"github.com/hatch-work/cookieguard\\\"\" middlewareName=kube-system-cookieguard@kubernetescrd\n"
)

// fakeTraefikLog makes the Traefik pod's log read as log. evidenceAt
// records how many objects had been applied when the evidence (a read for
// one container) was taken.
func fakeTraefikLog(h *harness, log string, evidenceAt *int) {
	h.kube.podLog = func(_ context.Context, ns, pod string, opts *corev1.PodLogOptions) ([]byte, error) {
		if opts.Container != "" && evidenceAt != nil && *evidenceAt < 0 {
			*evidenceAt = len(h.applies())
		}
		return []byte(log), nil
	}
}

// ourGuardConfigMap adds the guard's ConfigMap as Hatchyard makes it.
func ourGuardConfigMap(t *testing.T, h *harness, labels map[string]string) {
	t.Helper()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "traefik-cookieguard", Namespace: "kube-system", Labels: labels}}
	if _, err := h.typed.CoreV1().ConfigMaps("kube-system").Create(context.Background(), cm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func guardConfigMapExists(h *harness) bool {
	_, err := h.typed.CoreV1().ConfigMaps("kube-system").Get(context.Background(), "traefik-cookieguard", metav1.GetOptions{})
	return err == nil
}

var hatchyardLabels = map[string]string{ManagedByLabel: "hatchyard"}

func TestApplyCookieGuardTurnsItOn(t *testing.T) {
	h := cookieGuardHarness(t, true)
	existingTraefikValues(h, valuesFor(t, nil))
	traefikPod(t, h)
	// The startup race comes before the filter is built: not a failure.
	fakeTraefikLog(h, logStart+logRace+logBuilt, nil)
	routed := 0
	var logs []string
	err := ApplyCookieGuard(context.Background(), h.kube, "a@b.com", nil, testGuard(), func(context.Context) error { routed++; return nil }, func(s string) { logs = append(logs, s) })
	if err != nil {
		t.Fatal(err)
	}
	// The plugin and its Middleware exist before Traefik's settings name
	// them.
	want := []string{"configmaps kube-system/traefik-cookieguard", "middlewares kube-system/cookieguard", "helmchartconfigs kube-system/traefik"}
	if got := appliedNames(h); !reflect.DeepEqual(got, want) {
		t.Fatalf("applied %q, want %q", got, want)
	}
	vc, _ := dig(t, h.applies()[2].Body, "spec", "valuesContent").(string)
	if vc != valuesFor(t, testGuard()) {
		t.Fatalf("Traefik's settings are not the guard's:\n%s", vc)
	}
	if routed != 2 || !strings.Contains(strings.Join(logs, "\n"), "The cookie filter is on") {
		t.Fatalf("routes checked %d times, logs %q", routed, logs)
	}
}

// The rollback: routing fails with the filter on, so Traefik gets its
// previous settings back and the guard's objects go.
func TestApplyCookieGuardPutsTraefikBackWhenRoutingFails(t *testing.T) {
	h := cookieGuardHarness(t, true)
	prev := valuesFor(t, nil)
	existingTraefikValues(h, prev)
	traefikPod(t, h)
	ourGuardConfigMap(t, h, hatchyardLabels)
	err := ApplyCookieGuard(context.Background(), h.kube, "a@b.com", nil, testGuard(), func(context.Context) error {
		return errors.New("The gateway at https://yard.acme.example.com did not answer within 3m0s.")
	}, nil)
	if err == nil || !strings.HasPrefix(err.Error(), "The cookie filter could not be turned on; Traefik is back as it was.") || !strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("err = %v", err)
	}
	got := appliedNames(h)
	if len(got) != 4 || got[2] != "helmchartconfigs kube-system/traefik" || got[3] != "helmchartconfigs kube-system/traefik" {
		t.Fatalf("applied %q, want the guard, then Traefik's settings twice", got)
	}
	if vc, _ := dig(t, h.applies()[3].Body, "spec", "valuesContent").(string); vc != prev {
		t.Fatalf("Traefik got back\n%s\nwant\n%s", vc, prev)
	}
	if guardConfigMapExists(h) {
		t.Fatal("the guard's ConfigMap is still there after the rollback")
	}
}

func TestApplyCookieGuardPutsTraefikBackWhenItsLogCannotBeRead(t *testing.T) {
	h := cookieGuardHarness(t, true)
	existingTraefikValues(h, valuesFor(t, nil))
	// No Traefik pod: the log cannot show the plugin loaded.
	err := ApplyCookieGuard(context.Background(), h.kube, "a@b.com", nil, testGuard(), func(context.Context) error { return nil }, nil)
	if err == nil || !strings.Contains(err.Error(), "Traefik is back as it was") || !strings.Contains(err.Error(), "no running Traefik pod") {
		t.Fatalf("err = %v", err)
	}
	if n := len(h.applies()); n != 4 {
		t.Fatalf("applied %d objects, want 4 (guard, settings, settings back)", n)
	}
}

func TestReadGuardLog(t *testing.T) {
	cases := []struct {
		name, log      string
		loaded, built  bool
		failure, early bool
	}{
		{"built", logStart + logBuilt, true, true, false, false},
		{"startup race, then built", logStart + logRace + logBuilt, true, true, false, true},
		{"startup race only", logStart + logRace, true, false, false, true},
		{"error after built", logStart + logBuilt + logRace, true, true, true, false},
		{"plugins disabled", logDisabled + logRace, false, false, true, false},
		{"plugin failed to build", logStart + logPluginFail, true, false, true, false},
		{"no plugins", "2026-12-10T10:00:00Z INF Starting provider *crd.Provider\n", false, false, false, false},
		{"fake", "fake logs", false, false, false, false},
		{"another zone", logStart + "cookieguard kube-system-cookieguard@kubernetescrd: on for zone other.test, workspace domains \n", true, false, false, false},
		{"no zone", logStart + "cookieguard kube-system-cookieguard@kubernetescrd: no zone of two labels or more is set, so Set-Cookie headers pass unchanged\n", true, false, false, false},
		{"another middleware's error", logStart + "2026-12-10T10:00:00Z ERR error=\"something else\" routerName=y\n" + logBuilt, true, true, false, false},
		{"json", `{"level":"info","message":"Plugins loaded."}` + "\n" + `{"level":"error","error":"plugin: failed to import plugin code","middlewareName":"kube-system-cookieguard@kubernetescrd"}`, true, false, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := readGuardLog(c.log, "example.com")
			if g.loaded != c.loaded || g.built != c.built || (g.failure != "") != c.failure || (g.early != "") != c.early {
				t.Fatalf("readGuardLog = %+v, want loaded %v built %v failure %v early %v", g, c.loaded, c.built, c.failure, c.early)
			}
			if strings.Contains(g.failure+g.early, "\x1b") {
				t.Fatalf("colour codes left in %q", g.failure+g.early)
			}
		})
	}
}

// Each way Traefik can fail to build the filter puts Traefik back, and the
// error carries what the pod showed, read before the rollback.
func TestApplyCookieGuardPutsTraefikBackWhenTheFilterIsNotBuilt(t *testing.T) {
	cases := []struct {
		name, log, want string
	}{
		{"plugins disabled", logDisabled, "Plugins are disabled because an error has occurred."},
		{"plugin failed", logStart + logPluginFail, "plugin: failed to import plugin code"},
		{"never built", logStart + logRace, "loaded the plugin but did not build the filter"},
		{"no plugins loaded", "INF Starting provider *crd.Provider\n", `does not say it loaded its plugins`},
		{"error after built", logStart + logBuilt + logRace, "does not exist"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := cookieGuardHarness(t, true)
			prev := valuesFor(t, nil)
			existingTraefikValues(h, prev)
			traefikPod(t, h)
			evidenceAt := -1
			fakeTraefikLog(h, c.log, &evidenceAt)
			err := ApplyCookieGuard(context.Background(), h.kube, "a@b.com", nil, testGuard(), func(context.Context) error { return nil }, nil)
			if err == nil {
				t.Fatal("the filter stayed on")
			}
			msg := err.Error()
			first, evidence, _ := strings.Cut(msg, "\n\n")
			if !strings.HasPrefix(first, errCookieGuardOff) || !strings.Contains(first, c.want) {
				t.Fatalf("err starts %q, want %q and %q", first, errCookieGuardOff, c.want)
			}
			for _, w := range []string{
				"Traefik pod traefik-abc",
				"--experimental.localPlugins.cookieguard.moduleName=" + cookieguard.ModuleName,
				"log of container traefik",
				strings.TrimSpace(strings.SplitN(ansiCode.ReplaceAllString(c.log, ""), "\n", 2)[0]),
				"Middleware kube-system/cookieguard",
				"ConfigMap kube-system/traefik-cookieguard",
			} {
				if !strings.Contains(evidence, w) {
					t.Fatalf("evidence lacks %q:\n%s", w, evidence)
				}
			}
			if strings.Contains(evidence, "\x1b") {
				t.Fatal("evidence keeps colour codes")
			}
			// Read with the filter's settings applied, before they were
			// put back.
			if evidenceAt != 3 {
				t.Fatalf("evidence read after %d applies, want 3 (guard objects, settings)", evidenceAt)
			}
			got := appliedNames(h)
			if len(got) != 4 || got[3] != "helmchartconfigs kube-system/traefik" {
				t.Fatalf("applied %q, want the guard, then Traefik's settings twice", got)
			}
			if vc, _ := dig(t, h.applies()[3].Body, "spec", "valuesContent").(string); vc != prev {
				t.Fatalf("Traefik got back\n%s\nwant\n%s", vc, prev)
			}
		})
	}
}

// Routing that breaks once the filter is built puts Traefik back too.
func TestApplyCookieGuardPutsTraefikBackWhenRoutingStopsAfterBuild(t *testing.T) {
	h := cookieGuardHarness(t, true)
	existingTraefikValues(h, valuesFor(t, nil))
	traefikPod(t, h)
	fakeTraefikLog(h, logStart+logBuilt, nil)
	calls := 0
	err := ApplyCookieGuard(context.Background(), h.kube, "a@b.com", nil, testGuard(), func(context.Context) error {
		calls++
		if calls == 2 {
			return errors.New("The gateway did not answer.")
		}
		return nil
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "stopped routing requests once it built the filter") || !strings.HasPrefix(err.Error(), errCookieGuardOff) {
		t.Fatalf("err = %v", err)
	}
}

func TestApplyCookieGuardIsANoOpTheSecondTime(t *testing.T) {
	h := cookieGuardHarness(t, true)
	existingTraefikValues(h, valuesFor(t, testGuard()))
	routed := 0
	var logs []string
	if err := ApplyCookieGuard(context.Background(), h.kube, "a@b.com", nil, testGuard(), func(context.Context) error { routed++; return nil }, func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	want := []string{"configmaps kube-system/traefik-cookieguard", "middlewares kube-system/cookieguard"}
	if got := appliedNames(h); !reflect.DeepEqual(got, want) || routed != 0 || len(logs) != 0 {
		t.Fatalf("applied %q, routes checked %d times, logs %q: a rerun must not restart Traefik", got, routed, logs)
	}
}

// The guard in force, and only the DNS stamp out of date: the cookie
// guard step restarts nothing; that restart is ApplyTraefikACME's.
func TestApplyCookieGuardLeavesAStaleStampAlone(t *testing.T) {
	ctx := context.Background()
	h := cookieGuardHarness(t, true)
	if _, err := h.typed.CoreV1().Secrets("kube-system").Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "traefik-dns-token", Namespace: "kube-system", Labels: map[string]string{ManagedByLabel: "hatchyard"}},
		Data:       map[string][]byte{"token": []byte(testToken)},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	stale := *testDNS()
	stale.stamp = secretDataHash(map[string][]byte{"token": []byte("the-old-token")})
	out, err := TraefikACME("a@b.com", &stale, testGuard())
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := sigsyaml.Unmarshal(out, &obj); err != nil {
		t.Fatal(err)
	}
	existingTraefikValues(h, obj["spec"].(map[string]any)["valuesContent"].(string))
	var logs []string
	if err := ApplyCookieGuard(ctx, h.kube, "a@b.com", testDNS(), testGuard(), nil, func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	want := []string{"configmaps kube-system/traefik-cookieguard", "middlewares kube-system/cookieguard"}
	if got := appliedNames(h); !reflect.DeepEqual(got, want) || len(logs) != 0 {
		t.Fatalf("applied %q, logs %q: a stale stamp alone restarted Traefik", got, logs)
	}
}

func TestApplyCookieGuardWithoutMiddlewareKind(t *testing.T) {
	h := cookieGuardHarness(t, false)
	h.kube.kindWait = 5 * time.Millisecond
	err := ApplyCookieGuard(context.Background(), h.kube, "a@b.com", nil, testGuard(), nil, nil)
	if err == nil || !strings.Contains(err.Error(), "no Middleware kind") {
		t.Fatalf("err = %v", err)
	}
	if len(h.applies()) != 0 {
		t.Fatalf("applied %d objects; nothing may change when the guard cannot go in", len(h.applies()))
	}
}

func TestApplyCookieGuardTurnsItOff(t *testing.T) {
	h := cookieGuardHarness(t, true)
	existingTraefikValues(h, valuesFor(t, testGuard()))
	ourGuardConfigMap(t, h, hatchyardLabels)
	if err := ApplyCookieGuard(context.Background(), h.kube, "a@b.com", nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	got := h.applies()
	if len(got) != 1 {
		t.Fatalf("applied %q", appliedNames(h))
	}
	if vc, _ := dig(t, got[0].Body, "spec", "valuesContent").(string); vc != valuesFor(t, nil) {
		t.Fatalf("Traefik's settings still have the guard:\n%s", vc)
	}
	if guardConfigMapExists(h) {
		t.Fatal("the guard's ConfigMap is still there")
	}
}

func TestApplyCookieGuardOffRemovesOnlyOurLeftovers(t *testing.T) {
	for _, c := range []struct {
		name   string
		labels map[string]string
		kept   bool
	}{{"ours", hatchyardLabels, false}, {"someone else's", nil, true}} {
		t.Run(c.name, func(t *testing.T) {
			h := cookieGuardHarness(t, true)
			existingTraefikValues(h, valuesFor(t, nil))
			ourGuardConfigMap(t, h, c.labels)
			if err := ApplyCookieGuard(context.Background(), h.kube, "a@b.com", nil, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			if len(h.applies()) != 0 {
				t.Fatalf("applied %q; Traefik already runs without the guard", appliedNames(h))
			}
			if guardConfigMapExists(h) != c.kept {
				t.Fatalf("ConfigMap there: %v, want %v", !c.kept, c.kept)
			}
		})
	}
}

// ApplyTraefikACME keeps a guard Traefik already runs, so an upgrade with
// the filter on restarts nothing.
func TestApplyTraefikACMEKeepsARunningGuard(t *testing.T) {
	h := cookieGuardHarness(t, true)
	existingTraefikValues(h, valuesFor(t, testGuard()))
	var logs []string
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 || logs[0] != "HTTPS settings in Traefik are unchanged." {
		t.Fatalf("logs %q", logs)
	}
	if vc, _ := dig(t, h.applies()[0].Body, "spec", "valuesContent").(string); vc != valuesFor(t, testGuard()) {
		t.Fatalf("the running guard was dropped:\n%s", vc)
	}
}

// A guard of another version is left out by ApplyTraefikACME: turning the
// new one on is ApplyCookieGuard's, with its checks.
func TestApplyTraefikACMELeavesOutAnOldGuard(t *testing.T) {
	h := cookieGuardHarness(t, true)
	old := strings.Replace(valuesFor(t, testGuard()), cookieguard.Hash(), "0000000000000000", 1)
	existingTraefikValues(h, old)
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, nil); err != nil {
		t.Fatal(err)
	}
	if vc, _ := dig(t, h.applies()[0].Body, "spec", "valuesContent").(string); vc != valuesFor(t, nil) {
		t.Fatalf("Traefik's settings:\n%s", vc)
	}
}

// Traefik puts an entry point's middlewares on its internal routers too,
// Let's Encrypt's HTTP-01 challenge router among them. A middleware from
// the Kubernetes CRD provider there leaves the challenge answering 404
// while Traefik starts, until that provider has loaded, and Traefik does
// not retry the certificate. So the challenge's entry point runs none.
func TestCookieGuardLeavesTheChallengeEntryPointAlone(t *testing.T) {
	for _, dns := range []*DNSChallenge{nil, testDNS()} {
		out, err := TraefikACME("a@b.com", dns, testGuard())
		if err != nil {
			t.Fatal(err)
		}
		v := traefikValuesOf(t, out)
		ep, _ := dig(t, v, "certificatesResolvers", "letsencrypt", "acme", "httpChallenge", "entryPoint").(string)
		if ep == "" {
			t.Fatal("no HTTP-01 entry point")
		}
		args, _ := v["additionalArguments"].([]any)
		for _, a := range args {
			if s, _ := a.(string); strings.HasPrefix(strings.ToLower(s), "--entrypoints."+ep+".http.middlewares") {
				t.Errorf("the HTTP-01 entry point %s runs a middleware: %s", ep, s)
			}
		}
	}
}
