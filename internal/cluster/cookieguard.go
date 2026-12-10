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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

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

// ipNameSuffixes are services whose names carry an IP address. A server
// named under one has no parent domain of its own.
var ipNameSuffixes = []string{"sslip.io", "nip.io", "xip.io", "traefik.me", "localtest.me"}

// CookieGuard is what the cookie guard protects: the zone every workspace
// shares and this server's own workspace domains.
type CookieGuard struct {
	Zone    string
	Domains []string
}

// CookieGuardFor is the cookie guard for a server named domain (its
// --domain), and movingFrom, its old name while a move is not finished. The
// zone is domain's parent: acme.example.com gives example.com. It is nil,
// so no guard, in IP mode, for a name of two labels (its parent is a
// top-level domain, which browsers already refuse cookies for), and for a
// name that embeds an IP address (sslip.io and the like), whose parent
// nobody here owns.
func CookieGuardFor(ipMode bool, domain, movingFrom string) *CookieGuard {
	domain = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
	if ipMode || domain == "" {
		return nil
	}
	for _, s := range ipNameSuffixes {
		if domain == s || strings.HasSuffix(domain, "."+s) {
			return nil
		}
	}
	_, zone, ok := strings.Cut(domain, ".")
	if !ok || !strings.Contains(zone, ".") {
		return nil
	}
	g := &CookieGuard{Zone: zone, Domains: []string{domain}}
	movingFrom = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(movingFrom)), ".")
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
