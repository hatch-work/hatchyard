package tunnel

import (
	"encoding/binary"
	"errors"
	"io"
	"net/netip"
)

// proxyV2Sig opens every PROXY protocol version 2 header.
var proxyV2Sig = []byte("\r\n\r\n\x00\r\nQUIT\n")

// proxyV2Header is the PROXY protocol v2 header for one TCP stream over
// IPv4: version 2, command PROXY, then the source and destination. Traefik's
// tunnel entrypoint reads it and takes src as the client's address.
func proxyV2Header(src, dst netip.AddrPort) ([]byte, error) {
	if !src.Addr().Is4() || !dst.Addr().Is4() {
		return nil, errors.New("the PROXY header is written for IPv4 only")
	}
	h := make([]byte, 0, 16+12)
	h = append(h, proxyV2Sig...)
	h = append(h, 0x21) // version 2, PROXY
	h = append(h, 0x11) // TCP over IPv4
	h = binary.BigEndian.AppendUint16(h, 12)
	s, d := src.Addr().As4(), dst.Addr().As4()
	h = append(h, s[:]...)
	h = append(h, d[:]...)
	h = binary.BigEndian.AppendUint16(h, src.Port())
	h = binary.BigEndian.AppendUint16(h, dst.Port())
	return h, nil
}

// ReadProxyV2 reads one PROXY protocol v2 header for TCP over IPv4 and
// returns its source and destination. Tests and checks use it; the tunnel
// itself only writes headers.
func ReadProxyV2(r io.Reader) (src, dst netip.AddrPort, err error) {
	head := make([]byte, 16)
	if _, err = io.ReadFull(r, head); err != nil {
		return src, dst, err
	}
	if string(head[:12]) != string(proxyV2Sig) || head[12] != 0x21 || head[13] != 0x11 {
		return src, dst, errors.New("not a PROXY v2 header for TCP over IPv4")
	}
	n := binary.BigEndian.Uint16(head[14:16])
	if n < 12 {
		return src, dst, errors.New("PROXY v2 address block too short")
	}
	body := make([]byte, n)
	if _, err = io.ReadFull(r, body); err != nil {
		return src, dst, err
	}
	src = netip.AddrPortFrom(netip.AddrFrom4([4]byte(body[0:4])), binary.BigEndian.Uint16(body[8:10]))
	dst = netip.AddrPortFrom(netip.AddrFrom4([4]byte(body[4:8])), binary.BigEndian.Uint16(body[10:12]))
	return src, dst, nil
}
