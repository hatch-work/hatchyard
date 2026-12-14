package connector

import (
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"golang.zx2c4.com/wireguard/conn"

	"github.com/hatch-work/hatchyard/internal/tunnel"
)

// serverEndpoint is the one place the connector sends to: the server, over
// whichever transport is in use.
type serverEndpoint struct{}

func (serverEndpoint) ClearSrc()           {}
func (serverEndpoint) SrcToString() string { return "" }
func (serverEndpoint) DstToString() string { return "server" }
func (serverEndpoint) DstToBytes() []byte  { return []byte("server") }
func (serverEndpoint) DstIP() netip.Addr   { return netip.Addr{} }
func (serverEndpoint) SrcIP() netip.Addr   { return netip.Addr{} }

// clientBind carries the connector's datagrams to the server over UDP or
// over the WebSocket fallback, whichever is selected. Switching is a field
// change: the device above never notices.
type clientBind struct {
	udpLocal string

	mu      sync.Mutex
	mode    tunnel.Transport
	udp     *net.UDPConn
	server  netip.AddrPort // the server's UDP address
	ws      *websocket.Conn
	closed  chan struct{}
	wsIn    chan []byte
	wsWrite sync.Mutex
}

func newClientBind(udpLocal string) *clientBind {
	return &clientBind{udpLocal: udpLocal, mode: tunnel.TransportUDP, wsIn: make(chan []byte, fallbackQueue)}
}

var _ conn.Bind = (*clientBind)(nil)

func (b *clientBind) Open(uint16) ([]conn.ReceiveFunc, uint16, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.udp != nil {
		return nil, 0, conn.ErrBindAlreadyOpen
	}
	addr, err := net.ResolveUDPAddr("udp", b.udpLocal)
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
	return []conn.ReceiveFunc{b.receiveUDP(udp), b.receiveWS(closed)}, uint16(udp.LocalAddr().(*net.UDPAddr).Port), nil
}

func (b *clientBind) receiveUDP(udp *net.UDPConn) conn.ReceiveFunc {
	return func(packets [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
		for {
			n, from, err := udp.ReadFromUDPAddrPort(packets[0])
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return 0, net.ErrClosed
				}
				time.Sleep(tunnel.ReceiveBackoff) // e.g. an ICMP error from a blocked port
				continue
			}
			b.mu.Lock()
			want := b.server
			b.mu.Unlock()
			if netip.AddrPortFrom(from.Addr().Unmap(), from.Port()) != want {
				continue // only the server talks to us
			}
			sizes[0] = n
			eps[0] = serverEndpoint{}
			return 1, nil
		}
	}
}

func (b *clientBind) receiveWS(closed chan struct{}) conn.ReceiveFunc {
	return func(packets [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
		select {
		case <-closed:
			return 0, net.ErrClosed
		case p := <-b.wsIn:
			sizes[0] = copy(packets[0], p)
			eps[0] = serverEndpoint{}
			return 1, nil
		}
	}
}

func (b *clientBind) Close() error {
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

func (b *clientBind) SetMark(uint32) error { return nil }
func (b *clientBind) BatchSize() int       { return 1 }

func (b *clientBind) ParseEndpoint(string) (conn.Endpoint, error) { return serverEndpoint{}, nil }

func (b *clientBind) Send(bufs [][]byte, _ conn.Endpoint) error {
	b.mu.Lock()
	mode, udp, server, ws := b.mode, b.udp, b.server, b.ws
	b.mu.Unlock()
	switch mode {
	case tunnel.TransportUDP:
		if udp == nil || !server.IsValid() {
			return nil // not ready: dropped, and the device retries
		}
		for _, buf := range bufs {
			if _, err := udp.WriteToUDPAddrPort(buf, server); err != nil {
				return err
			}
		}
	case tunnel.TransportWebSocket:
		if ws == nil {
			return nil // the fallback is reconnecting
		}
		b.wsWrite.Lock()
		defer b.wsWrite.Unlock()
		for _, buf := range bufs {
			_ = ws.SetWriteDeadline(time.Now().Add(tunnel.WriteTimeout))
			if err := ws.WriteMessage(websocket.BinaryMessage, buf); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *clientBind) useUDP(server netip.AddrPort) {
	b.mu.Lock()
	b.mode = tunnel.TransportUDP
	b.server = server
	b.mu.Unlock()
}

func (b *clientBind) useWebSocket() {
	b.mu.Lock()
	b.mode = tunnel.TransportWebSocket
	b.mu.Unlock()
}

func (b *clientBind) hasWebSocket() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ws != nil
}

func (b *clientBind) transport() tunnel.Transport {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.mode
}

// attach makes c the fallback connection, calls ready, and feeds c's
// datagrams to the device until c fails or done closes.
func (b *clientBind) attach(c *websocket.Conn, done <-chan struct{}, ready func()) {
	b.mu.Lock()
	b.ws = c
	b.mu.Unlock()
	ready()
	defer func() {
		b.mu.Lock()
		if b.ws == c {
			b.ws = nil
		}
		b.mu.Unlock()
		c.Close()
	}()
	c.SetReadLimit(tunnel.MaxWebSocketMessage)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-done:
			c.Close()
		case <-stop:
		}
	}()
	for {
		_ = c.SetReadDeadline(time.Now().Add(tunnel.WebSocketIdle))
		kind, data, err := c.ReadMessage()
		if err != nil {
			return
		}
		if kind != websocket.BinaryMessage || len(data) == 0 {
			continue
		}
		select {
		case b.wsIn <- data:
		default:
		}
	}
}
