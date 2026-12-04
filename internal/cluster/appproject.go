package cluster

// A template install's ArgoCD AppProject (Ruling T9 of the templates spec).
// It is the one object the engine makes outside the install's namespace,
// so it has its own closed path: only an AppProject, only in ArgoCD's
// namespace, only named after an app namespace, and only one that is not
// there yet or that Hatchyard made for the same app id. Nothing else of
// ArgoCD's is ever touched.

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// ArgoNamespace is where ArgoCD keeps its applications and projects.
const ArgoNamespace = "argocd"

var appProjectGVR = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "appprojects"}

// checkProjectOwner reads the project called name: found is false when
// there is none; an error when it is not the app id's.
func (k *Kube) checkProjectOwner(ctx context.Context, name, appID string) (found bool, err error) {
	if !appNamespaceRe.MatchString(name) || reservedNamespace(name) {
		return false, fmt.Errorf("%s is not the name of an install's project (app-<name>)", name)
	}
	if !appIDRe.MatchString(appID) {
		return false, fmt.Errorf("%q is not an app id", appID)
	}
	got, err := k.dyn.Resource(appProjectGVR).Namespace(ArgoNamespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("could not read ArgoCD project %s: %w", name, err)
	}
	l := got.GetLabels()
	if l[ManagedByLabel] != "hatchyard" || l[AppIDLabel] != appID {
		return true, fmt.Errorf("ArgoCD already has a project named %s that is not this install's, so Hatchyard leaves it alone; choose another install name", name)
	}
	return true, nil
}

// ApplyAppProject creates or updates the install's AppProject. obj must be
// an AppProject named after an app namespace, in ArgoCD's namespace; it is
// labelled with the app id, which removal goes by.
func (k *Kube) ApplyAppProject(ctx context.Context, appID string, obj map[string]any) error {
	u := &unstructured.Unstructured{Object: obj}
	if u.GetAPIVersion() != "argoproj.io/v1alpha1" || u.GetKind() != "AppProject" {
		return fmt.Errorf("only an ArgoCD AppProject goes this way, not %s %s", u.GetAPIVersion(), u.GetKind())
	}
	if u.GetNamespace() != ArgoNamespace {
		return fmt.Errorf("the project must be in namespace %s", ArgoNamespace)
	}
	name := u.GetName()
	found, err := k.checkProjectOwner(ctx, name, appID)
	if err != nil {
		return err
	}
	u = u.DeepCopy()
	l := u.GetLabels()
	if l == nil {
		l = map[string]string{}
	}
	l[ManagedByLabel] = "hatchyard"
	l[AppIDLabel] = appID
	u.SetLabels(l)
	ri := k.dyn.Resource(appProjectGVR).Namespace(ArgoNamespace)
	if !found {
		if _, err := ri.Create(ctx, u, metav1.CreateOptions{FieldManager: fieldManager}); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("ArgoCD is not installed on this stack (it has no AppProject kind); install ArgoCD first")
			}
			return fmt.Errorf("could not create ArgoCD project %s: %w", name, err)
		}
		return nil
	}
	cur, err := ri.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("could not read ArgoCD project %s: %w", name, err)
	}
	u.SetResourceVersion(cur.GetResourceVersion())
	if _, err := ri.Update(ctx, u, metav1.UpdateOptions{FieldManager: fieldManager}); err != nil {
		return fmt.Errorf("could not update ArgoCD project %s: %w", name, err)
	}
	return nil
}

// DeleteAppProject deletes the install's AppProject when it is the app
// id's. One that is not there is fine.
func (k *Kube) DeleteAppProject(ctx context.Context, name, appID string) error {
	found, err := k.checkProjectOwner(ctx, name, appID)
	if err != nil || !found {
		return err
	}
	err = k.dyn.Resource(appProjectGVR).Namespace(ArgoNamespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("could not delete ArgoCD project %s: %w", name, err)
	}
	return nil
}
