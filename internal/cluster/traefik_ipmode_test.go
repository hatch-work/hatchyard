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
	// The chart k3s K3sVersion ships reads service.spec.type and ignores
	// service.type; older charts read service.type. Both are set.
	svc, _ := values["service"].(map[string]any)
	spec, _ := svc["spec"].(map[string]any)
	if len(values) != 1 || len(svc) != 2 || svc["type"] != "ClusterIP" || len(spec) != 1 || spec["type"] != "ClusterIP" {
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
	if state, err := h.kube.traefikPortState(ctx); err != nil || state != traefikOffHostPorts {
		t.Fatalf("returned while Traefik still held the ports (%v, %v)", state, err)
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

// On a fresh k3s the Traefik Service appears after the settings are
// applied, first as a LoadBalancer. A missing Service is not done: the wait
// goes on through not-found, then LoadBalancer with svclb, until ClusterIP
// with svclb gone.
func TestApplyTraefikIPModeWaitsForTheServiceToAppear(t *testing.T) {
	h := traefikHarness(t, true)
	ctx := context.Background()
	h.kube.poll, h.kube.rolloutWait = 5*time.Millisecond, 10*time.Second
	done := make(chan error, 1)
	go func() { done <- ApplyTraefikIPMode(ctx, h.kube, nil) }()
	steps := []func(){
		func() {
			_, _ = h.typed.CoreV1().Services("kube-system").Create(ctx, traefikSvc(corev1.ServiceTypeLoadBalancer), metav1.CreateOptions{})
			_, _ = h.typed.AppsV1().DaemonSets("kube-system").Create(ctx, svclbDaemonSet(), metav1.CreateOptions{})
		},
		func() {
			_, _ = h.typed.CoreV1().Services("kube-system").Update(ctx, traefikSvc(corev1.ServiceTypeClusterIP), metav1.UpdateOptions{})
		},
		func() {
			_ = h.typed.AppsV1().DaemonSets("kube-system").Delete(ctx, "svclb-traefik-0a1b2c3d", metav1.DeleteOptions{})
		},
	}
	for i, step := range steps {
		select {
		case err := <-done:
			t.Fatalf("returned before step %d: %v", i, err)
		case <-time.After(40 * time.Millisecond):
		}
		step()
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not return once Traefik was a ClusterIP with no svclb")
	}
}

func TestTraefikPortState(t *testing.T) {
	for _, tc := range []struct {
		name  string
		svc   *corev1.Service
		svclb bool
		want  traefikPortStatus
	}{
		{"no service", nil, false, traefikNoService},
		{"load balancer", traefikSvc(corev1.ServiceTypeLoadBalancer), true, traefikOnHostPorts},
		{"node port", traefikSvc(corev1.ServiceTypeNodePort), false, traefikOnHostPorts},
		{"cluster IP, svclb left", traefikSvc(corev1.ServiceTypeClusterIP), true, traefikOnHostPorts},
		{"cluster IP", traefikSvc(corev1.ServiceTypeClusterIP), false, traefikOffHostPorts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := traefikHarness(t, true)
			ctx := context.Background()
			if tc.svc != nil {
				if _, err := h.typed.CoreV1().Services("kube-system").Create(ctx, tc.svc, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.svclb {
				if _, err := h.typed.AppsV1().DaemonSets("kube-system").Create(ctx, svclbDaemonSet(), metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := h.kube.traefikPortState(ctx); err != nil || got != tc.want {
				t.Fatalf("state %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// With no Traefik Service at all the wait does not pass as done: it gives
// up, bounded, and says what to check.
func TestApplyTraefikIPModeWithoutTraefik(t *testing.T) {
	h := traefikHarness(t, true)
	h.kube.poll, h.kube.rolloutWait = 5*time.Millisecond, 30*time.Millisecond
	err := ApplyTraefikIPMode(context.Background(), h.kube, nil)
	if err == nil || !strings.Contains(err.Error(), "Traefik's Service did not appear") || !strings.Contains(err.Error(), "kubectl -n kube-system get service traefik") {
		t.Fatal(err)
	}
}
