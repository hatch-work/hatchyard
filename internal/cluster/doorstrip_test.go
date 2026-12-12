package cluster

import (
	"context"
	"slices"
	"testing"

	"github.com/hatch-work/hatchyard/internal/cluster/doorstrip"
)

// The ConfigMap carries the plugin's files, and the entry point's
// Middleware strips X-Hatchyard- but the console's passive marker.
func TestDoorStripObjects(t *testing.T) {
	objs := doorStripObjects()
	if len(objs) != 2 {
		t.Fatalf("%d objects", len(objs))
	}
	cm, mw := objs[0], objs[1]
	if cm.GetKind() != "ConfigMap" || cm.GetName() != "traefik-doorstrip" || cm.GetNamespace() != "kube-system" {
		t.Fatalf("configmap %s/%s", cm.GetNamespace(), cm.GetName())
	}
	data := cm.Object["data"].(map[string]any)
	for name, body := range doorstrip.Files() {
		if data[name] != body {
			t.Fatalf("%s differs", name)
		}
	}
	if mw.GetKind() != "Middleware" || mw.GetName() != "doorstrip" || mw.GetNamespace() != "kube-system" {
		t.Fatalf("middleware %s/%s", mw.GetNamespace(), mw.GetName())
	}
	cfg := mw.Object["spec"].(map[string]any)["plugin"].(map[string]any)["doorstrip"].(map[string]any)
	if cfg["headerPrefix"] != "X-Hatchyard-" || len(cfg["keep"].([]any)) != 1 || cfg["keep"].([]any)[0] != "X-Hatchyard-Passive" {
		t.Fatalf("config %v", cfg)
	}
	if _, ok := cfg["cookiePrefix"]; ok {
		t.Fatal("the entry point strips cookies of every app")
	}
}

// hatchyard up and an upgrade put the strip in before Traefik's settings
// name it, with or without a cookie zone.
func TestApplyTraefikACMEPutsTheStripFirst(t *testing.T) {
	h := traefikHarness(t, true)
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, nil); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range h.allApplies() {
		got = append(got, a.Resource+" "+a.Name)
	}
	want := []string{"configmaps traefik-doorstrip", "middlewares doorstrip", "helmchartconfigs traefik"}
	if !slices.Equal(got, want) {
		t.Fatalf("applied %q, want %q", got, want)
	}
}
