package nodes

import (
	"cmp"
	"context"
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/nodes/nodetest"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
	"github.com/lu2000luk/kild/gen/kild/node/v1/nodev1connect"
)

// TCP or HTTP (D426, D429): what a new command uses, what TCP needs behind a
// tunnel, and a machine whose TCP is blocked. How a node goes over and back with a
// real agent is in core/agent.

// bothWays is a rig that machines reach over TCP and through the proxy.
func bothWays(t *testing.T, change ...func(*Options)) (*rig, *nodetest.Front) {
	t.Helper()
	r, f := tunnelled(t, append([]func(*Options){func(o *Options) { o.Proxied = nil }}, change...)...)
	r.set("cluster.listen", "")
	r.set("cluster.advertise", "127.0.0.1")
	return r, f
}

// by makes a command for one way.
func (r *rig) by(name string, v Via) *JoinToken {
	r.t.Helper()
	tok, err := r.s.CreateToken(r.ctx, NewToken{Name: name, Via: v})
	must(r.t, err)
	return tok
}

// problemOf checks which problem err is.
func problemOf(t *testing.T, err error, status int, code string) *Problem {
	t.Helper()
	var p *Problem
	if !errors.As(err, &p) || p.Status != status || p.Code != code {
		t.Fatalf("want %d %s, got %v", status, code, err)
	}
	return p
}

// report says at the proxy's address that TCP does not get through, as an agent does.
func (m *machine) report(f *nodetest.Front, q *nodev1.ReportBlockedRequest) (*nodev1.ReportBlockedResponse, error) {
	c, err := m.dialer().Dial(m.r.ctx, []string{f.URL})
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	q.Address, q.BootId = cmp.Or(q.Address, m.r.addr()), m.boot
	res, err := nodev1connect.NewNodeServiceClient(&http.Client{Transport: link.Single(c)}, "http://"+link.ServerName).ReportBlocked(m.r.ctx, connect.NewRequest(q))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func (r *rig) portOpen() bool {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	return len(r.s.lis) > 0
}

// HTTP behind a tunnel or proxy, TCP otherwise, unless a direct address is known.
// No command names the tunnel, or the proxy, with a port by itself.
func TestPreselectedWay(t *testing.T) {
	const web, tcp, http = "https://kild.example.com", link.ViaTCP, link.ViaHTTP
	proxied, public, host := false, web, "kild.example.com"
	r := newRig(t, func(o *Options) {
		o.Host = func(context.Context) string { return host }
		o.Proxied = func(context.Context) bool { return proxied }
		o.Public = func(context.Context) string { return public }
	})
	r.set("cluster.https.check_interval", 0) // kild.example.com is nobody's
	port := ":" + r.s.port()
	for _, x := range []struct {
		what                      string
		proxied                   bool
		host, public, listen, set string
		off                       bool // cluster.https.enabled
		via                       string
		direct, web               []string
		asks                      bool
		udp                       []string // tried by the network between machines; nil: the direct ones
	}{
		{"reached directly", false, "192.168.1.5", "", "", "", false, tcp, []string{"192.168.1.5" + port}, nil, false, nil},
		{"behind a reverse proxy, wherever that is", false, "kild.example.com", web, "", "", false, http, nil, []string{web}, true, []string{"kild.example.com"}},
		{"behind a reverse proxy, its name set as a direct one", false, "kild.example.com", web, "", "kild.example.com", false, tcp, []string{"kild.example.com" + port}, []string{web}, false, nil},
		{"behind a tunnel", true, "kild.example.com", web, "", "", false, http, nil, []string{web}, true, nil},
		{"behind a tunnel, a direct address known", true, "kild.example.com", web, "", "100.64.0.7", false, tcp, []string{"100.64.0.7" + port}, []string{web}, false, nil},
		{"behind a tunnel, its own name set as the direct one", true, "kild.example.com", web, "", "kild.example.com:7443", false, http, nil, []string{web}, true, nil},
		{"behind a tunnel, everything set", true, "kild.example.com", web, "", "100.64.0.7, https://kild.example.com/, https://b.example.com:8443", false, tcp, []string{"100.64.0.7" + port}, []string{web, "https://b.example.com:8443"}, false, nil},
		{"only an https:// address set", false, "kild.example.com", web, "", "https://b.example.com", false, http, nil, []string{"https://b.example.com"}, true, []string{"kild.example.com"}},
		{"opened in its network, with a public name", false, "192.168.1.5", web, "", "", false, http, []string{"192.168.1.5" + port}, []string{web}, false, nil},
		{"with no port", false, "kild.example.com", web, "off", "", false, http, nil, []string{web}, false, []string{"kild.example.com"}},
		{"with no certificate anybody trusts", false, "kild.example.com", "", "", "", false, tcp, []string{"kild.example.com" + port}, nil, false, nil},
		{"with HTTP switched off", false, "kild.example.com", web, "", "", true, tcp, nil, nil, true, []string{"kild.example.com"}},
		{"behind a tunnel with HTTP switched off", true, "kild.example.com", web, "", "", true, tcp, nil, nil, true, nil},
		{"opened at localhost", false, "localhost", "", "", "", false, tcp, nil, nil, true, nil},
		{"opened at 127.0.0.1", false, "127.0.0.1", "", "", "", false, tcp, nil, nil, true, nil},
		{"an admin set such an address", false, "localhost", "", "", "127.0.0.1", false, tcp, []string{"127.0.0.1" + port}, nil, true, nil},
	} {
		proxied, public, host = x.proxied, x.public, x.host
		r.set("cluster.listen", x.listen)
		r.set("cluster.advertise", x.set)
		r.set("cluster.https.enabled", !x.off)
		l := r.s.Listener(r.ctx)
		a, b := l.Ways[0], l.Ways[1]
		if l.Via != x.via || a.Via != tcp || b.Via != http || !slices.Equal(a.Servers, x.direct) || !slices.Equal(b.Servers, x.web) || a.Asks != x.asks || b.Asks {
			t.Errorf("%s: %+v", x.what, l)
		}
		if (a.Problem == "") != (len(a.Servers) > 0 && !a.Asks) || (b.Problem == "") != (len(b.Servers) > 0) {
			t.Errorf("%s: what is in the way: TCP %q, HTTP %q", x.what, a.Problem, b.Problem)
		}
		// The network between machines tries UDP whatever is picked, also with no port for TCP.
		hosts := append([]string{}, x.udp...)
		for _, d := range x.direct {
			hosts = append(hosts, hostOf(d))
		}
		if got := r.s.Hosts(r.ctx); !slices.Equal(got, hosts) {
			t.Errorf("%s: UDP is tried at %v, want %v", x.what, got, hosts)
		}
	}
	// A node from before knows no https:// addresses, and is told none.
	r.set("cluster.advertise", "100.64.0.7,"+web)
	r.set("cluster.https.enabled", true)
	proxied, public, host = false, web, "kild.example.com"
	if got := r.s.told(&record{}, false); !slices.Equal(got, []string{"100.64.0.7" + port}) {
		t.Errorf("an old agent is told %v", got)
	}
	if got := r.s.told(&record{Direct: "192.168.1.5" + port}, true); !slices.Equal(got, []string{"192.168.1.5" + port, "100.64.0.7" + port, web}) {
		t.Errorf("the address somebody named for it does not come first: %v", got)
	}
	r.set("cluster.advertise", "")
	if got := r.s.told(&record{}, true); !slices.Equal(got, []string{web}) {
		t.Errorf("without a setting nodes are told %v", got)
	}
	if got := r.s.told(&record{}, false); len(got) != 0 {
		t.Errorf("without a setting an old agent is told %v", got)
	}
}

// Whatever is preselected, the one somebody picks is used, and the answer holds
// the command for both.
func TestPickedWayWins(t *testing.T) {
	r, f := bothWays(t, func(o *Options) { o.Host = func(context.Context) string { return "kild.test" } })
	r.set("cluster.advertise", "")
	if via := r.token("", "").Via; via != link.ViaHTTP {
		t.Fatal(via)
	}
	direct := []string{"kild.test:" + r.s.port()}
	if tok := r.by("", Via{Via: link.ViaTCP}); tok.Via != link.ViaTCP || !slices.Equal(tok.Servers, direct) || !slices.Equal(tok.Ways[0].Servers, direct) || !slices.Equal(tok.Ways[1].Servers, []string{f.URL}) {
		t.Fatalf("%+v", tok)
	}
	r.set("cluster.advertise", "kild.test")
	if via := r.token("", "").Via; via != link.ViaTCP {
		t.Fatal(via)
	}
	tok := r.by("", Via{Via: link.ViaHTTP})
	if tok.Via != link.ViaHTTP || !slices.Equal(tok.Servers, []string{f.URL}) || !slices.Equal(tok.Ways[0].Servers, direct) || !slices.Equal(tok.Ways[1].Servers, []string{f.URL}) {
		t.Fatalf("%+v", tok)
	}
	if l, err := r.s.Tokens(r.ctx); err != nil || len(l) != 4 || !slices.ContainsFunc(l, func(j JoinToken) bool { return j.ID == tok.ID && j.Via == link.ViaHTTP }) {
		t.Errorf("%+v %v", l, err)
	}
	r, f = tunnelled(t)
	r.set("cluster.listen", "")
	if via := r.token("", "").Via; via != link.ViaHTTP {
		t.Fatal(via)
	}
	if tok := r.by("", Via{Server: "192.168.1.5"}); tok.Via != link.ViaTCP || !slices.Equal(tok.Ways[1].Servers, []string{f.URL}) {
		t.Fatalf("an address of this server means TCP: %+v", tok)
	}
}

// TCP behind a tunnel: no command without an address other machines reach, and
// never one with the tunnel's name. The answer names this server's own addresses.
func TestTCPBehindTunnelNeedsAddress(t *testing.T) {
	r, _ := tunnelled(t, func(o *Options) {
		o.Host = func(context.Context) string { return "kild.example.com" }
		o.Own = func() []string { return []string{"192.168.1.5", "100.101.102.103", "203.0.113.7"} }
	})
	r.set("cluster.listen", "")
	_, err := r.s.CreateToken(r.ctx, NewToken{Via: Via{Via: link.ViaTCP}})
	p := problemOf(t, err, 422, "address_needed")
	for _, want := range []string{"tunnel or proxy, which does not carry TCP", "192.168.1.5 (in its network), 100.101.102.103 (Tailscale), 203.0.113.7 (public)", "kild nodes add --via tcp --at 192.168.1.5"} {
		if !strings.Contains(p.Detail, want) {
			t.Errorf("%q does not say %q", p.Detail, want)
		}
	}
	if strings.Contains(p.Detail, "kild.example.com") {
		t.Errorf("it names the tunnel's address: %s", p.Detail)
	}
	for typed, why := range map[string]string{
		"kild.example.com": "leads to the tunnel or proxy", "KILD.example.com:7443": "leads to the tunnel or proxy", "https://kild.example.com": "for web requests",
		"localhost": "what every machine calls itself", "[::1]:7443": "what every machine calls itself", "0.0.0.0": "what every machine calls itself", "bad host": "host",
	} {
		_, err := r.s.CreateToken(r.ctx, NewToken{Via: Via{Via: link.ViaTCP, Server: typed}})
		if p := problemOf(t, err, 422, "invalid"); !strings.Contains(p.Detail, why) {
			t.Errorf("%s: %s", typed, p.Detail)
		}
	}
	_, err = r.s.CreateToken(r.ctx, NewToken{Via: Via{Via: link.ViaHTTP, Server: "192.168.1.5"}})
	_ = problemOf(t, err, 422, "invalid")
	if l, _ := r.s.Tokens(r.ctx); len(l) != 0 || r.portOpen() {
		t.Errorf("%d commands were kept, the port is open: %v", len(l), r.portOpen())
	}

	set := func() string { return link.SetAdvertise.Get(r.cfg, config.Instance) }
	r.token("", "") // it opens the port, which is any free one here
	want := []string{"192.168.1.5:" + r.s.port()}
	tok := r.by("", Via{Via: link.ViaTCP, Server: "192.168.1.5"})
	if !slices.Equal(tok.Servers, want) || !slices.Equal(tok.Ways[0].Servers, want) || set() != "" {
		t.Fatalf("%+v, and the setting is %q", tok, set())
	}
	if l := r.s.Listener(r.ctx); l.Via != link.ViaHTTP || !l.Ways[0].Asks {
		t.Errorf("one command changed the others: %+v", l)
	}
	r.by("", Via{Via: link.ViaTCP, Server: "192.168.1.5", Keep: true})
	if l := r.s.Listener(r.ctx); set() != "192.168.1.5" || l.Via != link.ViaTCP || l.Ways[0].Asks {
		t.Errorf("kept as %q: %+v", set(), l)
	}
	r.by("", Via{Via: link.ViaTCP}) // needs none any more
	r.by("", Via{Server: "100.101.102.103:9000", Keep: true})
	if set() != "100.101.102.103:9000, 192.168.1.5" {
		t.Errorf("the newest comes first: %q", set())
	}

	// A setting this Kild may not write: no command is made, and it says who holds it.
	t.Setenv("KILD_CLUSTER_ADVERTISE", "100.64.0.7")
	had, _ := r.s.Tokens(r.ctx)
	_, err = r.s.CreateToken(r.ctx, NewToken{Via: Via{Server: "192.168.1.6", Keep: true}})
	if p := problemOf(t, err, 409, "conflict"); !strings.Contains(p.Detail, "cluster.advertise is locked by KILD_CLUSTER_ADVERTISE. No command was made") {
		t.Error(p.Detail)
	}
	if l, _ := r.s.Tokens(r.ctx); len(l) != len(had) {
		t.Errorf("%d commands, there were %d", len(l), len(had))
	}
}

// What a server has for addresses, by who reaches them.
func TestOwnAddresses(t *testing.T) {
	var all []string
	r := newRig(t, func(o *Options) { o.Own = func() []string { return all } })
	r.set("cluster.listen.default", ":7443")
	for _, x := range []struct {
		own    []string
		listen string
		want   string
	}{
		{[]string{"203.0.113.7", "100.101.102.103", "10.0.0.5", "192.168.1.5", "fe80::1", "127.0.0.1", "::1", "fd00::5"}, "", "10.0.0.5 lan, 192.168.1.5 lan, 100.101.102.103 tailscale, 203.0.113.7 public"},
		{[]string{"2001:db8::7", "fd7a:115c:a1e0::5", "fd00::5"}, "", "fd00::5 lan, fd7a:115c:a1e0::5 tailscale, 2001:db8::7 public"},
		{[]string{"203.0.113.7", "10.0.0.5"}, "10.0.0.5:7443", "10.0.0.5 lan"}, // it listens on no other
		{nil, "", ""},
	} {
		all = x.own
		r.set("cluster.listen", x.listen)
		var got []string
		for _, a := range r.s.own() {
			got = append(got, a.Address+" "+a.Kind)
		}
		if strings.Join(got, ", ") != x.want {
			t.Errorf("%v: %v", x.own, got)
		}
	}
}

// The port is taken. A command for TCP is refused with the reason, one for HTTP
// works, and the page says it only while somebody would miss the port.
func TestPortTakenButHTTP(t *testing.T) {
	r, f := bothWays(t, func(o *Options) { o.PortOwner = func(string) string { return "nginx (pid 812)" } })
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer func() { _ = taken.Close() }()
	r.set("cluster.listen", taken.Addr().String())
	_, err = r.s.CreateToken(r.ctx, NewToken{Via: Via{Via: link.ViaTCP}})
	if p := problemOf(t, err, 409, "node_address_closed"); !strings.Contains(p.Detail, "nginx (pid 812)") {
		t.Error(p.Detail)
	}
	r.set("cluster.advertise", "")
	r.joinedThrough("berlin-1", f)
	l := r.s.Listener(r.ctx)
	if l.Via != link.ViaHTTP || !l.Open || l.Error != "" || l.Warning != "" {
		t.Fatalf("%+v", l)
	}
	for _, w := range []Way{l.Ways[0], r.by("", Via{}).Ways[0]} { // nor is anybody given a command for TCP
		if len(w.Servers) != 0 || w.Asks || !strings.Contains(w.Problem, "nginx (pid 812)") {
			t.Errorf("%+v", w)
		}
	}
	if why := r.s.Trouble(r.ctx); why != "" {
		t.Errorf("nobody uses the port: %s", why)
	}
}

// What this server took away itself is not blamed on the network: its page names
// the setting or the program on the port. While it is connected that is a warning.
func TestOwnWayShut(t *testing.T) {
	r, f := bothWays(t, func(o *Options) { o.PortOwner = func(string) string { return "nginx (pid 812)" } })
	m, cut := r.joined("tcp-1")
	_, cutWeb := r.joinedThrough("web-1", f)
	_, err := r.machine("late").join(r.by("late-1", Via{Via: link.ViaTCP}).Token) // it has not connected yet
	must(t, err)
	if why := r.s.Trouble(r.ctx); why != "" { // also asked on the server itself, which has no address for others there
		t.Errorf("healthy, and it says %s", why)
	}
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer func() { _ = taken.Close() }()

	const off, noHTTP = "TCP is switched off for nodes. Turn it on: kild config set cluster.listen :7443", "HTTP is switched off for nodes. Turn it on: kild config set cluster.https.enabled true"
	r.set("cluster.https.enabled", false)
	if n := r.node("web-1"); n.State != StateReady || len(n.Warnings) != 1 || !strings.HasSuffix(n.Warnings[0], noHTTP) {
		t.Errorf("%s: %q", n.State, n.Warnings)
	}
	cut()
	cutWeb()
	eventually(t, "both are away", func() bool { return r.node("tcp-1").Stale && r.node("web-1").Stale })
	r.advance(6 * time.Second)
	if n := r.node("web-1"); n.State != StateUnreachable || !strings.HasPrefix(n.Detail, noHTTP+". What runs on it keeps running") {
		t.Errorf("%s: %s", n.State, n.Detail)
	}
	r.set("cluster.https.enabled", true)
	for listen, why := range map[string]string{link.ListenOff: off, taken.Addr().String(): "nginx (pid 812)"} {
		r.set("cluster.listen", listen)
		r.s.syncListener(r.ctx)
		_, err := m.report(f, &nodev1.ReportBlockedRequest{Kind: "timeout", Address: "127.0.0.1:" + r.s.port(), Waits: true})
		must(t, err)
		if n := r.node("tcp-1"); n.Blocked == nil || !strings.Contains(n.Blocked.Reason, why) || n.Blocked.Command != "" || !strings.Contains(n.Detail, why) {
			t.Errorf("%s: %+v, %s", listen, n.Blocked, n.Detail)
		}
		if n := r.node("late-1"); n.State != StateJoining || !strings.Contains(n.Detail, why) || strings.Contains(n.Detail, "What runs") {
			t.Errorf("%s: %s, %s", listen, n.State, n.Detail)
		}
		if got := r.s.Trouble(r.ctx); !strings.Contains(got, why) {
			t.Errorf("%s: it says %q", listen, got)
		}
	}
}

// A machine runs the command for TCP and does not get through. The command says
// so, somebody picks HTTP, and the machine goes on with the same command.
func TestBlockedMachineGoesOn(t *testing.T) {
	var events atomic.Int32
	r, f := bothWays(t, func(o *Options) { o.Publish = func(domain.Event) { events.Add(1) } })
	tok := r.by("berlin-1", Via{Via: link.ViaTCP})
	key, err := link.ParseToken(tok.Token)
	must(t, err)
	m := r.machine("a")
	m.root = key.RootHash
	ask := func() (bool, error) {
		res, err := m.report(f, &nodev1.ReportBlockedRequest{TokenId: key.ID, Secret: key.Secret, Hostname: "edge\x1b[31m-2", Kind: "timeout", Waits: true})
		return res.GetUseHttp(), err
	}
	_, err = r.s.SetTokenVia(r.ctx, tok.ID, link.ViaHTTP)
	if p := problemOf(t, err, 409, "conflict"); !strings.Contains(p.Detail, "kild nodes add --via http") {
		t.Error(p.Detail)
	}
	if over, err := ask(); err != nil || over {
		t.Fatalf("it goes over alone: %v %v", over, err)
	}
	got, err := r.s.Token(r.ctx, tok.ID)
	must(t, err)
	b, port := got.Blocked, r.s.port()
	if b == nil || b.Hostname != "edge[31m-2" || !b.Waits || b.Switches || b.Command != "sudo ufw allow "+port+"/tcp" || !strings.Contains(b.Reason, "127.0.0.1:"+port+" does not answer") {
		t.Fatalf("%+v", b)
	}
	// Nobody vouches for that machine: an admin would run the command, and believe the rest.
	r.set("cluster.advertise", "127.0.0.1, nat.example.com:4443")
	for said, shown := range map[string]string{
		"203.0.113.7:" + port: "203.0.113.7:" + port, "nat.example.com:4443": "nat.example.com:4443", "203.0.113.7:4443": "203.0.113.7:4443",
		"192.168.1.5:5432": "this server's address", "evil.example.com:" + port: "this server's address", "https://evil.example.com": "this server's address", "x; reboot": "this server's address",
	} {
		_, err := m.report(f, &nodev1.ReportBlockedRequest{TokenId: key.ID, Secret: key.Secret, Address: said, Kind: "timeout"})
		must(t, err)
		if b := r.s.blockedAt(tok.ID); !strings.HasPrefix(b.Reason, shown+" does not answer") || b.Command != "sudo ufw allow "+port+"/tcp" {
			t.Errorf("it said %q: %+v", said, b)
		}
	}
	// It stopped, as without a terminal. What somebody picks then is for the next time the command runs there.
	if got, err = r.s.SetTokenVia(r.ctx, tok.ID, link.ViaHTTP); err != nil || !got.Blocked.Switches || got.Blocked.Waits {
		t.Fatalf("%+v %v", got, err)
	}
	if over, err := ask(); err != nil || !over {
		t.Fatalf("the same command again: %v %v", over, err)
	}
	_, err = r.s.SetTokenVia(r.ctx, tok.ID, link.ViaTCP)
	must(t, err)
	before := events.Load()
	if got, err = r.s.SetTokenVia(r.ctx, tok.ID, link.ViaHTTP); err != nil || !got.Blocked.Switches {
		t.Fatalf("%+v %v", got, err)
	}
	if events.Load() == before {
		t.Error("other open dashboards do not hear of it")
	}
	if over, err := ask(); err != nil || !over {
		t.Fatalf("somebody picked HTTP: %v %v", over, err)
	}
	_, err = r.s.SetTokenVia(r.ctx, tok.ID, link.ViaTCP) // and changed their mind
	must(t, err)
	if over, err := ask(); err != nil || over {
		t.Fatalf("somebody picked TCP again: %v %v", over, err)
	}
	r.advance(time.Minute)
	if got, _ = r.s.Token(r.ctx, tok.ID); got.Blocked == nil || got.Blocked.Waits {
		t.Errorf("it said nothing for a minute: %+v", got.Blocked)
	}
	m.addr = f.URL
	_, err = m.join(tok.Token)
	must(t, err)
	if got, _ = r.s.Token(r.ctx, tok.ID); got.Blocked != nil || got.NodeID != m.id.NodeID {
		t.Errorf("%+v", got)
	}
	if n := len(r.audits("node.join_token.via")); n != 4 {
		t.Errorf("%d entries in the audit log", n)
	}
	_, err = r.s.SetTokenVia(r.ctx, tok.ID, link.ViaHTTP)
	_ = problemOf(t, err, 409, "conflict")

	// Whoever does not hold a token that works is counted like one that joins, and leaves nothing behind.
	r.set("cluster.join.max_attempts", 2)
	next := r.by("", Via{Via: link.ViaTCP})
	key, err = link.ParseToken(next.Token)
	must(t, err)
	right := key.Secret
	key.Secret = strings.Repeat("0", 64)
	stranger := "203.0.113.9"
	f.From.Store(&stranger)
	m.id = nil
	for _, code := range []string{"token_unknown", "token_unknown", "too_many_attempts"} {
		_, err := ask()
		refused(t, err, code)
	}
	key.Secret, stranger = right, "203.0.113.10"
	must(t, r.s.RevokeToken(r.ctx, next.ID))
	_, err = ask()
	refused(t, err, "token_revoked")
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	if len(r.s.asking) != 0 {
		t.Errorf("%d machines are kept", len(r.s.asking))
	}
}

// A node on TCP is cut off by a firewall. It stays on TCP, its page says why it is
// away, and it takes what somebody picks the next time it asks.
func TestBlockedNodeSaysSo(t *testing.T) {
	r, f := bothWays(t)
	m := r.machine("a")
	m.https = true
	_, err := m.join(r.by("berlin-1", Via{Via: link.ViaTCP}).Token)
	must(t, err)
	cut, err := m.connect(0)
	must(t, err)
	eventually(t, "ready", func() bool { return r.node("berlin-1").State == StateReady })
	ask := func() *nodev1.ReportBlockedResponse {
		t.Helper()
		res, err := m.report(f, &nodev1.ReportBlockedRequest{Kind: "refused", Waits: true})
		must(t, err)
		return res
	}
	if ask(); r.node("berlin-1").Blocked != nil {
		t.Error("blocked although it is connected")
	}
	cut()
	eventually(t, "it is away", func() bool { return r.node("berlin-1").Stale })
	r.advance(6 * time.Second)
	if res := ask(); res.UseHttp || !slices.Equal(res.ServerAddresses, []string{r.addr(), f.URL}) {
		t.Fatalf("it goes over alone: %v", res)
	}
	n := r.node("berlin-1")
	if n.State != StateUnreachable || n.Via != link.ViaTCP || n.Blocked == nil || n.Blocked.Switches || n.Steps[2].State != "failed" ||
		!strings.Contains(n.Detail, "TCP does not get through: 127.0.0.1:"+r.s.port()+" refused the connection") || !strings.Contains(n.Detail, "kild nodes set berlin-1 --via http") {
		t.Fatalf("%+v", n)
	}
	// Everybody who can sign in sees why a machine takes no work, and only admins its addresses.
	if l, _ := r.s.Places(); len(l) != 1 || l[0].Out != "It is unreachable: TCP does not get through to it" {
		t.Errorf("%+v", l)
	}
	if _, err := r.s.Usable("berlin-1"); strings.Contains(problemOf(t, err, 409, "node_not_usable").Detail, "127.0.0.1") {
		t.Error(err)
	}
	if p := problemOf(t, r.s.SetVia(r.ctx, "berlin-1", Via{Via: link.ViaTCP, Server: "192.168.1.5", Keep: true}), 409, "conflict"); !strings.Contains(p.Detail, "nobody knows whether 192.168.1.5:") || r.node("berlin-1").Blocked.Switches {
		t.Error(p.Detail)
	}
	must(t, r.s.SetVia(r.ctx, "berlin-1", Via{Via: link.ViaHTTP}))
	if n := r.node("berlin-1"); !n.Blocked.Switches || !strings.Contains(n.Detail, "the next time it asks") || n.Via != link.ViaTCP {
		t.Errorf("%+v", n)
	}
	if res := ask(); !res.UseHttp || res.ServerAddresses[0] != f.URL {
		t.Fatalf("%v", res)
	}
	m.addr = f.URL
	_, err = m.connect(0)
	must(t, err)
	if n := r.node("berlin-1"); n.Via != link.ViaHTTP || n.Blocked != nil || n.Stale {
		t.Errorf("%+v", n)
	}
	if n := len(r.audits("node.via")); n != 1 {
		t.Errorf("%d entries in the audit log", n)
	}

	// Another address for TCP is taken the same way.
	cut, err = m.connect(0)
	must(t, err)
	must(t, r.s.update(r.ctx, m.id.NodeID, func(rec *record) error { rec.HTTPS = false; return nil }))
	cut()
	eventually(t, "it is away again", func() bool { return r.node("berlin-1").Stale })
	r.advance(6 * time.Second)
	ask()
	must(t, r.s.SetVia(r.ctx, "berlin-1", Via{Via: link.ViaTCP, Server: "192.168.1.5"}))
	if res := ask(); res.UseHttp || res.ServerAddresses[0] != "192.168.1.5:"+r.s.port() || r.node("berlin-1").Direct != "192.168.1.5:"+r.s.port() {
		t.Errorf("%v", res)
	}
	if !r.node("berlin-1").Blocked.Switches {
		t.Error("nothing says that it takes the new address")
	}
	// That one does not work either: its page says why again, and offers HTTP.
	if ask(); r.node("berlin-1").Blocked.Switches {
		t.Error("it still says that it takes the new address")
	}
	// It says nothing any more: no old story on its page, and nobody to ask.
	r.advance(5 * time.Minute)
	if n := r.node("berlin-1"); n.Blocked != nil || n.State != StateUnreachable {
		t.Errorf("%+v", n)
	}
	_ = problemOf(t, r.s.SetVia(r.ctx, "berlin-1", Via{Via: link.ViaHTTP}), 503, "node_unreachable")
}

// What somebody picks for a node that is away also counts when its old way works
// again before it asks: it is told as soon as it is back, and its page says when that
// came to nothing. So it is when a connection ends before the node answered.
func TestPickedThenBack(t *testing.T) {
	r, f := bothWays(t)
	r.set("cluster.https.check_interval", 0)
	m := r.machine("a")
	m.https = true
	_, err := m.join(r.by("berlin-1", Via{Via: link.ViaTCP}).Token)
	must(t, err)
	asked := make(chan *nodev1.SetViaRequest, 8)
	answer := func(err error) {
		f := func(q *nodev1.SetViaRequest) error { asked <- q; return err }
		m.goOver.Store(&f)
	}
	told := func(what string, http bool, first string) {
		t.Helper()
		select {
		case q := <-asked:
			if q.Http != http || q.ServerAddresses[0] != first {
				t.Fatalf("%s: %v", what, q)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: it was told nothing", what)
		}
	}
	away := func(cut func()) {
		t.Helper()
		cut()
		eventually(t, "it is away", func() bool { return r.node("berlin-1").Stale })
		r.advance(6 * time.Second)
		_, err := m.report(f, &nodev1.ReportBlockedRequest{Kind: "refused", Waits: true})
		must(t, err)
	}
	back := func() func() {
		t.Helper()
		cut, err := m.connect(0)
		must(t, err)
		return cut
	}

	away(back())
	must(t, r.s.SetVia(r.ctx, "berlin-1", Via{Via: link.ViaHTTP}))
	answer(connect.NewError(connect.CodeFailedPrecondition, errors.New("a login page is in front")))
	cut := back()
	told("back over TCP", true, f.URL)
	eventually(t, "its page says why it stays", func() bool {
		n := r.node("berlin-1")
		return n.Via == link.ViaTCP && len(n.Warnings) == 1 && n.Warnings[0] == "It stays on TCP. Node berlin-1 tried HTTP first, so nothing changed. It says: a login page is in front"
	})
	away(cut)
	must(t, r.s.SetVia(r.ctx, "berlin-1", Via{Via: link.ViaTCP, Server: "192.168.1.5"}))
	answer(nil)
	cut = back()
	told("back at the old address", false, "192.168.1.5:"+r.s.port())
	eventually(t, "the warning is over", func() bool { return len(r.node("berlin-1").Warnings) == 0 })
	if told := *m.told.Load(); told[0] != "192.168.1.5:"+r.s.port() {
		t.Errorf("it is told %v", told)
	}

	// Its connection ends before it answers.
	lost := func(q *nodev1.SetViaRequest) error { asked <- q; cut(); return nil }
	m.goOver.Store(&lost)
	if p := problemOf(t, r.s.SetVia(r.ctx, "berlin-1", Via{Via: link.ViaHTTP}), 502, "node_outcome_unknown"); strings.Contains(p.Detail, "nothing changed") || !strings.Contains(p.Detail, "tells it again as soon as it is back") {
		t.Error(p.Detail)
	}
	told("the first time", true, f.URL)
	eventually(t, "it is away", func() bool { return r.node("berlin-1").Stale })
	answer(nil)
	back()
	told("and again", true, f.URL)
	eventually(t, "it is saved", func() bool { return r.node("berlin-1").Via == link.ViaHTTP })
}

// Two picks at once: the node is told one after the other, and keeps the last one. An
// older one that still waits for its turn is over.
func TestNewestPickCounts(t *testing.T) {
	r, _ := bothWays(t)
	r.set("cluster.https.check_interval", 0)
	m := r.machine("a")
	m.https = true
	_, err := m.join(r.by("berlin-1", Via{Via: link.ViaTCP}).Token)
	must(t, err)
	_, err = m.connect(0)
	must(t, err)
	asked, answer, done := make(chan bool, 4), make(chan struct{}), make(chan error, 2)
	slow := func(q *nodev1.SetViaRequest) error { asked <- q.Http; <-answer; return nil }
	m.goOver.Store(&slow)
	pick := func(v Via) { done <- r.s.SetVia(r.ctx, "berlin-1", v) }
	go pick(Via{Via: link.ViaTCP, Server: "192.168.1.5"})
	if <-asked {
		t.Fatal("it is told HTTP first")
	}
	go pick(Via{Via: link.ViaHTTP})
	select {
	case <-asked:
		t.Fatal("it is told two ways at once")
	case <-time.After(100 * time.Millisecond):
	}
	close(answer)
	must(t, <-done)
	must(t, <-done)
	if http := <-asked; !http || r.node("berlin-1").Via != link.ViaHTTP {
		t.Errorf("it keeps the older one: %+v", r.node("berlin-1"))
	}

	mem, err := r.s.find("berlin-1")
	must(t, err)
	r.s.mu.Lock()
	conn := r.s.first(mem)
	r.s.mu.Unlock()
	r.s.honour(r.ctx, mem, conn, &wish{via: link.ViaTCP})
	if len(asked) != 0 || r.node("berlin-1").Via != link.ViaHTTP {
		t.Error("the older one came back")
	}
}

// A firewall that lets a connection through and cuts it soon after: the node is
// never away for long, so its page warns, and picking HTTP works all the same.
func TestConnectionBreaksOff(t *testing.T) {
	r, f := bothWays(t)
	m, cut := r.joined("berlin-1")
	cut()
	eventually(t, "it is away", func() bool { return r.node("berlin-1").Stale })
	_, err := m.report(f, &nodev1.ReportBlockedRequest{Kind: "cut", Waits: true})
	must(t, err)
	n := r.node("berlin-1")
	if want := "breaks off again and again: 127.0.0.1:" + r.s.port() + " took the connection and then ended it, as some firewalls do. If that goes on, use HTTP instead: kild nodes set berlin-1 --via http"; n.Blocked != nil || n.State != StateReady || len(n.Warnings) != 1 || !strings.HasSuffix(n.Warnings[0], want) {
		t.Errorf("%+v", n)
	}
	must(t, r.s.SetVia(r.ctx, "berlin-1", Via{Via: link.ViaHTTP}))
	if res, err := m.report(f, &nodev1.ReportBlockedRequest{Kind: "cut", Waits: true}); err != nil || !res.UseHttp {
		t.Errorf("%v %v", res, err)
	}
	r.advance(6 * time.Second) // now it is
	if n := r.node("berlin-1"); n.Blocked == nil || n.State != StateUnreachable || len(n.Warnings) != 0 {
		t.Errorf("%+v", n)
	}
	r.advance(5 * time.Minute)
	if n := r.node("berlin-1"); n.Blocked != nil || len(n.Warnings) != 0 {
		t.Errorf("an old story: %+v", n)
	}
}

// cluster.https.fallback, which is off: with it a node goes over alone.
func TestFallbackIsASetting(t *testing.T) {
	r, f := bothWays(t)
	if link.SetFallback.Get(r.cfg, config.Instance) {
		t.Fatal("it is on")
	}
	m, cut := r.joined("berlin-1")
	cut()
	eventually(t, "it is away", func() bool { return r.node("berlin-1").Stale })
	r.set("cluster.https.fallback", true)
	for range 2 {
		if res, err := m.report(f, &nodev1.ReportBlockedRequest{Kind: "timeout"}); err != nil || !res.UseHttp {
			t.Fatal(res, err)
		}
	}
	if n := len(r.audits("node.via")); n != 1 {
		t.Errorf("%d entries in the audit log", n)
	}
	tok := r.by("", Via{Via: link.ViaTCP})
	key, err := link.ParseToken(tok.Token)
	must(t, err)
	x := r.machine("b")
	x.root = key.RootHash
	if res, err := x.report(f, &nodev1.ReportBlockedRequest{TokenId: key.ID, Secret: key.Secret, Kind: "timeout"}); err != nil || !res.UseHttp {
		t.Fatal(res, err)
	}
}

// The port is open while something uses TCP or may, and no longer.
func TestPortOnlyForTCP(t *testing.T) {
	r, f := bothWays(t)
	r.joined("direct-1")
	m, _ := r.joinedThrough("web-1", f)
	if !r.portOpen() {
		t.Fatal("closed although a node uses it")
	}
	_, err := r.s.Remove(r.ctx, "direct-1", RemoveLeave)
	must(t, err)
	eventually(t, "it is shut", func() bool { return !r.portOpen() })
	if m.listed(0) == nil || r.node("web-1").State != StateReady {
		t.Error("the node on HTTP is gone")
	}
	r.token("", "")
	eventually(t, "a command opens it", r.portOpen)
}

// A try of another way takes nothing from the connection that is open, and only
// the machine that has it may try.
func TestTrialChangesNothing(t *testing.T) {
	r, f := bothWays(t)
	m, _ := r.joined("berlin-1")
	try := func(boot string) error {
		c, err := m.dialer().Dial(r.ctx, []string{f.URL})
		must(t, err)
		defer func() { _ = c.Close() }()
		tun, _, err := link.OpenTunnel(r.ctx, c, &nodev1.TunnelHello{BootId: boot, Https: true, Trial: true}, 5*time.Second)
		if err != nil {
			return err
		}
		mux := http.NewServeMux()
		mux.Handle(nodev1connect.NewNodeAgentServiceHandler(pulse{m: m}))
		_ = link.Serve(r.ctx, tun, mux, 5*time.Second, 10)
		return nil
	}
	before, beats := m.listed(0), m.beats.Load()
	must(t, try(m.boot))
	if n := r.node("berlin-1"); m.beats.Load() == beats || m.listed(0) != before || n.Via != link.ViaTCP || n.State != StateReady || n.Address != "127.0.0.1" {
		t.Errorf("%d calls, %+v", m.beats.Load()-beats, n)
	}
	refused(t, try("a copy of its disk"), "not_connected")
	if len(r.node("berlin-1").Warnings) != 0 {
		t.Error(r.node("berlin-1").Warnings)
	}
}

// An agent from before there was a choice stays where it is.
func TestOldAgentKeepsItsWay(t *testing.T) {
	r, _ := bothWays(t)
	r.joined("berlin-1") // it does not say that it knows both
	p := problemOf(t, r.s.SetVia(r.ctx, "berlin-1", Via{Via: link.ViaHTTP}), 409, "conflict")
	if !strings.Contains(p.Detail, "kild nodes update berlin-1") {
		t.Error(p.Detail)
	}
	must(t, r.s.SetVia(r.ctx, "berlin-1", Via{Via: link.ViaTCP})) // as it is
}
