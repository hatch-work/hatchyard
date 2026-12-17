package builds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// listErr says which kind could not be listed; one the gateway may not
// read is gateway.ErrClusterRights, so the Health page says to apply its
// permissions again.
func listErr(kind string, err error) error {
	if apierrors.IsForbidden(err) {
		return fmt.Errorf("%w: the %s could not be listed: %v", gateway.ErrClusterRights, kind, err)
	}
	return fmt.Errorf("the %s could not be listed: %w", kind, err)
}

// What the gateway's image cleanup (gateway/imagegc.go) reads of the
// cluster, with the gateway's read-only rights: the images its workloads
// name, and whether the registry is there.

// RegistryInstalled reports whether the registry's StatefulSet exists and
// is ready. A registry that is not installed is no error: (false, nil).
func (s *Service) RegistryInstalled(ctx context.Context) (bool, error) {
	sts, err := s.kube.AppsV1().StatefulSets("registry").Get(ctx, "registry", metaGet)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("the registry could not be read: %w", err)
	}
	return sts.Status.ReadyReplicas >= 1, nil
}

// ImagesInUse lists the image of every container the cluster's pods,
// Deployments, StatefulSets, DaemonSets, ReplicaSets (old ones too),
// ReplicationControllers, Jobs, CronJobs and Argo Rollouts name, in every
// namespace:
// a workload scaled to zero (a sleeping or stopped app) still names its
// image. Any list that fails fails the whole answer, so nothing is
// deleted on a partial view.
func (s *Service) ImagesInUse(ctx context.Context) ([]string, error) {
	var out []string
	add := func(spec corev1.PodSpec) {
		for _, c := range spec.InitContainers {
			out = append(out, c.Image)
		}
		for _, c := range spec.Containers {
			out = append(out, c.Image)
		}
		for _, c := range spec.EphemeralContainers {
			out = append(out, c.Image)
		}
	}
	list := metav1.ListOptions{}
	pods, err := s.kube.CoreV1().Pods("").List(ctx, list)
	if err != nil {
		return nil, listErr("pods", err)
	}
	for _, p := range pods.Items {
		add(p.Spec)
		// What a pod runs by digest, when its spec named a tag.
		for _, st := range append(append([]corev1.ContainerStatus{}, p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...) {
			out = append(out, st.Image, st.ImageID)
		}
	}
	deps, err := s.kube.AppsV1().Deployments("").List(ctx, list)
	if err != nil {
		return nil, listErr("Deployments", err)
	}
	for _, d := range deps.Items {
		add(d.Spec.Template.Spec)
	}
	sets, err := s.kube.AppsV1().StatefulSets("").List(ctx, list)
	if err != nil {
		return nil, listErr("StatefulSets", err)
	}
	for _, d := range sets.Items {
		add(d.Spec.Template.Spec)
	}
	dss, err := s.kube.AppsV1().DaemonSets("").List(ctx, list)
	if err != nil {
		return nil, listErr("DaemonSets", err)
	}
	for _, d := range dss.Items {
		add(d.Spec.Template.Spec)
	}
	// Old ReplicaSets too: what a rollout undo starts again.
	rss, err := s.kube.AppsV1().ReplicaSets("").List(ctx, list)
	if err != nil {
		return nil, listErr("ReplicaSets", err)
	}
	for _, d := range rss.Items {
		add(d.Spec.Template.Spec)
	}
	rcs, err := s.kube.CoreV1().ReplicationControllers("").List(ctx, list)
	if err != nil {
		return nil, listErr("ReplicationControllers", err)
	}
	for _, d := range rcs.Items {
		if d.Spec.Template != nil {
			add(d.Spec.Template.Spec)
		}
	}
	jobs, err := s.kube.BatchV1().Jobs("").List(ctx, list)
	if err != nil {
		return nil, listErr("Jobs", err)
	}
	for _, d := range jobs.Items {
		add(d.Spec.Template.Spec)
	}
	crons, err := s.kube.BatchV1().CronJobs("").List(ctx, list)
	if err != nil {
		return nil, listErr("CronJobs", err)
	}
	for _, d := range crons.Items {
		add(d.Spec.JobTemplate.Spec.Template.Spec)
	}
	ro, err := s.rolloutImages(ctx)
	if err != nil {
		return nil, err
	}
	return append(out, ro...), nil
}

// rolloutImages lists the images Argo Rollouts' Rollouts name; none when
// Argo Rollouts is not installed.
func (s *Service) rolloutImages(ctx context.Context) ([]string, error) {
	rc, ok := s.kube.AppsV1().RESTClient().(*rest.RESTClient)
	if !ok || rc == nil {
		return nil, nil // a fake cluster in tests
	}
	raw, err := rc.Get().AbsPath("/apis/argoproj.io/v1alpha1/rollouts").DoRaw(ctx)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, listErr("Rollouts", err)
	}
	var v struct {
		Items []struct {
			Spec struct {
				Template struct {
					Spec corev1.PodSpec `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, errors.New("the Rollouts could not be read")
	}
	var out []string
	for _, r := range v.Items {
		for _, c := range append(r.Spec.Template.Spec.InitContainers, r.Spec.Template.Spec.Containers...) {
			out = append(out, c.Image)
		}
	}
	return out, nil
}
