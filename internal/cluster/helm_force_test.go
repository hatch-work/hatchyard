package cluster

import (
	"context"
	"strings"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/kube"
	rcommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/apimachinery/pkg/util/managedfields/managedfieldstest"
)

// giteaDeployment is the part of the gitea chart's Deployment that matters
// here: the pod-template annotations, one rendered by the chart and,
// optionally, one set by a restart.
func giteaDeployment(checksum, restartedAt string) *unstructured.Unstructured {
	ann := map[string]any{"checksum/config": checksum}
	if restartedAt != "" {
		ann[restartedAtAnnotation] = restartedAt
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": "gitea", "namespace": "gitea", "uid": "1"},
		"spec": map[string]any{
			"template": map[string]any{
				"metadata": map[string]any{"annotations": ann},
			},
		},
	}}
	return u
}

// The live server's failure, replayed with the API server's own field
// manager: the gitea Deployment reached a server-side apply with no
// managed fields recorded, so every field it had was filed under
// before-first-apply. The next chart apply that changed checksum/config
// then failed with a conflict, unless it forced. Hatchyard's upgrade
// applies under its field manager with the force its upgrade action sets,
// takes checksum/config, and leaves the restart annotation (not rendered
// by the chart, owned by the restart) in place.
func TestBuildingBlockUpgradeTakesFieldsFromBeforeFirstApply(t *testing.T) {
	gvk := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	apply := func(t *testing.T, force bool) (managedfieldstest.TestFieldManager, error) {
		t.Helper()
		f := managedfieldstest.NewTestFieldManager(managedfields.NewDeducedTypeConverter(), gvk)
		// Revision 6 as written by the older path: the object exists,
		// with a restart annotation, and its managed fields were
		// cleared (an empty list resets them), so none are recorded.
		if err := f.Update(giteaDeployment("old", "2026-12-01T00:00:00Z"), "hatchyard"); err != nil {
			t.Fatal(err)
		}
		reset := giteaDeployment("old", "2026-12-01T00:00:00Z")
		reset.SetManagedFields([]metav1.ManagedFieldsEntry{})
		if err := f.Update(reset, "hatchyard"); err != nil {
			t.Fatal(err)
		}
		if mf := f.ManagedFields(); len(mf) != 0 {
			t.Fatalf("setup: managed fields = %v, want none", mf)
		}
		// The chart apply of the new revision: a new checksum, no
		// restart annotation.
		return f, f.Apply(giteaDeployment("new", ""), kube.ManagedFieldsManager, force)
	}

	// Without force: the reported conflict.
	if _, err := apply(t, false); err == nil || !strings.Contains(err.Error(), "before-first-apply") || !strings.Contains(err.Error(), "checksum/config") {
		t.Fatalf("unforced apply error = %v, want a conflict with before-first-apply on checksum/config", err)
	}

	// With what Hatchyard's upgrade and install set.
	up := newUpgrade(action.NewConfiguration(), "gitea", time.Minute)
	in := newInstall(action.NewConfiguration(), "gitea", "gitea", true, time.Minute)
	if !up.ForceConflicts || !in.ForceConflicts {
		t.Fatalf("ForceConflicts: upgrade %v, install %v; a building block's chart must take the fields it renders", up.ForceConflicts, in.ForceConflicts)
	}
	f, err := apply(t, up.ForceConflicts)
	if err != nil {
		t.Fatalf("forced apply: %v", err)
	}
	live, ok := f.Live().(*unstructured.Unstructured)
	if !ok {
		t.Fatalf("live object is a %T", f.Live())
	}
	ann, _, _ := unstructured.NestedStringMap(live.Object, "spec", "template", "metadata", "annotations")
	if ann["checksum/config"] != "new" {
		t.Errorf("checksum/config = %q, want new", ann["checksum/config"])
	}
	if ann[restartedAtAnnotation] != "2026-12-01T00:00:00Z" {
		t.Errorf("the restart annotation, owned by another manager and not rendered by the chart, was changed or dropped: %v", ann)
	}
	var owners []string
	for _, m := range f.ManagedFields() {
		owners = append(owners, string(m.Operation)+" "+m.Manager)
	}
	if len(owners) != 2 {
		t.Errorf("managers = %v, want hatchyard's apply and before-first-apply (still holding the restart annotation)", owners)
	}
}

// Forcing needs server-side apply (Helm refuses force with client-side
// apply), so upgrades use it whatever method the previous revision used.
func TestUpgradeUsesServerSideApply(t *testing.T) {
	up := newUpgrade(action.NewConfiguration(), "gitea", time.Minute)
	if up.ServerSideApply != "true" {
		t.Errorf("upgrade ServerSideApply = %q, want true", up.ServerSideApply)
	}
	if in := newInstall(action.NewConfiguration(), "gitea", "gitea", false, time.Minute); !in.ServerSideApply {
		t.Error("install does not use server-side apply")
	}

	hh := newHelmHarness(t)
	rel := &releasev1.Release{
		Name: "gitea", Namespace: "gitea", Version: 1,
		Info:        &releasev1.Info{Status: rcommon.StatusDeployed},
		Chart:       testChart("1.0.0"),
		ApplyMethod: string(releasev1.ApplyMethodClientSideApply),
	}
	if err := hh.store.Create(rel); err != nil {
		t.Fatal(err)
	}
	if err := hh.helm.UpgradeInstall(context.Background(), "gitea", "gitea", giteaSpec, nil, time.Minute); err != nil {
		t.Fatal(err)
	}
	got := hh.deployed(t, "gitea")
	if got.Version != 2 || got.ApplyMethod != string(releasev1.ApplyMethodServerSideApply) {
		t.Errorf("revision %d apply method %q, want revision 2 with %q", got.Version, got.ApplyMethod, releasev1.ApplyMethodServerSideApply)
	}
}
