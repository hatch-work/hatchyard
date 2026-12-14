package tunnel

import (
	"context"
	"encoding/binary"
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

// The office protocol: how the server asks a connector to reach an office
// system. It runs over one TCP stream to the connector's OfficePort.
//
//	request:  "HYO" 0x01 | op (1 byte) | length (2 bytes, big endian) | target
//	answer:   status (1 byte)
//	          then, for OpList and StatusOK: length (2 bytes) | targets, comma-separated
//
// After an OpDial answered StatusOK, the stream carries the target's bytes.
var officeMagic = [4]byte{'H', 'Y', 'O', 1}

// Office operations.
const (
	OpDial byte = 1 // reach the target named
	OpList byte = 2 // say which targets are allowed
)

// Office answers.
const (
	StatusOK          byte = 0
	StatusNotAllowed  byte = 1 // not on the connector's list
	StatusUnreachable byte = 2 // on the list, but it didn't answer
	StatusBadRequest  byte = 3
)

// ErrBadOfficeRequest is a request that doesn't follow the protocol.
var ErrBadOfficeRequest = errors.New("not a valid office request")

// WriteOfficeRequest writes one request.
func WriteOfficeRequest(w io.Writer, op byte, target string) error {
	if len(target) > MaxOfficeTarget {
		return ErrBadOfficeRequest
	}
	b := make([]byte, 0, 7+len(target))
	b = append(b, officeMagic[:]...)
	b = append(b, op)
	b = binary.BigEndian.AppendUint16(b, uint16(len(target)))
	b = append(b, target...)
	_, err := w.Write(b)
	return err
}

// ReadOfficeRequest reads one request. It reads no further than the limit
// allows, so an oversized request costs nothing.
func ReadOfficeRequest(r io.Reader) (op byte, target string, err error) {
	var head [7]byte
	if _, err = io.ReadFull(r, head[:]); err != nil {
		return 0, "", err
	}
	if [4]byte(head[:4]) != officeMagic || (head[4] != OpDial && head[4] != OpList) {
		return 0, "", ErrBadOfficeRequest
	}
	n := int(binary.BigEndian.Uint16(head[5:7]))
	if n > MaxOfficeTarget || (head[4] == OpList && n != 0) {
		return 0, "", ErrBadOfficeRequest
	}
	buf := make([]byte, n)
	if _, err = io.ReadFull(r, buf); err != nil {
		return 0, "", err
	}
	return head[4], string(buf), nil
}

// WriteOfficeList answers an OpList.
func WriteOfficeList(w io.Writer, targets []string) error {
	body := strings.Join(targets, ",")
	if len(body) > MaxOfficeList {
		return errors.New("the list is too long")
	}
	b := []byte{StatusOK}
	b = binary.BigEndian.AppendUint16(b, uint16(len(body)))
	_, err := w.Write(append(b, body...))
	return err
}

// NormalTarget checks a host:port and gives its one spelling: a lower-case
// host, no trailing dot, a port from 1 to 65535.
func NormalTarget(t string) (string, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(t))
	if err != nil {
		return "", fmt.Errorf("%q is not host:port", t)
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 || host == "" || strings.ContainsAny(host, " /\\@?#") {
		return "", fmt.Errorf("%q is not host:port", t)
	}
	out := net.JoinHostPort(host, strconv.Itoa(p))
	if len(out) > MaxOfficeTarget {
		return "", fmt.Errorf("%q is too long", t)
	}
	return out, nil
}

// officeKey names one office listener.
type officeKey struct{ workspace, target string }

// officeConn releases its workspace's slot once, on Close.
type officeConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *officeConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

func (c *officeConn) CloseWrite() error {
	if cw, ok := c.Conn.(closeWriter); ok {
		return cw.CloseWrite()
	}
	return c.Close()
}

// DialOffice opens a stream to target, an office system of workspace,
// through one of its connectors. With a zero connector key it uses any
// connected connector that allows target, the most recently heard first,
// and moves on to the next when one refuses or doesn't answer.
func (s *Server) DialOffice(ctx context.Context, workspace string, connector PublicKey, target string) (net.Conn, error) {
	target, err := NormalTarget(target)
	if err != nil {
		return nil, err
	}
	if !s.takeOfficeSlot(workspace) {
		return nil, fmt.Errorf("workspace %s already has %d office connections open", workspace, s.officeCap())
	}
	release := func() { s.giveOfficeSlot(workspace) }
	var candidates []Device
	for _, d := range s.workspaceConnectors(workspace) {
		if connector == (PublicKey{}) || d.PublicKey == connector {
			candidates = append(candidates, d)
		}
	}
	// Each connector gets its share of the time, so one that hangs can't
	// spend it all; when the time is short, fewer are tried.
	dl, hasDeadline := ctx.Deadline()
	tries, share := officeShares(time.Until(dl), hasDeadline, len(candidates))
	if s.cfg.officeDial != 0 && s.cfg.officeDial < share {
		share = s.cfg.officeDial
	}
	var tried []string
	for _, d := range candidates[:tries] {
		actx, cancel := context.WithTimeout(ctx, share)
		c, status, err := s.dialConnector(actx, d, target)
		cancel()
		if err == nil {
			if oc := s.trackOffice(d, c, release); oc != nil {
				return oc, nil
			}
			return nil, fmt.Errorf("%s moved while connecting", officeName(d))
		}
		tried = append(tried, officeWords(d, status, err))
		if ctx.Err() != nil {
			break
		}
	}
	release()
	if len(tried) == 0 {
		return nil, fmt.Errorf("no connector of workspace %s is connected", workspace)
	}
	return nil, fmt.Errorf("%s could not be reached: %s", target, strings.Join(tried, "; "))
}

// officeShares says how many of n connectors to try within left, and how
// long each try may take: at least the connector's own dial and a margin,
// at most OfficeAttemptTimeout. Too little time for that tries just one.
func officeShares(left time.Duration, hasDeadline bool, n int) (tries int, share time.Duration) {
	if n == 0 {
		return 0, 0
	}
	if !hasDeadline {
		return n, OfficeAttemptTimeout
	}
	floor := OfficeDialTimeout + OfficeAttemptMargin
	tries = min(n, max(1, int(left/floor)))
	return tries, min(OfficeAttemptTimeout, left/time.Duration(tries))
}

// trackOffice records an office stream under its connector, so the stream
// ends when the connector moves to another workspace or is removed. When
// that already happened during the dial, it closes c and returns nil.
func (s *Server) trackOffice(d Device, c net.Conn, release func()) net.Conn {
	connector := d.PublicKey
	oc := &officeConn{Conn: c}
	oc.release = func() {
		s.mu.Lock()
		delete(s.ostreams[connector], oc)
		if len(s.ostreams[connector]) == 0 {
			delete(s.ostreams, connector)
		}
		s.mu.Unlock()
		release()
	}
	s.mu.Lock()
	if now, ok := s.devices[connector]; !ok || now.Workspace != d.Workspace || now.Addr != d.Addr {
		s.mu.Unlock()
		c.Close()
		release()
		return nil
	}
	if s.ostreams[connector] == nil {
		s.ostreams[connector] = map[*officeConn]struct{}{}
	}
	s.ostreams[connector][oc] = struct{}{}
	s.mu.Unlock()
	return oc
}

// closeOffice ends every office stream through a connector.
func (s *Server) closeOffice(connector PublicKey) {
	s.mu.Lock()
	var open []*officeConn
	for oc := range s.ostreams[connector] {
		open = append(open, oc)
	}
	s.mu.Unlock()
	for _, oc := range open {
		oc.Close()
	}
}

func officeName(d Device) string {
	if d.Name != "" {
		return d.Name
	}
	return d.Addr.String()
}

func officeWords(d Device, status byte, err error) string {
	name := officeName(d)
	switch status {
	case StatusNotAllowed:
		return name + " does not allow it"
	case StatusUnreachable:
		return name + " could not reach it"
	}
	return name + " did not answer (" + err.Error() + ")"
}

// dialConnector asks one connector for target, all within ctx.
func (s *Server) dialConnector(ctx context.Context, d Device, target string) (net.Conn, byte, error) {
	c, err := s.tnet.DialContextTCPAddrPort(ctx, netip.AddrPortFrom(d.Addr, OfficePort))
	if err != nil {
		return nil, 0xff, err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(OfficeAttemptTimeout)
	}
	_ = c.SetDeadline(deadline)
	if err := WriteOfficeRequest(c, OpDial, target); err != nil {
		c.Close()
		return nil, 0xff, err
	}
	var st [1]byte
	if _, err := io.ReadFull(c, st[:]); err != nil {
		c.Close()
		return nil, 0xff, err
	}
	if st[0] != StatusOK {
		c.Close()
		return nil, st[0], errors.New("refused")
	}
	_ = c.SetDeadline(time.Time{})
	return c, StatusOK, nil
}

// OfficeTargets asks a connector which office systems it allows.
func (s *Server) OfficeTargets(ctx context.Context, connector PublicKey) ([]string, error) {
	s.mu.Lock()
	d, ok := s.devices[connector]
	s.mu.Unlock()
	if !ok || d.Kind != KindConnector {
		return nil, errors.New("no such connector")
	}
	dctx, cancel := context.WithTimeout(ctx, OfficeRequestTimeout)
	defer cancel()
	c, err := s.tnet.DialContextTCPAddrPort(dctx, netip.AddrPortFrom(d.Addr, OfficePort))
	if err != nil {
		return nil, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(OfficeRequestTimeout))
	if err := WriteOfficeRequest(c, OpList, ""); err != nil {
		return nil, err
	}
	var head [3]byte
	if _, err := io.ReadFull(c, head[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(head[1:]))
	if head[0] != StatusOK || n > MaxOfficeList {
		return nil, errors.New("the connector did not give its list")
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(c, body); err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	return strings.Split(string(body), ","), nil
}

func (s *Server) officeCap() int {
	if s.cfg.officeCap != 0 {
		return s.cfg.officeCap
	}
	return MaxOfficeStreamsPerWorkspace
}

func (s *Server) takeOfficeSlot(workspace string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ostream[workspace] >= s.officeCap() {
		return false
	}
	s.ostream[workspace]++
	return true
}

func (s *Server) giveOfficeSlot(workspace string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ostream[workspace]--; s.ostream[workspace] <= 0 {
		delete(s.ostream, workspace)
	}
}

// ListenOffice opens a local TCP listener at bind for one office system
// of one workspace. Each connection is checked with Config.SourceAllowed,
// then piped to the target through DialOffice. It returns the address
// actually bound.
func (s *Server) ListenOffice(workspace, target, bind string) (net.Addr, error) {
	target, err := NormalTarget(target)
	if err != nil {
		return nil, err
	}
	key := officeKey{workspace, target}
	ln, err := net.Listen("tcp", bind)
	if err != nil {
		return nil, fmt.Errorf("the office listener for %s could not open %s: %w", target, bind, err)
	}
	s.mu.Lock()
	_, exists := s.office[key]
	if !exists && !s.closing.Load() {
		s.office[key] = ln
	}
	s.mu.Unlock()
	if exists || s.closing.Load() {
		ln.Close()
		return nil, fmt.Errorf("%s already has a listener for workspace %s", target, workspace)
	}
	go s.serveOffice(ln, workspace, target)
	return ln.Addr(), nil
}

// CloseOffice closes the listener for one office system. Open streams go
// on until they end.
func (s *Server) CloseOffice(workspace, target string) {
	target, _ = NormalTarget(target)
	key := officeKey{workspace, target}
	s.mu.Lock()
	ln := s.office[key]
	delete(s.office, key)
	s.mu.Unlock()
	if ln != nil {
		ln.Close()
	}
}

func (s *Server) serveOffice(ln net.Listener, workspace, target string) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(AcceptBackoff)
			continue
		}
		go s.officeStream(c, workspace, target)
	}
}

func (s *Server) officeStream(c net.Conn, workspace, target string) {
	remote, _ := netip.ParseAddrPort(c.RemoteAddr().String())
	if s.cfg.SourceAllowed == nil || !s.cfg.SourceAllowed(remote, workspace) {
		if s.shouldLogRefused(workspace + " " + remote.Addr().String()) {
			s.log.Warn("tunnel: refused a connection to an office system from outside its workspace",
				"workspace", workspace, "target", target, "from", remote.Addr().String())
		}
		c.Close()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), OfficeConnectBudget)
	oc, err := s.DialOffice(ctx, workspace, PublicKey{}, target)
	cancel()
	if err != nil {
		s.log.Warn("tunnel: an office system could not be reached", "workspace", workspace, "target", target, "err", err)
		c.Close()
		return
	}
	Pipe(c, oc, s.streamIdle())
}

// shouldLogRefused limits the refused-caller line, so a busy or hostile
// pod can't flood the log.
func (s *Server) shouldLogRefused(key string) bool {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if last, ok := s.refusedLog[key]; ok && now.Sub(last) < OfficeRefusedLogEvery {
		return false
	}
	if len(s.refusedLog) >= officeRefusedLogKeys {
		clear(s.refusedLog)
	}
	s.refusedLog[key] = now
	return true
}

func (s *Server) streamIdle() time.Duration {
	if s.cfg.streamIdle != 0 {
		return s.cfg.streamIdle
	}
	return StreamIdle
}
