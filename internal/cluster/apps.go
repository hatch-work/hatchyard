package cluster

// What the deploy engine (internal/engine) needs from the cluster for
// recipe apps, beyond Apply: the app's namespace, the hosts and node
// addresses it must check against, waiting for the app to be ready, and
// removing it while keeping its data for a while.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// Labels on app objects. They match internal/engine/generate.
const (
	AppLabel       = "hatchyard.dev/app"
	ManagedByLabel = "app.kubernetes.io/managed-by"
	// DeleteAfterLabel marks a kept volume (and its namespace) with the day
	// after which the sweep deletes it, as YYYY-MM-DD.
	DeleteAfterLabel = "hatchyard.dev/delete-after"
	// AppNamespacePrefix starts every app namespace.
	AppNamespacePrefix = "app-"
)

// RetainDays is how long a removed app's volumes are kept.
const RetainDays = 7

var appNamespaceRe = regexp.MustCompile(`^app-[a-z0-9]([a-z0-9-]{0,57}[a-z0-9])?$`)

// appNamespaceLabels are the only labels EnsureAppNamespace sets, with the
// values each may take ("" means any label value).
var appNamespaceLabels = map[string]map[string]bool{
	podSecurityEnforce:          {"baseline": true, "restricted": true},
	podSecurityPrefix + "warn":  {"baseline": true, "restricted": true},
	podSecurityPrefix + "audit": {"baseline": true, "restricted": true},
	ManagedByLabel:              {"hatchyard": true},
	AppLabel:                    nil,
}

// EnsureAppNamespace creates or updates a recipe app's namespace with the
// generator's labels. It is the one closed exception to Apply's rule that
// nothing applied may set pod security labels: the namespace must be
// app-<name>, the labels may only be the pod security levels (baseline or
// restricted), managed-by hatchyard and the app label, and a level already
// stricter is never lowered. A namespace of the same name that Hatchyard
// did not make for this app is refused.
func (k *Kube) EnsureAppNamespace(ctx context.Context, ns string, labels map[string]string) error {
	if !appNamespaceRe.MatchString(ns) || reservedNamespace(ns) {
		return fmt.Errorf("%s is not an app namespace (app-<name>)", ns)
	}
	for key, v := range labels {
		allowed, ok := appNamespaceLabels[key]
		if !ok {
			return fmt.Errorf("the app namespace may not carry the label %s", key)
		}
		if allowed != nil && !allowed[v] {
			return fmt.Errorf("the app namespace label %s may not be %q", key, v)
		}
	}
	app := labels[AppLabel]
	if labels[ManagedByLabel] != "hatchyard" || app == "" || labels[podSecurityEnforce] == "" {
		return errors.New("the app namespace needs the managed-by, app and pod security enforce labels")
	}
	nss := k.typed.CoreV1().Namespaces()
	got, err := nss.Get(ctx, ns, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		l := make(map[string]string, len(labels))
		for key, v := range labels {
			l[key] = v
		}
		_, err = nss.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: l}}, metav1.CreateOptions{FieldManager: fieldManager})
		if err != nil {
			return fmt.Errorf("could not create namespace %s: %w", ns, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("could not look up namespace %s: %w", ns, err)
	}
	if got.Status.Phase == corev1.NamespaceTerminating {
		return fmt.Errorf("namespace %s is still being deleted. Wait a minute and try again", ns)
	}
	if got.Labels[ManagedByLabel] != "hatchyard" || got.Labels[AppLabel] != app {
		return fmt.Errorf("namespace %s already exists and is not app %s's; choose another app name", ns, app)
	}
	if got.Labels == nil {
		got.Labels = map[string]string{}
	}
	for key, v := range labels {
		if strings.HasPrefix(key, podSecurityPrefix) {
			if old, ok := podSecurityRank[got.Labels[key]]; ok && old > podSecurityRank[v] {
				continue // never lower
			}
		}
		got.Labels[key] = v
	}
	delete(got.Labels, DeleteAfterLabel)
	if _, err := nss.Update(ctx, got, metav1.UpdateOptions{FieldManager: fieldManager}); err != nil {
		return fmt.Errorf("could not label namespace %s: %w", ns, err)
	}
	return nil
}

// IngressHost is one host an Ingress in the cluster serves.
type IngressHost struct {
	Namespace, Name, Host string
}

// IngressHosts lists every host every Ingress in the cluster serves, in
// rules and in TLS, so a new app cannot take one.
func (k *Kube) IngressHosts(ctx context.Context) ([]IngressHost, error) {
	list, err := k.typed.NetworkingV1().Ingresses("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("could not list the cluster's ingresses: %w", err)
	}
	var out []IngressHost
	for _, ing := range list.Items {
		seen := map[string]bool{}
		add := func(h string) {
			h = strings.ToLower(strings.TrimSuffix(h, "."))
			if h != "" && !seen[h] {
				seen[h] = true
				out = append(out, IngressHost{Namespace: ing.Namespace, Name: ing.Name, Host: h})
			}
		}
		for _, r := range ing.Spec.Rules {
			add(r.Host)
		}
		for _, t := range ing.Spec.TLS {
			for _, h := range t.Hosts {
				add(h)
			}
		}
	}
	return out, nil
}

// NodeIPs lists the addresses of the cluster's nodes (internal and
// external), which app pods may not reach.
func (k *Kube) NodeIPs(ctx context.Context) ([]string, error) {
	list, err := k.typed.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("could not list the cluster's nodes: %w", err)
	}
	seen := map[string]bool{}
	var out []string
	for _, n := range list.Items {
		for _, a := range n.Status.Addresses {
			if a.Type != corev1.NodeInternalIP && a.Type != corev1.NodeExternalIP {
				continue
			}
			if ip := net.ParseIP(a.Address); ip != nil && !seen[ip.String()] {
				seen[ip.String()] = true
				out = append(out, ip.String())
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

var rolloutGVR = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "rollouts"}

// AppReady reports whether the app's workload (a Deployment, or an Argo
// Rollout for blue/green) has every replica of its newest version ready,
// with a short sentence on where it stands.
func (k *Kube) AppReady(ctx context.Context, ns, name, kind string) (bool, string, error) {
	switch kind {
	case "Deployment":
		d, err := k.typed.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, "", fmt.Errorf("could not read deployment %s: %w", name, err)
		}
		want := int32(1)
		if d.Spec.Replicas != nil {
			want = *d.Spec.Replicas
		}
		st := d.Status
		msg := fmt.Sprintf("%d of %d ready", st.ReadyReplicas, want)
		ok := st.ObservedGeneration >= d.Generation && st.UpdatedReplicas >= want && st.AvailableReplicas >= want && st.ReadyReplicas >= want
		return ok, msg, nil
	case "Rollout":
		u, err := k.dyn.Resource(rolloutGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, "", fmt.Errorf("could not read rollout %s: %w", name, err)
		}
		phase, _, _ := unstructuredString(u.Object, "status", "phase")
		msg, _, _ := unstructuredString(u.Object, "status", "message")
		if phase == "" {
			phase = "starting"
		}
		return phase == "Healthy", strings.TrimSpace(phase + " " + msg), nil
	}
	return false, "", fmt.Errorf("Hatchyard cannot wait for a %s", kind)
}

func unstructuredString(obj map[string]any, path ...string) (string, bool, error) {
	cur := any(obj)
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return "", false, nil
		}
		cur = m[p]
	}
	s, ok := cur.(string)
	return s, ok, nil
}

// AppLogTail returns the last lines of the newest pod of the app,
// scrubbed of secret-looking tokens, or "" when there is none.
func (k *Kube) AppLogTail(ctx context.Context, ns, app string, lines int) string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), logReadTimeout)
	defer cancel()
	pods, err := k.typed.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: AppLabel + "=" + app})
	if err != nil || len(pods.Items) == 0 {
		return ""
	}
	items := pods.Items
	sort.Slice(items, func(a, b int) bool { return items[a].CreationTimestamp.After(items[b].CreationTimestamp.Time) })
	tail := int64(lines)
	opts := &corev1.PodLogOptions{TailLines: &tail}
	var raw []byte
	if k.podLog != nil {
		raw, err = k.podLog(ctx, ns, items[0].Name, opts)
	} else {
		raw, err = k.typed.CoreV1().Pods(ns).GetLogs(items[0].Name, opts).DoRaw(ctx)
	}
	if err != nil {
		return ""
	}
	return scrubLog(strings.TrimRight(string(raw), "\n"))
}

// RemoveApp deletes everything Hatchyard made in an app namespace. With
// purge it deletes the namespace and its volumes at once. Without, the
// volumes stay, labelled with the day after which SweepRetained deletes
// them, and the namespace stays with them.
func (k *Kube) RemoveApp(ctx context.Context, ns string, purge bool, now time.Time) error {
	if !appNamespaceRe.MatchString(ns) {
		return fmt.Errorf("%s is not an app namespace (app-<name>)", ns)
	}
	if purge {
		return k.DeleteNamespace(ctx, ns)
	}
	sel := metav1.ListOptions{LabelSelector: ManagedByLabel + "=hatchyard"}
	bg := metav1.DeletePropagationBackground
	del := metav1.DeleteOptions{PropagationPolicy: &bg}
	gone := func(err error) error {
		if err == nil || apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	c := k.typed
	steps := []struct {
		what string
		run  func() error
	}{
		{"rollouts", func() error {
			list, err := k.dyn.Resource(rolloutGVR).Namespace(ns).List(ctx, sel)
			if err != nil {
				return gone(err) // the kind may not exist on this cluster
			}
			for _, o := range list.Items {
				if err := gone(k.dyn.Resource(rolloutGVR).Namespace(ns).Delete(ctx, o.GetName(), del)); err != nil {
					return err
				}
			}
			return nil
		}},
		{"deployments", func() error {
			list, err := c.AppsV1().Deployments(ns).List(ctx, sel)
			if err != nil {
				return err
			}
			for _, o := range list.Items {
				if err := gone(c.AppsV1().Deployments(ns).Delete(ctx, o.Name, del)); err != nil {
					return err
				}
			}
			return nil
		}},
		{"ingresses", func() error {
			list, err := c.NetworkingV1().Ingresses(ns).List(ctx, sel)
			if err != nil {
				return err
			}
			for _, o := range list.Items {
				if err := gone(c.NetworkingV1().Ingresses(ns).Delete(ctx, o.Name, del)); err != nil {
					return err
				}
			}
			return nil
		}},
		{"services", func() error {
			list, err := c.CoreV1().Services(ns).List(ctx, sel)
			if err != nil {
				return err
			}
			for _, o := range list.Items {
				if err := gone(c.CoreV1().Services(ns).Delete(ctx, o.Name, del)); err != nil {
					return err
				}
			}
			return nil
		}},
		{"secrets", func() error {
			list, err := c.CoreV1().Secrets(ns).List(ctx, sel)
			if err != nil {
				return err
			}
			for _, o := range list.Items {
				if err := gone(c.CoreV1().Secrets(ns).Delete(ctx, o.Name, del)); err != nil {
					return err
				}
			}
			return nil
		}},
		{"config maps", func() error {
			list, err := c.CoreV1().ConfigMaps(ns).List(ctx, sel)
			if err != nil {
				return err
			}
			for _, o := range list.Items {
				if err := gone(c.CoreV1().ConfigMaps(ns).Delete(ctx, o.Name, del)); err != nil {
					return err
				}
			}
			return nil
		}},
		{"service accounts", func() error {
			list, err := c.CoreV1().ServiceAccounts(ns).List(ctx, sel)
			if err != nil {
				return err
			}
			for _, o := range list.Items {
				if err := gone(c.CoreV1().ServiceAccounts(ns).Delete(ctx, o.Name, del)); err != nil {
					return err
				}
			}
			return nil
		}},
		{"network policies", func() error {
			list, err := c.NetworkingV1().NetworkPolicies(ns).List(ctx, sel)
			if err != nil {
				return err
			}
			for _, o := range list.Items {
				if err := gone(c.NetworkingV1().NetworkPolicies(ns).Delete(ctx, o.Name, del)); err != nil {
					return err
				}
			}
			return nil
		}},
	}
	for _, s := range steps {
		if err := s.run(); err != nil {
			return fmt.Errorf("could not delete the app's %s in namespace %s: %w", s.what, ns, err)
		}
	}
	return k.markRetained(ctx, ns, now.AddDate(0, 0, RetainDays))
}

// markRetained labels the namespace's volumes and the namespace itself
// with the day after which they go.
func (k *Kube) markRetained(ctx context.Context, ns string, until time.Time) error {
	day := until.UTC().Format("2006-01-02")
	patch := []byte(fmt.Sprintf(`{"metadata":{"labels":{%q:%q}}}`, DeleteAfterLabel, day))
	pvcs := k.typed.CoreV1().PersistentVolumeClaims(ns)
	list, err := pvcs.List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("could not list the storage volumes in namespace %s: %w", ns, err)
	}
	for _, p := range list.Items {
		if _, err := pvcs.Patch(ctx, p.Name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager}); err != nil {
			return fmt.Errorf("could not mark storage volume %s to be kept: %w", p.Name, err)
		}
	}
	if _, err := k.typed.CoreV1().Namespaces().Patch(ctx, ns, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager}); err != nil {
		return fmt.Errorf("could not mark namespace %s to be kept: %w", ns, err)
	}
	return nil
}

// KeepAppData takes the delete-after mark off an app's volumes, for an
// install over data kept from an earlier remove.
func (k *Kube) KeepAppData(ctx context.Context, ns string) error {
	patch := []byte(fmt.Sprintf(`{"metadata":{"labels":{%q:null}}}`, DeleteAfterLabel))
	pvcs := k.typed.CoreV1().PersistentVolumeClaims(ns)
	list, err := pvcs.List(ctx, metav1.ListOptions{LabelSelector: DeleteAfterLabel})
	if err != nil {
		return fmt.Errorf("could not list the storage volumes in namespace %s: %w", ns, err)
	}
	for _, p := range list.Items {
		if _, err := pvcs.Patch(ctx, p.Name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager}); err != nil {
			return fmt.Errorf("could not keep storage volume %s: %w", p.Name, err)
		}
	}
	return nil
}

// SweepRetained deletes the kept app namespaces (with their volumes) whose
// day has passed, and returns their names. Only namespaces named app-<name>,
// made by Hatchyard and marked by RemoveApp are touched.
func (k *Kube) SweepRetained(ctx context.Context, now time.Time) ([]string, error) {
	list, err := k.typed.CoreV1().Namespaces().List(ctx, metav1.ListOptions{LabelSelector: DeleteAfterLabel + "," + ManagedByLabel + "=hatchyard"})
	if err != nil {
		return nil, fmt.Errorf("could not list the kept app namespaces: %w", err)
	}
	today := now.UTC().Format("2006-01-02")
	var out []string
	for _, ns := range list.Items {
		day := ns.Labels[DeleteAfterLabel]
		if !appNamespaceRe.MatchString(ns.Name) || day == "" || day >= today {
			continue
		}
		if err := k.DeleteNamespace(ctx, ns.Name); err != nil {
			return out, err
		}
		out = append(out, ns.Name)
	}
	return out, nil
}
