//go:build linux

package ts

import (
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"syscall"

	"golang.org/x/sys/unix"
)

// originalDst is where a redirected connection was going: the address
// conntrack recorded before the DNAT (SO_ORIGINAL_DST, the call transparent
// proxies such as Envoy's original_dst listener filter make).
func originalDst(c net.Conn) (netip.AddrPort, error) {
	tc, ok := c.(*net.TCPConn)
	if !ok {
		return netip.AddrPort{}, errors.New("not a TCP connection")
	}
	rc, err := tc.SyscallConn()
	if err != nil {
		return netip.AddrPort{}, err
	}
	var out netip.AddrPort
	var serr error
	err = rc.Control(func(fd uintptr) {
		local := tc.LocalAddr().(*net.TCPAddr)
		if local.IP.To4() != nil {
			var m *unix.IPv6Mreq // a struct the size of sockaddr_in plus padding, the usual way to read it
			m, serr = unix.GetsockoptIPv6Mreq(int(fd), syscall.SOL_IP, unix.SO_ORIGINAL_DST)
			if serr == nil {
				port := binary.BigEndian.Uint16(m.Multiaddr[2:4])
				out = netip.AddrPortFrom(netip.AddrFrom4([4]byte(m.Multiaddr[4:8])), port)
			}
			return
		}
		var mi *unix.IPv6MTUInfo
		mi, serr = unix.GetsockoptIPv6MTUInfo(int(fd), syscall.SOL_IPV6, unix.SO_ORIGINAL_DST) // IP6T_SO_ORIGINAL_DST has the same number
		if serr == nil {
			p := mi.Addr.Port
			port := p>>8 | p<<8 // network order
			out = netip.AddrPortFrom(netip.AddrFrom16(mi.Addr.Addr), port)
		}
	})
	if err != nil {
		return netip.AddrPort{}, err
	}
	return out, serr
}
