package bridge

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/plugins/hostreq"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func wgTestKey(b byte) string {
	k := make([]byte, 32)
	for i := range k {
		k[i] = b
	}
	return base64.StdEncoding.EncodeToString(k)
}

// stateNet is testNet with a state directory, so a second one can pick up
// where the first left off, as after an agent restart.
func stateNet(t *testing.T, mem *memDP, dir string) *network {
	t.Helper()
	n, err := newNetwork(&sdk.Env{Logger: sdk.NewLogger(&strings.Builder{}, "error"), StateDir: dir}, mem)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.close)
	raw, _ := json.Marshal(map[string]any{"namePrefix": "kild-t-", "ipv4Pool": "10.89.0.0/16", "ipv6Prefix": "fd6b:696c:6400::/48",
		"mtu": 1500, "dnsTtlSeconds": 5, "dnsTimeoutMillis": 300, "egress": true, "counterSetSize": 1024, "limitBurstMillis": 100,
		"firewallPriority": -10, "commandTimeoutMillis": 1000, "minIntervalMillis": 50, "dnsUpstreams": []string{"127.0.0.1:9"}})
	if err := n.configure(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	return n
}

func connectReq(id string, peers ...*networkv1.ConnectPeer) *connect.Request[networkv1.SetConnectRequest] {
	return connect.NewRequest(&networkv1.SetConnectRequest{NetworkId: id, PrivateKey: wgTestKey(1), Address: "10.249.3.1/24", ListenPort: 51820, Peers: peers})
}

func peerKeys(s connectSpec) []string {
	var out []string
	for _, p := range s.Peers {
		out = append(out, p.PublicKey+"="+p.Address)
	}
	slices.Sort(out)
	return out
}

func ensureEnv(t *testing.T, n *network, id string) *netState {
	t.Helper()
	if _, err := n.EnsureNetwork(context.Background(), connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: id, EnvironmentId: id, Ipv4: true}})); err != nil {
		t.Fatal(err)
	}
	return n.nets[id]
}

func TestTunnelRequirements(t *testing.T) {
	cases := []struct {
		err  error
		want []string
	}{
		{errNoWG, []string{"`wg` command", hostreq.WireGuard.Fix()}},
		{errors.New("`ip link add dev kild-c0 type wireguard` failed: Error: Unknown device type."), []string{"modprobe wireguard", "wireguard-dkms"}},
		{errors.New("`wg set kild-c0 private-key /dev/stdin listen-port 51820` failed: Unable to modify interface: Address already in use"),
			[]string{"UDP port 51820", "ss -lunp | grep ':51820 '", "connect.wireguard.port"}},
	}
	for _, c := range cases {
		err := connectErr(c.err, 51820)
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("%v: code %v, want FailedPrecondition", c.err, connect.CodeOf(err))
		}
		for _, w := range c.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%v: %q lacks %q", c.err, err, w)
			}
		}
	}
	other := errors.New("something else")
	if connectErr(other, 1) != other {
		t.Error("an unknown error was rewritten")
	}
}

func TestAgentRestartRestoresPeers(t *testing.T) {
	mem, dir, ctx := newMem(), t.TempDir(), context.Background()
	n := stateNet(t, mem, dir)
	ns := ensureEnv(t, n, "env-a")
	a := &networkv1.ConnectPeer{PublicKey: wgTestKey(2), Address: "10.249.3.7/32"}
	b := &networkv1.ConnectPeer{PublicKey: wgTestKey(3), Address: "10.249.3.8/32"}
	res, err := n.SetConnect(ctx, connectReq("env-a", a, b))
	if err != nil {
		t.Fatal(err)
	}
	dev := n.connectDev(ns.index)
	if res.Msg.Device != dev || len(res.Msg.Peers) != 2 {
		t.Fatalf("response %v", res.Msg)
	}
	n.close()

	// The agent restarts; the kernel lost the tunnel and the rules.
	mem.conn, mem.script, mem.connCalls = nil, "", 0
	delete(mem.links, dev)
	n2 := stateNet(t, mem, dir)
	if mem.connCalls != 1 || !mem.links[dev] {
		t.Fatalf("tunnel not restored: calls %d, links %v", mem.connCalls, mem.links)
	}
	if got := peerKeys(mem.conn[dev]); len(got) != 2 || got[0] != a.PublicKey+"="+a.Address || got[1] != b.PublicKey+"="+b.Address {
		t.Errorf("peers after restart: %v", got)
	}
	if s := mem.conn[dev]; s.ListenPort != 51820 || s.Address.String() != "10.249.3.1/24" || s.MTU != 1420 || s.PrivateKey != wgTestKey(1) {
		t.Errorf("interface after restart: %+v", s)
	}
	if !strings.Contains(mem.script, `iifname "`+dev+`" jump cn_out`) {
		t.Error("tunnel rules not restored")
	}
	if !n2.nets["env-a"].connectUp {
		t.Error("restored tunnel not marked up")
	}
}

func TestConnectConfined(t *testing.T) {
	s := render(ruleInput{Table: "kild-t-bridge", BridgeGlob: "kild-t-b*", SetSize: 1024, CIDRs4: []string{"10.89.0.0/24", "10.89.1.0/24"},
		Nets:    []ruleNet{{Bridge: "kild-t-b0", GW4: "10.89.0.1"}, {Bridge: "kild-t-b1", GW4: "10.89.1.1"}},
		Connect: []ruleConnect{{Dev: "kild-t-c0", Bridge: "kild-t-b0", Pool: "10.249.3.0/24", GW4: "10.89.0.1"}}})
	t0 := "add rule inet kild-t-bridge "
	for _, want := range []string{
		t0 + `forward iifname "kild-t-c0" jump cn_out`,
		t0 + `cn_out iifname "kild-t-c0" oifname "kild-t-b0" ip saddr 10.249.3.0/24 return`,
		t0 + `cn_out ct state established,related return`,
		t0 + `cn_out reject with icmpx type admin-prohibited`,
		t0 + `wl_in iifname "kild-t-c0" oifname "kild-t-b0" ip saddr 10.249.3.0/24 return`,
		t0 + `input iifname "kild-t-c0" jump cn_in`,
		t0 + `cn_in ct state established,related accept`,
		t0 + `cn_in iifname "kild-t-c0" ip daddr 10.89.0.1 meta l4proto { tcp, udp } th dport 53 accept`,
		t0 + `cn_in icmp type echo-request accept`,
		t0 + `cn_in reject with icmpx type admin-prohibited`,
	} {
		if !strings.Contains(s, want+"\n") {
			t.Errorf("rules lack %q", want)
		}
	}
	before := func(a, b string) {
		if i, j := strings.Index(s, a), strings.Index(s, b); i < 0 || j < 0 || i > j {
			t.Errorf("%q must come before %q", a, b)
		}
	}
	before(`forward iifname "kild-t-c0" jump cn_out`, `forward iifname "kild-t-b*" jump wl_out`)
	before(`wl_in iifname "kild-t-c0"`, `wl_in ct state established,related return`)
	before(`cn_out iifname "kild-t-c0"`, `cn_out reject`)
	for _, line := range strings.Split(s, "\n") {
		if strings.Contains(line, `"kild-t-c0"`) && strings.Contains(line, `"kild-t-b1"`) {
			t.Errorf("the tunnel may reach another bridge: %s", line)
		}
		if strings.Contains(line, `"kild-t-c0"`) && strings.HasSuffix(line, "accept") && !strings.Contains(line, "dport 53") {
			t.Errorf("the tunnel is accepted beyond DNS: %s", line)
		}
	}
}

func TestConnectPeerSync(t *testing.T) {
	mem, ctx := newMem(), context.Background()
	n := testNet(t, mem, map[string]any{"dnsUpstreams": []string{"127.0.0.1:9"}})
	ns := ensureEnv(t, n, "env-a")
	dev := n.connectDev(ns.index)
	a := &networkv1.ConnectPeer{PublicKey: wgTestKey(2), Address: "10.249.3.7/32"}
	b := &networkv1.ConnectPeer{PublicKey: wgTestKey(3), Address: "10.249.3.8/32"}
	c := &networkv1.ConnectPeer{PublicKey: wgTestKey(4), Address: "10.249.3.9/32"}
	if _, err := n.SetConnect(ctx, connectReq("env-a", a, b)); err != nil {
		t.Fatal(err)
	}
	if _, err := n.SetConnect(ctx, connectReq("env-a", b, c)); err != nil {
		t.Fatal(err)
	}
	if got := peerKeys(mem.conn[dev]); len(got) != 2 || got[0] != b.PublicKey+"="+b.Address || got[1] != c.PublicKey+"="+c.Address {
		t.Errorf("peers = %v, want b and c", got)
	}
	calls, script := mem.connCalls, mem.script
	res, err := n.SetConnect(ctx, connectReq("env-a", b, c))
	if err != nil {
		t.Fatal(err)
	}
	if mem.connCalls != calls || mem.script != script || len(res.Msg.Peers) != 2 {
		t.Errorf("the same request touched the host: calls %d → %d, %d peers", calls, mem.connCalls, len(res.Msg.Peers))
	}

	// Invalid requests change nothing and say why.
	for name, r := range map[string]*networkv1.SetConnectRequest{
		"private key":    {NetworkId: "env-a", PrivateKey: "nope", Address: "10.249.3.1/24", ListenPort: 51820},
		"address":        {NetworkId: "env-a", PrivateKey: wgTestKey(1), Address: "fd00::1/64", ListenPort: 51820},
		"port":           {NetworkId: "env-a", PrivateKey: wgTestKey(1), Address: "10.249.3.1/24"},
		"peer key":       {NetworkId: "env-a", PrivateKey: wgTestKey(1), Address: "10.249.3.1/24", ListenPort: 51820, Peers: []*networkv1.ConnectPeer{{PublicKey: "AAAA", Address: "10.249.3.7/32"}}},
		"peer outside":   {NetworkId: "env-a", PrivateKey: wgTestKey(1), Address: "10.249.3.1/24", ListenPort: 51820, Peers: []*networkv1.ConnectPeer{{PublicKey: wgTestKey(2), Address: "10.249.4.7/32"}}},
		"peer not /32":   {NetworkId: "env-a", PrivateKey: wgTestKey(1), Address: "10.249.3.1/24", ListenPort: 51820, Peers: []*networkv1.ConnectPeer{{PublicKey: wgTestKey(2), Address: "10.249.3.7/24"}}},
		"peer is iface":  {NetworkId: "env-a", PrivateKey: wgTestKey(1), Address: "10.249.3.1/24", ListenPort: 51820, Peers: []*networkv1.ConnectPeer{{PublicKey: wgTestKey(2), Address: "10.249.3.1/32"}}},
		"duplicate key":  {NetworkId: "env-a", PrivateKey: wgTestKey(1), Address: "10.249.3.1/24", ListenPort: 51820, Peers: []*networkv1.ConnectPeer{a, {PublicKey: a.PublicKey, Address: "10.249.3.9/32"}}},
		"duplicate addr": {NetworkId: "env-a", PrivateKey: wgTestKey(1), Address: "10.249.3.1/24", ListenPort: 51820, Peers: []*networkv1.ConnectPeer{a, {PublicKey: wgTestKey(9), Address: a.Address}}},
	} {
		if _, err := n.SetConnect(ctx, connect.NewRequest(r)); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: %v, want InvalidArgument", name, err)
		}
	}
	if _, err := n.SetConnect(ctx, connectReq("env-x", a)); connect.CodeOf(err) != connect.CodeNotFound || !strings.Contains(err.Error(), "env-x") {
		t.Errorf("unknown network: %v", err)
	}
	if mem.connCalls != calls {
		t.Error("an invalid request reached the host")
	}

	// No private key: the interface and its rules go.
	res, err = n.SetConnect(ctx, connect.NewRequest(&networkv1.SetConnectRequest{NetworkId: "env-a"}))
	if err != nil {
		t.Fatal(err)
	}
	if res.Msg.Device != "" || mem.links[dev] || strings.Contains(mem.script, dev) || n.nets["env-a"].connect != nil {
		t.Errorf("not removed: device %q, links %v", res.Msg.Device, mem.links)
	}

	// Deleting the network takes its tunnel with it.
	if _, err := n.SetConnect(ctx, connectReq("env-a", a)); err != nil {
		t.Fatal(err)
	}
	if _, err := n.DeleteNetwork(ctx, connect.NewRequest(&networkv1.DeleteNetworkRequest{Id: "env-a"})); err != nil {
		t.Fatal(err)
	}
	if mem.links[dev] || mem.conn[dev].Dev != "" {
		t.Error("the tunnel outlived its network")
	}
	caps, _ := n.GetCapabilities(ctx, connect.NewRequest(&networkv1.GetCapabilitiesRequest{}))
	if !caps.Msg.Capabilities.Connect {
		t.Error("capability connect is off")
	}
}

func TestParseWGDump(t *testing.T) {
	// wg(8) dump: interface line (private-key, public-key, listen-port, fwmark), then one line per peer.
	dump := "aGVyZSBpcyBhIHByaXZhdGUga2V5IGZvciB0ZXN0cyE=\tLBGs4Mq8jhPKRbPZK0NZ8fpOJu9kMxKFUuXQQMR4oWg=\t51820\toff\n" +
		"xTIBA5rboUvnH4htodjb6e697QjLERt1NAB4mZqp8Dg=\t(none)\t203.0.113.4:43561\t10.249.3.7/32\t1766300000\t15832\t93120\t25\n" +
		"TrMvSoP4jYQlY6RIzBgbssQqY3vxI2Pi+y71lOWWXX0=\t(none)\t(none)\t10.249.3.8/32\t0\t0\t0\toff\n"
	got := parseWGDump(dump)
	if len(got) != 2 {
		t.Fatalf("got %d peers, want 2", len(got))
	}
	p := got[0]
	if p.PublicKey != "xTIBA5rboUvnH4htodjb6e697QjLERt1NAB4mZqp8Dg=" || p.LastHandshakeUnix != 1766300000 || p.RxBytes != 15832 || p.TxBytes != 93120 {
		t.Errorf("first peer %v", p)
	}
	if q := got[1]; q.PublicKey != "TrMvSoP4jYQlY6RIzBgbssQqY3vxI2Pi+y71lOWWXX0=" || q.LastHandshakeUnix != 0 || q.RxBytes != 0 {
		t.Errorf("second peer %v", q)
	}
	if len(parseWGDump("priv\tpub\t51820\toff\n")) != 0 {
		t.Error("an interface without peers has peers")
	}
}
