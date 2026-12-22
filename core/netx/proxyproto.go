package netx

import (
	"encoding/binary"
	"net"
)

// ProxyHeader is a PROXY protocol v2 header (haproxy.org, doc/proxy-protocol.txt
// §2.2): the signature, the PROXY command over TCP, then the client's and the
// proxy's addresses and ports. Unknown addresses send LOCAL (no address).
func ProxyHeader(src, dst net.Addr) []byte {
	b := []byte("\r\n\r\n\x00\r\nQUIT\n")
	s, ok1 := src.(*net.TCPAddr)
	d, ok2 := dst.(*net.TCPAddr)
	if !ok1 || !ok2 || s.IP.To16() == nil || d.IP.To16() == nil {
		return append(b, 0x20, 0x00, 0, 0)
	}
	if s4, d4 := s.IP.To4(), d.IP.To4(); s4 != nil && d4 != nil {
		b = append(b, 0x21, 0x11, 0, 12)
		b = append(append(b, s4...), d4...)
	} else {
		b = append(b, 0x21, 0x21, 0, 36)
		b = append(append(b, s.IP.To16()...), d.IP.To16()...)
	}
	b = binary.BigEndian.AppendUint16(b, uint16(s.Port)) //nolint:gosec // a port fits
	return binary.BigEndian.AppendUint16(b, uint16(d.Port))
}
