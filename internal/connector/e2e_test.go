package connector

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/tunnel"
)

const appName = "app.example.com"

var connAddr = netip.MustParseAddr("100.96.1.2")

// upstream stands in for Traefik's tunnel entrypoint: it reads the PROXY v2
// header, then speaks TLS and answers each line with the client address it
// was told.
type upstream struct {
	ln   net.Listener
	mu   sync.Mutex
	srcs []netip.AddrPort
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	ts := httptest.NewUnstartedServer(http.NotFoundHandler())
	ts.StartTLS()
	cert := ts.TLS.Certificates
	ts.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u := &upstream{ln: ln}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				src, _, err := tunnel.ReadProxyV2(c)
				if err != nil {
					return
				}
				u.mu.Lock()
				u.srcs = append(u.srcs, src)
				u.mu.Unlock()
				tc := tls.Server(c, &tls.Config{Certificates: cert})
				line, err := bufio.NewReader(tc).ReadString('\n')
				if err != nil {
					return
				}
				fmt.Fprintf(tc, "from %s: %s", src.Addr(), line)
			}()
		}
	}()
	return u
}

func (u *upstream) seen() []netip.AddrPort {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]netip.AddrPort(nil), u.srcs...)
}

type rig struct {
	srv     *tunnel.Server
	up      *upstream
	ws      *httptest.Server
	conn    *Connector
	connKey tunnel.PrivateKey
	logs    *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type rigOpts struct {
	mode       Mode
	blockUDP   bool       // point UDP at a closed port
	serverSees netip.Addr // the address the server allows; default connAddr
	endpoint   string     // the UDP endpoint; default the server's own
	udpRetry   time.Duration
}

func fastTimings() *timings {
	return &timings{firstWait: 1500 * time.Millisecond, udpRetry: time.Hour, stale: time.Minute, tick: 100 * time.Millisecond, serverDial: 2 * time.Second}
}

func newRig(t *testing.T, o rigOpts) *rig {
	t.Helper()
	serverKey, err := tunnel.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	up := newUpstream(t)
	srv, err := tunnel.New(tunnel.Config{PrivateKey: serverKey, UDPAddr: "127.0.0.1:0", Upstream: up.ln.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	mux := http.NewServeMux()
	mux.Handle(tunnel.WebSocketPath, srv.WebSocketHandler())
	ws := httptest.NewServer(mux)
	t.Cleanup(ws.Close)

	connKey, _ := tunnel.GenerateKey()
	sees := o.serverSees
	if !sees.IsValid() {
		sees = connAddr
	}
	if err := srv.SetPeer(connKey.Public(), sees); err != nil {
		t.Fatal(err)
	}
	udpAddr, _ := srv.UDPAddr()
	endpoint := udpAddr.String()
	if o.blockUDP {
		endpoint = closedUDPPort(t)
	}
	if o.endpoint != "" {
		endpoint = o.endpoint
	}
	timing := fastTimings()
	if o.udpRetry != 0 {
		timing.udpRetry = o.udpRetry
	}
	logs := &syncBuffer{}
	c, err := New(Config{
		ServerKey:   srv.PublicKey(),
		Endpoint:    endpoint,
		PrivateKey:  connKey,
		Addr:        connAddr,
		Mode:        o.mode,
		AllowNames:  []string{appName},
		FallbackURL: "ws" + strings.TrimPrefix(ws.URL, "http") + tunnel.WebSocketPath,
		HTTPSListen: "127.0.0.1:0",
		HTTPListen:  "127.0.0.1:0",
		Logger:      slog.New(slog.NewTextHandler(logs, nil)),
		udpLocal:    "127.0.0.1:0",
		timing:      timing,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = c.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return &rig{srv: srv, up: up, ws: ws, conn: c, connKey: connKey, logs: logs}
}

func closedUDPPort(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := pc.LocalAddr().String()
	pc.Close()
	return addr
}

// visit opens https://app through the connector's office listener and
// returns the upstream's answer.
func visit(t *testing.T, r *rig, name string) (string, error) {
	t.Helper()
	d := net.Dialer{Timeout: 5 * time.Second}
	raw, err := d.Dial("tcp", r.conn.HTTPSAddr().String())
	if err != nil {
		return "", err
	}
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(8 * time.Second))
	tc := tls.Client(raw, &tls.Config{ServerName: name, InsecureSkipVerify: true}) //nolint:gosec // test upstream
	if _, err := io.WriteString(tc, "ping\n"); err != nil {
		return "", err
	}
	line, err := bufio.NewReader(tc).ReadString('\n')
	return strings.TrimSpace(line), err
}

func waitFor(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func waitTransport(t *testing.T, r *rig, want tunnel.Transport) {
	t.Helper()
	waitFor(t, "a handshake over "+string(want), 15*time.Second, func() bool {
		tr, hs := r.conn.Status()
		return tr == want && !hs.IsZero()
	})
}

func checkVisit(t *testing.T, r *rig) {
	t.Helper()
	got, err := visit(t, r, appName)
	if err != nil {
		t.Fatalf("visit failed: %v (logs: %s)", err, r.logs)
	}
	if want := "from " + connAddr.String() + ": ping"; got != want {
		t.Fatalf("upstream answered %q, want %q", got, want)
	}
	srcs := r.up.seen()
	if len(srcs) == 0 || srcs[len(srcs)-1].Addr() != connAddr {
		t.Fatalf("PROXY source %v, want %s", srcs, connAddr)
	}
}

func serverPeer(t *testing.T, r *rig) tunnel.Peer {
	t.Helper()
	peers, err := r.srv.Peers()
	if err != nil || len(peers) != 1 {
		t.Fatalf("peers %v, %v", peers, err)
	}
	return peers[0]
}

func TestEndToEndOverUDP(t *testing.T) {
	r := newRig(t, rigOpts{mode: ModeUDP})
	waitTransport(t, r, tunnel.TransportUDP)
	checkVisit(t, r)
	p := serverPeer(t, r)
	if p.Transport != tunnel.TransportUDP || p.Addr != connAddr || p.PublicKey != r.connKey.Public() {
		t.Fatalf("server sees %+v", p)
	}
	now := time.Now()
	if !p.Connected(now) || p.Connected(now.Add(tunnel.ConnectedWindow+time.Second)) {
		t.Fatalf("Connected window wrong for handshake at %s", p.LastHandshake)
	}
	waitFor(t, "the fast path words in the log", 5*time.Second, func() bool {
		return strings.Contains(r.logs.String(), "connected over the fast path")
	})
}

func TestEndToEndOverWebSocket(t *testing.T) {
	r := newRig(t, rigOpts{mode: ModeTCP})
	waitTransport(t, r, tunnel.TransportWebSocket)
	checkVisit(t, r)
	if p := serverPeer(t, r); p.Transport != tunnel.TransportWebSocket {
		t.Fatalf("server sees transport %q", p.Transport)
	}
	waitFor(t, "the fallback words in the log", 5*time.Second, func() bool {
		return strings.Contains(r.logs.String(), "connected through the fallback")
	})
}

func TestAutoFallsBackWhenUDPIsBlocked(t *testing.T) {
	r := newRig(t, rigOpts{mode: ModeAuto, blockUDP: true})
	waitTransport(t, r, tunnel.TransportWebSocket)
	checkVisit(t, r)
	logs := r.logs.String()
	if !strings.Contains(logs, "switching to the fallback") {
		t.Fatalf("no switch in the log: %s", logs)
	}
}

func TestAutoStaysOnUDPWhenItWorks(t *testing.T) {
	r := newRig(t, rigOpts{mode: ModeAuto})
	waitTransport(t, r, tunnel.TransportUDP)
	checkVisit(t, r)
	time.Sleep(fastTimings().firstWait + 500*time.Millisecond)
	if tr, _ := r.conn.Status(); tr != tunnel.TransportUDP {
		t.Fatalf("auto left a working fast path for %q", tr)
	}
}

func TestNameNotOnTheListIsRefused(t *testing.T) {
	r := newRig(t, rigOpts{mode: ModeUDP})
	waitTransport(t, r, tunnel.TransportUDP)
	if _, err := visit(t, r, "other.example.com"); err == nil {
		t.Fatal("a name not on the list got through")
	}
	if len(r.up.seen()) != 0 {
		t.Fatal("the upstream saw a refused visitor")
	}
	checkVisit(t, r) // the listed name still works
}

func TestSpoofedSourceIsDropped(t *testing.T) {
	// The server allows this key only from .9; the connector sends from .2.
	r := newRig(t, rigOpts{mode: ModeUDP, serverSees: netip.MustParseAddr("100.96.1.9")})
	waitTransport(t, r, tunnel.TransportUDP)
	if _, err := visit(t, r, appName); err == nil {
		t.Fatal("packets from the wrong source got through")
	}
	if len(r.up.seen()) != 0 {
		t.Fatal("the upstream saw a spoofed source")
	}
}

func TestRemovedDeviceCantConnect(t *testing.T) {
	r := newRig(t, rigOpts{mode: ModeUDP})
	waitTransport(t, r, tunnel.TransportUDP)
	checkVisit(t, r)
	if err := r.srv.RemovePeer(r.connKey.Public()); err != nil {
		t.Fatal(err)
	}
	if peers, _ := r.srv.Peers(); len(peers) != 0 {
		t.Fatalf("peers after removal: %v", peers)
	}
	before := len(r.up.seen())
	if _, err := visit(t, r, appName); err == nil {
		t.Fatal("a removed device still got through")
	}
	if len(r.up.seen()) != before {
		t.Fatal("the upstream saw a removed device")
	}
}

func TestPlainHTTPRedirects(t *testing.T) {
	r := newRig(t, rigOpts{mode: ModeUDP})
	waitTransport(t, r, tunnel.TransportUDP)
	client := &http.Client{
		Timeout:       8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, _ := http.NewRequest("GET", "http://"+r.conn.HTTPAddr().String()+"/path?q=1", nil)
	req.Host = appName
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusPermanentRedirect || resp.Header.Get("Location") != "https://"+appName+"/path?q=1" {
		t.Fatalf("got %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestLogsUsePlainWords(t *testing.T) {
	r := newRig(t, rigOpts{mode: ModeAuto, blockUDP: true})
	waitTransport(t, r, tunnel.TransportWebSocket)
	checkVisit(t, r)
	_, _ = visit(t, r, "other.example.com")
	logs := strings.ToLower(r.logs.String())
	for _, banned := range []string{"wireguard", "peer", "netstack", "handshake"} {
		if strings.Contains(logs, banned) {
			t.Fatalf("customer log says %q: %s", banned, logs)
		}
	}
}

// relayUDP forwards datagrams between one client and the server's UDP
// address, from listen, until the test ends.
func relayUDP(t *testing.T, listen string, server net.Addr) {
	t.Helper()
	pc, err := net.ListenPacket("udp", listen)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 65535)
		var client net.Addr
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if from.String() == server.String() {
				if client != nil {
					_, _ = pc.WriteTo(buf[:n], client)
				}
				continue
			}
			client = from
			_, _ = pc.WriteTo(buf[:n], server)
		}
	}()
}

func TestAutoReturnsToUDPWhenItOpensAgain(t *testing.T) {
	blocked := closedUDPPort(t)
	r := newRig(t, rigOpts{mode: ModeAuto, endpoint: blocked, udpRetry: 2 * time.Second})
	waitTransport(t, r, tunnel.TransportWebSocket)
	checkVisit(t, r)

	// The fast path opens: a relay now answers on the blocked port.
	serverUDP, _ := r.srv.UDPAddr()
	relayUDP(t, blocked, serverUDP)
	waitFor(t, "a return to the fast path", 15*time.Second, func() bool {
		tr, _ := r.conn.Status()
		return tr == tunnel.TransportUDP && serverPeer(t, r).Transport == tunnel.TransportUDP
	})
	checkVisit(t, r)
}
