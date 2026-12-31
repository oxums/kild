package nodes

import (
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/tailscale"
)

// at are the hosts the node port is open at.
func (r *rig) openAt() []string {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	out := []string{}
	for _, l := range r.s.lis {
		host, _, _ := net.SplitHostPort(l.ln.Addr().String())
		out = append(out, host)
	}
	slices.Sort(out)
	return out
}

// The port is open at this server's own Tailscale addresses and never at another: not
// while Tailscale is off, not before it answered, not when its address is not there yet.
func TestPortOnTheTailnetAlone(t *testing.T) {
	r, x, _ := onTailnet(t)
	r.set("cluster.listen.default", ":0") // what it opens otherwise: every address
	is := func(what string, want ...string) {
		t.Helper()
		eventually(t, what, func() bool { return slices.Equal(r.openAt(), want) })
	}
	x.edit(func() { x.err = tailscale.Missing("tailscale", nil) })
	r.s.ReadTailnet(r.ctx)
	r.set("cluster.listen", link.ListenTailscale)
	eventually(t, "it says what it waits for", func() bool {
		l := r.s.Listener(r.ctx)
		return strings.Contains(l.Tailscale.Problem, "Tailscale is not installed") && l.Address == "tailscale"
	})
	time.Sleep(1200 * time.Millisecond) // a turn of the loop
	r.s.mu.Lock()
	why := r.s.lisErr
	r.s.mu.Unlock()
	if !strings.Contains(why, "over Tailscale only") || !strings.Contains(why, tailscale.InstallCommand) {
		t.Errorf("%q", why)
	}
	is("closed without Tailscale")

	x.edit(func() { x.err = nil })
	x.at("127.0.0.1")
	r.advance(16 * time.Second)
	is("it opens once the address is there", "127.0.0.1")
	x.at("127.0.0.1", "100.127.255.7") // such as IPv6 where that is off
	r.advance(16 * time.Second)
	time.Sleep(1200 * time.Millisecond)
	is("one of two is enough", "127.0.0.1")
	x.at("100.127.255.7")
	r.advance(16 * time.Second)
	is("an address that is not on this machine")
	r.s.mu.Lock()
	why = r.s.lisErr
	r.s.mu.Unlock()
	if !strings.Contains(why, "100.127.255.7") || !strings.Contains(why, "again every second") {
		t.Errorf("%q", why)
	}
	for _, bad := range []string{"0.0.0.0", "::", "::ffff:0.0.0.0", "::%1", "192.168.1.77", "8.8.8.8"} { // from a Tailscale that is broken, or worse
		x.at(bad)
		r.s.ReadTailnet(r.ctx)
		if at := r.s.wanted(); !slices.Equal(at, []string{"100.127.255.7:0"}) { // the last one it knew
			t.Errorf("%s is no address of a tailnet: %v", bad, at)
		}
	}
	is("nothing is open then")
	x.at("127.0.0.1")
	r.advance(16 * time.Second)
	is("back", "127.0.0.1")

	x.edit(func() { x.st.BackendState = "Stopped" })
	r.advance(16 * time.Second)
	eventually(t, "Tailscale is off", func() bool { return r.s.Tailnet().State == "stopped" })
	is("it stays where it is", "127.0.0.1")
	r.close()
	r.open() // now nobody knows the address any more
	eventually(t, "it was asked", func() bool { return r.s.Tailnet().State == "stopped" })
	time.Sleep(1200 * time.Millisecond)
	is("closed after a restart without Tailscale")
	x.edit(func() { x.st.BackendState = "Running" })
	r.advance(16 * time.Second)
	is("it opens by itself", "127.0.0.1")

	x.edit(func() { x.st.TUN = false }) // tailscaled brings connections to loopback then
	x.at("100.64.0.2", "fd7a:115c:a1e0::2")
	r.advance(16 * time.Second)
	is("without a network device", "127.0.0.1")
	r.set("cluster.listen", link.ListenOff)
	is("off")
}

// The address that commands name is the first. While another program has its port, the
// other one being open helps nobody, and it is said.
func TestAddressThatNodesDialIsTaken(t *testing.T) {
	other, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer func() { _ = other.Close() }()
	_, port, _ := net.SplitHostPort(other.Addr().String())
	if six, err := net.Listen("tcp", "[::1]:"+port); err != nil {
		t.Skip("no IPv6 here:", err)
	} else {
		_ = six.Close()
	}
	r, x, _ := onTailnet(t)
	r.set("cluster.listen.default", ":"+port)
	x.at("127.0.0.1", "::1")
	r.s.ReadTailnet(r.ctx)
	r.set("cluster.listen", link.ListenTailscale)
	eventually(t, "the other one is open", func() bool { return slices.Equal(r.openAt(), []string{"::1"}) })
	eventually(t, "it is said", func() bool {
		return strings.Contains(r.s.Tailnet().Problem, "port "+port+" on this server is taken by")
	})
	_, err = r.s.CreateToken(r.ctx, NewToken{Via: Via{Via: link.ViaTailscale}})
	_ = problemOf(t, err, 409, "node_address_closed")
	must(t, other.Close())
	eventually(t, "both", func() bool { return len(r.openAt()) == 2 && r.s.Tailnet().Problem == "" })
}

type fakeCaller struct {
	net.Conn
	local, remote string
	closed        *int
}

func (c fakeCaller) addr(a string) net.Addr {
	return net.TCPAddrFromAddrPort(netip.MustParseAddrPort(a))
}
func (c fakeCaller) LocalAddr() net.Addr  { return c.addr(c.local) }
func (c fakeCaller) RemoteAddr() net.Addr { return c.addr(c.remote) }
func (c fakeCaller) Close() error         { *c.closed++; return nil }

type fakeCallers struct {
	net.Listener
	queue []net.Conn
}

func (l *fakeCallers) Accept() (net.Conn, error) {
	if len(l.queue) == 0 {
		return nil, net.ErrClosed
	}
	c := l.queue[0]
	l.queue = l.queue[1:]
	return c, nil
}

// Linux takes packets for its Tailscale address from every network it is on.
func TestCallersFromElsewhere(t *testing.T) {
	for _, c := range []struct {
		only          bool
		local, remote string
		in            bool
	}{
		{true, "100.64.0.2:7443", "100.64.0.9:5000", true},
		{true, "100.64.0.2:7443", "100.64.0.2:5000", true},
		{true, "[fd7a:115c:a1e0::2]:7443", "[fd7a:115c:a1e0::9]:5000", true},
		{true, "100.64.0.2:7443", "192.168.1.9:5000", false},
		{true, "[fd7a:115c:a1e0::2]:7443", "[2001:db8::9]:5000", false},
		{true, "127.0.0.1:7443", "127.0.0.1:5000", true},     // tailscaled hands them on without a device
		{false, "100.64.0.2:7443", "192.168.1.9:5000", true}, // the range is a provider's, or every address is open
	} {
		closed, log := 0, &book{}
		from := fakeCaller{local: c.local, remote: c.remote, closed: &closed}
		l := &tailnetCaller{Listener: &fakeCallers{queue: []net.Conn{from, from}}, only: func() bool { return c.only }, log: slog.New(slog.NewTextHandler(log, nil))}
		got, err := l.Accept()
		if in := err == nil && got != nil; in != c.in || (closed == 0) != c.in {
			t.Errorf("%+v: let in: %v, closed %d times", c, in, closed)
		}
		if n := strings.Count(log.String(), "refused a machine"); n > 1 || (n == 0) != c.in {
			t.Errorf("%+v: said %d times", c, n)
		}
	}
	r, _, _ := onTailnet(t)
	l, err := r.s.listen("127.0.0.1:0")
	must(t, err)
	defer l.close()
	if _, ok := l.ln.(*tailnetCaller); !ok {
		t.Error("the node port does not look at who comes")
	}
}

// While the port is open on the tailnet alone, TCP is offered only at an address there.
func TestTCPWhileOnTheTailnetAlone(t *testing.T) {
	r, x, _ := onTailnet(t)
	r.s.ReadTailnet(r.ctx)
	r.set("cluster.listen", link.ListenTailscale)
	eventually(t, "open", r.portOpen)
	if w := r.s.Listener(r.ctx).Ways[0]; w.Via != link.ViaTCP || len(w.Servers) != 0 || w.Asks || !strings.Contains(w.Problem, "over Tailscale only") {
		t.Errorf("%+v", w)
	}
	_, err := r.s.CreateToken(r.ctx, NewToken{Via: Via{Via: link.ViaTCP}})
	if p := problemOf(t, err, 409, "way_closed"); !strings.Contains(p.Detail, "--via tailscale") {
		t.Errorf("%+v", p)
	}
	r.set("cluster.https.enabled", false)
	r.set("cluster.advertise", "192.168.1.5")
	if tok, err := r.s.CreateToken(r.ctx, NewToken{}); err != nil || tok.Via != link.ViaTailscale { // also while no machine waits
		t.Errorf("the only way in is not picked: %+v, %v", tok, err)
	}
	r.set("cluster.https.enabled", true)
	r.set("cluster.advertise", "")
	_, err = r.s.CreateToken(r.ctx, NewToken{Via: Via{Via: link.ViaTCP, Server: "192.168.1.5"}})
	if p := problemOf(t, err, 409, "way_closed"); !strings.Contains(p.Detail, "192.168.1.5 is not this server's Tailscale address") {
		t.Errorf("%+v", p)
	}
	x.at("127.0.0.1", "100.64.0.2")
	r.s.ReadTailnet(r.ctx)
	if tok, err := r.s.CreateToken(r.ctx, NewToken{Via: Via{Via: link.ViaTCP, Server: "100.64.0.2"}}); err != nil || !strings.HasPrefix(tok.Servers[0], "100.64.0.2:") {
		t.Errorf("%+v, %v", tok, err)
	}
}

// Somebody hears which nodes cannot come back before the port is on the tailnet alone.
// One that comes through the tailnet by an address for TCP is not among them.
func TestWhatTheTailnetAloneCuts(t *testing.T) {
	r, x, _ := onTailnet(t)
	cuts := func(to string) string {
		t.Helper()
		why, err := r.s.Cuts(r.ctx, to)
		must(t, err)
		return why
	}
	if why := cuts(link.ListenTailscale); why != "" {
		t.Errorf("nobody is there: %q", why)
	}
	r.tailed("paris")
	if why := cuts(link.ListenTailscale); !strings.HasPrefix(why, "The node port changes from "+r.s.port()+" to ") || !strings.HasSuffix(why, "first: kild config set cluster.listen.default :"+r.s.port()+".") {
		t.Errorf("another port: %q", why)
	}
	r.set("cluster.listen.default", "127.0.0.1:"+r.s.port())
	if why := cuts(link.ListenTailscale); why != "" {
		t.Errorf("it is on Tailscale: %q", why)
	}
	r.s.mu.Lock()
	r.s.loadErr = errors.New("disk I/O error")
	r.s.mu.Unlock()
	_, err := r.s.Cuts(r.ctx, link.ListenTailscale)
	_ = problemOf(t, err, 503, "nodes_not_loaded")
	r.s.mu.Lock()
	r.s.loadErr = nil
	r.s.mu.Unlock()
	r.set("cluster.advertise", "127.0.0.1")
	for _, name := range []string{"rome", "berlin"} {
		m := r.machine("boot-" + name)
		_, err := m.join(r.by(name, Via{Via: link.ViaTCP}).Token)
		must(t, err)
		_, err = m.connect(0)
		must(t, err)
	}
	r.by("", Via{Via: link.ViaTCP})
	why := cuts(link.ListenTailscale)
	for _, w := range []string{"2 nodes connect over TCP and not at this server's Tailscale address: berlin, rome.", "cannot come back", "kild nodes set berlin --via tailscale", "A command for TCP that nobody ran yet"} {
		if !strings.Contains(why, w) {
			t.Errorf("%q does not hold %q", why, w)
		}
	}
	if strings.Contains(why, "paris") || strings.Contains(why, "does not work on this server") {
		t.Errorf("%q", why)
	}
	if why := cuts(link.ListenOff); !strings.HasPrefix(why, "3 nodes connect over TCP or Tailscale: berlin, paris, rome.") || !strings.Contains(why, "kild nodes set berlin --via http.") || !strings.HasSuffix(why, "A command for TCP or Tailscale that nobody ran yet stops working too.") {
		t.Errorf("off: %q", why)
	}
	for _, to := range []string{"", ":7443"} { // as it always was
		if why := cuts(to); why != "" {
			t.Errorf("%q: %q", to, why)
		}
	}
	x.edit(func() { x.st.BackendState = "Stopped" })
	if why := cuts(link.ListenTailscale); !strings.Contains(why, "Tailscale does not work on this server now, so no node gets in at all") {
		t.Errorf("%q", why)
	}
	x.edit(func() { x.st.BackendState = "Running" })
	x.peers(peer("rome", "linux", "127.0.0.1", true)) // both come from there in a test
	if why := cuts(link.ListenTailscale); strings.Contains(why, "over TCP and not") {
		t.Errorf("through the tailnet: %q", why)
	}
	for _, at := range []string{"192.168.1.5", ""} { // through a subnet router, so that address closes, or nobody knows
		was := ""
		must(t, r.s.update(r.ctx, r.node("rome").ID, func(rec *record) error { was, rec.At = rec.At, at; return nil }))
		if why := cuts(link.ListenTailscale); was != "127.0.0.1" || !strings.HasPrefix(why, "rome connects over TCP and not at this server's Tailscale address.") {
			t.Errorf("it came in at %q, now %q: %q", was, at, why)
		}
		must(t, r.s.update(r.ctx, r.node("rome").ID, func(rec *record) error { rec.At = was; return nil }))
	}
	r.set("cluster.listen", link.ListenTailscale)
	eventually(t, "open", r.portOpen)
	if n := r.node("rome"); n.Closed != "" || len(n.Warnings) != 0 {
		t.Errorf("through the tailnet: %q %v", n.Closed, n.Warnings)
	}
	x.peers()
	r.s.ReadTailnet(r.ctx)
	if n := r.node("rome"); !strings.Contains(n.Closed, "over Tailscale only") || !slices.ContainsFunc(n.Warnings, func(w string) bool { return strings.HasPrefix(w, "It cannot come back once its connection ends") }) {
		t.Errorf("another way: %q %v", n.Closed, n.Warnings)
	}
	if n := r.node("paris"); n.Closed != "" {
		t.Errorf("%q", n.Closed)
	}
	if why := cuts(link.ListenTailscale); why != "" {
		t.Errorf("it is like that already: %q", why)
	}
	r.set("cluster.listen", link.ListenOff)
	if why := cuts(link.ListenOff); why != "" {
		t.Errorf("it is off already: %q", why)
	}
}

// A sign-in to Tailscale that runs out is said on the node and on this server before
// that day, never for a machine whose sign-in does not end.
func TestSignInEnds(t *testing.T) {
	r, x, _ := onTailnet(t)
	at := func(d time.Duration) *time.Time { v := time.Now().Add(d).UTC(); return &v }
	set := func(server, node *time.Time) {
		t.Helper()
		p := peer("berlin", "linux", "100.64.0.5", true)
		p.KeyExpiry = node
		x.peers(p)
		x.edit(func() { x.st.Self.KeyExpiry = server })
		r.s.ReadTailnet(r.ctx)
	}
	set(at(24*time.Hour), at(24*time.Hour))
	if w := r.s.ServerWarnings(); len(w) != 0 {
		t.Errorf("no node needs it: %v", w)
	}
	r.tailed("berlin", "10.0.0.5", "100.64.0.5")
	has := func(what string, list []string, want ...string) {
		t.Helper()
		if len(want) == 0 && len(list) != 0 || len(want) > 0 && len(list) != 1 {
			t.Errorf("%s: %q", what, list)
			return
		}
		for _, w := range want {
			if !strings.Contains(list[0], w) {
				t.Errorf("%s: %q does not hold %q", what, list[0], w)
			}
		}
	}
	day := at(24 * time.Hour).Format("2 Jan 2006")
	set(at(24*time.Hour), at(24*time.Hour))
	has("node", r.node("berlin").Warnings, "Its sign-in to Tailscale ends on "+day, "sudo tailscale up --force-reauth)", "https://login.tailscale.com/admin/machines")
	has("server", r.s.ServerWarnings(), "This server's sign-in to Tailscale ends on "+day, "--force-reauth --operator=")
	set(at(15*24*time.Hour), nil)
	has("tagged", r.node("berlin").Warnings)
	has("far away", r.s.ServerWarnings())
	r.set("cluster.tailscale.expiry_warning", 16*24*3_600_000)
	has("a longer notice", r.s.ServerWarnings(), "ends on ")
	r.set("cluster.tailscale.expiry_warning", 0)
	has("never", r.s.ServerWarnings())
	r.set("cluster.tailscale.expiry_warning", 14*24*3_600_000)
	x.edit(func() { x.prefs.ControlURL = "https://headscale.example.com" })
	set(nil, at(-time.Hour))
	has("it ran out, with Headscale", r.node("berlin").Warnings, "ended on ", "such as in Headscale")
	if strings.Contains(r.node("berlin").Warnings[0], "login.tailscale.com") {
		t.Error("a link that leads nowhere")
	}
}
