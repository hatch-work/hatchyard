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
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"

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

const (
	// FirstHandshakeWait is how long the fast path gets to answer before
	// auto mode switches to the fallback.
	FirstHandshakeWait = 5 * time.Second

	// UDPRetryEvery is how often auto mode tries the fast path again while
	// on the fallback.
	UDPRetryEvery = 10 * time.Minute

	// RekeyAfter is how old a session gets before a new handshake, and
	// HandshakeRetry the wait between handshake attempts.
	RekeyAfter     = 2 * time.Minute
	HandshakeRetry = 5 * time.Second

	// MissedHandshakes: after this many unanswered handshakes on the fast
	// path, auto mode switches to the fallback.
	MissedHandshakes = 3

	// HelloTimeout bounds the wait for a browser's TLS hello.
	HelloTimeout = 10 * time.Second

	// ServerDialTimeout bounds each stream's dial to the server.
	ServerDialTimeout = 10 * time.Second

	// wsDialTimeout bounds each fallback connection attempt.
	wsDialTimeout = 15 * time.Second
)

// Config is what the connector needs. Joining, which fills it in, is a
// separate step.
type Config struct {
	ServerKey  tunnel.PublicKey  // the server's public key
	Endpoint   string            // host, or host:port; the UDP port defaults to tunnel.UDPPort
	PrivateKey tunnel.PrivateKey // this connector's own key
	Addr       netip.Addr        // this connector's address on the private network
	Mode       Mode
	AllowNames []string // the app names it forwards; everything else is refused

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
	timing   *timings
}

type timings struct {
	firstWait, udpRetry, stale, tick, serverDial time.Duration
}

var defaultTimings = timings{
	firstWait:  FirstHandshakeWait,
	udpRetry:   UDPRetryEvery,
	stale:      RekeyAfter + MissedHandshakes*HandshakeRetry,
	tick:       time.Second,
	serverDial: ServerDialTimeout,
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
	mu      sync.Mutex
	since   time.Time // when the current transport was chosen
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
	names := newNameSet(cfg.AllowNames)
	if len(names) == 0 {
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
	c := &Connector{cfg: cfg, t: t, log: log, names: names, host: host, port: port}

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
	return c, nil
}

func portTaken(addr string, err error, why string) error {
	if errors.Is(err, syscall.EADDRINUSE) || strings.Contains(err.Error(), "address already in use") ||
		strings.Contains(err.Error(), "Only one usage") {
		return fmt.Errorf("%s on this machine is already used by another program; stop that program or run the connector on another machine (%s)", addr, why)
	}
	if errors.Is(err, syscall.EACCES) || strings.Contains(err.Error(), "permission denied") {
		return fmt.Errorf("the connector may not listen on %s on this machine (%s); run it with Docker as the setup page shows", addr, why)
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
	return c.bind.transport(), c.lastHandshake()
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
	wg.Add(3)
	go func() { defer wg.Done(); c.serve(ctx, c.https, c.handleHTTPS) }()
	go func() { defer wg.Done(); c.serve(ctx, c.http, c.handleHTTP) }()
	go func() { defer wg.Done(); c.supervise(ctx) }()
	<-ctx.Done()
	c.https.Close()
	c.http.Close()
	wg.Wait()
	return nil
}

// Close stops listening and the tunnel. A running Run returns once its
// context ends.
func (c *Connector) Close() error {
	c.https.Close()
	c.http.Close()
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
			time.Sleep(100 * time.Millisecond)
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
		c.log.Info("refused a visitor asking for a name this connector does not serve", "name", name)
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
	tunnel.Pipe(lc, sc)
}

// handleHTTP passes plain HTTP on; the server answers with a redirect.
func (c *Connector) handleHTTP(lc net.Conn) {
	sc, err := c.dialServer(tunnel.HTTPPort)
	if err != nil {
		lc.Close()
		return
	}
	tunnel.Pipe(lc, sc)
}

func (c *Connector) dialServer(port uint16) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.t.serverDial)
	defer cancel()
	return c.tnet.DialContextTCPAddrPort(ctx, netip.AddrPortFrom(tunnel.ServerAddr, port))
}

func (c *Connector) lastHandshake() time.Time {
	raw, err := c.dev.IpcGet()
	if err != nil {
		return time.Time{}
	}
	for _, p := range tunnel.ParsePeers(raw) {
		if p.PublicKey == c.cfg.ServerKey {
			return p.LastHandshake
		}
	}
	return time.Time{}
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
	c.mu.Lock()
	c.since = time.Now()
	c.mu.Unlock()
	k := c.cfg.ServerKey.Hex()
	conf := "public_key=" + k + "\nremove=true\n" +
		"public_key=" + k + "\nendpoint=server\n" +
		"persistent_keepalive_interval=" + strconv.Itoa(tunnel.KeepaliveSeconds) + "\n" +
		"replace_allowed_ips=true\nallowed_ip=" + netip.PrefixFrom(tunnel.ServerAddr, 32).String() + "\n"
	return c.dev.IpcSet(conf)
}

func (c *Connector) resolve(ctx context.Context) (netip.AddrPort, error) {
	if a, err := netip.ParseAddr(c.host); err == nil {
		return netip.AddrPortFrom(a.Unmap(), c.port), nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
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

// handshakeSince reports whether a handshake happened after the current
// transport was chosen.
func (c *Connector) handshakeSince() (time.Time, bool) {
	c.mu.Lock()
	since := c.since
	c.mu.Unlock()
	hs := c.lastHandshake()
	return hs, !hs.IsZero() && !hs.Before(since)
}

// supervise picks the transport and keeps it working:
//   - auto tries the fast path, and takes the fallback when the fast path
//     gives no handshake within FirstHandshakeWait;
//   - on the fallback it tries the fast path again every UDPRetryEvery;
//   - on the fast path it switches to the fallback after MissedHandshakes
//     unanswered handshakes.
func (c *Connector) supervise(ctx context.Context) {
	wsCtx, stopWS := context.WithCancel(ctx)
	defer stopWS()
	if c.cfg.Mode != ModeUDP {
		go c.keepFallback(wsCtx)
	}

	start := tunnel.TransportUDP
	if c.cfg.Mode == ModeTCP {
		start = tunnel.TransportWebSocket
	}
	current := c.switchTo(ctx, start)
	connected, warned := false, false
	lastUDPTry := time.Now()
	tick := time.NewTicker(c.t.tick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		hs, fresh := c.handshakeSince()
		waited := time.Since(c.sinceTime())
		switch {
		case fresh && time.Since(hs) < c.t.stale:
			if !connected {
				connected, warned = true, false
				c.log.Info(connectedWords(current))
			}
		case fresh || waited >= c.t.firstWait:
			// This transport stopped answering, or never did.
			if connected {
				connected = false
				c.log.Warn("lost the connection to your Hatchyard server; trying again")
			}
			if c.cfg.Mode == ModeAuto && current == tunnel.TransportUDP {
				c.log.Info("the fast path is not answering; switching to the fallback on port 443")
				current = c.switchTo(ctx, tunnel.TransportWebSocket)
				lastUDPTry = time.Now()
				continue
			}
			if !warned {
				warned = true
				c.log.Warn(notConnectedWords(c.cfg.Mode, c.host))
			}
			if waited >= c.t.stale {
				current = c.switchTo(ctx, current) // start a fresh session
			}
		}
		if c.cfg.Mode == ModeAuto && current == tunnel.TransportWebSocket && connected && time.Since(lastUDPTry) >= c.t.udpRetry {
			lastUDPTry = time.Now()
			if c.tryUDP(ctx) {
				current = tunnel.TransportUDP
				c.log.Info(connectedWords(current))
			} else {
				// Back to the fallback, quietly: it was working a moment ago.
				current = c.switchTo(ctx, tunnel.TransportWebSocket)
			}
		}
	}
}

func (c *Connector) sinceTime() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.since
}

func (c *Connector) switchTo(ctx context.Context, t tunnel.Transport) tunnel.Transport {
	if err := c.use(ctx, t); err != nil {
		c.log.Warn("could not start the connection: " + err.Error())
	}
	return t
}

// tryUDP moves to the fast path and waits up to firstWait for it to answer.
func (c *Connector) tryUDP(ctx context.Context) bool {
	if err := c.use(ctx, tunnel.TransportUDP); err != nil {
		return false
	}
	deadline := time.Now().Add(c.t.firstWait)
	for time.Now().Before(deadline) {
		if _, ok := c.handshakeSince(); ok {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(c.t.tick / 4):
		}
	}
	return false
}

// keepFallback keeps one WebSocket open to the server while the fallback
// is in use, reconnecting with a growing pause when it drops.
func (c *Connector) keepFallback(ctx context.Context) {
	pause := time.Second
	for ctx.Err() == nil {
		if c.bind.transport() != tunnel.TransportWebSocket {
			select {
			case <-ctx.Done():
				return
			case <-time.After(c.t.tick / 4):
			}
			continue
		}
		dctx, cancel := context.WithTimeout(ctx, wsDialTimeout)
		h := http.Header{"User-Agent": {"hatchyard-connector/" + c.cfg.Version}}
		ws, resp, err := websocket.DefaultDialer.DialContext(dctx, c.cfg.FallbackURL, h)
		cancel()
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		if err != nil {
			c.log.Warn("could not open the fallback connection to your Hatchyard server", "address", c.cfg.FallbackURL, "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(pause):
			}
			pause = min(pause*2, time.Minute)
			continue
		}
		pause = time.Second
		// Once attached, start a fresh session over the new connection
		// rather than waiting for the device's next retry.
		c.bind.attach(ws, ctx.Done(), func() {
			if c.bind.transport() == tunnel.TransportWebSocket {
				_ = c.use(ctx, tunnel.TransportWebSocket)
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
