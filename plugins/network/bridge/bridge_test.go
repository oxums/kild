package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/lu2000luk/kild/core/component"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

// memDP is an in-memory host: it keeps links, namespaces and the last rule
// set across component restarts, like a real kernel would.
type memDP struct {
	mu     sync.Mutex
	links  map[string]bool
	ns     map[string]bool
	script string
	flows  map[[2]netip.Addr]uint64
	avoid  []netip.Prefix
	// egress (D89)
	learned []learned
	// kild connect (connect.go)
	conn      map[string]connectSpec // by device
	connCalls int                    // ensureConnect calls
	memMesh                          // mesh_test.go
	loaded    []learned              // what was open when the rules were loaded last
	meanwhile func()                 // runs while an answer is being opened
}

func newMem() *memDP {
	return &memDP{links: map[string]bool{}, ns: map[string]bool{}, flows: map[[2]netip.Addr]uint64{}, memMesh: memMesh{gws: map[netip.Prefix]string{}, peers: map[string]wgPeer{}}}
}

func (m *memDP) preflight(context.Context, *Config) error { return nil }
func (m *memDP) hostPrefixes(context.Context, string) ([]netip.Prefix, error) {
	return m.avoid, nil
}
func (m *memDP) ensureBridge(_ context.Context, name string, gws []netip.Prefix, _ int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.links[name] = true
	for _, g := range gws {
		m.gws[g] = name
	}
	return nil
}
func (m *memDP) deleteLink(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.links, name)
	delete(m.conn, name)
	return nil
}
func (m *memDP) ensureWorkload(_ context.Context, w workloadSpec) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.links[w.Veth], m.ns[w.NS] = true, true
	m.last = w
	return "/run/netns/" + w.NS, nil
}
func (m *memDP) deleteWorkload(_ context.Context, ns, veth string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.links, veth)
	delete(m.ns, ns)
	return nil
}
func (m *memDP) applyRules(_ context.Context, _, script string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ruleErr != nil {
		return m.ruleErr
	}
	m.script, m.loaded = script, slices.Clone(m.learned)
	return nil
}
func (m *memDP) readCounters(context.Context, string) (counters, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := counters{flows: map[[2]netip.Addr]uint64{}, tx: map[netip.Addr]uint64{}, rx: map[netip.Addr]uint64{}}
	for k, v := range m.flows {
		m.flows[k] = v + 1000 // traffic keeps flowing
		c.flows[k] = m.flows[k]
		c.tx[k[0]] += m.flows[k]
		c.rx[k[1]] += m.flows[k]
	}
	return c, nil
}
func (m *memDP) forgetCounters(context.Context, string, []netip.Addr) error { return nil }
func (m *memDP) sweep(_ context.Context, prefix string, keepLinks, keepNS map[string]bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for l := range m.links {
		if strings.HasPrefix(l, prefix) && !keepLinks[l] {
			delete(m.links, l)
			delete(m.conn, l)
		}
	}
	for n := range m.ns {
		if !keepNS[n] {
			delete(m.ns, n)
		}
	}
	return nil
}
func (m *memDP) resolverAddr(netip.Addr) string { return "127.0.0.1:0" }
func (m *memDP) countsBridgedTraffic() bool     { return true }
func (m *memDP) ensurePath(_ context.Context, p pathSpec) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.links[p.Dev] = true
	return nil
}
func (m *memDP) deletePath(_ context.Context, p pathSpec) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.links, p.Dev)
	return nil
}
func (m *memDP) allowLearned(_ context.Context, _ string, els []learned) error {
	if m.meanwhile != nil {
		m.meanwhile()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.learned = append(m.learned, els...)
	return nil
}
func (m *memDP) forgetLearned(_ context.Context, _ string, workloads []netip.Addr, keep map[netip.Addr]bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.learned = slices.DeleteFunc(m.learned, func(e learned) bool { return slices.Contains(workloads, e.Workload) && !keep[e.Addr] })
	return nil
}
func (m *memDP) probe(_ context.Context, ns string, _ netip.Addr, _ string, _ time.Duration, _ int) (int, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.ns[ns] {
		return 0, "", fmt.Errorf("no namespace %s", ns)
	}
	return 200, "203.0.113.7\n", nil
}

func (m *memDP) ensureConnect(_ context.Context, s connectSpec) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.conn == nil {
		m.conn = map[string]connectSpec{}
	}
	s.Peers = append([]*networkv1.ConnectPeer(nil), s.Peers...)
	m.links[s.Dev], m.conn[s.Dev] = true, s
	m.connCalls++
	return nil
}
func (m *memDP) connectStatus(_ context.Context, dev string) ([]*networkv1.ConnectPeerStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.conn[dev]
	if !ok {
		return nil, fmt.Errorf("no device %s", dev)
	}
	out := []*networkv1.ConnectPeerStatus{}
	for _, p := range s.Peers {
		out = append(out, &networkv1.ConnectPeerStatus{PublicKey: p.PublicKey})
	}
	return out, nil
}

func TestConformance(t *testing.T) {
	mem := newMem()
	f := func(env *sdk.Env) (*sdk.Plugin, error) { return newWith(env, mem) }
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "network", Definition: component.Definition{ID: ID, Mode: component.ModeInProc, Factory: f},
		Config: json.RawMessage(`{"minIntervalMillis":50}`)})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
	if len(mem.links) != 0 || len(mem.ns) != 0 {
		t.Errorf("left behind after every network was deleted: links %v, namespaces %v", mem.links, mem.ns)
	}
}

func testNet(t *testing.T, mem *memDP, extra map[string]any) *network {
	t.Helper()
	n, err := newNetwork(&sdk.Env{Logger: sdk.NewLogger(&strings.Builder{}, "error")}, mem)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.close)
	cfg := map[string]any{"namePrefix": "kild-t-", "ipv4Pool": "10.89.0.0/16", "ipv6Prefix": "fd6b:696c:6400::/48",
		"mtu": 1500, "dnsTtlSeconds": 5, "dnsTimeoutMillis": 300, "egress": true, "counterSetSize": 1024, "limitBurstMillis": 100,
		"firewallPriority": -10, "commandTimeoutMillis": 1000, "minIntervalMillis": 50}
	for k, v := range extra {
		cfg[k] = v
	}
	raw, _ := json.Marshal(cfg)
	if err := n.configure(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	return n
}

func query(t *testing.T, addr, name string, typ dnsmessage.Type) dnsmessage.Message {
	t.Helper()
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 7, RecursionDesired: true})
	_ = b.StartQuestions()
	_ = b.Question(dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: typ, Class: dnsmessage.ClassINET})
	q, _ := b.Finish()
	c, err := net.Dial("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write(q); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4096)
	k, err := c.Read(buf)
	if err != nil {
		t.Fatalf("query %s: %v", name, err)
	}
	var m dnsmessage.Message
	if err := m.Unpack(buf[:k]); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestDNSIsolationAndLimits(t *testing.T) {
	mem := newMem()
	mem.avoid = []netip.Prefix{netip.MustParsePrefix("10.89.0.0/23")} // say Docker holds the first two /24s
	n := testNet(t, mem, map[string]any{"dnsUpstreams": []string{"127.0.0.1:9"}})
	ctx := context.Background()
	ensure := func(id string, reach ...string) *networkv1.Network {
		res, err := n.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: id, EnvironmentId: id, Ipv4: true, ReachableFrom: reach}}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Network
	}
	a := ensure("env-a")
	b := ensure("env-b")
	if a.Ipv4Cidr != "10.89.2.0/24" || b.Ipv4Cidr != "10.89.3.0/24" {
		t.Errorf("host ranges not skipped: %s, %s", a.Ipv4Cidr, b.Ipv4Cidr)
	}
	attach := func(netID, wl string, l *networkv1.Limits, aliases ...string) *networkv1.Attachment {
		res, err := n.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: netID, WorkloadId: wl, Aliases: aliases, Limits: l}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Attachment
	}
	api1 := attach("env-a", "api-1", &networkv1.Limits{IngressBps: 1_000_000, EgressBps: 500_000}, "api", "1.api")
	api2 := attach("env-a", "api-2", nil, "api", "2.api")
	attach("env-b", "api-b", &networkv1.Limits{Blocked: true}, "api")

	resolver := n.nets["env-a"].resolvers[0].addr()
	m := query(t, resolver, "api.internal.", dnsmessage.TypeA)
	got := map[string]bool{}
	for _, ans := range m.Answers {
		if r, ok := ans.Body.(*dnsmessage.AResource); ok {
			got[netip.AddrFrom4(r.A).String()] = true
		}
	}
	if len(got) != 2 || !got[api1.Ipv4] || !got[api2.Ipv4] {
		t.Errorf("api.internal in env-a = %v, want %s and %s only", got, api1.Ipv4, api2.Ipv4)
	}
	if m := query(t, resolver, "1.API.internal.", dnsmessage.TypeA); len(m.Answers) != 1 || !m.Authoritative {
		t.Errorf("1.api.internal: %v", m.Answers)
	}
	if m := query(t, resolver, "nope.internal.", dnsmessage.TypeA); m.RCode != dnsmessage.RCodeNameError {
		t.Errorf("unknown .internal name: rcode %v, want NXDOMAIN", m.RCode)
	}
	if m := query(t, resolver, "example.com.", dnsmessage.TypeA); m.RCode != dnsmessage.RCodeServerFailure {
		t.Errorf("unreachable upstream: rcode %v, want SERVFAIL", m.RCode)
	}

	s := mem.script
	for _, want := range []string{
		`iifname "kild-t-b2" oifname "kild-t-b2" return`,
		`ip saddr ` + api1.Ipv4 + ` limit rate over 500000 bytes/second burst 50000 bytes drop`,
		`ip daddr ` + api1.Ipv4 + ` limit rate over 1000000 bytes/second burst 100000 bytes drop`,
		`ip daddr @deny4 reject`,
		`add element inet kild-t-bridge deny4 {`,
		`masquerade`,
		`th dport 53 return`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("rules lack %q", want)
		}
	}
	if strings.Contains(s, `iifname "kild-t-b2" oifname "kild-t-b3"`) || strings.Contains(s, `iifname "kild-t-b3" oifname "kild-t-b2"`) {
		t.Error("environments can reach each other without reachable_from")
	}
	ensure("env-b", "env-a")
	if !strings.Contains(mem.script, `iifname "kild-t-b2" oifname "kild-t-b3" return`) {
		t.Error("reachable_from did not open env-a → env-b")
	}

	// Traffic: totals per pair from the kernel's flows set.
	mem.flows[[2]netip.Addr{netip.MustParseAddr(api1.Ipv4), netip.MustParseAddr(api2.Ipv4)}] = 5000
	n.counters.invalidate()
	got2, _, err := n.readCounters(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pairs, err := n.sample("env-a", nil, got2)
	if err != nil {
		t.Fatal(err)
	}
	if p := pairs[[2]string{"api-1", "api-2"}]; p.ab == 0 || p.ba != 0 {
		t.Errorf("api-1→api-2 bytes = %+v", p)
	}
	res, err := n.ListAttachments(ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{NetworkId: "env-a"}))
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range res.Msg.Attachments {
		if x.WorkloadId == "api-1" && x.TxBytes == 0 || x.WorkloadId == "api-2" && x.RxBytes == 0 {
			t.Errorf("per-workload counters missing: %v", x)
		}
	}

	// Rejected inputs explain themselves.
	_, err = n.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: "env-a", WorkloadId: "x", HostPorts: []*networkv1.HostPort{{HostPort: 80}}}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "TCP proxy") {
		t.Errorf("host ports: %v", err)
	}
}

func TestPrefixCannotChangeWithNetworks(t *testing.T) {
	mem := newMem()
	n := testNet(t, mem, nil)
	if _, err := n.EnsureNetwork(context.Background(), connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: "x", EnvironmentId: "x", Ipv4: true}})); err != nil {
		t.Fatal(err)
	}
	d := n.validateConfig(context.Background(), json.RawMessage(`{"namePrefix":"other-","ipv4Pool":"10.89.0.0/16","ipv6Prefix":"fd6b:696c:6400::/48"}`), false)
	if len(d.Errors) != 1 || d.Errors[0].Path != "/namePrefix" {
		t.Errorf("want one /namePrefix error, got %v", d.Errors)
	}
}

func TestParseCounters(t *testing.T) {
	// Captured from nft 1.0.9 on Linux 5.15.
	data := `{"nftables": [{"metainfo": {"version": "1.0.9"}}, {"set": {"family": "inet", "name": "flows4", "table": "t", "type": ["ipv4_addr", "ipv4_addr"],
	"elem": [{"elem": {"val": {"concat": ["10.211.0.3", "10.211.0.2"]}, "counter": {"packets": 3, "bytes": 252}}},
	         {"elem": {"val": {"concat": ["10.211.0.2", "10.211.0.3"]}, "counter": {"packets": 3, "bytes": 300}}}]}},
	{"set": {"name": "tx4", "elem": [{"elem": {"val": "10.211.0.2", "counter": {"packets": 3, "bytes": 300}}}]}},
	{"set": {"name": "rx6", "elem": [{"elem": {"val": "fd6b::2", "counter": {"packets": 1, "bytes": 80}}}]}},
	{"set": {"name": "msin4", "elem": ["192.0.2.7", {"elem": {"val": "192.0.2.8", "timeout": 60, "expires": 9}}]}},
	{"chain": {"name": "forward"}}]}`
	c, err := parseCounters([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	a, b := netip.MustParseAddr("10.211.0.2"), netip.MustParseAddr("10.211.0.3")
	if c.flows[[2]netip.Addr{a, b}] != 300 || c.flows[[2]netip.Addr{b, a}] != 252 || c.tx[a] != 300 || c.rx[netip.MustParseAddr("fd6b::2")] != 80 {
		t.Errorf("parsed %+v", c)
	}
}

func TestSystemUpstreams(t *testing.T) {
	got := systemUpstreams("# comment\nnameserver 10.255.255.254\nsearch station\nnameserver fe80::1%eth0\nnameserver bad\n")
	if len(got) != 2 || got[0] != "10.255.255.254:53" || got[1] != "[fe80::1]:53" {
		t.Errorf("got %v", got)
	}
}
