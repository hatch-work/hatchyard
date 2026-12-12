package hyprobe

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"testing"
)

func testEnv(t *testing.T, h http.HandlerFunc) (Env, int) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	env := DefaultEnv()
	env.OwnAddr = func() (netip.Addr, error) { return netip.MustParseAddr("127.0.0.1"), nil }
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	return env, port
}

func runProbe(env Env, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := Main(args, env, &out, &errb)
	return code, out.String(), errb.String()
}

func TestHTTP(t *testing.T) {
	var host string
	env, port := testEnv(t, func(w http.ResponseWriter, r *http.Request) {
		host = r.Host
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusOK)
		case "/moved":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	p := strconv.Itoa(port)
	if code, _, e := runProbe(env, "http", p, "/ok", "uptime-kuma"); code != 0 || host != "uptime-kuma" {
		t.Errorf("ok: %d %q host %q", code, e, host)
	}
	if code, _, _ := runProbe(env, "http", p, "/moved", "app"); code != 0 {
		t.Error("a redirect is healthy, as on Kubernetes")
	}
	if code, _, e := runProbe(env, "http", p, "/down", "app"); code != 1 || !strings.Contains(e, "503") {
		t.Errorf("down: %d %q", code, e)
	}
}

func TestTCP(t *testing.T) {
	env, port := testEnv(t, func(http.ResponseWriter, *http.Request) {})
	if code, _, e := runProbe(env, "tcp", strconv.Itoa(port)); code != 0 {
		t.Errorf("tcp: %q", e)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().(*net.TCPAddr).Port
	l.Close()
	if code, _, _ := runProbe(env, "tcp", strconv.Itoa(closed)); code != 1 {
		t.Error("a closed port passed")
	}
}

func TestRequest(t *testing.T) {
	env, port := testEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	base := "http://127.0.0.1:" + strconv.Itoa(port)
	code, out, e := runProbe(env, "request", base+"/api?x=1")
	if code != 0 || out != "200 OK\n{\"ok\":true}" {
		t.Errorf("request: %d %q %q", code, out, e)
	}
	if code, out, _ := runProbe(env, "request", base+"/missing"); code != 1 || !strings.HasPrefix(out, "404 ") {
		t.Errorf("missing: %d %q", code, out)
	}
}

// TestCall: the request comes as JSON on stdin with its method, headers
// and body; any answer, 409 too, comes back as JSON with exit 0.
func TestCall(t *testing.T) {
	var got struct{ method, host, ct, body string }
	env, port := testEnv(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.method, got.host, got.ct, got.body = r.Method, r.Host, r.Header.Get("Content-Type"), string(b)
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"exists"}`))
	})
	base := "http://127.0.0.1:" + strconv.Itoa(port)
	env.Stdin = strings.NewReader(`{"method":"POST","headers":{"Content-Type":"application/json","Host":"app.example.com"},"body":"eyJ1IjoiYSJ9"}`)
	code, out, e := runProbe(env, "call", base+"/api/setup")
	if code != 0 {
		t.Fatalf("call: %d %q", code, e)
	}
	var a Answer
	if err := json.Unmarshal([]byte(out), &a); err != nil || a.Status != 409 || string(a.Body) != `{"error":"exists"}` {
		t.Errorf("answer %q %v", out, err)
	}
	if got.method != "POST" || got.host != "app.example.com" || got.ct != "application/json" || got.body != `{"u":"a"}` {
		t.Errorf("request %+v", got)
	}
	for _, in := range []string{``, `{"method":"CONNECT"}`, `{"method":"GET","headers":{"X\r\nY":"1"}}`, `{"method":"GET","headers":{"X":"1\r\nY: 2"}}`} {
		env.Stdin = strings.NewReader(in)
		if code, _, _ := runProbe(env, "call", base+"/"); code != 1 {
			t.Errorf("%q was sent", in)
		}
	}
	env.Stdin = nil
	if code, _, _ := runProbe(env, "call", base+"/"); code != 1 {
		t.Error("a call with no stdin was sent")
	}
}

func TestArguments(t *testing.T) {
	env, _ := testEnv(t, func(http.ResponseWriter, *http.Request) {})
	for _, args := range [][]string{
		nil,
		{"exec", "sh"},
		{"http", "80", "/"},
		{"http", "080", "/", "app"},
		{"http", "0", "/", "app"},
		{"http", "80", "no-slash", "app"},
		{"http", "80", "/a b", "app"},
		{"http", "80", "/", "Bad Host"},
		{"tcp"},
		{"tcp", "65536"},
		{"request"},
		{"request", "file:///etc/passwd"},
		{"request", "http://user:pw@127.0.0.1/"},
		{"request", "gopher://127.0.0.1/"},
		{"request", "http://127.0.0.1/", "extra"},
	} {
		if code, _, _ := runProbe(env, args...); code != 1 {
			t.Errorf("%q: exit %d", args, code)
		}
	}
}
