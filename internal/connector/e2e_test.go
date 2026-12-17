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
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"golang.zx2c4.com/wireguard/device"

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
	endpoint, fallbackURL string

	live atomic.Pointer[tunnel.Server] // what the fallback route serves
	// flap makes the fallback route accept the upgrade and drop it at once.
	flap atomic.Bool
	// fallbackConns are the fallback connections the route handed over,
	// for kickFallback.
	fallbackMu    sync.Mutex
	fallbackConns []net.Conn
	serverKey     tunnel.PrivateKey
	upstreamAddr  string
	sees          netip.Addr

	srv     *tunnel.Server
	up      *upstream
	ws      *httptest.Server
	conn    *Connector
	connKey tunnel.PrivateKey
	logs    *syncBuffer
	srvLogs *syncBuffer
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
	noFallback bool // the fallback address answers nothing
	// joined says the connector has just joined; deviceLate holds the
	// server's record of it back that long, as the machine's tunnel only
	// learns a new device at its next read of the gateway.
	joined     bool
	deviceLate time.Duration

	allow         []string // office systems
	dialTarget    func(ctx context.Context, network, addr string) (net.Conn, error)
	sourceAllowed func(netip.AddrPort, string) bool
}

const workspace = "team-a"

// fastTimings are the connector's timings for the end-to-end tests. The two
// windows in which it judges a path (first handshake, dead path) stretch by
// slowdown like every test wait: under the race detector a first handshake
// can take longer than 1.5s, and auto would leave a working fast path.
func fastTimings() *timings {
	return &timings{
		firstWait: 1500 * time.Millisecond * slowdown, udpRetry: time.Hour,
		probeEvery: 200 * time.Millisecond, deadAfter: time.Second * slowdown,
		tick: 100 * time.Millisecond, serverDial: 2 * time.Second,
		backoffMin: 200 * time.Millisecond, backoffMax: time.Second, fallbackDial: time.Second,
		keepalive: 1, // so an idle path keeps sending with no answer
		// A joined connector's extra wait: the test's stand-in for the
		// tunnel's read, plus WireGuard's own retry, which no test shortens.
		joinWait: 3*time.Second*slowdown + device.RekeyTimeout + device.RekeyTimeoutJitterMaxMs*time.Millisecond,
	}
}

func newRig(t *testing.T, o rigOpts) *rig {
	t.Helper()
	serverKey, err := tunnel.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	up := newUpstream(t)
	srvLogs := &syncBuffer{}
	srv, err := tunnel.New(tunnel.Config{PrivateKey: serverKey, UDPAddr: "127.0.0.1:0", Upstream: up.ln.Addr().String(),
		SourceAllowed: o.sourceAllowed, DNSUpstream: "127.0.0.1:1", Logger: slog.New(slog.NewTextHandler(srvLogs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{serverKey: serverKey, upstreamAddr: up.ln.Addr().String(), srvLogs: srvLogs}
	r.live.Store(srv)
	t.Cleanup(func() { r.live.Load().Close() })
	mux := http.NewServeMux()
	mux.HandleFunc(tunnel.WebSocketPath, func(w http.ResponseWriter, req *http.Request) {
		if r.flap.Load() {
			if c, err := (&websocket.Upgrader{}).Upgrade(w, req, nil); err == nil {
				c.Close()
			}
			return
		}
		r.live.Load().WebSocketHandler().ServeHTTP(&hijackRecorder{ResponseWriter: w, r: r}, req)
	})
	ws := httptest.NewServer(mux)
	t.Cleanup(ws.Close)

	connKey, _ := tunnel.GenerateKey()
	sees := o.serverSees
	if !sees.IsValid() {
		sees = connAddr
	}
	r.sees = sees
	dev := tunnel.Device{PublicKey: connKey.Public(), Addr: sees, Workspace: workspace, Kind: tunnel.KindConnector}
	if o.deviceLate > 0 {
		late := time.AfterFunc(o.deviceLate, func() { _ = srv.SetDevice(dev) })
		t.Cleanup(func() { late.Stop() })
	} else if err := srv.SetDevice(dev); err != nil {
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
	fallbackURL := "ws" + strings.TrimPrefix(ws.URL, "http") + tunnel.WebSocketPath
	if o.noFallback {
		fallbackURL = "ws://" + closedTCPPort(t) + tunnel.WebSocketPath
	}
	logs := &syncBuffer{}
	c, err := New(Config{
		ServerKey:   srv.PublicKey(),
		Endpoint:    endpoint,
		PrivateKey:  connKey,
		Addr:        connAddr,
		Mode:        o.mode,
		AllowNames:  []string{appName},
		FallbackURL: fallbackURL,
		HTTPSListen: "127.0.0.1:0",
		HTTPListen:  "127.0.0.1:0",
		Logger:      slog.New(slog.NewTextHandler(logs, nil)),
		udpLocal:    "127.0.0.1:0",
		timing:      timing,
		Joined:      o.joined,
		Allow:       o.allow,
		dialTarget:  o.dialTarget,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = c.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	r.srv, r.up, r.ws, r.conn, r.connKey, r.logs = srv, up, ws, c, connKey, logs
	// A failed test shows what the connector and the server said, so a
	// timing failure in CI can be read from its log.
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("connector log:\n%s\nserver log:\n%s", logs, srvLogs)
		}
	})
	r.endpoint, r.fallbackURL = endpoint, fallbackURL
	return r
}

// addConnector starts another connector of the same workspace at addr. Its
// stop function ends it.
func (r *rig) addConnector(t *testing.T, addr netip.Addr, allow []string,
	dialTarget func(ctx context.Context, network, addr string) (net.Conn, error)) (*Connector, func()) {
	t.Helper()
	key, _ := tunnel.GenerateKey()
	if err := r.srv.SetDevice(tunnel.Device{PublicKey: key.Public(), Addr: addr, Workspace: workspace, Kind: tunnel.KindConnector}); err != nil {
		t.Fatal(err)
	}
	c, err := New(Config{
		ServerKey: r.srv.PublicKey(), Endpoint: r.endpoint, PrivateKey: key, Addr: addr, Mode: ModeUDP,
		AllowNames: []string{appName}, FallbackURL: r.fallbackURL,
		HTTPSListen: "127.0.0.1:0", HTTPListen: "127.0.0.1:0", udpLocal: "127.0.0.1:0",
		timing: fastTimings(), Allow: allow, dialTarget: dialTarget,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = c.Run(ctx) }()
	var once sync.Once
	stop := func() { once.Do(func() { cancel(); <-done }) }
	t.Cleanup(stop)
	return c, stop
}

// stop takes the server away, as a restart does.
func (r *rig) stop(t *testing.T) string {
	t.Helper()
	udp, _ := r.srv.UDPAddr()
	r.srv.Close()
	return udp.String()
}

// start brings a server with the same key back on udpAddr.
func (r *rig) start(t *testing.T, udpAddr string) {
	t.Helper()
	srv, err := tunnel.New(tunnel.Config{PrivateKey: r.serverKey, UDPAddr: udpAddr, Upstream: r.upstreamAddr, DNSUpstream: "127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.SetDevice(tunnel.Device{PublicKey: r.connKey.Public(), Addr: r.sees, Workspace: workspace, Kind: tunnel.KindConnector}); err != nil {
		t.Fatal(err)
	}
	r.srv = srv
	r.live.Store(srv)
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

// waitFor polls ok until it holds, for within times slowdown.
func waitFor(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within * slowdown)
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
	// The server counts the connector as connected only once it has noted
	// the handshake on its side too, which can come a moment later.
	waitFor(t, "the server to see the connector", 15*time.Second, func() bool {
		peers, err := r.srv.Peers()
		if err != nil {
			return false
		}
		for _, p := range peers {
			if p.PublicKey == r.connKey.Public() && p.Connected(time.Now()) {
				return true
			}
		}
		return false
	})
}

// waitConnected waits until the connector itself has judged the path
// working and said so. A handshake alone is not enough: a server stopped
// before the connector's next look is one it never connected to, so it
// warns "not connected" rather than "lost the connection".
func waitConnected(t *testing.T, r *rig, want tunnel.Transport) {
	t.Helper()
	waitTransport(t, r, want)
	waitFor(t, "the connector to say it is connected", 15*time.Second, func() bool {
		return strings.Contains(r.logs.String(), connectedWords(want))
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

// checkVisitAfterSwitch is checkVisit right after a change of transport.
// The switch is made before the new path's first handshake, which under
// load (the race detector) can take a while, so it visits until one
// answers, then checks that answer in full.
func checkVisitAfterSwitch(t *testing.T, r *rig) {
	t.Helper()
	waitFor(t, "a visit over the new path", 20*time.Second, func() bool {
		_, err := visit(t, r, appName)
		return err == nil
	})
	checkVisit(t, r)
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
	// Idle for many dead-path windows: keepalives go out every second and
	// get no answer, so only the probes keep the path looking alive.
	time.Sleep(6 * fastTimings().deadAfter)
	if tr, _ := r.conn.Status(); tr != tunnel.TransportUDP {
		t.Fatalf("auto left a working, idle fast path for %q: %s", tr, r.logs)
	}
	if strings.Contains(r.logs.String(), "lost the connection") {
		t.Fatalf("an idle fast path was called lost: %s", r.logs)
	}
	checkVisit(t, r)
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

// A connector that has just joined is not known to the server's tunnel
// until the tunnel next reads the gateway. Its first wait covers that read,
// so it starts on the fast path instead of falling back for UDPRetryEvery.
func TestJustJoinedWaitsForTheServerToLearnIt(t *testing.T) {
	late := fastTimings().firstWait + time.Second*slowdown // past the usual wait, inside the joined one
	r := newRig(t, rigOpts{mode: ModeAuto, joined: true, deviceLate: late})
	waitConnected(t, r, tunnel.TransportUDP)
	if strings.Contains(r.logs.String(), "switching to the fallback") {
		t.Fatalf("a just-joined connector fell back while the server was still learning it:\n%s", r.logs)
	}
	checkVisit(t, r)
}

// The same holds on the fallback: its connection coming up restarts the
// wait, and the join's extra time must survive that.
func TestJustJoinedOnTheFallbackWaitsToo(t *testing.T) {
	late := fastTimings().firstWait + fastTimings().fallbackDial + time.Second*slowdown
	r := newRig(t, rigOpts{mode: ModeTCP, joined: true, deviceLate: late})
	waitConnected(t, r, tunnel.TransportWebSocket)
	if logs := r.logs.String(); strings.Contains(logs, "not connected") {
		t.Fatalf("a just-joined connector warned while the server was still learning it:\n%s", logs)
	}
	checkVisit(t, r)
}

// Without a fresh join the wait is the usual one: a server that doesn't
// know the connector in time sends it to the fallback (the case above
// covers the join).
func TestNotJustJoinedKeepsTheUsualWait(t *testing.T) {
	late := fastTimings().firstWait + time.Second*slowdown
	r := newRig(t, rigOpts{mode: ModeAuto, deviceLate: late})
	waitFor(t, "the switch to the fallback", 15*time.Second, func() bool {
		return strings.Contains(r.logs.String(), "switching to the fallback")
	})
}

func TestAutoReturnsToUDPWhenItOpensAgain(t *testing.T) {
	blocked := closedUDPPort(t)
	// The retry clock starts when the connector does, so the retry must come
	// after the first try (firstWait) plus the visit below: a retry sends
	// traffic to the blocked fast path for up to firstWait, and a visit in
	// that window times out.
	retry := fastTimings().firstWait + 3*time.Second*slowdown
	r := newRig(t, rigOpts{mode: ModeAuto, endpoint: blocked, udpRetry: retry})
	waitTransport(t, r, tunnel.TransportWebSocket)
	checkVisit(t, r)

	// The fast path opens: a relay now answers on the blocked port.
	serverUDP, _ := r.srv.UDPAddr()
	relayUDP(t, blocked, serverUDP)
	waitFor(t, "a return to the fast path", 15*time.Second, func() bool {
		tr, _ := r.conn.Status()
		return tr == tunnel.TransportUDP && serverPeer(t, r).Transport == tunnel.TransportUDP
	})
	checkVisitAfterSwitch(t, r)
}

// relay forwards UDP between one client and the server, and can drop
// everything, as a firewall that starts blocking UDP would.
type relay struct{ drop atomic.Bool }

func relayUDPDroppable(t *testing.T, listen string, server net.Addr) *relay {
	t.Helper()
	pc, err := net.ListenPacket("udp", listen)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	r := &relay{}
	go func() {
		buf := make([]byte, 65535)
		var client net.Addr
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if r.drop.Load() {
				continue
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
	return r
}

func TestAutoLeavesAFastPathThatGoesDead(t *testing.T) {
	port := closedUDPPort(t)
	r := newRig(t, rigOpts{mode: ModeAuto, endpoint: port})
	serverUDP, _ := r.srv.UDPAddr()
	rl := relayUDPDroppable(t, port, serverUDP)
	waitTransport(t, r, tunnel.TransportUDP)
	checkVisit(t, r)

	rl.drop.Store(true) // UDP is blocked mid-session
	waitFor(t, "the switch to the fallback", 15*time.Second, func() bool {
		tr, _ := r.conn.Status()
		return tr == tunnel.TransportWebSocket && serverPeer(t, r).Transport == tunnel.TransportWebSocket
	})
	checkVisitAfterSwitch(t, r)
	if !strings.Contains(r.logs.String(), "switching to the fallback") {
		t.Fatalf("no switch in the log: %s", r.logs)
	}
}

func TestReconnectsAfterTheServerComesBack(t *testing.T) {
	for _, mode := range []Mode{ModeAuto, ModeUDP, ModeTCP} {
		t.Run(string(mode), func(t *testing.T) {
			r := newRig(t, rigOpts{mode: mode})
			want := tunnel.TransportUDP
			if mode == ModeTCP {
				want = tunnel.TransportWebSocket
			}
			waitConnected(t, r, want)
			checkVisit(t, r)

			udp := r.stop(t) // both transports are gone now
			waitFor(t, "the connector to notice", 15*time.Second, func() bool {
				return strings.Contains(r.logs.String(), "lost the connection")
			})
			time.Sleep(3 * time.Second) // a few rounds of back-off with nothing answering
			r.start(t, udp)
			deadline := time.Now().Add(20 * time.Second * slowdown)
			for {
				tr, _ := r.conn.Status()
				peers, err := r.srv.Peers()
				// auto may come back on either path, whichever answers first.
				if (tr == want || mode == ModeAuto) && err == nil && len(peers) == 1 && peers[0].Connected(time.Now()) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("no reconnect: transport %q, server sees %+v %v; log:\n%s", tr, peers, err, r.logs)
				}
				time.Sleep(50 * time.Millisecond)
			}
			checkVisit(t, r)
		})
	}
}

func closedTCPPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func TestAutoRetriesUDPWhileTheFallbackIsDownToo(t *testing.T) {
	blocked := closedUDPPort(t)
	r := newRig(t, rigOpts{mode: ModeAuto, endpoint: blocked, noFallback: true}) // udpRetry is an hour
	waitFor(t, "the not-connected warning", 10*time.Second, func() bool {
		return strings.Contains(r.logs.String(), "not connected")
	})
	serverUDP, _ := r.srv.UDPAddr()
	relayUDP(t, blocked, serverUDP) // the fast path opens
	waitTransport(t, r, tunnel.TransportUDP)
	waitFor(t, "the server to see the fast path", 10*time.Second, func() bool {
		return serverPeer(t, r).Transport == tunnel.TransportUDP
	})
	checkVisit(t, r)
}

// A fallback that accepts every connection and drops it at once carries
// nothing: the connector must still say it lost the server, not start a
// fresh wait with every new connection.
func TestFallbackThatDropsEveryConnectionIsNoticed(t *testing.T) {
	r := newRig(t, rigOpts{mode: ModeTCP})
	waitConnected(t, r, tunnel.TransportWebSocket)
	checkVisit(t, r)
	r.flap.Store(true)
	r.stop(t)
	waitFor(t, "the connector to notice", 10*time.Second, func() bool {
		return strings.Contains(r.logs.String(), "lost the connection")
	})
}

// hijackRecorder keeps the connection the fallback route hands to the
// tunnel, so a test can cut it.
type hijackRecorder struct {
	http.ResponseWriter
	r *rig
}

func (h *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, rw, err := h.ResponseWriter.(http.Hijacker).Hijack()
	if err == nil {
		h.r.fallbackMu.Lock()
		h.r.fallbackConns = append(h.r.fallbackConns, c)
		h.r.fallbackMu.Unlock()
	}
	return c, rw, err
}

// kickFallback cuts every fallback connection, as a proxy restart does;
// the server stays up.
func (r *rig) kickFallback() {
	r.fallbackMu.Lock()
	defer r.fallbackMu.Unlock()
	for _, c := range r.fallbackConns {
		c.Close()
	}
	r.fallbackConns = nil
}

// Guards against a re-arm rule that is too strict (it does not reproduce
// the flapping bug; TestFallbackThatDropsEveryConnectionIsNoticed does).
// A working fallback whose connection is cut now and then (the server
// still up) is no lost server: each new connection that works gets a
// fresh wait, so the connector never warns and the office keeps working.
func TestFallbackCutTwiceKeepsWorking(t *testing.T) {
	r := newRig(t, rigOpts{mode: ModeTCP})
	waitConnected(t, r, tunnel.TransportWebSocket)
	before := len(r.logs.String())
	for i := 0; i < 2; i++ {
		r.kickFallback()
		checkVisitAfterSwitch(t, r)
		time.Sleep(2 * fastTimings().deadAfter) // well past a first-handshake wait
	}
	checkVisit(t, r)
	if after := r.logs.String()[before:]; strings.Contains(after, "lost the connection") || strings.Contains(after, "not connected") {
		t.Fatalf("a cut fallback with the server up was reported as lost:\n%s", after)
	}
}
