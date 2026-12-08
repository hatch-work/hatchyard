package ports

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// echoServer answers each line with prefix+line, on 127.0.0.1.
func echoServer(t *testing.T, prefix string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return
					}
					fmt.Fprint(c, prefix+line)
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// freePort is a port on 127.0.0.1 nothing listens on just now.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// testForwarder is a forwarder on 127.0.0.1 whose cluster names go to the
// addresses in routes.
func testForwarder(t *testing.T, routes map[string]string) (*Forwarder, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ports")
	f := &Forwarder{
		Bind:      netip.MustParseAddr("127.0.0.1"),
		TablePath: path,
		Log:       func(s string) { t.Log(s) },
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			// Cluster names are dialed absolute, with a trailing dot.
			host, port, _ := net.SplitHostPort(addr)
			if !strings.HasSuffix(host, ".") {
				return nil, fmt.Errorf("%s was not dialed with a trailing dot", addr)
			}
			to, ok := routes[net.JoinHostPort(strings.TrimSuffix(host, "."), port)]
			if !ok {
				return nil, fmt.Errorf("no route to %s", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, to)
		},
	}
	t.Cleanup(f.Close)
	return f, path
}

func writeTable(t *testing.T, path string, entries ...Entry) {
	t.Helper()
	if err := os.WriteFile(path, []byte(Render(entries)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func roundTrip(t *testing.T, port int, msg string) string {
	t.Helper()
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 2*time.Second)
	if err != nil {
		t.Fatalf("port %d: %v", port, err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprint(c, msg+"\n")
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		t.Fatalf("port %d: %v", port, err)
	}
	return strings.TrimSpace(line)
}

func refused(port int) bool {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
	if err != nil {
		return true
	}
	c.Close()
	return false
}

func TestForwarderFollowsTheTable(t *testing.T) {
	a, b := echoServer(t, "a:"), echoServer(t, "b:")
	f, path := testForwarder(t, map[string]string{
		"one.app-x.svc.cluster.local:80": a,
		"two.app-x.svc.cluster.local:80": b,
	})
	p1, p2 := freePort(t), freePort(t)
	writeTable(t, path, Entry{Port: p1, Target: "one.app-x.svc.cluster.local:80", Owner: "app/x/one"})
	f.Reload()
	if got := roundTrip(t, p1, "hi"); got != "a:hi" {
		t.Fatalf("got %q", got)
	}
	// Every listener is on 127.0.0.1 only.
	if addr := f.Addr(p1).(*net.TCPAddr); !addr.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatalf("bound %v", addr)
	}

	// Retarget p1, open p2.
	writeTable(t, path,
		Entry{Port: p1, Target: "two.app-x.svc.cluster.local:80", Owner: "app/x/one"},
		Entry{Port: p2, Target: "one.app-x.svc.cluster.local:80", Owner: "app/x/two"})
	f.Reload()
	if got := roundTrip(t, p1, "hi"); got != "b:hi" {
		t.Fatalf("after retarget: %q", got)
	}
	if got := roundTrip(t, p2, "yo"); got != "a:yo" {
		t.Fatalf("new port: %q", got)
	}

	// A broken table changes nothing.
	if err := os.WriteFile(path, []byte("80 nope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.Reload()
	if got := f.Ports(); len(got) != 2 {
		t.Fatalf("a broken table changed the ports: %v", got)
	}

	// Removing a line closes its port.
	writeTable(t, path, Entry{Port: p2, Target: "one.app-x.svc.cluster.local:80", Owner: "app/x/two"})
	f.Reload()
	if !refused(p1) {
		t.Fatalf("port %d still open after its line was removed", p1)
	}
	if got := roundTrip(t, p2, "yo"); got != "a:yo" {
		t.Fatalf("kept port: %q", got)
	}
}

func TestForwarderRefusesEveryAddress(t *testing.T) {
	for _, bind := range []string{"0.0.0.0", "::"} {
		f := &Forwarder{Bind: netip.MustParseAddr(bind), TablePath: filepath.Join(t.TempDir(), "ports")}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := f.Run(ctx)
		if err == nil || !strings.Contains(err.Error(), "every address") {
			t.Fatalf("%s: %v", bind, err)
		}
	}
}

func TestForwarderRunStopsAndCloses(t *testing.T) {
	a := echoServer(t, "a:")
	f, path := testForwarder(t, map[string]string{"one.app-x.svc.cluster.local:80": a})
	f.Poll = 20 * time.Millisecond
	p := freePort(t)
	writeTable(t, path, Entry{Port: p, Target: "one.app-x.svc.cluster.local:80", Owner: "app/x/one"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(f.Ports()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := roundTrip(t, p, "x"); got != "a:x" {
		t.Fatalf("got %q", got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !refused(p) {
		t.Fatal("the port is still open after Run returned")
	}
}

func TestForwarderSendsTheClientAddress(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	pl := NewProxyListener(ln, ProxyOptions{HeaderTimeout: 2 * time.Second})
	defer pl.Close()
	got := make(chan string, 1)
	go func() {
		c, err := pl.Accept()
		if err != nil {
			got <- err.Error()
			return
		}
		defer c.Close()
		line, _ := bufio.NewReader(c).ReadString('\n')
		fmt.Fprintf(c, "%s %s", c.RemoteAddr(), line)
		got <- "ok"
	}()
	f, path := testForwarder(t, map[string]string{"hatchyard.hatchyard.svc.cluster.local:8081": ln.Addr().String()})
	p := freePort(t)
	writeTable(t, path, Entry{Port: p, Target: "hatchyard.hatchyard.svc.cluster.local:8081", Owner: OwnerSetup, Proxy: true})
	f.Reload()
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprint(c, "hello\n")
	answer, _ := bufio.NewReader(c).ReadString('\n')
	if want := c.LocalAddr().String() + " hello"; strings.TrimSpace(answer) != want {
		t.Fatalf("the Service saw %q, want %q", answer, want)
	}
	if s := <-got; s != "ok" {
		t.Fatal(s)
	}
}

func TestProxyListenerDropsConnectionsWithoutTheLine(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	reasons := make(chan error, 4)
	pl := NewProxyListener(ln, ProxyOptions{HeaderTimeout: 300 * time.Millisecond, OnRefused: func(err error) { reasons <- err }})
	defer pl.Close()
	for _, first := range []string{"GET / HTTP/1.1\r\n", "PROXY UNKNOWN\r\n", "PROXY TCP4 1.2.3 192.0.2.2 1 2\r\n", ""} {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(c, first)
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.ReadAll(c); err != nil {
			t.Fatalf("%q: the connection was not closed: %v", first, err)
		}
		c.Close()
		select {
		case <-reasons:
		case <-time.After(3 * time.Second):
			t.Fatalf("%q: no refusal", first)
		}
	}
}

func TestParseProxyLine(t *testing.T) {
	a, err := parseProxyLine("PROXY TCP6 2001:db8::1 2001:db8::2 4000 8081\r\n")
	if err != nil || a.String() != "[2001:db8::1]:4000" {
		t.Fatalf("%v %v", a, err)
	}
	for _, bad := range []string{
		"PROXY TCP4 2001:db8::1 192.0.2.2 1 2\r\n",
		"PROXY TCP4 192.0.2.1 192.0.2.2 01 2\r\n",
		"PROXY TCP4 192.0.2.1 192.0.2.2 1 70000\r\n",
		"PROXY TCP4 192.0.2.1 192.0.2.2 1\r\n",
	} {
		if _, err := parseProxyLine(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	src := &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 5000}
	dst := &net.TCPAddr{IP: net.ParseIP("192.0.2.2"), Port: 8081}
	if h := ProxyHeader(src, dst); h != "PROXY TCP4 192.0.2.1 192.0.2.2 5000 8081\r\n" {
		t.Fatalf("%q", h)
	}
}
