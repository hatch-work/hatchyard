package cluster

// The team's own variables of a built component (Environment): the agent
// writes them, from the version the gateway keeps sealed, into the
// component's Secret <component>-vars, apart from the template's
// <component>-env. A template run never writes it and PruneApp never
// deletes it (model.EnvOwnerLabel); removing the app does. Values are
// never logged or put in an error.

import (
	"context"
	"fmt"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// envVarsLabels are the labels of a component's own Secret.
func envVarsLabels(appID string) map[string]string {
	return map[string]string{ManagedByLabel: "hatchyard", AppIDLabel: appID, model.EnvOwnerLabel: model.EnvOwnerValue}
}

// WriteEnvVars writes component's Secret <component>-vars in the app's
// namespace ns in one create or update: exactly vars, with the version
// and its model.EnvMAC as annotations. The namespace must be the app's;
// a Secret of that name Hatchyard did not make for this app is left
// alone and refused.
func (k *Kube) WriteEnvVars(ctx context.Context, ns, appID, component string, vars map[string]string, version int, mac string) error {
	found, err := k.ownedNamespace(ctx, ns, appID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("namespace %s is not there, so the settings of %s could not be written", ns, component)
	}
	name := model.EnvSecretName(component)
	data := make(map[string][]byte, len(vars))
	for n, v := range vars {
		data[n] = []byte(v)
	}
	want := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: envVarsLabels(appID),
			Annotations: map[string]string{model.EnvVersionAnnotation: strconv.Itoa(version), model.EnvMACAnnotation: mac}},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
	secrets := k.typed.CoreV1().Secrets(ns)
	cur, err := secrets.Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		if _, err := secrets.Create(ctx, want, metav1.CreateOptions{FieldManager: fieldManager}); err != nil {
			return fmt.Errorf("could not create the Secret %s in %s: %s", name, ns, apiReason(err))
		}
		return nil
	case err != nil:
		return fmt.Errorf("could not read the Secret %s in %s: %s", name, ns, apiReason(err))
	}
	if cur.Labels[AppIDLabel] != appID || cur.Labels[model.EnvOwnerLabel] != model.EnvOwnerValue {
		return fmt.Errorf("the Secret %s in %s was not made by Hatchyard for this app, so it is left alone; rename or delete it, and the settings are written at the next check", name, ns)
	}
	want.ResourceVersion = cur.ResourceVersion
	if _, err := secrets.Update(ctx, want, metav1.UpdateOptions{FieldManager: fieldManager}); err != nil {
		return fmt.Errorf("could not update the Secret %s in %s: %s", name, ns, apiReason(err))
	}
	return nil
}

// ReadEnvVars reads component's Secret in ns: its variables, and whether
// it is there. The values stay in the caller's memory.
func (k *Kube) ReadEnvVars(ctx context.Context, ns, component string) (map[string]string, bool, error) {
	name := model.EnvSecretName(component)
	s, err := k.typed.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("could not read the Secret %s in %s: %s", name, ns, apiReason(err))
	}
	out := make(map[string]string, len(s.Data)+len(s.StringData))
	for n, v := range s.Data {
		out[n] = string(v)
	}
	for n, v := range s.StringData {
		out[n] = v
	}
	return out, true, nil
}

// EnvVarsRead reports whether a Deployment or an Argo Rollout in ns loads
// component's Secret: the container named component has an envFrom that
// names <component>-vars, optional or not (new installs load it optional,
// so a part with no variables yet still starts). It reads the live pod
// templates, whoever wrote them.
func (k *Kube) EnvVarsRead(ctx context.Context, ns, component string) (bool, error) {
	name := model.EnvSecretName(component)
	deps, err := k.typed.AppsV1().Deployments(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, fmt.Errorf("could not list the Deployments in %s: %s", ns, apiReason(err))
	}
	for _, d := range deps.Items {
		for _, c := range d.Spec.Template.Spec.Containers {
			if c.Name != component {
				continue
			}
			for _, e := range c.EnvFrom {
				if e.SecretRef != nil && e.SecretRef.Name == name {
					return true, nil
				}
			}
		}
	}
	ros, err := k.dyn.Resource(rolloutGVR).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("could not list the Rollouts in %s: %s", ns, apiReason(err))
	}
	if err != nil {
		return false, nil
	}
	for _, ro := range ros.Items {
		if rolloutLoads(ro, component, name) {
			return true, nil
		}
	}
	return false, nil
}

// rolloutLoads reports whether the Rollout's container named component
// loads the Secret name, optional or not.
func rolloutLoads(ro unstructured.Unstructured, component, name string) bool {
	containers, _, _ := unstructured.NestedSlice(ro.Object, "spec", "template", "spec", "containers")
	for _, c := range containers {
		cm, _ := c.(map[string]any)
		if n, _ := cm["name"].(string); n != component {
			continue
		}
		from, _ := cm["envFrom"].([]any)
		for _, e := range from {
			em, _ := e.(map[string]any)
			ref, _ := em["secretRef"].(map[string]any)
			if n, _ := ref["name"].(string); n == name {
				return true
			}
		}
	}
	return false
}
