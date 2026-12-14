package tunnel

import (
	"crypto/hmac"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/crypto/blake2s"
	"golang.zx2c4.com/wireguard/conn"
)

// Transport names how a device last reached the server.
type Transport string

const (
	TransportUDP       Transport = "udp"
	TransportWebSocket Transport = "websocket"
)

// wsEndpointPrefix marks a fallback endpoint in the device's text form.
const wsEndpointPrefix = "websocket/"

// udpEndpoint is a device reached over UDP.
type udpEndpoint struct{ ap netip.AddrPort }

func (e udpEndpoint) ClearSrc()           {}
func (e udpEndpoint) SrcToString() string { return "" }
func (e udpEndpoint) DstToString() string { return e.ap.String() }
func (e udpEndpoint) DstToBytes() []byte  { b, _ := e.ap.MarshalBinary(); return b }
func (e udpEndpoint) DstIP() netip.Addr   { return e.ap.Addr() }
func (e udpEndpoint) SrcIP() netip.Addr   { return netip.Addr{} }

// wsEndpoint is one fallback connection. Datagrams sent to it go out on
// that connection only.
type wsEndpoint struct {
	id     uint64
	remote netip.AddrPort
	source netip.Addr // the client's address, for the per-source cap
	c      *websocket.Conn
	wmu    sync.Mutex

	// The device sends to an endpoint only after it authenticated a packet
	// from it, so a send marks the connection as genuine.
	authed   atomic.Bool
	lastAuth atomic.Int64 // unix nanoseconds of the device's last send
	poke     chan struct{}
}

func (e *wsEndpoint) ClearSrc()           {}
func (e *wsEndpoint) SrcToString() string { return "" }
func (e *wsEndpoint) DstToString() string { return wsEndpointPrefix + strconv.FormatUint(e.id, 10) }
func (e *wsEndpoint) DstToBytes() []byte  { b, _ := e.remote.MarshalBinary(); return b }
func (e *wsEndpoint) DstIP() netip.Addr   { return e.remote.Addr() }
func (e *wsEndpoint) SrcIP() netip.Addr   { return netip.Addr{} }

func (e *wsEndpoint) write(b []byte) error {
	e.wmu.Lock()
	defer e.wmu.Unlock()
	_ = e.c.SetWriteDeadline(time.Now().Add(WriteTimeout))
	if err := e.c.WriteMessage(websocket.BinaryMessage, b); err != nil {
		return err
	}
	if !genuineReply(b) {
		return nil
	}
	e.lastAuth.Store(time.Now().UnixNano())
	if !e.authed.Swap(true) {
		select {
		case e.poke <- struct{}{}:
		default:
		}
	}
	return nil
}

// genuineReply reports whether a datagram the device sends proves it
// authenticated the other side: a handshake response (type 2) or
// transport data (type 4). A cookie reply (type 3) is sent under load to
// anyone with a valid MAC1, before anything is authenticated, so it
// proves nothing.
func genuineReply(b []byte) bool {
	return len(b) >= 4 && (b[0] == 2 || b[0] == 4) && b[1] == 0 && b[2] == 0 && b[3] == 0
}

type wsPacket struct {
	b  []byte
	ep *wsEndpoint
}

// mac1Checker checks the MAC1 of handshake initiations sent to this
// server. MAC1 is keyed with the server's public key, so a message that
// passes was at least made by someone who knows that key.
type mac1Checker struct{ key [blake2s.Size]byte }

func newMac1Checker(serverPub PublicKey) mac1Checker {
	return mac1Checker{key: blake2s.Sum256(append([]byte("mac1----"), serverPub[:]...))}
}

// initiationSize is the size of a handshake initiation message.
const initiationSize = 148

func (m mac1Checker) validInitiation(msg []byte) bool {
	if len(msg) != initiationSize || msg[0] != 1 || msg[1] != 0 || msg[2] != 0 || msg[3] != 0 {
		return false
	}
	smac2 := len(msg) - blake2s.Size128
	smac1 := smac2 - blake2s.Size128
	h, err := blake2s.New128(m.key[:])
	if err != nil {
		return false
	}
	h.Write(msg[:smac1])
	return hmac.Equal(h.Sum(nil), msg[smac1:smac2])
}

// serverBind is the one conn.Bind of the server's device: a UDP socket and
// every fallback WebSocket, side by side. The device sees one stream of
// datagrams and answers each on the transport it came from.
type serverBind struct {
	udpAddr string
	mac1    mac1Checker
	trusted []netip.Prefix // proxies whose X-Forwarded-For is believed

	mu       sync.Mutex
	udp      *net.UDPConn
	closed   chan struct{} // closed when the current Open ends
	down     bool          // shut for good: no new fallback connections
	wsConns  map[*wsEndpoint]struct{}
	bySource map[netip.Addr]int

	wsIn   chan wsPacket
	nextID atomic.Uint64

	// Copies of the constants, so tests can shorten them.
	handshakeDeadline time.Duration
	idle              time.Duration

	upgrader websocket.Upgrader
}

func newServerBind(udpAddr string, serverPub PublicKey, trusted []netip.Prefix) *serverBind {
	b := &serverBind{
		udpAddr:           udpAddr,
		mac1:              newMac1Checker(serverPub),
		trusted:           trusted,
		wsIn:              make(chan wsPacket, WebSocketQueue),
		wsConns:           map[*wsEndpoint]struct{}{},
		bySource:          map[netip.Addr]int{},
		handshakeDeadline: FallbackHandshakeDeadline,
		idle:              WebSocketIdle,
	}
	b.upgrader = websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		// Connectors aren't browsers and send no Origin. A request that
		// carries one comes from a web page, which has no business here.
		CheckOrigin: func(r *http.Request) bool { return r.Header.Get("Origin") == "" },
	}
	return b
}

var _ conn.Bind = (*serverBind)(nil)

func (b *serverBind) Open(uint16) ([]conn.ReceiveFunc, uint16, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.udp != nil {
		return nil, 0, conn.ErrBindAlreadyOpen
	}
	if b.down {
		return nil, 0, net.ErrClosed
	}
	addr, err := net.ResolveUDPAddr("udp", b.udpAddr)
	if err != nil {
		return nil, 0, err
	}
	udp, err := net.ListenUDP("udp", addr)
	if err != nil {
		return nil, 0, err
	}
	b.udp = udp
	closed := make(chan struct{})
	b.closed = closed
	port := uint16(udp.LocalAddr().(*net.UDPAddr).Port)
	return []conn.ReceiveFunc{b.receiveUDP(udp), b.receiveWS(closed)}, port, nil
}

func (b *serverBind) receiveUDP(udp *net.UDPConn) conn.ReceiveFunc {
	return func(packets [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
		for {
			n, ap, err := udp.ReadFromUDPAddrPort(packets[0])
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return 0, net.ErrClosed
				}
				// A stray ICMP error (Windows reports them as a read
				// error) must not stop the receive loop, nor spin it.
				time.Sleep(ReceiveBackoff)
				continue
			}
			sizes[0] = n
			eps[0] = udpEndpoint{ap: netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())}
			return 1, nil
		}
	}
}

func (b *serverBind) receiveWS(closed chan struct{}) conn.ReceiveFunc {
	return func(packets [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
		select {
		case <-closed:
			return 0, net.ErrClosed
		case p := <-b.wsIn:
			sizes[0] = copy(packets[0], p.b)
			eps[0] = p.ep
			return 1, nil
		}
	}
}

func (b *serverBind) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	var err error
	if b.udp != nil {
		err = b.udp.Close()
		b.udp = nil
	}
	if b.closed != nil {
		close(b.closed)
		b.closed = nil
	}
	return err
}

// shutdown closes the bind for good, with every fallback connection.
func (b *serverBind) shutdown() {
	b.mu.Lock()
	b.down = true
	conns := make([]*wsEndpoint, 0, len(b.wsConns))
	for e := range b.wsConns {
		conns = append(conns, e)
	}
	b.mu.Unlock()
	for _, e := range conns {
		e.c.Close()
	}
}

func (b *serverBind) SetMark(uint32) error { return nil }
func (b *serverBind) BatchSize() int       { return 1 }

func (b *serverBind) Send(bufs [][]byte, ep conn.Endpoint) error {
	switch e := ep.(type) {
	case udpEndpoint:
		b.mu.Lock()
		udp := b.udp
		b.mu.Unlock()
		if udp == nil {
			return net.ErrClosed
		}
		for _, buf := range bufs {
			if _, err := udp.WriteToUDPAddrPort(buf, e.ap); err != nil {
				return err
			}
		}
		return nil
	case *wsEndpoint:
		for _, buf := range bufs {
			if err := e.write(buf); err != nil {
				return err
			}
		}
		return nil
	default:
		return conn.ErrWrongEndpointType
	}
}

// ParseEndpoint reads a UDP endpoint. Fallback endpoints exist only while
// their connection is open, so they are never parsed from text.
func (b *serverBind) ParseEndpoint(s string) (conn.Endpoint, error) {
	if strings.HasPrefix(s, wsEndpointPrefix) {
		return nil, errors.New("a fallback endpoint can't be set by hand")
	}
	ap, err := netip.ParseAddrPort(s)
	if err != nil {
		return nil, err
	}
	return udpEndpoint{ap: netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())}, nil
}

// clientSource is the address a fallback request comes from: the peer of
// the connection, or, when that peer is a trusted proxy, the last address
// it added to X-Forwarded-For.
func (b *serverBind) clientSource(r *http.Request) netip.Addr {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	remote := ap.Addr().Unmap()
	if len(b.trusted) == 0 {
		return remote // nothing trusted: X-Forwarded-For is ignored
	}
	for _, p := range b.trusted {
		if !p.Contains(remote) {
			continue
		}
		xff := r.Header.Values("X-Forwarded-For")
		if len(xff) == 0 {
			break
		}
		parts := strings.Split(xff[len(xff)-1], ",")
		if a, err := netip.ParseAddr(strings.TrimSpace(parts[len(parts)-1])); err == nil {
			return a.Unmap()
		}
		break
	}
	return remote
}

// sourceKey groups addresses for the per-source cap: an IPv4 address is
// itself, and IPv6 addresses count per /SourceBitsIPv6, since one client
// usually holds a whole /64.
func sourceKey(a netip.Addr) netip.Addr {
	if a.Is6() && !a.Is4In6() {
		return netip.PrefixFrom(a, SourceBitsIPv6).Masked().Addr()
	}
	return a.Unmap()
}

// ServeHTTP upgrades a fallback connection and feeds its datagrams to the
// device until it closes. Before the device has answered on it, only
// handshake initiations with a valid MAC1 pass; a connection the device
// hasn't answered within the handshake deadline, or hasn't sent to for
// the idle time, is closed.
func (b *serverBind) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !websocket.IsWebSocketUpgrade(r) {
		http.Error(w, "This address is for Hatchyard connectors only.", http.StatusBadRequest)
		return
	}
	source := sourceKey(b.clientSource(r))
	if status, msg := b.admit(source); status != 0 {
		http.Error(w, msg, status)
		return
	}
	c, err := b.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // the upgrader already answered
	}
	c.SetReadLimit(MaxWebSocketMessage)
	remote, _ := netip.ParseAddrPort(r.RemoteAddr)
	ep := &wsEndpoint{id: b.nextID.Add(1), remote: remote, source: source, c: c, poke: make(chan struct{}, 1)}

	b.mu.Lock()
	if status, _ := b.admitLocked(source); status != 0 {
		b.mu.Unlock()
		c.Close()
		return
	}
	b.wsConns[ep] = struct{}{}
	b.bySource[source]++
	b.mu.Unlock()
	done := make(chan struct{})
	defer func() {
		close(done)
		b.mu.Lock()
		delete(b.wsConns, ep)
		if b.bySource[source]--; b.bySource[source] <= 0 {
			delete(b.bySource, source)
		}
		b.mu.Unlock()
		c.Close()
	}()
	go b.watch(ep, done)

	for {
		kind, data, err := c.ReadMessage()
		if err != nil {
			return
		}
		if kind != websocket.BinaryMessage || len(data) == 0 {
			continue
		}
		if !ep.authed.Load() && !b.mac1.validInitiation(data) {
			continue // nothing but a genuine handshake reaches the device first
		}
		select {
		case b.wsIn <- wsPacket{b: data, ep: ep}:
		default: // the device is behind: drop, as UDP would
		}
	}
}

// admit checks the caps before an upgrade.
func (b *serverBind) admit(source netip.Addr) (int, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.admitLocked(source)
}

func (b *serverBind) admitLocked(source netip.Addr) (int, string) {
	switch {
	case b.down:
		return http.StatusServiceUnavailable, "The private network is restarting. Try again in a moment."
	case !source.IsValid():
		return http.StatusBadRequest, "The client address could not be read."
	case b.bySource[source] >= MaxWebSocketConnsPerSource:
		return http.StatusTooManyRequests, "Too many connections from this address. Close some and try again."
	case len(b.wsConns) >= MaxWebSocketConns:
		return http.StatusServiceUnavailable, "Too many connections right now. Try again in a moment."
	}
	return 0, ""
}

// watch closes ep when its deadline passes: the handshake deadline until
// the device first answers on it, then the idle time after each answer.
func (b *serverBind) watch(ep *wsEndpoint, done <-chan struct{}) {
	opened := time.Now()
	for {
		var deadline time.Time
		if ep.authed.Load() {
			deadline = time.Unix(0, ep.lastAuth.Load()).Add(b.idle)
		} else {
			deadline = opened.Add(b.handshakeDeadline)
		}
		wait := time.Until(deadline)
		if wait <= 0 {
			ep.c.Close()
			return
		}
		t := time.NewTimer(wait)
		select {
		case <-done:
			t.Stop()
			return
		case <-ep.poke:
			t.Stop()
		case <-t.C:
		}
	}
}

// transportOf names the transport of an endpoint in the device's text form.
func transportOf(endpoint string) Transport {
	if endpoint == "" {
		return ""
	}
	if strings.HasPrefix(endpoint, wsEndpointPrefix) {
		return TransportWebSocket
	}
	return TransportUDP
}

func (b *serverBind) udpLocalAddr() (net.Addr, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.udp == nil {
		return nil, fmt.Errorf("the UDP socket is not open")
	}
	return b.udp.LocalAddr(), nil
}
