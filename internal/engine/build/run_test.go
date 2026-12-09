package build

import (
	"context"
	"errors"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func internalRequest() Request {
	return Request{
		Repo:         GiteaCloneBase + "/yard/site.git",
		Ref:          strings.Repeat("ab", 20),
		Image:        "registry.registry.svc.cluster.local:5000/yard/site:" + strings.Repeat("ab", 20),
		GitToken:     "gitea-token-value",
		GitTokenHost: "gitea-http.gitea.svc.cluster.local",
		GitUser:      "hatchyard-deploy",
		Internal:     true,
	}
}

// An internal request is pinned to the stack's Gitea; nothing else passes,
// and a public request can never take the plain-http path.
func TestValidateInternal(t *testing.T) {
	if _, err := Validate(internalRequest()); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*Request){
		"other host":       func(r *Request) { r.Repo = "http://evil.example.com/yard/site.git" },
		"https elsewhere":  func(r *Request) { r.Repo = "https://github.com/yard/site.git" },
		"dot dot":          func(r *Request) { r.Repo = GiteaCloneBase + "/yard/..git" },
		"three parts":      func(r *Request) { r.Repo = GiteaCloneBase + "/yard/a/b.git" },
		"query":            func(r *Request) { r.Repo = GiteaCloneBase + "/yard/site.git?x=1" },
		"token other host": func(r *Request) { r.GitTokenHost = "example.com" },
		"bad user":         func(r *Request) { r.GitUser = "a b" },
	} {
		r := internalRequest()
		mut(&r)
		if _, err := Validate(r); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	pub := internalRequest()
	pub.Internal = false
	if _, err := Validate(pub); err == nil {
		t.Fatal("a public request took the Gitea URL")
	}
	if _, _, err := (&Builder{}).Build(context.Background(), internalRequest()); err == nil {
		t.Fatal("the engine's builder took an internal request")
	}
}

// Only an internal build's pod carries the Gitea label, and only its clone
// container may use plain http.
func TestJobInternalLabelAndEnv(t *testing.T) {
	r, _ := Validate(internalRequest())
	j := Job(r, "qb-1-build-1", true)
	if j.Spec.Template.Labels[LabelGit] != "gitea" || j.Labels[LabelGit] != "" {
		t.Fatalf("labels: pod %v job %v", j.Spec.Template.Labels, j.Labels)
	}
	env := map[string]string{}
	for _, e := range j.Spec.Template.Spec.InitContainers[0].Env {
		env[e.Name] = e.Value
	}
	if env["ALLOW_HTTP"] != "1" || env["GIT_USER"] != "hatchyard-deploy" {
		t.Fatalf("clone env %v", env)
	}
	for _, e := range j.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "ALLOW_HTTP" {
			t.Fatal("kaniko got ALLOW_HTTP")
		}
	}
	pub, _ := Validate(Request{Repo: "https://github.com/example/site.git", Ref: r.Ref, Image: r.Image})
	pj := Job(pub, "build-1", false)
	if _, ok := pj.Spec.Template.Labels[LabelGit]; ok {
		t.Fatal("a public build got the Gitea label")
	}
	for _, e := range pj.Spec.Template.Spec.InitContainers[0].Env {
		if e.Name == "ALLOW_HTTP" {
			t.Fatal("a public build may use http")
		}
	}
}

// StartJob can be called again for the same Job: it keeps what exists and
// still starts it.
func TestStartJobAgain(t *testing.T) {
	c := fake.NewClientset()
	r, _ := Validate(internalRequest())
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := StartJob(ctx, c, Job(r, "qb-1-build-1", true), "reg-token", "git-token"); err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	j, err := c.BatchV1().Jobs(Namespace).Get(ctx, "qb-1-build-1", metav1.GetOptions{})
	if err != nil || j.Spec.Suspend == nil || *j.Spec.Suspend {
		t.Fatalf("job %v suspended %v", err, j.Spec.Suspend)
	}
	s, err := c.CoreV1().Secrets(Namespace).Get(ctx, "qb-1-build-1-creds", metav1.GetOptions{})
	if err != nil || string(s.Data["token"]) != "git-token" || len(s.OwnerReferences) != 1 {
		t.Fatalf("secret %v %+v", err, s)
	}
}

func TestJobStatus(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientset(
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "run", Namespace: Namespace}},
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "ok", Namespace: Namespace}, Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}},
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "bad", Namespace: Namespace}, Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "DeadlineExceeded"}}}},
	)
	for name, want := range map[string]JobState{"run": JobRunning, "ok": JobSucceeded, "bad": JobFailed, "gone": JobMissing} {
		got, reason, err := JobStatus(ctx, c, name)
		if err != nil || got != want {
			t.Errorf("%s: %v %v, want %v", name, got, err, want)
		}
		if name == "bad" && reason != "DeadlineExceeded" {
			t.Errorf("reason %q", reason)
		}
	}
	if err := DeleteJob(ctx, c, "gone"); err != nil {
		t.Fatal(err)
	}
}

// Prepare makes both policies and the quota; CheckPrepared refuses until
// they are there, and refuses a changed egress policy.
func TestPrepareAndCheck(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientset()
	if err := CheckPrepared(ctx, c); !errors.Is(err, ErrNotPrepared) {
		t.Fatalf("empty namespace: %v", err)
	}
	if err := Prepare(ctx, c, nil); !errors.Is(err, ErrNoNodeIPs) {
		t.Fatalf("no node addresses: %v", err)
	}
	if err := Prepare(ctx, c, []string{"203.0.113.7"}); err != nil {
		t.Fatal(err)
	}
	if err := Prepare(ctx, c, []string{"203.0.113.7"}); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if err := CheckPrepared(ctx, c); err != nil {
		t.Fatal(err)
	}
	np, _ := c.NetworkingV1().NetworkPolicies(Namespace).Get(ctx, NetworkPolicyName, metav1.GetOptions{})
	np.Spec.PodSelector.MatchLabels = map[string]string{"x": "y"}
	c.NetworkingV1().NetworkPolicies(Namespace).Update(ctx, np, metav1.UpdateOptions{})
	if err := CheckPrepared(ctx, c); !errors.Is(err, ErrNotPrepared) {
		t.Fatalf("a narrowed policy passed: %v", err)
	}
}

func TestScrubBasicForm(t *testing.T) {
	got := Scrub("a tok b aGF0Y2h5YXJkLWRlcGxveTp0b2s= c", []string{"hatchyard-deploy"}, "tok")
	if strings.Contains(got, "tok") || strings.Contains(got, "aGF0") {
		t.Fatalf("not scrubbed: %q", got)
	}
}
