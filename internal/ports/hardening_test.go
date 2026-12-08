package ports

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// Only the peers AllowPeer accepts may send a PROXY line: any other is
// closed before its line is read, so a pod cannot claim to be a client.
func TestProxyListenerRefusesPeersThatAreNotTheForwarder(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	reasons := make(chan error, 1)
	pl := NewProxyListener(ln, ProxyOptions{
		HeaderTimeout: 2 * time.Second,
		AllowPeer:     func(ip net.IP) bool { return ip.Equal(net.ParseIP("192.0.2.1")) },
		OnRefused:     func(err error) { reasons <- err },
	})
	defer pl.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := pl.Accept(); err == nil {
			accepted <- c
		}
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprint(c, "PROXY TCP4 127.0.0.1 127.0.0.1 40000 8081\r\nGET / HTTP/1.1\r\n\r\n")
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	// Closed either cleanly or with a reset (Windows resets a socket closed
	// with unread data); only a timeout means it was left open.
	if _, err := io.ReadAll(c); err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatalf("the connection was not closed: %v", err)
		}
	}
	select {
	case err := <-reasons:
		if !strings.Contains(err.Error(), "only the port forwarder") {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no refusal")
	}
	select {
	case <-accepted:
		t.Fatal("a peer that is not the forwarder was accepted")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestForwarderLimitsEachSource(t *testing.T) {
	f := &Forwarder{MaxPerSource: 2}
	a, b := net.ParseIP("198.51.100.7"), net.ParseIP("198.51.100.8")
	for i := 0; i < 2; i++ {
		if !f.takeSource(a) {
			t.Fatalf("connection %d was held back", i+1)
		}
	}
	if f.takeSource(a) {
		t.Fatal("the third connection from one address was let in")
	}
	if !f.takeSource(b) {
		t.Fatal("another address was held back")
	}
	f.dropSource(a)
	if !f.takeSource(a) {
		t.Fatal("a freed slot was not given back")
	}
	for range 10 {
		if !f.takeSource(net.ParseIP("127.0.0.1")) {
			t.Fatal("the server itself was limited")
		}
	}
	d := &Forwarder{}
	for i := 0; i < DefaultMaxPerSource; i++ {
		if !d.takeSource(a) {
			t.Fatalf("connection %d refused under the default", i+1)
		}
	}
	if d.takeSource(a) {
		t.Fatal("the default per-source limit does not hold")
	}
}

func TestAcceptBackoff(t *testing.T) {
	var d time.Duration
	for range 20 {
		d = acceptBackoff(d)
	}
	if d != time.Second || acceptBackoff(0) != 5*time.Millisecond {
		t.Fatal(d)
	}
}

func TestTargetsStayOutOfReservedNamespaces(t *testing.T) {
	for _, bad := range []string{
		"8080 kubernetes.default.svc.cluster.local:443 x",
		"8080 kube-dns.kube-system.svc.cluster.local:53 x",
		"8080 restic.hatchyard-backups.svc.cluster.local:80 x",
		"8080 ports.hatchyard-ports.svc.cluster.local:80 x",
		"8080 other.hatchyard.svc.cluster.local:80 x",
		"8080 hatchyard.hatchyard.svc.cluster.local:9090 x",
	} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, err := Parse("8080 hatchyard.hatchyard.svc.cluster.local:80 gateway\n9000 web.app-blog.svc.cluster.local:80 app/x/http"); err != nil {
		t.Fatal(err)
	}
	if got := DialAddress("web.app-blog.svc.cluster.local:80"); got != "web.app-blog.svc.cluster.local.:80" {
		t.Fatal(got)
	}
}
