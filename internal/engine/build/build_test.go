package build

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

const testPush = "PushPassword0123456789abcdef"

func publicResolver(context.Context, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("140.82.112.3")}, nil
}

// runCluster plays the cluster's part: when the build Job appears it makes
// its pod, with kaniko stopped and message as its termination message, and
// marks the Job with cond (reason). It reports what it saw while the build
// ran.
type seen struct {
	job         *batchv1.Job
	tokenSecret bool
}

func runCluster(t *testing.T, c *fake.Clientset, cond batchv1.JobConditionType, reason, message string) <-chan seen {
	t.Helper()
	out := make(chan seen, 1)
	go func() {
		ctx := context.Background()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			list, err := c.BatchV1().Jobs(Namespace).List(ctx, metav1.ListOptions{})
			if err != nil || len(list.Items) == 0 {
				time.Sleep(2 * time.Millisecond)
				continue
			}
			j := list.Items[0]
			_, terr := c.CoreV1().Secrets(Namespace).Get(ctx, tokenSecretName(j.Name), metav1.GetOptions{})
			s := seen{job: j.DeepCopy(), tokenSecret: terr == nil}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: j.Name + "-abcde", Namespace: Namespace, Labels: j.Spec.Template.Labels},
				Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
					Name:  "kaniko",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: message}},
				}}},
			}
			if _, err := c.CoreV1().Pods(Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
				t.Error(err)
			}
			j.Status.Conditions = append(j.Status.Conditions, batchv1.JobCondition{Type: cond, Status: corev1.ConditionTrue, Reason: reason})
			if _, err := c.BatchV1().Jobs(Namespace).UpdateStatus(ctx, &j, metav1.UpdateOptions{}); err != nil {
				t.Error(err)
			}
			out <- s
			return
		}
		t.Error("no build Job appeared")
		close(out)
	}()
	return out
}

func TestBuildPushesAndReturnsDigest(t *testing.T) {
	c := fake.NewClientset()
	b := &Builder{Client: c, PushPassword: testPush, Resolve: publicResolver, Poll: 5 * time.Millisecond}
	digest := "sha256:" + strings.Repeat("0f", 32)
	ch := runCluster(t, c, batchv1.JobComplete, "", digest+"\n")
	req := okRequest()
	req.GitToken = "ghp_secretvalue"
	got, logs, err := b.Build(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if got != digest {
		t.Errorf("digest = %q", got)
	}
	if !strings.Contains(logs, "== clone ==") || !strings.Contains(logs, "== kaniko ==") {
		t.Errorf("logs = %q", logs)
	}
	s := <-ch
	if !s.tokenSecret {
		t.Error("the git token Secret was not there while the build ran")
	}
	ctx := context.Background()
	if _, err := c.CoreV1().Secrets(Namespace).Get(ctx, tokenSecretName(s.job.Name), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the git token Secret was not deleted: %v", err)
	}
	if _, err := c.BatchV1().Jobs(Namespace).Get(ctx, s.job.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the Job was not deleted: %v", err)
	}
	ns, err := c.CoreV1().Namespaces().Get(ctx, Namespace, metav1.GetOptions{})
	if err != nil || ns.Labels["pod-security.kubernetes.io/enforce"] != "baseline" {
		t.Errorf("namespace = %v, %v", ns, err)
	}
	if _, err := c.NetworkingV1().NetworkPolicies(Namespace).Get(ctx, NetworkPolicyName, metav1.GetOptions{}); err != nil {
		t.Errorf("network policy: %v", err)
	}
	push, err := c.CoreV1().Secrets(Namespace).Get(ctx, PushSecret, metav1.GetOptions{})
	if err != nil || !strings.Contains(string(push.Data["config.json"]), `"push"`) {
		t.Errorf("push secret: %v", err)
	}

	// A second build reuses the namespace, policy and push Secret.
	ch = runCluster(t, c, batchv1.JobComplete, "", digest)
	if _, _, err := b.Build(context.Background(), okRequest()); err != nil {
		t.Fatalf("second build: %v", err)
	}
	if s := <-ch; s.tokenSecret {
		t.Error("a build without a token made a token Secret")
	}
}

func TestBuildDeadline(t *testing.T) {
	c := fake.NewClientset()
	b := &Builder{Client: c, PushPassword: testPush, Resolve: publicResolver, Poll: 5 * time.Millisecond}
	runCluster(t, c, batchv1.JobFailed, "DeadlineExceeded", "")
	_, _, err := b.Build(context.Background(), okRequest())
	if !errors.Is(err, ErrTimeout) {
		t.Errorf("err = %v, want ErrTimeout", err)
	}
}

func TestBuildFailureScrubsSecrets(t *testing.T) {
	c := fake.NewClientset()
	b := &Builder{Client: c, PushPassword: testPush, Resolve: publicResolver, Poll: 5 * time.Millisecond}
	runCluster(t, c, batchv1.JobFailed, "BackoffLimitExceeded "+testPush, "")
	_, _, err := b.Build(context.Background(), okRequest())
	if err == nil || strings.Contains(err.Error(), testPush) {
		t.Errorf("err = %v", err)
	}
}

func TestBuildBadDigest(t *testing.T) {
	c := fake.NewClientset()
	b := &Builder{Client: c, PushPassword: testPush, Resolve: publicResolver, Poll: 5 * time.Millisecond}
	runCluster(t, c, batchv1.JobComplete, "", "not a digest")
	if _, _, err := b.Build(context.Background(), okRequest()); err == nil {
		t.Error("a bad digest was accepted")
	}
}

func TestBuildRefusesBeforeTouchingTheCluster(t *testing.T) {
	c := fake.NewClientset()
	b := &Builder{Client: c, PushPassword: testPush, Resolve: publicResolver}
	req := okRequest()
	req.Ref = "main"
	if _, _, err := b.Build(context.Background(), req); err == nil {
		t.Fatal("branch ref accepted")
	}
	b.Resolve = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("10.0.0.7")}, nil
	}
	if _, _, err := b.Build(context.Background(), okRequest()); err == nil {
		t.Fatal("a host resolving to a private address was accepted")
	}
	b.Resolve, b.PushPassword = publicResolver, ""
	if _, _, err := b.Build(context.Background(), okRequest()); err == nil {
		t.Fatal("a build without the push password was accepted")
	}
	if len(c.Actions()) != 0 {
		t.Errorf("the cluster was touched: %v", c.Actions())
	}
}
