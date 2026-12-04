package cluster

// ArgoCD's default project, and the demo site's project.
//
// FenceArgoDefault runs after every install and upgrade of the argocd
// bundle. ArgoCD makes its default project with everything allowed; the
// fence takes that back, so an application can only deploy where a project
// of its own names. Applications already in the default project are moved
// first, each into a project that allows its repository into its namespace
// and nothing cluster-wide:
//
//   - the demo application (yard/site into site, docs/demo.md) goes to the
//     demo's project, yard-site;
//   - any other goes to a project of its own, app-<name>, labelled as made
//     for that application.
//
// An application that deploys cluster-wide objects is not moved, and the
// default project stays open until an admin takes those out of its
// repository. One that only asks ArgoCD to create its namespace, which
// already exists, loses that sync option when it moves.
//
// SetUpDemo makes the demo's namespace, project and address, only when a
// person asks for the demo (hatchyard demo).

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

var applicationGVR = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}

const (
	// DemoNamespace, DemoProject and DemoApp are the demo site's (docs/demo.md).
	DemoNamespace = "site"
	DemoProject   = "yard-site"
	DemoApp       = "yard-site"
	// DemoLabel marks what SetUpDemo made.
	DemoLabel = "hatchyard.dev/demo"
	// MovedAppLabel names the application a moved-out-of-default project
	// was made for.
	MovedAppLabel   = "hatchyard.dev/moved-app"
	inClusterServer = "https://kubernetes.default.svc"
)

// DemoRepoURL is the demo repository on the stack's Gitea.
func DemoRepoURL(domain string) string { return "https://gitea." + domain + "/yard/site.git" }

// DemoHost is the demo site's address.
func DemoHost(domain string) string { return "site." + domain }

// templateKinds are the namespaced kinds a demo or template project may
// deploy: never an Ingress (Hatchyard owns addresses) and nothing
// cluster-wide.
func templateKinds() []any {
	kinds := [][2]string{{"apps", "Deployment"}, {"argoproj.io", "Rollout"}, {"", "Service"}, {"", "ConfigMap"}, {"", "PersistentVolumeClaim"}}
	out := make([]any, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, map[string]any{"group": k[0], "kind": k[1]})
	}
	return out
}

func demoProject(domain string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "AppProject",
		"metadata": map[string]any{"name": DemoProject, "namespace": ArgoNamespace,
			"labels": map[string]any{ManagedByLabel: "hatchyard", DemoLabel: "true"}},
		"spec": map[string]any{
			"description":                "The demo site of docs/demo.md: yard/site into the namespace site, nothing else",
			"sourceRepos":                []any{DemoRepoURL(domain)},
			"destinations":               []any{map[string]any{"server": inClusterServer, "namespace": DemoNamespace}},
			"clusterResourceWhitelist":   []any{},
			"namespaceResourceWhitelist": templateKinds(),
		},
	}}
}

// movedProjectName is the project an application moved out of default
// gets: app-<name>, cut with a hash when too long.
func movedProjectName(app string) string {
	n := "app-" + app
	if len(n) > 63 {
		sum := sha1.Sum([]byte(app))
		n = strings.TrimRight(n[:54], "-") + "-" + hex.EncodeToString(sum[:])[:8]
	}
	return n
}

// ensureProject creates the project, or updates it when it carries the
// label key=value (Hatchyard made it for this); one that does not is never
// touched.
func (k *Kube) ensureProject(ctx context.Context, u *unstructured.Unstructured, key, value string) error {
	ri := k.dyn.Resource(appProjectGVR).Namespace(ArgoNamespace)
	cur, err := ri.Get(ctx, u.GetName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if _, err := ri.Create(ctx, u, metav1.CreateOptions{FieldManager: fieldManager}); err != nil {
			return fmt.Errorf("could not create ArgoCD project %s: %w", u.GetName(), err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("could not read ArgoCD project %s: %w", u.GetName(), err)
	}
	if l := cur.GetLabels(); l[ManagedByLabel] != "hatchyard" || l[key] != value {
		return fmt.Errorf("ArgoCD already has a project named %s that Hatchyard did not make for this, so it was left alone", u.GetName())
	}
	u = u.DeepCopy()
	u.SetResourceVersion(cur.GetResourceVersion())
	if _, err := ri.Update(ctx, u, metav1.UpdateOptions{FieldManager: fieldManager}); err != nil {
		return fmt.Errorf("could not update ArgoCD project %s: %w", u.GetName(), err)
	}
	return nil
}

// FenceArgoDefault moves every application out of ArgoCD's default project
// (see the top of this file), then makes the default project allow
// nothing. When an application cannot be moved, the default project is
// left as it was and the error says which and why; running it again after
// fixing that is safe, as is running it any number of times.
func (k *Kube) FenceArgoDefault(ctx context.Context, domain string, log func(string)) error {
	if log == nil {
		log = func(string) {}
	}
	apps, err := k.dyn.Resource(applicationGVR).Namespace(ArgoNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("could not list ArgoCD's applications: %w", err)
	}
	var problems []string
	for _, a := range apps.Items {
		project, _, _ := unstructured.NestedString(a.Object, "spec", "project")
		if project != "" && project != "default" {
			continue
		}
		name := a.GetName()
		repo, _, _ := unstructured.NestedString(a.Object, "spec", "source", "repoURL")
		ns, _, _ := unstructured.NestedString(a.Object, "spec", "destination", "namespace")
		if repo == "" || ns == "" {
			problems = append(problems, fmt.Sprintf("application %s names no single repository and namespace; move it to a project by hand", name))
			continue
		}
		// The new project takes nothing cluster-wide: an application that
		// deploys cluster-wide objects stays where it is, and ArgoCD's
		// namespace creation is dropped when the namespace is there.
		opts, dropCreateNS, why := k.clusterNeeds(ctx, a, ns)
		if why != "" {
			problems = append(problems, why)
			continue
		}
		target := ""
		if ns == DemoNamespace && strings.TrimSuffix(repo, ".git") == strings.TrimSuffix(DemoRepoURL(domain), ".git") {
			p := demoProject(domain)
			// The demo's application keeps reading the address it was made with.
			_ = unstructured.SetNestedSlice(p.Object, []any{repo}, "spec", "sourceRepos")
			if err := k.ensureProject(ctx, p, DemoLabel, "true"); err != nil {
				problems = append(problems, err.Error())
				continue
			}
			target = DemoProject
			if err := k.applyDemoIngress(ctx, domain); err != nil {
				problems = append(problems, err.Error())
				continue
			}
			log("The demo site moved to its own ArgoCD project, which does not take an Ingress from Git: Hatchyard now serves " + DemoHost(domain) + ". Delete deploy/ingress.yaml from yard/site (and its line in deploy/kustomization.yaml), or its syncs fail.")
		} else {
			target = movedProjectName(name)
			p := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "argoproj.io/v1alpha1", "kind": "AppProject",
				"metadata": map[string]any{"name": target, "namespace": ArgoNamespace,
					"labels": map[string]any{ManagedByLabel: "hatchyard", MovedAppLabel: name}},
				"spec": map[string]any{
					"description":  "Made for application " + name + " when ArgoCD's default project was closed: its repository into its namespace, nothing cluster-wide",
					"sourceRepos":  []any{repo},
					"destinations": []any{map[string]any{"server": inClusterServer, "namespace": ns}},
					// Namespaced kinds as before; nothing cluster-wide.
					"clusterResourceWhitelist":   []any{},
					"namespaceResourceWhitelist": []any{map[string]any{"group": "*", "kind": "*"}},
				},
			}}
			if err := k.ensureProject(ctx, p, MovedAppLabel, name); err != nil {
				problems = append(problems, err.Error()+fmt.Sprintf("; move application %s to a project by hand", name))
				continue
			}
			log(fmt.Sprintf("ArgoCD application %s moved to its own project %s, which allows its repository into the namespace %s and nothing cluster-wide.", name, target, ns))
		}
		spec := map[string]any{"project": target}
		if dropCreateNS {
			spec["syncPolicy"] = map[string]any{"syncOptions": opts}
		}
		patch, _ := json.Marshal(map[string]any{"spec": spec})
		if _, err := k.dyn.Resource(applicationGVR).Namespace(ArgoNamespace).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager}); err != nil {
			problems = append(problems, fmt.Sprintf("could not move application %s to project %s: %v", name, target, err))
			continue
		}
		if dropCreateNS {
			log(fmt.Sprintf("ArgoCD application %s no longer asks ArgoCD to create the namespace %s: it already exists, and its new project may not create namespaces.", name, ns))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("ArgoCD's default project was left open, because %s. Fix that, then run the upgrade again", strings.Join(problems, "; "))
	}
	fence, _ := json.Marshal(map[string]any{"spec": map[string]any{"sourceRepos": []any{}, "destinations": []any{}, "clusterResourceWhitelist": []any{}}})
	ri := k.dyn.Resource(appProjectGVR).Namespace(ArgoNamespace)
	_, err = ri.Patch(ctx, "default", types.MergePatchType, fence, metav1.PatchOptions{FieldManager: fieldManager})
	if apierrors.IsNotFound(err) {
		// ArgoCD makes it on start only when it is missing: made fenced here.
		_, err = ri.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1", "kind": "AppProject",
			"metadata": map[string]any{"name": "default", "namespace": ArgoNamespace},
			"spec":     map[string]any{"sourceRepos": []any{}, "destinations": []any{}, "clusterResourceWhitelist": []any{}},
		}}, metav1.CreateOptions{FieldManager: fieldManager})
	}
	if err != nil {
		return fmt.Errorf("could not close ArgoCD's default project: %w", err)
	}
	return nil
}

// clusterNeeds checks what an application in the default project deploys
// outside its namespace. why is set when it deploys cluster-wide objects
// (status.resources without a namespace) or asks ArgoCD to create a
// namespace that is not there: then it is not moved. When it asks ArgoCD
// to create a namespace that already exists, drop is true and opts are its
// sync options without CreateNamespace=true.
func (k *Kube) clusterNeeds(ctx context.Context, a unstructured.Unstructured, ns string) (opts []any, drop bool, why string) {
	name := a.GetName()
	raw, _, _ := unstructured.NestedSlice(a.Object, "spec", "syncPolicy", "syncOptions")
	createNS := false
	for _, o := range raw {
		if s, _ := o.(string); s == "CreateNamespace=true" {
			createNS = true
			continue
		}
		opts = append(opts, o)
	}
	if opts == nil {
		opts = []any{}
	}
	resources, _, _ := unstructured.NestedSlice(a.Object, "status", "resources")
	seen := map[string]bool{}
	var kinds []string
	for _, r := range resources {
		m, _ := r.(map[string]any)
		if m == nil {
			continue
		}
		if rns, _ := m["namespace"].(string); rns != "" {
			continue
		}
		kind, _ := m["kind"].(string)
		rname, _ := m["name"].(string)
		if kind == "Namespace" && rname == ns && createNS {
			continue // the one ArgoCD created for it
		}
		label := kind + " " + rname
		if !seen[label] {
			seen[label] = true
			kinds = append(kinds, label)
		}
	}
	if len(kinds) > 0 {
		return nil, false, fmt.Sprintf("application %s deploys objects that are not in a namespace (%s), which its own project would not allow; an admin moves those out of the application's repository, then runs the upgrade again", name, strings.Join(kinds, ", "))
	}
	if !createNS {
		return nil, false, ""
	}
	if _, err := k.typed.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, fmt.Sprintf("application %s asks ArgoCD to create the namespace %s, which does not exist yet and its own project could not create; an admin creates the namespace, then runs the upgrade again", name, ns)
		}
		return nil, false, fmt.Sprintf("could not look up namespace %s for application %s: %v", ns, name, err)
	}
	return opts, true, ""
}

// SetUpDemo makes what the demo site needs besides its repository and
// application: the namespace site, the yard-site project (yard/site into
// site; no Ingress, nothing cluster-wide) and the Ingress for
// site.<domain>, which Hatchyard owns, as it owns a template's. Running it
// again is safe.
func (k *Kube) SetUpDemo(ctx context.Context, domain string) error {
	nss := k.typed.CoreV1().Namespaces()
	got, err := nss.Get(ctx, DemoNamespace, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		_, err = nss.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: DemoNamespace,
			Labels: map[string]string{ManagedByLabel: "hatchyard", DemoLabel: "true", podSecurityEnforce: "baseline"}}}, metav1.CreateOptions{FieldManager: fieldManager})
		if err != nil {
			return fmt.Errorf("could not create namespace %s: %w", DemoNamespace, err)
		}
	case err != nil:
		return fmt.Errorf("could not look up namespace %s: %w", DemoNamespace, err)
	case got.Labels[ManagedByLabel] != "" && got.Labels[DemoLabel] != "true":
		return fmt.Errorf("namespace %s belongs to something else on this stack, so the demo cannot use it", DemoNamespace)
	}
	if err := k.ensureProject(ctx, demoProject(domain), DemoLabel, "true"); err != nil {
		if apierrors.IsNotFound(errors.Unwrap(err)) {
			return errors.New("ArgoCD is not installed on this stack; run hatchyard add argocd first")
		}
		return err
	}
	return k.applyDemoIngress(ctx, domain)
}

// applyDemoIngress serves site.<domain> from the demo's Service site,
// after checking no other Ingress serves that host.
func (k *Kube) applyDemoIngress(ctx context.Context, domain string) error {
	host := DemoHost(domain)
	hosts, err := k.IngressHosts(ctx)
	if err != nil {
		return err
	}
	for _, h := range hosts {
		if h.Host == host && (h.Namespace != DemoNamespace || h.Name != "site") {
			return fmt.Errorf("%s is already served by something else on this stack, so the demo cannot have it", host)
		}
	}
	class, prefix := "traefik", networkingv1.PathTypePrefix
	ing := &networkingv1.Ingress{
		TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "Ingress"},
		ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: DemoNamespace,
			Labels: map[string]string{ManagedByLabel: "hatchyard", DemoLabel: "true"},
			Annotations: map[string]string{"traefik.ingress.kubernetes.io/router.tls.certresolver": "letsencrypt",
				"traefik.ingress.kubernetes.io/router.entrypoints": "websecure"}},
		Spec: networkingv1.IngressSpec{
			IngressClassName: &class,
			TLS:              []networkingv1.IngressTLS{{Hosts: []string{host}}},
			Rules: []networkingv1.IngressRule{{Host: host, IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
				Paths: []networkingv1.HTTPIngressPath{{Path: "/", PathType: &prefix, Backend: networkingv1.IngressBackend{
					Service: &networkingv1.IngressServiceBackend{Name: "site", Port: networkingv1.ServiceBackendPort{Number: 80}}}}}}}}},
		},
	}
	ri := k.typed.NetworkingV1().Ingresses(DemoNamespace)
	cur, err := ri.Get(ctx, "site", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = ri.Create(ctx, ing, metav1.CreateOptions{FieldManager: fieldManager})
	} else if err == nil {
		ing.ResourceVersion = cur.ResourceVersion
		_, err = ri.Update(ctx, ing, metav1.UpdateOptions{FieldManager: fieldManager})
	}
	if err != nil {
		return fmt.Errorf("could not publish %s: %w", host, err)
	}
	return nil
}
