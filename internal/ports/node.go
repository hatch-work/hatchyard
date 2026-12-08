package ports

import (
	"encoding/binary"
	"encoding/hex"
	"net"
	"os"
	"strings"
)

// ProcRoute is where Linux lists a process's IPv4 routes.
const ProcRoute = "/proc/net/route"

// NodePeers is the check a setup listener in a pod uses to tell the port
// forwarder from anyone else. The forwarder runs on the server's own
// network, so its connections reach the pod from the server: from the
// server's address (nodeIP, from the pod's status.hostIP) or, through the
// pod network, from the bridge the pod's default route points at. Any other
// pod has neither address. Loopback is allowed too, for a gateway run by
// hand on the server. routes is the text of /proc/net/route, "" if none.
func NodePeers(nodeIP, routes string) func(net.IP) bool {
	var allowed []net.IP
	if ip := net.ParseIP(strings.TrimSpace(nodeIP)); ip != nil {
		allowed = append(allowed, ip)
	}
	if gw := defaultGateway(routes); gw != nil {
		allowed = append(allowed, gw)
	}
	return func(ip net.IP) bool {
		if ip == nil {
			return false
		}
		if ip.IsLoopback() {
			return true
		}
		for _, a := range allowed {
			if a.Equal(ip) {
				return true
			}
		}
		return false
	}
}

// ReadRoutes is the text of /proc/net/route, or "" where there is none.
func ReadRoutes() string {
	b, err := os.ReadFile(ProcRoute)
	if err != nil {
		return ""
	}
	return string(b)
}

// defaultGateway is the gateway of the IPv4 default route in the text of
// /proc/net/route, or nil.
func defaultGateway(routes string) net.IP {
	for i, line := range strings.Split(routes, "\n") {
		f := strings.Fields(line)
		if i == 0 || len(f) < 3 || f[1] != "00000000" {
			continue
		}
		b, err := hex.DecodeString(f[2])
		if err != nil || len(b) != 4 {
			continue
		}
		// The kernel prints the address in host order, little-endian on
		// every machine Hatchyard runs on.
		v := binary.LittleEndian.Uint32(b)
		ip := net.IPv4(byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
		if ip.IsUnspecified() {
			continue
		}
		return ip
	}
	return nil
}
