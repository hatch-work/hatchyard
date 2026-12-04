package bundles

import (
	"strings"
	"testing"
)

// install.afterHelm manifests are applied after the chart (its CRDs exist
// by then), on every add.
func TestAfterHelmManifestsFollowTheChart(t *testing.T) {
	e := newEnv(t, testFS(func(f map[string]string) {
		f["git/hatchyard.yaml"] = strings.Replace(f["git/hatchyard.yaml"], "  manifests: [ingress.yaml]\n", "  manifests: [ingress.yaml]\n  afterHelm: [after.yaml]\n", 1)
		f["git/after.yaml"] = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: after\n"
	}))
	e.mustAdd("git")
	got := strings.Join(e.rec.all(), "\n")
	helm := strings.Index(got, "helm.UpgradeInstall git/git")
	after := strings.Index(got, "kube.Apply git ConfigMap/after")
	if helm < 0 || after < helm {
		t.Fatalf("afterHelm not applied after the chart:\n%s", got)
	}
}
