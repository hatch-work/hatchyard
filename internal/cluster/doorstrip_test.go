package cluster

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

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

// A Traefik that cannot load the door strip gets the settings without it
// back, and the error says private apps cannot be opened; one that loads
// it keeps it.
func TestApplyTraefikACMETakesOutAStripTraefikCannotLoad(t *testing.T) {
	h := traefikHarness(t, true)
	traefikPod(t, h)
	h.kube.poll, h.kube.guardWait = time.Millisecond, 50*time.Millisecond
	fakeTraefikLog(h, "2026-12-12T10:00:00Z ERR Plugins are disabled because an error has occurred. error=\"github.com/hatch-work/doorstrip: failed to import\"\n", nil)
	err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "private apps cannot be opened") || !strings.Contains(err.Error(), "Plugins are disabled") {
		t.Fatalf("err = %v", err)
	}
	got := h.applies()
	if len(got) != 2 {
		t.Fatalf("applied %d settings, want the strip's then without it", len(got))
	}
	back, _ := dig(t, got[1].Body, "spec", "valuesContent").(string)
	if strings.Contains(back, "doorstrip") || strings.Contains(back, "websecure.http.middlewares") {
		t.Fatalf("Traefik got back the strip:\n%s", back)
	}

	h = traefikHarness(t, true)
	traefikPod(t, h)
	h.kube.poll, h.kube.guardWait = time.Millisecond, 50*time.Millisecond
	fakeTraefikLog(h, "2026-12-12T10:00:00Z INF Plugins loaded. plugins=[\"doorstrip\"]\n", nil)
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(h.applies()) != 1 {
		t.Fatalf("applied %d settings, want 1", len(h.applies()))
	}
	// No log line in time: taken out too.
	h = traefikHarness(t, true)
	traefikPod(t, h)
	h.kube.poll, h.kube.guardWait = time.Millisecond, 20*time.Millisecond
	fakeTraefikLog(h, "", nil)
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, nil); err == nil || !strings.Contains(err.Error(), "Plugins loaded") {
		t.Fatalf("silent: %v", err)
	}
}
