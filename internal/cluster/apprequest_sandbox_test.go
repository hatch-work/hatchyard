package cluster

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// sandboxPod is a ready pod of chat in the RuntimeClass gvisor, at ip.
func sandboxPod(name, ip string) *corev1.Pod {
	p := appPod(name, true)
	class := "gvisor"
	p.Spec.RuntimeClassName = &class
	p.Status.PodIP = ip
	return p
}

// podServer is an app on 127.0.0.1 that answers each request with the
// request's Authorization and Cookie headers, and records what it got.
func podServer(t *testing.T) (port int, got chan *http.Request) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	got = make(chan *http.Request, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				req, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return
				}
				body, _ := io.ReadAll(req.Body)
				req.Body = io.NopCloser(strings.NewReader(string(body)))
				got <- req
				answer := `{"auth":"` + req.Header.Get("Authorization") + `","cookie":"` + req.Header.Get("Cookie") + `"}`
				io.WriteString(c, "HTTP/1.1 201 Created\r\nSet-Cookie: s=1; Path=/\r\nLocation: /next\r\nContent-Type: application/json\r\nContent-Length: "+
					strconv.Itoa(len(answer))+"\r\nConnection: close\r\n\r\n"+answer)
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, got
}

// A pod in gVisor is reached at its own address, never by port-forward,
// and the request reaches it as sent: method, path, query, body and every
// header, Authorization and Cookie too (the API server's proxy would drop
// Authorization). Each call is its own connection, so headers one step
// takes from an answer reach the next step only as the step sends them.
func TestAppRequestReachesASandboxedPodAtItsAddress(t *testing.T) {
	port, got := podServer(t)
	k, _ := appKube(chatNS(), appPod("chat-starting", false), sandboxPod("chat-ready", "127.0.0.1"))
	k.podStream = func(context.Context, string, string, int) (io.ReadWriteCloser, error) {
		t.Error("a sandboxed pod was reached by port-forward")
		return nil, errors.New("no port-forward")
	}
	ctx := context.Background()
	ans, err := k.AppRequest(ctx, "app-chat", reqAppID, "chat", port, HTTPCall{
		Method: "POST", Path: "/api/auth/login?x=1", Headers: map[string]string{"Origin": "https://chat.example.com"}, Body: []byte(`{"a":1}`),
	}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if ans.Status != 201 || string(ans.Body) != `{"auth":"","cookie":""}` {
		t.Fatalf("answer %d %s", ans.Status, ans.Body)
	}
	r := <-got
	body, _ := io.ReadAll(r.Body)
	if r.Method != "POST" || r.URL.Path != "/api/auth/login" || r.URL.RawQuery != "x=1" || string(body) != `{"a":1}` ||
		r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Origin") != "https://chat.example.com" ||
		r.Header.Get("User-Agent") != "hatchyard-agent" || r.Host != "chat:"+strconv.Itoa(port) {
		t.Fatalf("first request %s %s host %s %v %s", r.Method, r.URL, r.Host, r.Header, body)
	}

	// The next step sends the session it was given, as a bearer token and
	// as a cookie: both arrive unchanged.
	ans, err = k.AppRequest(ctx, "app-chat", reqAppID, "chat", port, HTTPCall{
		Method: "PATCH", Path: "/api/profile/", Headers: map[string]string{"Authorization": "Bearer tok", "Cookie": "s=1"}, Body: []byte(`{}`),
	}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if string(ans.Body) != `{"auth":"Bearer tok","cookie":"s=1"}` {
		t.Fatalf("second answer %s", ans.Body)
	}
	if r := <-got; r.Method != "PATCH" || r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("Cookie") != "s=1" {
		t.Fatalf("second request %s %v", r.Method, r.Header)
	}
}

// The dialer a test or a remote cluster sets is the one used, with the
// pod's address and port.
func TestAppRequestUsesTheGivenPodDialer(t *testing.T) {
	k, _ := appKube(chatNS(), sandboxPod("chat-ready", "10.42.0.7"))
	var to string
	k.DialPodsWith(func(ctx context.Context, ip string, port int) (io.ReadWriteCloser, error) {
		to = net.JoinHostPort(ip, strconv.Itoa(port))
		near, far := net.Pipe()
		go func() {
			defer far.Close()
			if _, err := http.ReadRequest(bufio.NewReader(far)); err != nil {
				return
			}
			io.WriteString(far, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
		}()
		return near, nil
	})
	ans, err := k.AppRequest(context.Background(), "app-chat", reqAppID, "chat", 3000, HTTPCall{Method: "GET", Path: "/"}, 10)
	if err != nil || ans.Status != 200 || string(ans.Body) != "ok" {
		t.Fatalf("%d %s %v", ans.Status, ans.Body, err)
	}
	if to != "10.42.0.7:3000" {
		t.Fatalf("dialed %s", to)
	}
}

// When the pod cannot be reached the error says why in plain words, names
// the app and its pod, and never holds the pod's address.
func TestAppRequestToASandboxedPodFailsInPlainWords(t *testing.T) {
	ctx := context.Background()
	call := HTTPCall{Method: "GET", Path: "/"}
	addrErr := func(inner error) error {
		return &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP("10.42.0.7"), Port: 3000}, Err: &net.AddrError{Err: inner.Error(), Addr: "10.42.0.7"}}
	}
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"refused", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, "nothing in it takes connections on port 3000"},
		{"no route", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.EHOSTUNREACH}, "has to run on the server the app runs on"},
		{"timeout", context.DeadlineExceeded, "did not take the connection within"},
		{"other", addrErr(errors.New("dial tcp 10.42.0.7:3000: something odd")), "the connection to port 3000 in it failed"},
	} {
		k, _ := appKube(chatNS(), sandboxPod("chat-ready", "10.42.0.7"))
		k.DialPodsWith(func(context.Context, string, int) (io.ReadWriteCloser, error) { return nil, c.err })
		_, err := k.AppRequest(ctx, "app-chat", reqAppID, "chat", 3000, call, 10)
		if err == nil {
			t.Fatalf("%s: no error", c.name)
		}
		msg := err.Error()
		if !strings.HasPrefix(msg, "could not reach chat's pod chat-ready: ") || !strings.Contains(msg, c.want) || strings.Contains(msg, "10.42") {
			t.Errorf("%s: %q", c.name, msg)
		}
	}

	// A real refusal, from a port nothing listens on.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	k, _ := appKube(chatNS(), sandboxPod("chat-ready", "127.0.0.1"))
	_, err = k.AppRequest(ctx, "app-chat", reqAppID, "chat", port, call, 10)
	if err == nil || !strings.HasPrefix(err.Error(), "could not reach chat's pod chat-ready: ") || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("closed port: %v", err)
	}

	// A pod without an address yet.
	k, _ = appKube(chatNS(), sandboxPod("chat-ready", ""))
	if _, err := k.AppRequest(ctx, "app-chat", reqAppID, "chat", 3000, call, 10); err == nil || !strings.Contains(err.Error(), "no address on the cluster's network yet") {
		t.Fatalf("no address: %v", err)
	}
}
