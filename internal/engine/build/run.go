package build

// Step-wise control of one build or scan Job, for a caller that keeps its
// own record of where a build is and must pick it up again after a restart
// (the gateway's build queue, internal/builds). Builder.Build follows a
// Job from start to end in one call; these functions do one step each.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// JobState is where a Job is.
type JobState int

const (
	// JobMissing: there is no Job with that name (never made, deleted, or
	// cleaned up after it finished).
	JobMissing JobState = iota
	// JobRunning: made and not finished.
	JobRunning
	// JobSucceeded: it completed.
	JobSucceeded
	// JobFailed: it failed; the reason says why (DeadlineExceeded when it
	// ran out of time).
	JobFailed
)

// StartJob creates job suspended, adds its credential Secret (owned by the
// Job, so it goes when the Job goes) and starts it. It can be called again
// for the same Job, after a restart in between: a Job or Secret that
// exists already is kept, and the Job is started if it is still suspended.
func StartJob(ctx context.Context, c kubernetes.Interface, job *batchv1.Job, registryToken, gitToken string) error {
	jobs := c.BatchV1().Jobs(Namespace)
	created, err := jobs.Create(ctx, job, metav1.CreateOptions{FieldManager: fieldManager})
	if apierrors.IsAlreadyExists(err) {
		created, err = jobs.Get(ctx, job.Name, metav1.GetOptions{})
	}
	if err != nil {
		return fmt.Errorf("could not create Job %s: %w", job.Name, err)
	}
	if _, err := c.CoreV1().Secrets(Namespace).Create(ctx, CredsSecret(created, registryToken, gitToken), metav1.CreateOptions{FieldManager: fieldManager}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("could not store the credentials of Job %s: %w", job.Name, err)
	}
	patch := []byte(`{"spec":{"suspend":false}}`)
	if _, err := jobs.Patch(ctx, job.Name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager}); err != nil {
		return fmt.Errorf("could not start Job %s: %w", job.Name, err)
	}
	return nil
}

// JobStatus reads where the named Job is. reason is set for JobFailed.
func JobStatus(ctx context.Context, c kubernetes.Interface, name string) (state JobState, reason string, err error) {
	j, err := c.BatchV1().Jobs(Namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return JobMissing, "", nil
	}
	if err != nil {
		return JobRunning, "", err
	}
	for _, cond := range j.Status.Conditions {
		if cond.Status != corev1.ConditionTrue {
			continue
		}
		switch cond.Type {
		case batchv1.JobComplete, batchv1.JobSuccessCriteriaMet:
			return JobSucceeded, "", nil
		case batchv1.JobFailed, batchv1.JobFailureTarget:
			why := cond.Reason
			if why == "" {
				why = cond.Message
			}
			return JobFailed, why, nil
		}
	}
	return JobRunning, "", nil
}

// DeleteJob deletes the named Job, its pods and its Secret (which it owns).
// A Job that is gone already is not an error.
func DeleteJob(ctx context.Context, c kubernetes.Interface, name string) error {
	bg := metav1.DeletePropagationBackground
	err := c.BatchV1().Jobs(Namespace).Delete(ctx, name, metav1.DeleteOptions{PropagationPolicy: &bg})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// JobPod is the Job's newest pod.
func JobPod(ctx context.Context, c kubernetes.Interface, name string) (*corev1.Pod, error) {
	ctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	list, err := c.CoreV1().Pods(Namespace).List(ctx, metav1.ListOptions{LabelSelector: labelBuild + "=" + name})
	if err != nil {
		return nil, err
	}
	if len(list.Items) == 0 {
		return nil, errors.New("the Job made no pod")
	}
	pods := list.Items
	sort.Slice(pods, func(i, j int) bool { return pods[j].CreationTimestamp.Before(&pods[i].CreationTimestamp) })
	return &pods[0], nil
}

// PodLogs is the tail of the named containers' logs (at most 200 lines and
// 256 KiB each), each under a "== name ==" line. It is not scrubbed of the
// build's own tokens: use Scrub.
func PodLogs(ctx context.Context, c kubernetes.Interface, pod *corev1.Pod, containers ...string) string {
	b := &Builder{Client: c}
	return b.logs(ctx, pod, containers...)
}

// PodDigest is the image digest kaniko wrote to its termination message.
func PodDigest(pod *corev1.Pod) (string, error) { return digestOf(pod) }

// Scrub replaces each secret value in text, and the base64 of
// user:<value> for each user given in users, with [secret].
func Scrub(text string, users []string, values ...string) string {
	s := scrubber(values...)
	for _, u := range users {
		for _, v := range values {
			if v != "" {
				s = s.with(base64.StdEncoding.EncodeToString([]byte(u + ":" + v)))
			}
		}
	}
	return s.do(text)
}

// Prepare makes the build namespace, its NetworkPolicies (NetworkPolicy
// with the node's addresses, and GiteaNetworkPolicy) and its quota, or
// brings them up to date. The installer runs it; the gateway's build queue
// only checks the result (CheckPrepared), since it may not change them.
func Prepare(ctx context.Context, c kubernetes.Interface, nodeIPs []string) error {
	if len(nodeIPs) == 0 {
		return ErrNoNodeIPs
	}
	b := &Builder{Client: c, NodeIPs: nodeIPs}
	if err := b.prepare(ctx); err != nil {
		return err
	}
	nps := c.NetworkingV1().NetworkPolicies(Namespace)
	np := GiteaNetworkPolicy()
	if _, err := nps.Create(ctx, np, metav1.CreateOptions{FieldManager: fieldManager}); apierrors.IsAlreadyExists(err) {
		cur, gerr := nps.Get(ctx, np.Name, metav1.GetOptions{})
		if gerr != nil {
			return fmt.Errorf("could not read the build NetworkPolicy %s: %w", np.Name, gerr)
		}
		np.ResourceVersion = cur.ResourceVersion
		if _, err := nps.Update(ctx, np, metav1.UpdateOptions{FieldManager: fieldManager}); err != nil {
			return fmt.Errorf("could not update the build NetworkPolicy %s: %w", np.Name, err)
		}
	} else if err != nil {
		return fmt.Errorf("could not create the build NetworkPolicy %s: %w", np.Name, err)
	}
	return nil
}

// ErrNotPrepared is returned, wrapped, when the build namespace lacks its
// NetworkPolicies or quota: no build starts without them.
var ErrNotPrepared = errors.New("the build namespace is not set up yet, so no build starts: run hatchyard upgrade on the server")

// CheckPrepared refuses, with ErrNotPrepared, unless the build namespace
// has the egress policy for every pod (empty pod selector, ingress and
// egress), the Gitea policy and the quota. It only reads them.
func CheckPrepared(ctx context.Context, c kubernetes.Interface) error {
	nps := c.NetworkingV1().NetworkPolicies(Namespace)
	np, err := nps.Get(ctx, NetworkPolicyName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("%w (NetworkPolicy %s: %v)", ErrNotPrepared, NetworkPolicyName, reasonOf(err))
	}
	if len(np.Spec.PodSelector.MatchLabels) != 0 || len(np.Spec.PodSelector.MatchExpressions) != 0 || len(np.Spec.PolicyTypes) != 2 || len(np.Spec.Ingress) != 0 {
		return fmt.Errorf("%w (NetworkPolicy %s was changed)", ErrNotPrepared, NetworkPolicyName)
	}
	if _, err := nps.Get(ctx, GiteaPolicyName, metav1.GetOptions{}); err != nil {
		return fmt.Errorf("%w (NetworkPolicy %s: %v)", ErrNotPrepared, GiteaPolicyName, reasonOf(err))
	}
	if _, err := c.CoreV1().ResourceQuotas(Namespace).Get(ctx, QuotaName, metav1.GetOptions{}); err != nil {
		return fmt.Errorf("%w (quota %s: %v)", ErrNotPrepared, QuotaName, reasonOf(err))
	}
	return nil
}

func reasonOf(err error) string {
	if apierrors.IsNotFound(err) {
		return "missing"
	}
	return err.Error()
}
