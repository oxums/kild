package bridge

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"connectrpc.com/connect"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/plugins/network/internal/mesh"
)

// Ranges the core assigns (D353). While Kild has one machine the component picks
// each network's range itself (allocate). Once nodes share a network the core
// does, so no range exists twice, and a network that already has one moves
// without a break: the new range joins the bridge next to the old, workloads
// attached from then on get addresses in it, and the old range goes with the
// last workload that uses it. Both are the same bridge, so the two sides reach
// each other through the gateway all along.

// rangePair is one IPv4 and one IPv6 range of a network; either may be empty.
type rangePair struct {
	V4 string `json:"v4,omitempty"`
	V6 string `json:"v6,omitempty"`
}

// ranges are the network's ranges, the current one first.
func (ns *netState) ranges() []netip.Prefix {
	var out []netip.Prefix
	for _, r := range append([]rangePair{{ns.nw.Ipv4Cidr, ns.nw.Ipv6Cidr}}, ns.old...) {
		for _, s := range []string{r.V4, r.V6} {
			if p, err := netip.ParsePrefix(s); err == nil {
				out = append(out, p)
			}
		}
	}
	return out
}

// gateways are the network's own addresses, one per range, with its length.
func (ns *netState) gateways() []netip.Prefix {
	out := ns.ranges()
	for i, p := range out {
		out[i] = netip.PrefixFrom(host(p, 1), p.Bits())
	}
	return out
}

// gatewayFor is the gateway of the range addr is in, with its length; nothing for no address.
func (ns *netState) gatewayFor(addr string) netip.Prefix {
	a, err := netip.ParseAddr(addr)
	for _, g := range ns.gateways() {
		if err == nil && g.Contains(a) {
			return g
		}
	}
	return netip.Prefix{}
}

// takenRanges are the ranges of every network here, and those of other nodes.
func (n *network) takenRanges(except *netState) []netip.Prefix {
	var out []netip.Prefix
	for _, ns := range n.nets {
		if ns != except {
			out = append(out, ns.ranges()...)
		}
	}
	for _, mn := range n.mesh.wanted().GetNetworks() {
		out = append(out, prefixes(mn.Remote)...)
	}
	return out
}

func prefixes(list []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(list))
	for _, s := range list {
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// assigned reads the ranges the core gave. An IPv6 range on a machine without
// IPv6 is left out: a network must not fail for want of it.
func (n *network) assigned(s *networkv1.NetworkSpec) (r rangePair, err error) {
	v4, v6, err := mesh.NetworkRanges(s)
	if v4.IsValid() {
		r.V4 = v4.String()
	}
	if v6.IsValid() && s.Ipv6 && n.dp.hasIPv6() {
		r.V6 = v6.String()
	}
	return r, err
}

// checkRanges refuses ranges something else on this machine uses.
func (n *network) checkRanges(ctx context.Context, ns *netState, r rangePair) error {
	if r == (rangePair{}) {
		return nil
	}
	hostNets, err := n.dp.hostPrefixes(ctx, n.prefix)
	if err != nil {
		return internal(err)
	}
	for _, p := range prefixes([]string{r.V4, r.V6}) {
		if slices.Contains(ns.ranges(), p) {
			continue // already on the bridge
		}
		for _, q := range hostNets {
			if p.Overlaps(q) {
				return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the range %s assigned to this environment overlaps %s, a network this machine is already in. Give Kild another pool: kild config set network.ipv4_pool <range>, then kild nodes mesh renumber", p, q))
			}
		}
		for _, q := range n.takenRanges(ns) {
			if p.Overlaps(q) {
				return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the range %s assigned to this environment overlaps %s, which another environment has. Give every environment its own again: kild nodes mesh renumber", p, q))
			}
		}
	}
	return nil
}

// move makes r the network's current ranges and keeps what it had for the
// workloads that still use it. A half that is empty stays as it is.
func (ns *netState) move(r rangePair) (changed bool) {
	cur := rangePair{ns.nw.Ipv4Cidr, ns.nw.Ipv6Cidr}
	next := rangePair{r.V4, r.V6}
	if next.V4 == "" {
		next.V4 = cur.V4
	}
	if next.V6 == "" {
		next.V6 = cur.V6
	}
	if next == cur {
		return false
	}
	var gone rangePair
	if next.V4 != cur.V4 {
		gone.V4 = cur.V4
	}
	if next.V6 != cur.V6 {
		gone.V6 = cur.V6
	}
	var old []rangePair
	for _, o := range ns.old { // one that comes back is no old one any more
		if o.V4 == next.V4 {
			o.V4 = ""
		}
		if o.V6 == next.V6 {
			o.V6 = ""
		}
		if o != (rangePair{}) {
			old = append(old, o)
		}
	}
	if gone != (rangePair{}) {
		old = append(old, gone)
	}
	ns.old = old
	ns.nw.Ipv4Cidr, ns.nw.Ipv6Cidr = next.V4, next.V6
	ns.nw.GatewayIpv4, ns.nw.GatewayIpv6 = "", ""
	for _, p := range prefixes([]string{next.V4, next.V6}) {
		if p.Addr().Is4() {
			ns.nw.GatewayIpv4 = host(p, 1).String()
		} else {
			ns.nw.GatewayIpv6 = host(p, 1).String()
		}
	}
	return true
}

// dropUnused takes old ranges nobody has an address in off the bridge. Callers hold n.mu.
func (n *network) dropUnused(ctx context.Context, ns *netState) {
	var kept []rangePair
	used := func(s string) bool {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return false
		}
		return slices.ContainsFunc(n.sortedAtts(ns.nw.Spec.GetId()), func(as *attState) bool {
			return slices.ContainsFunc(addrsOf(as.a), p.Contains)
		})
	}
	for _, o := range ns.old {
		if !used(o.V4) {
			o.V4 = n.dropRange(ctx, ns, o.V4)
		}
		if !used(o.V6) {
			o.V6 = n.dropRange(ctx, ns, o.V6)
		}
		if o != (rangePair{}) {
			kept = append(kept, o)
		}
	}
	ns.old = kept
}

// dropRange removes one range's gateway and resolver; it answers the range when that failed, to be tried again.
func (n *network) dropRange(ctx context.Context, ns *netState, s string) string {
	p, err := netip.ParsePrefix(s)
	if err != nil {
		return ""
	}
	gw := netip.PrefixFrom(host(p, 1), p.Bits())
	ns.resolvers = slices.DeleteFunc(ns.resolvers, func(r *resolver) bool {
		if r.gw != gw.Addr() {
			return false
		}
		r.close()
		return true
	})
	if err := n.dp.dropAddress(ctx, n.bridgeName(ns.index), gw); err != nil {
		n.env.Logger.Warn("an old address range could not be removed: tried again at the next change", "network", ns.nw.Spec.GetId(), "range", s, "err", err)
		return s
	}
	n.env.Logger.Info("old address range removed", "network", ns.nw.Spec.GetId(), "range", s)
	return ""
}

// ensureResolvers starts one resolver per gateway that has none.
func (n *network) ensureResolvers(ns *netState) error {
	c := n.cfg.Get()
	id := ns.nw.Spec.GetId()
	for _, gw := range ns.gateways() {
		if slices.ContainsFunc(ns.resolvers, func(r *resolver) bool { return r.gw == gw.Addr() }) {
			continue
		}
		r, err := startResolver(n.dp.resolverAddr(gw.Addr()), func(alias string) answer { return n.lookup(id, alias) }, n.upstreams, uint32(c.DNSTTLSeconds),
			time.Duration(c.DNSTimeoutMillis)*time.Millisecond, n.env.Logger, n.learn)
		if err != nil {
			return fmt.Errorf("start the internal DNS resolver on %s: %w. Another program may hold port 53 on that address (check with: ss -lunp | grep ':53 ')", gw.Addr(), err)
		}
		r.gw = gw.Addr()
		ns.resolvers = append(ns.resolvers, r)
	}
	return nil
}
