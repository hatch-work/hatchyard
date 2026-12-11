package cluster

// Retiring a shared database instance that no app uses any more
// (cli/agent_retire.go decides when): its objects in the data namespace
// go, its volume with them. Its administrator values stay, so an app that
// needs the instance later gets it back with the same ones.

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/hatch-work/hatchyard/internal/shareddb"
)

// SharedUnusedAnnotation, on a shared instance's Deployment, is when it
// was first seen holding no database and used by no app (RFC 3339).
const SharedUnusedAnnotation = "hatchyard.dev/unused-since"

// sharedSelector selects the instance's own objects: those the engine made
// for it, not an app's way to it, which carries the app's id.
func sharedSelector(instance string) string {
	return ManagedByLabel + "=hatchyard," + AppLabel + "=" + instance + ",!" + AppIDLabel
}

// SharedUnusedSince reads the instance's mark: when it was first seen
// unused, or the zero time when it has none. It is ErrNoSharedInstance
// when the instance is not on the server.
func (k *Kube) SharedUnusedSince(ctx context.Context, instance string) (time.Time, error) {
	if _, ok := shareddb.ByName(instance); !ok {
		return time.Time{}, fmt.Errorf("there is no shared instance %q", instance)
	}
	d, err := k.typed.AppsV1().Deployments(DataNamespace).Get(ctx, instance, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return time.Time{}, ErrNoSharedInstance
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("could not look up the shared %s: %w", instance, err)
	}
	v := d.Annotations[SharedUnusedAnnotation]
	if v == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		// A mark that cannot be read counts as none: the wait starts again.
		return time.Time{}, nil
	}
	return t, nil
}

// MarkSharedUnused sets the instance's mark to since, or takes it away
// when since is zero.
func (k *Kube) MarkSharedUnused(ctx context.Context, instance string, since time.Time) error {
	if _, ok := shareddb.ByName(instance); !ok {
		return fmt.Errorf("there is no shared instance %q", instance)
	}
	var v any
	if !since.IsZero() {
		v = since.UTC().Format(time.RFC3339)
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]any{SharedUnusedAnnotation: v}}})
	if err != nil {
		return err
	}
	_, err = k.typed.AppsV1().Deployments(DataNamespace).Patch(ctx, instance, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager})
	if apierrors.IsNotFound(err) {
		return ErrNoSharedInstance
	}
	if err != nil {
		return fmt.Errorf("could not mark the shared %s: %w", instance, err)
	}
	return nil
}

// SharedAccessCount is how many apps still have a way to the instance
// (their NetworkPolicies in the data namespace).
func (k *Kube) SharedAccessCount(ctx context.Context, instance string) (int, error) {
	l, err := k.typed.NetworkingV1().NetworkPolicies(DataNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: ManagedByLabel + "=hatchyard," + AppLabel + "=" + instance + "," + AppIDLabel})
	if apierrors.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("could not list the apps' ways to the shared %s: %w", instance, err)
	}
	return len(l.Items), nil
}

// RetireShared deletes the instance's own objects and its volumes from the
// data namespace, and returns what it deleted ("Kind/name"). Its
// administrator values (the Secret <instance>-admin) are kept. The caller
// has made sure it holds no database.
func (k *Kube) RetireShared(ctx context.Context, instance string) ([]string, error) {
	if _, ok := shareddb.ByName(instance); !ok {
		return nil, fmt.Errorf("there is no shared instance %q", instance)
	}
	sel := sharedSelector(instance)
	var gone []string
	for _, kind := range k.appKinds() {
		names, err := kind.list(ctx, DataNamespace, sel)
		if err != nil && !apierrors.IsNotFound(err) {
			return gone, fmt.Errorf("could not list the shared %s's %s objects: %w", instance, kind.kind, err)
		}
		for _, n := range names {
			if kind.kind == "Secret" && n == sharedAdminSecret(instance) {
				continue
			}
			if err := kind.del(ctx, DataNamespace, n); err != nil && !apierrors.IsNotFound(err) {
				return gone, fmt.Errorf("could not delete the shared %s's %s %s: %w", instance, kind.kind, n, err)
			}
			gone = append(gone, kind.kind+"/"+n)
		}
	}
	pvcs := k.typed.CoreV1().PersistentVolumeClaims(DataNamespace)
	l, err := pvcs.List(ctx, metav1.ListOptions{LabelSelector: sel})
	if err != nil && !apierrors.IsNotFound(err) {
		return gone, fmt.Errorf("could not list the shared %s's volumes: %w", instance, err)
	}
	if l != nil {
		for _, p := range l.Items {
			if err := pvcs.Delete(ctx, p.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				return gone, fmt.Errorf("could not delete the shared %s's volume %s: %w", instance, p.Name, err)
			}
			gone = append(gone, "PersistentVolumeClaim/"+p.Name)
		}
	}
	return gone, nil
}
