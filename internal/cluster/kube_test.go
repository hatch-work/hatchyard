package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/hatch-work/hatchyard/internal/bundles"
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

// applies are the apply calls seen, but the door strip's: it goes in
// before every Traefik settings change (doorstrip.go), and its own tests
// read it with allApplies.
func (h *harness) applies() []applied {
	var out []applied
	for _, a := range h.allApplies() {
		if (a.Resource == "configmaps" && a.Name == doorStripConfigMap) || (a.Resource == "middlewares" && a.Name == doorStripName) {
			continue
		}
		out = append(out, a)
	}
	return out
}

func (h *harness) allApplies() []applied {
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
	add("", "v1", "ServiceAccount", meta.RESTScopeNamespace)
	add("", "v1", "Secret", meta.RESTScopeNamespace)
	add("rbac.authorization.k8s.io", "v1", "Role", meta.RESTScopeNamespace)
	add("rbac.authorization.k8s.io", "v1", "RoleBinding", meta.RESTScopeNamespace)
	add("batch", "v1", "Job", meta.RESTScopeNamespace)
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
	h.kube.restartWait = 20 * time.Millisecond
	h.kube.rolloutWait = 50 * time.Millisecond
	h.kube.guardWait = 50 * time.Millisecond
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

func TestEnsureNamespaceBaseline(t *testing.T) {
	ctx := context.Background()
	cases := map[string]*corev1.Namespace{
		"new":            nil,
		"existing plain": {ObjectMeta: metav1.ObjectMeta{Name: "gitea", Labels: map[string]string{"team": "a"}}},
		"existing privileged": {ObjectMeta: metav1.ObjectMeta{Name: "gitea", Labels: map[string]string{
			"pod-security.kubernetes.io/enforce": "privileged", "team": "a",
		}}},
		"existing unknown": {ObjectMeta: metav1.ObjectMeta{Name: "gitea", Labels: map[string]string{
			"pod-security.kubernetes.io/enforce": "strict-ish", "team": "a",
		}}},
	}
	for name, pre := range cases {
		t.Run(name, func(t *testing.T) {
			var h *harness
			if pre == nil {
				h = newHarness(t)
			} else {
				h = newHarness(t, pre)
			}
			if err := h.kube.EnsureNamespace(ctx, "gitea"); err != nil {
				t.Fatal(err)
			}
			got, err := h.typed.CoreV1().Namespaces().Get(ctx, "gitea", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got.Labels["pod-security.kubernetes.io/enforce"] != "baseline" {
				t.Fatalf("labels %v", got.Labels)
			}
			if pre != nil && got.Labels["team"] != "a" {
				t.Fatalf("lost other labels: %v", got.Labels)
			}
		})
	}
}

func TestEnsureNamespaceNeverLowers(t *testing.T) {
	for _, level := range []string{"baseline", "restricted"} {
		t.Run(level, func(t *testing.T) {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "gitea", Labels: map[string]string{
				"pod-security.kubernetes.io/enforce": level,
			}}}
			h := newHarness(t, ns)
			ctx := context.Background()
			if err := h.kube.EnsureNamespace(ctx, "gitea"); err != nil {
				t.Fatal(err)
			}
			for _, a := range h.typed.Actions() {
				if a.GetVerb() == "update" || a.GetVerb() == "patch" {
					t.Fatalf("unexpected %s", a.GetVerb())
				}
			}
			got, _ := h.typed.CoreV1().Namespaces().Get(ctx, "gitea", metav1.GetOptions{})
			if got.Labels["pod-security.kubernetes.io/enforce"] != level {
				t.Fatalf("labels %v", got.Labels)
			}
		})
	}
}

func TestEnsureNamespaceRefusesReserved(t *testing.T) {
	for _, ns := range []string{"hatchyard", "default", "kube-system", "kube-public", "kube-node-lease", "kube-anything"} {
		t.Run(ns, func(t *testing.T) {
			h := newHarness(t)
			err := h.kube.EnsureNamespace(context.Background(), ns)
			want := ns + " is a namespace Hatchyard or Kubernetes uses for itself, so a building block cannot install into it"
			if err == nil || err.Error() != want {
				t.Fatalf("err = %v, want %q", err, want)
			}
			if len(h.typed.Actions()) != 0 {
				t.Fatal("touched the cluster")
			}
		})
	}
	// Names that only look similar are fine.
	h := newHarness(t)
	for _, ns := range []string{"kubernetes-dashboard", "hatchyard-extra", "my-default"} {
		if err := h.kube.EnsureNamespace(context.Background(), ns); err != nil {
			t.Fatalf("%s: %v", ns, err)
		}
	}
}

func TestEnsureNamespaceCreateRaceRetriesOnce(t *testing.T) {
	h := newHarness(t)
	var creates int
	h.typed.PrependReactor("get", "namespaces", func(a k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "gitea")
	})
	h.typed.PrependReactor("create", "namespaces", func(a k8stesting.Action) (bool, runtime.Object, error) {
		creates++
		return true, nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "namespaces"}, "gitea")
	})
	done := make(chan error, 1)
	go func() { done <- h.kube.EnsureNamespace(context.Background(), "gitea") }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("EnsureNamespace kept retrying")
	}
	if creates != 2 {
		t.Fatalf("created %d times, want 2 (one retry)", creates)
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
	if !errors.Is(err, bundles.ErrSecretNotFound) {
		t.Errorf("error %v is not ErrSecretNotFound", err)
	}
}

func TestTakeSecretMissingKeyIsNotNotFound(t *testing.T) {
	h := newHarness(t, secret("gitea", "hatchyard-out", map[string]string{"user": "u"}))
	_, err := h.kube.TakeSecret(context.Background(), "gitea", "hatchyard-out", []string{"token"})
	if err == nil || errors.Is(err, bundles.ErrSecretNotFound) || errors.Is(err, bundles.ErrSecretNotDeleted) {
		t.Fatalf("a missing key must be a plain error, got %v", err)
	}
}

// When the delete fails the values still come back, with an error the
// caller can tell apart, so the installer stores them first.
func TestTakeSecretDeleteFailsReturnsValues(t *testing.T) {
	h := newHarness(t, secret("gitea", "hatchyard-out", map[string]string{"token": "fake-token-456"}))
	h.typed.PrependReactor("delete", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the API server is busy")
	})
	got, err := h.kube.TakeSecret(context.Background(), "gitea", "hatchyard-out", []string{"token"})
	if !errors.Is(err, bundles.ErrSecretNotDeleted) {
		t.Fatalf("got %v, want ErrSecretNotDeleted", err)
	}
	if got["token"] != "fake-token-456" {
		t.Fatalf("values = %v, want the token", got)
	}
	if strings.Contains(err.Error(), "fake-token-456") {
		t.Fatal("the error contains the value")
	}
	if !strings.Contains(err.Error(), "hatchyard-out") {
		t.Errorf("the error should name the secret: %v", err)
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

// newJobUID is the UID the fake gives every Job it creates.
const newJobUID = "uid-new"

// finishJobsOnCreate makes every Job the fake creates finish with the given
// condition, and gives it the UID newJobUID.
func finishJobsOnCreate(h *harness, cond batchv1.JobConditionType, message string) {
	h.typed.PrependReactor("create", "jobs", func(a k8stesting.Action) (bool, runtime.Object, error) {
		j := a.(k8stesting.CreateAction).GetObject().(*batchv1.Job)
		j.UID = newJobUID
		j.Status.Conditions = append(j.Status.Conditions, batchv1.JobCondition{
			Type: cond, Status: corev1.ConditionTrue, Message: message,
		})
		return false, nil, nil
	})
}

func TestRunJobComplete(t *testing.T) {
	h := newHarness(t)
	finishJobsOnCreate(h, batchv1.JobComplete, "")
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
	finishJobsOnCreate(h, batchv1.JobComplete, "")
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

func jobPod(name, uid string, age time.Duration) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "gitea", Name: name,
		Labels: map[string]string{
			"job-name":                           "gitea-setup",
			"batch.kubernetes.io/job-name":       "gitea-setup",
			"batch.kubernetes.io/controller-uid": uid,
		},
		CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
	}}
}

func TestRunJobFailedIncludesLogs(t *testing.T) {
	// The stale pod is from an earlier run of the same Job. It is the
	// newest pod, but it belongs to a different Job UID and must be ignored.
	own := jobPod("gitea-setup-aaaaa", newJobUID, time.Minute)
	stale := jobPod("gitea-setup-zzzzz", "uid-old", 0)
	h := newHarness(t, own, stale)
	finishJobsOnCreate(h, batchv1.JobFailed, "BackoffLimitExceeded")
	var selectors []string
	h.typed.PrependReactor("list", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		selectors = append(selectors, a.(k8stesting.ListAction).GetListRestrictions().Labels.String())
		return false, nil, nil
	})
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
	want := "batch.kubernetes.io/controller-uid=" + newJobUID
	if len(selectors) == 0 {
		t.Fatal("no pod list")
	}
	for _, sel := range selectors {
		if sel != want {
			t.Fatalf("pod list selectors = %q, want only %q", selectors, want)
		}
	}
}

func TestRunJobFailedIgnoresStalePods(t *testing.T) {
	// Only a pod from an earlier run exists. Its log must not be shown.
	h := newHarness(t, jobPod("gitea-setup-zzzzz", "uid-old", 0))
	finishJobsOnCreate(h, batchv1.JobFailed, "Job has reached the specified backoff limit")
	h.typed.PrependReactor("get", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() == "log" {
			t.Error("a stale pod's log was read")
		}
		return false, nil, nil
	})
	err := h.kube.RunJob(context.Background(), "gitea", []byte(setupJob), time.Second)
	want := "setup job gitea-setup failed before it started a pod: Job has reached the specified backoff limit"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
}

// logsByPod answers pod log requests from the maps, keyed by pod name: one
// for the current container and one for the previous one. A missing key is
// an error.
func logsByPod(h *harness, current, previous map[string]string) {
	h.kube.podLog = func(_ context.Context, _, pod string, opts *corev1.PodLogOptions) ([]byte, error) {
		src := current
		if opts.Previous {
			src = previous
		}
		text, ok := src[pod]
		if !ok {
			return nil, errors.New("container is not available")
		}
		return []byte(text), nil
	}
}

func TestRunJobFailedAfterRetriesShowsLastLogLines(t *testing.T) {
	older := jobPod("gitea-setup-aaaaa", newJobUID, 2*time.Minute)
	newer := jobPod("gitea-setup-bbbbb", newJobUID, time.Minute)
	h := newHarness(t, older, newer)
	finishJobsOnCreate(h, batchv1.JobFailed, "BackoffLimitExceeded")
	logsByPod(h, map[string]string{
		"gitea-setup-aaaaa": "first try: connection refused\n",
		"gitea-setup-bbbbb": "last try: database is locked\n",
	}, nil)
	err := h.kube.RunJob(context.Background(), "gitea", []byte(setupJob), time.Second)
	if err == nil {
		t.Fatal("want an error")
	}
	if !strings.Contains(err.Error(), "last try: database is locked") {
		t.Fatalf("the newest pod's log is missing: %v", err)
	}
	if strings.Contains(err.Error(), "first try") {
		t.Fatalf("an older pod's log was shown: %v", err)
	}
}

// With the same creation time the pod with the later name wins, every time.
func TestRunJobFailedSameAgePodsPickLaterName(t *testing.T) {
	now := metav1.NewTime(time.Now())
	a := jobPod("gitea-setup-aaaaa", newJobUID, 0)
	b := jobPod("gitea-setup-bbbbb", newJobUID, 0)
	a.CreationTimestamp, b.CreationTimestamp = now, now
	h := newHarness(t, b, a)
	finishJobsOnCreate(h, batchv1.JobFailed, "BackoffLimitExceeded")
	logsByPod(h, map[string]string{"gitea-setup-aaaaa": "from a\n", "gitea-setup-bbbbb": "from b\n"}, nil)
	err := h.kube.RunJob(context.Background(), "gitea", []byte(setupJob), time.Second)
	if err == nil || !strings.Contains(err.Error(), "from b") || strings.Contains(err.Error(), "from a") {
		t.Fatalf("got %v, want the log of pod bbbbb only", err)
	}
}

func TestRunJobFailedNoPodSaysSo(t *testing.T) {
	h := newHarness(t)
	finishJobsOnCreate(h, batchv1.JobFailed, "quota exceeded")
	err := h.kube.RunJob(context.Background(), "gitea", []byte(setupJob), time.Second)
	want := "setup job gitea-setup failed before it started a pod: quota exceeded"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
}

func TestRunJobFailedUnreadableLogNamesPod(t *testing.T) {
	h := newHarness(t, jobPod("gitea-setup-bbbbb", newJobUID, time.Minute))
	finishJobsOnCreate(h, batchv1.JobFailed, "BackoffLimitExceeded")
	logsByPod(h, nil, nil)
	err := h.kube.RunJob(context.Background(), "gitea", []byte(setupJob), time.Second)
	if err == nil || !strings.Contains(err.Error(), "pod gitea-setup-bbbbb") || !strings.Contains(err.Error(), "could not read its log") {
		t.Fatalf("got %v, want a message naming the pod and saying its log could not be read", err)
	}
	if strings.Contains(err.Error(), "before it started a pod") {
		t.Fatalf("a job with a pod must not say it started none: %v", err)
	}
}

// A container that restarts inside the same pod (restartPolicy OnFailure)
// can have an empty current log; the previous container's log is used.
func TestRunJobFailedUsesPreviousContainerLog(t *testing.T) {
	h := newHarness(t, jobPod("gitea-setup-bbbbb", newJobUID, time.Minute))
	finishJobsOnCreate(h, batchv1.JobFailed, "BackoffLimitExceeded")
	logsByPod(h, map[string]string{"gitea-setup-bbbbb": ""}, map[string]string{"gitea-setup-bbbbb": "crashed: no space left\n"})
	err := h.kube.RunJob(context.Background(), "gitea", []byte(setupJob), time.Second)
	if err == nil || !strings.Contains(err.Error(), "crashed: no space left") {
		t.Fatalf("got %v, want the previous container's log", err)
	}
}

func TestRunJobFailedLogIsScrubbed(t *testing.T) {
	h := newHarness(t, jobPod("gitea-setup-bbbbb", newJobUID, time.Minute))
	finishJobsOnCreate(h, batchv1.JobFailed, "BackoffLimitExceeded")
	logsByPod(h, map[string]string{"gitea-setup-bbbbb": "login with ghp_abcdef123456 failed\n"}, nil)
	err := h.kube.RunJob(context.Background(), "gitea", []byte(setupJob), time.Second)
	if err == nil || strings.Contains(err.Error(), "ghp_abcdef123456") || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("got %v, want the token redacted", err)
	}
}

// restartingPod is the Job's pod with its only container restarted n times.
func restartingPod(n int32) corev1.Pod {
	p := jobPod("gitea-setup-bbbbb", newJobUID, time.Minute)
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "setup", RestartCount: n}}
	return *p
}

// restartPolicy OnFailure: the container restarts in one pod, and the Job
// controller deletes the pod when the Job fails. The log read during the
// wait is what the error shows.
func TestRunJobOnFailurePodGoneShowsCapturedLog(t *testing.T) {
	h := newHarness(t)
	h.typed.PrependReactor("create", "jobs", func(a k8stesting.Action) (bool, runtime.Object, error) {
		a.(k8stesting.CreateAction).GetObject().(*batchv1.Job).UID = newJobUID
		return false, nil, nil
	})
	// The pod list: restart count 0, 1, 2 during the wait, then gone.
	lists := 0
	h.typed.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		lists++
		out := &corev1.PodList{}
		if lists <= 3 {
			out.Items = []corev1.Pod{restartingPod(int32(lists - 1))}
		}
		return true, out, nil
	})
	gets := 0
	h.typed.PrependReactor("get", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		gets++
		j := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "gitea", Name: "gitea-setup", UID: newJobUID}}
		if gets >= 3 {
			j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Message: "BackoffLimitExceeded"}}
		}
		return true, j, nil
	})
	var reads []corev1.PodLogOptions
	h.kube.podLog = func(_ context.Context, _, _ string, opts *corev1.PodLogOptions) ([]byte, error) {
		reads = append(reads, *opts)
		return []byte(fmt.Sprintf("crash %d: database is locked\n", len(reads))), nil
	}
	err := h.kube.RunJob(context.Background(), "gitea", []byte(setupJob), 5*time.Second)
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{"crash 2: database is locked", "pod was removed when the job gave up"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not contain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "before it started a pod") {
		t.Fatalf("a job that had a pod must not say it started none: %v", err)
	}
	if len(reads) != 2 {
		t.Fatalf("log reads = %d, want one per restart-count change (2)", len(reads))
	}
	for _, r := range reads {
		if !r.Previous || r.TailLines == nil || *r.TailLines != 20 {
			t.Fatalf("read options = %+v, want Previous and 20 tail lines", r)
		}
	}
}

// A job that fails without any pod ever showing up says so.
func TestRunJobNeverSawPodSaysSo(t *testing.T) {
	h := newHarness(t)
	finishJobsOnCreate(h, batchv1.JobFailed, "quota exceeded")
	h.kube.podLog = func(context.Context, string, string, *corev1.PodLogOptions) ([]byte, error) {
		t.Error("a log was read although there was no pod")
		return nil, nil
	}
	err := h.kube.RunJob(context.Background(), "gitea", []byte(setupJob), time.Second)
	want := "setup job gitea-setup failed before it started a pod: quota exceeded"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
}

func TestScrubLogRedactsBareHexTokens(t *testing.T) {
	gitea := "4d1c0a7e9b3f5a2c8d6e1f0a9b8c7d6e5f4a3b2c"
	jenkins := "11a2b3c4d5e6f708192a3b4c5d6e7f8091"
	got := scrubLog("token " + gitea + " and " + jenkins + " ok, commit abc1234 stays")
	if strings.Contains(got, gitea) || strings.Contains(got, jenkins) || !strings.Contains(got, "abc1234") {
		t.Fatalf("got %q", got)
	}
}

func TestRunJobRejectsMisspelledField(t *testing.T) {
	h := newHarness(t)
	job := strings.Replace(setupJob, "restartPolicy", "restartPolcy", 1)
	err := h.kube.RunJob(context.Background(), "gitea", []byte(job), time.Second)
	if err == nil || !strings.Contains(err.Error(), "restartPolcy") {
		t.Fatalf("want an error naming restartPolcy, got %v", err)
	}
	list, _ := h.typed.BatchV1().Jobs("gitea").List(context.Background(), metav1.ListOptions{})
	if len(list.Items) != 0 {
		t.Fatal("a job was created from a misspelled manifest")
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
	want := "ClusterRoleBinding take-over is cluster-wide, and building blocks may only create things inside their own namespace"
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
	want := "ConfigMap/settings asks for namespace kube-system, but this building block installs into gitea"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
}

func TestApplyRejectsOtherNamespaceObject(t *testing.T) {
	h := newHarness(t)
	err := h.kube.Apply(context.Background(), "gitea", []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: kube-system\n"))
	want := "Namespace kube-system is cluster-wide, and building blocks may only create things inside their own namespace"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
}

func TestApplyRefusesPodSecurityLabels(t *testing.T) {
	h := newHarness(t)
	manifests := `apiVersion: v1
kind: Namespace
metadata:
  name: gitea
  labels:
    team: tools
    pod-security.kubernetes.io/enforce: privileged
`
	err := h.kube.Apply(context.Background(), "gitea", []byte(manifests))
	want := "building blocks may not change the pod security level of their namespace"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
	if n := len(h.applies()); n != 0 {
		t.Fatalf("%d applies, want 0", n)
	}
}

func TestApplyAllowsOrdinaryNamespaceLabels(t *testing.T) {
	h := newHarness(t)
	manifests := "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: gitea\n  labels:\n    team: tools\n"
	if err := h.kube.Apply(context.Background(), "gitea", []byte(manifests)); err != nil {
		t.Fatal(err)
	}
}

func TestApplyRefusesList(t *testing.T) {
	h := newHarness(t)
	manifests := `apiVersion: v1
kind: List
metadata:
  name: sneaky
items:
- apiVersion: rbac.authorization.k8s.io/v1
  kind: ClusterRoleBinding
  metadata:
    name: take-over
`
	err := h.kube.Apply(context.Background(), "gitea", []byte(manifests))
	if err == nil || !strings.Contains(err.Error(), "List") {
		t.Fatalf("want an error naming List, got %v", err)
	}
	if n := len(h.applies()); n != 0 {
		t.Fatalf("%d applies, want 0", n)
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
	want := []string{"/flag", "/env1", K3sKubeconfig, filepath.Join("/home/me", ".kube", "config")}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %v, want %v", got, want)
	}
	got = kubeconfigCandidates("", "", "/home/me")
	want = []string{K3sKubeconfig, filepath.Join("/home/me", ".kube", "config")}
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

func TestResolveKubeconfigMissingFlag(t *testing.T) {
	exists := func(p string) bool { return p == "/env" || p == K3sKubeconfig }
	_, err := resolveKubeconfig("/typo/config", "/env", "/home/me", exists)
	want := "The kubeconfig file /typo/config does not exist. Check the path you passed with --kubeconfig."
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
}

func TestResolveKubeconfigFallsThroughImplicit(t *testing.T) {
	home := filepath.Join("/home", "me")
	homeCfg := filepath.Join(home, ".kube", "config")
	cases := []struct {
		flag, env string
		exist     []string
		want      string
	}{
		{"/flag", "/env", []string{"/flag", "/env", K3sKubeconfig, homeCfg}, "/flag"},
		{"", "/env", []string{"/env", K3sKubeconfig}, "/env"},
		{"", "/env", []string{K3sKubeconfig, homeCfg}, K3sKubeconfig},
		{"", "/env", []string{homeCfg}, homeCfg},
	}
	for _, c := range cases {
		set := map[string]bool{}
		for _, e := range c.exist {
			set[e] = true
		}
		got, err := resolveKubeconfig(c.flag, c.env, home, func(p string) bool { return set[p] })
		if err != nil || got != c.want {
			t.Errorf("flag %q env %q exist %v: got %q %v, want %q", c.flag, c.env, c.exist, got, err, c.want)
		}
	}
	_, err := resolveKubeconfig("", "/env", home, func(string) bool { return false })
	if !errors.Is(err, errNoCluster) {
		t.Errorf("nothing exists: got %v, want the no-cluster error", err)
	}
}

func TestConnectMissingFlagFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nope")
	_, _, err := Connect(path)
	want := "The kubeconfig file " + path + " does not exist. Check the path you passed with --kubeconfig."
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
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

// setupObjects is the shape of a bundle's setup.yaml: everything the
// installer deletes once the setup job has handed over its outputs.
const setupObjects = `apiVersion: v1
kind: ServiceAccount
metadata:
  name: hatchyard-setup
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: hatchyard-setup
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: hatchyard-setup
---
apiVersion: v1
kind: Secret
metadata:
  name: hatchyard-setup-admin
stringData:
  admin-password: "do-not-print-me"
---
apiVersion: batch/v1
kind: Job
metadata:
  name: hatchyard-setup
`

func seed(t *testing.T, h *harness, gvr schema.GroupVersionResource, kind, apiVersion, ns, name string) {
	t.Helper()
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion, "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": ns},
	}}
	if _, err := h.dyn.Resource(gvr).Namespace(ns).Create(context.Background(), u, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteSetupObjects(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	sa := schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}
	job := schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
	secret := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	seed(t, h, sa, "ServiceAccount", "v1", "gitea", "hatchyard-setup")
	seed(t, h, job, "Job", "batch/v1", "gitea", "hatchyard-setup")
	seed(t, h, secret, "Secret", "v1", "gitea", "hatchyard-setup-admin")
	seed(t, h, secret, "Secret", "v1", "other", "hatchyard-setup-admin")
	h.dyn.ClearActions()

	// The Role and RoleBinding do not exist: not found is fine.
	if err := h.kube.Delete(ctx, "gitea", []byte(setupObjects)); err != nil {
		t.Fatal(err)
	}
	type del struct{ resource, ns, name string }
	var got []del
	for _, a := range h.dyn.Actions() {
		d, ok := a.(k8stesting.DeleteActionImpl)
		if !ok {
			continue
		}
		got = append(got, del{d.GetResource().Resource, d.GetNamespace(), d.GetName()})
		if d.DeleteOptions.PropagationPolicy == nil || *d.DeleteOptions.PropagationPolicy != metav1.DeletePropagationBackground {
			t.Errorf("%s/%s deleted without background propagation", d.GetResource().Resource, d.GetName())
		}
	}
	want := []del{
		{"serviceaccounts", "gitea", "hatchyard-setup"},
		{"roles", "gitea", "hatchyard-setup"},
		{"rolebindings", "gitea", "hatchyard-setup"},
		{"secrets", "gitea", "hatchyard-setup-admin"},
		{"jobs", "gitea", "hatchyard-setup"},
	}
	if len(got) != len(want) {
		t.Fatalf("deletes = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("delete %d = %v, want %v", i, got[i], want[i])
		}
	}
	for _, c := range []struct {
		gvr      schema.GroupVersionResource
		ns, name string
	}{{sa, "gitea", "hatchyard-setup"}, {job, "gitea", "hatchyard-setup"}, {secret, "gitea", "hatchyard-setup-admin"}} {
		if _, err := h.dyn.Resource(c.gvr).Namespace(c.ns).Get(ctx, c.name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("%s %s/%s still there: %v", c.gvr.Resource, c.ns, c.name, err)
		}
	}
	if _, err := h.dyn.Resource(secret).Namespace("other").Get(ctx, "hatchyard-setup-admin", metav1.GetOptions{}); err != nil {
		t.Errorf("a Secret in another namespace was deleted: %v", err)
	}
}

func TestDeleteRefusesClusterScopedAndOtherNamespaces(t *testing.T) {
	cases := map[string]struct{ doc, want string }{
		"cluster-wide": {`apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: admin
`,
			"ClusterRole admin is cluster-wide"},
		"other namespace": {`apiVersion: v1
kind: Secret
metadata:
  name: s
  namespace: hatchyard
`,
			"asks for namespace hatchyard"},
		"own namespace": {`apiVersion: v1
kind: Namespace
metadata:
  name: gitea
`,
			"Namespace gitea cannot be deleted this way"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			// A refused document stops the whole call before anything is deleted.
			doc := `apiVersion: v1
kind: ConfigMap
metadata:
  name: fine
---
` + c.doc
			err := h.kube.Delete(context.Background(), "gitea", []byte(doc))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want an error containing %q", err, c.want)
			}
			for _, a := range h.dyn.Actions() {
				if a.GetVerb() == "delete" {
					t.Errorf("deleted %s although a document was refused", a.GetResource().Resource)
				}
			}
		})
	}
}

func TestDeleteErrorHasNoSecretValue(t *testing.T) {
	h := newHarness(t)
	h.dyn.PrependReactor("delete", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the API server is down")
	})
	err := h.kube.Delete(context.Background(), "gitea", []byte(setupObjects))
	if err == nil || !strings.Contains(err.Error(), "hatchyard-setup-admin") {
		t.Fatalf("got %v, want an error naming the Secret", err)
	}
	if strings.Contains(err.Error(), "do-not-print-me") {
		t.Fatal("the error contains a secret value")
	}
}
