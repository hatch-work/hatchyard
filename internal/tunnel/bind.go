package tunnel

import (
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
	"golang.zx2c4.com/wireguard/conn"
)

const (
	// UDPPort is the tunnel's UDP port. 51820 and 51821 are flannel's.
	UDPPort = 51830

	// WebSocketPath is where the fallback listens, behind the server's
	// HTTPS entrypoint: wss://connect.<workspace domain>/tunnel.
	WebSocketPath = "/tunnel"

	// MaxDatagram is the largest datagram either transport carries. Each
	// binary WebSocket message is exactly one datagram.
	MaxDatagram = 65535

	// MaxWebSocketConns caps fallback connections, so a flood of
	// unauthenticated upgrades can't exhaust the server.
	MaxWebSocketConns = 4096

	// WebSocketIdle closes a fallback connection that carried nothing for
	// this long. Connectors send a keepalive every KeepaliveSeconds.
	WebSocketIdle = 3 * time.Minute

	// wsQueue is how many fallback datagrams wait for the device before
	// new ones are dropped, as a full UDP socket would.
	wsQueue = 1024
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
	c      *websocket.Conn
	wmu    sync.Mutex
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
	_ = e.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return e.c.WriteMessage(websocket.BinaryMessage, b)
}

type wsPacket struct {
	b  []byte
	ep *wsEndpoint
}

// serverBind is the one conn.Bind of the server's device: a UDP socket and
// every fallback WebSocket, side by side. The device sees one stream of
// datagrams and answers each on the transport it came from.
type serverBind struct {
	udpAddr string

	mu     sync.Mutex
	udp    *net.UDPConn
	closed chan struct{} // closed when the current Open ends
	down   bool          // shut for good: no new fallback connections

	wsIn    chan wsPacket
	wsConns map[*wsEndpoint]struct{}
	nextID  atomic.Uint64

	upgrader websocket.Upgrader
}

func newServerBind(udpAddr string) *serverBind {
	b := &serverBind{
		udpAddr: udpAddr,
		wsIn:    make(chan wsPacket, wsQueue),
		wsConns: map[*wsEndpoint]struct{}{},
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
				// error) must not stop the receive loop.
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

// ServeHTTP upgrades a fallback connection and feeds its datagrams to the
// device until it closes.
func (b *serverBind) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !websocket.IsWebSocketUpgrade(r) {
		http.Error(w, "This address is for Hatchyard connectors only.", http.StatusBadRequest)
		return
	}
	b.mu.Lock()
	full := len(b.wsConns) >= MaxWebSocketConns
	down := b.down
	b.mu.Unlock()
	if down {
		http.Error(w, "The private network is shutting down. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	if full {
		http.Error(w, "Too many connections right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	c, err := b.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // the upgrader already answered
	}
	c.SetReadLimit(MaxDatagram)
	remote, _ := netip.ParseAddrPort(r.RemoteAddr)
	ep := &wsEndpoint{id: b.nextID.Add(1), remote: remote, c: c}

	b.mu.Lock()
	if b.down || len(b.wsConns) >= MaxWebSocketConns {
		b.mu.Unlock()
		c.Close()
		return
	}
	b.wsConns[ep] = struct{}{}
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.wsConns, ep)
		b.mu.Unlock()
		c.Close()
	}()

	for {
		_ = c.SetReadDeadline(time.Now().Add(WebSocketIdle))
		kind, data, err := c.ReadMessage()
		if err != nil {
			return
		}
		if kind != websocket.BinaryMessage || len(data) == 0 {
			continue
		}
		select {
		case b.wsIn <- wsPacket{b: data, ep: ep}:
		default: // the device is behind: drop, as UDP would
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
