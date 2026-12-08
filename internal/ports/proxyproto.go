package ports

// The PROXY protocol, version 1 (a single text line before the stream):
// how the forwarder tells the gateway's setup listener which address a
// connection came from. Without it every connection would seem to come from
// the forwarder itself, and the setup session could not be tied to the
// browser that opened it.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

// proxyMaxLine is the longest v1 line the protocol allows, CRLF included.
const proxyMaxLine = 107

// ProxyHeader is the v1 line for a connection from src to dst.
func ProxyHeader(src, dst net.Addr) string {
	s, sok := addrPort(src)
	d, dok := addrPort(dst)
	if !sok || !dok || s.Addr().Is4() != d.Addr().Is4() {
		return "PROXY UNKNOWN\r\n"
	}
	fam := "TCP4"
	if !s.Addr().Is4() {
		fam = "TCP6"
	}
	return fmt.Sprintf("PROXY %s %s %s %d %d\r\n", fam, s.Addr(), d.Addr(), s.Port(), d.Port())
}

func addrPort(a net.Addr) (netip.AddrPort, bool) {
	t, ok := a.(*net.TCPAddr)
	if !ok {
		return netip.AddrPort{}, false
	}
	ap := t.AddrPort()
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), ap.IsValid()
}

// parseProxyLine reads a v1 line and returns the source address it names.
func parseProxyLine(line string) (*net.TCPAddr, error) {
	rest, ok := strings.CutPrefix(line, "PROXY ")
	if !ok {
		return nil, errors.New("the connection did not start with a PROXY line")
	}
	f := strings.Split(strings.TrimSuffix(rest, "\r\n"), " ")
	if len(f) != 5 || (f[0] != "TCP4" && f[0] != "TCP6") {
		return nil, errors.New("the PROXY line does not name a TCP source")
	}
	src, err := netip.ParseAddr(f[1])
	if err != nil || src.Zone() != "" || (f[0] == "TCP4") != src.Is4() {
		return nil, errors.New("the PROXY line's source address is not valid")
	}
	if _, err := netip.ParseAddr(f[2]); err != nil {
		return nil, errors.New("the PROXY line's destination address is not valid")
	}
	sport, err := strconv.ParseUint(f[3], 10, 16)
	if err != nil || strconv.FormatUint(sport, 10) != f[3] {
		return nil, errors.New("the PROXY line's source port is not valid")
	}
	if dport, err := strconv.ParseUint(f[4], 10, 16); err != nil || strconv.FormatUint(dport, 10) != f[4] {
		return nil, errors.New("the PROXY line's destination port is not valid")
	}
	return net.TCPAddrFromAddrPort(netip.AddrPortFrom(src, uint16(sport))), nil
}

// ProxyListener wraps a listener whose every connection starts with a PROXY
// v1 line (the forwarder's "proxy" doors). Accept returns connections whose
// RemoteAddr is the address the line names. A connection without a valid
// line within the header timeout is closed and never returned. The lines are
// read off the accept path, so a slow client does not hold up others.
type ProxyListener struct {
	inner   net.Listener
	timeout time.Duration
	ready   chan net.Conn
	done    chan struct{}
	once    sync.Once
	errMu   sync.Mutex
	err     error
	// OnRefused and AllowPeer are ProxyOptions'.
	OnRefused func(error)
	AllowPeer func(net.IP) bool
}

// ProxyOptions configure a ProxyListener.
type ProxyOptions struct {
	// HeaderTimeout bounds the wait for the PROXY line.
	HeaderTimeout time.Duration
	// AllowPeer says whether the real peer of a connection may send a
	// PROXY line at all: only the forwarder may say who a client is. A
	// refused peer is closed before anything is read. nil allows every
	// peer (tests only).
	AllowPeer func(net.IP) bool
	// OnRefused is told why a connection was dropped; nil ignores it.
	OnRefused func(error)
}

// NewProxyListener starts reading PROXY lines on ln's connections.
func NewProxyListener(ln net.Listener, o ProxyOptions) *ProxyListener {
	p := &ProxyListener{inner: ln, timeout: o.HeaderTimeout, ready: make(chan net.Conn), done: make(chan struct{}),
		OnRefused: o.OnRefused, AllowPeer: o.AllowPeer}
	go p.acceptLoop()
	return p
}

func (p *ProxyListener) acceptLoop() {
	var wait time.Duration
	for {
		c, err := p.inner.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				p.Close()
				return
			}
			// Out of file descriptors, or any other passing trouble: wait
			// and try again, as net/http does, rather than stop serving.
			wait = acceptBackoff(wait)
			if p.OnRefused != nil {
				p.OnRefused(fmt.Errorf("accepting a connection failed (%v); trying again in %s", err, wait))
			}
			select {
			case <-time.After(wait):
			case <-p.done:
				return
			}
			continue
		}
		wait = 0
		if p.AllowPeer != nil && !p.AllowPeer(sourceIP(c.RemoteAddr())) {
			if p.OnRefused != nil {
				p.OnRefused(fmt.Errorf("a connection from %s was refused: only the port forwarder on this server may connect here", c.RemoteAddr()))
			}
			c.Close()
			continue
		}
		go p.handshake(c)
	}
}

func (p *ProxyListener) handshake(c net.Conn) {
	_ = c.SetReadDeadline(time.Now().Add(p.timeout))
	br := bufio.NewReaderSize(c, 256)
	line, err := readLine(br)
	var src *net.TCPAddr
	if err == nil {
		src, err = parseProxyLine(line)
	}
	if err != nil {
		if p.OnRefused != nil {
			p.OnRefused(err)
		}
		c.Close()
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	pc := &proxyConn{Conn: c, r: br, remote: src}
	select {
	case p.ready <- pc:
	case <-p.done:
		c.Close()
	}
}

// readLine reads one CRLF-ended line of at most proxyMaxLine bytes.
func readLine(br *bufio.Reader) (string, error) {
	var b []byte
	for len(b) < proxyMaxLine {
		c, err := br.ReadByte()
		if err != nil {
			return "", err
		}
		b = append(b, c)
		if c == '\n' {
			if len(b) < 2 || b[len(b)-2] != '\r' {
				return "", errors.New("the PROXY line does not end with CRLF")
			}
			return string(b), nil
		}
	}
	return "", errors.New("the PROXY line is too long")
}

// Accept returns the next connection whose PROXY line was read.
func (p *ProxyListener) Accept() (net.Conn, error) {
	select {
	case c := <-p.ready:
		return c, nil
	case <-p.done:
		p.errMu.Lock()
		defer p.errMu.Unlock()
		if p.err != nil {
			return nil, p.err
		}
		return nil, net.ErrClosed
	}
}

// Close stops the listener.
func (p *ProxyListener) Close() error {
	var err error
	p.once.Do(func() {
		close(p.done)
		err = p.inner.Close()
	})
	return err
}

// Addr is the inner listener's address.
func (p *ProxyListener) Addr() net.Addr { return p.inner.Addr() }

// proxyConn is a connection whose PROXY line was read: reads continue
// after it, and RemoteAddr is the address it named.
type proxyConn struct {
	net.Conn
	r      io.Reader
	remote net.Addr
}

func (c *proxyConn) Read(b []byte) (int, error) { return c.r.Read(b) }
func (c *proxyConn) RemoteAddr() net.Addr       { return c.remote }
