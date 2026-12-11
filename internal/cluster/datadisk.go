package cluster

// What hatchyard move-data needs of the cluster (internal/datadisk): the
// node to stop the apps on, letting apps run on it again, and which
// workloads do not run yet.

import (
	"context"
	"fmt"
	"sort"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// NodeNames lists the cluster's nodes, sorted.
func (k *Kube) NodeNames(ctx context.Context) ([]string, error) {
	nodes, err := k.typed.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("could not list the cluster's nodes: %w", err)
	}
	names := make([]string, 0, len(nodes.Items))
	for _, n := range nodes.Items {
		names = append(names, n.Name)
	}
	sort.Strings(names)
	return names, nil
}

// Uncordon lets pods run on the node again.
func (k *Kube) Uncordon(ctx context.Context, node string) error {
	_, err := k.typed.CoreV1().Nodes().Patch(ctx, node, types.MergePatchType, []byte(`{"spec":{"unschedulable":false}}`), metav1.PatchOptions{FieldManager: fieldManager})
	if err != nil {
		return fmt.Errorf("could not let apps run on node %s again: %w", node, err)
	}
	return nil
}

// NotRunning lists the workloads that should run and do not yet, as
// namespace/name: Deployments, StatefulSets, DaemonSets and Argo Rollouts
// with fewer ready replicas than they want. A workload scaled to zero
// (a sleeping or stopped app) wants none.
func (k *Kube) NotRunning(ctx context.Context) ([]string, error) {
	var out []string
	want := func(r *int32) int32 {
		if r == nil {
			return 1
		}
		return *r
	}
	deps, err := k.typed.AppsV1().Deployments("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("could not list the deployments: %w", err)
	}
	for _, d := range deps.Items {
		if w := want(d.Spec.Replicas); w > 0 && d.Status.ReadyReplicas < w {
			out = append(out, d.Namespace+"/"+d.Name)
		}
	}
	sets, err := k.typed.AppsV1().StatefulSets("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("could not list the stateful sets: %w", err)
	}
	for _, s := range sets.Items {
		if w := want(s.Spec.Replicas); w > 0 && s.Status.ReadyReplicas < w {
			out = append(out, s.Namespace+"/"+s.Name)
		}
	}
	daemons, err := k.typed.AppsV1().DaemonSets("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("could not list the daemon sets: %w", err)
	}
	for _, d := range daemons.Items {
		if daemonNotReady(d) {
			out = append(out, d.Namespace+"/"+d.Name)
		}
	}
	// Argo Rollouts are there only once the building block is installed.
	if rs, err := k.dyn.Resource(rolloutGVR).Namespace("").List(ctx, metav1.ListOptions{}); err == nil {
		for _, r := range rs.Items {
			replicas, found, _ := unstructuredInt(r.Object, "spec", "replicas")
			if !found {
				replicas = 1
			}
			ready, _, _ := unstructuredInt(r.Object, "status", "readyReplicas")
			if replicas > 0 && ready < replicas {
				out = append(out, r.GetNamespace()+"/"+r.GetName())
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

func daemonNotReady(d appsv1.DaemonSet) bool {
	return d.Status.DesiredNumberScheduled > 0 && d.Status.NumberReady < d.Status.DesiredNumberScheduled
}

func unstructuredInt(obj map[string]any, fields ...string) (int64, bool, error) {
	var cur any = obj
	for _, f := range fields {
		m, ok := cur.(map[string]any)
		if !ok {
			return 0, false, nil
		}
		if cur, ok = m[f]; !ok {
			return 0, false, nil
		}
	}
	switch v := cur.(type) {
	case int64:
		return v, true, nil
	case int:
		return int64(v), true, nil
	case float64:
		return int64(v), true, nil
	}
	return 0, false, fmt.Errorf("%v is not a number", cur)
}
