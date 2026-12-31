package netx

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
)

// ProxySignature is what every PROXY protocol v2 header begins with.
const ProxySignature = "\r\n\r\n\x00\r\nQUIT\n"

// ProxyHeader is a PROXY protocol v2 header (haproxy.org, doc/proxy-protocol.txt
// §2.2): the signature, the PROXY command over TCP, then the client's and the
// proxy's addresses and ports. Unknown addresses send LOCAL (no address).
func ProxyHeader(src, dst net.Addr) []byte {
	b := []byte(ProxySignature)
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

// ReadProxyHeader reads a PROXY protocol v2 header of a TCP connection, and not a byte
// of what comes after it: who connected, and which address they connected to. Both are
// invalid for LOCAL, a check of the proxy's own.
func ReadProxyHeader(r io.Reader) (src, dst netip.AddrPort, err error) {
	h := make([]byte, 16)
	if _, err := io.ReadFull(r, h); err != nil {
		return src, dst, err
	}
	if string(h[:12]) != ProxySignature || h[12]>>4 != 2 {
		return src, dst, errors.New("no PROXY protocol v2 header")
	}
	rest := int64(binary.BigEndian.Uint16(h[14:]))
	body := make([]byte, min(rest, 36)) // the addresses; what may follow them is read past
	if _, err := io.ReadFull(r, body); err != nil {
		return src, dst, err
	}
	if _, err := io.CopyN(io.Discard, r, rest-int64(len(body))); err != nil {
		return src, dst, err
	}
	port := func(at int) uint16 { return binary.BigEndian.Uint16(body[at:]) }
	switch {
	case h[12]&15 == 0:
		return src, dst, nil
	case h[12]&15 != 1:
		return src, dst, errors.New("the PROXY header has an unknown command")
	case h[13] == 0x11 && len(body) >= 12:
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte(body[:4])), port(8)), netip.AddrPortFrom(netip.AddrFrom4([4]byte(body[4:8])), port(10)), nil
	case h[13] == 0x21 && len(body) >= 36:
		return netip.AddrPortFrom(netip.AddrFrom16([16]byte(body[:16])).Unmap(), port(32)), netip.AddrPortFrom(netip.AddrFrom16([16]byte(body[16:32])).Unmap(), port(34)), nil
	}
	return src, dst, errors.New("the PROXY header has no address of a TCP connection")
}
