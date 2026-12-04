package cluster

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const reqAppID = "0123456789abcdef0123456789abcdef"

func appPod(name string, ready bool) *corev1.Pod {
	st := corev1.ConditionFalse
	if ready {
		st = corev1.ConditionTrue
	}
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "app-chat", Labels: map[string]string{AppLabel: "chat"}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: st}}}}
}

func chatNS() *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-chat", Labels: map[string]string{ManagedByLabel: "hatchyard", AppIDLabel: reqAppID}}}
}

// fakeApp answers one HTTP request on the far end of a pipe and records it.
func fakeApp(t *testing.T, k *Kube, status int, answer string) *http.Request {
	t.Helper()
	got := &http.Request{}
	k.podStream = func(ctx context.Context, ns, pod string, port int) (io.ReadWriteCloser, error) {
		if ns != "app-chat" || pod != "chat-ready" || port != 8080 {
			t.Errorf("stream to %s/%s:%d", ns, pod, port)
		}
		near, far := net.Pipe()
		go func() {
			defer far.Close()
			req, err := http.ReadRequest(bufio.NewReader(far))
			if err != nil {
				t.Error(err)
				return
			}
			body, _ := io.ReadAll(req.Body)
			*got = *req
			got.Body = io.NopCloser(strings.NewReader(string(body)))
			io.WriteString(far, "HTTP/1.1 "+strconv.Itoa(status)+" X\r\nContent-Type: application/json\r\nContent-Length: "+strconv.Itoa(len(answer))+"\r\n\r\n"+answer)
		}()
		return near, nil
	}
	return got
}

func TestAppRequestGoesToAReadyPodWithItsHeaders(t *testing.T) {
	k, _ := appKube(chatNS(), appPod("chat-starting", false), appPod("chat-ready", true))
	got := fakeApp(t, k, 200, `{"token":"t"}`)
	ans, err := k.AppRequest(context.Background(), "app-chat", reqAppID, "chat", 8080, HTTPCall{
		Method: "POST", Path: "/api/v1/auths/api_key?x=1", Headers: map[string]string{"Authorization": "Bearer jwt"}, Body: []byte(`{"a":1}`),
	}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if ans.Status != 200 || string(ans.Body) != `{"token":"t"}` {
		t.Fatalf("answer %d %s", ans.Status, ans.Body)
	}
	body, _ := io.ReadAll(got.Body)
	if got.Method != "POST" || got.URL.Path != "/api/v1/auths/api_key" || got.URL.RawQuery != "x=1" ||
		got.Header.Get("Authorization") != "Bearer jwt" || got.Header.Get("Content-Type") != "application/json" || string(body) != `{"a":1}` {
		t.Fatalf("request %s %s %v %s", got.Method, got.URL, got.Header, body)
	}
}

func TestAppRequestCapsTheAnswer(t *testing.T) {
	k, _ := appKube(chatNS(), appPod("chat-ready", true))
	fakeApp(t, k, 500, strings.Repeat("x", 100))
	ans, err := k.AppRequest(context.Background(), "app-chat", reqAppID, "chat", 8080, HTTPCall{Method: "GET", Path: "/"}, 10)
	if err != nil || ans.Status != 500 || len(ans.Body) != 10 {
		t.Fatalf("%d %d %v", ans.Status, len(ans.Body), err)
	}
}

func TestAppRequestRefuses(t *testing.T) {
	ctx := context.Background()
	call := HTTPCall{Method: "GET", Path: "/"}
	// Not this app's namespace.
	other := chatNS()
	other.Labels[AppIDLabel] = "ffffffffffffffffffffffffffffffff"
	k, _ := appKube(other, appPod("chat-ready", true))
	if _, err := k.AppRequest(ctx, "app-chat", reqAppID, "chat", 8080, call, 10); err == nil || !strings.Contains(err.Error(), "not this app's") {
		t.Fatalf("other app: %v", err)
	}
	// A system namespace.
	if _, err := k.AppRequest(ctx, "kube-system", reqAppID, "chat", 8080, call, 10); err == nil {
		t.Fatal("kube-system")
	}
	// No ready pod.
	k, _ = appKube(chatNS(), appPod("chat-starting", false))
	if _, err := k.AppRequest(ctx, "app-chat", reqAppID, "chat", 8080, call, 10); err == nil || !strings.Contains(err.Error(), "no ready pod") {
		t.Fatalf("no ready pod: %v", err)
	}
	// A path that would go elsewhere.
	k, _ = appKube(chatNS(), appPod("chat-ready", true))
	for _, p := range []string{"//evil.example.com/", "relative", "/a b"} {
		if _, err := k.AppRequest(ctx, "app-chat", reqAppID, "chat", 8080, HTTPCall{Method: "GET", Path: p}, 10); err == nil {
			t.Fatalf("path %q", p)
		}
	}
}
