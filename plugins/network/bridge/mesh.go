package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	networkv1 "github.com/oxums/kild/gen/kild/network/v1"
	"github.com/oxums/kild/plugins/network/internal/mesh"
)

// The private network between nodes (D353): one kernel WireGuard interface on
// this node, one peer per other node, a route per remote range, and the rules
// in mesh_nft.go that keep environments apart. The core decides everything but
// two things, which stay here: the private key, made on this node and never
// sent, and which of a silent peer's addresses is tried next.
//
// All of it is saved, so a node that restarts while the server is away joins
// the others again by itself.
//
// WireGuard says nothing about whether a peer is there: it has no session, only
// the time of the last handshake, and that is renewed only while something is
// sent. So every peer keeps the path warm (keepalive), and a peer counts as
// heard whenever a handshake or, after the first one, a byte from it arrives.
// Before that the bytes are only its attempts: they get here also when our
// answers do not get there, or when both sides start at the same moment and each
// drops the other's answer. Going by the handshake
// alone would call a healthy path dead: it is renewed after 120 seconds by the
// side that started it, and later still when the other side does all the sending.
// Sources: wireguard.com/protocol, wg(8), drivers/net/wireguard/{timers,send}.c.

// meshState is the wanted state, what became of it, and what is seen of the peers.
type meshState struct {
	key   string // base64; made on this node
	req   *networkv1.SetMeshRequest
	names *networkv1.SetRemoteNamesRequest

	byName  map[string]map[string][]*networkv1.RemoteWorkload // network, alias
	asked   uint32                                            // the port the core asked for
	port    uint32                                            // in use; another one when that was taken
	mtu     int                                               // in use
	up      bool
	problem networkv1.MeshProblem
	message string
	logged  string               // the last failure written to the log
	live    map[string]*meshPeer // by node id
	refused uint64
	looping bool
	round   sync.Mutex    // one look at the peers at a time
	wake    chan struct{} // look at them now
}

func (m *meshState) wanted() *networkv1.SetMeshRequest { return m.req }

// meshPeer is what this node sees of another one.
type meshPeer struct {
	endpoint  string // the kernel's
	handshake int64  // unix seconds
	rx, tx    uint64
	seen      time.Time // last sign of life on its own path; zero: never
	pong      time.Time // last answer to a ping, over whichever path its ranges take
	rtt       time.Duration
	arriving  bool
	next      int       // the endpoint to try next
	tries     int       // since it was last heard
	tried     time.Time // when the last one was set
	triedRx   uint64    // what had arrived by then
	restarted bool      // the last try was a new start (lookAtPeers)

	// With a carrier (mesh_carrier.go):
	direct  time.Time     // since when it is heard at an address of its own; zero: it is not
	full    time.Time     // last answer to a ping of the largest size there
	narrow  bool          // small ones are answered there, and that one is not
	retry   time.Time     // when those are tried again
	wait    time.Duration // the time between the last two such rounds
	round   int           // addresses tried in this one
	left    time.Time     // when it was last heard at one of them, before the carrier
	knocked time.Time     // when a packet last came in from one of them since
}

// meshSpec is the interface as the host sees it.
type meshSpec struct {
	Dev        string
	PrivateKey string
	Address    netip.Prefix
	Port       uint32
	MTU        int
	Keepalive  uint32
	Peers      []*networkv1.MeshPeer
	Forward    bool // turn IPv4 forwarding on when it is off
}

// wgPeer is a line of `wg show dump`.
type wgPeer struct {
	Endpoint  string
	Allowed   []string
	Handshake int64
	Rx, Tx    uint64
	Keepalive string
}

// errMeshPort is returned by the data plane when every port it tried is taken.
var errMeshPort = errors.New("no free UDP port")

func (n *network) meshDev() string { return n.prefix + "m0" }

func (n *network) meshPath() string {
	if n.env.StateDir == "" {
		return ""
	}
	return filepath.Join(n.env.StateDir, "mesh.json")
}

type savedMesh struct {
	Key   string          `json:"key"`
	Asked uint32          `json:"asked,omitempty"`
	Port  uint32          `json:"port,omitempty"`
	Mesh  json.RawMessage `json:"mesh,omitempty"`
	Names json.RawMessage `json:"names,omitempty"`
}

func (n *network) loadMesh() error {
	path := n.meshPath()
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	bad := func(err error) error {
		return fmt.Errorf("the saved state of the network between nodes, %s, is damaged (%w): move the file away and restart; this node then makes a new key and the server connects it again", path, err)
	}
	var s savedMesh
	if err := json.Unmarshal(data, &s); err != nil {
		return bad(err)
	}
	m := &n.mesh
	m.key, m.asked, m.port = s.Key, s.Asked, s.Port
	if len(s.Mesh) > 0 {
		m.req = &networkv1.SetMeshRequest{}
		if err := protojson.Unmarshal(s.Mesh, m.req); err != nil {
			return bad(err)
		}
	}
	if len(s.Names) > 0 {
		m.names = &networkv1.SetRemoteNamesRequest{}
		if err := protojson.Unmarshal(s.Names, m.names); err != nil {
			return bad(err)
		}
	}
	m.index()
	return nil
}

func (n *network) saveMesh() error {
	path := n.meshPath()
	if path == "" {
		return nil
	}
	m := &n.mesh
	s := savedMesh{Key: m.key, Asked: m.asked, Port: m.port}
	if m.req != nil {
		s.Mesh, _ = protojson.Marshal(m.req)
	}
	if m.names != nil {
		s.Names, _ = protojson.Marshal(m.names)
	}
	data, _ := json.Marshal(s)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("save the state of the network between nodes: %w (is the disk full or read-only?)", err)
	}
	return os.Rename(tmp, path)
}

// index sorts the names for the resolvers.
func (m *meshState) index() {
	m.byName = map[string]map[string][]*networkv1.RemoteWorkload{}
	for _, w := range m.names.GetWorkloads() {
		of := m.byName[w.NetworkId]
		if of == nil {
			of = map[string][]*networkv1.RemoteWorkload{}
			m.byName[w.NetworkId] = of
		}
		for _, a := range w.Aliases {
			of[a] = append(of[a], w)
		}
	}
}

// remoteNames adds workloads on other nodes that this one can still reach, and
// reports whether there are any at all. Callers hold n.mu.
func (n *network) remoteNames(networkID, alias string, out *answer) bool {
	m := &n.mesh
	if !m.up {
		return false
	}
	for _, w := range m.byName[networkID][alias] {
		if !m.reachable(w.NodeId, time.Now()) {
			continue
		}
		out.found = true
		out.ttl = max(1, m.names.TtlSeconds)
		for _, s := range []string{w.Ipv4, w.Ipv6} {
			if a, err := netip.ParseAddr(s); err == nil {
				out.add(a)
			}
		}
	}
	return len(m.byName[networkID][alias]) > 0
}

func (m *meshState) deadAfter() time.Duration {
	return time.Duration(max(1, m.req.GetDeadAfterSeconds())) * time.Second
}

// carrier is the peer a node's own address is routed to: itself, or the relay.
func (m *meshState) carrier(node string) *networkv1.MeshPeer {
	var addr string
	for _, p := range m.req.GetPeers() {
		if p.NodeId == node {
			addr = p.Address + "/32"
		}
	}
	for _, p := range m.req.GetPeers() {
		if addr != "" && slices.Contains(p.Allowed, addr) {
			return p
		}
	}
	return nil
}

// reachable reports whether packets for a node get there, as far as this node
// can tell. Over the relay, the relay has to be there, and the node too once it
// has answered at all: a host firewall may drop pings, so silence alone proves nothing.
func (m *meshState) reachable(node string, now time.Time) bool {
	c := m.carrier(node)
	if c == nil {
		return false
	}
	fresh := func(t time.Time) bool { return !t.IsZero() && now.Sub(t) <= m.deadAfter() }
	p := m.live[c.NodeId]
	if p == nil || !fresh(p.seen) {
		return false
	}
	if c.NodeId == node {
		return true
	}
	far := m.live[node]
	return far == nil || far.pong.IsZero() || fresh(far.pong)
}

// SetMesh makes this node's side of the network between nodes the wanted one and answers how it is.
func (n *network) SetMesh(ctx context.Context, req *connect.Request[networkv1.SetMeshRequest]) (*connect.Response[networkv1.SetMeshResponse], error) {
	r := req.Msg
	n.mu.Lock()
	if n.broken != nil {
		defer n.mu.Unlock()
		return nil, connect.NewError(connect.CodeUnavailable, n.broken)
	}
	m := &n.mesh
	if m.key == "" && r.Enabled {
		k, err := mesh.NewKey()
		if err == nil {
			m.key = k
			err = n.saveMesh() // before anyone hears of it
		}
		if err != nil {
			m.key = ""
			n.mu.Unlock()
			return nil, internal(err)
		}
	}
	if m.req == nil || r.Generation > m.req.Generation {
		if err := mesh.Check(r, mesh.PublicKey(m.key)); err != nil {
			n.mu.Unlock()
			return nil, err
		}
		if newCarrier(m.req, r) { // who was reached over the one before is cut off now
			defer m.poke()
			defer time.AfterFunc(headStart, m.poke)
		}
		old := m.req
		m.req = clone(r)
		m.req.Probe = nil
		if err := n.saveMesh(); err != nil {
			m.req = old
			n.mu.Unlock()
			return nil, internal(err)
		}
		if err := n.syncMesh(ctx); err != nil {
			n.mu.Unlock()
			return nil, internal(err)
		}
	} else if m.req.Enabled != m.up { // what kept it from coming up, or from going, may be gone
		if err := n.syncMesh(ctx); err != nil {
			n.mu.Unlock()
			return nil, internal(err)
		}
	}
	up := m.up
	n.mu.Unlock()
	if up && len(r.Probe) > 0 {
		n.lookAtPeers(ctx, r.Probe)
	}
	hostNets, err := n.dp.hostPrefixes(ctx, n.prefix)
	if err != nil {
		return nil, internal(err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return connect.NewResponse(&networkv1.SetMeshResponse{Status: n.meshStatus(hostNets)}), nil
}

// SetRemoteNames replaces the names of workloads on other nodes.
func (n *network) SetRemoteNames(_ context.Context, req *connect.Request[networkv1.SetRemoteNamesRequest]) (*connect.Response[networkv1.SetRemoteNamesResponse], error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	m := &n.mesh
	if m.names == nil || req.Msg.Generation > m.names.Generation {
		old := m.names
		m.names = clone(req.Msg)
		if err := n.saveMesh(); err != nil {
			m.names = old
			return nil, internal(err)
		}
		m.index()
	}
	return connect.NewResponse(&networkv1.SetRemoteNamesResponse{Generation: m.names.Generation}), nil
}

// syncMesh brings the rules and the interface to the wanted state. The rules are
// loaded while the interface is not there yet, or not any more, so it is never
// open for a moment. Callers hold n.mu.
func (n *network) syncMesh(ctx context.Context) error {
	m := &n.mesh
	if !m.req.GetEnabled() {
		n.raiseMesh(ctx)
		err := n.applyRules(ctx)
		if err == nil && m.req != nil && !m.up { // nothing refers to them now; left there they would do nothing
			if err := n.dp.applyRules(ctx, n.table(), dropMeshRules(n.table())); err != nil {
				n.env.Logger.Debug("removing the empty chains of the network between nodes", "err", err)
			}
		}
		return err
	}
	if m.asked != m.req.ListenPort {
		m.asked, m.port = m.req.ListenPort, m.req.ListenPort
	}
	if err := n.applyRules(ctx); err != nil {
		return err
	}
	port := m.port
	n.raiseMesh(ctx)
	if m.port != port {
		return n.applyRules(ctx)
	}
	return nil
}

// raiseMesh brings the interface to the wanted state. A failure is kept for the
// status and never fails the caller: without the network between nodes this one
// goes on alone. Callers hold n.mu.
func (n *network) raiseMesh(ctx context.Context) {
	m := &n.mesh
	if m.req == nil {
		return
	}
	m.problem, m.message = 0, ""
	if !m.req.Enabled {
		if err := n.dp.deleteLink(ctx, n.meshDev()); err != nil {
			m.problem, m.message = networkv1.MeshProblem_MESH_PROBLEM_FAILED, err.Error()
			return
		}
		m.up, m.live = false, map[string]*meshPeer{}
		return
	}
	spec := meshSpec{Dev: n.meshDev(), PrivateKey: m.key, Address: netip.MustParsePrefix(m.req.Address), Port: m.port,
		MTU: n.meshMTU(ctx), Keepalive: m.req.KeepaliveSeconds, Peers: m.req.Peers, Forward: n.cfg.Get().ManageSysctls}
	if err := checkIfname(spec.Dev); err != nil {
		m.up, m.problem, m.message = false, networkv1.MeshProblem_MESH_PROBLEM_FAILED, err.Error()
		return
	}
	port, err := n.dp.ensureMesh(ctx, spec)
	if err != nil {
		if m.up || m.logged != err.Error() {
			m.logged = err.Error()
			n.env.Logger.Warn("the network between nodes did not come up; this node goes on alone", "device", spec.Dev, "err", err)
		}
		m.up = false
		m.problem, m.message = meshProblem(err)
		return
	}
	for id := range m.live {
		if !slices.ContainsFunc(m.req.Peers, func(p *networkv1.MeshPeer) bool { return p.NodeId == id }) {
			delete(m.live, id)
		}
	}
	for _, p := range m.req.Peers {
		if m.live[p.NodeId] == nil {
			m.live[p.NodeId] = &meshPeer{next: 1, tried: time.Now()} // the first address is set with the peer
		}
	}
	m.up, m.mtu = true, spec.MTU
	if port != m.port {
		n.env.Logger.Warn("the port for the network between nodes is taken; another one is used", "wanted", m.port, "port", port)
		m.port = port
		if err := n.saveMesh(); err != nil {
			n.env.Logger.Warn("saving that port", "err", err)
		}
	}
	if st, err := n.dp.meshPeers(ctx, spec.Dev); err == nil {
		m.look(st, time.Now(), true)
	}
	if !m.looping {
		m.looping = true
		go n.watchMesh()
	}
}

func meshProblem(err error) (networkv1.MeshProblem, string) {
	msg := err.Error()
	switch {
	case errors.Is(err, errNoWG):
		return networkv1.MeshProblem_MESH_PROBLEM_NO_TOOLS, msg
	case errors.Is(err, errMeshPort):
		return networkv1.MeshProblem_MESH_PROBLEM_NO_PORT, msg
	case strings.Contains(msg, "Unknown device type"), strings.Contains(msg, "not supported"):
		return networkv1.MeshProblem_MESH_PROBLEM_NO_MODULE, msg
	}
	return networkv1.MeshProblem_MESH_PROBLEM_FAILED, msg
}

// Overhead of a WireGuard packet over IPv6; 20 bytes less over IPv4.
const wgOverhead = 80

// minMTU is what IPv6 needs. A link too narrow for it splits the outer packets instead.
const minMTU = 1280

// meshMTU is the wanted size, or less when a link to a peer is narrower. Callers hold n.mu.
func (n *network) meshMTU(ctx context.Context) int {
	m := &n.mesh
	mtu := int(m.req.Mtu)
	for _, p := range m.req.Peers {
		at := ""
		if l := m.live[p.NodeId]; l != nil && !carried(l.endpoint) {
			at = l.endpoint
		}
		if at == "" && len(p.Endpoints) > 0 {
			at = p.Endpoints[0]
		}
		if ap, err := netip.ParseAddrPort(at); err == nil {
			if link := n.dp.linkMTU(ctx, ap.Addr()); link > 0 {
				mtu = min(mtu, link-wgOverhead)
			}
		}
	}
	return max(mtu, minMTU)
}

// workloadMTU is the size of new workloads' interfaces: their packets must fit
// the network between nodes once there is one. Older interfaces keep theirs,
// and the rules shrink their TCP segments (mesh_nft.go).
func (n *network) workloadMTU() int {
	mtu := n.cfg.Get().MTU
	if n.mesh.req.GetEnabled() {
		mtu = min(mtu, max(int(n.mesh.req.Mtu), minMTU))
	}
	return mtu
}

// inside6 is the range IPv6 of a network's workloads stays in: the installation's
// /48. Nothing for a range out of this component's own prefix, whose workloads
// have a way to the internet over IPv6 where the host forwards it.
func (n *network) inside6(ns *netState) netip.Prefix {
	p, err := netip.ParsePrefix(ns.nw.Ipv6Cidr)
	if err != nil {
		return netip.Prefix{}
	}
	if _, own, err := n.pools(); err == nil && own.Contains(p.Addr()) {
		return netip.Prefix{}
	}
	return netip.PrefixFrom(p.Addr(), 48).Masked()
}

// look takes in what the kernel says about the peers. first: after a start, when
// only the handshake's own time says how long ago a peer was heard.
func (m *meshState) look(got map[string]wgPeer, now time.Time, first bool) {
	for _, p := range m.req.GetPeers() {
		l, w := m.live[p.NodeId], got[p.PublicKey]
		if l == nil {
			continue
		}
		switch {
		case first && l.seen.IsZero() && w.Handshake > 0:
			if age := now.Sub(time.Unix(w.Handshake, 0)); age >= 0 {
				l.seen = now.Add(-age)
			}
		case !first && (w.Handshake > 0 && (w.Handshake != l.handshake || w.Rx > l.rx)):
			l.seen, l.tries = now, 0
		}
		l.endpoint, l.handshake, l.rx, l.tx = w.Endpoint, w.Handshake, w.Rx, w.Tx
	}
}

// watchMesh looks at the peers every check_seconds for as long as the component runs.
func (n *network) watchMesh() {
	for {
		n.mu.Lock()
		every := time.Duration(max(1, n.mesh.req.GetCheckSeconds())) * time.Second
		on := n.mesh.req.GetEnabled()
		n.mu.Unlock()
		select {
		case <-n.stop:
			return
		case <-n.mesh.wake:
		case <-time.After(every):
		}
		if on {
			ctx, cancel := context.WithTimeout(context.Background(), max(every, 5*time.Second)+5*time.Second)
			n.lookAtPeers(ctx, nil)
			cancel()
		}
	}
}

// lookAtPeers reads the peers' state, measures them, and gives a silent one its
// next address. A peer that is heard is never touched: the kernel follows it
// wherever it moves. now lists peers to try and measure at once.
//
// Two machines that start a handshake at the same moment each drop the other's
// answer, and try again 5 seconds and up to a third of one later. The kernel's
// timers are coarser than that third (steps of a quarter to half a second), so
// both can meet again and again. When a silent peer's own attempts keep getting
// here, the one with the smaller key therefore starts over at a moment of its
// own. (Attempts also get here when only our answers are lost; that costs nothing.)
// Sources: drivers/net/wireguard/{timers,noise}.c, kernel/time/timer.c.
func (n *network) lookAtPeers(ctx context.Context, probe []string) {
	m := &n.mesh
	m.round.Lock()
	defer m.round.Unlock()
	got, err := n.dp.meshPeers(ctx, n.meshDev())
	refused, guarded := n.dp.meshRefused(ctx, n.table())

	var arrived map[netip.Addr]bool
	n.mu.Lock()
	quiet := slices.ContainsFunc(slices.Collect(maps.Values(m.live)), func(l *meshPeer) bool {
		return l.seen.IsZero() || time.Since(l.seen) > m.deadAfter() || carried(l.endpoint)
	})
	n.mu.Unlock()
	if quiet { // only of interest when somebody is missing
		arrived = n.dp.meshArrivals(ctx, n.table())
	}
	n.mu.Lock()
	if !m.req.GetEnabled() {
		n.mu.Unlock()
		return
	}
	if err != nil { // the interface is gone: somebody reset the host's network
		n.env.Logger.Warn("the network between nodes is not there; setting it up again", "device", n.meshDev(), "err", err)
		if err := n.syncMesh(ctx); err != nil {
			n.env.Logger.Warn("loading the firewall rules again", "err", err)
		}
		n.mu.Unlock()
		return
	}
	if !guarded && !n.guardMesh(ctx) {
		n.mu.Unlock()
		return
	}
	now := time.Now()
	m.refused = refused
	m.look(got, now, false)
	type try struct{ key, endpoint string }
	var tries []try
	var direct []*directTry
	own := mesh.PublicKey(m.key)
	var pings []echo
	var pinged []string // whose
	for _, p := range m.req.Peers {
		l := m.live[p.NodeId]
		if l == nil {
			continue
		}
		on := carried(l.endpoint)
		asked := slices.Contains(probe, p.NodeId)
		silent, ways, slots := on || l.seen.IsZero() || now.Sub(l.seen) > m.deadAfter(), p.Endpoints, len(p.Endpoints)
		wait := time.Duration(max(1, m.req.EndpointTrySeconds)) * time.Second
		if p.Carrier != "" {
			silent = n.follow(l, p, now)
			slots *= 2
			if !on {
				ways = []string{p.Carrier}
				if l.seen.IsZero() {
					wait = headStart
				}
			}
		}
		m.arrivals(l, p, arrived, now)
		switch {
		case on && p.Carrier != "" && l.endpoint != p.Carrier: // the one of a process that is gone
			tries = append(tries, try{p.PublicKey, p.Carrier})
		case !silent && on && len(p.Endpoints) > 0 && (asked || !now.Before(l.retry)):
			direct = append(direct, m.directTry(l, p, asked))
		case silent && len(ways) > 0:
			wait *= time.Duration(1 + min(l.tries/max(slots, 1), 5)) // slower once every address was tried
			if asked || now.Sub(l.tried) >= wait {
				l.restarted = !l.restarted && l.tries > 0 && l.rx > l.triedRx && l.endpoint != "" && own < p.PublicKey
				if l.tries, l.tried, l.triedRx = l.tries+1, now, l.rx; l.restarted {
					l.triedRx = 0 // the kernel counts from the start too
					// Under the lock: a peer that is taken off the list meanwhile must not come back.
					if err := n.dp.meshRestart(ctx, n.meshDev(), m.req.KeepaliveSeconds, p, l.endpoint); err != nil {
						n.env.Logger.Debug("starting over with a peer", "node", p.NodeId, "err", err)
					}
				} else {
					tries = append(tries, try{p.PublicKey, ways[l.next%len(ways)]})
					if on || p.Carrier == "" {
						l.next++
					}
				}
			}
		}
		if a, err := netip.ParseAddr(p.Address); err == nil && (len(probe) == 0 || asked) && m.carrier(p.NodeId) != nil {
			pings, pinged = append(pings, echo{a, smallPing}), append(pinged, p.NodeId)
			if p.Carrier != "" && !on { // a way that loses full packets is worse than the carrier
				pings, pinged = append(pings, echo{a, m.fullPing()}), append(pinged, p.NodeId)
			}
		}
	}
	// A peer moved to another link, or a link changed its size: without this, what
	// no longer fits is sent in fragments, which many firewalls drop.
	if mtu := n.meshMTU(ctx); mtu != m.mtu {
		if err := n.dp.setMTU(ctx, n.meshDev(), mtu); err == nil {
			m.mtu = mtu
		}
	}
	from := netip.MustParsePrefix(m.req.Address).Addr()
	every := time.Duration(max(1, m.req.CheckSeconds)) * time.Second
	n.mu.Unlock()

	for _, t := range tries {
		if err := n.dp.meshEndpoint(ctx, n.meshDev(), t.key, t.endpoint); err != nil {
			n.env.Logger.Debug("trying a peer's address", "endpoint", t.endpoint, "err", err)
		}
	}
	n.answers(pinged, pings, n.dp.ping(ctx, from, pings, min(every, 2*time.Second)))
	if len(direct) > 0 {
		n.tryDirect(ctx, from, direct)
	}
}

// answers takes in who answered a ping, and how fast.
func (n *network) answers(ids []string, pings []echo, rtts []time.Duration) {
	m := &n.mesh
	n.mu.Lock()
	defer n.mu.Unlock()
	now := time.Now()
	for i, id := range ids {
		l := m.live[id]
		if l == nil {
			continue
		}
		rtt := rtts[i]
		if pings[i].size > smallPing {
			if rtt > 0 {
				l.full = now
			}
			continue
		}
		if rtt > 0 {
			l.rtt, l.pong = rtt, now
			if c := m.carrier(id); c != nil && c.NodeId == id {
				l.seen, l.tries = now, 0
			}
		} else if now.Sub(l.pong) > m.deadAfter() {
			l.rtt = 0
		}
	}
}

// guardMesh loads the firewall rules again after something on this machine
// removed them (restarting nftables or firewalld flushes everybody's). An
// interface without them would let other nodes into every environment here, so
// when they do not load it goes, and comes back with them. Callers hold n.mu.
func (n *network) guardMesh(ctx context.Context) bool {
	err := n.applyRules(ctx)
	if err == nil {
		n.env.Logger.Warn("something on this machine removed Kild's firewall rules; they are loaded again", "table", n.table())
		return true
	}
	n.env.Logger.Error("Kild's firewall rules are gone and do not load; the network between nodes is taken down here", "err", err)
	m := &n.mesh
	m.up, m.problem, m.message = false, networkv1.MeshProblem_MESH_PROBLEM_FAILED, err.Error()
	if err := n.dp.deleteLink(ctx, n.meshDev()); err != nil {
		n.env.Logger.Error("taking it down", "device", n.meshDev(), "err", err)
	}
	return false
}

// meshStatus is what the core reads. Callers hold n.mu.
func (n *network) meshStatus(hostNets []netip.Prefix) *networkv1.MeshStatus {
	m := &n.mesh
	now := time.Now()
	out := &networkv1.MeshStatus{Generation: m.req.GetGeneration(), PublicKey: mesh.PublicKey(m.key), Problem: m.problem, Message: m.message,
		Ipv6Forwarding: n.dp.forwards6(), Firewall: n.dp.hostFirewall(), RefusedPackets: m.refused}
	for _, p := range hostNets {
		out.HostNetworks = append(out.HostNetworks, p.String())
	}
	if !m.up {
		return out
	}
	out.ListenPort, out.Mtu = m.port, uint32(m.mtu) //nolint:gosec // 1280 to 9000
	for _, p := range m.req.Peers {
		l := m.live[p.NodeId]
		if l == nil {
			continue
		}
		s := &networkv1.MeshPeerStatus{NodeId: p.NodeId, Endpoint: l.endpoint, LastHandshakeMs: l.handshake * 1000, SilentMs: -1,
			RxBytes: l.rx, TxBytes: l.tx, RttMicros: uint32(min(l.rtt.Microseconds(), 1<<31)), Arriving: l.arriving, Carried: carried(l.endpoint), Narrow: l.narrow} //nolint:gosec // clamped
		if !l.seen.IsZero() {
			s.SilentMs = now.Sub(l.seen).Milliseconds()
		}
		out.Peers = append(out.Peers, s)
	}
	return out
}

// parseMeshDump reads `wg show <dev> dump`: the interface first, then a line
// per peer with key, preshared key, endpoint, allowed ranges, last handshake,
// received, sent, keepalive.
func parseMeshDump(out string) map[string]wgPeer {
	peers := map[string]wgPeer{}
	for i, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "\t")
		if i == 0 || len(f) < 8 {
			continue
		}
		p := wgPeer{Keepalive: strings.TrimSpace(f[7])}
		if f[2] != "(none)" {
			p.Endpoint = f[2]
		}
		if f[3] != "(none)" {
			p.Allowed = strings.Split(f[3], ",")
			slices.Sort(p.Allowed)
		}
		p.Handshake, _ = strconv.ParseInt(f[4], 10, 64)
		p.Rx, _ = strconv.ParseUint(f[5], 10, 64)
		p.Tx, _ = strconv.ParseUint(f[6], 10, 64)
		peers[f[0]] = p
	}
	return peers
}

// parseArrivals reads the addresses of `nft -j list set`, whose elements are
// bare, or wrapped when they carry a timeout.
func parseArrivals(data []byte) []netip.Addr {
	var doc struct {
		Nftables []struct {
			Set *struct {
				Elem []json.RawMessage `json:"elem"`
			} `json:"set"`
		} `json:"nftables"`
	}
	_ = json.Unmarshal(data, &doc)
	var out []netip.Addr
	for _, o := range doc.Nftables {
		if o.Set == nil {
			continue
		}
		for _, raw := range o.Set.Elem {
			var bare string
			var wrapped struct {
				Elem struct {
					Val string `json:"val"`
				} `json:"elem"`
			}
			if json.Unmarshal(raw, &bare) != nil {
				_ = json.Unmarshal(raw, &wrapped)
				bare = wrapped.Elem.Val
			}
			if a, err := netip.ParseAddr(bare); err == nil {
				out = append(out, a)
			}
		}
	}
	return out
}

// parseRefused reads the packets of `nft -j list counter`.
func parseRefused(data []byte) uint64 {
	var doc struct {
		Nftables []struct {
			Counter struct {
				Packets uint64 `json:"packets"`
			} `json:"counter"`
		} `json:"nftables"`
	}
	_ = json.Unmarshal(data, &doc)
	var n uint64
	for _, o := range doc.Nftables {
		n += o.Counter.Packets
	}
	return n
}
