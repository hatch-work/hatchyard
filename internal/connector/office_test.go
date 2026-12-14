package connector

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/tunnel"
)

// echoSystem stands in for an office system: it answers each line with
// "echo: <line>".
func echoSystem(t *testing.T) string {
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
				line, err := bufio.NewReader(c).ReadString('\n')
				if err == nil {
					fmt.Fprintf(c, "echo: %s", line)
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func talk(t *testing.T, c net.Conn) (string, error) {
	t.Helper()
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, "hello\n"); err != nil {
		return "", err
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	return strings.TrimSpace(line), err
}

func dialOffice(r *rig, key tunnel.PublicKey, target string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return r.srv.DialOffice(ctx, workspace, key, target)
}

// inTeamA is the fake pod check: every caller in these tests belongs to
// team-a.
func inTeamA(_ netip.AddrPort, ws string) bool { return ws == workspace }

func TestOfficeSystemEndToEnd(t *testing.T) {
	sys := echoSystem(t)
	r := newRig(t, rigOpts{mode: ModeUDP, allow: []string{sys}, sourceAllowed: inTeamA})
	waitTransport(t, r, tunnel.TransportUDP)

	c, err := dialOffice(r, r.connKey.Public(), sys)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := talk(t, c); err != nil || got != "echo: hello" {
		t.Fatalf("direct: %q %v", got, err)
	}

	// Through a local listener, as an app in the workspace would.
	addr, err := r.srv.ListenOffice(workspace, sys, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	lc, err := net.Dial("tcp", addr.String())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := talk(t, lc); err != nil || got != "echo: hello" {
		t.Fatalf("listener: %q %v", got, err)
	}

	got, err := r.srv.OfficeTargets(context.Background(), r.connKey.Public())
	if err != nil || len(got) != 1 || got[0] != sys {
		t.Fatalf("targets %v %v", got, err)
	}
}

func TestOfficeRefusesTargetsNotOnTheList(t *testing.T) {
	sys := echoSystem(t)
	r := newRig(t, rigOpts{mode: ModeUDP, allow: []string{sys}})
	waitTransport(t, r, tunnel.TransportUDP)
	other := echoSystem(t) // a real, reachable system, just not listed
	if c, err := dialOffice(r, r.connKey.Public(), other); err == nil {
		c.Close()
		t.Fatal("the connector reached a system not on its list")
	} else if !strings.Contains(err.Error(), "does not allow") {
		t.Fatalf("error %v", err)
	}
	waitFor(t, "the refusal in the log", 5*time.Second, func() bool {
		return strings.Contains(r.logs.String(), "not on this connector's list")
	})
	// Once a minute per system, however often the server asks.
	for i := 0; i < 3; i++ {
		_, _ = dialOffice(r, r.connKey.Public(), other)
	}
	if n := strings.Count(r.logs.String(), "not on this connector's list"); n != 1 {
		t.Fatalf("refusal logged %d times", n)
	}
}

// countingSystem is an echo system that counts its connections.
func countingSystem(t *testing.T) (string, *atomic.Int64) {
	t.Helper()
	var n atomic.Int64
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
			n.Add(1)
			go func() {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadString('\n')
				if err == nil {
					fmt.Fprintf(c, "echo: %s", line)
				}
			}()
		}
	}()
	return ln.Addr().String(), &n
}

func TestOfficeListenerRefusesAnotherWorkspacesCaller(t *testing.T) {
	sys, seen := countingSystem(t)
	// The fake pod check: the caller is in team-b until it moves to team-a.
	var mu sync.Mutex
	callerIn := "team-b"
	var asked []string
	check := func(_ netip.AddrPort, ws string) bool {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, ws)
		return ws == callerIn
	}
	r := newRig(t, rigOpts{mode: ModeUDP, allow: []string{sys}, sourceAllowed: check})
	waitTransport(t, r, tunnel.TransportUDP)
	// team-a's listener; team-a has the connector, so only the check stands
	// between this caller and the office system.
	addr, err := r.srv.ListenOffice(workspace, sys, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		lc, err := net.Dial("tcp", addr.String())
		if err != nil {
			t.Fatal(err)
		}
		if got, err := talk(t, lc); err == nil {
			t.Fatalf("another workspace's caller got through: %q", got)
		}
	}
	if seen.Load() != 0 {
		t.Fatalf("the office system saw %d connections from a refused caller", seen.Load())
	}
	mu.Lock()
	if len(asked) == 0 || asked[0] != workspace {
		t.Fatalf("the check was asked about %v, want %s", asked, workspace)
	}
	callerIn = workspace
	mu.Unlock()
	// Refused callers are logged once a minute per source, not each time.
	if n := strings.Count(r.srvLogs.String(), "from outside its workspace"); n != 1 {
		t.Fatalf("refusal logged %d times:\n%s", n, r.srvLogs)
	}

	// The same caller, now in team-a, gets through on the same listener.
	lc, err := net.Dial("tcp", addr.String())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := talk(t, lc); err != nil || got != "echo: hello" {
		t.Fatalf("allowed caller: %q %v", got, err)
	}
	if seen.Load() != 1 {
		t.Fatalf("the office system saw %d connections", seen.Load())
	}
	// And team-b has no connector of its own to use anyway.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := r.srv.DialOffice(ctx, "team-b", tunnel.PublicKey{}, sys); err == nil {
		t.Fatal("team-b reached team-a's connector")
	}
}

func TestOfficeListenerWithNoSourceCheckRefusesAll(t *testing.T) {
	sys := echoSystem(t)
	r := newRig(t, rigOpts{mode: ModeUDP, allow: []string{sys}}) // no SourceAllowed
	waitTransport(t, r, tunnel.TransportUDP)
	addr, err := r.srv.ListenOffice(workspace, sys, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	lc, _ := net.Dial("tcp", addr.String())
	if _, err := talk(t, lc); err == nil {
		t.Fatal("a caller got through with no source check configured")
	}
}

func TestOfficeHostNameIsLookedUpOnlyAfterTheMatch(t *testing.T) {
	sys := echoSystem(t)
	_, port, _ := net.SplitHostPort(sys)
	var mu sync.Mutex
	var dialed []string
	fake := func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, addr)
		mu.Unlock()
		if addr == "erp.example.test:"+port {
			var d net.Dialer
			return d.DialContext(ctx, network, sys)
		}
		return nil, fmt.Errorf("no such host")
	}
	r := newRig(t, rigOpts{mode: ModeUDP, allow: []string{"ERP.example.test:" + port}, dialTarget: fake})
	waitTransport(t, r, tunnel.TransportUDP)

	if _, err := dialOffice(r, r.connKey.Public(), "other.example.test:"+port); err == nil {
		t.Fatal("an unlisted name got through")
	}
	c, err := dialOffice(r, r.connKey.Public(), "erp.EXAMPLE.test.:"+port)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := talk(t, c); err != nil || got != "echo: hello" {
		t.Fatalf("%q %v", got, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(dialed) != 1 || dialed[0] != "erp.example.test:"+port {
		t.Fatalf("looked up %v; only the listed name may be", dialed)
	}
}

// serverConn is one end of a pipe that claims to come from the server.
type serverConn struct{ net.Conn }

func (serverConn) RemoteAddr() net.Addr {
	return net.TCPAddrFromAddrPort(netip.AddrPortFrom(tunnel.ServerAddr, 40000))
}

func TestOfficeRefusesBadRequests(t *testing.T) {
	sys := echoSystem(t)
	sk, _ := tunnel.GenerateKey()
	ck, _ := tunnel.GenerateKey()
	c, err := New(Config{
		ServerKey: sk.Public(), Endpoint: "connect.team.example.com", PrivateKey: ck, Addr: connAddr,
		AllowNames: []string{appName}, HTTPSListen: "127.0.0.1:0", HTTPListen: "127.0.0.1:0", Allow: []string{sys},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	frame := func(magic string, op byte, n uint16, body string) []byte {
		b := append([]byte(magic), op)
		return append(binary.BigEndian.AppendUint16(b, n), body...)
	}
	for name, raw := range map[string][]byte{
		"oversized":   frame("HYO\x01", tunnel.OpDial, 60000, strings.Repeat("a", 100)),
		"not office":  []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"),
		"bad target":  frame("HYO\x01", tunnel.OpDial, 9, "no-port.x"),
		"new version": frame("HYO\x02", tunnel.OpDial, uint16(len(sys)), sys),
	} {
		mine, theirs := net.Pipe()
		go c.handleOffice(serverConn{mine})
		go func() { _, _ = theirs.Write(raw) }()
		_ = theirs.SetReadDeadline(time.Now().Add(3 * time.Second))
		var st [1]byte
		if _, err := io.ReadFull(theirs, st[:]); err != nil || st[0] == tunnel.StatusOK {
			t.Errorf("%s: status %d, %v", name, st[0], err)
		}
		theirs.Close()
	}
	// From anyone but the server: closed without a word.
	mine, theirs := net.Pipe()
	go c.handleOffice(mine)
	_ = theirs.SetReadDeadline(time.Now().Add(3 * time.Second))
	if n, _ := theirs.Read(make([]byte, 1)); n != 0 {
		t.Error("a non-server caller got an answer")
	}
}

func TestOfficeFailsOverToAnotherConnector(t *testing.T) {
	sys := echoSystem(t)
	// The rig's own connector lists nothing, so it refuses.
	r := newRig(t, rigOpts{mode: ModeUDP})
	waitTransport(t, r, tunnel.TransportUDP)
	c3, _ := r.addConnector(t, netip.MustParseAddr("100.96.1.3"), []string{sys}, nil)
	waitFor(t, "connector 3", 10*time.Second, func() bool { _, hs := c3.Status(); return !hs.IsZero() })
	time.Sleep(50 * time.Millisecond)
	// Connector 4 joins last, so it is heard most recently and tried first;
	// then it goes down without the server knowing yet.
	c4, stop4 := r.addConnector(t, netip.MustParseAddr("100.96.1.4"), []string{sys}, nil)
	waitFor(t, "connector 4", 10*time.Second, func() bool { _, hs := c4.Status(); return !hs.IsZero() })
	stop4()

	c, err := dialOffice(r, tunnel.PublicKey{}, sys)
	if err != nil {
		t.Fatalf("no failover: %v", err)
	}
	if got, err := talk(t, c); err != nil || got != "echo: hello" {
		t.Fatalf("%q %v", got, err)
	}
}

func TestOfficeFailsOverPastAHungConnector(t *testing.T) {
	sys := echoSystem(t)
	r := newRig(t, rigOpts{mode: ModeUDP})
	waitTransport(t, r, tunnel.TransportUDP)
	c3, _ := r.addConnector(t, netip.MustParseAddr("100.96.1.3"), []string{sys}, nil)
	waitFor(t, "connector 3", 10*time.Second, func() bool { _, hs := c3.Status(); return !hs.IsZero() })
	time.Sleep(50 * time.Millisecond)
	// Connector 4 is tried first, and it hangs: it never answers.
	never := make(chan struct{})
	t.Cleanup(func() { close(never) })
	var hung atomic.Int64
	hang := func(ctx context.Context, _, _ string) (net.Conn, error) {
		hung.Add(1)
		<-never
		return nil, context.Canceled
	}
	c4, _ := r.addConnector(t, netip.MustParseAddr("100.96.1.4"), []string{sys}, hang)
	waitFor(t, "connector 4", 10*time.Second, func() bool { _, hs := c4.Status(); return !hs.IsZero() })

	// The budget covers two tries with room to spare: exactly two floors
	// would round down to one try as soon as the clock moves, since the
	// time left is read after the context is made.
	budget := 2*(tunnel.OfficeDialTimeout+tunnel.OfficeAttemptMargin) + tunnel.OfficeAttemptMargin
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	start := time.Now()
	c, err := r.srv.DialOffice(ctx, workspace, tunnel.PublicKey{}, sys)
	if err != nil {
		t.Fatalf("no failover past a hung connector: %v", err)
	}
	if got, err := talk(t, c); err != nil || got != "echo: hello" {
		t.Fatalf("%q %v", got, err)
	}
	if hung.Load() == 0 {
		t.Fatal("the hung connector was never tried, so the test proved nothing")
	}
	if took := time.Since(start); took > budget {
		t.Fatalf("took %v", took)
	}
}

func TestOfficeStreamsEndWhenTheConnectorMovesOrGoes(t *testing.T) {
	sys := echoSystem(t)
	r := newRig(t, rigOpts{mode: ModeUDP, allow: []string{sys}})
	waitTransport(t, r, tunnel.TransportUDP)
	open := func() net.Conn {
		t.Helper()
		c, err := dialOffice(r, r.connKey.Public(), sys)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	ended := func(c net.Conn) bool {
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, err := c.Read(make([]byte, 1))
		var ne net.Error
		return err != nil && !(errors.As(err, &ne) && ne.Timeout())
	}
	moved := open()
	if err := r.srv.SetDevice(tunnel.Device{PublicKey: r.connKey.Public(), Addr: connAddr, Workspace: "team-b", Kind: tunnel.KindConnector}); err != nil {
		t.Fatal(err)
	}
	if !ended(moved) {
		t.Fatal("an office stream outlived its connector's move to another workspace")
	}
	_ = r.srv.SetDevice(tunnel.Device{PublicKey: r.connKey.Public(), Addr: connAddr, Workspace: workspace, Kind: tunnel.KindConnector})
	gone := open()
	if err := r.srv.RemovePeer(r.connKey.Public()); err != nil {
		t.Fatal(err)
	}
	if !ended(gone) {
		t.Fatal("an office stream outlived its connector's removal")
	}
}

func TestParseAllow(t *testing.T) {
	set, list, err := parseAllow([]string{"192.0.2.5:1433", "ERP.example.com:8080", "erp.example.com:8080", ""})
	if err != nil || len(list) != 2 || !set["erp.example.com:8080"] {
		t.Fatalf("%v %v %v", set, list, err)
	}
	if _, _, err := parseAllow([]string{"erp.example.com"}); err == nil || !strings.Contains(err.Error(), "host:port") {
		t.Fatalf("no port accepted: %v", err)
	}
}
