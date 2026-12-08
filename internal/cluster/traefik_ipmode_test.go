package cluster

import (
	"context"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sigsyaml "sigs.k8s.io/yaml"
)

func TestTraefikIPModeMakesTheServiceAClusterIP(t *testing.T) {
	out, err := TraefikIPMode()
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Kind     string `json:"kind"`
		Metadata struct{ Name, Namespace string }
		Spec     struct {
			ValuesContent string `json:"valuesContent"`
		}
	}
	if err := sigsyaml.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Kind != "HelmChartConfig" || doc.Metadata.Name != "traefik" || doc.Metadata.Namespace != "kube-system" {
		t.Fatalf("%s", out)
	}
	var values map[string]any
	if err := sigsyaml.Unmarshal([]byte(doc.Spec.ValuesContent), &values); err != nil {
		t.Fatal(err)
	}
	svc, _ := values["service"].(map[string]any)
	if len(values) != 1 || svc["type"] != "ClusterIP" {
		t.Fatalf("values %v", values)
	}
	// IP mode asks for no certificates.
	if strings.Contains(doc.Spec.ValuesContent, "acme") || strings.Contains(doc.Spec.ValuesContent, "redirect") {
		t.Fatalf("values %s", doc.Spec.ValuesContent)
	}
}

func traefikSvc(typ corev1.ServiceType) *corev1.Service {
	return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "traefik", Namespace: "kube-system"}, Spec: corev1.ServiceSpec{Type: typ}}
}

func svclbDaemonSet() *appsv1.DaemonSet {
	return &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "svclb-traefik-0a1b2c3d", Namespace: "kube-system",
		Labels: map[string]string{svclbServiceLabel: "traefik"}}}
}

// Apply, then wait until k3s's Helm job has made the Service a ClusterIP
// and servicelb has removed its pods.
func TestApplyTraefikIPModeWaitsForThePortsToBeFree(t *testing.T) {
	h := traefikHarness(t, true)
	ctx := context.Background()
	h.kube.poll, h.kube.rolloutWait = 5*time.Millisecond, 10*time.Second
	if _, err := h.typed.CoreV1().Services("kube-system").Create(ctx, traefikSvc(corev1.ServiceTypeLoadBalancer), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.typed.AppsV1().DaemonSets("kube-system").Create(ctx, svclbDaemonSet(), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(30 * time.Millisecond)
		_, _ = h.typed.CoreV1().Services("kube-system").Update(ctx, traefikSvc(corev1.ServiceTypeClusterIP), metav1.UpdateOptions{})
		time.Sleep(30 * time.Millisecond)
		_ = h.typed.AppsV1().DaemonSets("kube-system").Delete(ctx, "svclb-traefik-0a1b2c3d", metav1.DeleteOptions{})
	}()
	var logs []string
	if err := ApplyTraefikIPMode(ctx, h.kube, func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	if held, err := h.kube.traefikHoldsHostPorts(ctx); err != nil || held {
		t.Fatalf("returned while Traefik still held the ports (%v)", err)
	}
	got := h.applies()
	if len(got) != 1 || got[0].Resource != "helmchartconfigs" || got[0].Name != "traefik" {
		t.Fatalf("applied %+v", got)
	}
	vc, _ := dig(t, got[0].Body, "spec", "valuesContent").(string)
	if !strings.Contains(vc, "ClusterIP") {
		t.Fatalf("valuesContent %s", vc)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "ports 80 and 443") {
		t.Fatalf("logs %q", logs)
	}
}

func TestApplyTraefikIPModeGivesUpPlainly(t *testing.T) {
	h := traefikHarness(t, true)
	ctx := context.Background()
	h.kube.poll, h.kube.rolloutWait = 5*time.Millisecond, 30*time.Millisecond
	if _, err := h.typed.CoreV1().Services("kube-system").Create(ctx, traefikSvc(corev1.ServiceTypeClusterIP), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.typed.AppsV1().DaemonSets("kube-system").Create(ctx, svclbDaemonSet(), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	err := ApplyTraefikIPMode(ctx, h.kube, nil)
	if err == nil || !strings.Contains(err.Error(), "still holds ports 80 and 443") {
		t.Fatal(err)
	}
}

func TestApplyTraefikIPModeWithoutTraefik(t *testing.T) {
	h := traefikHarness(t, true)
	if err := ApplyTraefikIPMode(context.Background(), h.kube, nil); err != nil {
		t.Fatal(err)
	}
}
