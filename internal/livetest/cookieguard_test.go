//go:build live

package livetest

// TestLiveCookieGuard checks the cookie guard on k3s's own Traefik, at the
// k3s release Hatchyard installs: Traefik loads the plugin from the
// ConfigMap, runs it on every route through the entry points, and an app's
// cookie for the shared zone never leaves the server, while its other
// cookies do.

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/hatch-work/hatchyard/internal/cluster"
)

const (
	cookieCluster = "hy-cookie"
	// cookiePort is the host port of the cluster's HTTPS, apart from the
	// full-stack test's 443.
	cookiePort = "18443"
	cookieNS   = "cookie-test"
	cookieZone = "example.test"
	cookieHost = "blog.acme." + cookieZone
)

// cookieCGI answers with four cookies: one for the zone, one host-only, one
// for a sibling workspace and one for this workspace.
const cookieCGI = `#!/bin/sh
printf 'Content-Type: text/plain\r\n'
printf 'Set-Cookie: a=1; Domain=example.test; Path=/\r\n'
printf 'Set-Cookie: b=2; Path=/; HttpOnly\r\n'
printf 'Set-Cookie: c=3; Domain=bank.example.test\r\n'
printf 'Set-Cookie: d=4; Domain=.acme.example.test; Secure\r\n'
printf '\r\n'
echo cookies
`

func TestLiveCookieGuard(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Fatalf("The live test runs on Linux only. This machine runs %s.", runtime.GOOS)
	}
	for _, tool := range []string{"docker", "k3d"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("The live test needs %s on the PATH, and it is not there. Install %s, then run the test again.", tool, tool)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	work := t.TempDir()
	kubeconfig := filepath.Join(work, "kubeconfig")

	// The k3s image is k3d's own default, as in the other live tests.
	_ = exec.Command("k3d", "cluster", "delete", cookieCluster).Run()
	t.Cleanup(func() {
		if out, err := exec.Command("k3d", "cluster", "delete", cookieCluster).CombinedOutput(); err != nil {
			t.Errorf("could not delete the k3d cluster %s: %v\n%s", cookieCluster, err, out)
		}
	})
	run(ctx, t, work, nil, "k3d", "cluster", "create", cookieCluster, "--port", "127.0.0.1:"+cookiePort+":443@loadbalancer", "--wait")
	writeFile(t, kubeconfig, run(ctx, t, work, nil, "k3d", "kubeconfig", "get", cookieCluster))
	rest, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		t.Fatalf("could not read the k3d kubeconfig: %v", err)
	}
	kube := kubernetes.NewForConfigOrDie(rest)
	dyn := dynamic.NewForConfigOrDie(rest)
	hk, err := connectCluster(kubeconfig, clusterAnswerLimit)
	if err != nil {
		t.Fatalf("Hatchyard's cluster client could not connect: %v", err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			// The state at the end. When the filter was put back, the pod
			// that ran it is gone: what it showed is in the error above.
			for _, args := range [][]string{
				{"-n", "kube-system", "get", "pods,deployments,middlewares,configmaps", "-o", "wide"},
				{"-n", "kube-system", "get", "events", "--sort-by=.lastTimestamp"},
				{"-n", "kube-system", "logs", "deployment/traefik", "--tail", "200"},
			} {
				out, _ := exec.Command("kubectl", append([]string{"--kubeconfig", kubeconfig}, args...)...).CombinedOutput()
				t.Logf("kubectl %s, at the end of the test:\n%s", strings.Join(args, " "), out)
			}
		}
	})

	// What hatchyard up does first: Traefik's settings, no filter yet.
	if err := cluster.ApplyTraefikACME(ctx, hk, "live@example.com", nil, func(s string) { t.Log(s) }); err != nil {
		t.Fatalf("could not set up Traefik: %v", err)
	}
	deployCookieApp(ctx, t, kube, dyn)
	hc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		// Traefik's own default certificate, on the test's throwaway
		// cluster: this test is about headers, not certificates.
		TLSClientConfig: &tls.Config{ServerName: cookieHost, InsecureSkipVerify: true},
	}}
	var got []string
	get := func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://127.0.0.1:"+cookiePort+"/cgi-bin/c", nil)
		if err != nil {
			return err
		}
		req.Host = cookieHost
		res, err := hc.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		if res.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "cookies" {
			return fmt.Errorf("answered %d %q", res.StatusCode, body)
		}
		got = res.Header.Values("Set-Cookie")
		return nil
	}
	waitFor(ctx, t, 5*time.Minute, "the app to answer through Traefik", get)
	if len(got) != 4 {
		t.Fatalf("without the filter the app's four cookies should pass, got %q", got)
	}

	// Then, as hatchyard up --cookie-zone does once the gateway answers:
	// the filter, checked by a request through Traefik (the app here).
	guard := cluster.CookieGuardFor(cookieZone, "acme."+cookieZone, "")
	routes := func(ctx context.Context) error {
		deadline := time.Now().Add(3 * time.Minute)
		for {
			err := get()
			if err == nil || time.Now().After(deadline) {
				return err
			}
			sleep(ctx, 3*time.Second)
		}
	}
	if err := cluster.ApplyCookieGuard(ctx, hk, "live@example.com", nil, guard, routes, func(s string) { t.Log(s) }); err != nil {
		t.Fatalf("could not turn the cookie filter on: %v", err)
	}
	waitFor(ctx, t, 2*time.Minute, "the app to answer through Traefik with the filter on", get)
	want := []string{"b=2; Path=/; HttpOnly", "d=4; Domain=.acme.example.test; Secure"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Set-Cookie through Traefik = %q, want %q", got, want)
	}

	// A rerun of both steps changes nothing and restarts nothing.
	var again []string
	if err := cluster.ApplyTraefikACME(ctx, hk, "live@example.com", nil, func(s string) { again = append(again, s) }); err != nil {
		t.Fatalf("the second run failed: %v", err)
	}
	if err := cluster.ApplyCookieGuard(ctx, hk, "live@example.com", nil, guard, routes, func(s string) { again = append(again, s) }); err != nil {
		t.Fatalf("the second run of the filter failed: %v", err)
	}
	if len(again) != 1 || again[0] != "HTTPS settings in Traefik are unchanged." {
		t.Fatalf("the second run said %q, want only that nothing changed", again)
	}

	// Turned off, every cookie passes again and the guard's objects go.
	if err := cluster.ApplyCookieGuard(ctx, hk, "live@example.com", nil, nil, nil, func(s string) { t.Log(s) }); err != nil {
		t.Fatalf("could not turn the cookie filter off: %v", err)
	}
	waitFor(ctx, t, 3*time.Minute, "all four cookies to pass with the filter off", func() error {
		if err := get(); err != nil {
			return err
		}
		if len(got) != 4 {
			return fmt.Errorf("got %q", got)
		}
		return nil
	})
	if _, err := kube.CoreV1().ConfigMaps("kube-system").Get(ctx, "traefik-cookieguard", metav1.GetOptions{}); err == nil {
		t.Fatal("the guard's ConfigMap is still there with the filter off")
	}
}

// deployCookieApp runs busybox's web server with a CGI script that sets the
// test's cookies, behind an Ingress for cookieHost on websecure.
func deployCookieApp(ctx context.Context, t *testing.T, kube kubernetes.Interface, dyn dynamic.Interface) {
	t.Helper()
	if _, err := kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cookieNS}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cgi", Namespace: cookieNS}, Data: map[string]string{"c": cookieCGI}}
	if _, err := kube.CoreV1().ConfigMaps(cookieNS).Create(ctx, cm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	mode := int32(0o755)
	labels := map[string]string{"app": "cookies"}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "cookies", Namespace: cookieNS, Labels: labels},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:         "httpd",
				Image:        "docker.io/library/busybox:1.37",
				Command:      []string{"httpd", "-f", "-p", "8080", "-h", "/www"},
				Ports:        []corev1.ContainerPort{{ContainerPort: 8080}},
				VolumeMounts: []corev1.VolumeMount{{Name: "cgi", MountPath: "/www/cgi-bin"}},
			}},
			Volumes: []corev1.Volume{{Name: "cgi", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "cgi"}, DefaultMode: &mode,
			}}}},
		},
	}
	if _, err := kube.CoreV1().Pods(cookieNS).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "cookies", Namespace: cookieNS},
		Spec:       corev1.ServiceSpec{Selector: labels, Ports: []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8080)}}},
	}
	if _, err := kube.CoreV1().Services(cookieNS).Create(ctx, svc, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	ing := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "networking.k8s.io/v1",
		"kind":       "Ingress",
		"metadata": map[string]any{"name": "cookies", "namespace": cookieNS, "annotations": map[string]any{
			"traefik.ingress.kubernetes.io/router.entrypoints": "websecure",
			"traefik.ingress.kubernetes.io/router.tls":         "true",
		}},
		"spec": map[string]any{"rules": []any{map[string]any{
			"host": cookieHost,
			"http": map[string]any{"paths": []any{map[string]any{
				"path": "/", "pathType": "Prefix",
				"backend": map[string]any{"service": map[string]any{"name": "cookies", "port": map[string]any{"number": int64(80)}}},
			}}},
		}}},
	}}
	gvr := schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}
	if _, err := dyn.Resource(gvr).Namespace(cookieNS).Create(ctx, ing, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}
