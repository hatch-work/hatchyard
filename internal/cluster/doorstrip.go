package cluster

// The door strip: a Traefik plugin (internal/cluster/doorstrip) for the
// front door of private apps. It is always installed, cookie zone or not:
//
//   - the Middleware kube-system/doorstrip runs on the websecure entry
//     point for every route and removes every X-Hatchyard-* header a
//     visitor sends, so only the door's forwardAuth can give a private
//     app X-Hatchyard-User and X-Hatchyard-Role;
//   - each private app's own Middleware hatchyard-door-strip
//     (engine/generate/door.go) runs the same plugin on its router after
//     forwardAuth, removing the door's cookies before the request reaches
//     the app and any Set-Cookie the app sends for them.
//
// The plugin's files go into the ConfigMap kube-system/traefik-doorstrip,
// which Traefik mounts where it looks for local plugins. Nothing is
// downloaded. Its hash on Traefik's pods restarts Traefik once when the
// plugin is first installed or changes.

import (
	"context"
	"errors"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/hatch-work/hatchyard/internal/cluster/doorstrip"
)

const (
	// doorStripName is the plugin's name in Traefik's static settings, and
	// the entry point's Middleware's name.
	doorStripName = "doorstrip"
	// doorStripConfigMap holds the plugin's files, in kube-system.
	doorStripConfigMap = "traefik-doorstrip"
	// doorStripRef is how an entry point names the Middleware.
	doorStripRef = traefikNamespace + "-" + doorStripName + "@kubernetescrd"
	// doorStripAnnotation carries the plugin's hash on Traefik's pods.
	doorStripAnnotation = "hatchyard.dev/doorstrip"
	// DoorHeaderPrefix starts every header the door gives an app.
	DoorHeaderPrefix = "X-Hatchyard-"
)

// doorStripKeep are X-Hatchyard- headers that are not the door's and pass
// the entry point: the console's own marker of requests its page makes.
var doorStripKeep = []string{"X-Hatchyard-Passive"}

// addDoorStrip adds the plugin to Traefik's values: the mount, the plugin
// in the static settings and its hash on the pods. The entry point's
// middlewares are set by TraefikACME, after every plugin is added.
func addDoorStrip(v *traefikValues) {
	v.Volumes = append(v.Volumes, traefikVolume{
		Name:      doorStripConfigMap,
		MountPath: "/plugins-local/src/" + doorstrip.ModuleName,
		Type:      "configMap",
	})
	v.AdditionalArguments = append(v.AdditionalArguments,
		"--experimental.localPlugins."+doorStripName+".moduleName="+doorstrip.ModuleName)
	if v.Deployment == nil {
		v.Deployment = &traefikDeploymentValues{}
	}
	if v.Deployment.PodAnnotations == nil {
		v.Deployment.PodAnnotations = map[string]string{}
	}
	v.Deployment.PodAnnotations[doorStripAnnotation] = doorstrip.Hash()
}

// doorStripObjects are the ConfigMap with the plugin's files and the entry
// point's Middleware.
func doorStripObjects() []*unstructured.Unstructured {
	labels := map[string]any{ManagedByLabel: "hatchyard"}
	data := map[string]any{}
	for name, body := range doorstrip.Files() {
		data[name] = body
	}
	keep := make([]any, 0, len(doorStripKeep))
	for _, k := range doorStripKeep {
		keep = append(keep, k)
	}
	cm := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": doorStripConfigMap, "namespace": traefikNamespace, "labels": labels},
		"data":       data,
	}}
	mw := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1",
		"kind":       "Middleware",
		"metadata":   map[string]any{"name": doorStripName, "namespace": traefikNamespace, "labels": labels},
		"spec": map[string]any{"plugin": map[string]any{doorStripName: map[string]any{
			"headerPrefix": DoorHeaderPrefix,
			"keep":         keep,
		}}},
	}}
	return []*unstructured.Unstructured{cm, mw}
}

// applyDoorStrip applies the plugin's ConfigMap and Middleware. They go in
// before Traefik's settings name them: an entry point naming a middleware
// Traefik cannot find leaves every route on it broken.
func (k *Kube) applyDoorStrip(ctx context.Context) error {
	// k3s registers Traefik's kinds with the Helm ones; the wait for those
	// has said it waits already.
	if err := k.waitForKind(ctx, middlewareGV, "Middleware", func(string) {}); err != nil {
		return err
	}
	if _, err := k.mapper.RESTMapping(schema.GroupKind{Group: middlewareGV.Group, Kind: "Middleware"}, middlewareGV.Version); err != nil {
		return errors.New("This cluster has no Middleware kind (traefik.io/v1alpha1), which comes with k3s's Traefik. Hatchyard needs it for the sign-in of private apps. Check that Traefik is installed with: kubectl -n kube-system get pods, then run again")
	}
	for _, obj := range doorStripObjects() {
		if err := k.applySystemObject(ctx, obj); err != nil {
			return err
		}
	}
	return nil
}
