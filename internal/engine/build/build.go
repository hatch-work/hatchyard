package build

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/hatch-work/hatchyard/internal/cluster"
)

const (
	// fieldManager names Hatchyard as the writer of the build objects.
	fieldManager = "hatchyard"
	// defaultPoll is how often a running build is checked.
	defaultPoll = 2 * time.Second
	// startGrace is how much longer than the build's own deadline the
	// builder waits, for the pod to be scheduled and its result read.
	startGrace = 2 * time.Minute
	// cleanupTimeout bounds deleting a build's objects.
	cleanupTimeout = 30 * time.Second
	// logTail is how many lines of each container's log are kept.
	logTail = 200
	// logBytes caps each container's log.
	logBytes = 256 << 10
)

// ErrTimeout is returned, wrapped, when a build does not finish in time.
var ErrTimeout = errors.New("the build did not finish in time")

// Builder runs builds on one cluster.
type Builder struct {
	// Client is the cluster.
	Client kubernetes.Interface
	// PushPassword is the registry's push user password, read from the
	// gateway's store (registry/push-password). It goes only into the
	// build namespace.
	PushPassword string
	// Resolve looks up the repository's host; nil uses the system resolver.
	Resolve Resolver
	// Poll is how often a running build is checked; 0 is two seconds.
	Poll time.Duration
}

// Build builds req and pushes the image. It returns the pushed image's
// digest ("sha256:<64 hex>"), the clone and kaniko logs with every secret
// value taken out, and an error when the build was refused, failed or ran
// out of time. The build's Job and git token Secret are deleted before it
// returns.
func (b *Builder) Build(ctx context.Context, req Request) (digest string, logs string, err error) {
	r, err := Validate(req)
	if err != nil {
		return "", "", err
	}
	if !passwordRe.MatchString(b.PushPassword) {
		return "", "", errors.New("the registry push password is missing or not one Hatchyard made; run hatchyard add registry")
	}
	if b.Client == nil {
		return "", "", errors.New("the builder has no cluster connection")
	}
	if err := CheckResolved(ctx, r.Repo, b.Resolve); err != nil {
		return "", "", err
	}
	scrub := scrubber(b.PushPassword, r.GitToken)
	if err := b.prepare(ctx); err != nil {
		return "", "", errors.New(scrub(err.Error()))
	}
	name, err := newBuildName()
	if err != nil {
		return "", "", err
	}

	wctx, cancel := context.WithTimeout(ctx, r.Timeout+startGrace)
	defer cancel()
	cleanup := func(f func(context.Context)) {
		cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer ccancel()
		f(cctx)
	}
	secrets := b.Client.CoreV1().Secrets(Namespace)
	jobs := b.Client.BatchV1().Jobs(Namespace)

	withToken := r.GitToken != ""
	if withToken {
		if _, err := secrets.Create(wctx, TokenSecretObject(name, r.GitToken), metav1.CreateOptions{FieldManager: fieldManager}); err != nil {
			return "", "", fmt.Errorf("could not store the git token for the build: %s", scrub(err.Error()))
		}
		defer cleanup(func(c context.Context) { _ = secrets.Delete(c, tokenSecretName(name), metav1.DeleteOptions{}) })
	}
	if _, err := jobs.Create(wctx, Job(r, name, withToken), metav1.CreateOptions{FieldManager: fieldManager}); err != nil {
		return "", "", fmt.Errorf("could not start the build: %s", scrub(err.Error()))
	}
	defer cleanup(func(c context.Context) {
		bg := metav1.DeletePropagationBackground
		_ = jobs.Delete(c, name, metav1.DeleteOptions{PropagationPolicy: &bg})
	})

	failed, reason, err := b.wait(wctx, name)
	pod, perr := b.pod(context.WithoutCancel(wctx), name)
	if perr == nil {
		logs = scrub(b.logs(ctx, pod))
	}
	switch {
	case err != nil:
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return "", logs, fmt.Errorf("%w: it ran longer than %s", ErrTimeout, r.Timeout+startGrace)
		}
		return "", logs, fmt.Errorf("could not follow the build: %s", scrub(err.Error()))
	case failed && reason == "DeadlineExceeded":
		return "", logs, fmt.Errorf("%w: it ran longer than %s", ErrTimeout, r.Timeout)
	case failed:
		return "", logs, fmt.Errorf("the build failed (%s); see its log", scrub(reason))
	case perr != nil:
		return "", logs, fmt.Errorf("the build finished, but its pod could not be read: %s", scrub(perr.Error()))
	}
	digest, err = digestOf(pod)
	if err != nil {
		return "", logs, err
	}
	return digest, logs, nil
}

// prepare makes the build namespace, its NetworkPolicy and the push
// credential, or brings them up to date.
func (b *Builder) prepare(ctx context.Context) error {
	nss := b.Client.CoreV1().Namespaces()
	want := NamespaceObject()
	got, err := nss.Get(ctx, Namespace, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		if _, err := nss.Create(ctx, want, metav1.CreateOptions{FieldManager: fieldManager}); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("could not create namespace %s: %w", Namespace, err)
		}
	case err != nil:
		return fmt.Errorf("could not read namespace %s: %w", Namespace, err)
	default:
		if got.Status.Phase == corev1.NamespaceTerminating {
			return fmt.Errorf("namespace %s is being deleted; try again in a minute", Namespace)
		}
		changed := false
		if got.Labels == nil {
			got.Labels = map[string]string{}
		}
		for k, v := range want.Labels {
			if got.Labels[k] != v {
				got.Labels[k], changed = v, true
			}
		}
		if changed {
			if _, err := nss.Update(ctx, got, metav1.UpdateOptions{FieldManager: fieldManager}); err != nil {
				return fmt.Errorf("could not label namespace %s: %w", Namespace, err)
			}
		}
	}

	nps := b.Client.NetworkingV1().NetworkPolicies(Namespace)
	np := NetworkPolicy()
	if _, err := nps.Create(ctx, np, metav1.CreateOptions{FieldManager: fieldManager}); apierrors.IsAlreadyExists(err) {
		cur, gerr := nps.Get(ctx, np.Name, metav1.GetOptions{})
		if gerr != nil {
			return fmt.Errorf("could not read the build NetworkPolicy: %w", gerr)
		}
		np.ResourceVersion = cur.ResourceVersion
		if _, err := nps.Update(ctx, np, metav1.UpdateOptions{FieldManager: fieldManager}); err != nil {
			return fmt.Errorf("could not update the build NetworkPolicy: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("could not create the build NetworkPolicy: %w", err)
	}

	secrets := b.Client.CoreV1().Secrets(Namespace)
	s := PushSecretObject(b.PushPassword)
	if _, err := secrets.Create(ctx, s, metav1.CreateOptions{FieldManager: fieldManager}); apierrors.IsAlreadyExists(err) {
		cur, gerr := secrets.Get(ctx, s.Name, metav1.GetOptions{})
		if gerr != nil {
			return fmt.Errorf("could not read the registry push Secret: %w", gerr)
		}
		if bytes.Equal(cur.Data["config.json"], s.Data["config.json"]) && cur.Type == s.Type {
			return nil
		}
		s.ResourceVersion = cur.ResourceVersion
		if _, err := secrets.Update(ctx, s, metav1.UpdateOptions{FieldManager: fieldManager}); err != nil {
			return fmt.Errorf("could not update the registry push Secret: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("could not create the registry push Secret: %w", err)
	}
	return nil
}

// wait follows the Job until it completes or fails.
func (b *Builder) wait(ctx context.Context, name string) (failed bool, reason string, err error) {
	poll := b.Poll
	if poll <= 0 {
		poll = defaultPoll
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	jobs := b.Client.BatchV1().Jobs(Namespace)
	for {
		j, err := jobs.Get(ctx, name, metav1.GetOptions{})
		if err != nil && ctx.Err() == nil {
			return false, "", err
		}
		if err == nil {
			for _, c := range j.Status.Conditions {
				if c.Status != corev1.ConditionTrue {
					continue
				}
				switch c.Type {
				case batchv1.JobComplete, batchv1.JobSuccessCriteriaMet:
					return false, "", nil
				case batchv1.JobFailed, batchv1.JobFailureTarget:
					why := c.Reason
					if why == "" {
						why = c.Message
					}
					return true, why, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return false, "", ctx.Err()
		case <-t.C:
		}
	}
}

// pod is the build's pod: the newest one with its label.
func (b *Builder) pod(ctx context.Context, name string) (*corev1.Pod, error) {
	ctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	list, err := b.Client.CoreV1().Pods(Namespace).List(ctx, metav1.ListOptions{LabelSelector: labelBuild + "=" + name})
	if err != nil {
		return nil, err
	}
	if len(list.Items) == 0 {
		return nil, errors.New("the build made no pod")
	}
	pods := list.Items
	sort.Slice(pods, func(i, j int) bool { return pods[j].CreationTimestamp.Before(&pods[i].CreationTimestamp) })
	return &pods[0], nil
}

// logs is the tail of the clone and kaniko containers' logs.
func (b *Builder) logs(ctx context.Context, pod *corev1.Pod) string {
	var out strings.Builder
	for _, c := range []string{"clone", "kaniko"} {
		fmt.Fprintf(&out, "== %s ==\n", c)
		text, err := b.containerLog(ctx, pod.Name, c)
		if err != nil {
			fmt.Fprintf(&out, "(no log: %v)\n", err)
			continue
		}
		out.WriteString(text)
		if !strings.HasSuffix(text, "\n") {
			out.WriteString("\n")
		}
	}
	return out.String()
}

func (b *Builder) containerLog(ctx context.Context, pod, container string) (string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	tail, limit := int64(logTail), int64(logBytes)
	rc, err := b.Client.CoreV1().Pods(Namespace).GetLogs(pod, &corev1.PodLogOptions{
		Container: container, TailLines: &tail, LimitBytes: &limit,
	}).Stream(ctx)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	raw, err := io.ReadAll(io.LimitReader(rc, logBytes))
	if err != nil {
		return "", err
	}
	return cluster.ScrubLog(string(raw)), nil
}

// digestOf reads the digest kaniko wrote to its termination message.
func digestOf(pod *corev1.Pod) (string, error) {
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name != "kaniko" {
			continue
		}
		if s.State.Terminated == nil {
			return "", errors.New("the build finished, but kaniko has not stopped")
		}
		return ParseDigest(s.State.Terminated.Message)
	}
	return "", errors.New("the build finished, but its pod has no kaniko container")
}

var digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ParseDigest reads the digest kaniko writes with --digest-file:
// "sha256:" and 64 lowercase hex characters, with surrounding space
// ignored. Anything else is an error.
func ParseDigest(s string) (string, error) {
	d := strings.TrimSpace(s)
	if !digestRe.MatchString(d) {
		if d == "" {
			return "", errors.New("the build finished without reporting an image digest")
		}
		return "", fmt.Errorf("the build reported %q, which is not an image digest", truncate(d, 80))
	}
	return d, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// newBuildName is build-<12 random hex characters>.
func newBuildName() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("could not name the build: %w", err)
	}
	return "build-" + hex.EncodeToString(b[:]), nil
}

// scrubber replaces each secret value with [secret].
func scrubber(values ...string) func(string) string {
	return func(s string) string {
		for _, v := range values {
			if v != "" {
				s = strings.ReplaceAll(s, v, "[secret]")
			}
		}
		return s
	}
}
