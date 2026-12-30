package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/nodes/nodetest"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// A node keeps the way somebody picked for it, says when TCP does not get through,
// and goes over only when it is told to (D426, D429).

// gate is the way over TCP, with a firewall somebody can shut, or that cuts every
// connection after a while.
type gate struct {
	addr  string
	mu    sync.Mutex
	shut  bool
	mute  bool          // it takes connections and says nothing, as behind a tailnet's rules
	after time.Duration // 0: it does not
	open  map[net.Conn]struct{}
}

// newGate opens one at a free port of ip, in front of the server at to.
func newGate(t *testing.T, ip, to string) *gate {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	ok(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	g := &gate{addr: ln.Addr().String(), open: map[net.Conn]struct{}{}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", to)
			g.mu.Lock()
			if g.mute && err == nil {
				g.open[c] = struct{}{}
				_ = s.Close()
				g.mu.Unlock()
				continue
			}
			if g.shut || err != nil {
				_ = c.Close()
				if err == nil {
					_ = s.Close()
				}
				g.mu.Unlock()
				continue
			}
			g.open[c], g.open[s] = struct{}{}, struct{}{}
			if g.after > 0 {
				time.AfterFunc(g.after, func() { _ = c.Close(); _ = s.Close() })
			}
			g.mu.Unlock()
			for _, x := range [][2]net.Conn{{c, s}, {s, c}} {
				go func() {
					_, _ = io.Copy(x[0], x[1])
					_ = x[0].Close()
					g.mu.Lock()
					delete(g.open, x[0])
					g.mu.Unlock()
				}()
			}
		}
	}()
	return g
}

// twoWays is a server that a node reaches over TCP through a gate, and through a proxy.
func twoWays(t *testing.T) (*server, *gate, *nodetest.Front) {
	t.Helper()
	var f *nodetest.Front
	v := newServer(t, func(v *server) {
		f = v.front(t)
		v.public.Store(&f.URL)
	})
	g := newGate(t, "127.0.0.1", v.s.Listener(v.ctx).Address)
	v.set("cluster.advertise", g.addr) // the port behind the gate is told to nobody
	return v, g, f
}

func (g *gate) set(shut bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.shut = shut
	if shut {
		for c := range g.open {
			_ = c.Close()
		}
	}
}

func (g *gate) unused() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.open) == 0
}

func (v *server) newToken(via nodes.Via) *nodes.JoinToken {
	v.t.Helper()
	tok, err := v.s.CreateToken(v.ctx, nodes.NewToken{Via: via})
	ok(v.t, err)
	return tok
}

// overTCP makes a node that is connected through the gate, and knows the
// dashboard's address, as after the command for TCP.
func (v *server) overTCP(g *gate, f *nodetest.Front) (*box, *link.Identity, func()) {
	v.t.Helper()
	b, id, stop := v.joinBy(v.newToken(nodes.Via{Via: link.ViaTCP}).Token, []string{g.addr, f.URL})
	if s := b.r.link(); s.Server != g.addr || v.node(id.NodeID).Via != link.ViaTCP {
		v.t.Fatalf("it says %+v", s)
	}
	return b, id, stop
}

func saved(t *testing.T, b *box) (id *link.Identity) {
	t.Helper()
	eventually(t, "its identity is read", func() (ok bool) { // Windows refuses that while the agent writes it
		var err error
		id, err = Identity(b.cfg)
		return err == nil
	})
	return id
}

// It goes over to HTTP and back to TCP, without being added again: calls that run
// go on, it stays one node, and a restarted agent uses what was picked last.
func TestChangeOfWay(t *testing.T) {
	v, g, f := twoWays(t)
	b, id, stop := v.overTCP(g, f)
	b.api.release = make(chan struct{})
	res := make(chan error, 1)
	go func() { res <- v.info(id.NodeID) }()
	eventually(t, "the call runs", func() bool { return b.api.calls.Load() == 1 })

	// The server does not know the dashboard's address, as after a restart, and the node does.
	v.public.Store(new(string))
	ok(t, v.s.SetVia(v.ctx, id.NodeID, nodes.Via{Via: link.ViaHTTP}))
	eventually(t, "it uses HTTP", func() bool { return v.node(id.NodeID).Via == link.ViaHTTP && b.r.link().Server == f.URL })
	select {
	case err := <-res:
		t.Fatalf("the call was cut: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(b.api.release)
	ok(t, <-res)
	if x := saved(t, b); x.Way() != link.ViaHTTP {
		t.Fatalf("%+v", x)
	}
	stop()
	b.run(t)
	eventually(t, "connected again", func() bool { return b.state() == "connected" && v.info(id.NodeID) == nil })
	if s := b.r.link().Server; s != f.URL {
		t.Errorf("after a restart it uses %s", s)
	}

	// Back, and the same for an address that others reach directly.
	v.set("cluster.advertise", "")
	ok(t, v.s.SetVia(v.ctx, id.NodeID, nodes.Via{Via: link.ViaTCP}))
	eventually(t, "it uses TCP", func() bool {
		return v.node(id.NodeID).Via == link.ViaTCP && v.info(id.NodeID) == nil && !link.HTTPS(b.r.link().Server)
	})
	if x := saved(t, b); x.Way() != link.ViaTCP {
		t.Fatalf("%+v", x)
	}
	if l, err := v.s.List(v.ctx); err != nil || len(l) != 1 || len(l[0].Warnings) != 0 {
		t.Fatalf("%+v %v", l, err)
	}
}

// The new way does not work: the node stays on the old one, connections and all,
// and the answer says why.
func TestChangeThatFailsGoesBack(t *testing.T) {
	v, g, f := twoWays(t)
	b, id, _ := v.overTCP(g, f)
	login := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://auth.example.com/", http.StatusFound)
	})
	f.Answer.Store(&login)
	fails := func(via nodes.Via, stays, why string) {
		t.Helper()
		before := b.r.link().Server
		var p *nodes.Problem
		if err := v.s.SetVia(v.ctx, id.NodeID, via); !errors.As(err, &p) || p.Code != "way_failed" || p.Title != "It stays on "+strings.ToUpper(stays) || !strings.Contains(p.Detail, why) {
			t.Fatalf("%+v: %v", via, err)
		}
		if n := v.node(id.NodeID); n.Via != stays || n.State != nodes.StateReady || n.Direct != "" || b.r.link().Server != before || saved(t, b).Way() != stays || v.info(id.NodeID) != nil {
			t.Fatalf("%+v: it is %s over %s", via, n.State, n.Via)
		}
	}
	fails(nodes.Via{Via: link.ViaHTTP}, link.ViaTCP, "asks for a login at auth.example.com")
	f.Answer.Store(nil)
	ok(t, v.s.SetVia(v.ctx, id.NodeID, nodes.Via{Via: link.ViaHTTP}))
	eventually(t, "it uses HTTP", func() bool { return v.node(id.NodeID).Via == link.ViaHTTP && b.r.link().Server == f.URL })

	free, err := net.Listen("tcp", "0.0.0.0:0")
	ok(t, err)
	_, port, _ := net.SplitHostPort(free.Addr().String())
	ok(t, free.Close())
	dead := ""
	for _, a := range ownAddresses(t) { // not loopback: every machine calls itself that
		dead = net.JoinHostPort(a, port)
	}
	if dead == "" {
		t.Skip("this machine has no address but loopback")
	}
	fails(nodes.Via{Via: link.ViaTCP, Server: dead, Keep: true}, link.ViaHTTP, dead)
	if kept := link.SetAdvertise.Get(v.cfg, config.Instance); kept != g.addr {
		t.Errorf("an address that does not work was kept: %s", kept)
	}
}

func ownAddresses(t *testing.T) (out []string) {
	t.Helper()
	all, err := net.InterfaceAddrs()
	ok(t, err)
	for _, a := range all {
		if n, is := a.(*net.IPNet); is && n.IP.To4() != nil && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			out = append(out, n.IP.String())
		}
	}
	return out
}

// The address somebody names for a node is the one it uses from then on, also after
// a restart and with another one in cluster.advertise. So is the one in a command.
func TestNamedAddressIsUsed(t *testing.T) {
	v, g, f := twoWays(t)
	ips := ownAddresses(t)
	if len(ips) == 0 {
		t.Skip("this machine has no address but loopback")
	}
	lan := newGate(t, ips[0], v.s.Listener(v.ctx).Address)
	uses := func(b *box, id *link.Identity) {
		t.Helper()
		eventually(t, "it uses the named address and no other", func() bool {
			return b.r.link().GetServer() == lan.addr && g.unused() && v.node(id.NodeID).Direct == lan.addr && v.info(id.NodeID) == nil
		})
	}
	b, id, stop := v.overTCP(g, f)
	ok(t, v.s.SetVia(v.ctx, id.NodeID, nodes.Via{Via: link.ViaTCP, Server: lan.addr}))
	uses(b, id)
	stop()
	eventually(t, "it is away", func() bool { return v.node(id.NodeID).Stale })
	b.run(t)
	uses(b, id)

	c, id, _ := v.joinBy(v.newToken(nodes.Via{Via: link.ViaTCP, Server: lan.addr}).Token, []string{lan.addr, f.URL})
	uses(c, id)
}

// TCP that lets a connection through and cuts it soon after, again and again: the
// page says so and what to do, and doing it works.
func TestConnectionIsCutAgainAndAgain(t *testing.T) {
	v, g, f := twoWays(t)
	v.set("cluster.tunnel.connections", 1)
	b, id, _ := v.overTCP(g, f)
	g.mu.Lock()
	g.after = 50 * time.Millisecond
	g.mu.Unlock()
	g.set(true)
	g.set(false)
	eventually(t, "its page warns", func() bool {
		return slices.ContainsFunc(v.node(id.NodeID).Warnings, func(w string) bool {
			return strings.Contains(w, "breaks off again and again: "+g.addr+" took the connection and then ended it")
		})
	})
	var p *nodes.Problem // the call may be cut too: the node hears of it when it asks
	if err := v.s.SetVia(v.ctx, id.NodeID, nodes.Via{Via: link.ViaHTTP}); err != nil && (!errors.As(err, &p) || p.Code != "node_outcome_unknown") {
		t.Fatal(err)
	}
	eventually(t, "it uses HTTP", func() bool {
		n := v.node(id.NodeID)
		return n.Via == link.ViaHTTP && len(n.Warnings) == 0 && b.r.link().GetServer() == f.URL && v.info(id.NodeID) == nil
	})
}

// What ended a connection right after it was made: the server says no, it answers
// something else, or nothing came at all.
func TestCutOrAnswered(t *testing.T) {
	for want, err := range map[string]error{"cut": io.EOF, "other": fmt.Errorf("%w: it answered 500", link.ErrAnswer)} {
		var e *link.DialError
		if !errors.As(cut("203.0.113.7:7443", err), &e) || e.Kind != want || e.Addr != "203.0.113.7:7443" {
			t.Errorf("%v: %+v", err, e)
		}
	}
	if ref, is := link.RefusalOf(cut("203.0.113.7:7443", &link.Refused{Refusal: &nodev1.Refusal{Code: "removed"}})); !is || ref.Code != "removed" {
		t.Error("the server's no is lost")
	}
}

// Neither way ends in the other by itself, whatever works. With TCP blocked the
// node says why it is away, and comes back over TCP when that works again.
func TestNoSilentChangeOfWay(t *testing.T) {
	v, g, f := twoWays(t)
	v.set("cluster.tunnel.connections", 1) // a second one goes over a moment later, and stays where it is while it cannot
	b, id, _ := v.overTCP(g, f)
	opened := f.Opened.Load()
	g.set(true)
	eventually(t, "its page says that TCP is blocked", func() bool {
		n := v.node(id.NodeID)
		return n.Blocked != nil && n.State == nodes.StateUnreachable && strings.Contains(n.Blocked.Reason, g.addr)
	})
	time.Sleep(time.Second) // five times as long as it waits between two tries at most
	if n := v.node(id.NodeID); n.Via != link.ViaTCP || !n.Stale || b.state() != "connecting" || saved(t, b).Way() != link.ViaTCP {
		t.Fatalf("it went over alone: %+v, it says %s", n, b.state())
	}
	if f.Opened.Load() == opened {
		t.Error("nothing was said over HTTP")
	}
	g.set(false)
	eventually(t, "it is back over TCP", func() bool { return b.state() == "connected" && v.info(id.NodeID) == nil })
	if n := v.node(id.NodeID); n.Via != link.ViaTCP || n.Blocked != nil {
		t.Errorf("%+v", n)
	}

	// The same for HTTP, with TCP open beside it.
	ok(t, v.s.SetVia(v.ctx, id.NodeID, nodes.Via{Via: link.ViaHTTP}))
	eventually(t, "it uses HTTP", func() bool { return v.node(id.NodeID).Via == link.ViaHTTP && b.r.link().Server == f.URL && g.unused() }) // until the server let go of the TCP connection, the node is not away
	bad := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	f.Answer.Store(&bad)
	f.Cut()
	eventually(t, "it is away", func() bool { return b.state() == "connecting" && v.node(id.NodeID).Stale })
	time.Sleep(time.Second)
	if n := v.node(id.NodeID); n.Via != link.ViaHTTP || !n.Stale || b.state() != "connecting" {
		t.Fatalf("it went over alone: %+v, it says %s", n, b.state())
	}
	f.Answer.Store(nil)
	eventually(t, "it is back over HTTP", func() bool { return b.state() == "connected" && b.r.link().Server == f.URL })
}

// "Use HTTP instead" while TCP is blocked: the node hears of it the next time it
// asks, and connects. So it does alone where an admin set that.
func TestPickedWhileBlocked(t *testing.T) {
	v, g, f := twoWays(t)
	b, id, _ := v.overTCP(g, f)
	g.set(true)
	eventually(t, "its page says that TCP is blocked", func() bool { return v.node(id.NodeID).Blocked != nil })
	v.public.Store(new(string)) // it asks at the dashboard's address, so it knows that also when the server does not
	ok(t, v.s.SetVia(v.ctx, id.NodeID, nodes.Via{Via: link.ViaHTTP}))
	eventually(t, "it uses HTTP", func() bool { return v.node(id.NodeID).Via == link.ViaHTTP && v.info(id.NodeID) == nil })
	if saved(t, b).Way() != link.ViaHTTP {
		t.Error("it is not kept")
	}

	v.set("cluster.https.fallback", true)
	g.set(false)
	c, id, _ := v.overTCP(g, f)
	g.set(true)
	eventually(t, "it goes over alone", func() bool {
		return v.node(id.NodeID).Via == link.ViaHTTP && c.r.link().Server == f.URL && v.info(id.NodeID) == nil
	})
}

// Neither the server nor the node knows the dashboard's address: nothing changes,
// and the answer says what to set.
func TestOtherWayUnknown(t *testing.T) {
	v, g, _ := twoWays(t)
	v.public.Store(new(string))
	_, id, _ := v.joinBy(v.newToken(nodes.Via{Via: link.ViaTCP}).Token, []string{g.addr})
	var p *nodes.Problem
	if err := v.s.SetVia(v.ctx, id.NodeID, nodes.Via{Via: link.ViaHTTP}); !errors.As(err, &p) || p.Code != "way_closed" || !strings.Contains(p.Detail, "kild config set server.public_url https://") {
		t.Fatal(err)
	}
	if n := v.node(id.NodeID); n.Via != link.ViaTCP || v.info(id.NodeID) != nil {
		t.Errorf("%+v", n)
	}
}

// The command for TCP on a machine where that is blocked. At a terminal it waits
// for the port or for somebody who picks HTTP; without one it fails, and says how
// to go on. The token stays unused.
func TestJoinWhereTCPIsBlocked(t *testing.T) {
	v, g, f := twoWays(t)
	g.set(true)
	box := newBox(t)
	command := func() (JoinOptions, string) {
		tok := v.newToken(nodes.Via{Via: link.ViaTCP})
		return JoinOptions{Token: tok.Token, Via: link.ViaTCP, Servers: []string{g.addr, f.URL}, Separate: true}, tok.ID
	}
	blocked := func(id string) *nodes.Blocked { j, err := v.s.Token(v.ctx, id); ok(t, err); return j.Blocked }

	o, id := command()
	_, err := Reach(v.ctx, box.cfg, o, nil)
	if err == nil || !strings.Contains(err.Error(), g.addr) || !strings.Contains(err.Error(), "the same command with --via http") {
		t.Fatal(err)
	}
	if b := blocked(id); b == nil || b.Waits {
		t.Errorf("%+v", b)
	}

	wait := func(ctx context.Context, o JoinOptions) (chan string, chan string) {
		told, over := make(chan string, 1), make(chan string, 1)
		go func() {
			via, err := Reach(ctx, box.cfg, o, func(err error) { told <- err.Error() })
			if err != nil {
				via = "failed: " + err.Error()
			}
			over <- via
		}()
		if why := <-told; !strings.Contains(why, g.addr) {
			t.Fatal(why)
		}
		return told, over
	}
	ends := func(over chan string, want string) {
		t.Helper()
		select {
		case got := <-over:
			if !strings.Contains(got, want) {
				t.Fatalf("%s, want %s", got, want)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("it still waits")
		}
	}
	o, id = command()
	_, over := wait(v.ctx, o)
	eventually(t, "the command says so", func() bool { b := blocked(id); return b != nil && b.Waits })
	_, err = v.s.SetTokenVia(v.ctx, id, link.ViaHTTP)
	ok(t, err)
	ends(over, link.ViaHTTP)
	o.Via = link.ViaHTTP
	joined, err := Join(v.ctx, box.cfg, o)
	ok(t, err)
	if joined.Way() != link.ViaHTTP || !slices.Contains(joined.Servers, g.addr) {
		t.Errorf("%+v", joined)
	}

	o, _ = command()
	_, over = wait(v.ctx, o)
	g.set(false) // somebody opened the port
	ends(over, link.ViaTCP)
	g.set(true)

	o, id = command()
	_, over = wait(v.ctx, o)
	ok(t, v.s.RevokeToken(v.ctx, id))
	ends(over, "was revoked")

	o, _ = command()
	ctx, stop := context.WithCancel(v.ctx)
	_, over = wait(ctx, o)
	stop()
	ends(over, "canceled")

	// Neither way leads there.
	bad := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	f.Answer.Store(&bad)
	o, _ = command()
	if _, err := Reach(v.ctx, box.cfg, o, func(error) { t.Error("it waits for nothing") }); err == nil || !strings.Contains(err.Error(), "HTTP does not get through either") {
		t.Error(err)
	}
}

// What a command says and what it needs.
func TestWayOfACommand(t *testing.T) {
	for _, x := range []struct {
		via     string
		servers []string
		want    string
	}{
		{"", []string{"203.0.113.7"}, "tcp 203.0.113.7:7443"},
		{"", []string{"https://kild.example.com"}, "http https://kild.example.com"},
		{"tcp", []string{"https://kild.example.com", "10.0.0.1:9000"}, "tcp https://kild.example.com 10.0.0.1:9000"},
		{"http", []string{"10.0.0.1"}, "HTTP needs the address the dashboard opens with, such as --server https://kild.example.com"},
		{"tcp", []string{"https://kild.example.com"}, "TCP needs an address that leads straight to the server, such as --server 203.0.113.7"},
		{"tailscale", []string{"100.64.0.2", "https://kild.example.com"}, "tailscale 100.64.0.2:7443 https://kild.example.com"},
		{"tailscale", []string{"https://kild.example.com"}, "--via tailscale needs the server's address on the tailnet, such as --server 100.64.0.2"},
		{"udp", []string{"10.0.0.1"}, `"udp" is no way to connect. Give --via tcp, --via http or --via tailscale`},
	} {
		via, all, err := JoinOptions{Via: x.via, Servers: x.servers}.way()
		got := strings.Join(append([]string{via}, all...), " ")
		if err != nil {
			got = err.Error()
		}
		if got != x.want {
			t.Errorf("%s %v: %s", x.via, x.servers, got)
		}
	}
}
