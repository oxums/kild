package mesh

import (
	"cmp"
	"maps"
	"net/netip"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/nodes"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// The planner: from what is known, the whole wanted state of one machine. It has
// no clock, no store and no network, so every rule here is one a test can read.
//
// A machine is told only what it needs: the server's reaches every range, since
// its router does; a node gets the ranges of the environments it runs itself,
// for as long as it runs them, and with a router of its own (D356) those of the
// environments that router serves.
// A range two machines hold goes to the first of them and nowhere else, so
// whatever went wrong before, traffic never has two places to go to.

// share is one environment network on one machine.
type share struct {
	Node        string       `json:"node"` // nodes.ServerID: the server's own machine
	Network     string       `json:"network"`
	Environment string       `json:"environment,omitempty"`
	Project     string       `json:"project,omitempty"`
	V4          netip.Prefix `json:"v4,omitzero"` // given by this server
	V6          netip.Prefix `json:"v6,omitzero"`
	// Old are the ranges it had before, for the workloads that still use them.
	Old   []netip.Prefix  `json:"old,omitempty"`
	Work  map[string]work `json:"work,omitempty"` // by workload id
	Given time.Time       `json:"given"`
	asked time.Time       // when the network was last to be made there
}

// work is a workload as this server attached it. Its names come from this server
// alone; its addresses are the machine's word, taken only inside its own ranges.
type work struct {
	Attachment string     `json:"attachment"`
	Aliases    []string   `json:"aliases,omitempty"`
	V4         netip.Addr `json:"v4,omitzero"`
	V6         netip.Addr `json:"v6,omitzero"`
	Since      time.Time  `json:"since,omitzero"`
}

func (x *share) key() string { return x.Node + "/" + x.Network }

// spans reports whether the network is one over all machines. A sandbox's own
// network is not: only the server's router reaches into it.
func (x *share) spans() bool { return x.Network == x.Environment }

func (x *share) ranges() []netip.Prefix {
	var out []netip.Prefix
	for _, p := range append([]netip.Prefix{x.V4, x.V6}, x.Old...) {
		if p.IsValid() {
			out = append(out, p)
		}
	}
	return out
}

// owns reports whether an address is one this machine may have in this network.
func (x *share) owns(a netip.Addr) bool {
	return slices.ContainsFunc(x.ranges(), func(p netip.Prefix) bool { return p.Contains(a) })
}

// pair names the path between two machines: the server first, then by id.
type pair struct{ a, b string }

func pairOf(a, b string) pair {
	if b == nodes.ServerID || a != nodes.ServerID && b < a {
		a, b = b, a
	}
	return pair{a, b}
}

func (p pair) String() string { return p.a + "~" + p.b }

// world is everything the planner looks at.
type world struct {
	own    map[string][]work // network → names of the server itself on its gateway there (KV and queue endpoints)
	set    settings
	nodes  netip.Prefix // the machines' own addresses
	hosts  []*host      // the server's first
	shares []*share     // in the order their ranges were given
	relay  func(pair) bool
	idle   func(*share) bool   // nothing of the environment runs there, so that machine has no part in it
	routed map[string][]string // node → the networks its own router serves; without the server
	serves uint32              // the port of the image registry on the server's address; 0: none
}

// host is a machine as the others have to know it.
type host struct {
	id        string
	addr      netip.Addr
	key       string         // public; "" until it said, or while another machine has the same
	v6        bool           // IPv6 can cross it
	nets      []netip.Prefix // its own networks
	endpoints func(from *host) []string
	// Of a node that can have its packets carried over its connection to the server
	// (D427): what stands in for it on the server, and for the server on it.
	here, there netip.AddrPort
}

// settings are the values of one plan.
type settings struct {
	port, mtu                        int
	keepalive, deadAfter, try, check time.Duration
	after, retry, retryMax           time.Duration // of the way without UDP
}

// claims says which machine has each range: the server's own first, as its
// router carries everybody's traffic, then in the order they were given.
func claims(shares []*share) map[netip.Prefix]*share {
	out := map[netip.Prefix]*share{}
	for _, server := range []bool{true, false} {
		for _, x := range shares {
			if (x.Node == nodes.ServerID) != server {
				continue
			}
			for _, p := range x.ranges() {
				if out[p] == nil {
					out[p] = x
				}
			}
		}
	}
	return out
}

// here are the networks a machine takes part in.
func (w *world) here(id string) map[string]bool {
	out := map[string]bool{}
	for _, x := range w.shares {
		if x.Node == id && !w.idle(x) {
			out[x.Network] = true
		}
	}
	return out
}

// plan is what the machine should be told; nil for one that has no address yet,
// or that is in a network which has the same addresses: it would lose its own.
func (w *world) plan(id string) *networkv1.SetMeshRequest {
	at := map[string]*host{}
	for _, h := range w.hosts {
		at[h.id] = h
	}
	me, server := at[id], at[nodes.ServerID]
	if me == nil || !me.addr.IsValid() || overlaps(me.nets, w.nodes) {
		return nil
	}
	secs := func(d time.Duration) uint32 { return uint32(max(1, d.Seconds())) } //nolint:gosec // settings, at most an hour
	r := &networkv1.SetMeshRequest{Enabled: true, Address: netip.PrefixFrom(me.addr, w.nodes.Bits()).String(),
		ListenPort: uint32(w.set.port), Mtu: uint32(w.set.mtu), //nolint:gosec // settings with a range
		KeepaliveSeconds: secs(w.set.keepalive), DeadAfterSeconds: secs(w.set.deadAfter), EndpointTrySeconds: secs(w.set.try), CheckSeconds: secs(w.set.check)}
	if me == server {
		r.ServicePort = w.serves
	} else if server != nil {
		r.RouterAddress = server.addr.String()
	}

	peers := map[string]*networkv1.MeshPeer{}
	for _, h := range w.hosts {
		if h != me && h.key != "" && h.addr.IsValid() {
			p := &networkv1.MeshPeer{NodeId: h.id, PublicKey: h.key, Address: h.addr.String(), Endpoints: h.endpoints(me)}
			carrier := netip.AddrPort{}
			if me == server {
				carrier = h.here
			} else if h == server {
				carrier = me.there
			}
			if carrier.IsValid() {
				p.Carrier = carrier.String()
				r.CarrierAfterSeconds, r.CarrierRetrySeconds, r.CarrierRetryMaxSeconds = secs(w.set.after), secs(w.set.retry), secs(max(w.set.retry, w.set.retryMax))
			}
			peers[h.id] = p
		}
	}
	// via is the peer that carries traffic for a machine: itself, or the server.
	via := func(h *host) *networkv1.MeshPeer {
		if me != server && h != server && w.relay(pairOf(me.id, h.id)) {
			return peers[nodes.ServerID]
		}
		return peers[h.id]
	}
	for _, h := range w.hosts {
		if p := peers[h.id]; p != nil {
			if c := via(h); c != nil {
				c.Allowed = append(c.Allowed, p.Address+"/32")
			}
		}
	}
	mine := w.here(id)
	wanted := maps.Clone(mine)
	for _, n := range w.routed[id] {
		wanted[n] = true
	}
	has := claims(w.shares)
	remote := map[string][]string{} // by network
	for _, x := range w.shares {
		h := at[x.Node]
		if h == nil || h == me || peers[h.id] == nil || w.idle(x) || me != server && (!x.spans() || !wanted[x.Network]) {
			continue
		}
		for _, p := range x.ranges() {
			if has[p] != x || p.Addr().Is6() && (!h.v6 || !me.v6) || slices.ContainsFunc(me.nets, p.Overlaps) {
				continue
			}
			if c := via(h); c != nil {
				c.Allowed = append(c.Allowed, p.String())
			}
			if x.spans() {
				remote[x.Network] = append(remote[x.Network], p.String())
			}
		}
	}
	for _, h := range w.hosts {
		if p := peers[h.id]; p != nil {
			slices.Sort(p.Allowed)
			r.Peers = append(r.Peers, p)
		}
		if h == me || h == server || !h.addr.IsValid() || h.key == "" {
			continue
		}
		rt := &networkv1.MeshRouter{Address: h.addr.String()}
		for _, n := range w.routed[h.id] {
			if mine[n] || me == server && len(remote[n]) > 0 {
				remote[n] = remote[n][:len(remote[n]):len(remote[n])] // listed, even with no range elsewhere
				rt.Networks = append(rt.Networks, n)
			}
		}
		if len(rt.Networks) > 0 {
			slices.Sort(rt.Networks)
			r.Routers = append(r.Routers, rt)
		}
	}
	for n, list := range remote {
		slices.Sort(list)
		r.Networks = append(r.Networks, &networkv1.MeshNetwork{NetworkId: n, Remote: list})
	}
	slices.SortFunc(r.Networks, func(a, b *networkv1.MeshNetwork) int { return cmp.Compare(a.NetworkId, b.NetworkId) })
	return r
}

// names is what a machine's resolver answers for workloads on the others: only
// in networks it has itself, and only addresses packets can go to.
func (w *world) names(id string, ttl time.Duration) *networkv1.SetRemoteNamesRequest {
	v6, mine := map[string]bool{}, w.here(id)
	for _, h := range w.hosts {
		v6[h.id] = h.v6
	}
	has := claims(w.shares)
	r := &networkv1.SetRemoteNamesRequest{TtlSeconds: uint32(max(1, ttl.Seconds()))} //nolint:gosec // a setting, at most 5 minutes
	for _, x := range w.shares {
		if x.Node == id || !x.spans() || !mine[x.Network] {
			continue
		}
		routed := func(a netip.Addr) string {
			for _, p := range x.ranges() {
				if p.Contains(a) && has[p] == x && (a.Is4() || v6[id] && v6[x.Node]) {
					return a.String()
				}
			}
			return ""
		}
		all := slices.Collect(maps.Values(x.Work))
		if x.Node == nodes.ServerID {
			all = append(all, w.own[x.Network]...)
		}
		for _, k := range all {
			n := &networkv1.RemoteWorkload{NetworkId: x.Network, NodeId: x.Node, Aliases: k.Aliases, Ipv4: routed(k.V4), Ipv6: routed(k.V6)}
			if len(n.Aliases) > 0 && (n.Ipv4 != "" || n.Ipv6 != "") {
				r.Workloads = append(r.Workloads, n)
			}
		}
	}
	slices.SortFunc(r.Workloads, func(a, b *networkv1.RemoteWorkload) int {
		return cmp.Or(cmp.Compare(a.NetworkId, b.NetworkId), cmp.Compare(a.NodeId, b.NodeId), cmp.Compare(a.Ipv4, b.Ipv4), cmp.Compare(a.Ipv6, b.Ipv6))
	})
	return r
}

// sameWay reports whether two plans send the same traffic the same way. Where a
// peer is tried at does not count: that may change at any time, and who it is
// about must not be able to hold up a change between two others.
func sameWay(a, b *networkv1.SetMeshRequest) bool {
	if a == nil || b == nil {
		return false
	}
	bare := func(r *networkv1.SetMeshRequest) *networkv1.SetMeshRequest {
		out := &networkv1.SetMeshRequest{Networks: r.Networks, Routers: r.Routers}
		for _, p := range r.Peers {
			out.Peers = append(out.Peers, &networkv1.MeshPeer{NodeId: p.NodeId, Allowed: p.Allowed})
		}
		return out
	}
	return proto.Equal(bare(a), bare(b))
}

// ---- which way two nodes talk ----

// sight is what one end of a path says about the other.
type sight struct {
	known    bool // the end is connected and its interface works
	heard    bool // ever
	silent   time.Duration
	rtt      time.Duration
	arriving bool // packets come in and are dropped before WireGuard
	carried  bool // it is heard over the node's connection to the server, not by UDP
	narrow   bool // of UDP only small packets get through
}

func (s sight) alive(dead time.Duration) bool { return s.known && s.heard && s.silent < dead }

const (
	relayAuto   = "auto"
	relayNever  = "never"
	relayAlways = "always"
)

// relayed decides whether two nodes talk through the server. New ones do until
// both hear each other: a path that works a little slower at once beats one that
// may work in ten seconds. One end alone proves nothing, as a firewall that lets
// answers out and nothing in looks fine from its side. Without word from both
// ends nothing changes: they go on as they are while the server is away.
func relayed(mode string, prefer, was bool, a, b sight, dead time.Duration) bool {
	switch {
	case mode == relayNever:
		return false
	case mode == relayAlways || prefer:
		return true
	case !a.known || !b.known:
		return was
	}
	return !a.alive(dead) || !b.alive(dead)
}
