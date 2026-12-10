package cluster

// The cookie guard: a Traefik plugin (internal/cluster/cookieguard) that
// drops Set-Cookie headers an app sends for the shared parent domain of
// every workspace, its zone. A workspace's server is named
// <workspace>.<zone> (acme.example.com), and its apps <app>.<workspace>.<zone>.
// Until the zone is on the Public Suffix List, a cookie an app sets with
// Domain=<zone> reaches every other workspace's apps.
//
// The plugin's files go into the ConfigMap kube-system/traefik-cookieguard,
// which Traefik mounts where it looks for local plugins; the Middleware
// kube-system/cookieguard sets the zone and this server's own domain; and
// Traefik's web and websecure entry points run that middleware for every
// route, so no Ingress needs to name it. Nothing is downloaded: the code is
// part of this program.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/hatch-work/hatchyard/internal/cluster/cookieguard"
)

const (
	// cookieGuardName is the plugin's name in Traefik's static settings,
	// and the Middleware's name.
	cookieGuardName = "cookieguard"
	// cookieGuardConfigMap holds the plugin's files, in kube-system.
	cookieGuardConfigMap = "traefik-cookieguard"
	// cookieGuardRef is how an entry point names the Middleware.
	cookieGuardRef = traefikNamespace + "-" + cookieGuardName + "@kubernetescrd"
	// cookieGuardAnnotation carries the plugin's hash on Traefik's pods, so
	// a new version of the plugin restarts Traefik, which loads plugins
	// only when it starts.
	cookieGuardAnnotation = "hatchyard.dev/cookieguard"
)

// CookieGuard is what the cookie guard protects: the zone this server
// shares with others and this server's own domains.
type CookieGuard struct {
	Zone    string
	Domains []string
}

// CookieGuardFor is the cookie guard of a server named domain, with
// movingFrom its old name while a move is not finished, and zone its
// cookie zone (hatchyard.yaml's cookieZone, set with --cookie-zone). It is
// nil, so no guard, when no zone is set: the filter is never inferred,
// since a self-hoster may share cookies across their own domain on
// purpose. The zone is checked when it is saved
// (config.ValidateCookieZone).
func CookieGuardFor(zone, domain, movingFrom string) *CookieGuard {
	if zone == "" || domain == "" {
		return nil
	}
	g := &CookieGuard{Zone: zone, Domains: []string{domain}}
	if movingFrom != "" && movingFrom != domain && strings.HasSuffix(movingFrom, "."+zone) {
		g.Domains = append(g.Domains, movingFrom)
	}
	return g
}

// traefikVolume is one entry of the Traefik chart's volumes value: a
// ConfigMap or Secret mounted into Traefik's pod.
type traefikVolume struct {
	Name      string `json:"name"`
	MountPath string `json:"mountPath"`
	Type      string `json:"type"`
}

type traefikDeploymentValues struct {
	PodAnnotations map[string]string `json:"podAnnotations,omitempty"`
}

// addCookieGuard adds the plugin to Traefik's values: the mount, the
// plugin in the static settings, the middleware on both entry points, and
// the plugin's hash on the pods.
func addCookieGuard(v *traefikValues) {
	v.Volumes = append(v.Volumes, traefikVolume{
		Name:      cookieGuardConfigMap,
		MountPath: "/plugins-local/src/" + cookieguard.ModuleName,
		Type:      "configMap",
	})
	v.AdditionalArguments = append(v.AdditionalArguments,
		"--experimental.localPlugins."+cookieGuardName+".moduleName="+cookieguard.ModuleName,
		"--entryPoints.web.http.middlewares="+cookieGuardRef,
		"--entryPoints.websecure.http.middlewares="+cookieGuardRef,
	)
	if v.Deployment == nil {
		v.Deployment = &traefikDeploymentValues{}
	}
	if v.Deployment.PodAnnotations == nil {
		v.Deployment.PodAnnotations = map[string]string{}
	}
	v.Deployment.PodAnnotations[cookieGuardAnnotation] = cookieguard.Hash()
}

// cookieGuardObjects are the ConfigMap with the plugin's files and the
// Middleware with g's settings.
func cookieGuardObjects(g *CookieGuard) []*unstructured.Unstructured {
	labels := map[string]any{ManagedByLabel: "hatchyard"}
	data := map[string]any{}
	for name, body := range cookieguard.Files() {
		data[name] = body
	}
	domains := make([]any, 0, len(g.Domains))
	for _, d := range g.Domains {
		domains = append(domains, d)
	}
	cm := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": cookieGuardConfigMap, "namespace": traefikNamespace, "labels": labels},
		"data":       data,
	}}
	mw := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1",
		"kind":       "Middleware",
		"metadata":   map[string]any{"name": cookieGuardName, "namespace": traefikNamespace, "labels": labels},
		"spec": map[string]any{"plugin": map[string]any{cookieGuardName: map[string]any{
			"zone":    g.Zone,
			"domains": domains,
		}}},
	}}
	return []*unstructured.Unstructured{cm, mw}
}

// middlewareGV is Traefik's group for Middleware objects.
var middlewareGV = schema.GroupVersion{Group: "traefik.io", Version: "v1alpha1"}

// applyCookieGuard applies the plugin's ConfigMap and Middleware. They go
// in before Traefik's settings name them: an entry point naming a
// middleware Traefik cannot find leaves every route on it broken.
func (k *Kube) applyCookieGuard(ctx context.Context, g *CookieGuard, log func(string)) error {
	// k3s installs Traefik's kinds a little after its API starts answering.
	if err := k.waitForKind(ctx, middlewareGV, "Middleware", log); err != nil {
		return err
	}
	if _, err := k.mapper.RESTMapping(schema.GroupKind{Group: middlewareGV.Group, Kind: "Middleware"}, middlewareGV.Version); err != nil {
		return errors.New("This cluster has no Middleware kind (traefik.io/v1alpha1), which comes with k3s's Traefik. Hatchyard needs it to stop apps from setting cookies for every workspace. Check that Traefik is installed with: kubectl -n kube-system get pods, then run again")
	}
	for _, obj := range cookieGuardObjects(g) {
		if err := k.applySystemObject(ctx, obj); err != nil {
			return err
		}
	}
	return nil
}

// dropCookieGuard removes the plugin's ConfigMap and Middleware once
// Traefik no longer uses them. Objects Hatchyard did not make are left
// alone.
func (k *Kube) dropCookieGuard(ctx context.Context) error {
	cms := k.typed.CoreV1().ConfigMaps(traefikNamespace)
	cm, err := cms.Get(ctx, cookieGuardConfigMap, metav1.GetOptions{})
	switch {
	case err == nil && cm.Labels[ManagedByLabel] == "hatchyard":
		if err := cms.Delete(ctx, cookieGuardConfigMap, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("could not remove the ConfigMap %s/%s: %s", traefikNamespace, cookieGuardConfigMap, apiReason(err))
		}
	case err != nil && !apierrors.IsNotFound(err):
		return fmt.Errorf("could not read the ConfigMap %s/%s: %s", traefikNamespace, cookieGuardConfigMap, apiReason(err))
	}
	mapping, err := k.mapper.RESTMapping(schema.GroupKind{Group: middlewareGV.Group, Kind: "Middleware"}, middlewareGV.Version)
	if err != nil {
		return nil // no Middleware kind, so no Middleware
	}
	mws := k.dyn.Resource(mapping.Resource).Namespace(traefikNamespace)
	mw, err := mws.Get(ctx, cookieGuardName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("could not read the Middleware %s/%s: %s", traefikNamespace, cookieGuardName, apiReason(err))
	case mw.GetLabels()[ManagedByLabel] != "hatchyard":
		return nil
	}
	if err := mws.Delete(ctx, cookieGuardName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("could not remove the Middleware %s/%s: %s", traefikNamespace, cookieGuardName, apiReason(err))
	}
	return nil
}

// runsCookieGuard reports whether live, Hatchyard's Traefik settings in the
// cluster, already runs this version of the cookie guard.
func runsCookieGuard(live *unstructured.Unstructured) bool {
	if live == nil {
		return false
	}
	vc, _, _ := unstructured.NestedString(live.Object, "spec", "valuesContent")
	var v struct {
		Deployment struct {
			PodAnnotations map[string]string `json:"podAnnotations"`
		} `json:"deployment"`
	}
	if vc == "" || sigsyaml.Unmarshal([]byte(vc), &v) != nil {
		return false
	}
	return v.Deployment.PodAnnotations[cookieGuardAnnotation] == cookieguard.Hash()
}

// errCookieGuardOff is the start of the error when the cookie filter could
// not be turned on and Traefik was put back.
const errCookieGuardOff = "The cookie filter could not be turned on; Traefik is back as it was."

// ApplyCookieGuard turns the cookie guard on (guard set) or off (guard nil)
// in Traefik, keeping the settings ApplyTraefikACME(email, dns) gives.
// Run it after ApplyTraefikACME, once the gateway answers.
//
// A middleware that fails to load on an entry point breaks every route on
// it, so turning the guard on is checked: Traefik must restart and settle,
// routes (a request to the gateway through Traefik) must answer, and
// Traefik's log must show no error about the plugin or its middleware. If
// any of that fails, Traefik gets its previous settings back, the guard's
// ConfigMap and Middleware are removed, and the error says so. When this
// version of the guard is already on, only the Middleware's settings are
// applied (Traefik reads them without a restart), and nothing is checked.
func ApplyCookieGuard(ctx context.Context, k *Kube, email string, dns *DNSChallenge, guard *CookieGuard, routes func(context.Context) error, log func(string)) error {
	if log == nil {
		log = func(string) {}
	}
	data, err := TraefikACME(email, dns, guard)
	if err != nil {
		return err
	}
	if err := k.waitForKind(ctx, schema.GroupVersion{Group: "helm.cattle.io", Version: "v1"}, "HelmChartConfig", log); err != nil {
		return err
	}
	obj := map[string]any{}
	if err := sigsyaml.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("could not read the Traefik settings: %v", err)
	}
	u := &unstructured.Unstructured{Object: obj}
	live := k.liveTraefikConfig(ctx, u)
	if guard == nil {
		if runsCookieGuard(live) && !sameValues(live, u) {
			before := k.traefikGeneration(ctx)
			if err := k.applySystemObject(ctx, u); err != nil {
				return err
			}
			log("Turning the cookie filter off; waiting for Traefik to restart…")
			if err := k.waitTraefikRollout(ctx, before); err != nil {
				return err
			}
		}
		return k.dropCookieGuard(ctx)
	}
	if err := k.applyCookieGuard(ctx, guard, log); err != nil {
		return err
	}
	if sameValues(live, u) {
		return nil
	}
	log("Turning on the cookie filter (cookies for " + guard.Zone + "); waiting for Traefik to restart…")
	before := k.traefikGeneration(ctx)
	err = k.applySystemObject(ctx, u)
	if err == nil {
		err = k.waitTraefikRollout(ctx, before)
	}
	if err == nil && routes != nil {
		if rerr := routes(ctx); rerr != nil {
			err = fmt.Errorf("Traefik did not route requests with the filter on: %s", guardSentence(rerr))
		}
	}
	if err == nil {
		err = k.cookieGuardLogErrors(ctx)
	}
	if err == nil {
		log("The cookie filter is on: Traefik drops cookies apps set for " + guard.Zone + ".")
		return nil
	}
	log("The cookie filter did not work (" + guardSentence(err) + "); putting Traefik back as it was…")
	if uerr := k.undoCookieGuard(ctx, u, live, email, dns); uerr != nil {
		return fmt.Errorf("The cookie filter could not be turned on (%s), and putting Traefik back failed too: %s Check Traefik with: kubectl -n kube-system get pods, and its log with: kubectl -n kube-system logs deployment/traefik", guardSentence(err), guardSentence(uerr))
	}
	return fmt.Errorf("%s %s", errCookieGuardOff, guardSentence(err))
}

// undoCookieGuard gives Traefik back the settings live had (or, with none,
// ApplyTraefikACME's without the guard), waits for it, then removes the
// guard's ConfigMap and Middleware.
func (k *Kube) undoCookieGuard(ctx context.Context, applied, live *unstructured.Unstructured, email string, dns *DNSChallenge) error {
	prev, _, _ := unstructured.NestedString(func() map[string]any {
		if live == nil {
			return nil
		}
		return live.Object
	}(), "spec", "valuesContent")
	if prev == "" {
		data, err := TraefikACME(email, dns, nil)
		if err != nil {
			return err
		}
		obj := map[string]any{}
		if err := sigsyaml.Unmarshal(data, &obj); err != nil {
			return err
		}
		prev, _, _ = unstructured.NestedString(obj, "spec", "valuesContent")
	}
	back := applied.DeepCopy()
	if err := unstructured.SetNestedField(back.Object, prev, "spec", "valuesContent"); err != nil {
		return err
	}
	before := k.traefikGeneration(ctx)
	if err := k.applySystemObject(ctx, back); err != nil {
		return err
	}
	if err := k.waitTraefikRollout(ctx, before); err != nil {
		return err
	}
	return k.dropCookieGuard(ctx)
}

// traefikPodSelector picks the Traefik pods of k3s's chart.
const traefikPodSelector = "app.kubernetes.io/name=traefik"

// cookieGuardLogErrors reads the log of each running Traefik pod and
// returns an error naming the first line that reports a problem with the
// plugin or its middleware. A log it cannot read is an error too: the
// filter stays on only when the log shows it loaded.
func (k *Kube) cookieGuardLogErrors(ctx context.Context) error {
	pods, err := k.typed.CoreV1().Pods(traefikNamespace).List(ctx, metav1.ListOptions{LabelSelector: traefikPodSelector})
	if err != nil {
		return fmt.Errorf("could not list Traefik's pods to read its log: %s", apiReason(err))
	}
	read := 0
	for _, p := range pods.Items {
		if p.DeletionTimestamp != nil {
			continue
		}
		tail := int64(2000)
		b, err := k.typed.CoreV1().Pods(traefikNamespace).GetLogs(p.Name, &corev1.PodLogOptions{TailLines: &tail}).DoRaw(ctx)
		if err != nil {
			return fmt.Errorf("could not read the log of Traefik's pod %s: %s", p.Name, apiReason(err))
		}
		read++
		if line := cookieGuardLogError(string(b)); line != "" {
			return fmt.Errorf("Traefik's log reports: %s", line)
		}
	}
	if read == 0 {
		return errors.New("no running Traefik pod was found to read its log")
	}
	return nil
}

// cookieGuardLogError is the first line of a Traefik log that reports a
// plugin failure, or an error that names the cookie guard; "" for none.
func cookieGuardLogError(log string) string {
	for _, line := range strings.Split(log, "\n") {
		l := strings.ToLower(line)
		bad := strings.Contains(l, "plugins are disabled") ||
			(strings.Contains(l, cookieGuardName) && (strings.Contains(line, " ERR ") || strings.Contains(l, "error")))
		if bad {
			line = strings.TrimSpace(line)
			if len(line) > 300 {
				line = line[:300] + "…"
			}
			return line
		}
	}
	return ""
}

// guardSentence is err's message as a sentence ending in a full stop.
func guardSentence(err error) string {
	s := strings.TrimSpace(err.Error())
	if s != "" && !strings.HasSuffix(s, ".") && !strings.HasSuffix(s, "…") {
		s += "."
	}
	return s
}
