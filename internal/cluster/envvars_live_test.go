//go:build live

package cluster

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// TestLiveEnvVars takes a built part's environment through a real
// cluster: the Secret is written, a pod that loads it (optional: true, as new installs do)
// starts with its values, a new write does not touch the running pod, a
// restart asked for gives the pod the new values, PruneApp keeps the
// Secret, and a deleted Secret reads as missing. Run it against a
// throwaway cluster:
//
//	HATCHYARD_LIVE_KUBECONFIG=~/.kube/k3d go test -tags live -run '^TestLiveEnvVars$' ./internal/cluster/ -v
func TestLiveEnvVars(t *testing.T) {
	kubeconfig := os.Getenv("HATCHYARD_LIVE_KUBECONFIG")
	if kubeconfig == "" {
		t.Skip("set HATCHYARD_LIVE_KUBECONFIG to a throwaway cluster")
	}
	k, _, err := Connect(kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	appID := hex.EncodeToString(b)
	ns := "app-envlive-" + appID[:8]
	core := k.typed.CoreV1()
	if _, err := core.Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns,
		Labels: map[string]string{ManagedByLabel: "hatchyard", AppIDLabel: appID}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Namespaces().Delete(context.Background(), ns, metav1.DeleteOptions{}) })

	key := []byte(strings.Repeat("k", 32))
	write := func(version int, vars map[string]string) {
		t.Helper()
		if err := k.WriteEnvVars(ctx, ns, appID, "web", vars, version, model.EnvMAC(key, vars)); err != nil {
			t.Fatal(err)
		}
	}
	write(1, map[string]string{"SITE_TITLE": "one"})

	labels := map[string]string{ManagedByLabel: "hatchyard", AppIDLabel: appID, "app": "web"}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: ns, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "web", Image: "busybox:1.36",
					Command: []string{"sh", "-c", `echo "SITE=$SITE_TITLE"; sleep 3600`},
					EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: model.EnvSecretName("web")}, Optional: ptr(true)}}},
				}}},
			},
		},
	}
	if _, err := k.typed.AppsV1().Deployments(ns).Create(ctx, dep, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if loads, err := k.EnvVarsRead(ctx, ns, "web"); err != nil || !loads {
		t.Fatalf("the deployment does not read as loading the Secret: %v %v", loads, err)
	}
	pod := waitEnvLine(ctx, t, k, ns, "", "SITE=one")

	// A write reaches the Secret, not the running pod.
	write(2, map[string]string{"SITE_TITLE": "two"})
	got, found, err := k.ReadEnvVars(ctx, ns, "web")
	if err != nil || !found || got["SITE_TITLE"] != "two" {
		t.Fatalf("read back: %v %v", found, err)
	}
	time.Sleep(10 * time.Second)
	if p, err := core.Pods(ns).Get(ctx, pod, metav1.GetOptions{}); err != nil || p.DeletionTimestamp != nil {
		t.Fatalf("the running pod was restarted by a write: %v", err)
	}

	// A restart asked for starts a pod with the new values.
	if err := k.RestartWorkloads(ctx, ns); err != nil {
		t.Fatal(err)
	}
	waitEnvLine(ctx, t, k, ns, pod, "SITE=two")

	// Pruning keeps the Secret; deleting it reads as missing.
	if _, err := k.PruneApp(ctx, ns, appID, map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := k.ReadEnvVars(ctx, ns, "web"); err != nil || !found {
		t.Fatalf("PruneApp removed the Secret: %v", err)
	}
	if err := core.Secrets(ns).Delete(ctx, model.EnvSecretName("web"), metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := k.ReadEnvVars(ctx, ns, "web"); err != nil || found {
		t.Fatalf("a deleted Secret reads as there: %v", err)
	}
}

// waitEnvLine waits for a running pod in ns other than not whose log
// holds line, and returns its name.
func waitEnvLine(ctx context.Context, t *testing.T, k *Kube, ns, not, line string) string {
	t.Helper()
	core := k.typed.CoreV1()
	var last string
	for ctx.Err() == nil {
		pods, err := core.Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "app=web"})
		if err == nil {
			for _, p := range pods.Items {
				if p.Name == not || p.Status.Phase != corev1.PodRunning || p.DeletionTimestamp != nil {
					continue
				}
				out, err := core.Pods(ns).GetLogs(p.Name, &corev1.PodLogOptions{}).DoRaw(ctx)
				last = fmt.Sprintf("%s: %s %v", p.Name, strings.TrimSpace(string(out)), err)
				if err == nil && strings.Contains(string(out), line) {
					return p.Name
				}
			}
		}
		time.Sleep(2 * time.Second)
	}
	t.Fatalf("no pod logged %q (last: %s)", line, last)
	return ""
}
