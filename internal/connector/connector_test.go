package connector

import (
	"net"
	"net/netip"
	"strings"
	"syscall"
	"testing"

	"github.com/hatch-work/hatchyard/internal/tunnel"
)

func TestParseMode(t *testing.T) {
	for in, want := range map[string]Mode{"": ModeAuto, "auto": ModeAuto, "UDP": ModeUDP, " tcp ": ModeTCP} {
		if got, err := ParseMode(in); err != nil || got != want {
			t.Errorf("ParseMode(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := ParseMode("quic"); err == nil {
		t.Error("quic accepted")
	}
}

func TestSplitEndpoint(t *testing.T) {
	cases := map[string]struct {
		host string
		port uint16
	}{
		"connect.team.example.com":      {"connect.team.example.com", tunnel.UDPPort},
		"connect.team.example.com:5000": {"connect.team.example.com", 5000},
		"192.0.2.10":                    {"192.0.2.10", tunnel.UDPPort},
		"[2001:db8::1]:7":               {"2001:db8::1", 7},
	}
	for in, want := range cases {
		h, p, err := splitEndpoint(in)
		if err != nil || h != want.host || p != want.port {
			t.Errorf("splitEndpoint(%q) = %q %d %v", in, h, p, err)
		}
	}
	for _, bad := range []string{"", "host:0", "host:99999", "a b"} {
		if _, _, err := splitEndpoint(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestOverlapWarning(t *testing.T) {
	none := []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/0"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("100.64.0.0/16"),
		netip.MustParsePrefix("fe80::/64"),
	}
	if w := overlapWarning(none); w != "" {
		t.Fatalf("warning without a clash: %s", w)
	}
	clash := append(none, netip.MustParsePrefix("100.101.7.3/24"), netip.MustParsePrefix("100.64.0.0/10"))
	w := overlapWarning(clash)
	for _, want := range []string{"100.96.0.0/12", "100.101.7.0/24", "100.64.0.0/10", "Another VPN"} {
		if !strings.Contains(w, want) {
			t.Fatalf("warning %q lacks %q", w, want)
		}
	}
	for _, banned := range []string{"WireGuard", "peer", "netstack"} {
		if strings.Contains(w, banned) {
			t.Fatalf("warning says %q", banned)
		}
	}
}

func TestParseProcRoute(t *testing.T) {
	raw := "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
		"eth0\t00000000\t010200C0\t0003\t0\t0\t0\t00000000\t0\t0\t0\n" +
		"tailscale0\t00006564\t00000000\t0001\t0\t0\t0\t0000FFFF\t0\t0\t0\n"
	got := parseProcRoute(raw)
	if len(got) != 2 || got[0].String() != "0.0.0.0/0" || got[1].String() != "100.101.0.0/16" {
		t.Fatalf("got %v", got)
	}
}

func TestNewRefusesIncompleteConfig(t *testing.T) {
	sk, _ := tunnel.GenerateKey()
	ck, _ := tunnel.GenerateKey()
	good := Config{
		ServerKey: sk.Public(), Endpoint: "connect.team.example.com", PrivateKey: ck,
		Addr: netip.MustParseAddr("100.96.1.2"), AllowNames: []string{appName},
		HTTPSListen: "127.0.0.1:0", HTTPListen: "127.0.0.1:0",
	}
	c, err := New(good)
	if err != nil {
		t.Fatal(err)
	}
	if c.cfg.FallbackURL != "wss://connect.team.example.com/tunnel" {
		t.Fatalf("fallback URL %q", c.cfg.FallbackURL)
	}
	c.Close()
	breakers := map[string]func(*Config){
		"server key":  func(c *Config) { c.ServerKey = tunnel.PublicKey{} },
		"own key":     func(c *Config) { c.PrivateKey = tunnel.PrivateKey{} },
		"address":     func(c *Config) { c.Addr = tunnel.ServerAddr },
		"endpoint":    func(c *Config) { c.Endpoint = "" },
		"allow names": func(c *Config) { c.AllowNames = []string{" "} },
	}
	for what, breakIt := range breakers {
		cfg := good
		breakIt(&cfg)
		if c, err := New(cfg); err == nil {
			c.Close()
			t.Errorf("missing %s accepted", what)
		}
	}
}

func TestPortTakenSaysSo(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	sk, _ := tunnel.GenerateKey()
	ck, _ := tunnel.GenerateKey()
	_, err = New(Config{
		ServerKey: sk.Public(), Endpoint: "connect.team.example.com", PrivateKey: ck,
		Addr: netip.MustParseAddr("100.96.1.2"), AllowNames: []string{appName},
		HTTPSListen: ln.Addr().String(), HTTPListen: "127.0.0.1:0",
	})
	if err == nil || !strings.Contains(err.Error(), "already used by another program") {
		t.Fatalf("got %v", err)
	}
}

func TestNameSet(t *testing.T) {
	s := newNameSet([]string{"App.Example.com.", " other.example.com "}, nil)
	for _, ok := range []string{"app.example.com", "APP.EXAMPLE.COM", "other.example.com."} {
		if !s.allows(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, no := range []string{"", "x.app.example.com", "example.com", "app.example.com.evil.test"} {
		if s.allows(no) {
			t.Errorf("%q allowed", no)
		}
	}
}

// The join's suffix lets the team's names through, and nothing that only
// looks like them.
func TestNameSetSuffix(t *testing.T) {
	s := newNameSet(nil, []string{".Team.Example.com", "nodot.example.com", "."})
	for _, ok := range []string{"wiki.team.example.com", "WIKI.team.example.com.", "a.b.team.example.com"} {
		if !s.allows(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, no := range []string{"team.example.com", ".team.example.com", "wikiteam.example.com", "wiki.team.example.com.evil.test", "x.nodot.example.com", "example.com"} {
		if s.allows(no) {
			t.Errorf("%q allowed", no)
		}
	}
	if newNameSet(nil, []string{"."}).empty() != true {
		t.Error("a bare dot counts as a suffix")
	}
}

// A refused port says what usually takes the permission away.
func TestPortTakenPermissionNamesTheDockerSettings(t *testing.T) {
	err := portTaken(":443", syscall.EACCES, "private app names need port 443")
	for _, want := range []string{":443", "no-new-privileges", "rootless"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%q lacks %q", err, want)
		}
	}
}
