// Package cluster talks to the Kubernetes cluster that bundles install into.
// Kube implements bundles.Kube with client-go.
package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/ports"
)

// fieldManager is the server-side apply field manager for everything
// Hatchyard applies.
const fieldManager = "hatchyard"

// logTailLines is how many log lines of a failed setup job are shown.
const logTailLines = 20

// logReadTimeout bounds reading a failed setup job's log.
const logReadTimeout = 15 * time.Second

// podSecurityPrefix starts the labels that set a namespace's pod security
// level.
const podSecurityPrefix = "pod-security.kubernetes.io/"

// K3sKubeconfig is where k3s writes its kubeconfig.
const K3sKubeconfig = "/etc/rancher/k3s/k3s.yaml"

// probeTimeout bounds the API check Connect makes.
const probeTimeout = 5 * time.Second

var errNoCluster = errors.New("No Kubernetes cluster found. Run hatchyard up without --kubeconfig to install one, or pass --kubeconfig <file>.")

var _ bundles.Kube = (*Kube)(nil)

// Kube is a connection to one cluster.
type Kube struct {
	typed  kubernetes.Interface
	dyn    dynamic.Interface
	mapper meta.RESTMapper
	// poll is how often RunJob checks on a Job, and how often waitForKind
	// asks again.
	poll time.Duration
	// kindWait is how long waitForKind gives a cluster to register a kind.
	kindWait time.Duration
	// restartWait is how long new Traefik settings get to start a restart;
	// rolloutWait is how long that restart gets to finish.
	restartWait, rolloutWait time.Duration
	// guardWait is how long a restarted Traefik gets to build the cookie
	// filter (waitCookieGuardBuilt).
	guardWait time.Duration
	// podLog reads the last lines of a pod's log, of the previous container
	// when opts.Previous is set. Nil means the cluster's API. Tests replace it,
	// because the fake client does not tell which pod a log request is for.
	podLog func(ctx context.Context, ns, pod string, opts *corev1.PodLogOptions) ([]byte, error)
	// cfg is the connection's settings, for port-forward streams; nil in
	// tests. podStream, when set, replaces those streams (tests).
	cfg       *rest.Config
	podStream func(ctx context.Context, ns, pod string, port int) (io.ReadWriteCloser, error)
	// podDial, when set, replaces the connection to a sandboxed pod's
	// address (DialPodsWith).
	podDial PodDialer
}

// Clientset is the connection's typed client, for packages that build
// their objects in Go (internal/engine/build.Prepare).
func (k *Kube) Clientset() kubernetes.Interface { return k.typed }

func newKube(typed kubernetes.Interface, dyn dynamic.Interface, mapper meta.RESTMapper) *Kube {
	return &Kube{typed: typed, dyn: dyn, mapper: mapper, poll: 2 * time.Second,
		kindWait: helmKindWait, restartWait: traefikRestartWait, rolloutWait: traefikRolloutWait,
		guardWait: cookieGuardBuildWait}
}

// Connect finds a kubeconfig, checks that its cluster answers, and returns
// a client and the path of the kubeconfig it used. It looks at kubeconfig
// (the --kubeconfig flag), then the first path in $KUBECONFIG, then the k3s
// kubeconfig, then ~/.kube/config, and uses the first file that exists.
func Connect(kubeconfig string) (*Kube, string, error) {
	home, _ := os.UserHomeDir()
	path, err := resolveKubeconfig(kubeconfig, os.Getenv("KUBECONFIG"), home, fileExists)
	if err != nil {
		return nil, "", err
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", path)
	if err != nil {
		return nil, path, fmt.Errorf("Found %s, but Hatchyard could not read it as a kubeconfig file: %v", path, err)
	}
	typed, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, path, fmt.Errorf("Found %s, but Hatchyard could not use it to connect: %v", path, err)
	}
	if err := probe(cfg); err != nil {
		return nil, path, fmt.Errorf("Found %s, but the Kubernetes API at %s does not answer. Is the cluster running?", path, cfg.Host)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, path, fmt.Errorf("Found %s, but Hatchyard could not use it to connect: %v", path, err)
	}
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(typed.Discovery()))
	k := newKube(typed, dyn, mapper)
	k.cfg = cfg
	return k, path, nil
}

// probe asks the API server for its version, with a short timeout.
func probe(cfg *rest.Config) error {
	c := rest.CopyConfig(cfg)
	c.Timeout = probeTimeout
	d, err := discovery.NewDiscoveryClientForConfig(c)
	if err != nil {
		return err
	}
	_, err = d.ServerVersion()
	return err
}

// resolveKubeconfig picks the kubeconfig to use. A path given with
// --kubeconfig must exist: Hatchyard never falls back to another cluster
// when the user named one. The implicit candidates ($KUBECONFIG, k3s,
// ~/.kube/config) are tried in order.
func resolveKubeconfig(flag, env, home string, exists func(string) bool) (string, error) {
	if flag != "" {
		if !exists(flag) {
			return "", fmt.Errorf("The kubeconfig file %s does not exist. Check the path you passed with --kubeconfig.", flag)
		}
		return flag, nil
	}
	path, ok := pickKubeconfig(kubeconfigCandidates("", env, home), exists)
	if !ok {
		return "", errNoCluster
	}
	return path, nil
}

// kubeconfigCandidates lists the kubeconfig paths to try, in order.
func kubeconfigCandidates(flag, env, home string) []string {
	var out []string
	if flag != "" {
		out = append(out, flag)
	}
	for _, p := range filepath.SplitList(env) {
		if p != "" {
			out = append(out, p)
			break
		}
	}
	out = append(out, K3sKubeconfig)
	if home != "" {
		out = append(out, filepath.Join(home, ".kube", "config"))
	}
	return out
}

// pickKubeconfig returns the first candidate that exists.
func pickKubeconfig(candidates []string, exists func(string) bool) (string, bool) {
	for _, c := range candidates {
		if exists(c) {
			return c, true
		}
	}
	return "", false
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// podSecurityEnforce is the label that sets the pod security level a
// namespace enforces.
const podSecurityEnforce = podSecurityPrefix + "enforce"

// bundlePodSecurity is the pod security level of every bundle namespace.
const bundlePodSecurity = "baseline"

// podSecurityRank orders the pod security levels from weakest to strongest.
var podSecurityRank = map[string]int{"privileged": 0, "baseline": 1, "restricted": 2}

// needsBaseline reports whether a namespace with this enforce label must be
// raised to baseline: the label is missing, unknown, or weaker.
func needsBaseline(level string) bool {
	rank, ok := podSecurityRank[level]
	return !ok || rank < podSecurityRank[bundlePodSecurity]
}

// reservedNamespace reports whether ns belongs to Hatchyard or Kubernetes,
// so no bundle may install into it.
func reservedNamespace(ns string) bool {
	return ns == "hatchyard" || ns == "hatchyard-backups" || ns == DataNamespace || ns == ports.Namespace || ns == "default" || strings.HasPrefix(ns, "kube-")
}

// EnsureNamespace creates the bundle namespace ns if it does not exist. The
// namespace enforces at least the baseline pod security level: a missing,
// unknown or weaker level is raised to baseline, and a stricter one is
// kept. Namespaces of Hatchyard or Kubernetes are refused.
func (k *Kube) EnsureNamespace(ctx context.Context, ns string) error {
	if reservedNamespace(ns) {
		return fmt.Errorf("%s is a namespace Hatchyard or Kubernetes uses for itself, so a building block cannot install into it", ns)
	}
	err := k.ensureNamespaceOnce(ctx, ns)
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	// Created by someone else between the look-up and the create: look
	// again, once.
	err = k.ensureNamespaceOnce(ctx, ns)
	if apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("could not create namespace %s: it appeared and disappeared while Hatchyard was creating it. Try again", ns)
	}
	return err
}

// ensureNamespaceOnce looks ns up and labels it, or creates it. It returns
// the create's AlreadyExists error unwrapped, so the caller can retry.
func (k *Kube) ensureNamespaceOnce(ctx context.Context, ns string) error {
	got, err := k.typed.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
	if err == nil {
		if got.Status.Phase == corev1.NamespaceTerminating {
			return fmt.Errorf("namespace %s is still being deleted. Wait a minute and try again", ns)
		}
		if !needsBaseline(got.Labels[podSecurityEnforce]) {
			return nil
		}
		if got.Labels == nil {
			got.Labels = map[string]string{}
		}
		got.Labels[podSecurityEnforce] = bundlePodSecurity
		if _, err := k.typed.CoreV1().Namespaces().Update(ctx, got, metav1.UpdateOptions{FieldManager: fieldManager}); err != nil {
			return fmt.Errorf("could not set the pod security level of namespace %s: %w", ns, err)
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("could not look up namespace %s: %w", ns, err)
	}
	_, err = k.typed.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   ns,
		Labels: map[string]string{podSecurityEnforce: bundlePodSecurity},
	}}, metav1.CreateOptions{FieldManager: fieldManager})
	if apierrors.IsAlreadyExists(err) {
		return err
	}
	if err != nil {
		return fmt.Errorf("could not create namespace %s: %w", ns, err)
	}
	return nil
}

// planned is one checked document, ready to apply.
type planned struct {
	obj     *unstructured.Unstructured
	mapping *meta.RESTMapping
}

// Apply applies every document in manifests into ns with server-side apply.
// It checks all documents before applying any, so a refused document leaves
// the cluster untouched.
func (k *Kube) Apply(ctx context.Context, ns string, manifests []byte) error {
	var plan []planned
	dec := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifests), 4096)
	for i := 1; ; i++ {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("document %d of the building block's manifests is not valid YAML: %v", i, err)
		}
		if len(doc) == 0 {
			continue
		}
		p, err := k.check(ns, &unstructured.Unstructured{Object: doc}, i)
		if err != nil {
			return err
		}
		plan = append(plan, p)
	}
	for _, p := range plan {
		if err := k.applyOne(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

// check maps a document to its resource and enforces the allow-list: any
// namespaced kind in ns, plus the Namespace ns itself.
func (k *Kube) check(ns string, obj *unstructured.Unstructured, i int) (planned, error) {
	kind, name := obj.GetKind(), obj.GetName()
	if obj.GetAPIVersion() == "" || kind == "" {
		return planned{}, fmt.Errorf("document %d of the building block's manifests has no apiVersion or kind", i)
	}
	if name == "" {
		return planned{}, fmt.Errorf("the %s in document %d of the building block's manifests has no name", kind, i)
	}
	gv, err := schema.ParseGroupVersion(obj.GetAPIVersion())
	if err != nil {
		return planned{}, fmt.Errorf("%s/%s has an apiVersion Hatchyard cannot read: %q", kind, name, obj.GetAPIVersion())
	}
	mapping, err := k.mapper.RESTMapping(schema.GroupKind{Group: gv.Group, Kind: kind}, gv.Version)
	if err != nil {
		return planned{}, fmt.Errorf("this cluster does not know the kind %s (apiVersion %s), needed for %s", kind, obj.GetAPIVersion(), name)
	}
	if mapping.Scope.Name() != meta.RESTScopeNameNamespace {
		if gv.Group == "" && kind == "Namespace" && name == ns {
			for label := range obj.GetLabels() {
				if strings.HasPrefix(label, podSecurityPrefix) {
					return planned{}, errors.New("building blocks may not change the pod security level of their namespace")
				}
			}
			obj.SetNamespace("")
			return planned{obj: obj, mapping: mapping}, nil
		}
		return planned{}, fmt.Errorf("%s %s is cluster-wide, and building blocks may only create things inside their own namespace", kind, name)
	}
	switch obj.GetNamespace() {
	case "":
		obj.SetNamespace(ns)
	case ns:
	default:
		return planned{}, fmt.Errorf("%s/%s asks for namespace %s, but this building block installs into %s", kind, name, obj.GetNamespace(), ns)
	}
	return planned{obj: obj, mapping: mapping}, nil
}

// Delete deletes every object named in manifests from ns with background
// propagation, so a Job takes its pods with it. It checks every document the
// way Apply does before deleting any, and it never deletes the Namespace
// itself: that happens only through DeleteNamespace. An object that is
// already gone is fine. Errors name the object, never its contents.
func (k *Kube) Delete(ctx context.Context, ns string, manifests []byte) error {
	var plan []planned
	dec := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifests), 4096)
	for i := 1; ; i++ {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("document %d of the objects to delete is not valid YAML", i)
		}
		if len(doc) == 0 {
			continue
		}
		p, err := k.check(ns, &unstructured.Unstructured{Object: doc}, i)
		if err != nil {
			return err
		}
		if p.obj.GetNamespace() == "" {
			return fmt.Errorf("Namespace %s cannot be deleted this way; Hatchyard deletes a building block's namespace only when it is removed with --purge", ns)
		}
		plan = append(plan, p)
	}
	bg := metav1.DeletePropagationBackground
	for _, p := range plan {
		err := k.dyn.Resource(p.mapping.Resource).Namespace(p.obj.GetNamespace()).
			Delete(ctx, p.obj.GetName(), metav1.DeleteOptions{PropagationPolicy: &bg})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("could not delete %s/%s in namespace %s: %w", p.obj.GetKind(), p.obj.GetName(), ns, err)
		}
	}
	return nil
}

// applySystem applies every document in manifests through
// applySystemObject. Like it, it skips the bundle allow-list, so it must
// only be given fixed objects that Hatchyard itself builds.
func (k *Kube) applySystem(ctx context.Context, manifests []byte) error {
	dec := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifests), 4096)
	for i := 1; ; i++ {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("document %d of Hatchyard's own manifests is not valid YAML: %v", i, err)
		}
		if len(doc) == 0 {
			continue
		}
		if err := k.applySystemObject(ctx, &unstructured.Unstructured{Object: doc}); err != nil {
			return err
		}
	}
}

func (k *Kube) applyOne(ctx context.Context, p planned) error {
	data, err := json.Marshal(p.obj.Object)
	if err != nil {
		return fmt.Errorf("could not encode %s/%s: %v", p.obj.GetKind(), p.obj.GetName(), err)
	}
	var ri dynamic.ResourceInterface = k.dyn.Resource(p.mapping.Resource)
	if ns := p.obj.GetNamespace(); ns != "" {
		ri = k.dyn.Resource(p.mapping.Resource).Namespace(ns)
	}
	force := true
	_, err = ri.Patch(ctx, p.obj.GetName(), types.ApplyPatchType, data, metav1.PatchOptions{FieldManager: fieldManager, Force: &force})
	if err != nil {
		return fmt.Errorf("could not apply %s/%s: %w", p.obj.GetKind(), p.obj.GetName(), err)
	}
	return nil
}

// RunJob replaces any Job of the same name with job, then waits up to
// timeout for it to finish.
func (k *Kube) RunJob(ctx context.Context, ns string, job []byte, timeout time.Duration) error {
	var j batchv1.Job
	if err := sigsyaml.UnmarshalStrict(job, &j); err != nil {
		return fmt.Errorf("the building block's setup job could not be read: %v", err)
	}
	if j.Kind != "Job" || (j.APIVersion != "batch/v1" && j.APIVersion != "") {
		return fmt.Errorf("the building block's setup job must be a batch/v1 Job, but it is a %s %s", j.APIVersion, j.Kind)
	}
	if j.Name == "" {
		return errors.New("the building block's setup job has no name")
	}
	name := j.Name
	j.Namespace = ns
	j.ResourceVersion = ""

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	timedOut := func(err error) error {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("setup job %s did not finish within %s", name, timeout)
		}
		return err
	}

	jobs := k.typed.BatchV1().Jobs(ns)
	bg := metav1.DeletePropagationBackground
	err := jobs.Delete(ctx, name, metav1.DeleteOptions{PropagationPolicy: &bg})
	if err != nil && !apierrors.IsNotFound(err) {
		return timedOut(fmt.Errorf("could not remove the earlier setup job %s: %w", name, err))
	}
	if err == nil {
		err = k.waitFor(ctx, func() (bool, error) {
			_, err := jobs.Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		})
		if err != nil {
			return timedOut(fmt.Errorf("could not remove the earlier setup job %s: %w", name, err))
		}
	}

	created, err := jobs.Create(ctx, &j, metav1.CreateOptions{FieldManager: fieldManager})
	if err != nil {
		return timedOut(fmt.Errorf("could not start setup job %s: %w", name, err))
	}

	failed, reason := false, ""
	watch := newPodWatch(k, ns, string(created.UID))
	err = k.waitFor(ctx, func() (bool, error) {
		watch.look(ctx)
		got, err := jobs.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		for _, c := range got.Status.Conditions {
			if c.Status != corev1.ConditionTrue {
				continue
			}
			switch c.Type {
			case batchv1.JobComplete:
				return true, nil
			case batchv1.JobFailed:
				failed, reason = true, c.Message
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return timedOut(fmt.Errorf("could not check on setup job %s: %w", name, err))
	}
	if failed {
		return k.jobFailure(ctx, created, reason, watch)
	}
	return nil
}

// waitFor calls done every k.poll until it reports true, returns an error,
// or ctx ends.
func (k *Kube) waitFor(ctx context.Context, done func() (bool, error)) error {
	t := time.NewTicker(k.poll)
	defer t.Stop()
	for {
		ok, err := done()
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// jobFailure builds the error for a failed setup job, with the last lines
// of the log of the newest pod that belongs to this run of the Job. Pods
// are matched by the Job's UID, because pods of an earlier run with the
// same name can outlive their Job. The log is read with a fresh context, so
// a failure close to the deadline still shows it.
func (k *Kube) jobFailure(ctx context.Context, job *batchv1.Job, reason string, watch *podWatch) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), logReadTimeout)
	defer cancel()
	name, ns := job.Name, job.Namespace
	pods, err := k.typed.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{
		LabelSelector: "batch.kubernetes.io/controller-uid=" + string(job.UID),
	})
	if err != nil {
		return fmt.Errorf("setup job %s failed, and Hatchyard could not find its pod to show the log: %v", name, err)
	}
	if len(pods.Items) == 0 {
		if watch.captured != "" {
			return fmt.Errorf("setup job %s failed. The pod was removed when the job gave up; these are the last lines it printed before:\n%s", name, watch.captured)
		}
		if watch.sawPod {
			return fmt.Errorf("setup job %s failed, and its pod was removed when the job gave up, before Hatchyard could read its log: %s", name, reason)
		}
		return fmt.Errorf("setup job %s failed before it started a pod: %s", name, reason)
	}
	// The newest pod is the last try. The name breaks a tie in creation time.
	items := pods.Items
	sort.Slice(items, func(a, b int) bool {
		ta, tb := items[a].CreationTimestamp.Time, items[b].CreationTimestamp.Time
		if !ta.Equal(tb) {
			return ta.After(tb)
		}
		return items[a].Name > items[b].Name
	})
	pod := items[0].Name
	// A pod whose container restarted (restartPolicy OnFailure) can have an
	// empty or unavailable current log while the previous container's holds
	// the error.
	raw, err := k.readPodLog(ctx, ns, pod, false)
	if err != nil || strings.TrimSpace(string(raw)) == "" {
		if prev, perr := k.readPodLog(ctx, ns, pod, true); perr == nil && strings.TrimSpace(string(prev)) != "" {
			raw, err = prev, nil
		}
	}
	if err != nil {
		return fmt.Errorf("setup job %s failed, and Hatchyard could not read its log (pod %s): %v", name, pod, err)
	}
	return fmt.Errorf("setup job %s failed. Last lines of its log:\n%s", name, scrubLog(strings.TrimRight(string(raw), "\n")))
}

func (k *Kube) readPodLog(ctx context.Context, ns, pod string, previous bool) ([]byte, error) {
	tail := int64(logTailLines)
	opts := &corev1.PodLogOptions{TailLines: &tail, Previous: previous}
	if k.podLog != nil {
		return k.podLog(ctx, ns, pod, opts)
	}
	return k.typed.CoreV1().Pods(ns).GetLogs(pod, opts).DoRaw(ctx)
}

// podWatch remembers the last log lines of a Job's failing containers while
// RunJob waits. With restartPolicy OnFailure the container restarts inside
// one pod, and the Job controller deletes that pod when it gives up, so the
// log has to be read before then. It reads once per change in a pod's
// restart count, or when a container ends with an error.
type podWatch struct {
	k       *Kube
	ns, uid string
	sawPod  bool
	// captured is the newest scrubbed tail that could be read.
	captured string
	restarts map[string]int32
	ended    map[string]bool
}

func newPodWatch(k *Kube, ns, uid string) *podWatch {
	return &podWatch{k: k, ns: ns, uid: uid, restarts: map[string]int32{}, ended: map[string]bool{}}
}

// look checks the Job's pods once. It never fails: a read that does not work
// is tried again on the next change.
func (w *podWatch) look(ctx context.Context) {
	pods, err := w.k.typed.CoreV1().Pods(w.ns).List(ctx, metav1.ListOptions{
		LabelSelector: "batch.kubernetes.io/controller-uid=" + w.uid,
	})
	if err != nil {
		return
	}
	for _, p := range pods.Items {
		w.sawPod = true
		var restarts int32
		failedNow := false
		for _, cs := range p.Status.ContainerStatuses {
			restarts += cs.RestartCount
			if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
				failedNow = true
			}
		}
		switch {
		case restarts > w.restarts[p.Name]:
			// The crash is in the log of the container that was replaced.
			if w.capture(ctx, p.Name, true) {
				w.restarts[p.Name] = restarts
			}
		case failedNow && !w.ended[p.Name] && restarts == w.restarts[p.Name]:
			if w.capture(ctx, p.Name, false) {
				w.ended[p.Name] = true
			}
		}
	}
}

func (w *podWatch) capture(ctx context.Context, pod string, previous bool) bool {
	raw, err := w.k.readPodLog(ctx, w.ns, pod, previous)
	if err != nil || strings.TrimSpace(string(raw)) == "" {
		return false
	}
	w.captured = scrubLog(strings.TrimRight(string(raw), "\n"))
	return true
}

// logToken matches a secret-looking token inside log text.
var logToken = regexp.MustCompile(`(hy_|ghp_|github_pat_|sk_live_|sk_test_|rk_live_|sk-|xox[abps]-|eyJ[A-Za-z0-9_-]{10,}\.)[A-Za-z0-9_.\-]*`)

// scrubLog takes secret-looking tokens out of a pod log before it goes into
// an error. The installer scrubs the secret values it knows on top of this.
func scrubLog(s string) string {
	s = logToken.ReplaceAllString(s, "[redacted]")
	return hexRun.ReplaceAllString(s, "[redacted]")
}

// ScrubLog takes secret-looking tokens (key prefixes, JWTs, long hex runs)
// out of text, the same way setup job logs are scrubbed.
func ScrubLog(s string) string { return scrubLog(s) }

// hexRun matches a bare run of 32 or more hex characters, the shape of
// Gitea's (40) and Jenkins' (34) API tokens.
var hexRun = regexp.MustCompile(`[0-9a-fA-F]{32,}`)

// TakeSecret reads keys from the Secret ns/name and deletes it. Values are
// never put into errors. A missing Secret wraps bundles.ErrSecretNotFound.
// When the delete fails the values are still returned, with an error that
// wraps bundles.ErrSecretNotDeleted, so the caller can keep them.
func (k *Kube) TakeSecret(ctx context.Context, ns, name string, keys []string) (map[string]string, error) {
	secrets := k.typed.CoreV1().Secrets(ns)
	s, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("the setup job did not create secret %s in namespace %s: %w", name, ns, bundles.ErrSecretNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("could not read secret %s in namespace %s: %w", name, ns, err)
	}
	out := make(map[string]string, len(keys))
	for _, key := range keys {
		v, ok := s.Data[key]
		if !ok {
			return nil, fmt.Errorf("the setup job did not write %s into secret %s", key, name)
		}
		out[key] = string(v)
	}
	if err := secrets.Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return out, fmt.Errorf("read secret %s in namespace %s but could not delete it afterwards (%v): %w", name, ns, err, bundles.ErrSecretNotDeleted)
	}
	return out, nil
}

// DeleteNamespace deletes ns. A namespace that is already gone is fine.
func (k *Kube) DeleteNamespace(ctx context.Context, ns string) error {
	err := k.typed.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("could not delete namespace %s: %w", ns, err)
	}
	return nil
}

// restartedAtAnnotation is the pod-template annotation RestartWorkloads
// sets, as kubectl rollout restart sets kubectl.kubernetes.io/restartedAt.
const restartedAtAnnotation = "hatchyard.dev/restarted-at"

// RestartWorkloads rolls every Deployment and StatefulSet in ns: it sets
// the pod-template annotation hatchyard.dev/restarted-at to the current
// time with a strategic merge patch, so their pods are made again and read
// Secrets and env vars afresh.
func (k *Kube) RestartWorkloads(ctx context.Context, ns string) error {
	patch, err := json.Marshal(map[string]any{"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{restartedAtAnnotation: time.Now().UTC().Format(time.RFC3339)},
	}}}})
	if err != nil {
		return err
	}
	opts := metav1.PatchOptions{FieldManager: fieldManager}
	apps := k.typed.AppsV1()
	deps, err := apps.Deployments(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("could not list the deployments in namespace %s: %w", ns, err)
	}
	for _, d := range deps.Items {
		if _, err := apps.Deployments(ns).Patch(ctx, d.Name, types.StrategicMergePatchType, patch, opts); err != nil {
			return fmt.Errorf("could not restart deployment %s in namespace %s: %w", d.Name, ns, err)
		}
	}
	sets, err := apps.StatefulSets(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("could not list the stateful sets in namespace %s: %w", ns, err)
	}
	for _, s := range sets.Items {
		if _, err := apps.StatefulSets(ns).Patch(ctx, s.Name, types.StrategicMergePatchType, patch, opts); err != nil {
			return fmt.Errorf("could not restart stateful set %s in namespace %s: %w", s.Name, ns, err)
		}
	}
	return nil
}

// DeletePVCs deletes every PersistentVolumeClaim in ns.
func (k *Kube) DeletePVCs(ctx context.Context, ns string) error {
	pvcs := k.typed.CoreV1().PersistentVolumeClaims(ns)
	list, err := pvcs.List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("could not list the storage volumes in namespace %s: %w", ns, err)
	}
	for _, p := range list.Items {
		if err := pvcs.Delete(ctx, p.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("could not delete storage volume %s in namespace %s: %w", p.Name, ns, err)
		}
	}
	return nil
}
