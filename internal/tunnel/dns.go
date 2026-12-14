package tunnel

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/time/rate"
)

// The tunnel's resolver, on ServerAddr:53 over UDP and TCP, for devices
// only. A device's workspace's private names are answered with ServerAddr;
// another workspace's private names are refused; every other name is
// forwarded to the configured upstream, rate-limited per device. A source
// that isn't a known device is refused, so it is never an open resolver.

// SetPrivateNames replaces a workspace's private names, live.
func (s *Server) SetPrivateNames(workspace string, names []string) {
	set := make(map[string]bool, len(names))
	for _, n := range names {
		if n = dnsName(n); n != "" {
			set[n] = true
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(set) == 0 {
		delete(s.names, workspace)
		return
	}
	s.names[workspace] = set
}

// resolvConfUpstream is the first usable nameserver in a resolv.conf, as
// host:port, or "" when there is none. Link-local IPv6 servers need a
// zone and are skipped.
func resolvConfUpstream(conf string) string {
	for _, line := range strings.Split(conf, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "nameserver" {
			continue
		}
		a, err := netip.ParseAddr(f[1])
		if err != nil || a.Zone() != "" || a.IsLinkLocalUnicast() {
			continue
		}
		return netip.AddrPortFrom(a, DNSPort).String()
	}
	return ""
}

func dnsName(n string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(n)), ".")
}

// nameOwner says whether name is a private name of workspace, and whether
// it is one of any other workspace.
func (s *Server) nameOwner(workspace, name string) (mine, others bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ws, set := range s.names {
		if set[name] {
			if ws == workspace {
				mine = true
			} else {
				others = true
			}
		}
	}
	return mine, others
}

type dnsLimiters struct {
	mu sync.Mutex
	m  map[netip.Addr]*rate.Limiter
}

func (s *Server) allowDNS(a netip.Addr) bool {
	s.dnsLim.mu.Lock()
	defer s.dnsLim.mu.Unlock()
	l := s.dnsLim.m[a]
	if l == nil {
		r, b := s.cfg.dnsRate, s.cfg.dnsBurst
		if r == 0 {
			r, b = DNSRatePerSecond, DNSBurst
		}
		l = rate.NewLimiter(rate.Limit(r), b)
		if len(s.dnsLim.m) >= maxDNSLimiters {
			clear(s.dnsLim.m)
		}
		s.dnsLim.m[a] = l
	}
	return l.Allow()
}

func (s *Server) startDNS() error {
	s.dnsLim.m = map[netip.Addr]*rate.Limiter{}
	s.dnsConns = map[netip.Addr]int{}
	s.dnsBusy = map[netip.Addr]int{}
	s.dnsBusyWS = map[string]int{}
	workers := s.cfg.dnsWorkers
	if workers == 0 {
		workers = DNSUDPWorkers
	}
	s.dnsWork = make(chan struct{}, workers)
	udp, err := s.tnet.ListenUDPAddrPort(netip.AddrPortFrom(ServerAddr, DNSPort))
	if err != nil {
		return err
	}
	tcp, err := s.tnet.ListenTCPAddrPort(netip.AddrPortFrom(ServerAddr, DNSPort))
	if err != nil {
		udp.Close()
		return err
	}
	s.dnsUDP, s.dnsTCP = udp, tcp
	s.wg.Add(2)
	go func() {
		defer s.wg.Done()
		buf := make([]byte, DNSMaxMessage)
		for {
			n, from, err := udp.ReadFrom(buf)
			if err != nil {
				if s.closing.Load() {
					return
				}
				time.Sleep(ReceiveBackoff)
				continue
			}
			src, ok := udpAddrPort(from)
			if !ok {
				continue
			}
			q := append([]byte(nil), buf[:n]...)
			give, ok := s.takeDNSSlot(src.Addr())
			if !ok {
				if resp := refusedReply(q); resp != nil {
					_, _ = udp.WriteTo(resp, from)
				}
				continue
			}
			select {
			case s.dnsWork <- struct{}{}:
			default:
				give()
				continue // busy: dropped, and the device asks again
			}
			go func() {
				defer func() { <-s.dnsWork; give() }()
				if resp := s.answerDNS(q, src.Addr(), "udp"); resp != nil {
					_, _ = udp.WriteTo(resp, from)
				}
			}()
		}
	}()
	go func() {
		defer s.wg.Done()
		for {
			c, err := tcp.Accept()
			if err != nil {
				if s.closing.Load() {
					return
				}
				time.Sleep(AcceptBackoff)
				continue
			}
			go s.serveDNSTCP(c)
		}
	}()
	return nil
}

// takeDNSSlot counts one more query in flight for a device and its
// workspace, unless the device has MaxDNSForwardsPerDevice or the
// workspace MaxDNSForwardsPerWorkspace already. give returns the slot.
func (s *Server) takeDNSSlot(a netip.Addr) (give func(), ok bool) {
	d, _ := s.deviceAt(a) // before dnsLim.mu: deviceAt takes mu
	ws := d.Workspace
	s.dnsLim.mu.Lock()
	defer s.dnsLim.mu.Unlock()
	if s.dnsBusy[a] >= MaxDNSForwardsPerDevice || s.dnsBusyWS[ws] >= MaxDNSForwardsPerWorkspace {
		return nil, false
	}
	s.dnsBusy[a]++
	s.dnsBusyWS[ws]++
	return func() {
		s.dnsLim.mu.Lock()
		defer s.dnsLim.mu.Unlock()
		if s.dnsBusy[a]--; s.dnsBusy[a] <= 0 {
			delete(s.dnsBusy, a)
		}
		if s.dnsBusyWS[ws]--; s.dnsBusyWS[ws] <= 0 {
			delete(s.dnsBusyWS, ws)
		}
	}, true
}

// refusedReply is REFUSED for query q, or nil when q isn't a query.
func refusedReply(q []byte) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(q)
	if err != nil || h.Response {
		return nil
	}
	qq, err := p.Question()
	if err != nil {
		return nil
	}
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: h.ID, Response: true, OpCode: h.OpCode,
		RecursionDesired: h.RecursionDesired, RecursionAvailable: true, RCode: dnsmessage.RCodeRefused})
	_ = b.StartQuestions()
	_ = b.Question(qq)
	out, err := b.Finish()
	if err != nil {
		return nil
	}
	return out
}

func udpAddrPort(a net.Addr) (netip.AddrPort, bool) {
	ua, ok := a.(*net.UDPAddr)
	if !ok {
		return netip.AddrPort{}, false
	}
	ap := ua.AddrPort()
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), true
}

func (s *Server) serveDNSTCP(c net.Conn) {
	defer c.Close()
	src, ok := addrPort(c.RemoteAddr())
	if !ok {
		return
	}
	s.dnsLim.mu.Lock()
	if s.dnsConns[src.Addr()] >= MaxDNSConnsPerDevice {
		s.dnsLim.mu.Unlock()
		return
	}
	s.dnsConns[src.Addr()]++
	s.dnsLim.mu.Unlock()
	defer func() {
		s.dnsLim.mu.Lock()
		if s.dnsConns[src.Addr()]--; s.dnsConns[src.Addr()] <= 0 {
			delete(s.dnsConns, src.Addr())
		}
		s.dnsLim.mu.Unlock()
	}()
	for {
		_ = c.SetDeadline(time.Now().Add(dnsTCPIdle))
		var l [2]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return
		}
		q := make([]byte, binary.BigEndian.Uint16(l[:]))
		if _, err := io.ReadFull(c, q); err != nil {
			return
		}
		var resp []byte
		if give, ok := s.takeDNSSlot(src.Addr()); ok {
			resp = s.answerDNS(q, src.Addr(), "tcp")
			give()
		} else {
			resp = refusedReply(q)
		}
		if resp == nil {
			return
		}
		out := binary.BigEndian.AppendUint16(nil, uint16(len(resp)))
		if _, err := c.Write(append(out, resp...)); err != nil {
			return
		}
	}
}

// answerDNS answers one query from a device, or returns nil to drop it.
func (s *Server) answerDNS(q []byte, from netip.Addr, network string) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(q)
	if err != nil || h.Response {
		return nil // not a query: dropped
	}
	questions, err := p.AllQuestions()
	if err != nil {
		return nil
	}
	reply := func(rcode dnsmessage.RCode, answer []dnsmessage.Resource) []byte {
		rh := dnsmessage.Header{ID: h.ID, Response: true, OpCode: h.OpCode, RecursionDesired: h.RecursionDesired,
			RecursionAvailable: true, Authoritative: rcode == dnsmessage.RCodeSuccess && answer != nil, RCode: rcode}
		b := dnsmessage.NewBuilder(nil, rh)
		b.EnableCompression()
		_ = b.StartQuestions()
		for _, qq := range questions {
			_ = b.Question(qq)
		}
		_ = b.StartAnswers()
		for _, a := range answer {
			if r, ok := a.Body.(*dnsmessage.AResource); ok {
				_ = b.AResource(a.Header, *r)
			}
		}
		out, err := b.Finish()
		if err != nil {
			return nil
		}
		return out
	}
	d, known := s.deviceAt(from)
	if !known {
		return reply(dnsmessage.RCodeRefused, nil)
	}
	if h.OpCode != 0 || len(questions) != 1 {
		return reply(dnsmessage.RCodeNotImplemented, nil)
	}
	qq := questions[0]
	name := dnsName(qq.Name.String())
	mine, others := s.nameOwner(d.Workspace, name)
	switch {
	case mine:
		if qq.Type == dnsmessage.TypeA && qq.Class == dnsmessage.ClassINET {
			return reply(dnsmessage.RCodeSuccess, []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{Name: qq.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: DNSTTL},
				Body:   &dnsmessage.AResource{A: ServerAddr.As4()},
			}})
		}
		return reply(dnsmessage.RCodeSuccess, nil) // AAAA and the rest: the name exists, nothing of that type
	case others:
		return reply(dnsmessage.RCodeRefused, nil)
	}
	if s.cfg.DNSUpstream == "" || !s.forwardable(name, qq) {
		return reply(dnsmessage.RCodeRefused, nil)
	}
	if !s.allowDNS(from) {
		return reply(dnsmessage.RCodeRefused, nil)
	}
	resp, err := s.forwardDNS(q, h.ID, network)
	if err != nil {
		return reply(dnsmessage.RCodeServerFailure, nil)
	}
	return resp
}

// forwardTypes are the record types a device may have forwarded: what
// browsing and mail need. Zone transfers, ANY, NS and the rest stay home;
// PTR only through the reverse-name check below.
var forwardTypes = map[dnsmessage.Type]bool{
	dnsmessage.TypeA: true, dnsmessage.TypeAAAA: true, dnsmessage.TypeCNAME: true, dnsmessage.TypeMX: true,
	dnsmessage.TypeTXT: true, dnsmessage.TypeSRV: true, dnsmessage.TypeHTTPS: true, dnsmessage.TypeSVCB: true,
	257: true, // CAA
}

// noReverse are the ranges whose reverse names are never forwarded: the
// cluster's, the tunnel's and the offices' own addresses.
var noReverse = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	Range,
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("::/127"),
	netip.MustParsePrefix("::ffff:0:0/96"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
}

// forwardable says whether a name that isn't private may go upstream.
// Deny by default: only the listed types; never a single label, a name
// under a no-forward domain, or a reverse name inside a private range.
func (s *Server) forwardable(name string, q dnsmessage.Question) bool {
	if q.Class != dnsmessage.ClassINET || !strings.Contains(name, ".") {
		return false
	}
	for _, d := range s.cfg.NoForwardDomains {
		if name == d || strings.HasSuffix(name, "."+d) {
			return false
		}
	}
	if p, ok := reversePrefix(name); ok {
		for _, r := range noReverse {
			if p.Overlaps(r) {
				return false
			}
		}
		return q.Type == dnsmessage.TypePTR
	}
	if name == "arpa" || strings.HasSuffix(name, ".arpa") {
		return false // reverse names it can't read, and the rest of arpa
	}
	return forwardTypes[q.Type]
}

// reversePrefix reads a reverse name, x.y.in-addr.arpa or n.n.ip6.arpa,
// as the range it covers; a partial name covers a wider range.
func reversePrefix(name string) (netip.Prefix, bool) {
	switch {
	case name == "in-addr.arpa":
		return netip.MustParsePrefix("0.0.0.0/0"), true
	case name == "ip6.arpa":
		return netip.MustParsePrefix("::/0"), true
	case strings.HasSuffix(name, ".in-addr.arpa"):
		labels := strings.Split(strings.TrimSuffix(name, ".in-addr.arpa"), ".")
		if len(labels) > 4 {
			return netip.Prefix{}, false
		}
		var b [4]byte
		for i, l := range labels {
			n, err := strconv.Atoi(l)
			if err != nil || n < 0 || n > 255 || (len(l) > 1 && l[0] == '0') {
				return netip.Prefix{}, false
			}
			b[len(labels)-1-i] = byte(n)
		}
		return netip.PrefixFrom(netip.AddrFrom4(b), 8*len(labels)), true
	case strings.HasSuffix(name, ".ip6.arpa"):
		labels := strings.Split(strings.TrimSuffix(name, ".ip6.arpa"), ".")
		if len(labels) > 32 {
			return netip.Prefix{}, false
		}
		var b [16]byte
		for i, l := range labels {
			n, err := strconv.ParseUint(l, 16, 8)
			if err != nil || len(l) != 1 {
				return netip.Prefix{}, false
			}
			pos := len(labels) - 1 - i // nibble index from the left
			if pos%2 == 0 {
				b[pos/2] |= byte(n) << 4
			} else {
				b[pos/2] |= byte(n)
			}
		}
		return netip.PrefixFrom(netip.AddrFrom16(b), 4*len(labels)), true
	}
	return netip.Prefix{}, false
}

// forwardDNS sends q to the upstream and returns its answer, checked to be
// a DNS response to the same ID: DNS only, nothing else passes.
func (s *Server) forwardDNS(q []byte, id uint16, network string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), DNSForwardTimeout)
	defer cancel()
	var d net.Dialer
	c, err := d.DialContext(ctx, network, s.cfg.DNSUpstream)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	deadline, _ := ctx.Deadline()
	_ = c.SetDeadline(deadline)
	var resp []byte
	if network == "tcp" {
		if _, err := c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(q))), q...)); err != nil {
			return nil, err
		}
		var l [2]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return nil, err
		}
		resp = make([]byte, binary.BigEndian.Uint16(l[:]))
		if _, err := io.ReadFull(c, resp); err != nil {
			return nil, err
		}
	} else {
		if _, err := c.Write(q); err != nil {
			return nil, err
		}
		buf := make([]byte, DNSMaxMessage)
		n, err := c.Read(buf)
		if err != nil {
			return nil, err
		}
		resp = buf[:n]
	}
	var p dnsmessage.Parser
	h, err := p.Start(resp)
	if err != nil || !h.Response || h.ID != id {
		return nil, errors.New("the upstream did not answer with DNS")
	}
	return resp, nil
}
