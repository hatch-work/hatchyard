package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// MoveArgoRepos points every ArgoCD application and project that reads a
// repository under the address prefix from (https://gitea.<old domain>/)
// at the same repository under to (https://gitea.<new domain>/). hatchyard
// move runs it after the stack's domain changed: the old names stop
// answering, so ArgoCD could no longer read the repositories. It returns
// what it changed, as "application <name>" or "project <name>". Running it
// again changes nothing. A cluster without ArgoCD has nothing to change.
func (k *Kube) MoveArgoRepos(ctx context.Context, from, to string) ([]string, error) {
	if from == "" || to == "" || !strings.HasSuffix(from, "/") || !strings.HasSuffix(to, "/") {
		return nil, fmt.Errorf("the repository addresses %q and %q must both end in /; this is a bug in hatchyard", from, to)
	}
	move := func(repo string) (string, bool) {
		if rest, ok := strings.CutPrefix(repo, from); ok {
			return to + rest, true
		}
		return repo, false
	}
	var changed []string

	apps, err := k.dyn.Resource(applicationGVR).Namespace(ArgoNamespace).List(ctx, metav1.ListOptions{})
	switch {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("could not list ArgoCD's applications: %w", err)
	}
	for _, a := range apps.Items {
		spec := map[string]any{}
		if repo, ok, _ := unstructured.NestedString(a.Object, "spec", "source", "repoURL"); ok {
			if moved, did := move(repo); did {
				spec["source"] = map[string]any{"repoURL": moved}
			}
		}
		if sources, ok, _ := unstructured.NestedSlice(a.Object, "spec", "sources"); ok {
			did := false
			for i, s := range sources {
				m, isMap := s.(map[string]any)
				if !isMap {
					continue
				}
				if repo, _ := m["repoURL"].(string); repo != "" {
					if moved, ok := move(repo); ok {
						m["repoURL"], did = moved, true
						sources[i] = m
					}
				}
			}
			if did {
				spec["sources"] = sources
			}
		}
		if len(spec) == 0 {
			continue
		}
		patch, _ := json.Marshal(map[string]any{"spec": spec})
		if _, err := k.dyn.Resource(applicationGVR).Namespace(ArgoNamespace).Patch(ctx, a.GetName(), types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager}); err != nil {
			return changed, fmt.Errorf("could not point ArgoCD application %s at the new address: %w", a.GetName(), err)
		}
		changed = append(changed, "application "+a.GetName())
	}

	projects, err := k.dyn.Resource(appProjectGVR).Namespace(ArgoNamespace).List(ctx, metav1.ListOptions{})
	switch {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return changed, nil
	case err != nil:
		return changed, fmt.Errorf("could not list ArgoCD's projects: %w", err)
	}
	for _, p := range projects.Items {
		repos, ok, _ := unstructured.NestedStringSlice(p.Object, "spec", "sourceRepos")
		if !ok {
			continue
		}
		did := false
		out := make([]any, len(repos))
		for i, r := range repos {
			moved, ok := move(r)
			did = did || ok
			out[i] = moved
		}
		if !did {
			continue
		}
		patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"sourceRepos": out}})
		if _, err := k.dyn.Resource(appProjectGVR).Namespace(ArgoNamespace).Patch(ctx, p.GetName(), types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager}); err != nil {
			return changed, fmt.Errorf("could not point ArgoCD project %s at the new address: %w", p.GetName(), err)
		}
		changed = append(changed, "project "+p.GetName())
	}
	return changed, nil
}

// GatewayImage is the image the running gateway runs, or "" when there is
// no gateway. hatchyard move keeps it, so a move never upgrades.
func (k *Kube) GatewayImage(ctx context.Context) (string, error) {
	dep, err := k.typed.AppsV1().Deployments(gatewayNamespace).Get(ctx, gatewayName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("could not read the gateway's settings: %w", err)
	}
	for _, c := range dep.Spec.Template.Spec.Containers {
		if c.Name == "gateway" {
			return c.Image, nil
		}
	}
	return "", nil
}
