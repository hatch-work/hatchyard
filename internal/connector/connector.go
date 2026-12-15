// Package connector is the customer side of the private network: a small
// program in the customer's own network that dials out to their Hatchyard
// server and lets office browsers reach private apps through it.
//
// It needs no fixed address, no port forwarding and no privileges: the
// tunnel runs in userspace. It tries the fast path (UDP) first and falls
// back to a WebSocket on port 443 where UDP is blocked.
//
// Office entry is deny by default: on :443 it reads only the name a browser
// asks for, forwards names on its list and closes the rest; TLS stays end to
// end with the server. :80 is passed on as is, and the server answers it
// with a redirect to https.
package connector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"

	"github.com/hatch-work/hatchyard/internal/netpeers"
	"github.com/hatch-work/hatchyard/internal/tunnel"
)

// Mode is the HATCHYARD_TRANSPORT setting.
type Mode string

const (
	ModeAuto Mode = "auto" // the fast path, else the fallback
	ModeUDP  Mode = "udp"  // the fast path only
	ModeTCP  Mode = "tcp"  // the fallback only (WebSocket on 443)
)

// ParseMode reads HATCHYARD_TRANSPORT; empty is auto.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(strings.ToLower(strings.TrimSpace(s))); m {
	case "":
		return ModeAuto, nil
	case ModeAuto, ModeUDP, ModeTCP:
		return m, nil
	}
	return "", fmt.Errorf("HATCHYARD_TRANSPORT is %q; use auto, udp or tcp", s)
}

// Every timing of the connector is here.
const (
	// FirstHandshakeWait is how long a transport gets to answer before the
	// connector counts it as failed; auto mode then takes the fallback.
	FirstHandshakeWait = 5 * time.Second

	// UDPRetryEvery is how often auto mode tries the fast path again while
	// the fallback works. While neither works, both are retried with the
	// back-off below, which is shorter.
	UDPRetryEvery = 10 * time.Minute
	// JoinedExtraWait is added to the first wait of a connector that has
	// just joined: the machine's tunnel learns its key only at its next read
	// of the gateway (netpeers.PollEvery), and WireGuard then sends its next
	// handshake only after its retry time (with jitter).
	JoinedExtraWait = netpeers.PollEvery + device.RekeyTimeout + device.RekeyTimeoutJitterMaxMs*time.Millisecond

	// ProbeEvery: when nothing has come back from the server for this
	// long, the connector pings the server's address, again every
	// ProbeEvery. DeadAfter: a path that sent and got nothing back for this
	// long is dead, that is, MissedProbes pings in a row went unanswered.
	// Five, not three, so a lossy link doesn't flap to the fallback.
	ProbeEvery   = 5 * time.Second
	MissedProbes = 5
	DeadAfter    = (MissedProbes + 1) * ProbeEvery

	// RetryBackoffMin and RetryBackoffMax bound the pause between rounds
	// of attempts while the server can't be reached at all, and between
	// fallback reconnects.
	RetryBackoffMin = 5 * time.Second
	RetryBackoffMax = time.Minute

	// CheckEvery is how often the connector looks at its path.
	CheckEvery = time.Second

	// HelloTimeout bounds the wait for a browser's TLS hello.
	HelloTimeout = 10 * time.Second

	// ServerDialTimeout bounds each stream's dial to the server.
	ServerDialTimeout = 10 * time.Second

	// FallbackDialTimeout bounds each fallback connection attempt, and
	// LookupTimeout each lookup of the server's name.
	FallbackDialTimeout = 15 * time.Second
	LookupTimeout       = 10 * time.Second

	// RefusedLogEvery: a refused name is logged at most this often, and at
	// most refusedLogNames names are remembered for that.
	RefusedLogEvery = time.Minute
	refusedLogNames = 256

	// fallbackQueue is how many datagrams from the fallback wait for the
	// device before new ones are dropped.
	fallbackQueue = tunnel.WebSocketQueue
)

// Config is what the connector needs. Joining, which fills it in, is a
// separate step.
type Config struct {
	ServerKey  tunnel.PublicKey  // the server's public key
	Endpoint   string            // host, or host:port; the UDP port defaults to tunnel.UDPPort
	PrivateKey tunnel.PrivateKey // this connector's own key
	Addr       netip.Addr        // this connector's address on the private network
	Mode       Mode
	// Joined says this run has just joined: the server's tunnel learns the
	// new key only at its next read of the gateway, so the first handshake
	// gets JoinedExtraWait longer.
	Joined     bool
	AllowNames []string // the app names it forwards; everything else is refused
	// AllowSuffixes are name suffixes (".team.example.com", from the join)
	// whose names it forwards too.
	AllowSuffixes []string

	// Allow lists the office systems (host:port) the server may reach
	// through this connector (HATCHYARD_ALLOW). Nothing else is reachable.
	Allow []string

	// FallbackURL is the WebSocket address; empty means
	// wss://<endpoint host>/tunnel.
	FallbackURL string

	// HTTPSListen and HTTPListen are the office-facing listeners; empty
	// means :443 and :80.
	HTTPSListen string
	HTTPListen  string

	Version string // sent as the user agent of the fallback
	Logger  *slog.Logger

	// For tests: the local UDP address, and shorter timings.
	udpLocal string
	// dialTarget dials an office system; tests replace it.
	dialTarget func(ctx context.Context, network, addr string) (net.Conn, error)
	timing     *timings
}

type timings struct {
	firstWait, udpRetry, probeEvery, deadAfter, tick, serverDial time.Duration
	backoffMin, backoffMax, fallbackDial                         time.Duration
	keepalive                                                    int // seconds
	joinWait                                                     time.Duration
}

var defaultTimings = timings{
	firstWait:  FirstHandshakeWait,
	udpRetry:   UDPRetryEvery,
	probeEvery: ProbeEvery,
	deadAfter:  DeadAfter,
	tick:       CheckEvery,
	serverDial: ServerDialTimeout,
	backoffMin: RetryBackoffMin,
	backoffMax: RetryBackoffMax,
	keepalive:  tunnel.KeepaliveSeconds,
	joinWait:   JoinedExtraWait,

	fallbackDial: FallbackDialTimeout,
}

// Connector is a configured connector, listening on the office network.
type Connector struct {
	cfg   Config
	t     timings
	log   *slog.Logger
	names nameSet
	host  string // endpoint host
	port  uint16 // endpoint UDP port
	bind  *clientBind
	dev   *device.Device
	tnet  *netstack.Net
	https net.Listener
	http  net.Listener

	streams atomic.Int64
	wsReady chan struct{} // a new fallback connection is attached
	ping    *netstack.PingConn
	seq     uint16

	refusedMu sync.Mutex
	refused   map[string]time.Time // name -> last logged

	allow  map[string]bool // office systems, normalized
	allowL []string        // the same, in the order given
	office net.Listener    // OfficePort on this connector's private address
}

// New checks cfg and opens the office listeners. Run starts the tunnel.
func New(cfg Config) (*Connector, error) {
	if cfg.ServerKey == (tunnel.PublicKey{}) {
		return nil, errors.New("the server's key is missing (HATCHYARD_SERVER_KEY)")
	}
	if cfg.PrivateKey == (tunnel.PrivateKey{}) {
		return nil, errors.New("this connector's own key is missing (HATCHYARD_KEY_FILE)")
	}
	if err := tunnel.ValidPeerAddr(cfg.Addr); err != nil {
		return nil, fmt.Errorf("this connector's address (HATCHYARD_ADDR) is wrong: %w", err)
	}
	host, port, err := splitEndpoint(cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	allow, allowL, err := parseAllow(cfg.Allow)
	if err != nil {
		return nil, err
	}
	if cfg.dialTarget == nil {
		d := &net.Dialer{Timeout: tunnel.OfficeDialTimeout}
		cfg.dialTarget = d.DialContext
	}
	names := newNameSet(cfg.AllowNames, cfg.AllowSuffixes)
	if names.empty() {
		return nil, errors.New("no app names are allowed (HATCHYARD_ALLOW_NAMES), so the connector would refuse every visitor")
	}
	if cfg.Mode == "" {
		cfg.Mode = ModeAuto
	}
	if cfg.FallbackURL == "" {
		cfg.FallbackURL = "wss://" + net.JoinHostPort(host, "443") + tunnel.WebSocketPath
		cfg.FallbackURL = strings.Replace(cfg.FallbackURL, ":443/", "/", 1)
	}
	if cfg.HTTPSListen == "" {
		cfg.HTTPSListen = ":443"
	}
	if cfg.HTTPListen == "" {
		cfg.HTTPListen = ":80"
	}
	t := defaultTimings
	if cfg.timing != nil {
		t = *cfg.timing
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	c := &Connector{cfg: cfg, t: t, log: log, names: names, host: host, port: port, allow: allow, allowL: allowL,
		wsReady: make(chan struct{}, 1), refused: map[string]time.Time{}}

	c.https, err = net.Listen("tcp", cfg.HTTPSListen)
	if err != nil {
		return nil, portTaken(cfg.HTTPSListen, err, "private app names need port 443")
	}
	c.http, err = net.Listen("tcp", cfg.HTTPListen)
	if err != nil {
		c.https.Close()
		return nil, portTaken(cfg.HTTPListen, err, "it sends visitors on to https")
	}
	tdev, tnet, err := netstack.CreateNetTUN([]netip.Addr{cfg.Addr}, nil, tunnel.MTU)
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("the connector's network could not start: %w", err)
	}
	c.tnet = tnet
	udpLocal := cfg.udpLocal
	if udpLocal == "" {
		udpLocal = ":0"
	}
	c.bind = newClientBind(udpLocal)
	// The device's own messages use words customers don't need; the
	// connector logs what matters itself.
	c.dev = device.NewDevice(tdev, c.bind, &device.Logger{Verbosef: device.DiscardLogf, Errorf: device.DiscardLogf})
	if err := c.dev.IpcSet(cfg.PrivateKey.UAPI()); err != nil {
		c.Close()
		return nil, errors.New("this connector's own key was refused; join again to get a new one")
	}
	c.office, err = tnet.ListenTCPAddrPort(netip.AddrPortFrom(cfg.Addr, tunnel.OfficePort))
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("the connector could not open its office port: %w", err)
	}
	return c, nil
}

func portTaken(addr string, err error, why string) error {
	if errors.Is(err, syscall.EADDRINUSE) || strings.Contains(err.Error(), "address already in use") ||
		strings.Contains(err.Error(), "Only one usage") {
		return fmt.Errorf("%s on this machine is already used by another program; stop that program or run the connector on another machine (%s)", addr, why)
	}
	if errors.Is(err, syscall.EACCES) || strings.Contains(err.Error(), "permission denied") {
		return fmt.Errorf("the connector may not listen on %s on this machine (%s). Run it with Docker exactly as the setup page shows, as root Docker (not rootless) and without the no-new-privileges setting: that setting, on the run line or in Docker's daemon.json, takes away the one permission the connector needs for ports 443 and 80", addr, why)
	}
	return fmt.Errorf("the connector could not listen on %s: %w", addr, err)
}

func splitEndpoint(ep string) (string, uint16, error) {
	ep = strings.TrimSpace(ep)
	if ep == "" {
		return "", 0, errors.New("the server's address is missing (HATCHYARD_ENDPOINT)")
	}
	host, portStr, err := net.SplitHostPort(ep)
	if err != nil {
		host, portStr = strings.Trim(ep, "[]"), strconv.Itoa(tunnel.UDPPort)
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || port == 0 || host == "" || strings.ContainsAny(host, "/ ") {
		return "", 0, fmt.Errorf("HATCHYARD_ENDPOINT %q is not a host name or host:port", ep)
	}
	return host, uint16(port), nil
}

// HTTPSAddr and HTTPAddr are where the office listeners actually listen.
func (c *Connector) HTTPSAddr() net.Addr { return c.https.Addr() }
func (c *Connector) HTTPAddr() net.Addr  { return c.http.Addr() }

// Status is the transport in use and the last handshake with the server.
func (c *Connector) Status() (tunnel.Transport, time.Time) {
	return c.bind.transport(), c.serverPeer().LastHandshake
}

// Run starts the tunnel and serves the office until ctx ends.
func (c *Connector) Run(ctx context.Context) error {
	defer c.https.Close()
	defer c.http.Close()
	if w := overlapWarning(localPrefixes()); w != "" {
		c.log.Warn(w)
	}
	defer c.dev.Close()
	if err := c.dev.Up(); err != nil {
		return fmt.Errorf("the connector could not open its network socket: %w", err)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(4)
	go func() { defer wg.Done(); c.serve(ctx, c.office, c.handleOffice) }()
	go func() { defer wg.Done(); c.serve(ctx, c.https, c.handleHTTPS) }()
	go func() { defer wg.Done(); c.serve(ctx, c.http, c.handleHTTP) }()
	go func() { defer wg.Done(); c.supervise(ctx) }()
	<-ctx.Done()
	c.https.Close()
	c.http.Close()
	c.office.Close()
	wg.Wait()
	return nil
}

// Close stops listening and the tunnel. A running Run returns once its
// context ends.
func (c *Connector) Close() error {
	c.https.Close()
	c.http.Close()
	if c.office != nil {
		c.office.Close()
	}
	if c.dev != nil {
		c.dev.Close()
	}
	return nil
}

func (c *Connector) serve(ctx context.Context, ln net.Listener, handle func(net.Conn)) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(tunnel.AcceptBackoff)
			continue
		}
		if c.streams.Add(1) > tunnel.MaxStreams {
			c.streams.Add(-1)
			conn.Close()
			continue
		}
		go func() {
			defer c.streams.Add(-1)
			handle(conn)
		}()
	}
}

// handleHTTPS forwards a browser's TLS stream, unopened, when the name it
// asks for is on the list.
func (c *Connector) handleHTTPS(lc net.Conn) {
	_ = lc.SetDeadline(time.Now().Add(HelloTimeout))
	name, head, err := peekServerName(lc)
	if err != nil {
		lc.Close()
		return
	}
	if !c.names.allows(name) {
		if c.shouldLogRefusal(name, time.Now()) {
			c.log.Info("refused a visitor asking for a name this connector does not serve", "name", name)
		}
		lc.Close()
		return
	}
	_ = lc.SetDeadline(time.Time{})
	sc, err := c.dialServer(tunnel.HTTPSPort)
	if err != nil {
		c.log.Warn("could not reach your Hatchyard server for a visitor; it is not connected right now", "name", name)
		lc.Close()
		return
	}
	if _, err := sc.Write(head); err != nil {
		sc.Close()
		lc.Close()
		return
	}
	tunnel.Pipe(lc, sc, tunnel.StreamIdle)
}

// handleHTTP passes plain HTTP on; the server answers with a redirect.
func (c *Connector) handleHTTP(lc net.Conn) {
	sc, err := c.dialServer(tunnel.HTTPPort)
	if err != nil {
		lc.Close()
		return
	}
	tunnel.Pipe(lc, sc, tunnel.StreamIdle)
}

func (c *Connector) dialServer(port uint16) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.t.serverDial)
	defer cancel()
	return c.tnet.DialContextTCPAddrPort(ctx, netip.AddrPortFrom(tunnel.ServerAddr, port))
}

// serverPeer is the device's view of the server: last handshake and
// byte counters.
func (c *Connector) serverPeer() tunnel.Peer {
	raw, err := c.dev.IpcGet()
	if err != nil {
		return tunnel.Peer{}
	}
	for _, p := range tunnel.ParsePeers(raw) {
		if p.PublicKey == c.cfg.ServerKey {
			return p
		}
	}
	return tunnel.Peer{}
}

// shouldLogRefusal limits refusal lines, so a busy office machine can't
// flood the log.
func (c *Connector) shouldLogRefusal(name string, now time.Time) bool {
	c.refusedMu.Lock()
	defer c.refusedMu.Unlock()
	if last, ok := c.refused[name]; ok && now.Sub(last) < RefusedLogEvery {
		return false
	}
	if len(c.refused) >= refusedLogNames {
		clear(c.refused)
	}
	c.refused[name] = now
	return true
}

// use switches to transport t and starts a fresh session over it, so the
// next handshake shows whether t works.
func (c *Connector) use(ctx context.Context, t tunnel.Transport) error {
	switch t {
	case tunnel.TransportUDP:
		server, err := c.resolve(ctx)
		if err != nil {
			return err
		}
		c.bind.useUDP(server)
	case tunnel.TransportWebSocket:
		c.bind.useWebSocket()
	}
	k := c.cfg.ServerKey.Hex()
	conf := "public_key=" + k + "\nremove=true\n" +
		"public_key=" + k + "\nendpoint=server\n" +
		"persistent_keepalive_interval=" + strconv.Itoa(c.t.keepalive) + "\n" +
		"replace_allowed_ips=true\nallowed_ip=" + netip.PrefixFrom(tunnel.ServerAddr, 32).String() + "\n"
	return c.dev.IpcSet(conf)
}

func (c *Connector) resolve(ctx context.Context) (netip.AddrPort, error) {
	if a, err := netip.ParseAddr(c.host); err == nil {
		return netip.AddrPortFrom(a.Unmap(), c.port), nil
	}
	ctx, cancel := context.WithTimeout(ctx, LookupTimeout)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", c.host)
	if err != nil || len(addrs) == 0 {
		return netip.AddrPort{}, fmt.Errorf("the server's name %s could not be looked up", c.host)
	}
	for _, a := range addrs {
		if a.Unmap().Is4() {
			return netip.AddrPortFrom(a.Unmap(), c.port), nil
		}
	}
	return netip.AddrPortFrom(addrs[0], c.port), nil
}

// supervise is the one place that picks the transport, so switches never
// race. It keeps the path working:
//   - auto starts on the fast path and takes the fallback when the fast
//     path doesn't answer within FirstHandshakeWait, or goes dead;
//   - while the fallback works, it tries the fast path every UDPRetryEvery;
//   - when nothing works, it pauses (RetryBackoffMin doubling to
//     RetryBackoffMax) and starts a new round from the fast path.
//
// udp and tcp modes do the same with their one transport.
func (c *Connector) supervise(ctx context.Context) {
	wsCtx, stopWS := context.WithCancel(ctx)
	defer stopWS()
	if c.cfg.Mode != ModeUDP {
		go c.keepFallback(wsCtx)
	}
	defer c.closeProbe()

	first := tunnel.TransportUDP
	if c.cfg.Mode == ModeTCP {
		first = tunnel.TransportWebSocket
	}
	var h pathHealth
	current := first
	// rearmed is whether the wait already restarted for a fallback
	// connection. A new connection restarts it again only when the one
	// before carried something back (rx grew since the last restart): a
	// fallback that accepts every connection and drops it would otherwise
	// restart the wait forever, and the lost server would never be
	// noticed.
	rearmed := false
	// joinGrace is the extra wait of a run that has just joined: the
	// tunnel may not know this key yet. It holds through the first round,
	// a fallback connection coming up included, and ends once the path
	// first works or the round fails.
	var joinGrace time.Duration
	if c.cfg.Joined {
		joinGrace = c.t.joinWait
	}
	start := func(t tunnel.Transport) {
		current = t
		c.switchTo(ctx, t)
		h.reset(time.Now())
		rearmed = false
		if t == tunnel.TransportWebSocket && !c.bind.hasWebSocket() {
			// The connection is still being dialed; its 5 s start when
			// wsReady arrives, so a slow dial is no false alarm.
			h.grace = c.t.fallbackDial
		}
		h.grace += joinGrace
	}
	start(first)
	connected, warned := false, false
	backoff := c.t.backoffMin
	var waitUntil time.Time
	lastUDPTry := time.Now()
	tick := time.NewTicker(c.t.tick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.wsReady:
			if current != tunnel.TransportWebSocket {
				continue
			}
			// Count what the old connection brought back since the last
			// tick before the switch below starts the counters again.
			p := c.serverPeer()
			_, _ = h.observe(time.Now(), p.LastHandshake, p.RxBytes, p.TxBytes, c.t)
			if rearmed && !h.lastRx.After(h.since) {
				c.switchTo(ctx, tunnel.TransportWebSocket) // the new connection, judged by the same wait
				continue
			}
			start(tunnel.TransportWebSocket) // a fresh session over the new connection
			rearmed = true
			continue
		case <-tick.C:
		}
		now := time.Now()
		p := c.serverPeer()
		v, probe := h.observe(now, p.LastHandshake, p.RxBytes, p.TxBytes, c.t)
		if probe {
			c.probe()
		}
		switch v {
		case working:
			joinGrace = 0
			waitUntil, backoff = time.Time{}, c.t.backoffMin
			if !connected {
				connected, warned = true, false
				c.log.Info(connectedWords(current))
			}
			if c.cfg.Mode == ModeAuto && current == tunnel.TransportWebSocket && now.Sub(lastUDPTry) >= c.t.udpRetry {
				lastUDPTry = now
				if c.tryUDP(ctx, &h) {
					current = tunnel.TransportUDP
					c.log.Info(connectedWords(current))
				} else {
					start(tunnel.TransportWebSocket) // back, quietly: it worked a moment ago
				}
			}
		case failed:
			joinGrace = 0 // past the join's wait: the tunnel has read the gateway by now
			if connected {
				connected = false
				c.log.Warn("lost the connection to your Hatchyard server; trying again")
			}
			if !waitUntil.IsZero() {
				if now.Before(waitUntil) {
					continue // the device keeps trying meanwhile
				}
				waitUntil = time.Time{}
				lastUDPTry = now
				start(first)
				continue
			}
			if c.cfg.Mode == ModeAuto && current == tunnel.TransportUDP {
				c.log.Info("the fast path is not answering; switching to the fallback on port 443")
				start(tunnel.TransportWebSocket)
				continue
			}
			// Every transport of this round failed.
			if !warned {
				warned = true
				c.log.Warn(notConnectedWords(c.cfg.Mode, c.host))
			}
			waitUntil = now.Add(backoff)
			backoff = min(backoff*2, c.t.backoffMax)
		}
	}
}

func (c *Connector) switchTo(ctx context.Context, t tunnel.Transport) {
	if err := c.use(ctx, t); err != nil {
		c.log.Warn("could not start the connection to your Hatchyard server; trying again")
		c.log.Debug("start failed", "err", err)
	}
}

// tryUDP moves to the fast path and waits up to firstWait for it to
// answer. h is reset for the new session.
func (c *Connector) tryUDP(ctx context.Context, h *pathHealth) bool {
	c.switchTo(ctx, tunnel.TransportUDP)
	h.reset(time.Now())
	deadline := time.Now().Add(c.t.firstWait)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(c.t.tick / 4):
		}
		p := c.serverPeer()
		if v, _ := h.observe(time.Now(), p.LastHandshake, p.RxBytes, p.TxBytes, c.t); v == working {
			return true
		}
	}
	return false
}

// probe pings the server's address through the tunnel. The answer shows
// up in the device's rx counter; it is read and dropped.
func (c *Connector) probe() {
	if c.ping == nil {
		pc, err := c.tnet.DialPingAddr(c.cfg.Addr, tunnel.ServerAddr)
		if err != nil {
			return
		}
		c.ping = pc
		go func() {
			buf := make([]byte, 1500)
			for {
				if _, err := pc.Read(buf); err != nil {
					return
				}
			}
		}()
	}
	c.seq++
	msg := icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: 1, Seq: int(c.seq), Data: []byte("hatchyard")}}
	if b, err := msg.Marshal(nil); err == nil {
		_, _ = c.ping.Write(b)
	}
}

func (c *Connector) closeProbe() {
	if c.ping != nil {
		c.ping.Close()
	}
}

// keepFallback keeps one WebSocket open to the server while the fallback
// is in use, reconnecting with a growing pause when it drops. It never
// switches transports itself: it tells supervise a connection is ready.
func (c *Connector) keepFallback(ctx context.Context) {
	pause := c.t.backoffMin
	for ctx.Err() == nil {
		if c.bind.transport() != tunnel.TransportWebSocket {
			select {
			case <-ctx.Done():
				return
			case <-time.After(c.t.tick / 4):
			}
			continue
		}
		dctx, cancel := context.WithTimeout(ctx, FallbackDialTimeout)
		h := http.Header{"User-Agent": {"hatchyard-connector/" + c.cfg.Version}}
		ws, resp, err := websocket.DefaultDialer.DialContext(dctx, c.cfg.FallbackURL, h)
		cancel()
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		if err != nil {
			c.log.Debug("fallback dial failed", "address", c.cfg.FallbackURL, "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(pause):
			}
			pause = min(pause*2, c.t.backoffMax)
			continue
		}
		pause = c.t.backoffMin
		c.bind.attach(ws, ctx.Done(), func() {
			select {
			case c.wsReady <- struct{}{}:
			default:
			}
		})
	}
}

func connectedWords(t tunnel.Transport) string {
	if t == tunnel.TransportWebSocket {
		return "connected through the fallback"
	}
	return "connected over the fast path"
}

func notConnectedWords(m Mode, host string) string {
	switch m {
	case ModeUDP:
		return "not connected: your Hatchyard server at " + host + " does not answer on the fast path. Check that outgoing UDP port " +
			strconv.Itoa(tunnel.UDPPort) + " is open, or set HATCHYARD_TRANSPORT=auto."
	case ModeTCP:
		return "not connected: the fallback to your Hatchyard server at " + host + " does not answer. Check that this machine can open https sites."
	}
	return "not connected to your Hatchyard server at " + host + "; trying again"
}
