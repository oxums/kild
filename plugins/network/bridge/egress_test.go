package bridge

import (
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/net/dns/dnsmessage"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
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
