package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/nodes/nodetest"
	"github.com/lu2000luk/kild/core/tailscale"
	"github.com/lu2000luk/kild/core/tailscale/tailscaletest"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// berlin is a machine on the server's tailnet.
func berlin() tailscaletest.State {
	st := tailscaletest.Running()
	st.Status.Self = &tailscale.Peer{HostName: "berlin", DNSName: "berlin.tail1234.ts.net.", TailscaleIPs: []string{"100.64.0.5"}, Online: true}
	st.Status.Peer = map[string]*tailscale.Peer{"nodekey:kild": {HostName: "kild-host", DNSName: "kild-host.tail1234.ts.net.", TailscaleIPs: []string{"100.64.0.2"}, Online: true}}
	return st
}

// Why this machine does not get to the server over Tailscale, in words for whoever sits
// at it, each with what to do.
func TestOwnTailscale(t *testing.T) {
	cfg, server := config.NewResolver(nil, nil), []string{"100.64.0.2:7443", "kild-host.tail1234.ts.net:7443", "https://kild.example.com"}
	const rule = `{"src": ["*"], "dst": ["100.64.0.2"], "ip": ["tcp:7443"]}`
	if !json.Valid([]byte(rule)) {
		t.Error("nobody can paste that rule")
	}
	is := func(what string, servers []string, kind string, says ...string) {
		t.Helper()
		got, words := ownTailscale(t.Context(), cfg, servers)
		if got != kind {
			t.Errorf("%s: %s: %s", what, got, words)
		}
		for _, w := range says {
			if !strings.Contains(words, w) {
				t.Errorf("%s: %q does not say %q", what, words, w)
			}
		}
	}
	noTun := func() {
		had := tunDevice
		tunDevice = filepath.Join(t.TempDir(), "none")
		t.Cleanup(func() { tunDevice = had })
	}

	there := func(yes bool) {
		had := hasAddress
		hasAddress = func() bool { return yes }
		t.Cleanup(func() { hasAddress = had })
	}
	there(true) // in a container that shares the network of a machine on one
	is("no program here, and an address", server, "tailscale_rules", rule)
	there(false)
	is("not installed", server, "tailscale_missing", "Tailscale is not installed on this machine", "curl -fsSL https://tailscale.com/install.sh | sh && sudo tailscale up")
	is("only the dashboard's address is known", server[2:], "")

	f := tailscaletest.New(t, berlin())
	set := func(edit func(*tailscaletest.State)) {
		f.Edit(t, func(s *tailscaletest.State) { *s = berlin(); edit(s) })
	}
	is("nothing is wrong with it", server, "tailscale_rules", "100.64.0.2:7443 did not answer, and Tailscale works on this machine", rule)
	set(func(s *tailscaletest.State) { s.Down = true })
	is("not running", server, "tailscale_dead", "tailscaled is not running")
	set(func(s *tailscaletest.State) { s.Status.BackendState = "NeedsLogin" })
	is("signed out", server, "tailscale_off", "signed in to no tailnet", "sudo tailscale up")
	set(func(s *tailscaletest.State) {
		over := time.Now().Add(-time.Hour)
		s.Status.BackendState, s.Status.Self.KeyExpiry = "NeedsLogin", &over
	})
	is("its sign-in ran out", server, "tailscale_expired", "ran out", "sudo tailscale up --force-reauth")
	set(func(s *tailscaletest.State) { s.Status.BackendState = "Stopped" })
	is("turned off", server, "tailscale_off", "Tailscale is turned off on this host", "sudo tailscale up")
	set(func(s *tailscaletest.State) { s.Status.BackendState = "NeedsMachineAuth" })
	is("waits for approval", server, "tailscale_approval", "waits for approval")
	set(func(s *tailscaletest.State) { s.Status.BackendState = "Starting" })
	is("still connecting", server, "tailscale_starting", "still connecting")
	elsewhere := []string{"100.64.0.77:7443", "kild-host.tail9999.ts.net:7443"}
	set(func(*tailscaletest.State) {})
	is("on another tailnet", elsewhere, "tailscale_other", "on the tailnet tail1234.ts.net, and the server on tail9999.ts.net", "sudo tailscale login")
	is("no name of the server is known", elsewhere[:1], "tailscale_rules")
	set(func(s *tailscaletest.State) {
		s.Status.Peer["nodekey:theirs"] = &tailscale.Peer{DNSName: "kild-host.tail9999.ts.net.", TailscaleIPs: []string{"100.64.0.77"}}
	})
	is("the server is shared with this tailnet", elsewhere, "tailscale_rules")

	set(func(s *tailscaletest.State) { s.Status.TUN = false })
	is("userspace mode", server, "tailscale_userspace", "take --tun=userspace-networking out of /etc/default/tailscaled")
	if own := addresses(); len(own) > 0 { // tailscaled runs in a container that shares this machine's network
		set(func(s *tailscaletest.State) { s.Status.TUN, s.Status.Self.TailscaleIPs = false, own[:1] })
		is("userspace mode, and the address is there", server, "tailscale_rules")
	}
	if runtime.GOOS != "linux" {
		return
	}
	noTun()
	set(func(s *tailscaletest.State) { s.Status.TUN = false })
	is("in a container without the device", server, "tailscale_userspace", "it needs /dev/net/tun", "pct set <id> --dev0 /dev/net/tun")
	t.Setenv("KILD_DOCTOR_TAILSCALE_CLI", "no-tailscale-in-tests")
	is("nothing there and no device", server, "tailscale_userspace", "it needs /dev/net/tun", "curl -fsSL https://tailscale.com/install.sh | sh")
}

// Only an address that nothing answered at is put down to Tailscale: a refusal or a wrong
// certificate came from there.
func TestTailnetSays(t *testing.T) {
	cfg := config.NewResolver(nil, nil)
	st := berlin()
	st.Status.BackendState = "Stopped"
	tailscaletest.New(t, st)
	for _, x := range []struct{ addr, kind, want string }{
		{"100.64.0.2:7443", "timeout", "tailscale_off"},
		{"[fd7a:115c:a1e0::2]:7443", "route", "tailscale_off"},
		{"100.64.0.2:7443", "refused", "refused"},
		{"100.64.0.2:7443", "pin", "pin"},
		{"192.168.1.5:7443", "timeout", "timeout"},
	} {
		var got *link.DialError
		if err := tailnetSays(t.Context(), cfg, []string{x.addr}, &link.DialError{Addr: x.addr, Kind: x.kind, Err: errors.New("x")}); !errors.As(err, &got) || got.Kind != x.want || got.Addr != x.addr {
			t.Errorf("%s at %s: %v", x.kind, x.addr, err)
		}
	}
}

// The command for Tailscale on a machine whose own is signed out: it says so there and on
// the server, and goes on by itself as each thing is put right. The node keeps that way.
func TestJoinOverTailscale(t *testing.T) {
	var f *nodetest.Front
	v := newServer(t, func(v *server) {
		f = v.front(t)
		v.public.Store(&f.URL)
		v.tailscale = func(context.Context) (*tailscale.Status, *tailscale.Prefs, error) {
			st := tailscaletest.Running().Status
			st.Self.TailscaleIPs = []string{"127.0.0.1"}
			return &st, nil, nil
		}
	})
	v.set("cluster.advertise", "")
	g := newGate(t, "127.0.0.1", v.s.Listener(v.ctx).Address)
	mute := func(on bool) {
		g.mu.Lock()
		g.mute = on
		g.mu.Unlock()
		g.set(false)
	}
	mute(true)
	st := berlin()
	st.Status.BackendState = "NeedsLogin"
	own := tailscaletest.New(t, st)
	b := newBox(t)
	b.cfg = config.NewResolver(nil, map[string]any{"agent.state.dir": b.dir, "agent.require_root": false, "cluster.identity.poll": 100, "cluster.reconnect.max_backoff": 200, "cluster.https.ask_interval": 200, "cluster.dial.timeout": 1000})

	tok := v.newToken(nodes.Via{Via: link.ViaTailscale})
	o := JoinOptions{Token: tok.Token, Via: link.ViaTailscale, Servers: []string{g.addr, f.URL}, Separate: true}
	if _, err := Reach(v.ctx, b.cfg, o, nil); err == nil || !strings.HasPrefix(err.Error(), "Tailscale on this machine is signed in to no tailnet") || !strings.HasSuffix(err.Error(), "the same command with --via http") {
		t.Fatal(err)
	}
	says, over := make(chan string, 8), make(chan string, 1)
	go func() {
		via, err := Reach(v.ctx, b.cfg, o, func(err error) { says <- err.Error() })
		if err != nil {
			via = "failed: " + err.Error()
		}
		over <- via
	}()
	hears := func(where chan string, want string) {
		t.Helper()
		select {
		case got := <-where:
			if !strings.Contains(got, want) {
				t.Fatalf("it says %q, want %q", got, want)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("nothing says %q", want)
		}
	}
	server := func(want string) {
		t.Helper()
		eventually(t, "the server says: "+want, func() bool {
			j, err := v.s.Token(v.ctx, tok.ID)
			ok(t, err)
			return j.Blocked != nil && j.Blocked.Waits && j.Blocked.Via == link.ViaTailscale && strings.Contains(j.Blocked.Reason, want)
		})
	}
	hears(says, "signed in to no tailnet. Sign in to the server's: sudo tailscale up")
	server("Tailscale on that machine is off")
	own.Edit(t, func(s *tailscaletest.State) { s.Status.BackendState = "Running" })
	hears(says, "Tailscale works on this machine. The tailnet's rules (access controls), or a firewall on the server, probably keep it")
	server("the tailnet's rules, or a firewall on this server, probably keep that machine from TCP port")
	mute(false)
	hears(over, link.ViaTailscale)

	stop := b.run(t)
	id, err := Join(v.ctx, b.cfg, o)
	ok(t, err)
	eventually(t, "it is ready", func() bool { return v.node(id.NodeID).State == nodes.StateReady && !link.HTTPS(b.r.link().Server) })
	if n := v.node(id.NodeID); n.Via != link.ViaTailscale || saved(t, b).Way() != link.ViaTCP { // an agent from before knows that one after a rollback
		t.Errorf("%s, and it keeps %s", n.Via, saved(t, b).Way())
	}
	stop()
	eventually(t, "it is away", func() bool { return v.node(id.NodeID).Stale })
	b.run(t)
	eventually(t, "it is back the same way", func() bool {
		n := v.node(id.NodeID)
		return !n.Stale && n.Via == link.ViaTailscale && v.info(id.NodeID) == nil
	})
}

// Both ways are TCP. So a node that goes over to Tailscale, or back, forgets the addresses
// of the way it leaves: with one of them it would connect the other way again, and its page
// would still say what somebody picked.
func TestLeavesTheOldWay(t *testing.T) {
	v := newServer(t)
	b, _, stop := v.join()
	stop()
	b.r = newRemote(b.cfg, &Agent{log: slog.New(slog.DiscardHandler)}, http.NotFoundHandler()) // a heartbeat that came just before goes on in the old one, and adopts its address
	b.r.id = saved(t, b)
	const lan, web = "192.168.1.5:7443", "https://kild.example.com"
	tail := []string{"100.64.0.2:7443", "kild-host.tail1234.ts.net:7443"}
	step := func(what, via string, addrs []string, want ...string) {
		t.Helper()
		ok(t, b.r.adopt(via, addrs))
		if got := saved(t, b).Servers; !slices.Equal(got, want) {
			t.Errorf("%s: it keeps %v, want %v", what, got, want)
		}
	}
	joined := saved(t, b).Servers
	step("told another address", link.ViaTCP, []string{lan}, append([]string{lan}, joined...)...) // as ever: where it joined is kept
	b.r.mu.Lock()
	b.r.id.Servers = []string{lan, web}
	b.r.mu.Unlock()
	step("to Tailscale", link.ViaTCP, tail, append(tail, web)...)
	step("a heartbeat", "", append(slices.Clone(tail), web), append(tail, web)...)
	step("the server's address there changes", "", []string{"100.64.0.3:7443", tail[1], web}, "100.64.0.3:7443", tail[1], web, tail[0])

	// The server knows no direct address, and what this machine knows leads over the tailnet.
	_, err := (&nodeService{r: b.r}).SetVia(v.ctx, connect.NewRequest(&nodev1.SetViaRequest{}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("it says %v", err)
	}
	step("to TCP", link.ViaTCP, []string{lan}, lan, web)
}

// Whoever leaves hears that Tailscale stays, from what a join really leaves on the disk:
// the way there is TCP, and a provider may use the same range of addresses.
func TestOnServersTailnet(t *testing.T) {
	had := hasAddress
	t.Cleanup(func() { hasAddress = had })
	for _, c := range []struct {
		device  bool
		servers []string
		want    bool
	}{
		{true, []string{"100.64.0.2:7443", "kild.tail1234.ts.net:7443", "https://kild.example.com"}, true},
		{true, []string{"[fd7a:115c:a1e0::2]:7443"}, true},
		{true, []string{"192.168.1.5:7443", "https://kild.example.com"}, false},
		{false, []string{"100.64.0.2:7443"}, false},
	} {
		hasAddress = func() bool { return c.device }
		if got := OnServersTailnet(&link.Identity{Servers: c.servers, Via: link.Under(link.ViaTailscale)}); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}
