package tunnel

import (
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// PersonConfig makes one person's VPN setup for the standard WireGuard
// apps, with a new key. The private key is in the returned text and
// nowhere else: nothing is stored, so the text is shown once and the
// caller registers only pub (with SetDevice, kind person).
//
// endpointHost is the workspace's connect name, connect.<slug>.<domain>.
// The device reaches only the server's address: its apps, through the
// names the tunnel's resolver answers there, and that resolver itself.
func PersonConfig(serverKey PublicKey, addr netip.Addr, endpointHost string) (text string, pub PublicKey, err error) {
	if serverKey == (PublicKey{}) {
		return "", pub, errors.New("the server's key is missing")
	}
	if err := ValidPeerAddr(addr); err != nil {
		return "", pub, err
	}
	if !validHostName(endpointHost) {
		return "", pub, fmt.Errorf("%q is not a host name", endpointHost)
	}
	k, err := GenerateKey()
	if err != nil {
		return "", pub, err
	}
	var b strings.Builder
	b.WriteString("[Interface]\n")
	b.WriteString("PrivateKey = " + k.encode() + "\n")
	b.WriteString("Address = " + netip.PrefixFrom(addr, 32).String() + "\n")
	b.WriteString("DNS = " + ServerAddr.String() + "\n")
	b.WriteString("\n[Peer]\n")
	b.WriteString("PublicKey = " + serverKey.String() + "\n")
	b.WriteString("Endpoint = " + endpointHost + ":" + strconv.Itoa(UDPPort) + "\n")
	b.WriteString("AllowedIPs = " + netip.PrefixFrom(ServerAddr, 32).String() + "\n")
	b.WriteString("PersistentKeepalive = " + strconv.Itoa(KeepaliveSeconds) + "\n")
	return b.String(), k.Public(), nil
}

// validHostName accepts a DNS name: labels of letters, digits and hyphens.
// Anything else could break the config's lines.
func validHostName(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}
