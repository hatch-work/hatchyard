package cluster

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Cluster access is a closed list of cluster-wide capabilities. Bundles
// never ship cluster-wide objects (Kube.check refuses them); a bundle names
// a capability in clusterAccess instead, and the objects for it are fixed
// here, in Go, where they are reviewed.
//
// Every capability is granted to the bundle's controller ServiceAccount,
// which by convention is named after the bundle and lives in the bundle's
// namespace: system:serviceaccount:<bundle>:<bundle>.

// CapAppPullSecrets lets a bundle's controller give an app namespace a pull
// Secret for the stack's registry: create the namespace, create or update
// the Secret hatchyard-registry in it (the name the build pipeline writes,
// bundles/jenkins/image/build/build.sh), and point the namespace's default
// ServiceAccount at that Secret. Nothing else, and never in a namespace of
// Hatchyard, a bundle or Kubernetes.
const CapAppPullSecrets = "app-pull-secrets"

// appPullSecret is the only Secret CapAppPullSecrets may write.
const appPullSecret = "hatchyard-registry"

// Capabilities lists every capability, in the order the manifest schema
// lists them.
var Capabilities = []string{CapAppPullSecrets}

// The labels every cluster-access object carries; DeleteClusterAccess finds
// a bundle's objects by them.
const (
	labelManagedBy     = "app.kubernetes.io/managed-by"
	labelBundle        = "hatchyard.dev/bundle"
	labelClusterAccess = "hatchyard.dev/cluster-access"
)

const (
	rbacV1      = "rbac.authorization.k8s.io/v1"
	admissionV1 = "admissionregistration.k8s.io/v1"
)

// clusterAccessKinds are the kinds a capability may consist of, in the order
// they are deleted: the grant goes first, the policy that limits it last,
// so the grant is never live without the policy.
var clusterAccessKinds = []schema.GroupVersionKind{
	{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRoleBinding"},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"},
	{Group: "admissionregistration.k8s.io", Version: "v1", Kind: "ValidatingAdmissionPolicyBinding"},
	{Group: "admissionregistration.k8s.io", Version: "v1", Kind: "ValidatingAdmissionPolicy"},
}

// namespaceNameRe is a Kubernetes namespace name (an RFC 1123 label). Names
// go into CEL string literals, so nothing else may get through.
var namespaceNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ClusterAccessObjects returns the objects that grant bundle the capability.
// protected are the namespaces the capability must never touch; they are
// sorted and deduplicated, so the output is the same for any order. The
// objects come in the order they are applied: the admission policy before
// the RBAC grant it limits.
func ClusterAccessObjects(bundle, capability string, protected []string) ([]*unstructured.Unstructured, error) {
	if !namespaceNameRe.MatchString(bundle) {
		return nil, fmt.Errorf("%q is not a valid building block name for cluster access", bundle)
	}
	prot := slices.Clone(protected)
	sort.Strings(prot)
	prot = slices.Compact(prot)
	for _, p := range prot {
		if !namespaceNameRe.MatchString(p) {
			return nil, fmt.Errorf("%q is not a valid namespace name for the protected list", p)
		}
	}
	switch capability {
	case CapAppPullSecrets:
		return appPullSecretsObjects(bundle, prot), nil
	}
	return nil, fmt.Errorf("%s asks for cluster access %q, which Hatchyard does not have. The ones it has: %s",
		bundle, capability, strings.Join(Capabilities, ", "))
}

// clusterAccessName is the name of every object of the capability.
func clusterAccessName(bundle, capability string) string {
	return "hatchyard-" + bundle + "-" + capability
}

func clusterAccessObject(apiVersion, kind, bundle, capability string, rest map[string]any) *unstructured.Unstructured {
	obj := map[string]any{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata": map[string]any{
			"name": clusterAccessName(bundle, capability),
			"labels": map[string]any{
				labelManagedBy:     "hatchyard",
				labelBundle:        bundle,
				labelClusterAccess: "true",
			},
		},
	}
	for k, v := range rest {
		obj[k] = v
	}
	return &unstructured.Unstructured{Object: obj}
}

// celList writes names as a CEL list of string literals. The names are
// namespace names, checked already, so single quotes are safe.
func celList(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = "'" + n + "'"
	}
	return "[" + strings.Join(q, ", ") + "]"
}

// notProtected is a CEL condition that the namespace expr names is neither
// in the protected list nor one of Kubernetes' own (kube-*).
func notProtected(expr string, prot []string) string {
	return "!(" + expr + " in " + celList(prot) + ") && !" + expr + ".startsWith('kube-')"
}

// coreResource is a CEL condition that the request is for this core
// resource.
func coreResource(resource string) string {
	return "request.resource.group == '' && request.resource.resource == '" + resource + "'"
}

func appPullSecretsObjects(bundle string, prot []string) []*unstructured.Unstructured {
	c := CapAppPullSecrets
	name := clusterAccessName(bundle, c)
	sa := "system:serviceaccount:" + bundle + ":" + bundle

	unchanged := func(field string) string {
		return "object." + field + " == oldObject." + field
	}
	// Each rule holds for every request the policy sees: it says nothing
	// about the other kinds.
	validations := []any{
		map[string]any{
			"expression": "!(" + coreResource("secrets") + ") || (" +
				"object.metadata.name == '" + appPullSecret + "'" +
				" && has(object.type) && object.type == 'kubernetes.io/dockerconfigjson'" +
				" && " + notProtected("request.namespace", prot) + ")",
			"message": bundle + " may only create or change the Secret " + appPullSecret + ", of type kubernetes.io/dockerconfigjson, " +
				"and only in an app's namespace, never in one that belongs to Hatchyard, a building block or Kubernetes.",
		},
		map[string]any{
			"expression": "!(" + coreResource("serviceaccounts") + ") || (" +
				"object.metadata.name == 'default'" +
				" && " + notProtected("request.namespace", prot) + ")",
			"message": bundle + " may only change the default ServiceAccount of an app's namespace, " +
				"never one in a namespace that belongs to Hatchyard, a building block or Kubernetes.",
		},
		map[string]any{
			"expression": "!(" + coreResource("serviceaccounts") + ") || (" +
				strings.Join([]string{
					unchanged("?secrets"),
					unchanged("?automountServiceAccountToken"),
					unchanged("metadata.?labels"),
					unchanged("metadata.?annotations"),
					unchanged("metadata.?finalizers"),
					unchanged("metadata.?ownerReferences"),
				}, " && ") + ")",
			"message": bundle + " may only change the image pull secrets of a ServiceAccount; " +
				"its secrets, token mounting, labels, annotations, finalizers and owners must stay as they are.",
		},
		map[string]any{
			"expression": "!(" + coreResource("namespaces") + ") || (" +
				notProtected("object.metadata.name", prot) +
				" && (!has(object.metadata.labels) || !object.metadata.labels.exists(k, k.startsWith('pod-security.kubernetes.io/'))))",
			"message": bundle + " may only create a namespace for an app: not one with the name of a namespace " +
				"that belongs to Hatchyard, a building block or Kubernetes, and without pod security labels.",
		},
	}
	rule := func(resource string, ops ...any) any {
		return map[string]any{
			"apiGroups":   []any{""},
			"apiVersions": []any{"v1"},
			"operations":  ops,
			"resources":   []any{resource},
		}
	}

	return []*unstructured.Unstructured{
		clusterAccessObject(admissionV1, "ValidatingAdmissionPolicy", bundle, c, map[string]any{
			"spec": map[string]any{
				"failurePolicy": "Fail",
				"matchConstraints": map[string]any{
					"resourceRules": []any{
						rule("secrets", "CREATE", "UPDATE"),
						rule("serviceaccounts", "UPDATE"),
						rule("namespaces", "CREATE"),
					},
				},
				"matchConditions": []any{
					map[string]any{
						"name":       "is-" + bundle + "-controller",
						"expression": "request.userInfo.username == '" + sa + "'",
					},
				},
				"validations": validations,
			},
		}),
		clusterAccessObject(admissionV1, "ValidatingAdmissionPolicyBinding", bundle, c, map[string]any{
			"spec": map[string]any{
				"policyName":        name,
				"validationActions": []any{"Deny"},
			},
		}),
		clusterAccessObject(rbacV1, "ClusterRole", bundle, c, map[string]any{
			"rules": []any{
				map[string]any{"apiGroups": []any{""}, "resources": []any{"namespaces"}, "verbs": []any{"create"}},
				map[string]any{"apiGroups": []any{""}, "resources": []any{"secrets"}, "verbs": []any{"create", "patch"}},
				map[string]any{"apiGroups": []any{""}, "resources": []any{"serviceaccounts"}, "verbs": []any{"patch"}},
			},
		}),
		clusterAccessObject(rbacV1, "ClusterRoleBinding", bundle, c, map[string]any{
			"roleRef": map[string]any{
				"apiGroup": "rbac.authorization.k8s.io",
				"kind":     "ClusterRole",
				"name":     name,
			},
			"subjects": []any{
				map[string]any{"kind": "ServiceAccount", "name": bundle, "namespace": bundle},
			},
		}),
	}
}

// ApplyClusterAccess grants bundle each capability in caps with server-side
// apply, then deletes any cluster-access object of bundle that is no longer
// wanted (left from an earlier revision). Every capability is checked
// before anything is applied. A cluster without ValidatingAdmissionPolicy
// (before Kubernetes 1.30) is refused, because the RBAC grant alone would
// be far too wide.
func (k *Kube) ApplyClusterAccess(ctx context.Context, bundle string, caps, protected []string) error {
	var objs []*unstructured.Unstructured
	for _, c := range caps {
		o, err := ClusterAccessObjects(bundle, c, protected)
		if err != nil {
			return err
		}
		objs = append(objs, o...)
	}
	vap := schema.GroupKind{Group: "admissionregistration.k8s.io", Kind: "ValidatingAdmissionPolicy"}
	if _, err := k.mapper.RESTMapping(vap, "v1"); err != nil {
		if meta.IsNoMatchError(err) {
			return fmt.Errorf("%s needs Kubernetes 1.30 or newer (it uses a ValidatingAdmissionPolicy); this cluster does not have it.", bundle)
		}
		return fmt.Errorf("could not check whether this cluster has ValidatingAdmissionPolicy: %w", err)
	}
	keep := map[string]bool{}
	for _, o := range objs {
		keep[o.GetKind()+"/"+o.GetName()] = true
		if err := k.applySystemObject(ctx, o); err != nil {
			return err
		}
	}
	return k.deleteClusterAccess(ctx, bundle, keep)
}

// DeleteClusterAccess deletes every cluster-access object of bundle. An
// object that is already gone is fine, and so is a cluster without the
// policy kinds: nothing of them can be there.
func (k *Kube) DeleteClusterAccess(ctx context.Context, bundle string) error {
	return k.deleteClusterAccess(ctx, bundle, nil)
}

// deleteClusterAccess deletes the cluster-access objects of bundle whose
// "Kind/name" is not in keep.
func (k *Kube) deleteClusterAccess(ctx context.Context, bundle string, keep map[string]bool) error {
	selector := labels.SelectorFromSet(labels.Set{
		labelManagedBy:     "hatchyard",
		labelBundle:        bundle,
		labelClusterAccess: "true",
	}).String()
	for _, gvk := range clusterAccessKinds {
		mapping, err := k.mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if meta.IsNoMatchError(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("could not look up the kind %s: %w", gvk.Kind, err)
		}
		ri := k.dyn.Resource(mapping.Resource)
		list, err := ri.List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			return fmt.Errorf("could not list the %s objects of %s: %w", gvk.Kind, bundle, err)
		}
		for _, item := range list.Items {
			if keep[gvk.Kind+"/"+item.GetName()] {
				continue
			}
			err := ri.Delete(ctx, item.GetName(), metav1.DeleteOptions{})
			if err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("could not delete %s %s: %w", gvk.Kind, item.GetName(), err)
			}
		}
	}
	return nil
}
