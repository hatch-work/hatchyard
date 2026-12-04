package cluster

// What backups need from the cluster (internal/backup.Cluster): Secrets,
// a NetworkPolicy, exec into an app's pod, one-shot restic pods with their
// stdin and stdout streamed, and scaling an app down and up for a restore.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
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
			return fmt.Errorf("%v: %s", err, msg)
		}
		return err
	}
	return nil
}

// RunPod creates pod, streams stdin into it (when not nil) and its output
// into stdout, waits for it to end and deletes it. A non-zero exit is an
// error carrying the end of its error output.
func (k *Kube) RunPod(ctx context.Context, pod *corev1.Pod, stdin io.Reader, stdout io.Writer) error {
	pods := k.typed.CoreV1().Pods(pod.Namespace)
	created, err := pods.Create(ctx, pod, metav1.CreateOptions{FieldManager: fieldManager})
	if err != nil {
		return fmt.Errorf("could not start a backup pod in namespace %s: %w", pod.Namespace, err)
	}
	name := created.Name
	defer func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		zero := int64(0)
		_ = pods.Delete(dctx, name, metav1.DeleteOptions{GracePeriodSeconds: &zero})
	}()
	started := time.Now()
	running := func() (*corev1.Pod, error) {
		for {
			p, err := pods.Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return nil, err
			}
			switch p.Status.Phase {
			case corev1.PodRunning, corev1.PodSucceeded, corev1.PodFailed:
				return p, nil
			}
			for _, cs := range p.Status.ContainerStatuses {
				if w := cs.State.Waiting; w != nil && (w.Reason == "ErrImagePull" || w.Reason == "ImagePullBackOff" || w.Reason == "CreateContainerConfigError") {
					return nil, fmt.Errorf("the backup pod could not start: %s: %s", w.Reason, scrubLog(w.Message))
				}
			}
			if time.Since(started) > backupPodStart {
				return nil, errors.New("the backup pod did not start within 5 minutes")
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(k.poll):
			}
		}
	}
	if _, err := running(); err != nil {
		return err
	}
	errOut := &tailBuffer{n: 2000}
	if stdin != nil {
		if k.cfg == nil {
			return errors.New("this connection to the cluster cannot attach to pods")
		}
		req := k.typed.CoreV1().RESTClient().Post().Namespace(pod.Namespace).Resource("pods").Name(name).SubResource("attach").
			VersionedParams(&corev1.PodAttachOptions{Container: pod.Spec.Containers[0].Name, Stdin: true, Stdout: true, Stderr: true}, scheme.ParameterCodec)
		ex, err := remotecommand.NewSPDYExecutor(k.cfg, "POST", req.URL())
		if err != nil {
			return err
		}
		if err := ex.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: stdin, Stdout: stdout, Stderr: errOut}); err != nil {
			return fmt.Errorf("the stream to the backup pod broke: %v %s", err, errOut.String())
		}
	}
	// Wait for the end.
	var done *corev1.Pod
	for {
		p, err := pods.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			done = p
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(k.poll):
		}
	}
	if stdin == nil {
		// Its output is its log; the two streams are not told apart there,
		// so restic's JSON is read line by line by the caller.
		rc, err := pods.GetLogs(name, &corev1.PodLogOptions{Container: pod.Spec.Containers[0].Name}).Stream(ctx)
		if err != nil {
			return fmt.Errorf("could not read the backup pod's output: %w", err)
		}
		var tee io.Writer = stdout
		if done.Status.Phase == corev1.PodFailed {
			tee = io.MultiWriter(stdout, errOut)
		}
		_, err = io.Copy(tee, rc)
		rc.Close()
		if err != nil {
			return fmt.Errorf("could not read the backup pod's output: %w", err)
		}
	}
	if done.Status.Phase == corev1.PodFailed {
		code := int32(-1)
		for _, cs := range done.Status.ContainerStatuses {
			if t := cs.State.Terminated; t != nil {
				code = t.ExitCode
			}
		}
		return fmt.Errorf("restic stopped with exit code %d: %s", code, errOut.String())
	}
	return nil
}

// ScaleDown scales the Deployments and StatefulSets matching selector in
// ns to zero, waits up to 5 minutes for their pods to go, and returns
// their replicas before ("Deployment/<name>": n).
func (k *Kube) ScaleDown(ctx context.Context, ns, selector string) (map[string]int32, error) {
	prev := map[string]int32{}
	opts := metav1.ListOptions{LabelSelector: selector}
	deps, err := k.typed.AppsV1().Deployments(ns).List(ctx, opts)
	if err != nil {
		return nil, err
	}
	for _, d := range deps.Items {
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
		default:
			err = fmt.Errorf("cannot scale a %s", kind)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
		}
	}
	return errors.Join(errs...)
}

