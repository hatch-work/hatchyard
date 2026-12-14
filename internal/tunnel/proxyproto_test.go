package tunnel

import (
	"bytes"
	"net/netip"
	"testing"
)

func TestProxyV2RoundTrip(t *testing.T) {
	src := netip.MustParseAddrPort("100.96.1.2:40000")
	dst := netip.MustParseAddrPort("100.96.0.1:443")
	h, err := proxyV2Header(src, dst)
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != 28 {
		t.Fatalf("header is %d bytes, want 28", len(h))
	}
	gs, gd, err := ReadProxyV2(bytes.NewReader(append(h, "rest"...)))
	if err != nil || gs != src || gd != dst {
		t.Fatalf("got %s %s %v", gs, gd, err)
	}
	if _, err := proxyV2Header(netip.MustParseAddrPort("[::1]:1"), dst); err == nil {
		t.Fatal("IPv6 source accepted")
	}
	if _, _, err := ReadProxyV2(bytes.NewReader([]byte("GET / HTTP/1.1\r\n\r\n"))); err == nil {
		t.Fatal("HTTP read as a PROXY header")
	}
}
