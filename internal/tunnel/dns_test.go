package tunnel

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

// fakeUpstreamDNS answers every A query with 192.0.2.44, over UDP.
type fakeUpstreamDNS struct {
	pc    net.PacketConn
	count atomic.Int64
}

func newFakeUpstreamDNS(t *testing.T) *fakeUpstreamDNS {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	f := &fakeUpstreamDNS{pc: pc}
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			f.count.Add(1)
			var p dnsmessage.Parser
			h, err := p.Start(buf[:n])
			if err != nil {
				continue
			}
			q, err := p.Question()
			if err != nil {
				continue
			}
			b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: h.ID, Response: true})
			_ = b.StartQuestions()
			_ = b.Question(q)
			_ = b.StartAnswers()
			_ = b.AResource(dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET, TTL: 30},
				dnsmessage.AResource{A: [4]byte{192, 0, 2, 44}})
			out, _ := b.Finish()
			_, _ = pc.WriteTo(out, from)
		}
	}()
	return f
}

func dnsQuery(t *testing.T, id uint16, name string, typ dnsmessage.Type) []byte {
	t.Helper()
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id, RecursionDesired: true})
	_ = b.StartQuestions()
	_ = b.Question(dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: typ, Class: dnsmessage.ClassINET})
	out, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

type dnsAnswer struct {
	rcode dnsmessage.RCode
	a     []netip.Addr
	n     int
}

func parseAnswer(t *testing.T, b []byte) dnsAnswer {
	t.Helper()
	var p dnsmessage.Parser
	h, err := p.Start(b)
	if err != nil {
		t.Fatal(err)
	}
	_ = p.SkipAllQuestions()
	ans, err := p.AllAnswers()
	if err != nil {
		t.Fatal(err)
	}
	out := dnsAnswer{rcode: h.RCode, n: len(ans)}
	for _, r := range ans {
		if a, ok := r.Body.(*dnsmessage.AResource); ok {
			out.a = append(out.a, netip.AddrFrom4(a.A))
		}
	}
	return out
}

// askUDP sends q from a device to the tunnel's resolver and waits for an
// answer, or returns nil after the timeout.
func askUDP(t *testing.T, tnet *netstack.Net, q []byte, timeout time.Duration) []byte {
	t.Helper()
	c, err := tnet.DialUDPAddrPort(netip.AddrPort{}, netip.AddrPortFrom(ServerAddr, DNSPort))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(timeout))
	if _, err := c.Write(q); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4096)
	n, err := c.Read(buf)
	if err != nil {
		return nil
	}
	return buf[:n]
}

func dnsRig(t *testing.T, cfg Config) (*Server, *netstack.Net, *fakeUpstreamDNS) {
	t.Helper()
	up := newFakeUpstreamDNS(t)
	cfg.DNSUpstream = up.pc.LocalAddr().String()
	s, _ := testServer(t, cfg)
	k, _ := GenerateKey()
	if err := s.SetDevice(Device{PublicKey: k.Public(), Addr: addrA, Workspace: "team-a", Kind: KindPerson}); err != nil {
		t.Fatal(err)
	}
	s.SetPrivateNames("team-a", []string{"App.Team-A.example.com."})
	s.SetPrivateNames("team-b", []string{"secret.team-b.example.com"})
	return s, testDevice(t, s, k, addrA), up
}

func TestDNSAnswersOwnPrivateNames(t *testing.T) {
	_, dev, up := dnsRig(t, Config{})
	got := parseAnswer(t, askUDP(t, dev, dnsQuery(t, 1, "app.team-a.example.com.", dnsmessage.TypeA), 5*time.Second))
	if got.rcode != dnsmessage.RCodeSuccess || len(got.a) != 1 || got.a[0] != ServerAddr {
		t.Fatalf("A: %+v", got)
	}
	got = parseAnswer(t, askUDP(t, dev, dnsQuery(t, 2, "app.team-a.example.com.", dnsmessage.TypeAAAA), 5*time.Second))
	if got.rcode != dnsmessage.RCodeSuccess || got.n != 0 {
		t.Fatalf("AAAA: %+v", got)
	}
	if up.count.Load() != 0 {
		t.Fatal("a private name went upstream")
	}
}

func TestDNSRefusesAnotherWorkspacesName(t *testing.T) {
	_, dev, up := dnsRig(t, Config{})
	got := parseAnswer(t, askUDP(t, dev, dnsQuery(t, 3, "secret.team-b.example.com.", dnsmessage.TypeA), 5*time.Second))
	if got.rcode != dnsmessage.RCodeRefused || got.n != 0 {
		t.Fatalf("got %+v", got)
	}
	if up.count.Load() != 0 {
		t.Fatal("another workspace's name went upstream")
	}
}

func TestDNSForwardsOtherNames(t *testing.T) {
	_, dev, up := dnsRig(t, Config{})
	got := parseAnswer(t, askUDP(t, dev, dnsQuery(t, 4, "www.example.org.", dnsmessage.TypeA), 5*time.Second))
	if got.rcode != dnsmessage.RCodeSuccess || len(got.a) != 1 || got.a[0].String() != "192.0.2.44" {
		t.Fatalf("got %+v", got)
	}
	if up.count.Load() != 1 {
		t.Fatalf("upstream saw %d queries", up.count.Load())
	}
}

func TestDNSOverTCP(t *testing.T) {
	_, dev, _ := dnsRig(t, Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := dev.DialContextTCPAddrPort(ctx, netip.AddrPortFrom(ServerAddr, DNSPort))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	q := dnsQuery(t, 5, "app.team-a.example.com.", dnsmessage.TypeA)
	_, _ = c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(q))), q...))
	var l [2]byte
	if _, err := io.ReadFull(c, l[:]); err != nil {
		t.Fatal(err)
	}
	resp := make([]byte, binary.BigEndian.Uint16(l[:]))
	if _, err := io.ReadFull(c, resp); err != nil {
		t.Fatal(err)
	}
	if got := parseAnswer(t, resp); len(got.a) != 1 || got.a[0] != ServerAddr {
		t.Fatalf("got %+v", got)
	}
}

func TestDNSRefusesUnknownSources(t *testing.T) {
	s, _, up := dnsRig(t, Config{})
	// The device layer already drops packets from unknown addresses; this
	// checks the resolver's own refusal underneath.
	resp := s.answerDNS(dnsQuery(t, 6, "www.example.org.", dnsmessage.TypeA), addrB, "udp")
	if got := parseAnswer(t, resp); got.rcode != dnsmessage.RCodeRefused {
		t.Fatalf("got %+v", got)
	}
	resp = s.answerDNS(dnsQuery(t, 7, "app.team-a.example.com.", dnsmessage.TypeA), addrB, "udp")
	if got := parseAnswer(t, resp); got.rcode != dnsmessage.RCodeRefused || got.n != 0 {
		t.Fatalf("private name answered to an unknown source: %+v", got)
	}
	if up.count.Load() != 0 {
		t.Fatal("an unknown source's query went upstream")
	}
}

func TestDNSRateLimitsEachDevice(t *testing.T) {
	s, _, up := dnsRig(t, Config{dnsRate: 1, dnsBurst: 3})
	refused := 0
	for i := 0; i < 10; i++ {
		resp := s.answerDNS(dnsQuery(t, uint16(10+i), "www.example.org.", dnsmessage.TypeA), addrA, "udp")
		if parseAnswer(t, resp).rcode == dnsmessage.RCodeRefused {
			refused++
		}
	}
	if refused < 6 || up.count.Load() > 4 {
		t.Fatalf("refused %d of 10, upstream saw %d", refused, up.count.Load())
	}
	// Private names aren't limited: they cost the upstream nothing.
	if got := parseAnswer(t, s.answerDNS(dnsQuery(t, 99, "app.team-a.example.com.", dnsmessage.TypeA), addrA, "udp")); len(got.a) != 1 {
		t.Fatalf("private name limited: %+v", got)
	}
}

func TestDNSSurvivesMalformedPackets(t *testing.T) {
	s, dev, _ := dnsRig(t, Config{})
	for _, junk := range [][]byte{nil, {0}, {1, 2, 3}, make([]byte, 12), append(dnsQuery(t, 1, "a.example.org.", dnsmessage.TypeA)[:14], 0xff)} {
		if resp := s.answerDNS(junk, addrA, "udp"); resp != nil {
			if _, err := (&dnsmessage.Parser{}).Start(resp); err != nil {
				t.Fatalf("junk %v gave an unreadable answer", junk)
			}
		}
	}
	// A response sent as a query is dropped.
	resp := dnsQuery(t, 1, "a.example.org.", dnsmessage.TypeA)
	resp[2] |= 0x80
	if s.answerDNS(resp, addrA, "udp") != nil {
		t.Fatal("a response was answered")
	}
	// And the resolver still answers afterwards.
	if got := parseAnswer(t, askUDP(t, dev, dnsQuery(t, 8, "app.team-a.example.com.", dnsmessage.TypeA), 5*time.Second)); len(got.a) != 1 {
		t.Fatalf("resolver broken after junk: %+v", got)
	}
}

func TestResolvConfUpstream(t *testing.T) {
	cases := map[string]string{
		"# k3s\nsearch team-a.svc.cluster.local svc.cluster.local\nnameserver 192.0.2.53\nnameserver 192.0.2.54\noptions ndots:5\n": "192.0.2.53:53",
		"; comment\n  nameserver\t2001:db8::53 \n":           "[2001:db8::53]:53",
		"nameserver fe80::1%eth0\nnameserver 198.51.100.7\n": "198.51.100.7:53",
		"search example.com\n":                               "",
		"nameserver not-an-ip\n":                             "",
		"":                                                   "",
	}
	for in, want := range cases {
		if got := resolvConfUpstream(in); got != want {
			t.Errorf("resolvConfUpstream(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNewTakesTheDNSUpstreamFromResolvConf(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "resolv.conf")
	if err := os.WriteFile(conf, []byte("nameserver 192.0.2.53\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	k, _ := GenerateKey()
	s, err := New(Config{PrivateKey: k, UDPAddr: "127.0.0.1:0", Upstream: "127.0.0.1:1", resolvConf: conf})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s.cfg.DNSUpstream != "192.0.2.53:53" {
		t.Fatalf("upstream %q", s.cfg.DNSUpstream)
	}
	_, err = New(Config{PrivateKey: k, UDPAddr: "127.0.0.1:0", Upstream: "127.0.0.1:1", resolvConf: filepath.Join(dir, "missing")})
	if err == nil || !strings.Contains(err.Error(), "--dns-upstream") {
		t.Fatalf("no resolver anywhere: %v", err)
	}
}

// dnsTCP opens a TCP connection from a device to the resolver.
func dnsTCP(t *testing.T, dev *netstack.Net) net.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := dev.DialContextTCPAddrPort(ctx, netip.AddrPortFrom(ServerAddr, DNSPort))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestDNSOverTCPRefusesBadFrames(t *testing.T) {
	_, dev, _ := dnsRig(t, Config{})
	// A zero-length message: closed, no answer.
	c := dnsTCP(t, dev)
	_, _ = c.Write([]byte{0, 0})
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if n, _ := c.Read(make([]byte, 2)); n != 0 {
		t.Fatal("a zero-length message was answered")
	}
	// A length longer than what follows: no answer, no hang for others.
	c2 := dnsTCP(t, dev)
	_, _ = c2.Write([]byte{0x10, 0x00, 1, 2, 3})
	_ = c2.SetReadDeadline(time.Now().Add(time.Second))
	if n, _ := c2.Read(make([]byte, 2)); n != 0 {
		t.Fatal("a short message was answered")
	}
	if got := parseAnswer(t, askUDP(t, dev, dnsQuery(t, 11, "app.team-a.example.com.", dnsmessage.TypeA), 5*time.Second)); len(got.a) != 1 {
		t.Fatalf("resolver stuck: %+v", got)
	}
}

func TestDNSOverTCPIsCappedPerDevice(t *testing.T) {
	_, dev, _ := dnsRig(t, Config{})
	for i := 0; i < MaxDNSConnsPerDevice; i++ {
		dnsTCP(t, dev)
	}
	time.Sleep(200 * time.Millisecond)
	extra := dnsTCP(t, dev)
	q := dnsQuery(t, 12, "app.team-a.example.com.", dnsmessage.TypeA)
	_, _ = extra.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(q))), q...))
	_ = extra.SetReadDeadline(time.Now().Add(3 * time.Second))
	if n, _ := extra.Read(make([]byte, 2)); n != 0 {
		t.Fatal("a device held more TCP connections to the resolver than the cap")
	}
}

func TestPrivateNamesUpdateLive(t *testing.T) {
	s, dev, _ := dnsRig(t, Config{})
	s.SetPrivateNames("team-a", []string{"new.team-a.example.com"})
	if got := parseAnswer(t, askUDP(t, dev, dnsQuery(t, 9, "new.team-a.example.com.", dnsmessage.TypeA), 5*time.Second)); len(got.a) != 1 {
		t.Fatalf("new name not answered: %+v", got)
	}
	if got := parseAnswer(t, askUDP(t, dev, dnsQuery(t, 10, "app.team-a.example.com.", dnsmessage.TypeA), 5*time.Second)); len(got.a) == 1 && got.a[0] == ServerAddr {
		t.Fatal("a removed name still answered privately")
	}
}
