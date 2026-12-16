//go:build !linux

package ts

import (
	"errors"
	"net"
	"net/netip"
)

func originalDst(net.Conn) (netip.AddrPort, error) {
	return netip.AddrPort{}, errors.New("e/ts redirects connections with nftables, which needs Linux")
}
