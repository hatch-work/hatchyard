package ports

import (
	"net"
	"testing"
)

func TestNodePeers(t *testing.T) {
	routes := "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
		"eth0\t00000000\t0100000A\t0003\t0\t0\t0\t00000000\t0\t0\t0\n" +
		"eth0\t0000000A\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0\n"
	allow := NodePeers("192.0.2.10", routes)
	for ip, want := range map[string]bool{
		"10.0.0.1":    true,  // the pod's default gateway: the bridge on the server
		"192.0.2.10":  true,  // the server's own address
		"127.0.0.1":   true,  // a gateway run by hand on the server
		"10.0.0.7":    false, // another pod
		"192.0.2.11":  false,
		"203.0.113.5": false,
	} {
		if got := allow(net.ParseIP(ip)); got != want {
			t.Errorf("%s: allowed %v, want %v", ip, got, want)
		}
	}
	if NodePeers("", "")(net.ParseIP("10.0.0.1")) {
		t.Fatal("with nothing known only loopback may be allowed")
	}
	if NodePeers("", routes)(nil) {
		t.Fatal("an unknown peer was allowed")
	}
}
