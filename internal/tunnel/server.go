// Package tunnel is the server side of the private network: a userspace
// WireGuard device on gVisor's netstack, reached over UDP or, where UDP is
// blocked, over a WebSocket fallback. It has no kernel interface and needs
// no privileges.
//
// Deny by default: the device forwards nothing. The only things a connected
// device can reach are two listeners on the server's own address: :443,
// piped to one upstream (Traefik's tunnel entrypoint) behind a PROXY v2
// header naming the device's address, and :80, which redirects to https.
package tunnel

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

const (
	// MTU of the tunnel's interfaces on both sides.
	MTU = 1420

	// HTTPSPort and HTTPPort are the two ports the server's address answers.
	HTTPSPort = 443
	HTTPPort  = 80

	// ConnectedWindow: a device whose last handshake is younger than this
	// counts as connected. Devices re-handshake every two minutes while
	// they keep the tunnel alive.
	ConnectedWindow = 3 * time.Minute

	// KeepaliveSeconds is how often a connector sends a keepalive, so its
	// NAT mapping and the fallback connection stay open.
	KeepaliveSeconds = 25

	// UpstreamDialTimeout bounds the dial to the upstream for each stream.
	UpstreamDialTimeout = 10 * time.Second

	// MaxStreams caps the TCP streams open through the server at once.
	MaxStreams = 8192
)

// Config is what the server side needs.
type Config struct {
	// PrivateKey is the server's key; see LoadKey.
	PrivateKey PrivateKey
	// UDPAddr is where the UDP transport listens, by default ":51830".
	UDPAddr string
	// Upstream receives every stream to ServerAddr:443, as host:port.
	Upstream string
	// Logger gets errors in plain words. It never gets keys.
	Logger *slog.Logger
}

// Peer is a snapshot of one device.
type Peer struct {
	PublicKey     PublicKey
	Addr          netip.Addr
	LastHandshake time.Time // zero when it never connected
	Transport     Transport // how it was last seen; empty when never
}

// Connected reports whether the device's last handshake is younger than
// ConnectedWindow at now.
func (p Peer) Connected(now time.Time) bool {
	return !p.LastHandshake.IsZero() && now.Sub(p.LastHandshake) < ConnectedWindow
}

// Server is the running server side.
type Server struct {
	cfg  Config
	log  *slog.Logger
	pub  PublicKey
	bind *serverBind
	dev  *device.Device
	tnet *netstack.Net

	mu    sync.Mutex
	peers map[PublicKey]netip.Addr

	https   net.Listener
	http    *http.Server
	streams atomic.Int64
	wg      sync.WaitGroup
	closing atomic.Bool
}

// New starts the device and its two listeners.
func New(cfg Config) (*Server, error) {
	if cfg.Upstream == "" {
		return nil, errors.New("the tunnel needs an upstream address (host:port) for its HTTPS streams")
	}
	if cfg.PrivateKey == (PrivateKey{}) {
		return nil, errors.New("the tunnel needs its private key")
	}
	if cfg.UDPAddr == "" {
		cfg.UDPAddr = ":" + strconv.Itoa(UDPPort)
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	tdev, tnet, err := netstack.CreateNetTUN([]netip.Addr{ServerAddr}, nil, MTU)
	if err != nil {
		return nil, fmt.Errorf("the tunnel's network could not start: %w", err)
	}
	s := &Server{
		cfg:   cfg,
		log:   log,
		pub:   cfg.PrivateKey.Public(),
		bind:  newServerBind(cfg.UDPAddr),
		tnet:  tnet,
		peers: map[PublicKey]netip.Addr{},
	}
	s.dev = device.NewDevice(tdev, s.bind, deviceLogger(log))
	if err := s.dev.IpcSet(cfg.PrivateKey.UAPI()); err != nil {
		s.dev.Close()
		return nil, errors.New("the tunnel's private key was refused")
	}
	if err := s.dev.Up(); err != nil {
		s.dev.Close()
		return nil, fmt.Errorf("the tunnel could not listen on UDP %s: %w", cfg.UDPAddr, err)
	}
	s.https, err = tnet.ListenTCPAddrPort(netip.AddrPortFrom(ServerAddr, HTTPSPort))
	if err != nil {
		s.dev.Close()
		return nil, fmt.Errorf("the tunnel could not listen on its HTTPS port: %w", err)
	}
	ln80, err := tnet.ListenTCPAddrPort(netip.AddrPortFrom(ServerAddr, HTTPPort))
	if err != nil {
		s.https.Close()
		s.dev.Close()
		return nil, fmt.Errorf("the tunnel could not listen on its HTTP port: %w", err)
	}
	s.http = &http.Server{
		Handler:           http.HandlerFunc(redirectToHTTPS),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       time.Minute,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelDebug),
	}
	s.wg.Add(2)
	go func() { defer s.wg.Done(); s.acceptHTTPS() }()
	go func() { defer s.wg.Done(); _ = s.http.Serve(ln80) }()
	return s, nil
}

func deviceLogger(log *slog.Logger) *device.Logger {
	return &device.Logger{
		Verbosef: device.DiscardLogf,
		Errorf: func(format string, args ...any) {
			log.Warn("tunnel: " + fmt.Sprintf(format, args...))
		},
	}
}

// PublicKey is the server's public key, which devices need.
func (s *Server) PublicKey() PublicKey { return s.pub }

// UDPAddr is where the UDP transport actually listens.
func (s *Server) UDPAddr() (net.Addr, error) { return s.bind.udpLocalAddr() }

// WebSocketHandler serves the fallback. Mount it at WebSocketPath.
func (s *Server) WebSocketHandler() http.Handler { return s.bind }

// SetPeer adds a device, or changes its address, live. Its AllowedIPs is
// exactly addr/32, so it can only ever send from that address.
func (s *Server) SetPeer(pub PublicKey, addr netip.Addr) error {
	if pub == (PublicKey{}) {
		return errors.New("a device needs a public key")
	}
	if err := ValidPeerAddr(addr); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, a := range s.peers {
		if a == addr && k != pub {
			return fmt.Errorf("%s already belongs to another device", addr)
		}
	}
	conf := "public_key=" + pub.Hex() + "\nreplace_allowed_ips=true\nallowed_ip=" + netip.PrefixFrom(addr, 32).String() + "\n"
	if err := s.dev.IpcSet(conf); err != nil {
		return fmt.Errorf("the device could not be added: %w", err)
	}
	s.peers[pub] = addr
	return nil
}

// RemovePeer removes a device live. It can't reach anything afterwards.
func (s *Server) RemovePeer(pub PublicKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.peers[pub]; !ok {
		return nil
	}
	if err := s.dev.IpcSet("public_key=" + pub.Hex() + "\nremove=true\n"); err != nil {
		return fmt.Errorf("the device could not be removed: %w", err)
	}
	delete(s.peers, pub)
	return nil
}

// Peers is a snapshot of every device, sorted by address.
func (s *Server) Peers() ([]Peer, error) {
	raw, err := s.dev.IpcGet()
	if err != nil {
		return nil, err
	}
	peers := ParsePeers(raw)
	sort.Slice(peers, func(i, j int) bool { return peers[i].Addr.Less(peers[j].Addr) })
	return peers, nil
}

// ParsePeers reads a device's text state. Lines before the first
// public_key belong to the device itself (its private key among them) and
// are skipped without being kept anywhere.
func ParsePeers(raw string) []Peer {
	var out []Peer
	var cur *Peer
	var sec, nsec int64
	flush := func() {
		if cur == nil {
			return
		}
		if sec != 0 || nsec != 0 {
			cur.LastHandshake = time.Unix(sec, nsec)
		}
		out = append(out, *cur)
	}
	sc := bufio.NewScanner(strings.NewReader(raw))
	for sc.Scan() {
		key, value, ok := strings.Cut(sc.Text(), "=")
		if !ok {
			continue
		}
		if key == "public_key" {
			flush()
			cur, sec, nsec = &Peer{}, 0, 0
			if b, err := hexKey(value); err == nil {
				cur.PublicKey = PublicKey(b)
			}
			continue
		}
		if cur == nil {
			continue
		}
		switch key {
		case "endpoint":
			cur.Transport = transportOf(value)
		case "allowed_ip":
			if p, err := netip.ParsePrefix(value); err == nil && p.Bits() == 32 {
				cur.Addr = p.Addr()
			}
		case "last_handshake_time_sec":
			sec, _ = strconv.ParseInt(value, 10, 64)
		case "last_handshake_time_nsec":
			nsec, _ = strconv.ParseInt(value, 10, 64)
		}
	}
	flush()
	return out
}

func (s *Server) peerAddr(a netip.Addr) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, pa := range s.peers {
		if pa == a {
			return true
		}
	}
	return false
}

func (s *Server) acceptHTTPS() {
	for {
		c, err := s.https.Accept()
		if err != nil {
			if s.closing.Load() {
				return
			}
			s.log.Warn("tunnel: accepting a stream failed", "err", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if s.streams.Add(1) > MaxStreams {
			s.streams.Add(-1)
			c.Close()
			continue
		}
		// Streams aren't waited for on Close: closing the device ends them.
		go func() {
			defer s.streams.Add(-1)
			s.forward(c)
		}()
	}
}

// forward sends one stream to the upstream behind a PROXY v2 header that
// names the device's tunnel address as the client.
func (s *Server) forward(c net.Conn) {
	src, ok := addrPort(c.RemoteAddr())
	if !ok || !s.peerAddr(src.Addr()) {
		// The device layer already drops packets from a source other than
		// the device's own address; this is the second lock on that door.
		c.Close()
		return
	}
	dst, _ := addrPort(c.LocalAddr())
	header, err := proxyV2Header(src, dst)
	if err != nil {
		c.Close()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), UpstreamDialTimeout)
	defer cancel()
	var d net.Dialer
	up, err := d.DialContext(ctx, "tcp", s.cfg.Upstream)
	if err != nil {
		s.log.Warn("tunnel: the upstream did not answer", "upstream", s.cfg.Upstream, "err", err)
		c.Close()
		return
	}
	if _, err := up.Write(header); err != nil {
		up.Close()
		c.Close()
		return
	}
	Pipe(c, up)
}

func addrPort(a net.Addr) (netip.AddrPort, bool) {
	ta, ok := a.(*net.TCPAddr)
	if !ok {
		return netip.AddrPort{}, false
	}
	ap := ta.AddrPort()
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), true
}

// redirectToHTTPS answers every plain HTTP request with a permanent
// redirect to the same host and path over https.
func redirectToHTTPS(w http.ResponseWriter, r *http.Request) {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "" {
		http.Error(w, "This address needs a host name.", http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "https://"+host+r.URL.RequestURI(), http.StatusPermanentRedirect)
}

// Close stops everything.
func (s *Server) Close() error {
	s.closing.Store(true)
	s.https.Close()
	s.http.Close()
	s.bind.shutdown()
	s.dev.Close()
	s.wg.Wait()
	return nil
}
