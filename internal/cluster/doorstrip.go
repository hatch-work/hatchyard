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
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	sigsyaml "sigs.k8s.io/yaml"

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

// stripAnnotation is the door strip's version Hatchyard's Traefik settings
// in the cluster (live) run; "" when they do not run it.
func stripAnnotation(live *unstructured.Unstructured) string {
	if live == nil {
		return ""
	}
	vc, _, _ := unstructured.NestedString(live.Object, "spec", "valuesContent")
	var v struct {
		Deployment struct {
			PodAnnotations map[string]string `json:"podAnnotations"`
		} `json:"deployment"`
	}
	if vc == "" || sigsyaml.Unmarshal([]byte(vc), &v) != nil {
		return ""
	}
	return v.Deployment.PodAnnotations[doorStripAnnotation]
}

// waitDoorStripLoaded waits up to k.guardWait for the log of every running
// Traefik pod to say it loaded its plugins ("Plugins loaded."), and stops
// at once on a line that says it could not (then no plugin middleware is
// built, and every route on the websecure entry point fails). The strip's
// own "on" line is not waited for: Traefik builds the entry point's
// middleware only once a route uses it, which on a new server is later.
// With no Traefik pod to read (it rolled out, so there is one on a real
// cluster) there is nothing to check.
func (k *Kube) waitDoorStripLoaded(ctx context.Context) error {
	deadline := time.NewTimer(k.guardWait)
	defer deadline.Stop()
	t := time.NewTicker(k.poll)
	defer t.Stop()
	for {
		done, err := k.doorStripLoaded(ctx)
		if done {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return err
		case <-t.C:
		}
	}
}

// doorStripLoaded checks the running Traefik pods once, as
// cookieGuardBuilt does.
func (k *Kube) doorStripLoaded(ctx context.Context) (bool, error) {
	pods, err := k.typed.CoreV1().Pods(traefikNamespace).List(ctx, metav1.ListOptions{LabelSelector: traefikPodSelector})
	if err != nil {
		return false, fmt.Errorf("could not list Traefik's pods to read their log: %s", apiReason(err))
	}
	var missing error
	for _, p := range pods.Items {
		if p.DeletionTimestamp != nil {
			continue
		}
		limit := int64(podLogLimit)
		log, err := k.readTraefikLog(ctx, p.Name, &corev1.PodLogOptions{LimitBytes: &limit})
		if err != nil {
			missing = fmt.Errorf("could not read the log of Traefik's pod %s: %s", p.Name, apiReason(err))
			continue
		}
		loaded, failure := readStripLog(log)
		switch {
		case failure != "":
			return true, fmt.Errorf("the log of Traefik's pod %s reports: %s", p.Name, shortLine(failure))
		case !loaded:
			missing = fmt.Errorf("the log of Traefik's pod %s does not say it loaded its plugins (no \"Plugins loaded.\" line) within %s", p.Name, k.guardWait)
		}
	}
	return missing == nil, missing
}

// readStripLog reads a Traefik log: whether it loaded its plugins, and a
// line that says the plugins, or the strip, failed.
func readStripLog(log string) (loaded bool, failure string) {
	for _, raw := range strings.Split(ansiCode.ReplaceAllString(log, ""), "\n") {
		line := strings.TrimSpace(raw)
		l := strings.ToLower(line)
		switch {
		case line == "":
		case strings.Contains(l, "plugins are disabled") || strings.Contains(l, "failed to create plugin builder") ||
			(strings.Contains(l, "plugin:") && strings.Contains(l, doorStripName)):
			if failure == "" {
				failure = line
			}
		case strings.Contains(l, "plugins loaded"):
			loaded = true
		}
	}
	return loaded, failure
}

// undoDoorStrip gives Traefik the settings applied less the door strip,
// and says so: every app but the private ones works again, and those
// cannot be opened (their own strip middleware has no plugin) until the
// strip loads. cause is why it was taken out.
func (k *Kube) undoDoorStrip(ctx context.Context, applied *unstructured.Unstructured, email string, dns *DNSChallenge, guard bool, tun *traefikTunnel, cause error) error {
	var g *CookieGuard
	if guard {
		g = &CookieGuard{}
	}
	data, err := traefikACME(email, dns, g, false, tun)
	if err != nil {
		return err
	}
	obj := map[string]any{}
	if err := sigsyaml.Unmarshal(data, &obj); err != nil {
		return err
	}
	prev, _, _ := unstructured.NestedString(obj, "spec", "valuesContent")
	back := applied.DeepCopy()
	if err := unstructured.SetNestedField(back.Object, prev, "spec", "valuesContent"); err != nil {
		return err
	}
	before := k.traefikGeneration(ctx)
	err = k.applySystemObject(ctx, back)
	if err == nil {
		err = k.waitTraefikRollout(ctx, before)
	}
	if err != nil {
		return fmt.Errorf("Traefik could not load the door strip (%s), and taking it out again failed too: %s Check Traefik with: kubectl -n kube-system get pods, and its log with: kubectl -n kube-system logs deployment/traefik", guardSentence(cause), guardSentence(err))
	}
	return fmt.Errorf("Traefik could not load the door strip, which signs people in to private apps: %s Traefik runs without it again, so every other app works, but private apps cannot be opened. Check Traefik's log with: kubectl -n kube-system logs deployment/traefik, then run the upgrade again", guardSentence(cause))
}
