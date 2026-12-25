// Package vmnet joins a virtual machine's tap to the network namespace that a
// network component made. c/microvm and c/kvm share it: both guests have a
// root of their own who sends what they like, so the rules that hold them to
// their own addresses are the same and are here once.
package vmnet

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
)

// Link is the namespace's interface, whose addresses the guest gets.
type Link struct {
	Dev       string
	MAC       string // the guest's
	MTU       int
	Addresses []netip.Prefix
}

// LinkLocal is the address a kernel makes from a MAC (RFC 4291, appendix A).
func LinkLocal(mac net.HardwareAddr) netip.Addr {
	if len(mac) != 6 {
		return netip.Addr{}
	}
	return netip.AddrFrom16([16]byte{0xfe, 0x80, 8: mac[0] ^ 2, mac[1], mac[2], 0xff, 0xfe, mac[3], mac[4], mac[5]})
}

// Rules is the namespace's nftables table, replacing one of an earlier VM:
// every frame goes from the interface to the tap and back, and what leaves the
// tap must carry the guest's own addresses.
//
// nftables rather than tc: the network component needs nft already, tc is a
// package of its own on Fedora and Alpine, and one table with a policy says
// "everything else is dropped" where tc needs a last filter for it.
func (n Link) Rules(table, tap string) (string, error) {
	mac, err := net.ParseMAC(n.MAC)
	if err != nil || len(mac) != 6 {
		return "", fmt.Errorf("the workload's interface %s has no usable MAC address (%q)", n.Dev, n.MAC)
	}
	if n.Dev == "" || strings.ContainsAny(n.Dev, "\"\\\n ") {
		return "", fmt.Errorf("the interface name %q is not usable", n.Dev)
	}
	var v4 []string
	v6 := []netip.Addr{LinkLocal(mac)}
	for _, a := range n.Addresses {
		if a.Addr().Is4() {
			v4 = append(v4, a.Addr().String())
		} else if a.Addr() != v6[0] {
			v6 = append(v6, a.Addr())
		}
	}
	if len(v4)+len(v6) == 1 {
		return "", errors.New("it has no address")
	}
	to := fmt.Sprintf("fwd to %q", n.Dev)
	var out []string
	add := func(format string, a ...any) { out = append(out, fmt.Sprintf(format, a...)) }
	add("ether saddr != %s drop", mac)
	add("ether type != { ip, ip6, arp } drop") // no VLAN tags either
	if len(v4) > 0 {
		set := "{ " + strings.Join(v4, ", ") + " }"
		add("ip saddr %s %s", set, to)
		add("arp saddr ether %s arp saddr ip %s %s", mac, set, to) // it answers for its own addresses only
	}
	// Neighbour discovery is ARP's other half: a guest may not say that another's address is at its MAC, nor that it is a router.
	add("icmpv6 type { nd-router-advert, nd-redirect } drop")
	for _, a := range v6 {
		b := a.As16()
		add("ip6 saddr %s icmpv6 type nd-neighbor-advert @th,64,128 0x%x %s", a, b[:], to) // the target is the sender's own
	}
	add("icmpv6 type nd-neighbor-advert drop")
	for _, a := range append(v6, netip.IPv6Unspecified()) { // ::, to look whether an address is free
		add("ip6 saddr %s %s", a, to)
	}
	return fmt.Sprintf(`table netdev %[1]s
delete table netdev %[1]s
table netdev %[1]s {
	chain to_guest {
		type filter hook ingress device %[2]q priority 0; policy accept;
		fwd to %[3]q
	}
	chain from_guest {
		type filter hook ingress device %[3]q priority 0; policy drop;
		%[4]s
	}
}
`, table, n.Dev, tap, strings.Join(out, "\n\t\t")), nil
}

// Printable is s without anything that a terminal or a log would act on, on
// one line and at most limit bytes long.
func Printable(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t' || r == '\r':
			return ' '
		case r < ' ' || r >= 0x7f && r < 0xa0 || r == '\u2028' || r == '\u2029' || r == 0xfffd:
			return -1
		}
		return r
	}, s)
	if len(s) > limit {
		s = strings.ToValidUTF8(s[:limit], "") + "…"
	}
	return strings.TrimSpace(s)
}
