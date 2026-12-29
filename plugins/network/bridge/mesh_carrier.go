package bridge

import (
	"context"
	"net/netip"
	"slices"
	"time"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// Where UDP does not get through (D427). Between the server and a node there may
// be a carrier: a socket on this machine's loopback that Kild moves packets from
// and to over HTTPS. To WireGuard it is one more address of that peer, so the
// session, the keys and the replay window go on whichever way the packets take.
//
// A silent peer gets the carrier within seconds. While it is on it, its own
// addresses are tried again now and then, with longer and longer waits.
//
// WireGuard has one address per peer and moves to wherever the last good packet
// came from. So a try is short and needs quiet: for less than a second nothing
// from the carrier is let in, or the next packet would undo it. The peer counts
// as reached when it answers two pings of the largest size there: a way that
// loses large packets looks fine to small ones, and hangs every transfer.
// Source: https://www.wireguard.com/papers/wireguard.pdf (2.1, 5.4).

const (
	headStart = time.Second            // of a new peer's first address before the carrier is used
	muteFor   = 3 * time.Second        // what is on its way through the carrier must not undo a try that worked
	settleIn  = 500 * time.Millisecond // until the other side has taken in what is on its way
	undoIn    = 5 * time.Second        // for a few calls of the kernel
	smallPing = 4
)

// echo is one ping: size bytes sent along.
type echo struct {
	to   netip.Addr
	size int
}

// fullPing makes a packet as large as the interface takes.
func (m *meshState) fullPing() int { return max(m.mtu, minMTU) - 28 } // IP and ICMP

// carried reports whether an endpoint of the kernel's is a carrier.
func carried(endpoint string) bool {
	ap, err := netip.ParseAddrPort(endpoint)
	return err == nil && ap.Addr().IsLoopback()
}

func newCarrier(old, now *networkv1.SetMeshRequest) bool {
	was := map[string]string{}
	for _, p := range old.GetPeers() {
		was[p.NodeId] = p.Carrier
	}
	return slices.ContainsFunc(now.GetPeers(), func(p *networkv1.MeshPeer) bool { return p.Carrier != "" && p.Carrier != was[p.NodeId] })
}

// poke has the peers looked at now.
func (m *meshState) poke() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func seconds(n uint32) time.Duration { return time.Duration(max(1, n)) * time.Second }

// follow notes whether a peer with a carrier is reached directly or over it, and
// reports whether it is silent on the way it is on. Callers hold n.mu.
func (n *network) follow(l *meshPeer, p *networkv1.MeshPeer, now time.Time) (silent bool) {
	m := &n.mesh
	after, on := seconds(m.req.CarrierAfterSeconds), carried(l.endpoint)
	if l.pong.IsZero() { // its firewall may drop pings: then only the keepalive says that it is there
		after = max(after, seconds(2*m.req.KeepaliveSeconds+m.req.CheckSeconds))
	}
	silent = l.seen.IsZero() || now.Sub(l.seen) > after
	switch {
	case on && !l.direct.IsZero(): // the direct way stopped working, here or on the other side
		l.direct, l.left, l.knocked = time.Time{}, now, time.Time{}
		m.later(l, now)
		n.env.Logger.Info("a node cannot be reached over UDP any more; its packets go over its connection to the server", "node", p.NodeId, "tried again in", l.wait)
	case on && l.retry.IsZero(): // it never worked: every address gets its turn at once
		l.retry = now
		n.env.Logger.Info("a node's packets go over its connection to the server while its own addresses are tried", "node", p.NodeId)
	case !on && !silent:
		if l.direct.IsZero() {
			l.direct = now
		}
		if now.Sub(l.direct) > seconds(m.req.CarrierRetryMaxSeconds) { // it holds: when it breaks, it is tried again soon
			l.wait = 0
		}
		small := !l.pong.IsZero() && now.Sub(l.pong) <= after
		l.narrow = small && now.Sub(l.direct) > after && now.Sub(l.full) > after
		return l.narrow
	}
	return silent
}

// later sets the time of the next round, twice as far off as the last. One that
// works for a moment and breaks again therefore does not go back and forth.
func (m *meshState) later(l *meshPeer, now time.Time) {
	l.wait = min(max(2*l.wait, seconds(m.req.CarrierRetrySeconds)), seconds(m.req.CarrierRetryMaxSeconds))
	l.retry, l.round = now.Add(l.wait), 0
}

// arrivals notes whether packets from a peer's own addresses get as far as this
// machine. On the carrier they come only with a try of the other side, so that is
// remembered for as long as those are apart. What came before the direct way broke
// says nothing about it.
func (m *meshState) arrivals(l *meshPeer, p *networkv1.MeshPeer, arrived map[netip.Addr]bool, now time.Time) {
	on := carried(l.endpoint)
	l.arriving = slices.ContainsFunc(append(slices.Clone(p.Endpoints), l.endpoint), func(e string) bool {
		ap, err := netip.ParseAddrPort(e)
		return err == nil && arrived[ap.Addr().Unmap()]
	}) && (!on || now.Sub(l.left) >= arrivedFor+seconds(m.req.CheckSeconds))
	if l.arriving {
		l.knocked = now
	}
	l.arriving = l.arriving || on && !l.knocked.IsZero() && now.Sub(l.knocked) < 2*seconds(m.req.CarrierRetryMaxSeconds)
}

// directTry is a peer on its carrier whose own addresses are looked at.
type directTry struct {
	node, key, carrier string
	at                 netip.Addr // in the network between nodes
	ways               []string
	limit              time.Duration
	size               int

	way    string // the one that is tried now
	rtt    time.Duration
	worked bool
	narrow bool // small packets came back, and the large one did not
}

// directTry picks the next address, or all of them when somebody asked. Callers hold network.mu.
func (m *meshState) directTry(l *meshPeer, p *networkv1.MeshPeer, all bool) *directTry {
	t := &directTry{node: p.NodeId, key: p.PublicKey, carrier: p.Carrier, size: m.fullPing(),
		// The direct way is rarely slower than the other.
		limit: min(max(2*l.rtt+50*time.Millisecond, 200*time.Millisecond), time.Second)}
	t.at, _ = netip.ParseAddr(p.Address)
	count := 1
	if all {
		count = len(p.Endpoints)
	}
	for range count {
		t.ways = append(t.ways, p.Endpoints[l.next%len(p.Endpoints)])
		l.next++
	}
	return t
}

// tryDirect sees whether peers that are on their carrier can be reached at an
// address of their own. Those that can stay there.
func (n *network) tryDirect(ctx context.Context, from netip.Addr, tries []*directTry) {
	log, dev := n.env.Logger, n.meshDev()
	for i := 0; ctx.Err() == nil; i++ {
		var open []*directTry
		for _, t := range tries {
			if !t.worked && i < len(t.ways) {
				t.way = t.ways[i]
				open = append(open, t)
			}
		}
		if len(open) == 0 {
			break
		}
		if err := n.mute(ctx, tries, open); err != nil {
			log.Debug("looking for a direct way to a node", "err", err)
			break
		}
		for _, t := range open {
			if err := n.dp.meshEndpoint(ctx, dev, t.key, t.way); err != nil {
				log.Debug("trying a peer's address", "node", t.node, "endpoint", t.way, "err", err)
			}
		}
		n.pingFull(ctx, from, open)
		failed := func(t *directTry) bool { return !t.worked }
		if good := slices.DeleteFunc(slices.Clone(open), failed); len(good) > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(settleIn):
			}
			n.pingFull(ctx, from, good)
		}
		n.undo(ctx, from, tries, slices.DeleteFunc(open, func(t *directTry) bool { return t.worked }))
	}

	n.mu.Lock()
	defer n.mu.Unlock()
	m, now := &n.mesh, time.Now()
	for _, t := range tries {
		l := m.live[t.node]
		if l == nil {
			continue
		}
		l.narrow = t.narrow || l.narrow && !t.worked && l.round > 0 // of any address in this round
		if t.worked {
			l.endpoint, l.rtt = t.way, t.rtt
			l.direct, l.seen, l.pong, l.full = now, now, now, now
			log.Info("a node can be reached over UDP now; its packets no longer go over its connection to the server", "node", t.node, "address", t.way)
			continue
		}
		if l.round += len(t.ways); l.round >= m.addresses(t.node) {
			m.later(l, now)
		}
	}
}

// undo puts the peers that did not answer back onto their carriers and lets those in
// again. It has time of its own: whoever asked may have gone, and an address that is
// dead would stay for many seconds.
func (n *network) undo(ctx context.Context, from netip.Addr, tries, failed []*directTry) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoIn)
	defer cancel()
	n.backToCarrier(ctx, failed)
	if err := n.mute(ctx, tries, nil); err != nil {
		n.env.Logger.Debug("letting carried packets in again; that happens by itself in a moment", "err", err)
	}
	var pings []echo
	limit := time.Duration(0)
	for _, t := range failed {
		pings, limit = append(pings, echo{t.at, smallPing}), max(limit, t.limit)
	}
	if len(pings) > 0 { // the other side may have heard the try and moved: this packet has it back on the carrier
		n.dp.ping(ctx, from, pings, limit)
	}
}

// pingFull asks peers for two answers, one of them of the largest size.
func (n *network) pingFull(ctx context.Context, from netip.Addr, tries []*directTry) {
	var pings []echo
	limit := time.Duration(0)
	for _, t := range tries {
		pings, limit = append(pings, echo{t.at, smallPing}, echo{t.at, t.size}), max(limit, t.limit)
	}
	got := n.dp.ping(ctx, from, pings, limit)
	for i, t := range tries {
		small, full := got[2*i], got[2*i+1]
		t.rtt, t.worked, t.narrow = small, small > 0 && full > 0, t.narrow || small > 0 && full == 0
	}
}

// mute keeps out for a moment what comes through the carriers of peers that are
// tried now or that a try worked for; from all others it comes in again.
func (n *network) mute(ctx context.Context, tries, open []*directTry) error {
	var ports []uint16
	for _, t := range tries {
		if ap, err := netip.ParseAddrPort(t.carrier); err == nil && (t.worked || slices.Contains(open, t)) {
			ports = append(ports, ap.Port())
		}
	}
	return n.dp.meshMute(ctx, n.table(), ports, muteFor)
}

// backToCarrier puts peers back that did not answer, unless the kernel has heard
// them elsewhere meanwhile.
func (n *network) backToCarrier(ctx context.Context, tries []*directTry) {
	if len(tries) == 0 {
		return
	}
	now, err := n.dp.meshPeers(ctx, n.meshDev())
	for _, t := range tries {
		if p, ok := now[t.key]; err == nil && (!ok || p.Endpoint != t.way) {
			continue
		}
		if err := n.dp.meshEndpoint(ctx, n.meshDev(), t.key, t.carrier); err != nil {
			n.env.Logger.Warn("a node's packets do not go over its connection to the server again; tried again in a moment", "node", t.node, "err", err)
		}
	}
}

func (m *meshState) addresses(node string) int {
	for _, p := range m.req.GetPeers() {
		if p.NodeId == node {
			return len(p.Endpoints)
		}
	}
	return 0
}
