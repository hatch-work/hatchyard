package cluster

// What backups need from the cluster (internal/backup.Cluster): Secrets,
// network policies, the fenced backup namespace and who can reach it,
// pods that wait for commands, exec with streamed stdin and stdout, and
// scaling an app down and up for a restore.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/hatch-work/hatchyard/internal/backup/iopod"
)

// backupPodStart is how long a backup pod may take to be scheduled and
// to pull its image.
const backupPodStart = 5 * time.Minute

// SecretData is the data of Secret ns/name, or nil when there is none.
func (k *Kube) SecretData(ctx context.Context, ns, name string) (map[string][]byte, error) {
	s, err := k.typed.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.Data, nil
}

// PutSecret creates or replaces Secret ns/name with data.
func (k *Kube) PutSecret(ctx context.Context, ns, name string, data map[string][]byte) error {
	secrets := k.typed.CoreV1().Secrets(ns)
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{ManagedByLabel: "hatchyard"}},
		Type:       corev1.SecretTypeOpaque,
		Data:       data,
	}
	_, err := secrets.Create(ctx, s, metav1.CreateOptions{FieldManager: fieldManager})
	if apierrors.IsAlreadyExists(err) {
		_, err = secrets.Update(ctx, s, metav1.UpdateOptions{FieldManager: fieldManager})
	}
	return err
}

// DeleteSecret deletes Secret ns/name; one that is not there is fine.
func (k *Kube) DeleteSecret(ctx context.Context, ns, name string) error {
	err := k.typed.CoreV1().Secrets(ns).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// ApplyNetworkPolicy creates or replaces np.
func (k *Kube) ApplyNetworkPolicy(ctx context.Context, np *networkingv1.NetworkPolicy) error {
	c := k.typed.NetworkingV1().NetworkPolicies(np.Namespace)
	_, err := c.Create(ctx, np, metav1.CreateOptions{FieldManager: fieldManager})
	if apierrors.IsAlreadyExists(err) {
		live, gerr := c.Get(ctx, np.Name, metav1.GetOptions{})
		if gerr != nil {
			return gerr
		}
		np.ResourceVersion = live.ResourceVersion
		_, err = c.Update(ctx, np, metav1.UpdateOptions{FieldManager: fieldManager})
	}
	return err
}

// PodFor is a running, ready pod in ns matching selector.
func (k *Kube) PodFor(ctx context.Context, ns, selector string) (string, error) {
	pods, err := k.typed.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return "", err
	}
	for _, p := range pods.Items {
		if p.Status.Phase != corev1.PodRunning || p.DeletionTimestamp != nil {
			continue
		}
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
				return p.Name, nil
			}
		}
	}
	return "", fmt.Errorf("no pod in namespace %s is running and ready", ns)
}

// tailBuffer keeps the last n bytes written to it.
type tailBuffer struct {
	n int
	b []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > t.n {
		t.b = t.b[len(t.b)-t.n:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return strings.TrimSpace(scrubLog(string(t.b))) }

// Exec runs cmd in container of pod, an argument list with no shell, with
// stdin (nil: none) and stdout. The error carries the end of its error
// output.
func (k *Kube) Exec(ctx context.Context, ns, pod, container string, cmd []string, stdin io.Reader, stdout io.Writer) error {
	if k.cfg == nil {
		return errors.New("this connection to the cluster cannot run commands in pods")
	}
	req := k.typed.CoreV1().RESTClient().Post().Namespace(ns).Resource("pods").Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{Container: container, Command: cmd, Stdin: stdin != nil, Stdout: true, Stderr: true}, scheme.ParameterCodec)
	ex, err := remotecommand.NewSPDYExecutor(k.cfg, "POST", req.URL())
	if err != nil {
		return err
	}
	errOut := &tailBuffer{n: 2000}
	err = ex.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: stdin, Stdout: stdout, Stderr: errOut})
	if err != nil {
		if msg := errOut.String(); msg != "" {
			// %w keeps the exit status (ExitStatus) for the caller.
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

// StartPod creates pod and waits until it runs; it returns its name. A
// pod that cannot start is deleted.
func (k *Kube) StartPod(ctx context.Context, pod *corev1.Pod) (string, error) {
	pods := k.typed.CoreV1().Pods(pod.Namespace)
	created, err := k.createBackupPod(ctx, pod)
	if err != nil {
		return "", fmt.Errorf("could not start a backup pod in namespace %s: %w", pod.Namespace, err)
	}
	name := created.Name
	fail := func(err error) (string, error) {
		_ = k.DeletePod(ctx, pod.Namespace, name)
		return "", err
	}
	started := time.Now()
	for {
		p, err := pods.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return fail(err)
		}
		switch p.Status.Phase {
		case corev1.PodRunning:
			return name, nil
		case corev1.PodSucceeded, corev1.PodFailed:
			return fail(errors.New("the backup pod stopped as soon as it started"))
		}
		for _, cs := range p.Status.ContainerStatuses {
			if w := cs.State.Waiting; w != nil && (w.Reason == "ErrImagePull" || w.Reason == "ImagePullBackOff" || w.Reason == "CreateContainerConfigError") {
				return fail(fmt.Errorf("the backup pod could not start: %s: %s", w.Reason, scrubLog(w.Message)))
			}
		}
		if time.Since(started) > backupPodStart {
			return fail(errors.New("the backup pod did not start within 5 minutes"))
		}
		select {
		case <-ctx.Done():
			return fail(ctx.Err())
		case <-time.After(k.poll):
		}
	}
}

// quotaWait is how long a backup pod refused by the namespace's quota is
// tried again: the quota counts a pod deleted a moment ago (the I/O pod of
// the backup taken just before a restore) until its controller catches
// up, which takes a second or two.
const quotaWait = 30 * time.Second

// createBackupPod creates pod. An I/O pod in an app's namespace that the
// namespace's quota refuses gets the room every app quota keeps for one
// (internal/backup/iopod) when the quota was written before that room was
// kept, and is then tried again until quotaWait.
func (k *Kube) createBackupPod(ctx context.Context, pod *corev1.Pod) (*corev1.Pod, error) {
	pods := k.typed.CoreV1().Pods(pod.Namespace)
	ioPod := pod.Namespace != backupNamespace && pod.Labels[backupRoleLabel] == backupRoleValue
	deadline := time.Now().Add(quotaWait)
	roomChecked := false
	for {
		created, err := pods.Create(ctx, pod, metav1.CreateOptions{FieldManager: fieldManager})
		if err == nil || !ioPod || !isQuotaExceeded(err) {
			return created, err
		}
		if !roomChecked {
			roomChecked = true
			made, rerr := k.makeIORoom(ctx, pod.Namespace)
			if rerr != nil {
				return nil, fmt.Errorf("%w; making room for it in the namespace's quota failed too: %v", err, rerr)
			}
			if made {
				continue
			}
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(min(k.poll, time.Second)):
		}
	}
}

// isQuotaExceeded reports whether err is a ResourceQuota refusing a pod.
func isQuotaExceeded(err error) bool {
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "exceeded quota")
}

// makeIORoom adds room for one backup I/O pod to every quota Hatchyard
// wrote in ns that does not keep it yet (an app installed before quotas
// kept it), and marks each, so the room is added once. It reports whether
// it changed any. Quotas Hatchyard did not write are left alone.
func (k *Kube) makeIORoom(ctx context.Context, ns string) (bool, error) {
	quotas := k.typed.CoreV1().ResourceQuotas(ns)
	list, err := quotas.List(ctx, metav1.ListOptions{LabelSelector: ManagedByLabel + "=hatchyard"})
	if err != nil {
		return false, err
	}
	made := false
	for i := range list.Items {
		q := &list.Items[i]
		if q.Annotations[iopod.RoomAnnotation] == iopod.RoomValue {
			continue
		}
		iopod.AddRoom(q.Spec.Hard, iopod.Room(iopod.Resources()))
		if q.Annotations == nil {
			q.Annotations = map[string]string{}
		}
		q.Annotations[iopod.RoomAnnotation] = iopod.RoomValue
		if _, err := quotas.Update(ctx, q, metav1.UpdateOptions{FieldManager: fieldManager}); err != nil {
			return made, err
		}
		made = true
	}
	return made, nil
}

// DeletePod deletes pod ns/name at once; one that is not there is fine.
func (k *Kube) DeletePod(ctx context.Context, ns, name string) error {
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	zero := int64(0)
	err := k.typed.CoreV1().Pods(ns).Delete(dctx, name, metav1.DeleteOptions{GracePeriodSeconds: &zero})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// DeleteNetworkPolicy deletes ns/name; one that is not there is fine.
func (k *Kube) DeleteNetworkPolicy(ctx context.Context, ns, name string) error {
	err := k.typed.NetworkingV1().NetworkPolicies(ns).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// backupRoleLabel marks the backup pods (backup.RoleLabel); a pod in the
// backup namespace without it is not ours.
const (
	backupRoleLabel = "hatchyard.dev/role"
	backupRoleValue = "backup"
	backupFence     = "hatchyard-backup-fence"
	// backupNamespace is backup.Namespace, where restic runs; every
	// other backup pod is an I/O pod in an app's namespace.
	backupNamespace = "hatchyard-backups"
)

// FenceNamespace makes ns the backup namespace, or puts its fence back:
// it enforces Pod Security restricted, holds no Role or RoleBinding (any
// found is deleted, since nothing but the agent may act there), runs no
// pod but backup pods (others are deleted), and the fence policy denies
// every pod all traffic. The agent itself reaches it with the box's admin
// kubeconfig, outside RBAC bindings in the namespace.
func (k *Kube) FenceNamespace(ctx context.Context, ns string) error {
	labels := map[string]string{
		podSecurityEnforce:          "restricted",
		podSecurityPrefix + "warn":  "restricted",
		podSecurityPrefix + "audit": "restricted",
		ManagedByLabel:              "hatchyard",
	}
	nss := k.typed.CoreV1().Namespaces()
	got, err := nss.Get(ctx, ns, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		_, err = nss.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: labels}}, metav1.CreateOptions{FieldManager: fieldManager})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
	case err != nil:
		return err
	default:
		changed := false
		if got.Labels == nil {
			got.Labels = map[string]string{}
		}
		for k, v := range labels {
			if got.Labels[k] != v {
				got.Labels[k], changed = v, true
			}
		}
		if changed {
			if _, err := nss.Update(ctx, got, metav1.UpdateOptions{FieldManager: fieldManager}); err != nil {
				return err
			}
		}
	}
	rbac := k.typed.RbacV1()
	bindings, err := rbac.RoleBindings(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	for _, b := range bindings.Items {
		if err := rbac.RoleBindings(ns).Delete(ctx, b.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	roles, err := rbac.Roles(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	for _, r := range roles.Items {
		if err := rbac.Roles(ns).Delete(ctx, r.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	pods, err := k.typed.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	for _, p := range pods.Items {
		if p.Labels[backupRoleLabel] != backupRoleValue {
			if err := k.DeletePod(ctx, ns, p.Name); err != nil {
				return err
			}
		}
	}
	return k.ApplyNetworkPolicy(ctx, &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: backupFence, Namespace: ns, Labels: map[string]string{ManagedByLabel: "hatchyard"}},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
		},
	})
}

// reachCheck is one thing a service account must not be able to do.
// Cluster checks are asked with no namespace: they reach every namespace,
// the backup one included.
type reachCheck struct {
	authorizationv1.ResourceAttributes
	Cluster bool
}

// reachChecks are what a service account must not be able to do in the
// backup namespace, or anywhere: read its Secrets; run, change or get
// into a pod there that could mount them; open its network; act as
// someone who can; or give itself any of that.
var reachChecks = []reachCheck{
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "get", Resource: "secrets"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "list", Resource: "secrets"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "watch", Resource: "secrets"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "create", Resource: "pods"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "patch", Resource: "pods"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "update", Resource: "pods"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "create", Resource: "pods", Subresource: "exec"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "create", Resource: "pods", Subresource: "attach"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "patch", Resource: "pods", Subresource: "ephemeralcontainers"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "update", Resource: "pods", Subresource: "ephemeralcontainers"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "create", Resource: "serviceaccounts", Subresource: "token"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "impersonate", Resource: "serviceaccounts"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "create", Group: "apps", Resource: "deployments"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "create", Group: "apps", Resource: "statefulsets"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "create", Group: "apps", Resource: "daemonsets"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "create", Group: "apps", Resource: "replicasets"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "create", Group: "batch", Resource: "jobs"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "create", Group: "batch", Resource: "cronjobs"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "create", Group: "networking.k8s.io", Resource: "networkpolicies"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "patch", Group: "networking.k8s.io", Resource: "networkpolicies"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "update", Group: "networking.k8s.io", Resource: "networkpolicies"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "create", Group: "rbac.authorization.k8s.io", Resource: "rolebindings"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "bind", Group: "rbac.authorization.k8s.io", Resource: "roles"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "escalate", Group: "rbac.authorization.k8s.io", Resource: "roles"}},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "bind", Group: "rbac.authorization.k8s.io", Resource: "clusterroles"}, Cluster: true},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "escalate", Group: "rbac.authorization.k8s.io", Resource: "clusterroles"}, Cluster: true},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "create", Group: "rbac.authorization.k8s.io", Resource: "clusterrolebindings"}, Cluster: true},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "impersonate", Resource: "users"}, Cluster: true},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "impersonate", Resource: "groups"}, Cluster: true},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "get", Resource: "nodes", Subresource: "proxy"}, Cluster: true},
	{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "create", Resource: "nodes", Subresource: "proxy"}, Cluster: true},
}

// WhoCanReach asks the API server, for every service account outside the
// trusted namespaces, whether it may do any of reachChecks, and lists
// those that may ("ns/name (what)").
func (k *Kube) WhoCanReach(ctx context.Context, ns string, trusted []string) ([]string, error) {
	sas, err := k.typed.CoreV1().ServiceAccounts("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	skip := map[string]bool{}
	for _, t := range trusted {
		skip[t] = true
	}
	var out []string
	for _, sa := range sas.Items {
		if skip[sa.Namespace] {
			continue
		}
		user := "system:serviceaccount:" + sa.Namespace + ":" + sa.Name
		groups := []string{"system:serviceaccounts", "system:serviceaccounts:" + sa.Namespace, "system:authenticated"}
		for _, chk := range reachChecks {
			attrs := chk.ResourceAttributes
			if !chk.Cluster {
				attrs.Namespace = ns
			}
			res, err := k.typed.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
				Spec: authorizationv1.SubjectAccessReviewSpec{User: user, Groups: groups, ResourceAttributes: &attrs},
			}, metav1.CreateOptions{})
			if err != nil {
				return nil, fmt.Errorf("could not ask the cluster what %s/%s may do: %w", sa.Namespace, sa.Name, err)
			}
			if res.Status.Allowed {
				what := chk.Verb + " " + chk.Resource
				if chk.Subresource != "" {
					what += "/" + chk.Subresource
				}
				if chk.Cluster {
					what += " anywhere"
				}
				out = append(out, sa.Namespace+"/"+sa.Name+" ("+what+")")
				break
			}
		}
	}
	return out, nil
}

// absent says the cluster has no such kind (its CRD is not installed).
func absent(err error) bool {
	return apierrors.IsNotFound(err) || meta.IsNoMatchError(err)
}

// ScaleDown scales the Deployments, StatefulSets and Argo Rollouts
// matching selector in ns to zero, waits up to 5 minutes for their pods
// to go, and returns their replicas before ("Deployment/<name>": n). A
// Deployment a Rollout runs (workloadRef) is left to the Rollout. A
// workload a HorizontalPodAutoscaler scales is refused before anything
// changes: the autoscaler would start it again in the middle.
func (k *Kube) ScaleDown(ctx context.Context, ns, selector string) (map[string]int32, error) {
	prev := map[string]int32{}
	opts := metav1.ListOptions{LabelSelector: selector}
	ros, err := k.dyn.Resource(rolloutGVR).Namespace(ns).List(ctx, opts)
	if err != nil && !absent(err) {
		return nil, err
	}
	byRollout := map[string]bool{}
	if err == nil {
		for _, ro := range ros.Items {
			n, ok, _ := unstructured.NestedInt64(ro.Object, "spec", "replicas")
			if !ok {
				n = 1
			}
			prev["Rollout/"+ro.GetName()] = int32(n)
			if kind, _, _ := unstructured.NestedString(ro.Object, "spec", "workloadRef", "kind"); kind == "Deployment" {
				name, _, _ := unstructured.NestedString(ro.Object, "spec", "workloadRef", "name")
				byRollout[name] = true
			}
		}
	}
	deps, err := k.typed.AppsV1().Deployments(ns).List(ctx, opts)
	if err != nil {
		return nil, err
	}
	for _, d := range deps.Items {
		if byRollout[d.Name] {
			continue
		}
		n := int32(1)
		if d.Spec.Replicas != nil {
			n = *d.Spec.Replicas
		}
		prev["Deployment/"+d.Name] = n
	}
	sts, err := k.typed.AppsV1().StatefulSets(ns).List(ctx, opts)
	if err != nil {
		return nil, err
	}
	for _, s := range sts.Items {
		n := int32(1)
		if s.Spec.Replicas != nil {
			n = *s.Spec.Replicas
		}
		prev["StatefulSet/"+s.Name] = n
	}
	if len(prev) == 0 {
		return nil, fmt.Errorf("nothing in namespace %s matches %s", ns, selector)
	}
	hpas, err := k.typed.AutoscalingV2().HorizontalPodAutoscalers(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("could not check for autoscalers in namespace %s: %w", ns, err)
	}
	for _, h := range hpas.Items {
		ref := h.Spec.ScaleTargetRef
		if _, ok := prev[ref.Kind+"/"+ref.Name]; ok || byRollout[ref.Name] && ref.Kind == "Deployment" {
			return nil, fmt.Errorf("%s %s is scaled by the autoscaler %s, which would start it again in the middle of the restore. Delete or pause the autoscaler (kubectl -n %s delete hpa %s), restore, then put it back", ref.Kind, ref.Name, h.Name, ns, h.Name)
		}
	}
	zero := map[string]int32{}
	for k := range prev {
		zero[k] = 0
	}
	if err := k.ScaleTo(ctx, ns, zero); err != nil {
		return prev, err
	}
	deadline := time.Now().Add(5 * time.Minute)
	for {
		pods, err := k.typed.CoreV1().Pods(ns).List(ctx, opts)
		if err != nil {
			return prev, err
		}
		if len(pods.Items) == 0 {
			return prev, nil
		}
		if time.Now().After(deadline) {
			return prev, errors.New("its pods did not stop within 5 minutes")
		}
		select {
		case <-ctx.Done():
			return prev, ctx.Err()
		case <-time.After(k.poll):
		}
	}
}

// ScaleTo sets the replicas of each "Kind/name" workload in ns.
func (k *Kube) ScaleTo(ctx context.Context, ns string, replicas map[string]int32) error {
	var errs []error
	for key, n := range replicas {
		kind, name, _ := strings.Cut(key, "/")
		patch := []byte(fmt.Sprintf(`{"spec":{"replicas":%d}}`, n))
		var err error
		switch kind {
		case "Deployment":
			_, err = k.typed.AppsV1().Deployments(ns).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager})
		case "StatefulSet":
			_, err = k.typed.AppsV1().StatefulSets(ns).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager})
		case "Rollout":
			_, err = k.dyn.Resource(rolloutGVR).Namespace(ns).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager})
		default:
			err = fmt.Errorf("cannot scale a %s", kind)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
		}
	}
	return errors.Join(errs...)
}

// PauseSync turns off ArgoCD's automatic sync (and so its self-heal) for
// every Application that deploys into ns, so ArgoCD does not start an app
// again while its files are restored. resume puts each one's automatic
// sync back as it was; it is nil when no Application deploys there (or
// ArgoCD is not installed).
func (k *Kube) PauseSync(ctx context.Context, ns string) (resume func(context.Context) error, err error) {
	apps, err := k.dyn.Resource(applicationGVR).Namespace(ArgoNamespace).List(ctx, metav1.ListOptions{})
	if absent(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read ArgoCD's applications: %w", err)
	}
	type paused struct {
		name      string
		automated map[string]any
	}
	var done []paused
	resume = func(ctx context.Context) error {
		var errs []error
		for _, p := range done {
			patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"syncPolicy": map[string]any{"automated": p.automated}}})
			if _, err := k.dyn.Resource(applicationGVR).Namespace(ArgoNamespace).Patch(ctx, p.name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager}); err != nil {
				errs = append(errs, fmt.Errorf("could not turn ArgoCD's automatic sync of %s back on: %w", p.name, err))
			}
		}
		return errors.Join(errs...)
	}
	for _, a := range apps.Items {
		dest, _, _ := unstructured.NestedString(a.Object, "spec", "destination", "namespace")
		auto, ok, _ := unstructured.NestedMap(a.Object, "spec", "syncPolicy", "automated")
		if dest != ns || !ok {
			continue
		}
		patch := []byte(`{"spec":{"syncPolicy":{"automated":null}}}`)
		if _, err := k.dyn.Resource(applicationGVR).Namespace(ArgoNamespace).Patch(ctx, a.GetName(), types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager}); err != nil {
			return nil, errors.Join(fmt.Errorf("could not pause ArgoCD's automatic sync of %s: %w", a.GetName(), err), resume(ctx))
		}
		done = append(done, paused{a.GetName(), auto})
	}
	if len(done) == 0 {
		return nil, nil
	}
	return resume, nil
}
