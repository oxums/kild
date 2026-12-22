package microvm

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"

	guestv1 "github.com/lu2000luk/kild/gen/kild/guest/v1"
)

// The VM's network. The network component made a namespace with an interface,
// addresses and routes, and expects a workload to use them. Firecracker wants a
// tap device. So a tap is made next to the interface and every frame goes from
// one to the other: the guest has the interface's MAC and addresses, and all
// rules of the network component keep working, since they are on the other end.
//
// A guest's root sends what it likes. A container cannot (it has no rights over
// its namespace), so the same is enforced here: what leaves the tap must carry
// the guest's own addresses.

const (
	tapName  = "tap0"
	nftTable = "kild_vm"
	portFile = "/proc/sys/net/ipv4/ip_unprivileged_port_start"
)

// guestNet is what the VM's interface gets.
type guestNet struct {
	Dev       string // the namespace's interface
	MAC       string
	MTU       int
	Addresses []netip.Prefix
	Routes    []*guestv1.Route
	PortStart string // net.ipv4.ip_unprivileged_port_start of the namespace
}

// addTo completes the guest's configuration. Without a network the guest has loopback only.
func (n *guestNet) addTo(c *guestv1.Configure) {
	if n == nil {
		c.Network = nil
		return
	}
	if c.Network == nil {
		c.Network = &guestv1.Network{}
	}
	c.Network.Mac, c.Network.Mtu, c.Network.Routes = n.MAC, uint32(n.MTU), n.Routes //nolint:gosec // an interface's MTU
	for _, a := range n.Addresses {
		if !a.Addr().IsLinkLocalUnicast() { // the guest makes the same one from its MAC
			c.Network.Addresses = append(c.Network.Addresses, a.String())
		}
	}
	if n.PortStart != "" {
		if c.Sysctls == nil {
			c.Sysctls = map[string]string{}
		}
		c.Sysctls["net.ipv4.ip_unprivileged_port_start"] = n.PortStart
	}
}

// parseRoutes reads `ip -j -4 route show` and `ip -j -6 route show` for dev.
func parseRoutes(dev string, v4, v6 []byte) ([]*guestv1.Route, error) {
	var out []*guestv1.Route
	for i, raw := range [][]byte{v4, v6} {
		if len(raw) == 0 { // no routes of this family
			continue
		}
		var rs []struct {
			Dst      string `json:"dst"`
			Gateway  string `json:"gateway"`
			Dev      string `json:"dev"`
			Protocol string `json:"protocol"`
		}
		if err := json.Unmarshal(raw, &rs); err != nil {
			return nil, fmt.Errorf("read `ip -j route show`: %w", err)
		}
		for _, r := range rs {
			// The kernel's own routes come back with the address.
			if r.Dev == dev && r.Dst != "" && r.Protocol != "kernel" && r.Protocol != "ra" {
				out = append(out, &guestv1.Route{To: r.Dst, Via: r.Gateway, V6: i == 1})
			}
		}
	}
	return out, nil
}

// linkLocal is the address a kernel makes from a MAC (RFC 4291, appendix A).
func linkLocal(mac net.HardwareAddr) netip.Addr {
	if len(mac) != 6 {
		return netip.Addr{}
	}
	return netip.AddrFrom16([16]byte{0xfe, 0x80, 8: mac[0] ^ 2, mac[1], mac[2], 0xff, 0xfe, mac[3], mac[4], mac[5]})
}

// nftRules is the namespace's nftables table, replacing one of an earlier VM.
//
// nftables rather than tc: the network component needs nft already, tc is a
// package of its own on Fedora and Alpine, and one table with a policy says
// "everything else is dropped" where tc needs a last filter for it.
func (n *guestNet) nftRules() (string, error) {
	mac, err := net.ParseMAC(n.MAC)
	if err != nil || len(mac) != 6 {
		return "", fmt.Errorf("the workload's interface %s has no usable MAC address (%q)", n.Dev, n.MAC)
	}
	if n.Dev == "" || strings.ContainsAny(n.Dev, "\"\\\n ") {
		return "", fmt.Errorf("the interface name %q is not usable", n.Dev)
	}
	var v4 []string
	v6 := []netip.Addr{linkLocal(mac)}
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
`, nftTable, n.Dev, tapName, strings.Join(out, "\n\t\t")), nil
}
