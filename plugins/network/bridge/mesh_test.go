package bridge

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/net/dns/dnsmessage"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/plugins/network/internal/mesh"
)

// memMesh is the in-memory host's side of the network between nodes. The
// packets themselves are tested on real kernels: core/mesh's root tests.
type memMesh struct {
	gws      map[netip.Prefix]string // gateway → its bridge
	last     workloadSpec
	mesh     *meshSpec
	meshErr  error
	taken    map[uint32]bool   // UDP ports another program holds
	peers    map[string]wgPeer // by key, what the kernel would say
	tried    []string          // endpoints set while a peer was silent
	again    []string          // node ids of peers that were started over
	arrived  map[netip.Addr]bool
	muted    [][]uint16 // every change of what is muted
	rtt      map[netip.Addr]time.Duration
	lost     func(e echo, endpoint string) bool // nil: every echo with an rtt comes back
	narrow   int                                // the MTU of the link below
	flushed  bool                               // somebody removed the firewall rules
	ruleErr  error                              // and they do not load
	noIPv6   bool
	firewall networkv1.HostFirewall
}

func (m *memDP) dropAddress(_ context.Context, _ string, gw netip.Prefix) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.gws, gw)
	return nil
}
func (m *memDP) ensureMesh(_ context.Context, s meshSpec) (uint32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.meshErr != nil {
		return 0, m.meshErr
	}
	port := s.Port
	for m.taken[port] {
		port++
	}
	m.links[s.Dev], m.mesh = true, &s
	for _, p := range s.Peers {
		h := m.peers[p.PublicKey]
		if h.Endpoint == "" {
			h.Endpoint = append(slices.Clone(p.Endpoints), p.Carrier)[0]
		}
		h.Allowed = p.Allowed
		m.peers[p.PublicKey] = h
	}
	return port, nil
}
func (m *memDP) meshPeers(ctx context.Context, dev string) (map[string]wgPeer, error) {
	if ctx.Err() != nil { // as wg and nft, which do not start then
		return nil, ctx.Err()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.links[dev] {
		return nil, errors.New("no device")
	}
	out := map[string]wgPeer{}
	for k, v := range m.peers {
		out[k] = v
	}
	return out, nil
}
func (m *memDP) meshEndpoint(ctx context.Context, _, key, endpoint string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.peers[key]
	p.Endpoint = endpoint
	m.peers[key] = p
	m.tried = append(m.tried, endpoint)
	return nil
}
func (m *memDP) meshRestart(_ context.Context, _ string, _ uint32, p *networkv1.MeshPeer, endpoint string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.peers[p.PublicKey] = wgPeer{Endpoint: endpoint, Allowed: p.Allowed}
	m.again = append(m.again, p.NodeId)
	return nil
}
func (m *memDP) setMTU(_ context.Context, _ string, mtu int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mesh.MTU = mtu
	return nil
}
func (m *memDP) linkMTU(context.Context, netip.Addr) int                  { return m.narrow }
func (m *memDP) meshArrivals(context.Context, string) map[netip.Addr]bool { return m.arrived }
func (m *memDP) meshRefused(context.Context, string) (uint64, bool)       { return 3, !m.flushed }
func (m *memDP) hasIPv6() bool                                            { return !m.noIPv6 }
func (m *memDP) forwards6() bool                                          { return !m.noIPv6 }
func (m *memDP) hostFirewall() networkv1.HostFirewall                     { return m.firewall }
func (m *memDP) ping(_ context.Context, _ netip.Addr, to []echo, _ time.Duration) []time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]time.Duration, len(to))
	for i, e := range to {
		at := ""
		for _, p := range m.peers {
			if slices.Contains(p.Allowed, e.to.String()+"/32") {
				at = p.Endpoint
			}
		}
		if m.lost == nil || !m.lost(e, at) {
			out[i] = m.rtt[e.to]
		}
	}
	return out
}
func (m *memDP) meshMute(ctx context.Context, _ string, ports []uint16, _ time.Duration) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.muted = append(m.muted, ports)
	return nil
}

// hear makes the kernel say something arrived from the peer with this key.
func (m *memDP) hear(b byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.peers[wgTestKey(b)]
	p.Rx, p.Handshake = p.Rx+100, time.Now().Unix()
	m.peers[wgTestKey(b)] = p
}

func meshPeerOf(id string, key byte, addr string, allowed ...string) *networkv1.MeshPeer {
	return &networkv1.MeshPeer{NodeId: id, PublicKey: wgTestKey(key), Address: addr,
		Endpoints: []string{fmt.Sprintf("203.0.113.%d:51871", key), fmt.Sprintf("192.168.7.%d:51871", key)}, Allowed: append(allowed, addr+"/32")}
}

func meshReq(gen uint64, peers []*networkv1.MeshPeer, nets ...*networkv1.MeshNetwork) *networkv1.SetMeshRequest {
	return &networkv1.SetMeshRequest{Generation: gen, Enabled: true, Address: "10.89.255.2/24", ListenPort: 51871, Mtu: 1420, KeepaliveSeconds: 25,
		DeadAfterSeconds: 180, EndpointTrySeconds: 1, CheckSeconds: 3600, Peers: peers, Networks: nets, RouterAddress: "10.89.255.1", ServicePort: 5100}
}

func setMesh(t *testing.T, n *network, r *networkv1.SetMeshRequest) *networkv1.MeshStatus {
	t.Helper()
	res, err := n.SetMesh(context.Background(), connect.NewRequest(r))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg.Status
}

func setNames(t *testing.T, n *network, gen uint64, w ...*networkv1.RemoteWorkload) {
	t.Helper()
	if _, err := n.SetRemoteNames(context.Background(), connect.NewRequest(&networkv1.SetRemoteNamesRequest{Generation: gen, TtlSeconds: 2, Workloads: w})); err != nil {
		t.Fatal(err)
	}
}

// ask resolves name in a network and returns the A records and the response code.
func ask(t *testing.T, n *network, id, name string) ([]string, dnsmessage.RCode, uint32) {
	t.Helper()
	m := query(t, n.nets[id].resolvers[0].addr(), name+".internal.", dnsmessage.TypeA)
	var out []string
	var ttl uint32
	for _, a := range m.Answers {
		if r, ok := a.Body.(*dnsmessage.AResource); ok {
			out, ttl = append(out, netip.AddrFrom4(r.A).String()), a.Header.TTL
		}
	}
	slices.Sort(out)
	return out, m.RCode, ttl
}

// Edge case 9: a node that restarts while the server is away joins the others
// and answers names by itself, and leaves out the workloads of a node that died.
func TestNamesWithoutServer(t *testing.T) {
	mem, dir := newMem(), t.TempDir()
	n := stateNet(t, mem, dir)
	ensureEnv(t, n, "env-a")
	setMesh(t, n, meshReq(1, []*networkv1.MeshPeer{meshPeerOf("one", 1, "10.89.255.1", "10.89.40.0/24"), meshPeerOf("three", 3, "10.89.255.3", "10.89.60.0/24")},
		&networkv1.MeshNetwork{NetworkId: "env-a", Remote: []string{"10.89.40.0/24", "10.89.60.0/24"}}))
	setNames(t, n, 1, &networkv1.RemoteWorkload{NetworkId: "env-a", NodeId: "one", Aliases: []string{"api"}, Ipv4: "10.89.40.2"},
		&networkv1.RemoteWorkload{NetworkId: "env-a", NodeId: "three", Aliases: []string{"api"}, Ipv4: "10.89.60.2"})
	n.close()

	n = stateNet(t, mem, dir) // nobody calls anything
	if mem.mesh == nil || !mem.links["kild-t-m0"] {
		t.Fatal("the interface did not come back on its own")
	}
	if got, code, _ := ask(t, n, "env-a", "api"); len(got) != 0 || code != dnsmessage.RCodeNameError {
		t.Errorf("before either node was heard: %v %v, want no such name", got, code)
	}
	mem.hear(1)
	mem.hear(3)
	n.lookAtPeers(context.Background(), nil)
	if got, _, ttl := ask(t, n, "env-a", "api"); !slices.Equal(got, []string{"10.89.40.2", "10.89.60.2"}) || ttl != 2 {
		t.Errorf("both heard: %v with TTL %d, want both addresses for 2 s", got, ttl)
	}
	n.mu.Lock()
	n.mesh.live["three"].seen = time.Now().Add(-4 * time.Minute)
	n.mu.Unlock()
	if got, _, _ := ask(t, n, "env-a", "api"); !slices.Equal(got, []string{"10.89.40.2"}) {
		t.Errorf("node three silent for 4 minutes: %v, want only node one's", got)
	}
	ensureEnv(t, n, "env-b")
	if got, code, _ := ask(t, n, "env-b", "api"); len(got) != 0 || code != dnsmessage.RCodeNameError {
		t.Errorf("another environment sees the name: %v", got)
	}
	res, err := n.Attach(context.Background(), connect.NewRequest(&networkv1.AttachRequest{NetworkId: "env-a", WorkloadId: "w", Aliases: []string{"api"}}))
	if err != nil {
		t.Fatal(err)
	}
	if got, _, _ := ask(t, n, "env-a", "api"); !slices.Equal(got, slices.Sorted(slices.Values([]string{"10.89.40.2", res.Msg.Attachment.Ipv4}))) {
		t.Errorf("a replica here and one there: %v", got)
	}
}

// A node reached through the relay is gone when the relay is, or when it stops answering through it.
func TestRelayedNodeReachable(t *testing.T) {
	n := testNet(t, newMem(), nil)
	setMesh(t, n, meshReq(1, []*networkv1.MeshPeer{
		meshPeerOf("one", 1, "10.89.255.1", "10.89.255.3/32", "10.89.60.0/24"), // the relay carries node three
		{NodeId: "three", PublicKey: wgTestKey(3), Address: "10.89.255.3"}}))
	now := time.Now()
	n.mu.Lock()
	defer n.mu.Unlock()
	m := &n.mesh
	for _, c := range []struct {
		name        string
		relay, pong time.Duration // ago; 0: never
		want        bool
	}{
		{"nothing heard", 0, 0, false},
		{"the relay is there, node three never answered a ping", time.Second, 0, true},
		{"both", time.Second, time.Second, true},
		{"node three stopped answering", time.Second, time.Hour, false},
		{"the relay is gone", time.Hour, time.Second, false},
	} {
		m.live["one"].seen, m.live["three"].pong = time.Time{}, time.Time{}
		if c.relay > 0 {
			m.live["one"].seen = now.Add(-c.relay)
		}
		if c.pong > 0 {
			m.live["three"].pong = now.Add(-c.pong)
		}
		if got := m.reachable("three", now); got != c.want {
			t.Errorf("%s: reachable = %v", c.name, got)
		}
	}
}

// Edge case 10: names that arrive late do not replace newer ones.
func TestNamesGeneration(t *testing.T) {
	mem := newMem()
	n := testNet(t, mem, nil)
	ensureEnv(t, n, "env-a")
	setMesh(t, n, meshReq(1, []*networkv1.MeshPeer{meshPeerOf("one", 1, "10.89.255.1", "10.89.40.0/24")}))
	mem.hear(1)
	n.lookAtPeers(context.Background(), nil)
	w := func(ip string) *networkv1.RemoteWorkload {
		return &networkv1.RemoteWorkload{NetworkId: "env-a", NodeId: "one", Aliases: []string{"api"}, Ipv4: ip}
	}
	setNames(t, n, 7, w("10.89.40.7"))
	setNames(t, n, 6, w("10.89.40.6"))
	if got, _, _ := ask(t, n, "env-a", "api"); !slices.Equal(got, []string{"10.89.40.7"}) {
		t.Errorf("after 7 then 6: %v, want the names of 7", got)
	}
	setNames(t, n, 8)
	if got, code, _ := ask(t, n, "env-a", "api"); len(got) != 0 || code != dnsmessage.RCodeNameError {
		t.Errorf("after an empty 8: %v %v", got, code)
	}
}

// Edge cases 6, 7 and 11 in the rules: what may pass, in both directions, and
// nothing else. The packets are sent in core/mesh's root tests.
func TestMeshRules(t *testing.T) {
	mem := newMem()
	n := testNet(t, mem, nil)
	ensureEnv(t, n, "env-a") // kild-t-b0, 10.89.0.0/24
	ensureEnv(t, n, "env-b") // kild-t-b1, 10.89.1.0/24
	setMesh(t, n, meshReq(1, []*networkv1.MeshPeer{meshPeerOf("one", 1, "10.89.255.1", "10.89.40.0/24", "10.89.41.0/24", "10.89.42.0/24")},
		&networkv1.MeshNetwork{NetworkId: "env-a", Remote: []string{"10.89.40.0/24"}},
		&networkv1.MeshNetwork{NetworkId: "env-b", Remote: []string{"10.89.41.0/24"}, ReachableFrom: []string{"env-c"}},
		&networkv1.MeshNetwork{NetworkId: "env-c", Remote: []string{"10.89.42.0/24"}}))
	s := mem.script
	for _, want := range []string{
		`ms_fwd oifname "kild-t-b0" ip saddr { 10.89.40.0/24 } ip daddr { 10.89.0.0/24 } return`,
		`ms_out iifname "kild-t-b0" ip saddr { 10.89.0.0/24 } ip daddr { 10.89.40.0/24 } return`,
		`ms_fwd oifname "kild-t-b1" ip saddr { 10.89.42.0/24 } ip daddr { 10.89.1.0/24 } return`,
		`ms_out iifname "kild-t-b1" ip saddr { 10.89.1.0/24 } ip daddr { 10.89.42.0/24 } ct state established,related return`,
		`ms_fwd oifname "kild-t-b*" ip saddr 10.89.255.1 ip daddr { 10.89.0.0/24, 10.89.1.0/24 } return`,
		`ms_fwd counter name "ms_refused" drop`,
		`ms_host ip saddr 10.89.255.0/24 ip daddr 10.89.255.2 tcp dport 5100 accept`,
		`ms_host counter name "ms_refused" drop`,
		`input ip daddr 10.89.255.2 iifname != "kild-t-m0" iifname != "lo" counter name "ms_refused" drop`,
		`wl_out oifname "kild-t-m0" goto ms_out`,
		`input iifname "kild-t-m0" jump ms_host`,
		`forward iifname "kild-t-m0" jump ms_fwd`,
		`tcp option maxseg size set rt mtu`,
		`oifname != "kild-t-b*" oifname != "kild-t-m0" masquerade`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("rules lack %q", want)
		}
	}
	for _, line := range strings.Split(s, "\n") {
		if !strings.Contains(line, " ms_fwd ") && !strings.Contains(line, " ms_out ") {
			continue
		}
		if strings.Contains(line, "b0") && (strings.Contains(line, "10.89.41.0") || strings.Contains(line, "10.89.42.0")) {
			t.Errorf("env-a's bridge and another environment's range in one rule: %s", line)
		}
		if strings.Contains(line, `oifname "kild-t-m0"`) {
			t.Errorf("a node that is not the server passes packets on: %s", line)
		}
	}
	// The mesh's checks come before the general ones.
	if a, b := strings.Index(s, `iifname "kild-t-m0" jump ms_fwd`), strings.Index(s, `oifname "kild-t-b*" jump wl_in`); a < 0 || a > b {
		t.Error("ms_fwd is not checked before the bridges' own rules")
	}
}

// Another node's router opens connections to the environments it serves, here and, through the relay, elsewhere (D356).
func TestMeshRouterRules(t *testing.T) {
	mem := newMem()
	n := testNet(t, mem, nil)
	ensureEnv(t, n, "env-a") // kild-t-b0, 10.89.0.0/24
	ensureEnv(t, n, "env-b") // kild-t-b1, 10.89.1.0/24
	r := meshReq(1, []*networkv1.MeshPeer{meshPeerOf("two", 2, "10.89.255.3"), meshPeerOf("three", 3, "10.89.255.4", "10.89.41.0/24")},
		&networkv1.MeshNetwork{NetworkId: "env-a", Remote: []string{"10.89.41.0/24"}}, &networkv1.MeshNetwork{NetworkId: "env-b"})
	r.Routers = []*networkv1.MeshRouter{{Address: "10.89.255.3", Networks: []string{"env-a"}}}
	in, back := `ms_fwd oifname "kild-t-b0" ip saddr { 10.89.255.3 } ip daddr { 10.89.0.0/24 } return`, `ms_out iifname "kild-t-b0" ip saddr { 10.89.0.0/24 } ip daddr { 10.89.255.3 } ct state established,related return`
	over, home := `ms_fwd oifname "kild-t-m0" ip saddr { 10.89.255.3 } ip daddr { 10.89.41.0/24 } return`, `ms_fwd oifname "kild-t-m0" ip saddr { 10.89.41.0/24 } ip daddr { 10.89.255.3 } ct state established,related return`
	setMesh(t, n, r)
	for want, there := range map[string]bool{in: true, back: true, over: false, home: false} {
		if strings.Contains(mem.script, want) != there {
			t.Errorf("on a node, a rule %q: %v", want, !there)
		}
	}
	r = clone(r)
	r.Generation, r.RouterAddress = 2, ""
	setMesh(t, n, r)
	for _, want := range []string{in, back, over, home} {
		if !strings.Contains(mem.script, want) {
			t.Errorf("on the relay the rules lack %q", want)
		}
	}
	for _, line := range strings.Split(mem.script, "\n") {
		if strings.Contains(line, "10.89.255.3 }") && (strings.Contains(line, "b1") || strings.Contains(line, "10.89.1.0")) {
			t.Errorf("the router reaches an environment it does not serve: %s", line)
		}
	}
	r = clone(r)
	r.Generation, r.Routers[0].Networks = 3, []string{"env-z"}
	if _, err := n.SetMesh(context.Background(), connect.NewRequest(r)); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("a router for a network that is not listed: %v", err)
	}
}

// Workloads on other nodes reach their environment's node services here, and a
// kild connect peer reaches them, with this node's address (D356).
func TestMeshServicesAndConnect(t *testing.T) {
	in := ruleInput{Table: "t", BridgeGlob: "kild-t-b*", SetSize: 1024, CIDRs4: []string{"10.89.0.0/24", "10.89.1.0/24"},
		Nets:    []ruleNet{{Bridge: "kild-t-b0", GW4: "10.89.0.1", Services: [][2]uint32{{6379, 7691}}}, {Bridge: "kild-t-b1", GW4: "10.89.1.1", Services: [][2]uint32{{80, 7692}}}},
		Connect: []ruleConnect{{Dev: "kild-t-c0", Bridge: "kild-t-b0", Pool: "10.249.3.0/24", GW4: "10.89.0.1"}, {Dev: "kild-t-c1", Bridge: "kild-t-b1", Pool: "10.249.4.0/24", GW4: "10.89.1.1"}}}
	alone := render(in)
	in.Mesh = &ruleMesh{Dev: "kild-t-m0", Addr: "10.89.255.1", Nodes: "10.89.255.0/24", Port: 51871, ServicePort: 5100,
		Nets: []ruleMeshNet{{ID: "env-a", Bridge: "kild-t-b0", Local: []string{"10.89.0.0/24"}, Remote: []string{"10.89.41.0/24"}}, {ID: "env-b", Bridge: "kild-t-b1", Local: []string{"10.89.1.0/24"}}}}
	s := render(in)
	for _, want := range []string{
		`eg_pre iifname "kild-t-m0" ip saddr { 10.89.41.0/24 } ip daddr 10.89.0.1 tcp dport 6379 dnat ip to 10.89.0.1:7691`,
		`ms_host ip saddr { 10.89.41.0/24 } ip daddr 10.89.0.1 tcp dport 7691 accept`,
		`cn_out iifname "kild-t-c0" oifname "kild-t-m0" ip saddr 10.249.3.0/24 ip daddr { 10.89.41.0/24 } return`,
		`forward iifname "kild-t-c0" oifname "kild-t-m0" ip saddr 10.249.3.0/24 ip daddr { 10.89.41.0/24 } accept`,
		`postrouting iifname "kild-t-c0" oifname "kild-t-m0" ip saddr 10.249.3.0/24 snat ip to 10.89.255.1`,
		`ms_fwd oifname "kild-t-c0" ip saddr { 10.89.41.0/24 } ip daddr 10.249.3.0/24 ct state established,related return`,
	} {
		i := strings.Index(s, want+"\n")
		if i < 0 {
			t.Errorf("rules lack %q", want)
			continue
		}
		if strings.Contains(alone, want) {
			t.Errorf("a machine alone has %q", want)
		}
		for _, end := range []string{`cn_out reject`, `ms_fwd counter name "ms_refused" drop`, `ms_host counter name "ms_refused" drop`, `forward oifname "kild-t-m0" iifname !=`} {
			if strings.HasPrefix(want, end[:strings.Index(end, " ")]+" ") && i > strings.Index(s, end) {
				t.Errorf("%q comes after %q", want, end)
			}
		}
	}
	for _, line := range strings.Split(s, "\n") { // env-b is on no other node
		if strings.Contains(line, "kild-t-m0") && (strings.Contains(line, "c1") || strings.Contains(line, "7692")) || strings.Contains(line, "10.89.41.0") && strings.Contains(line, "10.249.4.0") {
			t.Errorf("another environment gets a way: %s", line)
		}
	}
}

// The server's node passes packets on, only inside one environment.
func TestMeshRelayRules(t *testing.T) {
	mem := newMem()
	n := testNet(t, mem, nil)
	r := meshReq(1, []*networkv1.MeshPeer{meshPeerOf("two", 2, "10.89.255.3", "10.89.40.0/24"), meshPeerOf("three", 3, "10.89.255.4", "10.89.41.0/24", "10.89.50.0/24")},
		&networkv1.MeshNetwork{NetworkId: "env-a", Remote: []string{"10.89.40.0/24", "10.89.41.0/24"}},
		&networkv1.MeshNetwork{NetworkId: "env-b", Remote: []string{"10.89.50.0/24"}})
	r.RouterAddress = ""
	setMesh(t, n, r)
	if want := `ms_fwd oifname "kild-t-m0" ip saddr { 10.89.40.0/24, 10.89.41.0/24 } ip daddr { 10.89.40.0/24, 10.89.41.0/24 } return`; !strings.Contains(mem.script, want) {
		t.Errorf("rules lack %q", want)
	}
	for _, line := range strings.Split(mem.script, "\n") {
		if strings.Contains(line, "10.89.40.0") && strings.Contains(line, "10.89.50.0") && strings.HasSuffix(line, "return") {
			t.Errorf("two environments in one rule: %s", line)
		}
	}
}

// Edge case 12: a machine without WireGuard works alone, and says what is missing.
func TestNoWireguardModule(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		want networkv1.MeshProblem
	}{
		"no kernel module": {errors.New("`ip link add` failed: Unknown device type. run `modprobe wireguard`"), networkv1.MeshProblem_MESH_PROBLEM_NO_MODULE},
		"no wg command":    {errNoWG, networkv1.MeshProblem_MESH_PROBLEM_NO_TOOLS},
		"no port":          {fmt.Errorf("%w from 1 to 2", errMeshPort), networkv1.MeshProblem_MESH_PROBLEM_NO_PORT},
	} {
		mem := newMem()
		mem.meshErr = c.err
		n := testNet(t, mem, nil)
		ensureEnv(t, n, "env-a")
		st := setMesh(t, n, meshReq(1, []*networkv1.MeshPeer{meshPeerOf("one", 1, "10.89.255.1")}))
		if st.Problem != c.want || st.Message == "" || st.PublicKey == "" || st.ListenPort != 0 {
			t.Errorf("%s: %v", name, st)
		}
		if _, err := n.Attach(context.Background(), connect.NewRequest(&networkv1.AttachRequest{NetworkId: "env-a", WorkloadId: "w", Aliases: []string{"w"}})); err != nil {
			t.Errorf("%s: a container does not start any more: %v", name, err)
		}
		mem.meshErr = nil // installed now: the next look brings it up, without a new generation
		if st := setMesh(t, n, meshReq(1, nil)); st.Problem != 0 || st.ListenPort != 51871 {
			t.Errorf("%s, then fixed: %v", name, st)
		}
	}
}

// Edge case 13: another port is taken, reported, kept, and in the rules.
func TestPortTaken(t *testing.T) {
	mem, dir := newMem(), t.TempDir()
	mem.taken = map[uint32]bool{51871: true, 51872: true}
	n := stateNet(t, mem, dir)
	if st := setMesh(t, n, meshReq(1, nil)); st.ListenPort != 51873 || st.Problem != 0 {
		t.Fatalf("status %v, want port 51873", st)
	}
	if !strings.Contains(mem.script, "udp dport 51873") {
		t.Error("the rules still count arrivals on the taken port")
	}
	n.close()
	mem.taken = nil
	n = stateNet(t, mem, dir)
	if st := setMesh(t, n, meshReq(1, nil)); st.ListenPort != 51873 {
		t.Errorf("after a restart the others would have to learn port %d", st.ListenPort)
	}
	r := meshReq(2, nil)
	r.ListenPort = 40000
	if st := setMesh(t, n, r); st.ListenPort != 40000 {
		t.Errorf("a new setting is not taken: %v", st)
	}
}

// Both ends start at the same moment, again and again: each other's attempts
// arrive and no session comes of it. The end with the smaller key starts over,
// at the address the attempts come from, and only that end.
func TestHandshakesThatMeet(t *testing.T) {
	mem := newMem()
	n := testNet(t, mem, nil)
	low, high := meshPeerOf("low", 0xfb, "10.89.255.1"), meshPeerOf("high", 0xcf, "10.89.255.3") // "+/v7…" and "z8/P…"
	setMesh(t, n, meshReq(1, []*networkv1.MeshPeer{low, high}))
	attempts := func() { // both peers' packets arrive
		mem.mu.Lock()
		defer mem.mu.Unlock()
		for _, p := range []*networkv1.MeshPeer{low, high} {
			w := mem.peers[p.PublicKey]
			w.Rx, w.Endpoint = w.Rx+148, "198.51.100.9:40001"
			mem.peers[p.PublicKey] = w
		}
	}
	round := func() { n.lookAtPeers(context.Background(), []string{"low", "high"}) }
	round()
	if len(mem.again) != 0 {
		t.Fatalf("started over before anything arrived: %v", mem.again)
	}
	attempts()
	round()
	n.mu.Lock()
	own := mesh.PublicKey(n.mesh.key)
	n.mu.Unlock()
	var want []string
	for _, p := range []*networkv1.MeshPeer{low, high} {
		if own < p.PublicKey {
			want = append(want, p.NodeId)
		}
	}
	if !slices.Equal(mem.again, want) {
		t.Fatalf("started over %v, want %v", mem.again, want)
	}
	for _, id := range want {
		if w := mem.peers[map[string]*networkv1.MeshPeer{"low": low, "high": high}[id].PublicKey]; w.Endpoint != "198.51.100.9:40001" || w.Rx != 0 {
			t.Errorf("%s started over as %+v", id, w)
		}
	}
	attempts()
	round() // the other addresses keep their turn
	if !slices.Equal(mem.again, want) {
		t.Errorf("started over twice in a row: %v", mem.again)
	}
}

// Edge case 14: the kernel follows a peer that moves; only a silent one is given other addresses.
func TestRoamingEndpoint(t *testing.T) {
	mem := newMem()
	n := testNet(t, mem, nil)
	ctx := context.Background()
	peer := meshPeerOf("one", 1, "10.89.255.1")
	setMesh(t, n, meshReq(1, []*networkv1.MeshPeer{peer}))
	mem.hear(1)
	mem.mu.Lock()
	p := mem.peers[wgTestKey(1)]
	p.Endpoint = "198.51.100.9:40001" // it moved
	mem.peers[wgTestKey(1)] = p
	mem.mu.Unlock()
	n.lookAtPeers(ctx, []string{"one"})
	st := setMesh(t, n, meshReq(2, []*networkv1.MeshPeer{peer}))
	if len(mem.tried) != 0 || st.Peers[0].Endpoint != "198.51.100.9:40001" {
		t.Errorf("a peer that is heard was given another address: tried %v, now %s", mem.tried, st.Peers[0].Endpoint)
	}
	n.mu.Lock()
	n.mesh.live["one"].seen = time.Now().Add(-time.Hour)
	n.mu.Unlock()
	mem.mu.Lock()
	mem.arrived = map[netip.Addr]bool{netip.MustParseAddr("192.168.7.1"): true}
	mem.mu.Unlock()
	for range 3 {
		n.lookAtPeers(ctx, []string{"one"})
	}
	if want := []string{peer.Endpoints[1], peer.Endpoints[0], peer.Endpoints[1]}; !slices.Equal(mem.tried, want) {
		t.Errorf("silent: tried %v, want each address in turn %v", mem.tried, want)
	}
	if st := setMesh(t, n, meshReq(2, nil)); !st.Peers[0].Arriving || st.Peers[0].SilentMs < 3_500_000 {
		t.Errorf("its packets arrive and nothing is understood: %v", st.Peers[0])
	}
}

// Bytes without a handshake are attempts: nothing can be sent to that peer yet.
func TestAttemptsAreNotHeard(t *testing.T) {
	mem := newMem()
	n := testNet(t, mem, nil)
	req := meshReq(1, []*networkv1.MeshPeer{meshPeerOf("one", 1, "10.89.255.1")})
	setMesh(t, n, req)
	mem.mu.Lock()
	p := mem.peers[wgTestKey(1)]
	p.Rx += 148
	mem.peers[wgTestKey(1)] = p
	mem.mu.Unlock()
	n.lookAtPeers(context.Background(), nil)
	if st := setMesh(t, n, req); st.Peers[0].SilentMs >= 0 {
		t.Errorf("heard after an attempt: %v", st.Peers[0])
	}
	mem.hear(1)
	n.lookAtPeers(context.Background(), nil)
	if st := setMesh(t, n, req); st.Peers[0].SilentMs < 0 {
		t.Errorf("not heard after the handshake: %v", st.Peers[0])
	}
}

// Edge case 16: a machine without IPv6 leaves the range out and fails nothing.
func TestIpv6Disabled(t *testing.T) {
	spec := func() *networkv1.NetworkSpec {
		return &networkv1.NetworkSpec{Id: "env-a", EnvironmentId: "env-a", Ipv4: true, Ipv6: true, Ipv4Cidr: "10.89.7.0/24", Ipv6Cidr: "fd12:3456:789a:7::/64"}
	}
	for _, off := range []bool{false, true} {
		mem := newMem()
		mem.noIPv6 = off
		n := testNet(t, mem, nil)
		res, err := n.EnsureNetwork(context.Background(), connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: spec()}))
		if err != nil {
			t.Fatalf("IPv6 off = %v: %v", off, err)
		}
		a, err := n.Attach(context.Background(), connect.NewRequest(&networkv1.AttachRequest{NetworkId: "env-a", WorkloadId: "w", Aliases: []string{"w"}}))
		if err != nil {
			t.Fatalf("IPv6 off = %v: %v", off, err)
		}
		if got := res.Msg.Network.Ipv6Cidr == "" && a.Msg.Attachment.Ipv6 == ""; got != off || a.Msg.Attachment.Ipv4 != "10.89.7.2" {
			t.Errorf("IPv6 off = %v: network %q, workload %q and %q", off, res.Msg.Network.Ipv6Cidr, a.Msg.Attachment.Ipv4, a.Msg.Attachment.Ipv6)
		}
		if !off && mem.last.Reach6.String() != "fd12:3456:789a::/48" {
			t.Errorf("IPv6 of a workload goes to %s, want only the installation's own range", mem.last.Reach6)
		}
		if strings.Contains(mem.script, "fd12:") == off {
			t.Errorf("IPv6 off = %v, and the rules say otherwise", off)
		}
	}
}

// Edge case 17, on the machine: without other nodes there is no interface, no
// rule and no file more than before.
func TestAloneNothingChanges(t *testing.T) {
	mem := newMem()
	n := testNet(t, mem, nil)
	ns := ensureEnv(t, n, "env-a")
	if ns.nw.Ipv4Cidr != "10.89.0.0/24" || len(mem.gws) != 1 {
		t.Errorf("the first network has %s and gateways %v", ns.nw.Ipv4Cidr, mem.gws)
	}
	for _, word := range []string{"ms_", "msin", "kild-t-m"} {
		if strings.Contains(mem.script, word) {
			t.Errorf("the rules of a machine without other nodes mention %q", word)
		}
	}
	if mem.mesh != nil || mem.links["kild-t-m0"] {
		t.Error("there is an interface for the network between nodes")
	}
	setMesh(t, n, meshReq(1, nil))
	setMesh(t, n, &networkv1.SetMeshRequest{Generation: 2}) // and it goes without a trace
	if mem.links["kild-t-m0"] || !strings.Contains(mem.script, "delete chain inet kild-t-bridge ms_fwd\n") {
		t.Error("switched off, the interface or its rules are still there")
	}
}

// Restarting nftables flushes everybody's rules: they come back, or the interface goes.
func TestMeshNeverWithoutRules(t *testing.T) {
	mem := newMem()
	n := testNet(t, mem, nil)
	ensureEnv(t, n, "env-a")
	setMesh(t, n, meshReq(1, nil))
	mem.script, mem.flushed = "", true
	n.lookAtPeers(context.Background(), nil)
	if !strings.Contains(mem.script, "jump ms_fwd") || !mem.links["kild-t-m0"] {
		t.Fatal("the rules were not loaded again")
	}
	mem.ruleErr = errors.New("nft is broken")
	n.lookAtPeers(context.Background(), nil)
	if mem.links["kild-t-m0"] {
		t.Fatal("other nodes reach this one, and no rule stands between")
	}
	mem.flushed, mem.ruleErr = false, nil
	if st := setMesh(t, n, meshReq(1, nil)); !mem.links["kild-t-m0"] || st.Problem != 0 {
		t.Errorf("the rules load again, and the interface stays away: %v", st)
	}
}

// Workloads keep the old range until they are replaced, then its gateway goes.
func TestRangeMoves(t *testing.T) {
	mem := newMem()
	n := testNet(t, mem, nil)
	ctx := context.Background()
	ensure := func(cidr string) {
		t.Helper()
		if _, err := n.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: "env-a", EnvironmentId: "env-a", Ipv4: true, Ipv4Cidr: cidr}})); err != nil {
			t.Fatal(err)
		}
	}
	attach := func(id string) *networkv1.Attachment {
		t.Helper()
		res, err := n.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: "env-a", WorkloadId: id, Aliases: []string{id}}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Attachment
	}
	ensure("") // as a machine that was alone did
	old := attach("old")
	ensure("10.89.77.0/24")
	if next := attach("next"); next.Ipv4 != "10.89.77.2" || mem.last.GW4.String() != "10.89.77.1" {
		t.Errorf("a new workload got %s by gateway %s", next.Ipv4, mem.last.GW4)
	}
	if len(mem.gws) != 2 || len(n.nets["env-a"].resolvers) != 2 {
		t.Errorf("while the old range is used: gateways %v, %d resolvers", mem.gws, len(n.nets["env-a"].resolvers))
	}
	if !strings.Contains(mem.script, `ip daddr 10.89.0.1 meta l4proto { tcp, udp } th dport 53 accept`) {
		t.Error("the old workload cannot resolve names any more")
	}
	if _, err := n.Detach(ctx, connect.NewRequest(&networkv1.DetachRequest{AttachmentId: old.Id})); err != nil {
		t.Fatal(err)
	}
	if _, still := mem.gws[netip.MustParsePrefix("10.89.0.1/24")]; still || len(mem.gws) != 1 || len(n.nets["env-a"].resolvers) != 1 || strings.Contains(mem.script, "10.89.0.") {
		t.Errorf("after the last old workload: gateways %v, %d resolvers", mem.gws, len(n.nets["env-a"].resolvers))
	}
}

func TestMeshMTU(t *testing.T) {
	for link, want := range map[int]int{0: 1420, 1500: 1420, 1460: 1380, 1300: 1280, 9001: 1420} {
		mem := newMem()
		mem.narrow = link
		n := testNet(t, mem, nil)
		ensureEnv(t, n, "env-a")
		if st := setMesh(t, n, meshReq(1, []*networkv1.MeshPeer{meshPeerOf("one", 1, "10.89.255.1")})); int(st.Mtu) != want {
			t.Errorf("over a link of %d: %d, want %d", link, st.Mtu, want)
		}
		if _, err := n.Attach(context.Background(), connect.NewRequest(&networkv1.AttachRequest{NetworkId: "env-a", WorkloadId: "w", Aliases: []string{"w"}})); err != nil || mem.last.MTU != 1420 {
			t.Errorf("a new workload's interface has %d (%v)", mem.last.MTU, err)
		}
		mem.narrow = 1380 // the link changes while everything runs
		if n.lookAtPeers(context.Background(), nil); mem.mesh.MTU != 1300 {
			t.Errorf("a link of %d that became 1380: %d, want 1300", link, mem.mesh.MTU)
		}
	}
}

func TestParseMeshOutputs(t *testing.T) {
	// Captured from wireguard-tools 1.0.20210914 and nft 1.0.9.
	dump := "PRIV\tPUB\t51871\toff\nK1=\t(none)\t203.0.113.7:51871\t10.89.60.0/24,10.89.255.3/32\t1766390000\t1200\t3400\t25\nK2=\t(none)\t(none)\t(none)\t0\t0\t0\toff\n"
	p := parseMeshDump(dump)
	if len(p) != 2 || p["K1="].Endpoint != "203.0.113.7:51871" || len(p["K1="].Allowed) != 2 || p["K1="].Rx != 1200 || p["K1="].Keepalive != "25" || p["K2="].Endpoint != "" || p["K2="].Allowed != nil {
		t.Errorf("wg show dump: %+v", p)
	}
	set := `{"nftables":[{"metainfo":{}},{"set":{"name":"msin4","elem":[{"elem":{"val":"203.0.113.7","timeout":60,"expires":51}},"203.0.113.8"]}}]}`
	if a := parseArrivals([]byte(set)); len(a) != 2 || a[0].String() != "203.0.113.7" {
		t.Errorf("nft list set: %v", a)
	}
	if n := parseRefused([]byte(`{"nftables":[{"metainfo":{}},{"counter":{"name":"ms_refused","packets":12,"bytes":900}}]}`)); n != 12 {
		t.Errorf("nft list counter: %d", n)
	}
}

// A name with copies on many machines, the address of a high-availability
// group, goes to the one here as long as there is one.
func TestPreferLocal(t *testing.T) {
	mem := newMem()
	n := testNet(t, mem, nil)
	ensureEnv(t, n, "env-a")
	setMesh(t, n, meshReq(1, []*networkv1.MeshPeer{meshPeerOf("one", 1, "10.89.255.1", "10.89.40.0/24")}))
	mem.hear(1)
	n.lookAtPeers(context.Background(), nil)
	setNames(t, n, 1, &networkv1.RemoteWorkload{NetworkId: "env-a", NodeId: "one", Aliases: []string{"db", "api"}, Ipv4: "10.89.40.7"})
	attach := func(workload, alias string, local bool) (id, ip string) {
		t.Helper()
		res, err := n.Attach(context.Background(), connect.NewRequest(&networkv1.AttachRequest{NetworkId: "env-a", WorkloadId: workload, Aliases: []string{alias}, PreferLocal: local}))
		if err != nil {
			t.Fatal(err)
		}
		ip, _, _ = strings.Cut(res.Msg.Attachment.Ipv4, "/")
		return res.Msg.Attachment.Id, ip
	}
	proxy, near := attach("proxy", "db", true)
	_, app := attach("app", "api", false)
	if got, _, _ := ask(t, n, "env-a", "db"); !slices.Equal(got, []string{near}) {
		t.Errorf("with a proxy here: %v, want %s", got, near)
	}
	if got, _, _ := ask(t, n, "env-a", "api"); len(got) != 2 || !slices.Contains(got, app) {
		t.Errorf("an ordinary service has all its copies: %v", got)
	}
	detach(t, n, proxy)
	if got, _, _ := ask(t, n, "env-a", "db"); !slices.Equal(got, []string{"10.89.40.7"}) {
		t.Errorf("without one here: %v", got)
	}
}
