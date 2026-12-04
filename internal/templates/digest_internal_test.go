package templates

import (
	"net/netip"
	"testing"
)

func TestIsPublicAddr(t *testing.T) {
	for _, a := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "0.0.0.0",
		"::1", "fe80::1", "fc00::1", "::ffff:10.0.0.1", "64:ff9b::a00:1", "224.0.0.1"} {
		if isPublicAddr(netip.MustParseAddr(a)) {
			t.Errorf("%s counted as public", a)
		}
	}
	for _, a := range []string{"8.8.8.8", "104.16.0.1", "2606:4700::1"} {
		if !isPublicAddr(netip.MustParseAddr(a)) {
			t.Errorf("%s counted as private", a)
		}
	}
}

func TestAllowedHost(t *testing.T) {
	for host, ok := range map[string]bool{
		"auth.docker.io": true, "registry-1.docker.io": true, "ghcr.io": true,
		"metadata.internal": false, "10.0.0.1": false, "evil.example": false,
	} {
		if allowedHost(host, "") != ok {
			t.Errorf("%s: want %v", host, ok)
		}
	}
	if !allowedHost("token.quay.io", "quay.io") || allowedHost("quay.io.evil.example", "quay.io") {
		t.Error("registry domain rule")
	}
}
