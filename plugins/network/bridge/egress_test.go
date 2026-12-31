package bridge

import (
	"context"
	"errors"
	"net/netip"
	"slices"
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

// A name that a person granted opens what is public, never the inside: not when
// it moves there later, not in the clothes of IPv6, and not where the node opened
// the range to everybody. A name on the list itself still reaches that range.
func TestGrantedNameStaysOutside(t *testing.T) {
	mem := newMem()
	n := testNet(t, mem, map[string]any{"egressAllow": []string{"10.0.5.0/24"}})
	ctx := context.Background()
	if _, err := n.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: "env-a", EnvironmentId: "env-a", Ipv4: true, Ipv6: true}})); err != nil {
		t.Fatal(err)
	}
	attach := func(p *networkv1.EgressPolicy) *networkv1.Attachment {
		t.Helper()
		res, err := n.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: "env-a", WorkloadId: "sbx-1", Egress: p}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Attachment
	}
	list := []string{"npm.corp.example"}
	a := attach(&networkv1.EgressPolicy{Allowlist: true, AllowDomains: list})
	opens := func(name, addr string) bool {
		t.Helper()
		mem.learned = nil
		ip := netip.MustParseAddr(addr)
		b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 1, Response: true})
		q := dnsmessage.Question{Name: dnsmessage.MustNewName(name + "."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
		client := a.Ipv4
		if ip.Is6() {
			q.Type, client = dnsmessage.TypeAAAA, a.Ipv6
		}
		h := dnsmessage.ResourceHeader{Name: q.Name, Class: q.Class, TTL: 60}
		_, _ = b.StartQuestions(), b.Question(q)
		_ = b.StartAnswers()
		if ip.Is6() {
			_ = b.AAAAResource(h, dnsmessage.AAAAResource{AAAA: ip.As16()})
		} else {
			_ = b.AResource(h, dnsmessage.AResource{A: ip.As4()})
		}
		out, _ := b.Finish()
		n.learn(netip.MustParseAddr(client), out)
		return len(mem.learned) == 1 && mem.learned[0].Addr == ip
	}
	const granted = "repo.example.com"
	if opens(granted, "93.184.215.14") {
		t.Error("it opened before anybody said yes")
	}
	attach(&networkv1.EgressPolicy{Allowlist: true, AllowDomains: list, GrantDomains: []string{granted}})
	if strings.Contains(mem.script, "jump eg_cut") {
		t.Error("a grant ends connections that are open")
	}
	for addr, want := range map[string]bool{
		"93.184.215.14": true, "2606:2800:21f:cb07::1": true, "64:ff9b::5db8:d70e": true, // the last is 93.184.215.14 where only IPv6 is
		"10.0.0.1": false, "10.0.5.7": false, "127.0.0.1": false, "169.254.169.254": false, "168.63.129.16": false, "100.64.0.1": false,
		"::1": false, "fd00:ec2::254": false, "fe80::1": false, "::ffff:10.0.0.1": false, "64:ff9b::a00:1": false, "64:ff9b:1::a00:1": false,
	} {
		if opens(granted, addr) != want {
			t.Errorf("%s answers %s: open is %v", granted, addr, !want)
		}
	}
	if opens("x."+granted, "93.184.215.14") {
		t.Error("a name below the granted one is open")
	}
	if !opens("npm.corp.example", "10.0.5.7") {
		t.Error("a name on the list no longer reaches the range that the node opened")
	}
	attach(&networkv1.EgressPolicy{Allowlist: true, AllowDomains: list})
	if opens(granted, "93.184.215.14") || !strings.Contains(mem.script, "jump eg_cut") {
		t.Error("a grant that was taken back is still open")
	}
	for _, bad := range []string{"*.example.com", "10.0.0.1", "10.0.0.1/8", "localhost"} {
		if _, err := n.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: "env-a", WorkloadId: "x", Egress: &networkv1.EgressPolicy{Allowlist: true, GrantDomains: []string{bad}}})); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("a grant of %s: %v", bad, err)
		}
	}
}

func answerA(name string, ttl uint32, addr string) []byte {
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 1, Response: true})
	_ = b.StartQuestions()
	_ = b.Question(dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET})
	_ = b.StartAnswers()
	_ = b.AResource(dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(name), Class: dnsmessage.ClassINET, TTL: ttl}, dnsmessage.AResource{A: netip.MustParseAddr(addr).As4()})
	out, _ := b.Finish()
	return out
}

// What a name opened closes with it: when the grant or the entry is taken back,
// and for the next workload that gets the same address.
func TestLearnedIsForgotten(t *testing.T) {
	mem := newMem()
	n := testNet(t, mem, map[string]any{"egressDnsMinTtlSeconds": 60, "egressDnsMaxTtlSeconds": 3600})
	ctx := context.Background()
	if _, err := n.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: "env-a", EnvironmentId: "env-a", Ipv4: true}})); err != nil {
		t.Fatal(err)
	}
	attach := func(workload string, grants ...string) *networkv1.Attachment {
		t.Helper()
		res, err := n.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: "env-a", WorkloadId: workload,
			Egress: &networkv1.EgressPolicy{Allowlist: true, AllowDomains: []string{"registry.example.com"}, GrantDomains: grants}}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Attachment
	}
	open := func(want ...string) {
		t.Helper()
		var got []string
		for _, e := range mem.learned {
			got = append(got, e.Addr.String())
		}
		if !slices.Equal(got, want) {
			t.Errorf("open: %v, want %v", got, want)
		}
	}
	a := attach("sbx-1", "repo.example.com", "cdn.example.com")
	client := netip.MustParseAddr(a.Ipv4)
	n.learn(client, answerA("registry.example.com.", 60, "93.184.215.1"))
	n.learn(client, answerA("repo.example.com.", 60, "93.184.215.2"))
	n.learn(client, answerA("cdn.example.com.", 60, "93.184.215.3"))
	n.learn(client, answerA("cdn.example.com.", 60, "93.184.215.1")) // the address of both
	open("93.184.215.1", "93.184.215.2", "93.184.215.3", "93.184.215.1")
	attach("sbx-1", "repo.example.com", "cdn.example.com", "new.example.com") // more takes nothing away
	open("93.184.215.1", "93.184.215.2", "93.184.215.3", "93.184.215.1")
	attach("sbx-1", "repo.example.com")
	open("93.184.215.1", "93.184.215.2", "93.184.215.1")

	if _, err := n.Detach(ctx, connect.NewRequest(&networkv1.DetachRequest{AttachmentId: a.Id})); err != nil {
		t.Fatal(err)
	}
	if b := attach("sbx-2"); b.Ipv4 != a.Ipv4 {
		t.Fatalf("it has %s, not the address of the one before (%s): this proves nothing", b.Ipv4, a.Ipv4)
	}
	open()

	attach("sbx-2", "repo.example.com")
	n.mu.Lock()
	n.denied = nil // a restart whose first rules did not load
	n.mu.Unlock()
	n.learn(client, answerA("repo.example.com.", 60, "10.0.0.1"))
	n.learn(client, answerA("registry.example.com.", 60, "93.184.215.1"))
	open("93.184.215.1")
}

// A host is taken back while an answer about it is on its way to the kernel: taking back waits, so what the answer opened
// is closed with the rest, before the new rules look at the open connections.
func TestLearnedWhileTakenBack(t *testing.T) {
	mem := newMem()
	n := testNet(t, mem, map[string]any{"egressDnsMinTtlSeconds": 60, "egressDnsMaxTtlSeconds": 3600})
	ctx := context.Background()
	if _, err := n.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: "env-a", EnvironmentId: "env-a", Ipv4: true}})); err != nil {
		t.Fatal(err)
	}
	attach := func(grants ...string) *networkv1.Attachment {
		res, err := n.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: "env-a", WorkloadId: "sbx-1",
			Egress: &networkv1.EgressPolicy{Allowlist: true, AllowDomains: []string{"registry.example.com"}, GrantDomains: grants}}))
		if err != nil {
			t.Error(err)
			return nil
		}
		return res.Msg.Attachment
	}
	client := netip.MustParseAddr(attach("repo.example.com").Ipv4)
	n.learn(client, answerA("registry.example.com.", 60, "93.184.215.1"))
	back := make(chan struct{})
	mem.meanwhile = func() {
		mem.meanwhile = nil
		go func() { defer close(back); attach() }()
		for n.mu.TryLock() { // until it has begun, or is through although this is not written yet
			n.mu.Unlock()
			select {
			case <-back:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}
	n.learn(client, answerA("repo.example.com.", 60, "93.184.215.2"))
	<-back
	if len(mem.learned) != 1 || mem.learned[0].Addr.String() != "93.184.215.1" || !slices.Equal(mem.loaded, mem.learned) {
		t.Errorf("open: %v, when the rules were loaded: %v", mem.learned, mem.loaded)
	}
}

// Rules that nft did not confirm may have loaded all the same: what opened under them has their number, so the next ones have another.
func TestCutCountsWhatFailed(t *testing.T) {
	mem := newMem()
	n := testNet(t, mem, nil)
	ctx := context.Background()
	if _, err := n.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: "env-a", EnvironmentId: "env-a", Ipv4: true}})); err != nil {
		t.Fatal(err)
	}
	attach := func(grants ...string) error {
		_, err := n.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: "env-a", WorkloadId: "sbx-1", Egress: &networkv1.EgressPolicy{Allowlist: true, GrantDomains: grants}}))
		return err
	}
	if err := attach("repo.example.com"); err != nil {
		t.Fatal(err)
	}
	mem.ruleErr = errors.New("killed")
	if attach() == nil {
		t.Fatal("it says that all is well")
	}
	mem.ruleErr = nil
	if err := attach(); err != nil {
		t.Fatal(err)
	}
	for _, as := range n.atts {
		if as.cut != 2 || !strings.Contains(mem.script, "0xff != 2") {
			t.Errorf("number %d", as.cut)
		}
	}
}

// All workloads share the set of what names opened, so one granted name cannot fill it, however it is written and
// however long its answers hold. What is on the list has no such limit, and does not count.
func TestGrantOpensFew(t *testing.T) {
	p := &networkv1.EgressPolicy{Allowlist: true, AllowDomains: []string{"registry.example.com"}, GrantDomains: []string{"repo.example.com"}}
	as := &attState{a: &networkv1.Attachment{Egress: p}}
	client := netip.MustParseAddr("10.89.0.2")
	for i, c := range []struct {
		name     string
		ttl      uint32
		from, to int
		want     int
	}{
		{"repo.example.com.", 60, 0, 2, 2},
		{"repo.example.com.", 60, 1, 5, 2},
		{"Repo.Example.com.", 60, 0, 3, 3},
		{"repo.example.com.", 0, 0, 3, 3}, // shorter than what is open
		{"repo.example.com.", 60, 9, 10, 0},
		{"registry.example.com.", 60, 20, 25, 5},
		{"registry.example.com.", 60, 0, 25, 25}, // more than is remembered
		{"repo.example.com.", 60, 9, 10, 0},
	} {
		got := 0
		for x := c.from; x < c.to; x++ {
			got += len(as.led(answersFor(answerA(c.name, c.ttl, "93.184.0."+strconv.Itoa(x)), []string{"repo.example.com", "registry.example.com"}, client, 0, time.Hour), 3, 10))
		}
		if got != c.want {
			t.Errorf("%d: %d addresses open, not %d", i, got, c.want)
		}
	}
}

func TestForgetScript(t *testing.T) {
	a, b := netip.MustParseAddr("10.89.0.2"), netip.MustParseAddr("93.184.215.14")
	listed := []byte(`{"nftables": [{"metainfo": {"version": "1.0.9", "release_name": "Old Doc Yak #3", "json_schema_version": 1}},
	{"set": {"family": "inet", "name": "egdns4", "table": "t", "type": ["ipv4_addr", "ipv4_addr"], "handle": 9, "size": 65535, "flags": ["timeout"], "elem": [
	{"elem": {"val": {"concat": ["10.89.0.2", "93.184.215.14"]}, "timeout": 60, "expires": 58}},
	{"elem": {"val": {"concat": ["10.89.0.2", "93.184.215.15"]}, "timeout": 60, "expires": 1}},
	{"elem": {"val": {"concat": ["10.89.0.3", "93.184.215.15"]}, "timeout": 60, "expires": 58}}]}}]}`)
	want := "add element inet t egdns4 { 10.89.0.2 . 93.184.215.15 timeout 1s }\ndelete element inet t egdns4 { 10.89.0.2 . 93.184.215.15 }\n"
	if got, err := forgetScript("t", listed, []netip.Addr{a}, map[netip.Addr]bool{b: true}); err != nil || got != want {
		t.Errorf("%q %v", got, err)
	}
	if got, err := forgetScript("t", []byte(`{"nftables": [{"set": {"name": "egdns4", "table": "t"}}]}`), []netip.Addr{a}, nil); err != nil || got != "" {
		t.Errorf("nothing learned: %q %v", got, err)
	}
	if _, err := forgetScript("t", []byte(`{"nftables": [{"set": {"name": "egdns4", "elem": ["10.89.0.2"]}}]}`), []netip.Addr{a}, nil); err == nil {
		t.Error("what it cannot read may stay open, and it says nothing")
	}
}

func TestAnswersFor(t *testing.T) {
	resp := func(name string, ttl uint32) []byte { return answerA(name, ttl, "192.0.2.5") }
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
