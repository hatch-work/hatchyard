package cluster

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

const fenceDomain = "d.example"

func argoKube(typed []runtime.Object, objs ...runtime.Object) *Kube {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{appProjectGVR: "AppProjectList", applicationGVR: "ApplicationList"}, objs...)
	return newKube(fake.NewClientset(typed...), dyn, testMapper())
}

func argoApp(name, project, repo, ns string) *unstructured.Unstructured {
	spec := map[string]any{"source": map[string]any{"repoURL": repo, "path": "deploy"},
		"destination": map[string]any{"server": inClusterServer, "namespace": ns}}
	if project != "" {
		spec["project"] = project
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
		"metadata": map[string]any{"name": name, "namespace": ArgoNamespace}, "spec": spec}}
}

func openDefault() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "argoproj.io/v1alpha1", "kind": "AppProject",
		"metadata": map[string]any{"name": "default", "namespace": ArgoNamespace},
		"spec": map[string]any{"sourceRepos": []any{"*"}, "destinations": []any{map[string]any{"server": "*", "namespace": "*"}},
			"clusterResourceWhitelist": []any{map[string]any{"group": "*", "kind": "*"}}}}}
}

func getObj(t *testing.T, k *Kube, gvr schema.GroupVersionResource, name string) *unstructured.Unstructured {
	t.Helper()
	got, err := k.dyn.Resource(gvr).Namespace(ArgoNamespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return got
}

// An upgrade from revision 3: the demo application and another one sit in
// the open default project. Both move to projects that allow what they
// already do, then default is closed; a second run changes nothing.
func TestFenceArgoDefaultMovesAppsFirst(t *testing.T) {
	ctx := context.Background()
	oldIngress := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: DemoNamespace,
		Labels: map[string]string{"app.kubernetes.io/instance": "yard-site"}},
		Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{Host: "site." + fenceDomain}}}}
	k := argoKube([]runtime.Object{oldIngress}, openDefault(),
		argoApp("yard-site", "default", DemoRepoURL(fenceDomain), DemoNamespace),
		argoApp("blog", "", "https://gitea."+fenceDomain+"/yard/blog.git", "blog"),
		argoApp("shop", "app-shop", "https://gitea."+fenceDomain+"/yard/shop.git", "app-shop"))
	var logs []string
	for run := 0; run < 2; run++ {
		if err := k.FenceArgoDefault(ctx, fenceDomain, func(s string) { logs = append(logs, s) }); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
	}
	for app, want := range map[string]string{"yard-site": DemoProject, "blog": "app-blog", "shop": "app-shop"} {
		if p, _, _ := unstructured.NestedString(getObj(t, k, applicationGVR, app).Object, "spec", "project"); p != want {
			t.Errorf("%s in project %q, want %q", app, p, want)
		}
	}
	// The demo's project: one repository, one namespace, no Ingress, nothing cluster-wide.
	site := getObj(t, k, appProjectGVR, DemoProject)
	repos, _, _ := unstructured.NestedStringSlice(site.Object, "spec", "sourceRepos")
	if len(repos) != 1 || repos[0] != DemoRepoURL(fenceDomain) {
		t.Errorf("yard-site repos %v", repos)
	}
	checkDemoKinds(t, site)
	blog := getObj(t, k, appProjectGVR, "app-blog")
	dst, _, _ := unstructured.NestedSlice(blog.Object, "spec", "destinations")
	if len(dst) != 1 || dst[0].(map[string]any)["namespace"] != "blog" || blog.GetLabels()[MovedAppLabel] != "blog" {
		t.Errorf("app-blog %v", blog.Object)
	}
	if cw, _, _ := unstructured.NestedSlice(blog.Object, "spec", "clusterResourceWhitelist"); len(cw) != 0 {
		t.Errorf("app-blog may make cluster-wide kinds: %v", cw)
	}
	def := getObj(t, k, appProjectGVR, "default")
	for _, f := range []string{"sourceRepos", "destinations", "clusterResourceWhitelist"} {
		if l, _, _ := unstructured.NestedSlice(def.Object, "spec", f); len(l) != 0 {
			t.Errorf("default %s = %v, want none", f, l)
		}
	}
	// Hatchyard now serves the demo's address, and it said so.
	ing, err := k.typed.NetworkingV1().Ingresses(DemoNamespace).Get(ctx, "site", metav1.GetOptions{})
	if err != nil || ing.Labels[DemoLabel] != "true" || ing.Spec.Rules[0].Host != "site."+fenceDomain {
		t.Fatalf("demo ingress %v %v", ing, err)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "Delete deploy/ingress.yaml") {
		t.Errorf("logs %q", logs)
	}
}

func checkDemoKinds(t *testing.T, p *unstructured.Unstructured) {
	t.Helper()
	if cw, _, _ := unstructured.NestedSlice(p.Object, "spec", "clusterResourceWhitelist"); len(cw) != 0 {
		t.Errorf("yard-site may make cluster-wide kinds: %v", cw)
	}
	kinds, _, _ := unstructured.NestedSlice(p.Object, "spec", "namespaceResourceWhitelist")
	var got []string
	for _, k := range kinds {
		got = append(got, k.(map[string]any)["kind"].(string))
	}
	if strings.Join(got, ",") != "Deployment,Rollout,Service,ConfigMap,PersistentVolumeClaim" {
		t.Errorf("yard-site kinds %v", got)
	}
}

// When an application cannot be moved, default stays open and the error
// says which and why.
func TestFenceArgoDefaultLeavesDefaultOpenWhenStuck(t *testing.T) {
	foreign := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "argoproj.io/v1alpha1", "kind": "AppProject",
		"metadata": map[string]any{"name": "app-blog", "namespace": ArgoNamespace}, "spec": map[string]any{}}}
	k := argoKube(nil, openDefault(), foreign, argoApp("blog", "default", "https://x/blog.git", "blog"))
	err := k.FenceArgoDefault(context.Background(), fenceDomain, nil)
	if err == nil || !strings.Contains(err.Error(), "left open") || !strings.Contains(err.Error(), "blog") {
		t.Fatalf("err %v", err)
	}
	if l, _, _ := unstructured.NestedSlice(getObj(t, k, appProjectGVR, "default").Object, "spec", "sourceRepos"); len(l) != 1 {
		t.Errorf("default was closed: %v", l)
	}
	if p, _, _ := unstructured.NestedString(getObj(t, k, applicationGVR, "blog").Object, "spec", "project"); p != "default" {
		t.Errorf("blog moved to %q", p)
	}
}

// A fresh install: no applications, no default project yet.
func TestFenceArgoDefaultFreshInstall(t *testing.T) {
	k := argoKube(nil)
	if err := k.FenceArgoDefault(context.Background(), fenceDomain, nil); err != nil {
		t.Fatal(err)
	}
	if l, _, _ := unstructured.NestedSlice(getObj(t, k, appProjectGVR, "default").Object, "spec", "destinations"); len(l) != 0 {
		t.Errorf("default destinations %v", l)
	}
	if _, err := k.dyn.Resource(appProjectGVR).Namespace(ArgoNamespace).Get(context.Background(), DemoProject, metav1.GetOptions{}); err == nil {
		t.Error("the demo project was made without the demo")
	}
}

func TestSetUpDemo(t *testing.T) {
	ctx := context.Background()
	k := argoKube(nil)
	for run := 0; run < 2; run++ {
		if err := k.SetUpDemo(ctx, fenceDomain); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
	}
	checkDemoKinds(t, getObj(t, k, appProjectGVR, DemoProject))
	if ns, err := k.typed.CoreV1().Namespaces().Get(ctx, DemoNamespace, metav1.GetOptions{}); err != nil || ns.Labels[DemoLabel] != "true" {
		t.Fatalf("namespace %v %v", ns, err)
	}
	if _, err := k.typed.NetworkingV1().Ingresses(DemoNamespace).Get(ctx, "site", metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
	// Another's host, or another's namespace, is refused.
	taken := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "app-x"},
		Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{Host: "site." + fenceDomain}}}}
	if err := argoKube([]runtime.Object{taken}).SetUpDemo(ctx, fenceDomain); err == nil || !strings.Contains(err.Error(), "already served") {
		t.Errorf("taken host: %v", err)
	}
	other := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: DemoNamespace, Labels: map[string]string{ManagedByLabel: "hatchyard", AppLabel: "site"}}}
	if err := argoKube([]runtime.Object{other}).SetUpDemo(ctx, fenceDomain); err == nil || !strings.Contains(err.Error(), "belongs to something else") {
		t.Errorf("taken namespace: %v", err)
	}
}

// An application that deploys a cluster-wide object is not moved: default
// stays open, and the message names it, the kinds and what to do.
func TestFenceArgoDefaultKeepsClusterWideApps(t *testing.T) {
	app := argoApp("ops", "default", "https://x/ops.git", "ops")
	app.Object["status"] = map[string]any{"resources": []any{
		map[string]any{"kind": "Deployment", "name": "ops", "namespace": "ops"},
		map[string]any{"group": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": "ops-reader"},
	}}
	k := argoKube(nil, openDefault(), app)
	err := k.FenceArgoDefault(context.Background(), fenceDomain, nil)
	if err == nil || !strings.Contains(err.Error(), "left open") || !strings.Contains(err.Error(), "application ops") ||
		!strings.Contains(err.Error(), "ClusterRole ops-reader") || !strings.Contains(err.Error(), "an admin moves those out") {
		t.Fatalf("err %v", err)
	}
	if p, _, _ := unstructured.NestedString(getObj(t, k, applicationGVR, "ops").Object, "spec", "project"); p != "default" {
		t.Errorf("ops moved to %q", p)
	}
	if l, _, _ := unstructured.NestedSlice(getObj(t, k, appProjectGVR, "default").Object, "spec", "sourceRepos"); len(l) != 1 {
		t.Errorf("default was closed: %v", l)
	}
}

// CreateNamespace for a namespace that exists is dropped on the move, and
// said; for one that does not exist, the application stays.
func TestFenceArgoDefaultDropsCreateNamespace(t *testing.T) {
	ctx := context.Background()
	withCreate := func() *unstructured.Unstructured {
		app := argoApp("blog", "default", "https://x/blog.git", "blog")
		app.Object["spec"].(map[string]any)["syncPolicy"] = map[string]any{"syncOptions": []any{"CreateNamespace=true", "ServerSideApply=true"}}
		app.Object["status"] = map[string]any{"resources": []any{map[string]any{"kind": "Namespace", "name": "blog"}}}
		return app
	}
	k := argoKube([]runtime.Object{&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "blog"}}}, openDefault(), withCreate())
	var logs []string
	if err := k.FenceArgoDefault(ctx, fenceDomain, func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	got := getObj(t, k, applicationGVR, "blog")
	opts, _, _ := unstructured.NestedStringSlice(got.Object, "spec", "syncPolicy", "syncOptions")
	if p, _, _ := unstructured.NestedString(got.Object, "spec", "project"); p != "app-blog" || strings.Join(opts, ",") != "ServerSideApply=true" {
		t.Fatalf("project %q options %v", p, opts)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "no longer asks ArgoCD to create the namespace blog") {
		t.Errorf("logs %q", logs)
	}
	k = argoKube(nil, openDefault(), withCreate())
	if err := k.FenceArgoDefault(ctx, fenceDomain, nil); err == nil || !strings.Contains(err.Error(), "does not exist yet") {
		t.Fatalf("missing namespace: %v", err)
	}
}
