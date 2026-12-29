package bridge

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// The rules of the network between nodes (D353). A node is not trusted by the
// others, so nothing here goes by what a packet says alone:
//
//   - WireGuard only takes packets from a peer whose source is in the ranges
//     the core gave that peer, so no node can pose as another.
//   - A packet from the tunnel reaches a bridge only from a range of the same
//     environment, and only to that bridge's own ranges.
//   - A workload's packet enters the tunnel only with a source of its own
//     bridge and for a range of its own environment.
//   - On the server's node, packets pass from one node to another (the relay)
//     only between two ranges of one environment.
//   - Nothing else of this machine is reachable from the tunnel: not its
//     services, not its LAN, not its other bridges. Only the one port for nodes
//     (the image registry on the server), pings, and an environment's own node
//     services (KV and queue endpoints, services.go) for that environment.
//   - A kild connect peer goes on to its environment's workloads on other nodes
//     with this node's address; nothing opens a connection back to it.
//   - A node with a router of its own (D356) opens connections to workloads of
//     the environments it serves, from its own address, and to no others.
//
// Both directions are checked by address, with no shortcut for established
// connections, except answers to the router and to siblings that may not open
// connections themselves. What is refused is counted.

// ruleMesh is the network between nodes as the firewall sees it.
type ruleMesh struct {
	Dev         string
	Addr        string // this node's own
	Nodes       string // every node's address is in it, "10.89.255.0/24"
	Router      string // the node whose router reaches workloads here; "" on that node itself, which is also the relay
	Port        uint32 // UDP, of the interface
	ServicePort uint32
	Nets        []ruleMeshNet
	CIDRs       []string // every remote range
	Routers     []*networkv1.MeshRouter
}

// ruleMeshNet is one environment network's sides.
type ruleMeshNet struct {
	ID       string
	Bridge   string   // "" when it is not on this node: the relay passes it on
	Local    []string // its ranges here
	Remote   []string // and on other nodes
	Siblings []string // ids of networks that may open connections into it
}

const (
	meshChainIn, meshChainOut, meshChainHost = "ms_fwd", "ms_out", "ms_host"
	meshRefusedCounter                       = "ms_refused"
	meshArrivedSet                           = "msin"
	meshMutedSet                             = "msmt" // local ports whose packets are dropped for a moment (mesh_carrier.go)
	arrivedFor                               = time.Minute
)

// ruleMesh is what the firewall has to know. It does not wait for the interface:
// the rules are there before it is, and stay while a disabled one is still there.
func (n *network) ruleMesh() *ruleMesh {
	m := &n.mesh
	if !m.req.GetEnabled() {
		if m.up {
			return &ruleMesh{Dev: n.meshDev()} // refuse everything
		}
		return nil
	}
	addr := netip.MustParsePrefix(m.req.Address)
	out := &ruleMesh{Dev: n.meshDev(), Addr: addr.Addr().String(), Nodes: addr.Masked().String(), Router: m.req.RouterAddress, Port: m.port, ServicePort: m.req.ServicePort}
	out.Routers = m.req.Routers
	seen := map[string]bool{}
	for _, mn := range m.req.Networks {
		x := ruleMeshNet{ID: mn.NetworkId, Remote: mn.Remote, Siblings: mn.ReachableFrom}
		if ns := n.nets[mn.NetworkId]; ns != nil {
			x.Bridge = n.bridgeName(ns.index)
			for _, p := range ns.ranges() {
				x.Local = append(x.Local, p.String())
			}
		}
		out.Nets = append(out.Nets, x)
		for _, c := range mn.Remote {
			if !seen[c] {
				seen[c] = true
				out.CIDRs = append(out.CIDRs, c)
			}
		}
	}
	return out
}

// from is where the workloads of a bridge's environment on other nodes send from, "" for nowhere.
func (m *ruleMesh) from(bridge string) string {
	if m == nil || m.Nodes == "" {
		return ""
	}
	for _, x := range m.Nets {
		if x.Bridge == bridge {
			return families[0].only(x.Remote)
		}
	}
	return ""
}

// only keeps the ranges of one family, as an nft set, "" for none.
func (f family) only(list []string) string {
	var out []string
	for _, s := range list {
		if strings.Contains(s, ":") == (f.suffix == "6") {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return ""
	}
	slices.Sort(out)
	return "{ " + strings.Join(slices.Compact(out), ", ") + " }"
}

// declareMesh adds the objects that outlive a change of the rules.
func declareMesh(w func(string, ...any), m *ruleMesh, table string) {
	w("add counter %s %s", table, meshRefusedCounter)
	for _, f := range families {
		w("add set %s %s%s { type %s; size 4096; flags dynamic,timeout; }", table, meshArrivedSet, f.suffix, f.addr)
	}
	w("add set %s %s { type inet_service; size 4096; flags timeout; }", table, meshMutedSet)
}

// dropMeshRules removes what declareMesh and renderMesh made, once no rule leads there.
func dropMeshRules(table string) string {
	var b strings.Builder
	chains := []string{meshChainIn, meshChainOut, meshChainHost}
	for _, verb := range []string{"flush", "delete"} {
		for _, c := range chains {
			fmt.Fprintf(&b, "%s chain inet %s %s\n", verb, table, c)
		}
	}
	fmt.Fprintf(&b, "delete counter inet %s %s\n", table, meshRefusedCounter)
	for _, f := range families {
		fmt.Fprintf(&b, "delete set inet %s %s%s\n", table, meshArrivedSet, f.suffix)
	}
	fmt.Fprintf(&b, "delete set inet %s %s\n", table, meshMutedSet)
	return b.String()
}

// hookMesh sends packets from and to the interface to the mesh's chains.
func hookMesh(r func(string, string, ...any), in ruleInput) {
	m := in.Mesh
	if m == nil {
		return
	}
	dev, glob := quote(m.Dev), quote(in.BridgeGlob)
	if m.Addr != "" { // the machine's other networks have no business with this address, and Linux would answer them on it
		r("input", "ip daddr %s iifname != %s iifname != \"lo\" counter name %s drop", m.Addr, dev, quote(meshRefusedCounter))
	}
	r("input", "iifname %s jump %s", dev, meshChainHost)
	if m.Port != 0 { // who knocks, to tell "nothing arrives" from "it arrives and is dropped by this machine's firewall"
		r("input", "iifname \"lo\" udp dport %d udp sport @%s drop", m.Port, meshMutedSet)
		for _, f := range families {
			r("input", "iifname != \"lo\" udp dport %d update @%s%s { %s saddr timeout %ds }", m.Port, meshArrivedSet, f.suffix, f.ip, int(arrivedFor.Seconds()))
		}
	}
	r("forward", "iifname %s jump %s", dev, meshChainIn)
	for _, c := range in.Connect {
		if to := m.from(c.Bridge); to != "" { // before the drop below; cn_out checked it already
			r("forward", "iifname %s oifname %s ip saddr %s ip daddr %s accept", quote(c.Dev), dev, c.Pool, to)
			r("postrouting", "iifname %s oifname %s ip saddr %s snat ip to %s", quote(c.Dev), dev, c.Pool, m.Addr)
		}
	}
	r("forward", "oifname %s iifname != %s iifname != %s counter name %s drop", dev, glob, dev, quote(meshRefusedCounter))
	for _, way := range []string{"oifname", "iifname"} { // both: the two ends of a connection may have older, wider interfaces
		r("forward", "%s %s tcp flags & (syn | rst) == syn tcp option maxseg size set rt mtu", way, dev)
	}
}

// renderMesh fills the mesh's chains. The jumps to them are in hookMesh and render.
func renderMesh(r func(string, string, ...any), in ruleInput, reject string) {
	m := in.Mesh
	if m == nil {
		return
	}
	dev, glob := quote(m.Dev), quote(in.BridgeGlob)
	refuse := fmt.Sprintf("counter name %s drop", quote(meshRefusedCounter))
	byID := map[string]ruleMeshNet{}
	for _, x := range m.Nets {
		byID[x.ID] = x
	}
	for _, f := range families {
		// A pair of ranges from one place to another; empty when either side has none in this family.
		pass := func(chain, match string, from, to []string, tail string) {
			src, dst := f.only(from), f.only(to)
			if src == "" || dst == "" {
				return
			}
			r(chain, "%s %s saddr %s %s daddr %s %s", match, f.ip, src, f.ip, dst, tail)
		}
		for _, x := range m.Nets {
			if x.Bridge != "" {
				in, out := "oifname "+quote(x.Bridge), "iifname "+quote(x.Bridge)
				pass(meshChainIn, in, x.Remote, x.Local, "return")
				pass(meshChainOut, out, x.Local, x.Remote, "return")
				for _, id := range x.Siblings {
					pass(meshChainIn, in, byID[id].Remote, x.Local, "return")
					pass(meshChainOut, out, x.Local, byID[id].Remote, "ct state established,related return")
				}
			}
			for _, id := range x.Siblings {
				if y := byID[id]; y.Bridge != "" {
					pass(meshChainOut, "iifname "+quote(y.Bridge), y.Local, x.Remote, "return")
					pass(meshChainIn, "oifname "+quote(y.Bridge), x.Remote, y.Local, "ct state established,related return")
				}
			}
			if m.Router == "" { // the relay
				pass(meshChainIn, "oifname "+dev, x.Remote, x.Remote, "return")
				for _, id := range x.Siblings {
					pass(meshChainIn, "oifname "+dev, byID[id].Remote, x.Remote, "return")
					pass(meshChainIn, "oifname "+dev, x.Remote, byID[id].Remote, "ct state established,related return")
				}
			}
		}
		for _, rt := range m.Routers {
			from := []string{rt.Address}
			for _, id := range rt.Networks {
				x := byID[id]
				if x.Bridge != "" {
					pass(meshChainIn, "oifname "+quote(x.Bridge), from, x.Local, "return")
					pass(meshChainOut, "iifname "+quote(x.Bridge), x.Local, from, "ct state established,related return")
				}
				if m.Router == "" { // the relay
					pass(meshChainIn, "oifname "+dev, from, x.Remote, "return")
					pass(meshChainIn, "oifname "+dev, x.Remote, from, "ct state established,related return")
				}
			}
		}
	}
	if locals := families[0].cidrs(in); m.Router != "" && locals != "" {
		r(meshChainIn, "oifname %s ip saddr %s ip daddr %s return", glob, m.Router, locals)
		r(meshChainOut, "ip saddr %s ip daddr %s ct state established,related return", locals, m.Router)
	}
	for _, c := range in.Connect {
		if from := m.from(c.Bridge); from != "" {
			r(meshChainIn, "oifname %s ip saddr %s ip daddr %s ct state established,related return", quote(c.Dev), from, c.Pool)
		}
	}
	if m.Nodes == "" { // it is being removed
		r(meshChainIn, "%s", refuse)
		r(meshChainOut, "%s", reject)
		r(meshChainHost, "%s", refuse)
		return
	}
	// a node's "too big" or "unreachable" for a connection that is there
	r(meshChainIn, "ip saddr %s ct state related icmp type { destination-unreachable, time-exceeded } return", m.Nodes)
	if m.Router == "" { // nodes measure each other through the relay too
		r(meshChainIn, "oifname %s ip saddr %s ip daddr %s icmp type { echo-request, echo-reply } return", dev, m.Nodes, m.Nodes)
	}
	r(meshChainIn, "%s", refuse)
	r(meshChainOut, "%s", reject)

	r(meshChainHost, "ct state established,related accept")
	r(meshChainHost, "ip saddr %s ip daddr %s icmp type echo-request accept", m.Nodes, m.Addr)
	if m.ServicePort != 0 {
		r(meshChainHost, "ip saddr %s ip daddr %s tcp dport %d accept", m.Nodes, m.Addr, m.ServicePort)
	}
	for _, n := range in.Nets {
		if from := m.from(n.Bridge); from != "" {
			for _, p := range n.Services {
				r(meshChainHost, "ip saddr %s ip daddr %s tcp dport %d accept", from, n.GW4, p[1])
			}
		}
	}
	r(meshChainHost, "%s", refuse)
}
