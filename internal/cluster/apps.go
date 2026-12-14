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
	"slices"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"

	"github.com/hatch-work/hatchyard/internal/podsecurity"
)

// Labels on app objects. They match internal/engine/generate.
const (
	AppLabel       = "hatchyard.dev/app"
	ManagedByLabel = "app.kubernetes.io/managed-by"
	// DataKeptLabel ("true") marks the volumes and namespace of a removed
	// app whose data is kept. Nothing deletes them on its own: they stay
	// until the app is removed again with purge.
	DataKeptLabel = "hatchyard.dev/data-kept"
	// DeleteAfterLabel is the legacy mark older versions put on kept data,
	// with a day after which they deleted it. Servers upgraded from them
	// still carry it. Nothing acts on its day any more; it counts as kept
	// data and is cleared with DataKeptLabel.
	DeleteAfterLabel = "hatchyard.dev/delete-after"
	// AppNamespacePrefix starts every app namespace.
	AppNamespacePrefix = "app-"
	// AppIDLabel holds the app record's id on the app's namespace and on
	// every object the engine applies. Ownership, kept data and pruning go
	// by it, never by the app's name.
	AppIDLabel = "hatchyard.dev/app-id"
)

var appIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ownedNamespace looks ns up and checks it is the app's: made by
// Hatchyard and labelled with this app id. found is false when there is no
// such namespace. A namespace someone else owns is an error, and nothing
// in it is touched.
func (k *Kube) ownedNamespace(ctx context.Context, ns, appID string) (bool, error) {
	if !appNamespaceRe.MatchString(ns) || reservedNamespace(ns) {
		return false, fmt.Errorf("%s is not an app namespace (app-<name>)", ns)
	}
	if !appIDRe.MatchString(appID) {
		return false, fmt.Errorf("%q is not an app id", appID)
	}
	got, err := k.typed.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("could not look up namespace %s: %w", ns, err)
	}
	if got.Labels[ManagedByLabel] != "hatchyard" || got.Labels[AppIDLabel] != appID {
		return false, fmt.Errorf("namespace %s is not this app's (another app, or not made by Hatchyard), so Hatchyard leaves it alone", ns)
	}
	return true, nil
}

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
// stricter is never lowered. An existing namespace is raised to enforce
// restricted only when every pod running there meets it; otherwise it
// keeps enforcing baseline, warn and audit go to restricted, and held
// says why (heldLevel). A namespace of the same name that Hatchyard
// did not make for this app is refused, and so is one made for an earlier
// app of the same name (another app id), even when it only holds that
// app's kept data: a new app never takes over another's volumes.
func (k *Kube) EnsureAppNamespace(ctx context.Context, ns, appID string, labels map[string]string) (held string, err error) {
	if !appNamespaceRe.MatchString(ns) || reservedNamespace(ns) {
		return "", fmt.Errorf("%s is not an app namespace (app-<name>)", ns)
	}
	if !appIDRe.MatchString(appID) {
		return "", fmt.Errorf("%q is not an app id", appID)
	}
	if _, ok := labels[AppIDLabel]; ok {
		return "", fmt.Errorf("the app namespace's %s label is set from the app id only", AppIDLabel)
	}
	for key, v := range labels {
		allowed, ok := appNamespaceLabels[key]
		if !ok {
			return "", fmt.Errorf("the app namespace may not carry the label %s", key)
		}
		if allowed != nil && !allowed[v] {
			return "", fmt.Errorf("the app namespace label %s may not be %q", key, v)
		}
	}
	app := labels[AppLabel]
	if labels[ManagedByLabel] != "hatchyard" || app == "" || labels[podSecurityEnforce] == "" {
		return "", errors.New("the app namespace needs the managed-by, app and pod security enforce labels")
	}
	nss := k.typed.CoreV1().Namespaces()
	got, err := nss.Get(ctx, ns, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		l := make(map[string]string, len(labels)+1)
		for key, v := range labels {
			l[key] = v
		}
		l[AppIDLabel] = appID
		_, err = nss.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: l}}, metav1.CreateOptions{FieldManager: fieldManager})
		if err != nil {
			return "", fmt.Errorf("could not create namespace %s: %w", ns, err)
		}
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("could not look up namespace %s: %w", ns, err)
	}
	if got.Status.Phase == corev1.NamespaceTerminating {
		return "", fmt.Errorf("namespace %s is still being deleted. Wait a minute and try again", ns)
	}
	if got.Labels[ManagedByLabel] != "hatchyard" || got.Labels[AppLabel] != app {
		return "", fmt.Errorf("namespace %s already exists and is not app %s's; choose another app name", ns, app)
	}
	if got.Labels[AppIDLabel] != appID {
		if keptData(got.Labels) {
			return "", fmt.Errorf("the name %s is taken: an earlier app named %s was removed and its data is kept. Choose another app name, or remove that app again with its data deleted (purge) to free the name", app, app)
		}
		return "", fmt.Errorf("the name %s is taken by an earlier app named %s. Choose another app name, or remove that app with its data deleted (purge) to free the name", app, app)
	}
	if got.Labels == nil {
		got.Labels = map[string]string{}
	}
	if held, err = k.heldLevel(ctx, ns, got.Labels[podSecurityEnforce], labels[podSecurityEnforce]); err != nil {
		return "", err
	}
	for key, v := range labels {
		if strings.HasPrefix(key, podSecurityPrefix) {
			if old, ok := podSecurityRank[got.Labels[key]]; ok && old > podSecurityRank[v] {
				continue // never lower
			}
		}
		if key == podSecurityEnforce && held != "" {
			// Held below restricted, never below baseline; warn and
			// audit still rise, since they refuse nothing.
			if r, ok := podSecurityRank[got.Labels[key]]; !ok || r < podSecurityRank[podsecurity.BaselineLevel] {
				got.Labels[key] = podsecurity.BaselineLevel
			}
			continue
		}
		got.Labels[key] = v
	}
	delete(got.Labels, DataKeptLabel)
	delete(got.Labels, DeleteAfterLabel)
	if _, err := nss.Update(ctx, got, metav1.UpdateOptions{FieldManager: fieldManager}); err != nil {
		return "", fmt.Errorf("could not label namespace %s: %w", ns, err)
	}
	return held, nil
}

// heldLevel says why the pod security level an existing namespace
// enforces (old) is not raised to restricted (want): a pod running there,
// or a pod template that can start one, does not meet it, and admission
// would refuse that pod's next start. "" when the level is not raised to
// restricted, or everything meets it. The templates are those of every
// Deployment, ReplicaSet (old ones scaled to 0 too: a rollback scales one
// up again), StatefulSet and Argo Rollout in the namespace.
//
// It lists after EnsureAppNamespace's fresh read of the namespace. A pod
// or workload made between these lists and the label update is not
// checked: the race is small (the install's own run makes the only
// changes there), and such a pod is refused at its next start, which the
// namespace's warn label had already shown.
//
// Admission checks new pods only, so raising the level never touches a
// running one; holding it back keeps the app able to restart.
func (k *Kube) heldLevel(ctx context.Context, ns, old, want string) (string, error) {
	if want != podsecurity.RestrictedLevel || podSecurityRank[old] >= podSecurityRank[want] {
		return "", nil
	}
	objs, err := k.podHolders(ctx, ns)
	if err != nil {
		return "", err
	}
	var why []string
	for _, o := range objs {
		if msgs := podsecurity.RestrictedPod(o.doc); len(msgs) > 0 {
			why = append(why, fmt.Sprintf("%s %s: %s", o.kind, o.name, strings.Join(msgs, "; ")))
		}
	}
	if len(why) == 0 {
		return "", nil
	}
	sort.Strings(why)
	return fmt.Sprintf("namespace %s keeps pod security %s enforced, warning and auditing at %s, because these do not meet %s: %s",
		ns, orBaseline(old), want, want, strings.Join(why, " | ")), nil
}

// podHolder is an object that runs or starts pods, as plain maps.
type podHolder struct {
	kind, name string
	doc        map[string]any
}

// podHolders are the namespace's pods that have not finished, and every
// Deployment, ReplicaSet, StatefulSet and Argo Rollout in it.
func (k *Kube) podHolders(ctx context.Context, ns string) ([]podHolder, error) {
	var out []podHolder
	add := func(kind, name string, obj any) error {
		doc, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if err != nil {
			return err
		}
		doc["kind"] = kind
		out = append(out, podHolder{kind: kind, name: name, doc: doc})
		return nil
	}
	listErr := func(what string, err error) error {
		return fmt.Errorf("could not list the %s of namespace %s: %w", what, ns, err)
	}
	opts := metav1.ListOptions{}
	pods, err := k.typed.CoreV1().Pods(ns).List(ctx, opts)
	if err != nil {
		return nil, listErr("pods", err)
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue // finished: it never starts again
		}
		if err := add("Pod", p.Name, p); err != nil {
			return nil, err
		}
	}
	apps := k.typed.AppsV1()
	deps, err := apps.Deployments(ns).List(ctx, opts)
	if err != nil {
		return nil, listErr("deployments", err)
	}
	for i := range deps.Items {
		if err := add("Deployment", deps.Items[i].Name, &deps.Items[i]); err != nil {
			return nil, err
		}
	}
	rss, err := apps.ReplicaSets(ns).List(ctx, opts)
	if err != nil {
		return nil, listErr("replica sets", err)
	}
	for i := range rss.Items {
		if err := add("ReplicaSet", rss.Items[i].Name, &rss.Items[i]); err != nil {
			return nil, err
		}
	}
	sts, err := apps.StatefulSets(ns).List(ctx, opts)
	if err != nil {
		return nil, listErr("stateful sets", err)
	}
	for i := range sts.Items {
		if err := add("StatefulSet", sts.Items[i].Name, &sts.Items[i]); err != nil {
			return nil, err
		}
	}
	ros, err := k.dyn.Resource(rolloutGVR).Namespace(ns).List(ctx, opts)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, listErr("rollouts", err)
	}
	if ros != nil {
		for _, r := range ros.Items {
			doc := r.UnstructuredContent()
			doc["kind"] = "Rollout"
			out = append(out, podHolder{kind: "Rollout", name: r.GetName(), doc: doc})
		}
	}
	return out, nil
}

// orBaseline is a namespace's enforced level as it reads: baseline when
// the label is missing (EnsureAppNamespace always sets one).
func orBaseline(level string) string {
	if level == "" {
		return podsecurity.BaselineLevel
	}
	return level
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
		if ing.Namespace == gatewayNamespace && slices.Contains(gatewayIngresses(), ing.Name) {
			// The waker routes the hosts of sleeping apps for a while,
			// and the door the sign-in pages of private apps (each on
			// its public Ingress or its tunnel one); each host
			// is still in its app's own Ingress, which counts.
			continue
		}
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
	return ListNodeIPs(ctx, k.typed)
}

// ListNodeIPs is NodeIPs for any client: the recipe engine and the
// builder share it, so both block the same addresses.
func ListNodeIPs(ctx context.Context, c kubernetes.Interface) ([]string, error) {
	list, err := c.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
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

// middlewareGVR is Traefik's Middleware: an app's allow list
// (generate.AllowList) is one.
var middlewareGVR = middlewareGV.WithResource("middlewares")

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
