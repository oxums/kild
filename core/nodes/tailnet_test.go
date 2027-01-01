package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/nodes/nodetest"
	"github.com/lu2000luk/kild/core/tailscale"
	"github.com/lu2000luk/kild/core/tailscale/tailscaletest"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// Nodes over Tailscale (D463), with a stand-in for this server's own Tailscale. What a
// machine finds wrong with its own is in core/agent.

type tail struct {
	mu    sync.Mutex
	st    tailscale.Status
	prefs tailscale.Prefs
	err   error
	mute  bool // it does not tell its settings
	asked int
}

func (x *tail) edit(f func()) {
	x.mu.Lock()
	defer x.mu.Unlock()
	f()
}

func (x *tail) ask(context.Context) (*tailscale.Status, *tailscale.Prefs, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.asked++; x.err != nil {
		return nil, nil, x.err
	}
	st, prefs := &tailscale.Status{}, x.prefs
	b, err := json.Marshal(x.st)
	if err == nil {
		err = json.Unmarshal(b, st)
	}
	if x.mute {
		return st, nil, err
	}
	return st, &prefs, err
}

// at puts this server at these addresses of the tailnet.
func (x *tail) at(ips ...string) { x.edit(func() { x.st.Self.TailscaleIPs = ips }) }

// peers are the other machines of the tailnet.
func (x *tail) peers(list ...*tailscale.Peer) {
	x.edit(func() {
		x.st.Peer = map[string]*tailscale.Peer{}
		for i, p := range list {
			x.st.Peer[fmt.Sprint("nodekey:", i)] = p
		}
	})
}

func peer(name, system, ip string, online bool) *tailscale.Peer {
	return &tailscale.Peer{HostName: name, DNSName: name + ".tail1234.ts.net.", OS: system, TailscaleIPs: []string{ip}, Online: online}
}

// onTailnet is a rig on a tailnet, at the only address machines reach it in a test, and
// behind a proxy too. No direct address is set.
func onTailnet(t *testing.T, change ...func(*Options)) (*rig, *tail, *nodetest.Front) {
	t.Helper()
	x := &tail{st: tailscaletest.Running().Status}
	x.peers()
	x.at("127.0.0.1")
	r, f := bothWays(t, append([]func(*Options){func(o *Options) { o.Tailscale = x.ask }}, change...)...)
	r.set("cluster.advertise", "")
	r.set("cluster.https.check_interval", 0)
	return r, x, f
}

// tailed is a connected node that joined with a command for Tailscale.
func (r *rig) tailed(name string, addresses ...string) (*machine, func()) {
	r.t.Helper()
	m := r.machine("boot-" + name)
	m.https, m.facts.Addresses = true, addresses
	_, err := m.join(r.by(name, Via{Via: link.ViaTailscale}).Token, func(q *nodev1.JoinRequest) { q.Via = link.ViaTailscale })
	must(r.t, err)
	cut, err := m.connect(0)
	must(r.t, err)
	eventually(r.t, name+" is ready", func() bool { return r.node(name).State == StateReady })
	return m, cut
}

// Which machines are offered, and with which words: a name on a tailnet is somebody
// else's text, and ends up in a command for a root shell.
func TestTailnetMachines(t *testing.T) {
	r, x, _ := onTailnet(t)
	r.tailed("taken", "100.64.0.20")
	gone, shared, theirs, odd, both, none := peer("gone", "linux", "100.64.0.31", true), peer("shared", "linux", "100.64.0.32", true), peer("theirs", "linux", "100.64.0.33", true), peer("", "linux", "100.64.0.34", true), peer("both", "linux", "fd7a:115c:a1e0::5", true), peer("none", "linux", "", true)
	gone.Expired, shared.ShareeNode, theirs.DNSName, both.TailscaleIPs = true, true, "theirs.tail9999.ts.net.", []string{"fd7a:115c:a1e0::5", "100.64.0.35"}
	odd.DNSName, odd.HostName = "", "$(reboot); \x1b[31mBüro\n"
	x.peers(gone, shared, theirs, odd, both, none, nil, peer("zulu", "linux", "100.64.0.21", true), peer("asleep", "linux", "100.64.0.22", false), peer("alpha", "Linux", "100.64.0.23", true),
		peer("taken", "linux", "100.64.0.24", true), peer("me", "linux", "100.64.0.20", true), peer("server", "linux", "100.64.0.25", true),
		peer("phone", "iOS", "100.64.0.41", true), peer("laptop", "windows", "100.64.0.42", true), peer("mac", "macOS", "100.64.0.43", true))
	r.s.ReadTailnet(r.ctx)
	list := func() (out []string) {
		for _, m := range r.s.Listener(r.ctx).Tailscale.Machines {
			if checkName(m.Node) != nil || r.s.nameTaken(m.Node, "") || strings.ContainsAny(m.Name, "\x1b\n") || m.System != "linux" {
				t.Errorf("%+v", m)
			}
			out = append(out, fmt.Sprintf("%s=%s %s %v", m.Name, m.Node, m.Address, m.Online))
		}
		return out
	}
	want := []string{"$(reboot); [31mBüro=reboot-31mb-ro 100.64.0.34 true", "alpha=alpha 100.64.0.23 true", "both=both 100.64.0.35 true", "server=node 100.64.0.25 true",
		"taken=taken-2 100.64.0.24 true", "zulu=zulu 100.64.0.21 true", "asleep=asleep 100.64.0.22 false"}
	if got := list(); !slices.Equal(got, want) {
		t.Errorf("%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	r.set("cluster.tailscale.machines", 2)
	if got := list(); !slices.Equal(got, want[:2]) {
		t.Errorf("%v", got)
	}
	r.set("cluster.tailscale.machines", 0)
	if l := r.s.Listener(r.ctx).Tailscale.Machines; l == nil || len(l) != 0 {
		t.Errorf("%#v", l)
	}
}

// Tailscale on this server is off, or lets nobody in. The way stays while a node uses it
// and says why, with the command. Nobody is shown a link that signs this server in.
func TestTailnetTrouble(t *testing.T) {
	r, x, _ := onTailnet(t)
	_, cut := r.tailed("berlin-1")
	cut()
	eventually(t, "it is away", func() bool { return r.node("berlin-1").Stale })
	r.advance(6 * time.Second)
	x.edit(func() { x.st.AuthURL = "https://login.tailscale.com/a/5ec4e7" })
	good := x.st
	for _, c := range []struct {
		what  string
		do    func()
		state string
		says  string
	}{
		{"turned off", func() { x.st.BackendState = "Stopped" }, "stopped", "someone ran tailscale down, so this machine is not on the tailnet. Turn it back on: sudo tailscale up"},
		{"signed out", func() { x.st.BackendState = "NeedsLogin" }, "login", "sudo tailscale up --operator="},
		{"waits for approval", func() { x.st.BackendState = "NeedsMachineAuth" }, "approval", "https://login.tailscale.com/admin/machines"},
		{"waits for approval in Headscale", func() { x.st.BackendState, x.prefs.ControlURL = "NeedsMachineAuth", "https://headscale.example.com" }, "approval", "such as in Headscale"},
		{"restarting", func() { x.st.BackendState = "Starting" }, "starting", "sudo journalctl -u tailscaled -n 50 --no-pager"},
		{"no address yet", func() { x.st.Self = &tailscale.Peer{} }, "starting", "has no address yet"},
		{"hangs", func() {
			x.err = &tailscale.Problem{Code: "timeout", What: "tailscale status --json did not answer within 5s", Command: "sudo systemctl restart tailscaled"}
		}, "failed", "Tailscale status --json did not answer within 5s: sudo systemctl restart tailscaled"},
		{"says nothing Kild knows", func() { x.err = errors.New("boom") }, "failed", "Tailscale on this server did not answer: boom"},
		{"lets nobody in", func() { x.prefs.ShieldsUp = true }, "up", "Let machines in: sudo tailscale set --shields-up=false"},
	} {
		x.edit(func() { x.st, x.prefs, x.err = good, tailscale.Prefs{}, nil; c.do() })
		r.s.ReadTailnet(r.ctx)
		l := r.s.Listener(r.ctx)
		w := l.Ways[2]
		if ts := l.Tailscale; ts.State != c.state || !strings.Contains(ts.Problem, c.says) || strings.HasSuffix(ts.Problem, ".") || w.Problem != ts.Problem || len(w.Servers) != 0 || l.Via == link.ViaTailscale {
			t.Errorf("%s: %s, %q, the way %+v", c.what, ts.State, ts.Problem, w)
		}
		if ts := l.Tailscale; strings.Contains(ts.Problem, "5ec4e7") || c.what == "waits for approval in Headscale" && strings.Contains(ts.Problem, "login.tailscale.com") {
			t.Errorf("%s: a link nobody should open: %q", c.what, ts.Problem)
		}
		if n := r.node("berlin-1"); n.State != StateUnreachable || !strings.Contains(n.Detail, c.says) || !strings.HasSuffix(n.Detail, "What runs on it keeps running") {
			t.Errorf("%s: its page says %s: %s", c.what, n.State, n.Detail)
		}
		if why := r.s.Trouble(r.ctx); !strings.Contains(why, c.says) {
			t.Errorf("%s: the doctor hears %q", c.what, why)
		}
		_, err := r.s.CreateToken(r.ctx, NewToken{Via: Via{Via: link.ViaTailscale}})
		if p := problemOf(t, err, 409, "way_closed"); !strings.Contains(p.Detail, c.says) {
			t.Errorf("%s: a command: %s", c.what, p.Detail)
		}
	}
	x.edit(func() { x.st, x.prefs, x.err = good, tailscale.Prefs{}, nil })
	r.s.ReadTailnet(r.ctx)
	if w := r.s.Listener(r.ctx).Ways[2]; w.Problem != "" || len(w.Servers) != 2 {
		t.Errorf("it works again: %+v", w)
	}
	// Without MagicDNS the name leads nowhere, and an odd one does not get into a command.
	for _, f := range []func(){func() { x.st.CurrentTailnet = &tailscale.Tailnet{} }, func() { x.st.Self.DNSName = "kild'; reboot.tail1234.ts.net." }} {
		x.edit(f)
		r.s.ReadTailnet(r.ctx)
		if w := r.s.Listener(r.ctx).Ways[2]; !slices.Equal(w.Servers, []string{r.addr()}) {
			t.Errorf("%+v", w)
		}
		x.edit(func() { x.st.CurrentTailnet = &tailscale.Tailnet{MagicDNSEnabled: true} })
	}
	// Nodes are let in at another address only.
	r.set("cluster.listen", "192.0.2.1:7443")
	if w := r.s.Listener(r.ctx).Ways[2]; len(w.Servers) != 0 || w.Problem != "Nodes are let in at 192.0.2.1 only (cluster.listen), and not at this server's Tailscale address. Let them in at every address: kild config set cluster.listen :7443" || r.s.Tailnet().Problem != w.Problem {
		t.Errorf("%+v, and the list of machines says %q", w, r.s.Tailnet().Problem)
	}
	r.set("cluster.listen", link.ListenOff)
	if why := r.s.Tailnet().Problem; !strings.HasPrefix(why, "The node port, which Tailscale needs too, is switched off") {
		t.Errorf("%q", why)
	}
}

// This server gets another address on the tailnet: connected nodes hear of it, one that
// is away when it asks over HTTP. While Tailscale is off, the last one is kept.
func TestTailnetAddressChanges(t *testing.T) {
	r, x, f := onTailnet(t)
	m, cut := r.tailed("berlin-1")
	hears := func(ip string) func() bool {
		return func() bool {
			return slices.Equal(*m.told.Load(), []string{ip + ":" + r.s.port(), "kild-host.tail1234.ts.net:" + r.s.port(), f.URL})
		}
	}
	x.at("127.0.0.2")
	r.advance(16 * time.Second)
	eventually(t, "it hears of the new address", hears("127.0.0.2"))
	x.edit(func() { x.st.BackendState = "Stopped" })
	r.advance(16 * time.Second)
	eventually(t, "Tailscale is off", func() bool { return r.s.Tailnet().State == "stopped" })
	time.Sleep(300 * time.Millisecond) // three heartbeats
	if !hears("127.0.0.2")() {
		t.Errorf("it is told %v", *m.told.Load())
	}
	cut()
	eventually(t, "it is away", func() bool { return r.node("berlin-1").Stale })
	x.edit(func() { x.st.BackendState = "Running" })
	x.at("127.0.0.3")
	r.advance(16 * time.Second)
	eventually(t, "the server knows its new address", func() bool { return r.s.Tailnet().Address == "127.0.0.3" })
	res, err := m.report(f, &nodev1.ReportBlockedRequest{Kind: "timeout", Address: "127.0.0.2:" + r.s.port(), Waits: true})
	must(t, err)
	if res.UseHttp || res.ServerAddresses[0] != "127.0.0.3:"+r.s.port() {
		t.Errorf("%v", res)
	}
}

// Tailscale is asked when somebody looks, or for nodes that use it, and not more often
// than cluster.tailscale.refresh.
func TestTailnetIsAskedRarely(t *testing.T) {
	r, x, _ := onTailnet(t)
	asked := func() (n int) { x.edit(func() { n = x.asked }); return n }
	if n := asked(); n != 0 {
		t.Fatalf("asked %d times, and nobody looked", n)
	}
	for range 20 {
		r.s.Listener(r.ctx)
	}
	eventually(t, "it is asked", func() bool { return r.s.Tailnet().State == "up" })
	for range 20 {
		r.s.Listener(r.ctx)
	}
	if n := asked(); n != 1 {
		t.Errorf("asked %d times for one look", n)
	}
	r.advance(15 * time.Second)
	r.s.Listener(r.ctx)
	eventually(t, "it is asked again, and has answered", func() bool { return asked() == 2 && !r.s.tailnetDue() })
	if r.s.ReadTailnet(r.ctx); asked() != 3 {
		t.Error("somebody waits for what it says now, and it is not asked")
	}

	// tailscaled hangs. A command for another way, or for none, does not wait for it.
	r.advance(16 * time.Second)
	x.mu.Lock()
	made := make(chan string, 2)
	go func() { made <- r.token("", "").Via; made <- r.by("", Via{Via: link.ViaHTTP}).Via }()
	for range 2 {
		select {
		case <-made:
		case <-time.After(10 * time.Second):
			x.mu.Unlock()
			t.Fatal("a command waits for Tailscale")
		}
	}
	x.mu.Unlock()
}
