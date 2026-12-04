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
// It never follows redirects and gives up after gatewayTimeout. With base nil
// it dials only public addresses (see refuseInternal); a base client (tests)
// keeps its own transport.
func newGatewayHTTPClient(base *http.Client) *http.Client {
	var c http.Client
	if base != nil {
		c = *base
	} else {
		dialer := &net.Dialer{Timeout: gatewayTimeout, Control: refuseInternal}
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = nil // dial the gateway itself, so the address check applies to it
		t.DialContext = dialer.DialContext
		c.Transport = t
	}
	if c.Timeout == 0 || c.Timeout > gatewayTimeout {
		c.Timeout = gatewayTimeout
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return errRedirect }
	return &c
}

// refuseInternal is the dialer's check on the address it is about to connect
// to, after name resolution: the console's own loopback, link-local
// addresses (where cloud metadata services live), unspecified and multicast
// addresses are refused, so a gateway address cannot point the console at
// itself or its host.
func refuseInternal(network, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("the gateway address %q is not an IP address", host)
	}
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() {
		return fmt.Errorf("the console does not connect to %s", ip)
	}
	return nil
}

// gatewayClient is a client for one install's gateway and operator key.
func (s *Server) gatewayClient(url, key string) *client.Client {
	return client.New(url, key, client.WithHTTPClient(s.gatewayHTTP))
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
	c := s.gatewayClient(url, key)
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
