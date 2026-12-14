// Package tunnel is the server side of the private network: a userspace
// WireGuard device on gVisor's netstack, reached over UDP or, where UDP is
// blocked, over a WebSocket fallback. It has no kernel interface and needs
// no privileges.
//
// Deny by default: the device forwards nothing, to other devices or
// anywhere else. The only services a connected device can use are three
// listeners on the server's own address:
//   - :443, piped to one upstream (Traefik's tunnel entrypoint) behind a
//     PROXY v2 header naming the device's address;
//   - :80, which redirects to https;
//   - :53, a resolver for the device's own workspace (dns.go).
//
// The other way, the server reaches office systems only through a
// connector's OfficePort, which allows only the targets the customer
// listed on the connector (office.go). netstack's own protocol handling
// still answers on the server's address: ICMP echo, a TCP reset on other
// ports and an ICMP unreachable for UDP. None of it reaches anything else.
//
// Deployment requirement: run the tunnel pod with dnsPolicy: Default, so
// its resolv.conf names the node's resolver and not the cluster's CoreDNS.
// The resolver already never forwards the cluster domain, single labels,
// reverse names of private ranges or unusual record types (dns.go); the
// policy is the second wall, so no device can read cluster names even if
// the cluster domain isn't the default. Where there is no resolv.conf,
// --dns-upstream is required.
//
// Deployment requirement: the fallback's plain HTTP listener (default
// :8080) must be reachable only by Traefik. A NetworkPolicy in kube-system
// admits that port from Traefik's pods alone, the same way as for
// Traefik's :8444 tunnel entrypoint. Only then may the pod network be
// passed as a trusted proxy: without the policy, any pod could set
// X-Forwarded-For and use up another office's fallback connections.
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
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

// Config is what the server side needs.
type Config struct {
	// PrivateKey is the server's key; see LoadKey.
	PrivateKey PrivateKey
	// UDPAddr is where the UDP transport listens, by default ":51830".
	UDPAddr string
	// Upstream receives every stream to ServerAddr:443, as host:port.
	Upstream string
	// TrustedProxies are the proxies in front of the fallback (Traefik)
	// whose X-Forwarded-For names the real client, for the per-source cap.
	TrustedProxies []netip.Prefix
	// Logger gets errors in plain words. It never gets keys.
	Logger *slog.Logger

	// SourceAllowed says whether a connection to an office listener comes
	// from inside that workspace (the cluster work checks the caller's pod
	// namespace). Nil refuses everything.
	SourceAllowed func(remote netip.AddrPort, workspace string) bool
	// DNSUpstream is where the tunnel's resolver sends names that aren't
	// private, as host:port. Empty means it answers only private names.
	DNSUpstream string
	// NoForwardDomains are never forwarded, nor any name under them. They
	// add to NoForwardBuiltIn, which always applies: list the cluster's
	// domain here if it isn't cluster.local.
	NoForwardDomains []string

	// For tests: shorter limits, a clock and the resolv.conf path. Zero
	// means the constant.
	resolvConf   string
	dnsWorkers   int
	clock        func() time.Time
	officeDial   time.Duration
	officeCap    int
	dnsRate      float64
	dnsBurst     int
	streamIdle   time.Duration
	perDevice    int
	handshakeDue time.Duration
}

// Peer is a snapshot of one device.
type Peer struct {
	PublicKey     PublicKey
	Addr          netip.Addr
	LastHandshake time.Time // zero when it never connected
	Transport     Transport // how it was last seen; empty when never
	RxBytes       uint64    // bytes received from it, since it was added
	TxBytes       uint64    // bytes sent to it, since it was added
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

	mu      sync.Mutex
	devices map[PublicKey]Device
	names   map[string]map[string]bool // workspace -> private names
	office  map[officeKey]net.Listener
	ostream map[string]int // workspace -> open office streams

	https      net.Listener
	http       *http.Server
	dnsUDP     net.PacketConn
	dnsTCP     net.Listener
	dnsLim     dnsLimiters
	dnsWork    chan struct{}                          // UDP queries being answered
	dnsConns   map[netip.Addr]int                     // open TCP connections per device, under dnsLim.mu
	dnsBusy    map[netip.Addr]int                     // queries in flight per device, under dnsLim.mu
	dnsBusyWS  map[string]int                         // queries in flight per workspace, under dnsLim.mu
	refusedLog map[string]time.Time                   // office refusals logged, under mu
	ostreams   map[PublicKey]map[*officeConn]struct{} // office streams per connector, under mu
	wg         sync.WaitGroup
	closing    atomic.Bool

	smu      sync.Mutex
	streams  map[netip.Addr]map[*stream]struct{}
	nstreams int
	refused  atomic.Int64 // streams refused for an unknown source
}

// stream is one forwarded connection: the device's side and the upstream's.
type stream struct {
	mu     sync.Mutex
	c, up  net.Conn
	closed bool
}

func (st *stream) setUpstream(up net.Conn) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return false
	}
	st.up = up
	return true
}

func (st *stream) close() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.closed = true
	st.c.Close()
	if st.up != nil {
		st.up.Close()
	}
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
	noForward := append([]string(nil), NoForwardBuiltIn...)
	for _, d := range cfg.NoForwardDomains {
		if d = dnsName(d); d != "" {
			noForward = append(noForward, d)
		}
	}
	cfg.NoForwardDomains = noForward
	if cfg.DNSUpstream == "" {
		path := cfg.resolvConf
		if path == "" {
			path = ResolvConf
		}
		b, _ := os.ReadFile(path)
		if cfg.DNSUpstream = resolvConfUpstream(string(b)); cfg.DNSUpstream == "" {
			return nil, fmt.Errorf("the tunnel's name resolver has nowhere to send names other than the workspace's own: "+
				"%s names no resolver; set --dns-upstream (HATCHYARD_TUNNEL_DNS_UPSTREAM) to one, as host:port. "+
				"It is needed wherever there is no %s, such as on Windows. "+
				"Without it, people on the VPN could not reach any other website", path, ResolvConf)
		}
	}
	if cfg.streamIdle == 0 {
		cfg.streamIdle = StreamIdle
	}
	if cfg.perDevice == 0 {
		cfg.perDevice = MaxStreamsPerDevice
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
		cfg:        cfg,
		log:        log,
		pub:        cfg.PrivateKey.Public(),
		bind:       newServerBind(cfg.UDPAddr, cfg.PrivateKey.Public(), cfg.TrustedProxies),
		tnet:       tnet,
		devices:    map[PublicKey]Device{},
		names:      map[string]map[string]bool{},
		office:     map[officeKey]net.Listener{},
		ostream:    map[string]int{},
		refusedLog: map[string]time.Time{},
		ostreams:   map[PublicKey]map[*officeConn]struct{}{},
		streams:    map[netip.Addr]map[*stream]struct{}{},
	}
	if cfg.handshakeDue != 0 {
		s.bind.handshakeDeadline = cfg.handshakeDue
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
	if err := s.startDNS(); err != nil {
		ln80.Close()
		s.https.Close()
		s.dev.Close()
		return nil, fmt.Errorf("the tunnel could not start its name resolver: %w", err)
	}
	s.http = &http.Server{
		Handler:           http.HandlerFunc(redirectToHTTPS),
		ReadHeaderTimeout: ReadHeaderTimeout,
		IdleTimeout:       HTTPIdleTimeout,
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

// SetPeer adds a connector with no workspace, for testing by hand. See
// SetDevice.
func (s *Server) SetPeer(pub PublicKey, addr netip.Addr) error {
	return s.SetDevice(Device{PublicKey: pub, Addr: addr, Kind: KindConnector})
}

// SetDevice adds a device, or changes it, live. Its AllowedIPs is exactly
// its address/32, so it can only ever send from that address.
func (s *Server) SetDevice(d Device) error {
	if d.PublicKey == (PublicKey{}) {
		return errors.New("a device needs a public key")
	}
	if err := ValidPeerAddr(d.Addr); err != nil {
		return err
	}
	if d.Kind != KindConnector && d.Kind != KindPerson {
		return fmt.Errorf("a device is a %s or a %s", KindConnector, KindPerson)
	}
	s.mu.Lock()
	for k, o := range s.devices {
		if o.Addr == d.Addr && k != d.PublicKey {
			s.mu.Unlock()
			return fmt.Errorf("%s already belongs to another device", d.Addr)
		}
	}
	conf := "public_key=" + d.PublicKey.Hex() + "\nreplace_allowed_ips=true\nallowed_ip=" + netip.PrefixFrom(d.Addr, 32).String() + "\n"
	if err := s.dev.IpcSet(conf); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("the device could not be added: %w", err)
	}
	old, had := s.devices[d.PublicKey]
	s.devices[d.PublicKey] = d
	s.mu.Unlock()
	// A device that moved keeps nothing of where it was: its streams from
	// the old address or the old workspace end.
	if had && (old.Addr != d.Addr || old.Workspace != d.Workspace) {
		s.closeStreams(func(a netip.Addr) bool { return a == old.Addr })
		s.closeOffice(d.PublicKey)
	}
	return nil
}

// RemovePeer removes a device live and ends its open streams. It can't
// reach anything afterwards.
func (s *Server) RemovePeer(pub PublicKey) error {
	s.mu.Lock()
	d, ok := s.devices[pub]
	addr := d.Addr
	if !ok {
		s.mu.Unlock()
		return nil
	}
	if err := s.dev.IpcSet("public_key=" + pub.Hex() + "\nremove=true\n"); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("the device could not be removed: %w", err)
	}
	delete(s.devices, pub)
	s.mu.Unlock()
	s.closeStreams(func(a netip.Addr) bool { return a == addr })
	s.closeOffice(pub)
	return nil
}

// closeStreams ends every stream whose device address matches.
func (s *Server) closeStreams(match func(netip.Addr) bool) {
	var victims []*stream
	s.smu.Lock()
	for a, set := range s.streams {
		if match(a) {
			for st := range set {
				victims = append(victims, st)
			}
		}
	}
	s.smu.Unlock()
	for _, st := range victims {
		st.close()
	}
}

// track registers a stream from addr within the caps, or says no.
func (s *Server) track(addr netip.Addr, st *stream) bool {
	s.smu.Lock()
	defer s.smu.Unlock()
	// Checked again under smu: RemovePeer and Close sweep streams under
	// smu after their change, so a stream is either refused here or swept.
	if s.closing.Load() || !s.peerAddr(addr) {
		return false
	}
	if s.nstreams >= MaxStreams || len(s.streams[addr]) >= s.cfg.perDevice {
		return false
	}
	if s.streams[addr] == nil {
		s.streams[addr] = map[*stream]struct{}{}
	}
	s.streams[addr][st] = struct{}{}
	s.nstreams++
	return true
}

func (s *Server) untrack(addr netip.Addr, st *stream) {
	s.smu.Lock()
	defer s.smu.Unlock()
	if _, ok := s.streams[addr][st]; !ok {
		return
	}
	delete(s.streams[addr], st)
	if len(s.streams[addr]) == 0 {
		delete(s.streams, addr)
	}
	s.nstreams--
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
		case "rx_bytes":
			cur.RxBytes, _ = strconv.ParseUint(value, 10, 64)
		case "tx_bytes":
			cur.TxBytes, _ = strconv.ParseUint(value, 10, 64)
		}
	}
	flush()
	return out
}

func (s *Server) peerAddr(a netip.Addr) bool {
	_, ok := s.deviceAt(a)
	return ok
}

// deviceAt is the device with address a.
func (s *Server) deviceAt(a netip.Addr) (Device, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.devices {
		if d.Addr == a {
			return d, true
		}
	}
	return Device{}, false
}

func (s *Server) acceptHTTPS() {
	for {
		c, err := s.https.Accept()
		if err != nil {
			if s.closing.Load() {
				return
			}
			s.log.Warn("tunnel: accepting a stream failed", "err", err)
			time.Sleep(AcceptBackoff)
			continue
		}
		// Close ends the streams through closeStreams; it doesn't wait.
		go s.forward(c)
	}
}

// forward sends one stream to the upstream behind a PROXY v2 header that
// names the device's tunnel address as the client.
func (s *Server) forward(c net.Conn) {
	src, ok := addrPort(c.RemoteAddr())
	if !ok || !s.peerAddr(src.Addr()) {
		// The device layer already drops packets from a source other than
		// the device's own address; this is the second lock on that door.
		s.refused.Add(1)
		c.Close()
		return
	}
	st := &stream{c: c}
	if !s.track(src.Addr(), st) {
		c.Close()
		return
	}
	defer s.untrack(src.Addr(), st)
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
	if !st.setUpstream(up) {
		up.Close() // removed or closed while dialing
		return
	}
	if _, err := up.Write(header); err != nil {
		st.close()
		return
	}
	Pipe(c, up, s.cfg.streamIdle)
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
	s.dnsUDP.Close()
	s.dnsTCP.Close()
	s.mu.Lock()
	for k, ln := range s.office {
		ln.Close()
		delete(s.office, k)
	}
	s.mu.Unlock()
	s.bind.shutdown()
	s.closeStreams(func(netip.Addr) bool { return true })
	s.dev.Close()
	s.wg.Wait()
	return nil
}
