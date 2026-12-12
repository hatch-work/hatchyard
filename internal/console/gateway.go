package console

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// gatewayTimeout bounds every request the console makes to a gateway.
const gatewayTimeout = 10 * time.Second

// errRedirect is a gateway answering with a redirect. The console never
// follows one, so an operator key is only ever sent to the address the
// person entered.
var errRedirect = errors.New("the gateway answered with a redirect, which the console does not follow")

// newGatewayHTTPClient is the HTTP client the console talks to gateways with.
// It never follows redirects, gives up after gatewayTimeout, uses no proxy
// and checks every address it dials with s.dialCheck, so a gateway address
// cannot point the console at itself, its host or a private network. An
// injected base client (Config.GatewayHTTP) keeps its timeout and TLS
// settings, but its dialing is replaced by the checked dialer; a base whose
// transport is not an *http.Transport cannot be checked and is refused.
func (s *Server) newGatewayHTTPClient(base *http.Client) (*http.Client, error) {
	var c http.Client
	t := http.DefaultTransport.(*http.Transport).Clone()
	if base != nil {
		c = *base
		switch bt := base.Transport.(type) {
		case nil:
		case *http.Transport:
			t = bt.Clone()
		default:
			return nil, errors.New("the console's gateway HTTP client must use an *http.Transport, so the addresses it dials can be checked")
		}
	}
	t.Proxy = nil // dial the gateway itself, so the address check applies to it
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialer := &net.Dialer{Timeout: s.dialTimeout(), Resolver: s.resolver, Control: func(_, address string, _ syscall.RawConn) error {
			return s.dialCheck(address)
		}}
		return dialer.DialContext(ctx, network, addr)
	}
	// Only the checked dialer may open connections. The deprecated fields are
	// cleared too: a transport that set them would dial around the check.
	//lint:ignore SA1019 clearing the deprecated dial hooks, not using them
	t.DialTLSContext, t.DialTLS, t.Dial = nil, nil, nil
	c.Transport = t
	if c.Timeout == 0 || c.Timeout > gatewayTimeout {
		c.Timeout = gatewayTimeout
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return errRedirect }
	return &c, nil
}

// dialTimeout bounds one connection attempt to a gateway: gatewayTimeout,
// or the shorter gatewayDialTimeout a test set.
func (s *Server) dialTimeout() time.Duration {
	if s.gatewayDialTimeout > 0 && s.gatewayDialTimeout < gatewayTimeout {
		return s.gatewayDialTimeout
	}
	return gatewayTimeout
}

// dialCheck is the dialer's check on the address it is about to connect to,
// after name resolution, on every connection attempt. It reads the server's
// settings at dial time: allowPrivateGateways (HATCHYARD_CONSOLE_ALLOW_PRIVATE_GATEWAYS)
// and, in tests only, allowLoopbackHTTP for 127.0.0.1.
func (s *Server) dialCheck(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("the gateway address %q is not an IP address", host)
	}
	ip = ip.Unmap()
	if s.allowLoopbackHTTP && ip == netip.AddrFrom4([4]byte{127, 0, 0, 1}) {
		return nil
	}
	switch addrClass(ip) {
	case addrNever:
		return fmt.Errorf("the console does not connect to %s", ip)
	case addrPrivate:
		if !s.allowPrivateGateways {
			return fmt.Errorf("the console does not connect to the private address %s", ip)
		}
	}
	return nil
}

// addrKind is how the dial check treats an address.
type addrKind int

const (
	addrPublic  addrKind = iota
	addrPrivate          // refused unless private gateways are allowed
	addrNever            // always refused: loopback, link-local, metadata, reserved
)

func prefixes(ps ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ps))
	for i, p := range ps {
		out[i] = netip.MustParsePrefix(p)
	}
	return out
}

var (
	// neverPrefixes stay refused even with private gateways allowed.
	neverPrefixes = prefixes(
		"0.0.0.0/8",          // "this network"
		"127.0.0.0/8",        // loopback
		"169.254.0.0/16",     // link-local, cloud metadata
		"224.0.0.0/4",        // multicast
		"240.0.0.0/4",        // reserved and broadcast
		"100.100.100.200/32", // a cloud metadata service inside 100.64/10
		"::/96",              // unspecified, loopback, IPv4-compatible
		"fe80::/10",          // link-local
		"ff00::/8",           // multicast
		"fd00:ec2::254/128",  // a cloud metadata service inside fc00::/7
	)
	// privatePrefixes are refused unless private gateways are allowed.
	privatePrefixes = prefixes(
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"100.64.0.0/10",   // shared address space (CGNAT)
		"192.0.0.0/24",    // IETF protocol assignments
		"198.18.0.0/15",   // benchmarking
		"192.0.2.0/24",    // documentation
		"198.51.100.0/24", // documentation
		"203.0.113.0/24",  // documentation
		"fc00::/7",        // unique local
		"2001::/32",       // Teredo
		"2001:db8::/32",   // documentation
		"64:ff9b:1::/48",  // local-use NAT64
		"64:ff9b::/96",    // NAT64 (the embedded IPv4 is checked too)
		"2002::/16",       // 6to4 (the embedded IPv4 is checked too)
	)
	nat64     = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour = netip.MustParsePrefix("2002::/16")
)

// addrClass classifies an address. NAT64 and 6to4 addresses carry an IPv4
// address inside; they count as private, or as never when the IPv4 inside
// is one the console never dials.
func addrClass(ip netip.Addr) addrKind {
	ip = ip.Unmap()
	if !ip.IsValid() {
		return addrNever
	}
	for _, p := range neverPrefixes {
		if p.Contains(ip) {
			return addrNever
		}
	}
	if ip.Is6() {
		b := ip.As16()
		var inner netip.Addr
		switch {
		case nat64.Contains(ip):
			inner = netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
		case sixToFour.Contains(ip):
			inner = netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]})
		}
		if inner.IsValid() && addrClass(inner) == addrNever {
			return addrNever
		}
	}
	for _, p := range privatePrefixes {
		if p.Contains(ip) {
			return addrPrivate
		}
	}
	return addrPublic
}

// gatewayClient is a client for one gateway address and operator key. Its
// calls carry the request ID of their context (requestIDTransport).
func (s *Server) gatewayClient(url, key string) *client.Client {
	return client.New(url, key, client.WithHTTPClient(requestIDClient(s.gatewayHTTP)))
}

// installGateway is the client for a stored install: pinned to its IP when it
// is an ordered server.
func (s *Server) installGateway(in *Install, key string) *client.Client {
	if ip, err := netip.ParseAddr(in.PinIP); err == nil {
		return s.pinnedGatewayClient(in.URL, key, ip)
	}
	return s.gatewayClient(in.URL, key)
}

// pinnedGatewayClient talks to the gateway at url but always connects to ip,
// whatever DNS says for url's host. TLS still checks the certificate for
// url's host name (SNI and Host stay that name), and the dial guard still
// checks ip. An ordered server's address comes from DigitalOcean, so a wrong
// or forged DNS answer for its name cannot send the key elsewhere.
func (s *Server) pinnedGatewayClient(url, key string, ip netip.Addr) *client.Client {
	return client.New(url, key, client.WithHTTPClient(requestIDClient(s.pinnedHTTP(ip))))
}

func (s *Server) pinnedHTTP(ip netip.Addr) *http.Client {
	c := *s.gatewayHTTP
	t := c.Transport.(*http.Transport).Clone()
	dialer := &net.Dialer{Timeout: s.dialTimeout(), Control: func(_, address string, _ syscall.RawConn) error {
		return s.dialCheck(address)
	}}
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	}
	c.Transport = t
	return &c
}

// checkProblem is why a gateway check failed: the status to answer and a
// plain sentence. It never carries what the gateway said, so nothing a
// gateway sends back is shown.
type checkProblem struct {
	status int
	msg    string
}

var (
	problemUnreachable = &checkProblem{http.StatusBadGateway,
		"The console could not reach a Hatchyard gateway at that address. Check the address and that the gateway is running, then try again."}
	problemKey = &checkProblem{http.StatusBadRequest,
		"The gateway did not accept that operator key. Paste the gateway's operator key (not a client key) and try again."}
	problemNotGateway = &checkProblem{http.StatusBadGateway,
		"Something answered at that address, but not like a Hatchyard gateway this console can use. Check the address, and update the gateway if it is older than this console."}
)

// checkGateway checks an install before it is stored: /healthz, then the
// install id, then the bundle list, all three with the key. It returns the
// gateway's install id.
func (s *Server) checkGateway(ctx context.Context, url, key string) (string, *checkProblem) {
	return checkGatewayWith(ctx, s.gatewayClient(url, key))
}

// checkGatewayWith runs the gateway check with a ready client.
func checkGatewayWith(ctx context.Context, c *client.Client) (string, *checkProblem) {
	if err := c.Health(ctx); err != nil {
		return "", problemUnreachable
	}
	id, err := c.InstallID(ctx)
	if err != nil {
		return "", gatewayProblem(err)
	}
	if !isInstallID(id) {
		return "", problemNotGateway
	}
	if _, err := c.ListBundles(ctx); err != nil {
		return "", gatewayProblem(err)
	}
	return id, nil
}

func gatewayProblem(err error) *checkProblem {
	switch client.StatusCode(err) {
	case 0:
		return problemUnreachable
	case http.StatusUnauthorized, http.StatusForbidden:
		return problemKey
	}
	return problemNotGateway
}

// isInstallID reports whether id looks like a gateway install id or a
// console install row id: 16 bytes as 32 lower-case hex characters.
func isInstallID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
