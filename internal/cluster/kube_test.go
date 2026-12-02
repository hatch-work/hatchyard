package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// applied is one server-side apply call seen by the fake dynamic client.
type applied struct {
	Resource  string
	Namespace string
	Name      string
	PatchType types.PatchType
	Opts      metav1.PatchOptions
	Body      map[string]any
}

type harness struct {
	kube  *Kube
	typed *fake.Clientset
	dyn   *dynamicfake.FakeDynamicClient

	mu      sync.Mutex
	applied []applied
}

func (h *harness) applies() []applied {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]applied(nil), h.applied...)
}

func testMapper() meta.RESTMapper {
	m := meta.NewDefaultRESTMapper(nil)
	add := func(group, version, kind string, scope meta.RESTScope) {
		m.Add(schema.GroupVersionKind{Group: group, Version: version, Kind: kind}, scope)
	}
	add("", "v1", "ConfigMap", meta.RESTScopeNamespace)
	add("", "v1", "Service", meta.RESTScopeNamespace)
	add("apps", "v1", "Deployment", meta.RESTScopeNamespace)
	add("", "v1", "Namespace", meta.RESTScopeRoot)
	add("rbac.authorization.k8s.io", "v1", "ClusterRoleBinding", meta.RESTScopeRoot)
	add("rbac.authorization.k8s.io", "v1", "ClusterRole", meta.RESTScopeRoot)
	return m
}

func newHarness(t *testing.T, objs ...runtime.Object) *harness {
	t.Helper()
	h := &harness{
		typed: fake.NewClientset(objs...),
		dyn:   dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()),
	}
	// The fake dynamic client cannot do server-side apply on objects that
	// do not exist yet, so record the patch the real code sends instead.
	h.dyn.PrependReactor("patch", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		p := a.(k8stesting.PatchAction)
		var body map[string]any
		if err := json.Unmarshal(p.GetPatch(), &body); err != nil {
			t.Errorf("patch body is not JSON: %v", err)
		}
		var opts metav1.PatchOptions
		if pa, ok := a.(k8stesting.PatchActionImpl); ok {
			opts = pa.PatchOptions
		}
		h.mu.Lock()
		h.applied = append(h.applied, applied{
			Resource:  p.GetResource().Resource,
			Namespace: p.GetNamespace(),
			Name:      p.GetName(),
			PatchType: p.GetPatchType(),
			Opts:      opts,
			Body:      body,
		})
		h.mu.Unlock()
		return true, nil, nil
	})
	h.kube = newKube(h.typed, h.dyn, testMapper())
	h.kube.poll = time.Millisecond
	return h
}

func TestEnsureNamespaceIdempotent(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := h.kube.EnsureNamespace(ctx, "gitea"); err != nil {
			t.Fatalf("call %d: %v", i+1, err)
		}
	}
	if _, err := h.typed.CoreV1().Namespaces().Get(ctx, "gitea", metav1.GetOptions{}); err != nil {
		t.Fatalf("namespace not created: %v", err)
	}
}

func TestEnsureNamespaceTerminating(t *testing.T) {
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "gitea"},
		Status:     corev1.NamespaceStatus{Phase: corev1.NamespaceTerminating},
	}
	h := newHarness(t, ns)
	err := h.kube.EnsureNamespace(context.Background(), "gitea")
	if err == nil || !strings.Contains(err.Error(), "still being deleted") {
		t.Fatalf("want a 'still being deleted' error, got %v", err)
	}
}

func secret(ns, name string, data map[string]string) *corev1.Secret {
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Data: map[string][]byte{}}
	for k, v := range data {
		s.Data[k] = []byte(v)
	}
	return s
}

func TestTakeSecretDeletes(t *testing.T) {
	h := newHarness(t, secret("gitea", "hatchyard-out", map[string]string{
		"token": "fake-token-123", "user": "hatchyard-bot", "extra": "x",
	}))
	ctx := context.Background()
	got, err := h.kube.TakeSecret(ctx, "gitea", "hatchyard-out", []string{"token", "user"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["token"] != "fake-token-123" || got["user"] != "hatchyard-bot" {
		t.Fatalf("got %v", got)
	}
	_, err = h.typed.CoreV1().Secrets("gitea").Get(ctx, "hatchyard-out", metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("secret should be deleted, get returned %v", err)
	}
}

func TestTakeSecretMissingKey(t *testing.T) {
	h := newHarness(t, secret("gitea", "hatchyard-out", map[string]string{"user": "fake-user-value"}))
	_, err := h.kube.TakeSecret(context.Background(), "gitea", "hatchyard-out", []string{"user", "token"})
	if err == nil {
		t.Fatal("want an error")
	}
	want := "the setup job did not write token into secret hatchyard-out"
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not contain %q", err, want)
	}
	if strings.Contains(err.Error(), "fake-user-value") {
		t.Fatalf("error leaks a secret value: %q", err)
	}
}

func TestTakeSecretAbsent(t *testing.T) {
	h := newHarness(t)
	_, err := h.kube.TakeSecret(context.Background(), "gitea", "hatchyard-out", []string{"token"})
	if err == nil || !strings.Contains(err.Error(), "hatchyard-out") {
		t.Fatalf("want an error naming the secret, got %v", err)
	}
}

const setupJob = `apiVersion: batch/v1
kind: Job
metadata:
  name: gitea-setup
  namespace: somewhere-else
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: setup
        image: busybox
        command: ["true"]
`

// finishJobsOnCreate makes every Job the fake creates finish with the given
// condition.
func finishJobsOnCreate(h *harness, cond batchv1.JobConditionType) {
	h.typed.PrependReactor("create", "jobs", func(a k8stesting.Action) (bool, runtime.Object, error) {
		j := a.(k8stesting.CreateAction).GetObject().(*batchv1.Job)
		j.Status.Conditions = append(j.Status.Conditions, batchv1.JobCondition{
			Type: cond, Status: corev1.ConditionTrue,
		})
		return false, nil, nil
	})
}

func TestRunJobComplete(t *testing.T) {
	h := newHarness(t)
	finishJobsOnCreate(h, batchv1.JobComplete)
	ctx := context.Background()
	if err := h.kube.RunJob(ctx, "gitea", []byte(setupJob), time.Second); err != nil {
		t.Fatal(err)
	}
	j, err := h.typed.BatchV1().Jobs("gitea").Get(ctx, "gitea-setup", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("job not created in the bundle namespace: %v", err)
	}
	if j.Namespace != "gitea" {
		t.Fatalf("namespace = %q", j.Namespace)
	}
}

func TestRunJobReplacesPriorJob(t *testing.T) {
	prior := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: "gitea", Name: "gitea-setup", Labels: map[string]string{"old": "yes"}},
	}
	h := newHarness(t, prior)
	finishJobsOnCreate(h, batchv1.JobComplete)
	var deletes []metav1.DeleteOptions
	h.typed.PrependReactor("delete", "jobs", func(a k8stesting.Action) (bool, runtime.Object, error) {
		deletes = append(deletes, a.(k8stesting.DeleteActionImpl).DeleteOptions)
		return false, nil, nil
	})
	ctx := context.Background()
	if err := h.kube.RunJob(ctx, "gitea", []byte(setupJob), time.Second); err != nil {
		t.Fatal(err)
	}
	if len(deletes) != 1 {
		t.Fatalf("want 1 delete, got %d", len(deletes))
	}
	if p := deletes[0].PropagationPolicy; p == nil || *p != metav1.DeletePropagationBackground {
		t.Fatalf("delete propagation = %v, want Background", p)
	}
	j, err := h.typed.BatchV1().Jobs("gitea").Get(ctx, "gitea-setup", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if j.Labels["old"] == "yes" {
		t.Fatal("the old job is still there")
	}
}

func TestRunJobFailedIncludesLogs(t *testing.T) {
	older := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "gitea", Name: "gitea-setup-aaaaa", Labels: map[string]string{"job-name": "gitea-setup"},
		CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Minute)),
	}}
	newer := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "gitea", Name: "gitea-setup-bbbbb", Labels: map[string]string{"job-name": "gitea-setup"},
		CreationTimestamp: metav1.NewTime(time.Now()),
	}}
	h := newHarness(t, older, newer)
	finishJobsOnCreate(h, batchv1.JobFailed)
	var tail *int64
	h.typed.PrependReactor("get", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "log" {
			return false, nil, nil
		}
		tail = a.(k8stesting.GenericAction).GetValue().(*corev1.PodLogOptions).TailLines
		return true, &runtime.Unknown{Raw: []byte("creating admin user\nerror: database is locked\n")}, nil
	})
	err := h.kube.RunJob(context.Background(), "gitea", []byte(setupJob), time.Second)
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{
		"setup job gitea-setup failed. Last lines of its log:\n",
		"error: database is locked",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not contain %q", err, want)
		}
	}
	if tail == nil || *tail != 20 {
		t.Fatalf("TailLines = %v, want 20", tail)
	}
}

func TestRunJobTimeout(t *testing.T) {
	h := newHarness(t) // the job never finishes
	err := h.kube.RunJob(context.Background(), "gitea", []byte(setupJob), 30*time.Millisecond)
	want := "setup job gitea-setup did not finish within 30ms"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
}

func TestRunJobRejectsNonJob(t *testing.T) {
	h := newHarness(t)
	err := h.kube.RunJob(context.Background(), "gitea", []byte("apiVersion: v1\nkind: Pod\nmetadata:\n  name: x\n"), time.Second)
	if err == nil {
		t.Fatal("want an error for a Pod")
	}
}

func TestApplyRejectsClusterScopedOutsideAllowList(t *testing.T) {
	h := newHarness(t)
	manifests := `apiVersion: v1
kind: ConfigMap
metadata:
  name: fine
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: take-over
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: cluster-admin
subjects:
- kind: ServiceAccount
  name: default
  namespace: gitea
`
	err := h.kube.Apply(context.Background(), "gitea", []byte(manifests))
	want := "ClusterRoleBinding take-over is cluster-wide, and bundles may only create things inside their own namespace"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
	if n := len(h.applies()); n != 0 {
		t.Fatalf("nothing should be applied when one document is refused, got %d applies", n)
	}
}

func TestApplyMultiDoc(t *testing.T) {
	h := newHarness(t)
	manifests := `
---
apiVersion: v1
kind: Namespace
metadata:
  name: gitea
---
# just a comment
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: settings
data:
  a: "1"
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: gitea
spec: {}
`
	if err := h.kube.Apply(context.Background(), "gitea", []byte(manifests)); err != nil {
		t.Fatal(err)
	}
	got := h.applies()
	if len(got) != 3 {
		t.Fatalf("want 3 applies, got %d: %+v", len(got), got)
	}
	wantRes := []struct{ res, ns, name string }{
		{"namespaces", "", "gitea"},
		{"configmaps", "gitea", "settings"},
		{"deployments", "gitea", "web"},
	}
	for i, w := range wantRes {
		a := got[i]
		if a.Resource != w.res || a.Namespace != w.ns || a.Name != w.name {
			t.Errorf("apply %d = %s %s/%s, want %s %s/%s", i, a.Resource, a.Namespace, a.Name, w.res, w.ns, w.name)
		}
		if a.PatchType != types.ApplyPatchType {
			t.Errorf("apply %d patch type = %s", i, a.PatchType)
		}
		if a.Opts.FieldManager != "hatchyard" {
			t.Errorf("apply %d field manager = %q", i, a.Opts.FieldManager)
		}
		if a.Opts.Force == nil || !*a.Opts.Force {
			t.Errorf("apply %d is not forced", i)
		}
	}
	md := got[1].Body["metadata"].(map[string]any)
	if md["namespace"] != "gitea" {
		t.Errorf("configmap body namespace = %v, want gitea", md["namespace"])
	}
}

func TestApplyRejectsOtherNamespace(t *testing.T) {
	h := newHarness(t)
	manifests := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n  namespace: kube-system\n"
	err := h.kube.Apply(context.Background(), "gitea", []byte(manifests))
	want := "ConfigMap/settings asks for namespace kube-system, but this bundle installs into gitea"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
}

func TestApplyRejectsOtherNamespaceObject(t *testing.T) {
	h := newHarness(t)
	err := h.kube.Apply(context.Background(), "gitea", []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: kube-system\n"))
	want := "Namespace kube-system is cluster-wide, and bundles may only create things inside their own namespace"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
}

func TestApplyUnknownKind(t *testing.T) {
	h := newHarness(t)
	err := h.kube.Apply(context.Background(), "gitea", []byte("apiVersion: example.com/v1\nkind: Widget\nmetadata:\n  name: w\n"))
	if err == nil || !strings.Contains(err.Error(), "Widget") {
		t.Fatalf("want an error naming Widget, got %v", err)
	}
}

func TestDeleteNamespace(t *testing.T) {
	h := newHarness(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "gitea"}})
	ctx := context.Background()
	if err := h.kube.DeleteNamespace(ctx, "gitea"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.typed.CoreV1().Namespaces().Get(ctx, "gitea", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("namespace still there: %v", err)
	}
	if err := h.kube.DeleteNamespace(ctx, "gitea"); err != nil {
		t.Fatalf("deleting an absent namespace: %v", err)
	}
}

func TestDeletePVCs(t *testing.T) {
	pvc := func(ns, name string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	}
	h := newHarness(t, pvc("gitea", "data"), pvc("gitea", "db"), pvc("other", "keep"))
	ctx := context.Background()
	if err := h.kube.DeletePVCs(ctx, "gitea"); err != nil {
		t.Fatal(err)
	}
	left, _ := h.typed.CoreV1().PersistentVolumeClaims("gitea").List(ctx, metav1.ListOptions{})
	if len(left.Items) != 0 {
		t.Fatalf("%d PVCs left in gitea", len(left.Items))
	}
	other, _ := h.typed.CoreV1().PersistentVolumeClaims("other").List(ctx, metav1.ListOptions{})
	if len(other.Items) != 1 {
		t.Fatal("a PVC in another namespace was deleted")
	}
}

func TestKubeconfigCandidates(t *testing.T) {
	sep := string(os.PathListSeparator)
	got := kubeconfigCandidates("/flag", "/env1"+sep+"/env2", "/home/me")
	want := []string{"/flag", "/env1", k3sKubeconfig, filepath.Join("/home/me", ".kube", "config")}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %v, want %v", got, want)
	}
	got = kubeconfigCandidates("", "", "/home/me")
	want = []string{k3sKubeconfig, filepath.Join("/home/me", ".kube", "config")}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("empty flag and env: got %v, want %v", got, want)
	}
}

func TestPickKubeconfig(t *testing.T) {
	cands := []string{"/flag", "/env", "/k3s", "/home"}
	cases := []struct {
		exist []string
		want  string
	}{
		{[]string{"/flag", "/env", "/k3s", "/home"}, "/flag"},
		{[]string{"/env", "/home"}, "/env"},
		{[]string{"/k3s", "/home"}, "/k3s"},
		{[]string{"/home"}, "/home"},
	}
	for _, c := range cases {
		set := map[string]bool{}
		for _, e := range c.exist {
			set[e] = true
		}
		got, ok := pickKubeconfig(cands, func(p string) bool { return set[p] })
		if !ok || got != c.want {
			t.Errorf("exist %v: got %q %v, want %q", c.exist, got, ok, c.want)
		}
	}
	if _, ok := pickKubeconfig(cands, func(string) bool { return false }); ok {
		t.Error("nothing exists, but a path was picked")
	}
}

func TestNoClusterMessage(t *testing.T) {
	want := "No Kubernetes cluster found. Run hatchyard up without --kubeconfig to install one, or pass --kubeconfig <file>."
	if errNoCluster.Error() != want {
		t.Fatalf("got %q", errNoCluster)
	}
}

func TestConnectAPIDoesNotAnswer(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config")
	cfg := `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://127.0.0.1:1
contexts:
- name: c
  context:
    cluster: c
    user: u
current-context: c
users:
- name: u
  user:
    token: fake-test-token
`
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	_, used, err := Connect(path)
	if err == nil {
		t.Fatal("want an error")
	}
	if errors.Is(err, errNoCluster) {
		t.Fatalf("a kubeconfig was found, so this is not the no-cluster error: %v", err)
	}
	want := "Found " + path + ", but the Kubernetes API at https://127.0.0.1:1 does not answer. Is the cluster running?"
	if err.Error() != want {
		t.Fatalf("got %q, want %q", err, want)
	}
	if used != path {
		t.Fatalf("path used = %q", used)
	}
}
