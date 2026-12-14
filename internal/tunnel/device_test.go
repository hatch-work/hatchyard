package tunnel

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

// echoUpstream reads the PROXY header, records the source, then echoes.
type echoUpstream struct {
	ln    net.Listener
	mu    sync.Mutex
	srcs  []netip.AddrPort
	conns []net.Conn
}

func newEchoUpstream(t *testing.T) *echoUpstream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u := &echoUpstream{ln: ln}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				src, _, err := ReadProxyV2(c)
				if err != nil {
					return
				}
				u.mu.Lock()
				u.srcs = append(u.srcs, src)
				u.conns = append(u.conns, c)
				u.mu.Unlock()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return u
}

func (u *echoUpstream) seen() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.srcs)
}

// testServer is a server with short limits, a TLS-free echo upstream, and
// a way to add client devices.
func testServer(t *testing.T, cfg Config) (*Server, *echoUpstream) {
	t.Helper()
	up := newEchoUpstream(t)
	k, _ := GenerateKey()
	cfg.PrivateKey, cfg.UDPAddr, cfg.Upstream = k, "127.0.0.1:0", up.ln.Addr().String()
	if cfg.DNSUpstream == "" {
		cfg.DNSUpstream = "127.0.0.1:1" // never reached unless a test forwards
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, up
}

// testDevice is a client device on 127.0.0.1 with its own netstack at
// addr. It uses the server's bind type over UDP, which works for a client.
func testDevice(t *testing.T, s *Server, key PrivateKey, addr netip.Addr) *netstack.Net {
	t.Helper()
	tdev, tnet, err := netstack.CreateNetTUN([]netip.Addr{addr}, nil, MTU)
	if err != nil {
		t.Fatal(err)
	}
	dev := device.NewDevice(tdev, newServerBind("127.0.0.1:0", key.Public(), nil), device.NewLogger(device.LogLevelSilent, ""))
	t.Cleanup(dev.Close)
	udp, err := s.UDPAddr()
	if err != nil {
		t.Fatal(err)
	}
	conf := key.UAPI() + "public_key=" + s.PublicKey().Hex() + "\nendpoint=" + udp.String() +
		"\npersistent_keepalive_interval=1\nallowed_ip=" + ServerAddr.String() + "/32\n"
	if err := dev.IpcSet(conf); err != nil {
		t.Fatal(err)
	}
	if err := dev.Up(); err != nil {
		t.Fatal(err)
	}
	return tnet
}

func dialServer(tnet *netstack.Net, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return tnet.DialContextTCPAddrPort(ctx, netip.AddrPortFrom(ServerAddr, HTTPSPort))
}

// roundTrip sends a line through c and reads it back.
func roundTrip(c net.Conn) error {
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, "ping\n"); err != nil {
		return err
	}
	buf := make([]byte, 5)
	_, err := io.ReadFull(c, buf)
	return err
}

func waitUntil(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

var addrA, addrB = netip.MustParseAddr("100.96.1.2"), netip.MustParseAddr("100.96.1.9")

func TestDeviceCantSendFromAnotherDevicesAddress(t *testing.T) {
	s, up := testServer(t, Config{})
	ka, _ := GenerateKey()
	kb, _ := GenerateKey()
	if err := s.SetPeer(ka.Public(), addrA); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPeer(kb.Public(), addrB); err != nil {
		t.Fatal(err)
	}
	// B, with its own key, claims A's address: a known address, so only
	// the device layer's /32 can stop it.
	b := testDevice(t, s, kb, addrA)
	// B's handshake completes (keepalives start it), so a refusal below is
	// the /32 at work, not a broken B.
	waitUntil(t, "B's handshake", 5*time.Second, func() bool {
		peers, _ := s.Peers()
		for _, p := range peers {
			if p.PublicKey == kb.Public() && !p.LastHandshake.IsZero() {
				return true
			}
		}
		return false
	})
	if c, err := dialServer(b, 2*time.Second); err == nil {
		c.Close()
		t.Fatal("B reached the server from A's address")
	}
	if up.seen() != 0 {
		t.Fatal("the upstream saw B's spoofed stream")
	}
	// A still works from its own address.
	c, err := dialServer(testDevice(t, s, ka, addrA), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := roundTrip(c); err != nil {
		t.Fatal(err)
	}
	c.Close()
	if n := s.refused.Load(); n != 0 {
		t.Fatalf("forward() saw %d spoofed streams; the device layer should have dropped them", n)
	}
}

// fakeConn is a net.Conn from a chosen address, for forward() alone.
type fakeConn struct {
	net.Conn
	remote net.Addr
}

func (f fakeConn) RemoteAddr() net.Addr { return f.remote }
func (f fakeConn) LocalAddr() net.Addr {
	return net.TCPAddrFromAddrPort(netip.AddrPortFrom(ServerAddr, HTTPSPort))
}

func TestForwardRefusesAnUnknownSource(t *testing.T) {
	s, up := testServer(t, Config{})
	k, _ := GenerateKey()
	if err := s.SetPeer(k.Public(), addrA); err != nil {
		t.Fatal(err)
	}
	mine, theirs := net.Pipe()
	defer theirs.Close()
	s.forward(fakeConn{Conn: mine, remote: net.TCPAddrFromAddrPort(netip.AddrPortFrom(addrB, 40000))})
	if s.refused.Load() != 1 || up.seen() != 0 {
		t.Fatalf("refused %d, upstream saw %d", s.refused.Load(), up.seen())
	}
	if _, err := theirs.Write([]byte("x")); err == nil {
		t.Fatal("the refused stream is still open")
	}
}

func TestIdleStreamIsEnded(t *testing.T) {
	s, up := testServer(t, Config{streamIdle: 300 * time.Millisecond})
	k, _ := GenerateKey()
	_ = s.SetPeer(k.Public(), addrA)
	c, err := dialServer(testDevice(t, s, k, addrA), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := roundTrip(c); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	start := time.Now()
	if _, err := c.Read(make([]byte, 1)); err == nil || time.Since(start) > 4*time.Second {
		t.Fatalf("idle stream not ended: %v after %s", err, time.Since(start))
	}
	_ = up
}

func TestBusyStreamOutlivesTheIdleTime(t *testing.T) {
	s, _ := testServer(t, Config{streamIdle: 300 * time.Millisecond})
	k, _ := GenerateKey()
	_ = s.SetPeer(k.Public(), addrA)
	c, err := dialServer(testDevice(t, s, k, addrA), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := 0; i < 8; i++ { // 8 × 100 ms, well past one idle time
		if err := roundTrip(c); err != nil {
			t.Fatalf("busy stream ended at round %d: %v", i, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestStreamsPerDeviceAreCapped(t *testing.T) {
	s, up := testServer(t, Config{perDevice: 2})
	ka, _ := GenerateKey()
	kb, _ := GenerateKey()
	_ = s.SetPeer(ka.Public(), addrA)
	_ = s.SetPeer(kb.Public(), addrB)
	a := testDevice(t, s, ka, addrA)
	for i := 0; i < 2; i++ {
		c, err := dialServer(a, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if err := roundTrip(c); err != nil {
			t.Fatal(err)
		}
	}
	third, err := dialServer(a, 5*time.Second)
	if err == nil {
		defer third.Close()
		if roundTrip(third) == nil {
			t.Fatal("a third stream from one device got through")
		}
	}
	// Another device still gets in.
	c, err := dialServer(testDevice(t, s, kb, addrB), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := roundTrip(c); err != nil {
		t.Fatalf("B was starved by A: %v", err)
	}
	if up.seen() != 3 {
		t.Fatalf("upstream saw %d streams, want 3", up.seen())
	}
}

func TestRemovePeerEndsItsStreams(t *testing.T) {
	s, _ := testServer(t, Config{})
	k, _ := GenerateKey()
	_ = s.SetPeer(k.Public(), addrA)
	c, err := dialServer(testDevice(t, s, k, addrA), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := roundTrip(c); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the stream to be tracked", 2*time.Second, func() bool {
		s.smu.Lock()
		defer s.smu.Unlock()
		return len(s.streams[addrA]) == 1
	})
	if err := s.RemovePeer(k.Public()); err != nil {
		t.Fatal(err)
	}
	s.smu.Lock()
	left := len(s.streams[addrA])
	s.smu.Unlock()
	if left != 0 {
		waitUntil(t, "the removed device's streams to end", 2*time.Second, func() bool {
			s.smu.Lock()
			defer s.smu.Unlock()
			return len(s.streams[addrA]) == 0
		})
	}
}

func TestMovingADeviceToAnotherWorkspaceEndsItsStreams(t *testing.T) {
	s, _ := testServer(t, Config{})
	k, _ := GenerateKey()
	_ = s.SetDevice(Device{PublicKey: k.Public(), Addr: addrA, Workspace: "team-a", Kind: KindPerson})
	dev := testDevice(t, s, k, addrA)
	open := func() {
		t.Helper()
		c, err := dialServer(dev, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		if err := roundTrip(c); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "the stream to be tracked", 2*time.Second, func() bool {
			s.smu.Lock()
			defer s.smu.Unlock()
			return len(s.streams[addrA]) == 1
		})
	}
	open()
	// A new name, same workspace: the stream stays.
	_ = s.SetDevice(Device{PublicKey: k.Public(), Addr: addrA, Workspace: "team-a", Kind: KindPerson, Name: "Ana's laptop"})
	time.Sleep(100 * time.Millisecond)
	s.smu.Lock()
	kept := len(s.streams[addrA])
	s.smu.Unlock()
	if kept != 1 {
		t.Fatal("a rename ended the device's stream")
	}
	// Another workspace: it ends.
	if err := s.SetDevice(Device{PublicKey: k.Public(), Addr: addrA, Workspace: "team-b", Kind: KindPerson}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the moved device's streams to end", 2*time.Second, func() bool {
		s.smu.Lock()
		defer s.smu.Unlock()
		return len(s.streams[addrA]) == 0
	})
}

func dialFallback(t *testing.T, url string, header http.Header) (*websocket.Conn, int) {
	t.Helper()
	ws, resp, err := websocket.DefaultDialer.Dial(url, header)
	if err != nil {
		if resp == nil {
			t.Fatal(err)
		}
		return nil, resp.StatusCode
	}
	t.Cleanup(func() { ws.Close() })
	return ws, http.StatusSwitchingProtocols
}

func TestFallbackClosesConnectionsWithoutAHandshake(t *testing.T) {
	s, _ := testServer(t, Config{handshakeDue: 300 * time.Millisecond})
	ts := httptest.NewServer(s.WebSocketHandler())
	defer ts.Close()
	url := "ws" + strings.TrimPrefix(ts.URL, "http")

	// Silent, and chatty with junk: both are closed at the deadline.
	for _, junk := range [][]byte{nil, make([]byte, initiationSize)} {
		ws, _ := dialFallback(t, url, nil)
		stop := make(chan struct{})
		if junk != nil {
			go func() {
				for {
					select {
					case <-stop:
						return
					case <-time.After(50 * time.Millisecond):
						_ = ws.WriteMessage(websocket.BinaryMessage, junk)
					}
				}
			}()
		}
		_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
		start := time.Now()
		_, _, err := ws.ReadMessage()
		close(stop)
		if err == nil || time.Since(start) > 3*time.Second {
			t.Fatalf("connection with junk=%v not closed: %v after %s", junk != nil, err, time.Since(start))
		}
	}
}

func TestOneSourceCantFillTheFallback(t *testing.T) {
	s, _ := testServer(t, Config{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}})
	ts := httptest.NewServer(s.WebSocketHandler())
	defer ts.Close()
	url := "ws" + strings.TrimPrefix(ts.URL, "http")
	from := func(a string) http.Header { return http.Header{"X-Forwarded-For": {"192.0.2.1, " + a}} }

	for i := 0; i < MaxWebSocketConnsPerSource; i++ {
		if _, code := dialFallback(t, url, from("198.51.100.7")); code != http.StatusSwitchingProtocols {
			t.Fatalf("connection %d refused: %d", i, code)
		}
	}
	if _, code := dialFallback(t, url, from("198.51.100.7")); code != http.StatusTooManyRequests {
		t.Fatalf("over the per-source cap: %d", code)
	}
	if _, code := dialFallback(t, url, from("203.0.113.5")); code != http.StatusSwitchingProtocols {
		t.Fatalf("another source refused: %d", code)
	}
}

func TestClientSourceIgnoresForwardedForWithNoTrustedProxy(t *testing.T) {
	b := newServerBind("127.0.0.1:0", PublicKey{}, nil)
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Forwarded-For", "192.0.2.9")
	r.RemoteAddr = "10.1.2.3:5000"
	if got := b.clientSource(r); got.String() != "10.1.2.3" {
		t.Fatalf("X-Forwarded-For believed with nothing trusted: %s", got)
	}
}

func TestSourceKeyGroupsIPv6By64(t *testing.T) {
	a := sourceKey(netip.MustParseAddr("2001:db8:1:2:aaaa::1"))
	b := sourceKey(netip.MustParseAddr("2001:db8:1:2:bbbb::9"))
	c := sourceKey(netip.MustParseAddr("2001:db8:1:3::1"))
	if a != b || a == c {
		t.Fatalf("keys %s %s %s", a, b, c)
	}
	if v4 := sourceKey(netip.MustParseAddr("::ffff:192.0.2.1")); v4.String() != "192.0.2.1" {
		t.Fatalf("mapped IPv4 keyed as %s", v4)
	}
}

func TestCookieReplyDoesNotOpenTheGate(t *testing.T) {
	s, _ := testServer(t, Config{handshakeDue: 500 * time.Millisecond})
	ts := httptest.NewServer(s.WebSocketHandler())
	defer ts.Close()
	ws, _ := dialFallback(t, "ws"+strings.TrimPrefix(ts.URL, "http"), nil)
	var ep *wsEndpoint
	waitUntil(t, "the connection to register", 2*time.Second, func() bool {
		s.bind.mu.Lock()
		defer s.bind.mu.Unlock()
		for e := range s.bind.wsConns {
			ep = e
		}
		return ep != nil
	})
	// What the device sends under load to a MAC1-valid initiation.
	cookie := make([]byte, 64)
	cookie[0] = 3
	start := time.Now()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
				_ = s.bind.Send([][]byte{cookie}, ep)
			}
		}
	}()
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		if _, _, err := ws.ReadMessage(); err != nil {
			break
		}
	}
	if ep.authed.Load() {
		t.Fatal("a cookie reply marked the connection genuine")
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("closed after %s, want about the handshake deadline", took)
	}
	// A handshake response or transport data does mark it.
	if !genuineReply([]byte{2, 0, 0, 0}) || !genuineReply([]byte{4, 0, 0, 0, 1}) || genuineReply([]byte{3, 0, 0, 0}) || genuineReply([]byte{1, 0, 0, 0}) {
		t.Fatal("genuineReply types wrong")
	}
}

func TestClientSourceTrustsOnlyTheProxy(t *testing.T) {
	b := newServerBind("127.0.0.1:0", PublicKey{}, []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")})
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Forwarded-For", "192.0.2.9")
	r.RemoteAddr = "198.51.100.1:5000"
	if got := b.clientSource(r); got.String() != "198.51.100.1" {
		t.Fatalf("untrusted peer's header believed: %s", got)
	}
	r.RemoteAddr = "10.1.2.3:5000"
	if got := b.clientSource(r); got.String() != "192.0.2.9" {
		t.Fatalf("trusted proxy's header ignored: %s", got)
	}
}

func TestMac1(t *testing.T) {
	// A real initiation, captured from a device, passes; a flipped bit fails.
	s, _ := testServer(t, Config{})
	k, _ := GenerateKey()
	_ = s.SetPeer(k.Public(), addrA)
	got := make(chan []byte, 1)
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	tdev, _, _ := netstack.CreateNetTUN([]netip.Addr{addrA}, nil, MTU)
	dev := device.NewDevice(tdev, newServerBind("127.0.0.1:0", k.Public(), nil), device.NewLogger(device.LogLevelSilent, ""))
	defer dev.Close()
	_ = dev.IpcSet(k.UAPI() + "public_key=" + s.PublicKey().Hex() + "\nendpoint=" + pc.LocalAddr().String() +
		"\npersistent_keepalive_interval=1\nallowed_ip=" + ServerAddr.String() + "/32\n")
	_ = dev.Up()
	go func() {
		buf := make([]byte, 2048)
		_ = pc.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, _, err := pc.ReadFrom(buf)
		if err == nil {
			got <- append([]byte(nil), buf[:n]...)
		}
		close(got)
	}()
	msg := <-got
	m := newMac1Checker(s.PublicKey())
	if !m.validInitiation(msg) {
		t.Fatalf("a real initiation (%d bytes) failed MAC1", len(msg))
	}
	msg[20] ^= 1
	if m.validInitiation(msg) {
		t.Fatal("a changed initiation passed MAC1")
	}
	other, _ := GenerateKey()
	msg[20] ^= 1
	if newMac1Checker(other.Public()).validInitiation(msg) {
		t.Fatal("MAC1 passed under another server's key")
	}
}
