package microvm

import (
	"encoding/json"
	"fmt"
	"net/netip"

	guestv1 "github.com/lu2000luk/kild/gen/kild/guest/v1"
	"github.com/lu2000luk/kild/plugins/container/vmnet"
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

var linkLocal = vmnet.LinkLocal

// nftRules is the namespace's nftables table, replacing one of an earlier VM.
func (n *guestNet) nftRules() (string, error) {
	return vmnet.Link{Dev: n.Dev, MAC: n.MAC, MTU: n.MTU, Addresses: n.Addresses}.Rules(nftTable, tapName)
}
