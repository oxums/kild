package mesh

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"maps"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/config"
	kconnect "github.com/lu2000luk/kild/core/connect"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
)

// The machines here are pretend ones that keep what they are told and answer
// like net/bridge. What they were told is then used the way the kernel uses it:
// lab.arrives walks a packet from machine to machine through everybody's
// allowed ranges and rules, so the tests ask the question that counts, "does it
// get there, and only there", instead of comparing plans with plans. The rules
// themselves are tested with real packets in CI (live_linux_test.go).

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type box struct { // one machine's network component
	networkv1connect.NetworkServiceClient
	lab    *lab
	id     string
	key    string
	off    bool // its agent is not connected
	fails  bool // it answers and refuses new states
	mute   bool // its WireGuard is dead
	wall   bool // its own firewall drops WireGuard's packets
	clings bool // it does not let go of a workload
	hangs  bool // it takes what it is asked and says nothing
	host   []string
	v6     bool
	req    *networkv1.SetMeshRequest
	names  *networkv1.SetRemoteNamesRequest
	nets   map[string]*networkv1.Network
	atts   map[string]*networkv1.Attachment
	heard  map[string]time.Time
	calls  int // of SetMesh
	next   int
	change func(*networkv1.MeshStatus) // a node that lies
	at     nodes.Machine
}

type lab struct {
	t    *testing.T
	ctx  context.Context
	dir  string
	keys *secrets.Keyring
	st   store.Store
	cfg  *config.Resolver
	s    *Service

	mu    sync.Mutex
	now   time.Time
	boxes map[string]*box
	cut   map[pair]bool   // packets between the two are lost on the way
	links map[string]bool // nodes with a connection to the server that takes their packets (D427)
	gone  map[string]bool
	order []string
}

func newLab(t *testing.T) *lab {
	t.Helper()
	l := &lab{t: t, ctx: context.Background(), dir: t.TempDir(), now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), boxes: map[string]*box{}, cut: map[pair]bool{}, links: map[string]bool{}, gone: map[string]bool{}}
	master, _, _, err := secrets.LoadMasterKey(l.dir, func(string) string { return "" })
	must(t, err)
	l.keys, err = secrets.New(master)
	must(t, err)
	l.add(nodes.ServerID)
	l.open()
	t.Cleanup(func() { _ = l.st.Close() })
	return l
}

// open starts the server on the lab's database, as a restart does.
func (l *lab) open() {
	l.t.Helper()
	if l.st != nil {
		must(l.t, l.st.Close())
	}
	st, err := sqlite.Open(l.ctx, sqlite.Options{Path: filepath.Join(l.dir, "k.db"), Secrets: l.keys})
	must(l.t, err)
	l.st, l.cfg = st, config.NewResolver(st.ConfigStore(), nil)
	l.s = New(Options{Store: st, Config: l.cfg, Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { l.mu.Lock(); defer l.mu.Unlock(); return l.now },
		Machines: func() ([]nodes.Machine, bool) {
			l.mu.Lock()
			defer l.mu.Unlock()
			var out []nodes.Machine
			for _, id := range l.order[1:] {
				if b := l.boxes[id]; b != nil {
					m := b.at
					m.Connected = !b.off
					out = append(out, m)
				}
			}
			return out, true
		},
		Instance: func(_ context.Context, m string) string { return m },
		Network: func(id string) (networkv1connect.NetworkServiceClient, error) {
			l.mu.Lock()
			defer l.mu.Unlock()
			if b := l.boxes[id]; b != nil && !b.off {
				return b, nil
			}
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("not connected"))
		},
		BridgePool: func(context.Context) string { return "10.89.0.0/16" },
		Addresses:  func(context.Context) []string { return []string{"192.0.2.1"} },
		Taken:      func() []netip.Prefix { return []netip.Prefix{netip.MustParsePrefix("10.249.0.0/16")} },
		Gone:       func(_ context.Context, env string) (bool, error) { return l.gone[env], nil },
		Install:    func(context.Context, string) string { return "sudo apt-get install -y wireguard-tools" },
		Serve:      func(netip.Addr) int { return 5100 }, Visit: func(context.Context, string) {},
		Carry: func(node string, own, its uint16) (here, there netip.AddrPort) {
			l.mu.Lock()
			defer l.mu.Unlock()
			if l.links[node] {
				here, there = netip.MustParseAddrPort("127.0.0.1:40001"), netip.MustParseAddrPort("127.0.0.1:40002")
			}
			return here, there
		},
	})
	must(l.t, l.s.load(l.ctx))
}

func (l *lab) set(key string, v any) {
	l.t.Helper()
	must(l.t, l.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""))
}

func (l *lab) add(id string) *box {
	_, pub, err := kconnect.NewKey()
	must(l.t, err)
	b := &box{lab: l, id: id, key: pub, nets: map[string]*networkv1.Network{}, atts: map[string]*networkv1.Attachment{}, heard: map[string]time.Time{}}
	b.at = nodes.Machine{ID: id, Name: "name-" + id, Address: "198.51.100." + string(rune('1'+len(l.order))), Via: "tcp"}
	l.boxes[id] = b
	l.order = append(l.order, id)
	return b
}

// ticks lets time pass, a round at a time.
func (l *lab) ticks(n int) {
	for range n {
		l.mu.Lock()
		l.now = l.now.Add(5 * time.Second)
		l.mu.Unlock()
		l.s.tick(l.ctx)
	}
}

func (l *lab) path(a, b string) Path {
	l.t.Helper()
	p := pairOf(a, b)
	for _, x := range l.s.Overview("").Paths {
		if x.ID == p.String() {
			return x
		}
	}
	l.t.Fatalf("no path %s", p)
	return Path{}
}

// network starts one replica of a service in an environment on a machine, the way a deployment does.
func (l *lab) network(machine, env, workload string, aliases ...string) (*networkv1.Attachment, error) {
	node := machine
	if machine == nodes.ServerID {
		node = ""
	}
	c := l.s.Network(machine, node, l.boxes[machine])
	if _, err := c.EnsureNetwork(l.ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: env, EnvironmentId: strings.TrimPrefix(env, "sbx-"), Ipv4: true}})); err != nil {
		return nil, err
	}
	res, err := c.Attach(l.ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: env, WorkloadId: workload, Aliases: aliases}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Attachment, nil
}

func (l *lab) run(machine, env, workload string, aliases ...string) *networkv1.Attachment {
	l.t.Helper()
	a, err := l.network(machine, env, workload, aliases...)
	must(l.t, err)
	return a
}

// alive: WireGuard between the two works, in the way it is there.
func (l *lab) alive(a, b *box) bool {
	knows := func(x, y *box, carried bool) bool {
		return x.req.GetEnabled() && !x.mute && slices.ContainsFunc(x.req.Peers, func(p *networkv1.MeshPeer) bool {
			return p.NodeId == y.id && p.PublicKey == y.key && (!carried || p.Carrier != "")
		})
	}
	carried := !l.udp(a, b)
	return knows(a, b, carried) && knows(b, a, carried)
}

// udp: packets between the two get through as they are.
func (l *lab) udp(a, b *box) bool { return !a.wall && !b.wall && !l.cut[pairOf(a.id, b.id)] }

func holds(list []string, a netip.Addr) bool {
	return slices.ContainsFunc(list, func(s string) bool { p, err := netip.ParsePrefix(s); return err == nil && p.Contains(a) })
}

// routes: the machine was told that the node with this address sends public traffic into the network.
func routes(r *networkv1.SetMeshRequest, network, addr string) bool {
	return slices.ContainsFunc(r.GetRouters(), func(x *networkv1.MeshRouter) bool {
		return x.Address == addr && slices.Contains(x.Networks, network)
	})
}

// arrives follows a packet from an address on one machine to one on another.
func (l *lab) arrives(from, src, to, dst string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	s, d := netip.MustParseAddr(src), netip.MustParseAddr(dst)
	at := l.boxes[from]
	for range 3 {
		if at.id == to {
			for _, n := range at.nets { // the bridge's rule: from a range of the same network elsewhere, or from the router
				mine := slices.ContainsFunc(at.req.Networks, func(m *networkv1.MeshNetwork) bool {
					return m.NetworkId == n.Spec.Id && holds(m.Remote, s)
				})
				if holds([]string{n.Ipv4Cidr}, d) && (mine || src == at.req.RouterAddress || routes(at.req, n.Spec.Id, src)) {
					return true
				}
			}
			return false
		}
		if at.id != from { // the relay's: only between two ranges of one network
			if at.id != nodes.ServerID || !slices.ContainsFunc(at.req.Networks, func(m *networkv1.MeshNetwork) bool {
				return holds(m.Remote, d) && (holds(m.Remote, s) || routes(at.req, m.NetworkId, src))
			}) {
				return false
			}
		}
		var next *box
		for _, p := range at.req.GetPeers() {
			if holds(p.Allowed, d) {
				next = l.boxes[p.NodeId]
			}
		}
		if next == nil || !l.alive(at, next) {
			return false
		}
		for _, p := range next.req.Peers { // WireGuard's: from this peer only what is its own
			if p.NodeId == at.id && !holds(p.Allowed, s) {
				return false
			}
		}
		at = next
	}
	return false
}

func (b *box) SetMesh(ctx context.Context, req *connect.Request[networkv1.SetMeshRequest]) (*connect.Response[networkv1.SetMeshResponse], error) {
	l := b.lab
	l.mu.Lock()
	hangs := b.hangs
	l.mu.Unlock()
	if hangs {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if b.off {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("gone"))
	}
	b.calls++
	if b.req == nil || req.Msg.Generation > b.req.Generation {
		if b.fails && req.Msg.Enabled {
			return nil, connect.NewError(connect.CodeInternal, errors.New("no"))
		}
		b.req = proto.CloneOf(req.Msg)
	}
	st := &networkv1.MeshStatus{Generation: b.req.Generation, HostNetworks: b.host, Ipv6Forwarding: b.v6}
	if b.req.Enabled {
		st.PublicKey, st.ListenPort, st.Mtu = b.key, b.req.ListenPort, b.req.Mtu
		for _, p := range b.req.Peers {
			o := l.boxes[p.NodeId]
			ps := &networkv1.MeshPeerStatus{NodeId: p.NodeId, SilentMs: -1}
			if o != nil && l.alive(b, o) {
				b.heard[p.NodeId] = l.now
				ps.RttMicros, ps.Carried = 1200, !l.udp(b, o)
			}
			if o != nil && b.wall && !l.cut[pairOf(b.id, o.id)] {
				ps.Arriving = true
			}
			if at, ok := b.heard[p.NodeId]; ok {
				ps.SilentMs = l.now.Sub(at).Milliseconds()
			}
			st.Peers = append(st.Peers, ps)
		}
	}
	if b.change != nil {
		b.change(st)
	}
	return connect.NewResponse(&networkv1.SetMeshResponse{Status: st}), nil
}

func (b *box) SetRemoteNames(_ context.Context, req *connect.Request[networkv1.SetRemoteNamesRequest]) (*connect.Response[networkv1.SetRemoteNamesResponse], error) {
	b.lab.mu.Lock()
	defer b.lab.mu.Unlock()
	if b.names == nil || req.Msg.Generation > b.names.Generation {
		b.names = proto.CloneOf(req.Msg)
	}
	return connect.NewResponse(&networkv1.SetRemoteNamesResponse{Generation: b.names.Generation}), nil
}

// own picks a range the way a component does that nobody tells: from the bottom of the pool.
func (b *box) own() string {
	b.next++
	return netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 89, byte(b.next), 0}), 24).String()
}

func (b *box) EnsureNetwork(_ context.Context, req *connect.Request[networkv1.EnsureNetworkRequest]) (*connect.Response[networkv1.EnsureNetworkResponse], error) {
	b.lab.mu.Lock()
	defer b.lab.mu.Unlock()
	spec := req.Msg.Spec
	n := b.nets[spec.Id]
	if n == nil {
		n = &networkv1.Network{Ipv4Cidr: spec.Ipv4Cidr}
		if n.Ipv4Cidr == "" {
			n.Ipv4Cidr = b.own()
		}
		b.nets[spec.Id] = n
	} else if spec.Ipv4Cidr != "" {
		n.Ipv4Cidr = spec.Ipv4Cidr
	}
	n.Ipv6Cidr = spec.Ipv6Cidr
	n.Spec = proto.CloneOf(spec)
	return connect.NewResponse(&networkv1.EnsureNetworkResponse{Network: proto.CloneOf(n)}), nil
}

func (b *box) SetServices(_ context.Context, req *connect.Request[networkv1.SetServicesRequest]) (*connect.Response[networkv1.SetServicesResponse], error) {
	b.lab.mu.Lock()
	defer b.lab.mu.Unlock()
	gw := netip.MustParsePrefix(b.nets[req.Msg.NetworkId].Ipv4Cidr).Masked().Addr().Next()
	return connect.NewResponse(&networkv1.SetServicesResponse{GatewayIpv4: gw.String()}), nil
}

func (b *box) Attach(_ context.Context, req *connect.Request[networkv1.AttachRequest]) (*connect.Response[networkv1.AttachResponse], error) {
	b.lab.mu.Lock()
	defer b.lab.mu.Unlock()
	p := netip.MustParsePrefix(b.nets[req.Msg.NetworkId].Ipv4Cidr).Addr().As4()
	p[3] = byte(10 + len(b.atts))
	a := &networkv1.Attachment{Id: "att-" + req.Msg.WorkloadId, NetworkId: req.Msg.NetworkId, WorkloadId: req.Msg.WorkloadId, Aliases: req.Msg.Aliases, Ipv4: netip.AddrFrom4(p).String()}
	b.atts[a.Id] = a
	return connect.NewResponse(&networkv1.AttachResponse{Attachment: proto.CloneOf(a)}), nil
}

func (b *box) Detach(_ context.Context, req *connect.Request[networkv1.DetachRequest]) (*connect.Response[networkv1.DetachResponse], error) {
	b.lab.mu.Lock()
	defer b.lab.mu.Unlock()
	if b.clings {
		return nil, connect.NewError(connect.CodeInternal, errors.New("no"))
	}
	delete(b.atts, req.Msg.AttachmentId)
	return connect.NewResponse(&networkv1.DetachResponse{}), nil
}

func (b *box) DeleteNetwork(_ context.Context, req *connect.Request[networkv1.DeleteNetworkRequest]) (*connect.Response[networkv1.DeleteNetworkResponse], error) {
	b.lab.mu.Lock()
	defer b.lab.mu.Unlock()
	for _, a := range b.atts {
		if a.NetworkId == req.Msg.Id {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("in use"))
		}
	}
	delete(b.nets, req.Msg.Id)
	return connect.NewResponse(&networkv1.DeleteNetworkResponse{}), nil
}

func (b *box) ListNetworks(context.Context, *connect.Request[networkv1.ListNetworksRequest]) (*connect.Response[networkv1.ListNetworksResponse], error) {
	b.lab.mu.Lock()
	defer b.lab.mu.Unlock()
	res := &networkv1.ListNetworksResponse{}
	for _, n := range b.nets {
		res.Networks = append(res.Networks, proto.CloneOf(n))
	}
	return connect.NewResponse(res), nil
}

func (b *box) ListAttachments(context.Context, *connect.Request[networkv1.ListAttachmentsRequest]) (*connect.Response[networkv1.ListAttachmentsResponse], error) {
	b.lab.mu.Lock()
	defer b.lab.mu.Unlock()
	res := &networkv1.ListAttachmentsResponse{}
	for _, a := range b.atts {
		res.Attachments = append(res.Attachments, proto.CloneOf(a))
	}
	return connect.NewResponse(res), nil
}

func aliasesOf(r *networkv1.SetRemoteNamesRequest, network string) []string {
	var out []string
	for _, w := range r.GetWorkloads() {
		if w.NetworkId == network {
			out = append(out, w.Aliases...)
		}
	}
	slices.Sort(out)
	return out
}

// ---- edge cases of D353, by number ----

// 17: a server alone is left exactly as it was.
func TestMeshOffForOneNode(t *testing.T) {
	l := newLab(t)
	server := l.boxes[nodes.ServerID]
	a := l.run(nodes.ServerID, "env_a", "w1", "api")
	l.ticks(20)
	if server.calls != 0 || server.nets["env_a"].Spec.Ipv4Cidr != "" || a.Ipv4 != "10.89.1.10" {
		t.Fatalf("one machine: %d SetMesh calls, spec %v, address %s", server.calls, server.nets["env_a"].Spec, a.Ipv4)
	}
	if o := l.s.Overview(""); o.On || len(o.Members)+len(o.Paths)+len(o.Moves) != 0 {
		t.Fatalf("one machine has a network between nodes: %+v", o)
	}
	recs, err := l.st.ListRecords(l.ctx, store.RecordFilter{Kind: kindShare}, store.Page{Limit: 10})
	must(t, err)
	if len(recs.Items) != 0 {
		t.Fatalf("ranges were written down for one machine: %v", recs.Items)
	}

	// The second machine starts it, and what the server runs keeps its range.
	l.add("nd_1")
	l.ticks(3)
	if server.calls == 0 || !server.req.Enabled {
		t.Fatal("the second machine did not start it")
	}
	if got := server.nets["env_a"].Ipv4Cidr; got != "10.89.1.0/24" {
		t.Fatalf("the server's environment moved to %s", got)
	}
	// Off, or alone again: it is taken down on both, once.
	l.set("mesh.enabled", false)
	l.ticks(2)
	if server.req.Enabled || l.boxes["nd_1"].req.Enabled {
		t.Fatal("turned off, and still up")
	}
	calls := server.calls
	l.ticks(5)
	if server.calls != calls {
		t.Fatalf("%d calls more after it was off", server.calls-calls)
	}
	l.set("mesh.enabled", true)
	l.ticks(2)
	l.run("nd_1", "env_a", "w2")
	delete(l.boxes, "nd_1")
	l.ticks(2)
	if server.req.Enabled {
		t.Fatal("the last node was removed, and the server's interface stays")
	}
	recs, err = l.st.ListRecords(l.ctx, store.RecordFilter{Kind: kindShare}, store.Page{Limit: 10})
	must(t, err)
	for _, r := range recs.Items {
		if strings.HasPrefix(r.ID, "nd_1/") {
			t.Errorf("a removed node keeps %s", r.ID)
		}
	}
}

// 1: two machines picked the same range before there was a network between them.
func TestRangeCollisionPlan(t *testing.T) {
	l := newLab(t)
	server := l.boxes[nodes.ServerID]
	l.run(nodes.ServerID, "env_a", "w1", "api")
	n1 := l.add("nd_1")
	n1.nets["sbx-env_b"] = &networkv1.Network{Ipv4Cidr: "10.89.1.0/24", Spec: &networkv1.NetworkSpec{Id: "sbx-env_b", EnvironmentId: "env_b"}}
	n1.atts["old"] = &networkv1.Attachment{Id: "old", NetworkId: "sbx-env_b", WorkloadId: "sbx_1", Ipv4: "10.89.1.10"}
	l.ticks(3)

	// Nothing moved, and the range goes to the server alone.
	if n1.nets["sbx-env_b"].Ipv4Cidr != "10.89.1.0/24" || server.nets["env_a"].Ipv4Cidr != "10.89.1.0/24" {
		t.Fatal("a running environment was moved")
	}
	for _, p := range server.req.Peers {
		if holds(p.Allowed, netip.MustParseAddr("10.89.1.10")) {
			t.Fatalf("the server sends its own range to a node: %v", p.Allowed)
		}
	}
	// With its next start the node's gets one of its own, and both work.
	b := l.run("nd_1", "sbx-env_b", "sbx_2")
	l.ticks(2)
	if b.Ipv4 == "" || strings.HasPrefix(b.Ipv4, "10.89.1.") {
		t.Fatalf("the node's environment got %q", b.Ipv4)
	}
	if !l.arrives(nodes.ServerID, l.s.Address(nodes.ServerID).String(), "nd_1", b.Ipv4) {
		t.Error("the router does not reach the sandbox on the node")
	}
	// A range that is free everywhere stays, although the node picked it.
	n1.nets["sbx-env_c"] = &networkv1.Network{Ipv4Cidr: "10.89.40.0/24", Spec: &networkv1.NetworkSpec{Id: "sbx-env_c", EnvironmentId: "env_c"}}
	l.ticks(7) // a new look at what is there
	if c := l.run("nd_1", "sbx-env_c", "sbx_3"); !strings.HasPrefix(c.Ipv4, "10.89.40.") {
		t.Errorf("a free range was taken away: %s", c.Ipv4)
	}
	seen := map[netip.Prefix]string{}
	for _, x := range l.s.shares {
		for _, p := range x.ranges() {
			if seen[p] != "" {
				t.Errorf("%s belongs to %s and %s", p, seen[p], x.key())
			}
			seen[p] = x.key()
		}
	}
}

// 2: a machine whose own network is where Kild gives out ranges is found when it joins.
func TestPoolOverlapsLan(t *testing.T) {
	l := newLab(t)
	n1 := l.add("nd_1")
	n1.host = []string{"10.89.0.0/16"}
	l.ticks(1)
	c := l.s.Check(l.ctx, "nd_1")
	if len(c) != 1 || c[0].OK || !strings.Contains(c[0].Detail, "10.89.0.0/16") || !strings.HasPrefix(c[0].Command, "kild config set network.ipv4_pool \"10.") {
		t.Fatalf("a LAN over the whole pool: %+v", c)
	}
	if _, err := l.network("nd_1", "env_a", "w1"); err == nil || !strings.Contains(err.Error(), "network.ipv4_pool") {
		t.Fatalf("a start there says %v", err)
	}
	// The server is in no such network: its environments start as before.
	l.run(nodes.ServerID, "env_a", "w2")

	// The pool it suggests works.
	l.set("network.ipv4_pool", strings.Split(c[0].Command, `"`)[1])
	l.ticks(7)
	if c := l.s.Check(l.ctx, "nd_1"); !c[0].OK {
		t.Fatalf("with another pool: %+v", c)
	}
	l.run("nd_1", "env_a", "w3")
	own := l.s.Address("nd_1")
	if p := l.path(nodes.ServerID, "nd_1"); p.State != Direct || holds(n1.host, own) {
		t.Fatalf("the node's own address is %s: %+v", own, p)
	}

	// It is plugged into a network that has the machines' addresses: it steps out before it loses that one.
	n1.host = []string{l.s.in.Nodes.String()}
	l.ticks(3)
	if p := l.path(nodes.ServerID, "nd_1"); n1.req.Enabled || p.State != Down || p.Command != "kild nodes mesh renumber" || !strings.Contains(p.Reason, n1.host[0]) {
		t.Fatalf("in a network with the machines' own addresses: on %v, %+v", n1.req.Enabled, p)
	}
	_, err := l.s.Renumber(l.ctx)
	must(t, err)
	l.ticks(3)
	if p := l.path(nodes.ServerID, "nd_1"); p.State != Direct || holds(n1.host, l.s.Address("nd_1")) {
		t.Fatalf("after renumbering the node has %s: %+v", l.s.Address("nd_1"), p)
	}

	// Only part of the pool: that part is stepped around.
	n2 := l.add("nd_2")
	n2.host = []string{"10.90.0.0/17"}
	l.ticks(2)
	if a := l.run("nd_2", "env_a", "w4"); overlaps([]netip.Prefix{netip.MustParsePrefix("10.90.0.0/17")}, netip.PrefixFrom(netip.MustParseAddr(a.Ipv4), 32)) {
		t.Fatalf("the node's own network was given out: %s", a.Ipv4)
	}
}

// 3: the pool is empty.
func TestPoolExhausted(t *testing.T) {
	l := newLab(t)
	l.set("network.ipv4_pool", "10.50.0.0/22") // four: one for the machines, three for environments
	l.add("nd_1")
	l.ticks(2)
	for _, env := range []string{"env_a", "env_b", "env_c"} {
		l.run("nd_1", env, "w-"+env)
	}
	_, err := l.network(nodes.ServerID, "env_d", "w")
	if err == nil {
		t.Fatal("a fifth range out of four")
	}
	for _, want := range []string{"10.50.0.0/22", "has 4", "4 are in use", "kild config set network.ipv4_pool \"10.50.0.0/22, "} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q does not say %q", err, want)
		}
	}
	// Those that run keep running, also when they are deployed again.
	l.run("nd_1", "env_a", "w-again")
	// Another range is used at once, and a deleted environment gives its back.
	l.set("network.ipv4_pool", "10.50.0.0/22, 10.60.0.0/23")
	l.ticks(7)
	if a := l.run(nodes.ServerID, "env_d", "w"); !strings.HasPrefix(a.Ipv4, "10.60.") {
		t.Errorf("the added range is not used: %s", a.Ipv4)
	}
	l.gone["env_b"] = true
	l.boxes["nd_1"].atts = map[string]*networkv1.Attachment{}
	l.set("mesh.cleanup.interval", 10_000)
	l.ticks(14)
	if l.boxes["nd_1"].nets["env_b"] != nil || l.boxes["nd_1"].nets["env_c"] == nil {
		t.Errorf("a deleted environment's network stays, or another one went: %v", slices.Collect(maps.Keys(l.boxes["nd_1"].nets)))
	}
}

// 4: UDP gets through one way only: both ends go through the server, and the line says why.
func TestAsymmetricUdpRelays(t *testing.T) {
	l := newLab(t)
	n1, n2 := l.add("nd_1"), l.add("nd_2")
	l.ticks(2)
	a, b := l.run("nd_1", "env_a", "w1", "api"), l.run("nd_2", "env_a", "w2", "web")
	l.ticks(3)
	if p := l.path("nd_1", "nd_2"); p.State != Direct || p.LatencyMs != 1.2 {
		t.Fatalf("two nodes that reach each other: %+v", p)
	}
	// nd_2's firewall drops what nd_1 sends, and lets its own connection to the server through.
	l.cut[pairOf("nd_1", "nd_2")] = true
	n1.change = func(st *networkv1.MeshStatus) { // it still hears the other: its side alone looks fine
		for _, p := range st.Peers {
			if p.NodeId == "nd_2" {
				p.SilentMs, p.RttMicros = 100, 900
			}
		}
	}
	n2.change = func(st *networkv1.MeshStatus) {
		for _, p := range st.Peers {
			if p.NodeId == "nd_1" {
				p.Arriving = true
			}
		}
		st.Firewall = networkv1.HostFirewall_HOST_FIREWALL_UFW
	}
	l.ticks(38) // over mesh.handshake.dead_after
	p := l.path("nd_1", "nd_2")
	if p.State != Relayed || p.Command != "sudo ufw allow 51871/udp" || p.On != "name-nd_2" || !strings.Contains(p.Reason, "name-nd_2") {
		t.Fatalf("one-way UDP: %+v", p)
	}
	for _, x := range [][4]string{{"nd_1", a.Ipv4, "nd_2", b.Ipv4}, {"nd_2", b.Ipv4, "nd_1", a.Ipv4}} {
		if !l.arrives(x[0], x[1], x[2], x[3]) {
			t.Errorf("relayed, and packets from %s do not arrive at %s", x[0], x[2])
		}
	}
	// It works again: back to direct by itself.
	delete(l.cut, pairOf("nd_1", "nd_2"))
	n1.change, n2.change = nil, nil
	l.ticks(3)
	if p := l.path("nd_1", "nd_2"); p.State != Direct {
		t.Fatalf("the direct path works again: %+v", p)
	}
	// Told to relay, and never to.
	if p, err := l.s.Prefer(l.ctx, "nd_2", "name-nd_1", true); err != nil || p.State != Relayed || !p.PreferRelay {
		t.Fatalf("prefer relay: %+v, %v", p, err)
	}
	l.set("mesh.relay", "never")
	l.ticks(1)
	if p := l.path("nd_1", "nd_2"); p.State != Direct {
		t.Fatalf("mesh.relay never: %+v", p)
	}
	if _, err := l.s.Prefer(l.ctx, nodes.ServerID, "nd_1", true); err == nil {
		t.Error("the server's own path cannot go through the server")
	}
}

// 5: the server's node is the relay. When it goes, direct paths go on and only the relayed ones are down.
func TestRelayLoss(t *testing.T) {
	l := newLab(t)
	for _, id := range []string{"nd_1", "nd_2", "nd_3"} {
		l.add(id)
	}
	l.cut[pairOf("nd_1", "nd_3")] = true
	l.ticks(2)
	a1, a2, a3 := l.run("nd_1", "env_a", "w1"), l.run("nd_2", "env_a", "w2"), l.run("nd_3", "env_a", "w3")
	l.ticks(8)
	if p := l.path("nd_1", "nd_3"); p.State != Relayed || !l.arrives("nd_1", a1.Ipv4, "nd_3", a3.Ipv4) {
		t.Fatalf("before: %+v", p)
	}
	l.boxes[nodes.ServerID].mute = true
	l.ticks(38)
	if p := l.path("nd_1", "nd_2"); p.State != Direct || !l.arrives("nd_1", a1.Ipv4, "nd_2", a2.Ipv4) {
		t.Errorf("the direct path: %+v", p)
	}
	if p := l.path("nd_1", "nd_3"); p.State != Down || !strings.Contains(p.Reason, "cannot reach the server's network either") {
		t.Errorf("the relayed path: %+v", p)
	}
	if err := l.s.Reaches("nd_1"); err == nil {
		t.Error("the server still reaches a node")
	}
	if err := l.s.Dead("nd_1"); err == nil || !strings.Contains(err.Error(), "kild nodes mesh test server") {
		t.Errorf("nobody hears the server, and the way to a node is not dead: %v", err)
	}
	// Its agent goes away as well, as when the machine is switched off: the server's own end still knows.
	l.boxes["nd_1"].off = true
	l.ticks(2)
	if err := l.s.Dead("nd_1"); err == nil || !strings.Contains(err.Error(), "switched off") || !strings.Contains(err.Error(), "kild nodes mesh test server") {
		t.Errorf("a machine that is off, and the way to it is not dead: %v", err)
	}
	l.boxes["nd_1"].off = false
	l.ticks(2)
	if o := l.s.Overview(""); o.Down != 4 || o.Direct != 2 || o.Total != 6 {
		t.Errorf("counted %d down, %d direct of %d", o.Down, o.Direct, o.Total)
	}
}

// ---- what else goes wrong ----

// Environments stay apart: a packet of one never arrives in another, whichever
// way it goes, and nodes know nothing of environments they do not run.
func TestEnvironmentsStayApart(t *testing.T) {
	l := newLab(t)
	n1, n2 := l.add("nd_1"), l.add("nd_2")
	l.add("nd_3")
	l.cut[pairOf("nd_1", "nd_3")] = true // so that one path is relayed
	l.ticks(2)
	type at struct{ node, env, ip string }
	var all []at
	for _, n := range []string{nodes.ServerID, "nd_1", "nd_2", "nd_3"} {
		for _, env := range []string{"env_a", "env_b"} {
			if n == "nd_2" && env == "env_b" {
				continue
			}
			all = append(all, at{n, env, l.run(n, env, "w-"+n+env, "api").Ipv4})
		}
	}
	all = append(all, at{"nd_1", "sbx-env_a", l.run("nd_1", "sbx-env_a", "sbx_1").Ipv4})
	l.ticks(8)
	router := l.s.Address(nodes.ServerID).String()
	for _, x := range all {
		if x.node != nodes.ServerID && !l.arrives(nodes.ServerID, router, x.node, x.ip) {
			t.Errorf("the router does not reach %v", x)
		}
		if x.node != "nd_1" && x.node != nodes.ServerID && l.arrives("nd_1", l.s.Address("nd_1").String(), x.node, x.ip) {
			t.Errorf("a node's own address reaches %v", x)
		}
		for _, y := range all {
			if x.node == y.node {
				continue
			}
			if got, want := l.arrives(x.node, x.ip, y.node, y.ip), x.env == y.env && x.env != "sbx-env_a"; got != want {
				t.Errorf("%v to %v: arrives %v", x, y, got)
			}
		}
	}
	for _, m := range n2.req.Networks {
		if m.NetworkId != "env_a" {
			t.Errorf("nd_2 was told about %s, which it does not run", m.NetworkId)
		}
	}
	if len(aliasesOf(n2.names, "env_b")) != 0 || len(aliasesOf(n2.names, "env_a")) != 3 {
		t.Errorf("names on nd_2: %v", n2.names)
	}
	if n1.req.RouterAddress != router || l.boxes[nodes.ServerID].req.RouterAddress != "" || n1.req.ServicePort != 0 || l.boxes[nodes.ServerID].req.ServicePort != 5100 {
		t.Error("the router and the registry are on the server alone")
	}
}

// A node says what suits it, and gets nothing by it.
// A node with a router of its own reaches what it serves wherever that runs,
// relayed too, and nothing else (D356).
func TestRouterOnNode(t *testing.T) {
	l := newLab(t)
	for _, n := range []string{"nd_1", "nd_2", "nd_3"} {
		l.add(n)
	}
	l.cut[pairOf("nd_1", "nd_3")] = true
	l.ticks(2)
	at := map[string]string{} // node/env → address
	for _, n := range []string{nodes.ServerID, "nd_2", "nd_3"} {
		for _, env := range []string{"env_a", "env_b"} {
			at[n+"/"+env] = l.run(n, env, "w-"+n+env, "api").Ipv4
		}
	}
	must(t, l.s.Route(l.ctx, map[string][]string{"nd_1": {"env_a", "env_gone"}}))
	l.ticks(8)
	reaches := func(want bool) {
		t.Helper()
		me := l.s.Address("nd_1").String()
		for _, n := range []string{nodes.ServerID, "nd_2", "nd_3"} {
			if got := l.arrives("nd_1", me, n, at[n+"/env_a"]); got != want {
				t.Errorf("the router on nd_1 to env_a on %s: %v, want %v", n, got, want)
			}
			if l.arrives("nd_1", me, n, at[n+"/env_b"]) {
				t.Errorf("the router on nd_1 reaches env_b on %s, which it does not serve", n)
			}
		}
	}
	reaches(true)
	if l.arrives("nd_2", l.s.Address("nd_2").String(), "nd_3", at["nd_3/env_a"]) {
		t.Error("a node without a router reaches a workload from its own address")
	}
	l.open() // the server restarts, and has no route table for a while
	l.ticks(2)
	reaches(true)
	must(t, l.s.Route(l.ctx, nil))
	l.ticks(2)
	reaches(false)
}

// A connection string's name leads to the server, from the environment's
// workloads on other machines too (D356), and on no other environment's network.
func TestOwnServicesFromNodes(t *testing.T) {
	l := newLab(t)
	l.run(nodes.ServerID, "env_a", "w1", "api") // before the first node: nobody tells the network of it again
	server := l.s.Network(nodes.ServerID, "", l.boxes[nodes.ServerID])
	set := func(s ...*networkv1.NodeService) {
		t.Helper()
		_, err := server.SetServices(l.ctx, connect.NewRequest(&networkv1.SetServicesRequest{NetworkId: "env_a", Services: s}))
		must(t, err)
	}
	set(&networkv1.NodeService{Aliases: []string{"kv-cache"}, Port: 6379, TargetPort: 7691})
	b := l.add("nd_1")
	l.ticks(2)
	l.run("nd_1", "env_a", "w2", "web")
	l.run("nd_1", "env_b", "w3", "web")
	l.ticks(2)
	var at string
	for _, w := range b.names.Workloads {
		if slices.Contains(w.Aliases, "kv-cache") && w.NetworkId == "env_a" && w.NodeId == nodes.ServerID {
			at = w.Ipv4
		}
	}
	if want := netip.MustParsePrefix(l.boxes[nodes.ServerID].nets["env_a"].Ipv4Cidr).Addr().Next().String(); at != want {
		t.Fatalf("kv-cache on the node is %q, want %s: %v", at, want, b.names)
	}
	if slices.Contains(aliasesOf(b.names, "env_b"), "kv-cache") {
		t.Error("another environment has the name")
	}
	if r := l.s.Ranges("env_a"); len(r) != 1 || !r[0].Contains(netip.MustParseAddr(l.boxes["nd_1"].atts["att-w2"].Ipv4)) {
		t.Errorf("the ranges on nodes: %v", r)
	}
	set()
	l.ticks(2)
	if slices.Contains(aliasesOf(b.names, "env_a"), "kv-cache") {
		t.Error("the name stays after the connection string was turned off")
	}
}

func TestHostileNode(t *testing.T) {
	l := newLab(t)
	good, bad := l.add("nd_1"), l.add("nd_2")
	l.ticks(2)
	a := l.run("nd_1", "env_a", "w1", "api")
	l.run("nd_2", "env_b", "w2", "web")
	l.ticks(2)

	t.Run("another node's key", func(t *testing.T) {
		own := bad.key
		for _, lie := range []string{good.key, l.boxes[nodes.ServerID].key, good.key[:20] + "\n" + good.key[20:]} {
			bad.key = lie
			l.ticks(2)
			if p := l.path(nodes.ServerID, "nd_1"); p.State != Direct {
				t.Errorf("the node whose key it is lost its path: %+v", p)
			}
			if p := l.path(nodes.ServerID, "nd_2"); p.State != Down || p.Reason == "" {
				t.Errorf("two machines with one key: %+v", p)
			}
			for id, b := range l.boxes {
				for _, p := range b.req.Peers {
					if p.NodeId == "nd_2" && id != "nd_2" && p.PublicKey != own {
						t.Errorf("%s was given the key", id)
					}
				}
			}
		}
		zero := base64.StdEncoding.EncodeToString(make([]byte, 32))
		for _, junk := range []string{zero, "x", strings.Repeat("A", 5000)} {
			bad.key = junk
			l.ticks(1)
			if l.s.in.Keys["nd_2"] == junk {
				t.Errorf("took %.20q for a key", junk)
			}
		}
		bad.key = own
		l.ticks(7)
		if p := l.path(nodes.ServerID, "nd_2"); p.State != Direct {
			t.Errorf("with its own key again: %+v", p)
		}
	})

	t.Run("another environment's address", func(t *testing.T) {
		at := bad.atts["att-w2"]
		was := at.Ipv4
		at.Ipv4 = a.Ipv4
		c := l.s.Network("nd_2", "nd_2", bad)
		got, err := c.ListAttachments(l.ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{}))
		must(t, err)
		if got.Msg.Attachments[0].Ipv4 != "" {
			t.Error("the router would send requests for web to api's address")
		}
		at.Ipv4 = was
		bad.nets["env_b"].Ipv4Cidr = netip.MustParsePrefix(a.Ipv4 + "/24").Masked().String() // and the whole range
		l.ticks(8)
		if !l.arrives(nodes.ServerID, l.s.Address(nodes.ServerID).String(), "nd_1", a.Ipv4) {
			t.Error("the range went to the node that claimed it")
		}
	})

	t.Run("names and environments it does not run", func(t *testing.T) {
		bad.nets["env_a"] = &networkv1.Network{Ipv4Cidr: "10.89.77.0/24", Spec: &networkv1.NetworkSpec{Id: "env_a", EnvironmentId: "env_a"}}
		bad.atts["fake"] = &networkv1.Attachment{Id: "fake", NetworkId: "env_a", WorkloadId: "w9", Aliases: []string{"api", "db"}, Ipv4: "10.89.77.10"}
		bad.atts["att-w2"].Aliases = []string{"db"}
		l.ticks(8)
		if got := aliasesOf(good.names, "env_a"); len(got) != 0 {
			t.Errorf("nd_1's resolver answers %v from the other node", got)
		}
		if slices.ContainsFunc(bad.req.Networks, func(m *networkv1.MeshNetwork) bool { return m.NetworkId == "env_a" }) || l.arrives("nd_2", "10.89.77.10", "nd_1", a.Ipv4) {
			t.Error("it got into an environment it does not run")
		}
	})

	t.Run("an environment that ran there once", func(t *testing.T) {
		x := l.run("nd_2", "env_a", "w8", "once")
		l.ticks(2)
		if !l.arrives("nd_2", x.Ipv4, "nd_1", a.Ipv4) || !slices.Contains(aliasesOf(good.names, "env_a"), "once") {
			t.Fatal("while it runs there it has to be in")
		}
		bad.clings = true
		_, err := l.s.Network("nd_2", "nd_2", bad).Detach(l.ctx, connect.NewRequest(&networkv1.DetachRequest{AttachmentId: x.Id}))
		if err == nil {
			t.Fatal("the node refused, and nobody is told")
		}
		l.ticks(8)
		if l.arrives("nd_2", x.Ipv4, "nd_1", a.Ipv4) || slices.Contains(aliasesOf(good.names, "env_a"), "once") {
			t.Error("its last workload is gone, and it is still in the environment")
		}
		if slices.ContainsFunc(bad.req.Networks, func(m *networkv1.MeshNetwork) bool { return m.NetworkId == "env_a" }) || len(aliasesOf(bad.names, "env_a")) != 0 {
			t.Error("it is still told who is in it")
		}
		bad.clings = false
		x = l.run("nd_2", "env_a", "w8", "once") // the next start finds it as it was, at once
		if !l.arrives("nd_2", x.Ipv4, "nd_1", a.Ipv4) {
			t.Error("it runs there again, and is not let in")
		}
	})

	t.Run("something new about itself every time", func(t *testing.T) {
		l.add("nd_3")
		l.ticks(8)
		n := uint32(0)
		bad.change = func(st *networkv1.MeshStatus) { n++; st.ListenPort, st.Ipv6Forwarding = 40000+n, n%2 == 0 }
		l.ticks(8)
		gen := good.req.Generation
		moved := 0
		for range 12 { // a minute
			l.ticks(1)
			if good.req.Generation != gen {
				gen, moved = good.req.Generation, moved+1
			}
		}
		if moved > 3 {
			t.Errorf("another node was told %d times in a minute", moved)
		}
		if p, err := l.s.Prefer(l.ctx, "nd_1", "nd_3", true); err != nil || p.State != Relayed {
			t.Errorf("it holds up a change between two others: %+v, %v", p, err)
		}
		bad.change = nil
	})

	t.Run("where it can be reached", func(t *testing.T) {
		bad.at.Addresses = []string{"127.0.0.1", "169.254.169.254", "100.100.100.200", "224.0.0.1", "0.0.0.0", "10.89.1.1", "not an address", "10.1.1.1"}
		for i := range 100 {
			bad.at.Addresses = append(bad.at.Addresses, netip.AddrFrom4([4]byte{203, 0, 113, byte(i)}).String())
		}
		l.ticks(14)
		for _, p := range good.req.Peers {
			if p.NodeId == "nd_2" {
				if len(p.Endpoints) > maxEndpoints || !slices.Contains(p.Endpoints, "203.0.113.1:51871") {
					t.Errorf("endpoints: %v", p.Endpoints)
				}
				for _, no := range []string{"127.", "169.254.", "100.100.", "224.", "0.0.0.0", "10.89."} {
					if slices.ContainsFunc(p.Endpoints, func(e string) bool { return strings.HasPrefix(e, no) }) {
						t.Errorf("nodes would send packets to %s: %v", no, p.Endpoints)
					}
				}
			}
		}
	})

	t.Run("networks that shut everybody out", func(t *testing.T) {
		bad.host = []string{"0.0.0.0/1", "10.0.0.0/8", "128.0.0.0/1"}
		l.ticks(1)
		l.run("nd_1", "env_new", "w5")
		l.run(nodes.ServerID, "env_new2", "w6")
		r, err := l.s.Renumber(l.ctx)
		if err != nil {
			t.Fatalf("nobody can be renumbered any more: %v", err)
		}
		for _, m := range r.Moves {
			if m.Node != "nd_2" {
				t.Errorf("it made another machine's environment move: %+v", m)
			}
		}
		l.ticks(2)
		if p := l.path(nodes.ServerID, "nd_1"); p.State != Direct {
			t.Errorf("another node suffered: %+v", p)
		}
		bad.host = nil
		l.ticks(3)
	})

	t.Run("a generation nothing is newer than", func(t *testing.T) {
		bad.change = func(st *networkv1.MeshStatus) { st.Generation = 1<<64 - 1 }
		l.ticks(2)
		bad.change = nil
		l.ticks(2)
		if m := l.s.live["nd_2"]; m.gen > uint64(l.now.UnixMilli())+100 { //nolint:gosec // test
			t.Errorf("its number was taken: %d", m.gen)
		}
		if p := l.path(nodes.ServerID, "nd_1"); p.State != Direct {
			t.Errorf("another node suffered: %+v", p)
		}
	})
}

// A machine that takes every call and answers none is waited for once, not at every step.
func TestHangingNodeHoldsNobodyUp(t *testing.T) {
	l := newLab(t)
	n1, n2 := l.add("nd_1"), l.add("nd_2")
	l.ticks(2)
	l.set("mesh.answer.timeout", 400)
	hang := func(on bool) { l.mu.Lock(); n2.hangs = on; l.mu.Unlock() }
	hang(true)
	l.ticks(1)
	began := time.Now()
	for _, env := range []string{"env_a", "env_b", "env_c", "env_d"} {
		l.run("nd_1", env, "w-"+env)
	}
	l.ticks(10)
	if d := time.Since(began); d > time.Second {
		t.Errorf("14 steps took %s", d)
	}
	if p := l.path(nodes.ServerID, "nd_1"); p.State != Direct || !n1.req.Enabled {
		t.Errorf("the other node: %+v", p)
	}
	hang(false)
	for end := time.Now().Add(10 * time.Second); l.path(nodes.ServerID, "nd_2").State != Direct; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("it answers again, and is not heard: %+v", l.path(nodes.ServerID, "nd_2"))
		}
		l.ticks(1)
	}
}

// A server that restarts changes no path, also not of a node that is away just then:
// told to one end alone, packets would be refused at the other.
func TestRestartChangesNoPath(t *testing.T) {
	l := newLab(t)
	n1, n2 := l.add("nd_1"), l.add("nd_2")
	l.ticks(2)
	a, b := l.run("nd_1", "env_a", "w1", "api"), l.run("nd_2", "env_a", "w2", "web")
	l.ticks(3)
	if p := l.path("nd_1", "nd_2"); p.State != Direct {
		t.Fatalf("before: %+v", p)
	}
	n2.off = true
	l.open()
	// Nobody can tell yet, and then nd_2's agent is away: that closes no port that works.
	for _, when := range []string{"right after the restart", "while its agent is away"} {
		if err := l.s.Dead("nd_2"); err != nil || l.s.Reaches("nd_2") == nil || l.s.Where("nd_2", "w2") != b.Ipv4 {
			t.Fatalf("%s: dead %v, at %q", when, err, l.s.Where("nd_2", "w2"))
		}
		if l.s.Where("nd_1", "w2") != "" {
			t.Fatal("a node answers for what another one runs")
		}
		l.ticks(3)
	}
	if !l.arrives("nd_1", a.Ipv4, "nd_2", b.Ipv4) || !l.arrives("nd_2", b.Ipv4, "nd_1", a.Ipv4) {
		t.Fatal("the restart broke a path that worked")
	}
	if got := aliasesOf(n1.names, "env_a"); !slices.Equal(got, []string{"web"}) {
		t.Fatalf("names on nd_1 after the restart: %v", got)
	}
	if p := l.path("nd_1", "nd_2"); p.State != Unknown {
		t.Errorf("a node that is away: %+v", p)
	}
	// The server's component does not answer: nothing is known, so nothing is said.
	server := l.boxes[nodes.ServerID]
	server.off = true
	n2.off = false
	names, req := n1.names, n1.req
	l.open()
	l.ticks(3)
	if n1.names != names || n1.req != req {
		t.Error("without the server's own networks the nodes were told something")
	}
	server.off = false
	l.ticks(3)
	if p := l.path("nd_1", "nd_2"); p.State != Direct {
		t.Errorf("all back: %+v", p)
	}
}

// One end takes the change to the relay and the other does not: it is taken back.
func TestHalfToldPathIsPutBack(t *testing.T) {
	l := newLab(t)
	_, n2 := l.add("nd_1"), l.add("nd_2")
	l.ticks(2)
	a, b := l.run("nd_1", "env_a", "w1"), l.run("nd_2", "env_a", "w2")
	l.ticks(3)
	n2.fails = true
	if _, err := l.s.Prefer(l.ctx, "nd_1", "nd_2", true); err != nil {
		t.Fatal(err)
	}
	if !l.arrives("nd_1", a.Ipv4, "nd_2", b.Ipv4) {
		t.Fatal("one end relays, the other does not")
	}
	n2.fails = false
	l.ticks(3)
	if p := l.path("nd_1", "nd_2"); p.State != Relayed || !l.arrives("nd_1", a.Ipv4, "nd_2", b.Ipv4) {
		t.Fatalf("both took it: %+v", p)
	}
}

// Two machines in one network that both connect over Tailscale (D463) try each other there first: over the tailnet
// it would be WireGuard inside WireGuard.
func TestSameNetworkBeforeTailscale(t *testing.T) {
	l := newLab(t)
	at := map[string]string{"nd_1": "21", "nd_2": "22", "nd_3": "23"}
	for _, id := range []string{"nd_1", "nd_2", "nd_3"} {
		b := l.add(id)
		b.at.Address, b.at.Via = "100.64.0."+at[id], "tailscale"
		b.at.Addresses, b.host = []string{b.at.Address, "fd7a:115c:a1e0::" + at[id]}, []string{b.at.Address + "/32"}
		if id != "nd_3" { // that one is elsewhere
			b.at.Addresses, b.host = append(b.at.Addresses, "192.168.1."+at[id]), append(b.host, "192.168.1.0/24")
		}
	}
	l.ticks(3)
	for id, want := range map[string][]string{
		"nd_1": {"192.168.1.22:51871", "100.64.0.22:51871"},
		"nd_3": {"100.64.0.22:51871", "192.168.1.22:51871"},
	} {
		i := slices.IndexFunc(l.boxes[id].req.GetPeers(), func(p *networkv1.MeshPeer) bool { return p.NodeId == "nd_2" })
		if i < 0 {
			t.Fatalf("%s was not told about nd_2", id)
		}
		if got := l.boxes[id].req.Peers[i].Endpoints; !slices.Equal(got, want) {
			t.Errorf("%s finds nd_2 at %v, want %v", id, got, want)
		}
	}
}

// Names follow what runs, from this server's own list.
func TestNamesFollowWork(t *testing.T) {
	l := newLab(t)
	n1, n2 := l.add("nd_1"), l.add("nd_2")
	l.ticks(2)
	l.run("nd_1", "env_a", "w1", "api", "1.api")
	l.run("nd_2", "env_a", "w2", "api", "2.api")
	l.run("nd_2", "env_a", "w4") // nobody's name; it keeps nd_2 in the environment
	l.run(nodes.ServerID, "env_a", "w3", "db")
	l.ticks(1)
	if got := aliasesOf(n1.names, "env_a"); !slices.Equal(got, []string{"2.api", "api", "db"}) {
		t.Fatalf("names on nd_1: %v", got)
	}
	gen := n1.names.Generation
	l.ticks(8)
	if n1.names.Generation != gen {
		t.Error("the same names were sent again")
	}
	c := l.s.Network("nd_2", "nd_2", n2)
	_, err := c.Detach(l.ctx, connect.NewRequest(&networkv1.DetachRequest{AttachmentId: "att-w2"}))
	must(t, err)
	l.ticks(1)
	if got := aliasesOf(n1.names, "env_a"); !slices.Equal(got, []string{"db"}) {
		t.Fatalf("after nd_2's replica stopped: %v", got)
	}
	// Gone without a word: the machine was switched off and lost it.
	delete(l.boxes["nd_1"].atts, "att-w1")
	l.ticks(8)
	if got := aliasesOf(n2.names, "env_a"); !slices.Equal(got, []string{"db"}) {
		t.Fatalf("after nd_1 lost its replica: %v", got)
	}
	if l.s.Where("nd_1", "w1") != "" {
		t.Error("the router still sends requests to it")
	}
}

// Renumber moves what has to move, with the next deployment and not before.
func TestRenumber(t *testing.T) {
	l := newLab(t)
	server := l.boxes[nodes.ServerID]
	l.add("nd_1")
	l.set("network.ipv6", true)
	l.boxes["nd_1"].v6, server.v6 = true, true
	l.ticks(2)
	a, b := l.run(nodes.ServerID, "env_a", "w1"), l.run("nd_1", "env_a", "w2")
	six, was := l.s.in.Own6, server.nets["env_a"].Ipv4Cidr
	if !strings.HasPrefix(server.nets["env_a"].Ipv6Cidr, strings.TrimSuffix(six.String(), "::/48")) || !six.Addr().IsPrivate() {
		t.Fatalf("IPv6 range %s is not in %s", server.nets["env_a"].Ipv6Cidr, six)
	}
	l.set("network.ipv4_pool", "10.200.0.0/16")
	r, err := l.s.Renumber(l.ctx)
	must(t, err)
	l.ticks(8)
	if len(r.Moves) != 2 || r.IPv6 == six.String() || server.nets["env_a"].Ipv4Cidr != was {
		t.Fatalf("renumber: %+v, the server has %s", r, server.nets["env_a"].Ipv4Cidr)
	}
	if !l.arrives("nd_1", b.Ipv4, nodes.ServerID, a.Ipv4) {
		t.Error("the old ranges no longer work before anything moved")
	}
	c := l.run(nodes.ServerID, "env_a", "w3")
	if !strings.HasPrefix(c.Ipv4, "10.200.") {
		t.Fatalf("the next deployment got %s", c.Ipv4)
	}
	l.ticks(1)
	if o := l.s.Overview(""); len(o.Moves) != 1 || o.Moves[0].Node != "nd_1" {
		t.Errorf("still to move: %+v", o.Moves)
	}
	delete(server.atts, "att-w1")
	l.ticks(8)
	if x := l.s.shares["server/env_a"]; len(x.Old) != 0 {
		t.Errorf("the old range is kept without anybody in it: %v", x.Old)
	}
}

// 16, the server's half: without IPv6 no range of it is given, and nothing asks for one.
func TestIpv6OffByDefault(t *testing.T) {
	l := newLab(t)
	l.add("nd_1")
	l.ticks(2)
	l.run("nd_1", "env_a", "w1")
	if s := l.boxes["nd_1"].nets["env_a"].Spec; s.Ipv6 || s.Ipv6Cidr != "" {
		t.Fatalf("IPv6 without network.ipv6: %v", s)
	}
	// On, and one machine cannot carry it: IPv4 alone goes between them.
	l.set("network.ipv6", true)
	l.run("nd_1", "env_a", "w1")
	l.run(nodes.ServerID, "env_a", "w2")
	l.ticks(2)
	for _, p := range l.boxes[nodes.ServerID].req.Peers {
		if slices.ContainsFunc(p.Allowed, func(s string) bool { return strings.Contains(s, ":") }) {
			t.Errorf("IPv6 is routed over a machine that does not forward it: %v", p.Allowed)
		}
	}
}

func TestParsePools(t *testing.T) {
	for in, ok := range map[string]bool{"10.89.0.0/16": true, "10.89.0.0/16, 172.20.0.0/14": true, "100.64.0.0/10": true, "": false, "10.89.1.0/16": false,
		"8.8.0.0/16": false, "10.0.0.0/8,10.1.0.0/16": false, "fd00::/48": false, "10.89.0.0/24": false, "10.0.0.0/7": false} {
		if _, err := parsePools(in); (err == nil) != ok {
			t.Errorf("%q: %v", in, err)
		}
	}
	if s := suggest([]netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, nil); s != "172.18.0.0/16" {
		t.Errorf("with 10.0.0.0/8 in use it suggests %s", s)
	}
}
