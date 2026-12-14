package cluster

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// appKind is one kind of object the engine makes in an app namespace: how
// to list the names of those carrying a label selector, and to delete one.
type appKind struct {
	kind string
	list func(ctx context.Context, ns, sel string) ([]string, error)
	del  func(ctx context.Context, ns, name string) error
}

// appKinds are the kinds RemoveApp and PruneApp delete. Volumes are not
// among them: they are kept (RemoveApp) or deleted only with the namespace
// (purge), never pruned, so an upgrade cannot lose data.
func (k *Kube) appKinds() []appKind {
	bg := metav1.DeletePropagationBackground
	del := metav1.DeleteOptions{PropagationPolicy: &bg}
	c := k.typed
	opts := func(sel string) metav1.ListOptions { return metav1.ListOptions{LabelSelector: sel} }
	return []appKind{
		{"Rollout", func(ctx context.Context, ns, sel string) ([]string, error) {
			l, err := k.dyn.Resource(rolloutGVR).Namespace(ns).List(ctx, opts(sel))
			if err != nil {
				if apierrors.IsNotFound(err) {
					return nil, nil // the kind is not on this cluster
				}
				return nil, err
			}
			var out []string
			for _, o := range l.Items {
				out = append(out, o.GetName())
			}
			return out, nil
		}, func(ctx context.Context, ns, name string) error {
			return k.dyn.Resource(rolloutGVR).Namespace(ns).Delete(ctx, name, del)
		}},
		{"Middleware", func(ctx context.Context, ns, sel string) ([]string, error) {
			// Who can reach the app (generate.AllowList): pruned when the
			// app is open to anyone again.
			l, err := k.dyn.Resource(middlewareGVR).Namespace(ns).List(ctx, opts(sel))
			if err != nil {
				if apierrors.IsNotFound(err) {
					return nil, nil // the kind is not on this cluster
				}
				return nil, err
			}
			var out []string
			for _, o := range l.Items {
				out = append(out, o.GetName())
			}
			return out, nil
		}, func(ctx context.Context, ns, name string) error {
			return k.dyn.Resource(middlewareGVR).Namespace(ns).Delete(ctx, name, del)
		}},
		{"Deployment", func(ctx context.Context, ns, sel string) ([]string, error) {
			l, err := c.AppsV1().Deployments(ns).List(ctx, opts(sel))
			if err != nil {
				return nil, err
			}
			var out []string
			for _, o := range l.Items {
				out = append(out, o.Name)
			}
			return out, nil
		}, func(ctx context.Context, ns, name string) error {
			return c.AppsV1().Deployments(ns).Delete(ctx, name, del)
		}},
		{"Ingress", func(ctx context.Context, ns, sel string) ([]string, error) {
			l, err := c.NetworkingV1().Ingresses(ns).List(ctx, opts(sel))
			if err != nil {
				return nil, err
			}
			var out []string
			for _, o := range l.Items {
				out = append(out, o.Name)
			}
			return out, nil
		}, func(ctx context.Context, ns, name string) error {
			return c.NetworkingV1().Ingresses(ns).Delete(ctx, name, del)
		}},
		{"Service", func(ctx context.Context, ns, sel string) ([]string, error) {
			l, err := c.CoreV1().Services(ns).List(ctx, opts(sel))
			if err != nil {
				return nil, err
			}
			var out []string
			for _, o := range l.Items {
				out = append(out, o.Name)
			}
			return out, nil
		}, func(ctx context.Context, ns, name string) error {
			return c.CoreV1().Services(ns).Delete(ctx, name, del)
		}},
		{"Secret", func(ctx context.Context, ns, sel string) ([]string, error) {
			l, err := c.CoreV1().Secrets(ns).List(ctx, opts(sel))
			if err != nil {
				return nil, err
			}
			var out []string
			for _, o := range l.Items {
				out = append(out, o.Name)
			}
			return out, nil
		}, func(ctx context.Context, ns, name string) error { return c.CoreV1().Secrets(ns).Delete(ctx, name, del) }},
		{"ConfigMap", func(ctx context.Context, ns, sel string) ([]string, error) {
			l, err := c.CoreV1().ConfigMaps(ns).List(ctx, opts(sel))
			if err != nil {
				return nil, err
			}
			var out []string
			for _, o := range l.Items {
				out = append(out, o.Name)
			}
			return out, nil
		}, func(ctx context.Context, ns, name string) error {
			return c.CoreV1().ConfigMaps(ns).Delete(ctx, name, del)
		}},
		{"ServiceAccount", func(ctx context.Context, ns, sel string) ([]string, error) {
			l, err := c.CoreV1().ServiceAccounts(ns).List(ctx, opts(sel))
			if err != nil {
				return nil, err
			}
			var out []string
			for _, o := range l.Items {
				out = append(out, o.Name)
			}
			return out, nil
		}, func(ctx context.Context, ns, name string) error {
			return c.CoreV1().ServiceAccounts(ns).Delete(ctx, name, del)
		}},
		{"NetworkPolicy", func(ctx context.Context, ns, sel string) ([]string, error) {
			l, err := c.NetworkingV1().NetworkPolicies(ns).List(ctx, opts(sel))
			if err != nil {
				return nil, err
			}
			var out []string
			for _, o := range l.Items {
				out = append(out, o.Name)
			}
			return out, nil
		}, func(ctx context.Context, ns, name string) error {
			return c.NetworkingV1().NetworkPolicies(ns).Delete(ctx, name, del)
		}},
	}
}

// appSelector selects what the engine applied for one app id.
func appSelector(appID string) string {
	return ManagedByLabel + "=hatchyard," + AppIDLabel + "=" + appID
}

// pruneSelector selects what a render may drop: the app's objects less
// the team's own variables (model.EnvOwnerLabel), which only the agent's
// environment write makes and a template run never renders.
func pruneSelector(appID string) string {
	return appSelector(appID) + "," + model.EnvOwnerLabel + "!=" + model.EnvOwnerValue
}

// deleteAppObjects deletes the app's objects of every kind sel selects,
// except those keep names ("<Kind>/<name>"). It returns what it deleted.
func (k *Kube) deleteAppObjects(ctx context.Context, ns, sel string, keep map[string]bool) ([]string, error) {
	var gone []string
	for _, kind := range k.appKinds() {
		names, err := kind.list(ctx, ns, sel)
		if err != nil {
			return gone, fmt.Errorf("could not list the app's %s objects in namespace %s: %w", kind.kind, ns, err)
		}
		for _, n := range names {
			key := kind.kind + "/" + n
			if keep[key] {
				continue
			}
			if err := kind.del(ctx, ns, n); err != nil && !apierrors.IsNotFound(err) {
				return gone, fmt.Errorf("could not delete %s in namespace %s: %w", key, ns, err)
			}
			gone = append(gone, key)
		}
	}
	return gone, nil
}

// RemoveApp deletes what the engine made for the app with this id. The
// namespace must be the app's (made by Hatchyard, labelled with this id);
// any other is refused and left alone. A namespace that is not there
// counts as already removed. With purge, the namespace and its volumes go
// at once. Without, the volumes stay, marked with DataKeptLabel, until the
// app is removed again with purge: nothing deletes them on its own. kept
// reports whether anything was kept.
func (k *Kube) RemoveApp(ctx context.Context, ns, appID string, purge bool) (kept bool, err error) {
	found, err := k.ownedNamespace(ctx, ns, appID)
	if err != nil || !found {
		return false, err
	}
	if purge {
		return false, k.DeleteNamespace(ctx, ns)
	}
	if _, err := k.deleteAppObjects(ctx, ns, appSelector(appID), nil); err != nil {
		return false, err
	}
	return true, k.markKept(ctx, ns, appID)
}

// StopWorkloads deletes what runs in a template install's namespace (its
// Deployments, Rollouts and Services, whoever labelled them: the team's
// own manifests ArgoCD applied carry no app id), when the namespace is the
// install's. Its volumes, and everything else, stay: a removal that keeps
// the data stops the install without deleting any of it.
func (k *Kube) StopWorkloads(ctx context.Context, ns, appID string) error {
	found, err := k.ownedNamespace(ctx, ns, appID)
	if err != nil || !found {
		return err
	}
	for _, kind := range k.appKinds() {
		if kind.kind != "Deployment" && kind.kind != "Rollout" && kind.kind != "Service" {
			continue
		}
		names, err := kind.list(ctx, ns, "")
		if err != nil {
			return fmt.Errorf("could not list the %s objects in namespace %s: %w", kind.kind, ns, err)
		}
		for _, n := range names {
			if err := kind.del(ctx, ns, n); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("could not delete %s/%s in namespace %s: %w", kind.kind, n, ns, err)
			}
		}
	}
	return nil
}

// PruneApp deletes the app's objects an upgrade no longer renders. keep
// names every rendered object as "<Kind>/<name>". Only objects labelled
// with this app id are looked at; volumes and the team's own variables
// (<component>-vars) are never pruned.
func (k *Kube) PruneApp(ctx context.Context, ns, appID string, keep map[string]bool) ([]string, error) {
	found, err := k.ownedNamespace(ctx, ns, appID)
	if err != nil || !found {
		return nil, err
	}
	return k.deleteAppObjects(ctx, ns, pruneSelector(appID), keep)
}

// markKept labels the app's volumes and its namespace as kept data. It
// takes off the legacy delete-after day too: kept data has no day.
func (k *Kube) markKept(ctx context.Context, ns, appID string) error {
	patch := []byte(fmt.Sprintf(`{"metadata":{"labels":{%q:"true",%q:null}}}`, DataKeptLabel, DeleteAfterLabel))
	pvcs := k.typed.CoreV1().PersistentVolumeClaims(ns)
	list, err := pvcs.List(ctx, metav1.ListOptions{LabelSelector: appSelector(appID)})
	if err != nil {
		return fmt.Errorf("could not list the storage volumes in namespace %s: %w", ns, err)
	}
	for _, p := range list.Items {
		if _, err := pvcs.Patch(ctx, p.Name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager}); err != nil {
			return fmt.Errorf("could not mark storage volume %s to be kept: %w", p.Name, err)
		}
	}
	_, err = k.typed.CoreV1().Namespaces().Patch(ctx, ns, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("could not mark namespace %s to be kept: %w", ns, err)
	}
	return nil
}

// KeepAppData takes the kept-data marks (DataKeptLabel and the legacy
// DeleteAfterLabel) off the volumes of the app with this id, for an
// install over its own kept data. Volumes of any other app id are never
// touched.
func (k *Kube) KeepAppData(ctx context.Context, ns, appID string) error {
	if !appIDRe.MatchString(appID) {
		return fmt.Errorf("%q is not an app id", appID)
	}
	patch := []byte(fmt.Sprintf(`{"metadata":{"labels":{%q:null,%q:null}}}`, DataKeptLabel, DeleteAfterLabel))
	pvcs := k.typed.CoreV1().PersistentVolumeClaims(ns)
	list, err := pvcs.List(ctx, metav1.ListOptions{LabelSelector: appSelector(appID)})
	if err != nil {
		return fmt.Errorf("could not list the storage volumes in namespace %s: %w", ns, err)
	}
	for _, p := range list.Items {
		if !keptData(p.Labels) {
			continue
		}
		if _, err := pvcs.Patch(ctx, p.Name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager}); err != nil {
			return fmt.Errorf("could not keep storage volume %s: %w", p.Name, err)
		}
	}
	return nil
}

// keptData reports whether labels mark kept data: DataKeptLabel, or the
// legacy DeleteAfterLabel of older versions.
func keptData(labels map[string]string) bool {
	return labels[DataKeptLabel] != "" || labels[DeleteAfterLabel] != ""
}
