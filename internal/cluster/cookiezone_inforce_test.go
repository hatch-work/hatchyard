package cluster

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

// existingMiddleware makes the dynamic client answer for the guard's
// Middleware with zone and labels.
func existingMiddleware(h *harness, zone string, labels map[string]string) {
	h.dyn.PrependReactor("get", "middlewares", func(a k8stesting.Action) (bool, k8sruntime.Object, error) {
		u := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
			"spec": map[string]any{"plugin": map[string]any{"cookieguard": map[string]any{"zone": zone}}},
		}}
		u.SetNamespace("kube-system")
		u.SetName("cookieguard")
		u.SetLabels(labels)
		return true, u, nil
	})
}

// The zone in force is the Middleware's, and only while Traefik's settings
// run the guard and the Middleware is Hatchyard's.
func TestCookieZoneInForce(t *testing.T) {
	cases := []struct {
		name     string
		values   string
		mwZone   string
		mwLabels map[string]string
		want     string
	}{
		{"on", "", "example.com", hatchyardLabels, "example.com"},
		{"settings without the guard", "off", "example.com", hatchyardLabels, ""},
		{"no Middleware", "", "", nil, ""},
		{"someone else's Middleware", "", "example.com", map[string]string{"x": "y"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := cookieGuardHarness(t, true)
			if c.values == "off" {
				existingTraefikValues(h, valuesFor(t, nil))
			} else {
				existingTraefikValues(h, valuesFor(t, testGuard()))
			}
			if c.mwZone != "" {
				existingMiddleware(h, c.mwZone, c.mwLabels)
			}
			got, err := CookieZoneInForce(context.Background(), h.kube)
			if err != nil || got != c.want {
				t.Fatalf("CookieZoneInForce = %q, %v; want %q", got, err, c.want)
			}
		})
	}
	// No Traefik settings of Hatchyard's at all.
	h := cookieGuardHarness(t, true)
	if got, err := CookieZoneInForce(context.Background(), h.kube); err != nil || got != "" {
		t.Fatalf("no settings: %q, %v", got, err)
	}
}

// A failed turn-on over settings that ran an older guard does not give
// those back: they name the Middleware the rollback removes. Traefik gets
// its settings without the guard.
func TestApplyCookieGuardRollbackOverAnOlderGuard(t *testing.T) {
	h := cookieGuardHarness(t, true)
	older := strings.Replace(valuesFor(t, testGuard()), "hatchyard.dev/cookieguard: ", "hatchyard.dev/cookieguard: old", 1)
	if older == valuesFor(t, testGuard()) {
		t.Fatal("could not make an older guard's settings")
	}
	existingTraefikValues(h, older)
	traefikPod(t, h)
	fakeTraefikLog(h, logDisabled, nil)
	err := ApplyCookieGuard(context.Background(), h.kube, "a@b.com", nil, testGuard(), func(context.Context) error { return nil }, nil)
	if err == nil || !strings.HasPrefix(err.Error(), errCookieGuardOff) {
		t.Fatalf("err = %v", err)
	}
	got := h.applies()
	if len(got) != 4 {
		t.Fatalf("applied %q", appliedNames(h))
	}
	if vc, _ := dig(t, got[3].Body, "spec", "valuesContent").(string); vc != valuesFor(t, nil) {
		t.Fatalf("Traefik got back\n%s\nwant the settings without the guard", vc)
	}
}
