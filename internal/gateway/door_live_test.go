//go:build live

package gateway

// TestLiveDoor runs the front door of private apps through k3s's own
// Traefik, at the k3s release k3d starts: the strip plugin installed as
// hatchyard up installs it, a private app's Ingress rendered by the
// engine's seam (generate.Reach), the door Ingress (tools/kube), and this
// gateway with a fake console, on the host, as the cluster's
// hatchyard/hatchyard Service. It checks what the unit tests cannot: that
// Traefik calls the check, passes the person on, strips forged headers
// and the door's cookie, and what it does with paths like .., // and
// %2e%2e before the door matches them.
//
// Run it on a throwaway Linux machine with docker and k3d, as root (the
// gateway listens on port 80 of the cluster's Docker network):
//
//	HATCHYARD_DOOR_TRAEFIK=/tmp/traefik.yaml go test -tags live -run TestLiveDoorTraefikObjects ./internal/cluster/
//	HATCHYARD_DOOR_INGRESS=/tmp/door.json go test -tags live -run TestLiveDoorIngress ./internal/tools/kube/
//	HATCHYARD_DOOR_TRAEFIK=/tmp/traefik.yaml HATCHYARD_DOOR_INGRESS=/tmp/door.json \
//	  go test -tags live -run TestLiveDoor -v ./internal/gateway/
//
// The first two write what hatchyard up applies for Traefik and the
// gateway's door Ingress (this package cannot import either); this test
// applies them.

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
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

	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

const (
	liveDoorCluster = "hy-door"
	liveDoorPort    = "18443"
)

func liveRun(ctx context.Context, t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out)
}

// liveReq sends one request through Traefik exactly as written: the path
// is not cleaned on the way, so .., // and %2e%2e reach Traefik as sent. A
// connection Traefik drops (while it starts) is status 0.
func liveReq(t *testing.T, host, method, path string, hdr map[string]string) (int, http.Header, string) {
	t.Helper()
	c, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", "127.0.0.1:"+liveDoorPort, &tls.Config{ServerName: host, InsecureSkipVerify: true})
	if err != nil {
		return 0, http.Header{}, err.Error()
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(20 * time.Second))
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n", method, path, host)
	for k, v := range hdr {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	b.WriteString("\r\n")
	if _, err := io.WriteString(c, b.String()); err != nil {
		return 0, http.Header{}, err.Error()
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return 0, http.Header{}, err.Error()
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	return resp.StatusCode, resp.Header, string(body)
}

func TestLiveDoor(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Fatalf("The live test runs on Linux only. This machine runs %s.", runtime.GOOS)
	}
	for _, tool := range []string{"docker", "k3d", "kubectl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("The live test needs %s on the PATH.", tool)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	work := t.TempDir()
	kubeconfig := filepath.Join(work, "kubeconfig")
	_ = exec.Command("k3d", "cluster", "delete", liveDoorCluster).Run()
	t.Cleanup(func() { _ = exec.Command("k3d", "cluster", "delete", liveDoorCluster).Run() })
	liveRun(ctx, t, "k3d", "cluster", "create", liveDoorCluster, "--port", "127.0.0.1:"+liveDoorPort+":443@loadbalancer", "--wait")
	if err := os.WriteFile(kubeconfig, []byte(liveRun(ctx, t, "k3d", "kubeconfig", "get", liveDoorCluster)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			for _, args := range [][]string{
				{"get", "pods,svc,ingress,middlewares", "-A", "-o", "wide"},
				{"-n", "kube-system", "logs", "deployment/traefik", "--tail", "200"},
			} {
				out, _ := exec.Command("kubectl", append([]string{"--kubeconfig", kubeconfig}, args...)...).CombinedOutput()
				t.Logf("kubectl %s:\n%s", strings.Join(args, " "), out)
			}
		}
	})
	rest, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	kc := kubernetes.NewForConfigOrDie(rest)
	dyn := dynamic.NewForConfigOrDie(rest)
	// What hatchyard up does: the strip plugin, then Traefik's settings.
	// Traefik's kinds come a little after the cluster answers.
	traefikYAML := os.Getenv("HATCHYARD_DOOR_TRAEFIK")
	if traefikYAML == "" {
		t.Fatal("set HATCHYARD_DOOR_TRAEFIK (see the top of this file)")
	}
	for i := 0; ; i++ {
		out, err := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfig, "apply", "-f", traefikYAML).CombinedOutput()
		if err == nil {
			t.Logf("Traefik settings: %s", out)
			break
		}
		if i > 60 {
			t.Fatalf("could not apply Traefik's settings: %v\n%s", err, out)
		}
		time.Sleep(3 * time.Second)
	}

	// The gateway, with its fake console, on the cluster network's
	// gateway address, port 80: the Service hatchyard/hatchyard points
	// there.
	h := newDoorHarness(t)
	bridge := strings.TrimSpace(liveRun(ctx, t, "docker", "network", "inspect", "k3d-"+liveDoorCluster, "-f", "{{(index .IPAM.Config 0).Gateway}}"))
	ln, err := net.Listen("tcp", net.JoinHostPort(bridge, "80"))
	if err != nil {
		t.Fatalf("listen on the cluster network: %v", err)
	}
	srv := &http.Server{Handler: h.g.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	status := h.createApp(t, "status", "uptime-kuma")
	h.report(t, status, "running", "status.example.com")
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+status, map[string]any{"access": "members"}); code != http.StatusOK {
		t.Fatalf("status private: %d %s", code, raw)
	}
	h.settle(t)
	pub := h.createApp(t, "site", "uptime-kuma")
	h.report(t, pub, "running", "site.example.com")
	h.settle(t)

	// The cluster side.
	gvrIng := schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}
	gvrMW := schema.GroupVersionResource{Group: "traefik.io", Version: "v1alpha1", Resource: "middlewares"}
	mkNS := func(ns string) {
		if _, err := kc.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	mkNS("hatchyard")
	if _, err := kc.CoreV1().Services("hatchyard").Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "hatchyard"},
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromInt32(80)}}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := kc.CoreV1().Endpoints("hatchyard").Create(ctx, &corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Name: "hatchyard"},
		Subsets: []corev1.EndpointSubset{{Addresses: []corev1.EndpointAddress{{IP: bridge}}, Ports: []corev1.EndpointPort{{Name: "http", Port: 80}}}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	door, err := os.ReadFile(os.Getenv("HATCHYARD_DOOR_INGRESS"))
	if err != nil {
		t.Fatalf("the door Ingress (see the top of this file): %v", err)
	}
	var doorObj map[string]any
	_ = json.Unmarshal(door, &doorObj)
	if _, err := dyn.Resource(gvrIng).Namespace("hatchyard").Create(ctx, &unstructured.Unstructured{Object: doorObj}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	deployApp := func(ns, host, access string) {
		mkNS(ns)
		labels := map[string]string{"app": "whoami"}
		if _, err := kc.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "whoami", Labels: labels},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "whoami", Image: "docker.io/traefik/whoami:v1.10",
				Args: []string{"--port", "8080"}, Ports: []corev1.ContainerPort{{ContainerPort: 8080}}}}}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := kc.CoreV1().Services(ns).Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "whoami"},
			Spec: corev1.ServiceSpec{Selector: labels, Ports: []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8080)}}}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		ing := generate.Object{Object: map[string]any{
			"apiVersion": "networking.k8s.io/v1", "kind": "Ingress",
			"metadata": map[string]any{"name": "whoami", "namespace": ns, "annotations": map[string]any{
				"traefik.ingress.kubernetes.io/router.entrypoints": "websecure",
				"traefik.ingress.kubernetes.io/router.tls":         "true",
			}},
			"spec": map[string]any{"rules": []any{map[string]any{"host": host, "http": map[string]any{"paths": []any{map[string]any{
				"path": "/", "pathType": "Prefix",
				"backend": map[string]any{"service": map[string]any{"name": "whoami", "port": map[string]any{"number": int64(80)}}},
			}}}}}},
		}}
		sets, err := generate.Reach(ns, strings.TrimPrefix(ns, "app-"), model.AllowAnyone, nil, access, generate.Tunnel{}, [][]generate.Object{{ing}})
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range sets[0] {
			gvr := gvrIng
			if o.GetKind() == "Middleware" {
				gvr = gvrMW
			}
			u := &unstructured.Unstructured{Object: o.Object}
			if _, err := dyn.Resource(gvr).Namespace(ns).Create(ctx, u, metav1.CreateOptions{}); err != nil {
				t.Fatalf("%s %s: %v", o.GetKind(), o.GetName(), err)
			}
		}
	}
	deployApp("app-chat", "chat.example.com", model.AccessMembers)
	deployApp("app-status", "status.example.com", model.AccessMembers)
	deployApp("app-site", "site.example.com", model.AccessAnyone)

	html := map[string]string{"Accept": "text/html"}
	wait := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Minute)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(3 * time.Second)
		}
	}
	wait("the public app to answer with the strip on", func() bool {
		code, _, body := liveReq(t, "site.example.com", "GET", "/", map[string]string{"X-Hatchyard-Probe": "1"})
		return code == 200 && strings.Contains(body, "Hostname:") && !strings.Contains(body, "X-Hatchyard-Probe")
	})

	// 1. Forged headers never reach an app open to anyone.
	_, _, body := liveReq(t, "site.example.com", "GET", "/", map[string]string{"X-Hatchyard-User": "ceo@example.com", "x-hatchyard-role": "admin", "X-Hatchyard-Passive": "1"})
	if strings.Contains(strings.ToLower(body), "x-hatchyard-user") || strings.Contains(strings.ToLower(body), "x-hatchyard-role") {
		t.Fatalf("a forged header reached the public app:\n%s", body)
	}
	if !strings.Contains(body, "X-Hatchyard-Passive") {
		t.Fatalf("the console's passive marker was stripped:\n%s", body)
	}
	t.Log("live: forged X-Hatchyard-* stripped at the entry point")

	// 2. Signed out: the browser goes to the sign-in, an API call gets 401,
	// and the app is not reached.
	wait("the private app's check", func() bool {
		code, hdr, _ := liveReq(t, "chat.example.com", "GET", "/page?x=1", html)
		return code == 302 && hdr.Get("Location") == "https://chat.example.com/.hatchyard/door/start?to=%2Fpage%3Fx%3D1"
	})
	if code, _, body := liveReq(t, "chat.example.com", "GET", "/api/x", map[string]string{"Accept": "application/json"}); code != 401 || strings.Contains(body, "Hostname:") {
		t.Fatalf("signed out API: %d %s", code, body)
	}
	t.Log("live: signed out gets 302 to the sign-in (browser) or 401")

	// 3. The sign-in round trip through Traefik and the door Ingress.
	signIn := func(g fakeGrant) string {
		t.Helper()
		code, hdr, body := liveReq(t, "chat.example.com", "GET", "/.hatchyard/door/start?to=%2Fpage", html)
		if code != 302 || !strings.HasPrefix(hdr.Get("Location"), h.console.srv.URL+"/oauth/authorize?") {
			t.Fatalf("start through Traefik: %d %q %s", code, hdr.Get("Location"), body)
		}
		resp := &http.Response{Header: hdr}
		var sc string
		for _, c := range resp.Cookies() {
			if c.Name == DoorStateCookie {
				sc = c.Value
			}
		}
		u, _ := http.NewRequest("GET", hdr.Get("Location"), nil)
		q := u.URL.Query()
		g.nonce, g.challenge = q.Get("nonce"), q.Get("code_challenge")
		cd := doorRandom(16)
		h.console.mu.Lock()
		h.console.codes[cd] = g
		h.console.mu.Unlock()
		code, hdr, body = liveReq(t, "chat.example.com", "GET", "/.hatchyard/door/callback?code="+cd+"&state="+q.Get("state")+"&iss="+h.console.srv.URL, map[string]string{"Accept": "text/html", "Cookie": DoorStateCookie + "=" + sc})
		if code != 302 || hdr.Get("Location") != "/page" {
			t.Fatalf("callback through Traefik: %d %q %s", code, hdr.Get("Location"), body)
		}
		resp = &http.Response{Header: hdr}
		for _, c := range resp.Cookies() {
			if c.Name == DoorCookie {
				return c.Value
			}
		}
		t.Fatal("no session cookie")
		return ""
	}
	cookie := signIn(pat)
	code, _, body := liveReq(t, "chat.example.com", "GET", "/page", map[string]string{"Accept": "text/html",
		"Cookie": "app=1; " + DoorCookie + "=" + cookie, "X-Hatchyard-User": "ceo@example.com"})
	if code != 200 || !strings.Contains(body, "X-Hatchyard-User: pat@example.com") || !strings.Contains(body, "X-Hatchyard-Role: developer") {
		t.Fatalf("member: %d\n%s", code, body)
	}
	if strings.Contains(body, "ceo@example.com") || strings.Contains(body, cookie) || strings.Contains(body, "hatchyard-door") {
		t.Fatalf("a forged header or the door's cookie reached the app:\n%s", body)
	}
	if !strings.Contains(body, "app=1") {
		t.Fatalf("the app's own cookie was stripped:\n%s", body)
	}
	t.Log("live: sign-in round trip; member 200 with X-Hatchyard-User from the door only; the door's cookie stripped, the app's kept")

	// 4. Only some people: a member not listed gets 403.
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"member_scope": "listed", "members": []int64{5}}); code != http.StatusOK {
		t.Fatalf("members: %d %s", code, raw)
	}
	other := signIn(fakeGrant{sub: "9", team: doorTestTeam, role: "developer", email: "sam@example.com"})
	if code, _, body := liveReq(t, "chat.example.com", "GET", "/", map[string]string{"Accept": "text/html", "Cookie": DoorCookie + "=" + other}); code != 403 || strings.Contains(body, "Hostname:") {
		t.Fatalf("not listed: %d %s", code, body)
	}
	if code, _, _ := liveReq(t, "chat.example.com", "GET", "/", map[string]string{"Cookie": DoorCookie + "=" + cookie}); code != 200 {
		t.Fatalf("listed: %d", code)
	}
	t.Log("live: listed member 200, team member not listed 403")

	// 5. A revoked refresh locks out at the next check.
	h.console.mu.Lock()
	h.console.revoked["5"] = true
	h.console.mu.Unlock()
	h.clock.add(11 * time.Minute)
	if code, hdr, _ := liveReq(t, "chat.example.com", "GET", "/", map[string]string{"Accept": "text/html", "Cookie": DoorCookie + "=" + cookie}); code != 302 || !strings.Contains(hdr.Get("Location"), "/.hatchyard/door/start") {
		t.Fatalf("revoked: %d %q", code, hdr.Get("Location"))
	}
	t.Log("live: revoked refresh locks out")

	// 6. Open paths, and what Traefik passes for .., // and %2e%2e.
	for _, c := range []struct {
		path string
		open bool
	}{
		{"/api/badge/1/status", true},
		{"/status/main", true},
		{"/dashboard", false},
		{"/api/badge/../../dashboard", false},
		{"/api/badge/%2e%2e/%2e%2e/dashboard", false},
		{"/api/badge/%2E%2E%2Fdashboard", false},
		{"/api/badge/..%2f..%2fdashboard", false},
		{"//api/badge/x", false},
		{"/api//badge/x", false},
		{"/api/badge/x;/../../dashboard", false},
		{"/api/badge/%5c..%5cdashboard", false},
		{"/status/./../settings", false},
	} {
		code, _, body := liveReq(t, "status.example.com", "GET", c.path, html)
		reached := code == 200 && strings.Contains(body, "Hostname:")
		line := ""
		if reached {
			for _, l := range strings.Split(body, "\n") {
				if strings.HasPrefix(l, "GET ") {
					line = strings.TrimSpace(l)
				}
			}
		}
		t.Logf("live path %-40s -> %d (app saw %q)", c.path, code, line)
		if reached != c.open {
			t.Errorf("%s: reached the app %v, want %v (%d)", c.path, reached, c.open, code)
		}
	}
}
