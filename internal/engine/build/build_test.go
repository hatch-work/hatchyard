package build

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/hatch-work/hatchyard/internal/cluster"
)

func publicResolver(context.Context, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("140.82.112.3")}, nil
}

// fakeTokens records the tokens asked for.
type fakeTokens struct {
	mu    sync.Mutex
	asked []string
}

func (f *fakeTokens) RegistryToken(_ context.Context, repo string, actions []string, ttl time.Duration) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, repo+":"+strings.Join(actions, ","))
	return "jwt-" + strings.Join(actions, "-") + "-secretvalue", nil
}

// registryObjects are a ready registry.
func registryObjects() []runtime.Object {
	return []runtime.Object{
		&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "registry", Namespace: "registry"}, Status: appsv1.StatefulSetStatus{ReadyReplicas: 1}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "registry", Namespace: "registry"}, Spec: corev1.ServiceSpec{ClusterIP: "10.43.9.9"}},
	}
}

func newBuilder(c *fake.Clientset) (*Builder, *fakeTokens) {
	tok := &fakeTokens{}
	return &Builder{
		Client: c, Tokens: tok, Resolve: publicResolver, Poll: 5 * time.Millisecond,
		NodeIPs:      []string{"159.65.10.20"},
		Mirror:       func(context.Context, string) error { return nil },
		DiskUsage:    func(context.Context) (float64, error) { return 0.3, nil },
		EphemeralUse: func(context.Context) (float64, error) { return 0.1, nil },
	}, tok
}

// result is how the fake cluster ends a Job of a role.
type result struct {
	cond    batchv1.JobConditionType
	reason  string
	message string // kaniko's termination message
}

// seen is what the fake cluster saw of a Job when it started.
type seen struct {
	job   *batchv1.Job
	creds *corev1.Secret
}

// runCluster plays the cluster's part: each Job, once unsuspended, gets a
// pod (kaniko stopped with its message) and the condition its role is told
// to end with.
func runCluster(t *testing.T, c *fake.Clientset, results map[string]result) <-chan seen {
	t.Helper()
	out := make(chan seen, 4)
	go func() {
		ctx := context.Background()
		done := map[string]bool{}
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			list, _ := c.BatchV1().Jobs(Namespace).List(ctx, metav1.ListOptions{})
			for _, j := range list.Items {
				if done[j.Name] || j.Spec.Suspend == nil || *j.Spec.Suspend {
					continue
				}
				done[j.Name] = true
				res := results[j.Labels[labelRole]]
				creds, _ := c.CoreV1().Secrets(Namespace).Get(ctx, credsSecretName(j.Name), metav1.GetOptions{})
				out <- seen{job: j.DeepCopy(), creds: creds}
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: j.Name + "-abcde", Namespace: Namespace, Labels: j.Spec.Template.Labels},
					Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
						Name:  j.Spec.Template.Spec.Containers[0].Name,
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: res.message}},
					}}},
				}
				if _, err := c.CoreV1().Pods(Namespace).Create(ctx, pod, metav1.CreateOptions{}); apierrors.IsAlreadyExists(err) {
					continue // another runCluster of the same test handles it
				} else if err != nil {
					t.Error(err)
				}
				j.Status.Conditions = append(j.Status.Conditions, batchv1.JobCondition{Type: res.cond, Status: corev1.ConditionTrue, Reason: res.reason})
				if _, err := c.BatchV1().Jobs(Namespace).UpdateStatus(ctx, &j, metav1.UpdateOptions{}); err != nil {
					t.Error(err)
				}
			}
			time.Sleep(2 * time.Millisecond)
		}
		close(out)
	}()
	return out
}

var goodDigest = "sha256:" + strings.Repeat("0f", 32)

func TestBuildPushesScansAndReturnsDigest(t *testing.T) {
	c := fake.NewClientset(registryObjects()...)
	b, tok := newBuilder(c)
	ch := runCluster(t, c, map[string]result{
		roleBuild: {batchv1.JobComplete, "", goodDigest + "\n"},
		roleScan:  {batchv1.JobComplete, "", cleanSummary},
	})
	req := okRequest()
	req.GitToken, req.GitTokenHost = "ghp_secretvalue", "github.com"
	got, logs, err := b.Build(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if got != goodDigest {
		t.Errorf("digest = %q", got)
	}
	for _, s := range []string{"== clone ==", "== kaniko ==", "== trivy =="} {
		if !strings.Contains(logs, s) {
			t.Errorf("logs lack %s: %q", s, logs)
		}
	}
	// Tokens: push and pull on the build's own repository; pull only for
	// the scan.
	if strings.Join(tok.asked, " ") != "team/app:pull,push team/app:pull" {
		t.Errorf("tokens asked: %v", tok.asked)
	}
	build, scan := <-ch, <-ch
	if build.creds == nil || string(build.creds.Data[keyGitToken]) != "ghp_secretvalue" || !strings.Contains(string(build.creds.Data[keyDockerConfig]), "jwt-pull-push") {
		t.Errorf("build credentials = %v", build.creds)
	}
	if scan.creds == nil || scan.creds.Data[keyGitToken] != nil || !strings.Contains(string(scan.creds.Data[keyDockerConfig]), `"jwt-pull-secretvalue"`) {
		t.Errorf("scan credentials = %v", scan.creds)
	}
	if build.creds.OwnerReferences[0].Name != build.job.Name {
		t.Error("the credentials are not owned by the Job")
	}
	trivy := scan.job.Spec.Template.Spec.Containers[0]
	if !strings.Contains(strings.Join(trivy.Command, " "), "team/app@"+goodDigest) {
		t.Errorf("the scan does not pull the pushed digest: %v", trivy.Command)
	}
	ctx := context.Background()
	for _, name := range []string{build.job.Name, scan.job.Name} {
		if _, err := c.BatchV1().Jobs(Namespace).Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("Job %s was not deleted: %v", name, err)
		}
	}
	ns, err := c.CoreV1().Namespaces().Get(ctx, Namespace, metav1.GetOptions{})
	if err != nil || ns.Labels["pod-security.kubernetes.io/enforce"] != "baseline" {
		t.Errorf("namespace = %v, %v", ns, err)
	}
	if _, err := c.CoreV1().ResourceQuotas(Namespace).Get(ctx, QuotaName, metav1.GetOptions{}); err != nil {
		t.Errorf("quota: %v", err)
	}
	np, err := c.NetworkingV1().NetworkPolicies(Namespace).Get(ctx, NetworkPolicyName, metav1.GetOptions{})
	if err != nil || !strings.Contains(strings.Join(np.Spec.Egress[2].To[0].IPBlock.Except, " "), "159.65.10.20/32") {
		t.Errorf("network policy without the node address: %v", err)
	}
	if strings.Contains(logs, "secretvalue") {
		t.Error("a token is in the logs")
	}

	// A second build reuses the namespace, policy and quota.
	runCluster(t, c, map[string]result{roleBuild: {batchv1.JobComplete, "", goodDigest}, roleScan: {batchv1.JobComplete, "", cleanSummary}})
	if _, _, err := b.Build(context.Background(), okRequest()); err != nil {
		t.Fatalf("second build: %v", err)
	}
}

// cleanSummary is the scan container's counts for an image with nothing
// found.
const cleanSummary = "hatchyard-scan v1 C=0 F=0 H=0 M=0 L=0 U=0 sC=0 sH=0 sO=0\n"

// The scan never fails on findings; the policy decides from its counts.
// Nothing blocks by default (block_on none or empty); critical and high
// are opt-in.
func TestBuildBlockedByScan(t *testing.T) {
	critical := "hatchyard-scan v1 C=1 F=0 H=0 M=4 L=2 U=0 sC=0 sH=0 sO=0\n"
	high := "hatchyard-scan v1 C=0 F=0 H=2 M=0 L=0 U=0 sC=0 sH=0 sO=0\n"
	for _, c := range []struct {
		blockOn, summary string
		blocked          bool
	}{
		{"", critical, false}, {"none", critical, false}, {"none", high, false},
		{"critical", critical, true}, {"critical", high, false},
		{"high", critical, true}, {"high", high, true}, {"high", cleanSummary, false},
	} {
		kc := fake.NewClientset(registryObjects()...)
		b, _ := newBuilder(kc)
		b.BlockOn = c.blockOn
		runCluster(t, kc, map[string]result{
			roleBuild: {batchv1.JobComplete, "", goodDigest},
			roleScan:  {batchv1.JobComplete, "", c.summary},
		})
		_, _, err := b.Build(context.Background(), okRequest())
		if c.blocked && !errors.Is(err, ErrBlocked) {
			t.Errorf("block_on %q, %q: err = %v, want ErrBlocked", c.blockOn, c.summary, err)
		}
		if !c.blocked && err != nil {
			t.Errorf("block_on %q, %q: err = %v, want deployed", c.blockOn, c.summary, err)
		}
	}
	// A failed scan Job means the scan itself failed (no image at that
	// digest); so does a scan that left no counts. Under critical or high
	// that fails the build, and is not "blocked"; under none (or the
	// default) nothing blocks: the log says so and the image goes on.
	for _, scan := range []result{{batchv1.JobFailed, "BackoffLimitExceeded", ""}, {batchv1.JobComplete, "", ""}} {
		for _, blockOn := range []string{"", "none", "critical", "high"} {
			kc := fake.NewClientset(registryObjects()...)
			b, _ := newBuilder(kc)
			b.BlockOn = blockOn
			runCluster(t, kc, map[string]result{roleBuild: {batchv1.JobComplete, "", goodDigest}, roleScan: scan})
			digest, logs, err := b.Build(context.Background(), okRequest())
			if blockOn == "" || blockOn == "none" {
				if err != nil || digest != goodDigest || !strings.Contains(logs, "the scan could not finish") {
					t.Errorf("%q, %v: %q, %v; want deployed with the failure in the log", blockOn, scan, digest, err)
				}
				continue
			}
			if err == nil || errors.Is(err, ErrBlocked) {
				t.Errorf("%s, %v: err = %v", blockOn, scan, err)
			}
		}
	}
}

func TestBuildDeadline(t *testing.T) {
	c := fake.NewClientset(registryObjects()...)
	b, _ := newBuilder(c)
	runCluster(t, c, map[string]result{roleBuild: {batchv1.JobFailed, "DeadlineExceeded", ""}})
	_, _, err := b.Build(context.Background(), okRequest())
	if !errors.Is(err, ErrTimeout) {
		t.Errorf("err = %v, want ErrTimeout", err)
	}
}

func TestBuildFailureScrubsSecrets(t *testing.T) {
	c := fake.NewClientset(registryObjects()...)
	b, _ := newBuilder(c)
	runCluster(t, c, map[string]result{roleBuild: {batchv1.JobFailed, "BackoffLimitExceeded jwt-pull-push-secretvalue", ""}})
	_, _, err := b.Build(context.Background(), okRequest())
	if err == nil || strings.Contains(err.Error(), "secretvalue") {
		t.Errorf("err = %v", err)
	}
}

func TestBuildBadDigest(t *testing.T) {
	c := fake.NewClientset(registryObjects()...)
	b, _ := newBuilder(c)
	runCluster(t, c, map[string]result{roleBuild: {batchv1.JobComplete, "", "not a digest"}})
	if _, _, err := b.Build(context.Background(), okRequest()); err == nil {
		t.Error("a bad digest was accepted")
	}
}

// A transient API error while following a Job (k3s restarting) does not
// fail the build.
func TestBuildSurvivesAPIBlips(t *testing.T) {
	c := fake.NewClientset(registryObjects()...)
	b, _ := newBuilder(c)
	fails := 0
	c.PrependReactor("get", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		if fails < 3 {
			fails++
			return true, nil, apierrors.NewServiceUnavailable("restarting")
		}
		return false, nil, nil
	})
	runCluster(t, c, map[string]result{roleBuild: {batchv1.JobComplete, "", goodDigest}, roleScan: {batchv1.JobComplete, "", cleanSummary}})
	if _, _, err := b.Build(context.Background(), okRequest()); err != nil {
		t.Errorf("err = %v", err)
	}
}

// The engine is refused with a plain message when the registry is missing,
// not ready, or the node does not pull from it; and when its disk is full.
func TestBuildNeedsTheRegistry(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientset()
	b, _ := newBuilder(c)
	_, _, err := b.Build(ctx, okRequest())
	if !errors.Is(err, ErrNoRegistry) || !strings.Contains(err.Error(), "hatchyard add registry") {
		t.Errorf("no registry: %v", err)
	}
	notReady := registryObjects()
	notReady[0].(*appsv1.StatefulSet).Status.ReadyReplicas = 0
	b, _ = newBuilder(fake.NewClientset(notReady...))
	if err := b.CheckRegistry(ctx); !errors.Is(err, ErrNoRegistry) {
		t.Errorf("not ready: %v", err)
	}
	b, _ = newBuilder(fake.NewClientset(registryObjects()...))
	var askedIP string
	b.Mirror = func(_ context.Context, ip string) error { askedIP = ip; return errors.New("no mirror") }
	if err := b.CheckRegistry(ctx); !errors.Is(err, ErrNoRegistry) || askedIP != "10.43.9.9" {
		t.Errorf("no mirror: %v (ip %q)", err, askedIP)
	}
	b, _ = newBuilder(fake.NewClientset(registryObjects()...))
	b.DiskUsage = func(context.Context) (float64, error) { return 0.85, nil }
	if _, _, err := b.Build(ctx, okRequest()); !errors.Is(err, ErrDiskFull) {
		t.Errorf("disk: %v", err)
	}
	b.DiskUsage = func(context.Context) (float64, error) { return 0, errors.New("no statfs") }
	if _, _, err := b.Build(ctx, okRequest()); err == nil {
		t.Error("an unknown disk usage was accepted")
	}
}

// A build that fills the registry's disk, or its own scratch space, past
// 90% while it runs is stopped, with a plain message; its Job is deleted.
func TestBuildStoppedWhenDiskFills(t *testing.T) {
	for _, which := range []string{"registry", "scratch"} {
		c := fake.NewClientset(registryObjects()...)
		b, _ := newBuilder(c)
		b.GuardEvery = time.Millisecond
		calls := 0
		full := func(context.Context) (float64, error) {
			calls++
			if calls > 1 { // the first reading is the check before the build
				return 0.95, nil
			}
			return 0.3, nil
		}
		if which == "registry" {
			b.DiskUsage = full
		} else {
			calls = 1
			b.EphemeralUse = full
		}
		// No runCluster: the Job never ends by itself.
		_, _, err := b.Build(context.Background(), okRequest())
		if !errors.Is(err, ErrDiskFull) || !strings.Contains(err.Error(), "95%") {
			t.Errorf("%s: err = %v", which, err)
		}
		jobs, _ := c.BatchV1().Jobs(Namespace).List(context.Background(), metav1.ListOptions{})
		if len(jobs.Items) != 0 {
			t.Errorf("%s: the Job was not deleted", which)
		}
	}
}

// Without the node's addresses no build starts; NodeAddresses finds them
// and fails when there are none.
func TestNodeAddresses(t *testing.T) {
	c := fake.NewClientset(registryObjects()...)
	b, _ := newBuilder(c)
	b.NodeIPs = nil
	if _, _, err := b.Build(context.Background(), okRequest()); !errors.Is(err, ErrNoNodeIPs) || !strings.Contains(err.Error(), "could not find this server's addresses") {
		t.Errorf("err = %v", err)
	}
	if _, err := NodeAddresses(context.Background(), c); !errors.Is(err, ErrNoNodeIPs) {
		t.Errorf("no nodes: %v", err)
	}
	c = fake.NewClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "n1"},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: "159.65.10.20"},
			{Type: corev1.NodeExternalIP, Address: "159.65.10.20"},
			{Type: corev1.NodeInternalIP, Address: "2a03:b0c0::1"},
			{Type: corev1.NodeHostName, Address: "droplet"},
		}},
	})
	nb, err := NewBuilder(context.Background(), c, &fakeTokens{}, "critical")
	if err != nil || strings.Join(nb.NodeIPs, ",") != "159.65.10.20,2a03:b0c0::1" {
		t.Errorf("NewBuilder = %v, %v", nb, err)
	}
}

func TestK3sMirrorCheck(t *testing.T) {
	merged, err := cluster.MergeRegistries(nil, "10.43.9.9", "PullPassword0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if !cluster.MirrorConfigured(merged, "10.43.9.9") || cluster.MirrorConfigured(merged, "10.43.9.10") || cluster.MirrorConfigured(nil, "10.43.9.9") {
		t.Error("MirrorConfigured")
	}
}

func TestBuildRefusesBeforeTouchingTheCluster(t *testing.T) {
	c := fake.NewClientset()
	b, _ := newBuilder(c)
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
	b.Resolve = publicResolver
	req = okRequest()
	req.GitToken, req.GitTokenHost = "ghp_x", "gitlab.com"
	if _, _, err := b.Build(context.Background(), req); err == nil {
		t.Fatal("a token for another host was accepted")
	}
	b.Tokens = nil
	if _, _, err := b.Build(context.Background(), okRequest()); err == nil {
		t.Fatal("a build without a token issuer was accepted")
	}
	if len(c.Actions()) != 0 {
		t.Errorf("the cluster was touched: %v", c.Actions())
	}
}
