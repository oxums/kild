package bridge

import (
	"context"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/net/dns/dnsmessage"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// Egress (D89): an allow-listed workload on a WireGuard path gets its sets,
// its mark and the path device; a bad policy is refused before anything
// changes; the path goes with its last workload; Probe runs in the network.
func TestEgressPolicyAndPaths(t *testing.T) {
	mem := newMem()
	n := testNet(t, mem, map[string]any{"egressTableBase": 7300, "egressMarkBase": 19216, "egressRulePriority": 7300, "egressDnsMinTtlSeconds": 60, "egressDnsMaxTtlSeconds": 3600, "egressProbeMaxBytes": 4096})
	ctx := context.Background()
	if _, err := n.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: "env-a", EnvironmentId: "env-a", Ipv4: true}})); err != nil {
		t.Fatal(err)
	}
	pol := &networkv1.EgressPolicy{Allowlist: true, AllowCidrs: []string{"203.0.113.0/24"}, AllowDomains: []string{"api.example.com"},
		Path: &networkv1.EgressPath{Id: "gw-1", Wireguard: &networkv1.WireGuardPath{PrivateKey: "k", PeerPublicKey: "p", Endpoint: "198.51.100.9:51820", Address: "10.73.0.2/32"}}}
	res, err := n.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: "env-a", WorkloadId: "api-1", Egress: pol}))
	if err != nil {
		t.Fatal(err)
	}
	a := res.Msg.Attachment
	dev := n.pathDev(0)
	if !mem.links[dev] {
		t.Fatalf("path device %s not brought up: %v", dev, mem.links)
	}
	for _, want := range []string{
		"add element inet kild-t-bridge egstrict4 { " + a.Ipv4 + " }",
		a.Ipv4 + " . 203.0.113.0/24",
		"meta mark set 19216",
	} {
		if !strings.Contains(mem.script, want) {
			t.Errorf("rules lack %q", want)
		}
	}

	bad := &networkv1.EgressPolicy{Path: &networkv1.EgressPath{Wireguard: pol.Path.Wireguard}}
	if _, err := n.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: "env-a", WorkloadId: "x", Egress: bad})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("a path without an id: %v, want InvalidArgument", err)
	}

	pr, err := n.Probe(ctx, connect.NewRequest(&networkv1.ProbeRequest{NetworkId: "env-a", Url: "https://api.ipify.org", Egress: pol}))
	if err != nil || pr.Msg.Status != 200 || pr.Msg.Body != "203.0.113.7\n" {
		t.Errorf("probe: %v %v", pr, err)
	}
	if _, err := n.Probe(ctx, connect.NewRequest(&networkv1.ProbeRequest{NetworkId: "nope", Url: "https://api.ipify.org"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("probe in an unknown network: %v, want NotFound", err)
	}

	if _, err := n.Detach(ctx, connect.NewRequest(&networkv1.DetachRequest{AttachmentId: a.Id})); err != nil {
		t.Fatal(err)
	}
	if mem.links[dev] {
		t.Error("the path device outlived its last workload")
	}
}

// An allow-list that arrives while a workload runs also ends the connections it
// has open to what the list does not name; the same list again, or one that only
// adds, ends nothing.
func TestEgressPolicyChangesWhileRunning(t *testing.T) {
	mem := newMem()
	n := testNet(t, mem, nil)
	ctx := context.Background()
	if _, err := n.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: "env-a", EnvironmentId: "env-a", Ipv4: true}})); err != nil {
		t.Fatal(err)
	}
	attach := func(p *networkv1.EgressPolicy) string {
		t.Helper()
		res, err := n.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: "env-a", WorkloadId: "api-1", Egress: p}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Attachment.Ipv4
	}
	list := func(c string) *networkv1.EgressPolicy {
		return &networkv1.EgressPolicy{Allowlist: true, AllowCidrs: []string{c}}
	}
	ip := attach(nil)
	if strings.Contains(mem.script, "ct mark") {
		t.Fatal("rules for a policy that never changed")
	}
	inOrder := func(what string, parts ...string) {
		t.Helper()
		at := -1
		for _, p := range parts {
			i := strings.Index(mem.script, p)
			if i <= at {
				t.Fatalf("%s: %q is missing or too late in\n%s", what, p, mem.script)
			}
			at = i
		}
	}
	more := list("198.51.100.0/24")
	more.AllowDomains = []string{"api.example.com"}
	for i, p := range []*networkv1.EgressPolicy{list("203.0.113.0/24"), list("203.0.113.0/24"), list("198.51.100.0/24"), more, nil} {
		attach(p)
		old := "wl_out ip saddr " + ip + " ct direction original ct mark and 0xff != " + []string{"1", "1", "2", "2", "2"}[i]
		inOrder("change "+strconv.Itoa(i), old+" ct state established,related jump eg_cut", old+" ct mark set ct mark and 0xffffff00 or", "wl_out ct state established,related return")
		inOrder("what is cut", "eg_cut ip saddr @egstrict4 ip saddr . ip daddr != @egcidr4 ip saddr . ip daddr != @egdns4 meta l4proto tcp reject with tcp reset",
			"eg_cut ip daddr != @allow4 ip daddr @deny4 meta l4proto tcp reject with tcp reset")
	}
	// On an l7 path: what still leaves by itself is from before, and what the proxy carries is ended when the list or the path changes.
	attach(&networkv1.EgressPolicy{Path: &networkv1.EgressPath{Id: "ts-p", RedirectTcpPort: 21000}})
	old := "wl_out ip saddr " + ip + " ct direction original ct mark and 0xff != 3 ct state established,related "
	inOrder("to the proxy", old+"meta l4proto tcp reject with tcp reset", old+"reject with icmpx", "wl_out ct state established,related return")
	if strings.Contains(mem.script, old+"jump eg_cut") {
		t.Fatal("a connection from before the path is judged as if it were still the way out")
	}
	attach(nil) // and away from it again
	inOrder("what the proxy carries", "ct status dnat ct original ip daddr != ", "ct mark and 0xff != 4 ct state established,related meta l4proto tcp reject with tcp reset", "host_in ct state established,related accept")
	// The machine's own rules: Internet access off ends all of them.
	if err := n.configure(ctx, []byte(`{"namePrefix":"kild-t-","ipv4Pool":"10.89.0.0/16","ipv6Prefix":"fd6b:696c:6400::/48","mtu":1500,"dnsTimeoutMillis":300,"egress":false,"counterSetSize":1024,"commandTimeoutMillis":1000,"minIntervalMillis":50}`)); err != nil {
		t.Fatal(err)
	}
	inOrder("Internet access off", "ct mark and 0xff != 5 ct state established,related jump eg_cut", "eg_cut meta l4proto tcp reject with tcp reset")
}

// The rules a restart brings back are not new: nothing is ended (an update of Kild
// leaves open connections alone). One range more to block, set meanwhile, is.
func TestRestartEndsNothing(t *testing.T) {
	mem, dir, ctx := newMem(), t.TempDir(), context.Background()
	start := func(deny ...string) *network {
		t.Helper()
		n, err := newNetwork(&sdk.Env{Logger: sdk.NewLogger(&strings.Builder{}, "error"), StateDir: dir}, mem)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(n.close)
		if err := n.configure(ctx, hostConfig(map[string]any{"egressDeny": deny})); err != nil {
			t.Fatal(err)
		}
		return n
	}
	n := start("203.0.113.0/24")
	if _, err := n.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: "env-a", EnvironmentId: "env-a", Ipv4: true}})); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: "env-a", WorkloadId: "api-1"})); err != nil {
		t.Fatal(err)
	}
	n.close()
	start("203.0.113.0/24").close()
	if strings.Contains(mem.script, "ct mark and 0xff") {
		t.Fatal("a restart with the same rules looks at every open connection again")
	}
	start("203.0.113.0/24", "198.51.100.0/24")
	if !strings.Contains(mem.script, "ct mark and 0xff != 1") {
		t.Fatal("a range that was blocked while it was down stays open for connections from before")
	}
}

func TestAnswersFor(t *testing.T) {
	resp := func(name string, ttl uint32) []byte {
		b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 1, Response: true})
		_ = b.StartQuestions()
		_ = b.Question(dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET})
		_ = b.StartAnswers()
		_ = b.AResource(dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(name), Class: dnsmessage.ClassINET, TTL: ttl}, dnsmessage.AResource{A: [4]byte{192, 0, 2, 5}})
		out, _ := b.Finish()
		return out
	}
	client := netip.MustParseAddr("10.89.0.2")
	got := answersFor(resp("api.example.com.", 1), []string{"api.example.com"}, client, time.Minute, time.Hour)
	if len(got) != 1 || got[0].Addr.String() != "192.0.2.5" || got[0].Timeout != time.Minute {
		t.Fatalf("allowed name: %+v, want 192.0.2.5 for the 60s floor", got)
	}
	if got := answersFor(resp("evil.example.net.", 300), []string{"api.example.com"}, client, time.Minute, time.Hour); len(got) != 0 {
		t.Errorf("a name off the list was learned: %+v", got)
	}
	if s := learnedScript("kild-t-bridge", nil); s != "" {
		t.Errorf("script for nothing: %q", s)
	}
	want := "add element inet kild-t-bridge egdns4 { 10.89.0.2 . 192.0.2.5 timeout 60s }\n"
	if s := learnedScript("kild-t-bridge", answersFor(resp("api.example.com.", 1), []string{"api.example.com"}, client, time.Minute, time.Hour)); s != want {
		t.Errorf("learned script %q, want %q", s, want)
	}
}
