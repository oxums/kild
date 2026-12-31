package nodes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/tailscale"
)

// Over Tailscale (D463) a machine does what it does over TCP, at this server's address
// on the tailnet both are on. The certificates inside are the same: being on the tailnet
// gives nobody a right here. What tailscaled says is read beside everything else and
// kept for cluster.tailscale.refresh, so no page waits for it.

// Tailnet is what Tailscale on this server says.
type Tailnet struct {
	State    string           `json:"state" enum:"up,starting,stopped,login,approval,missing,failed" doc:"up: this server is on a tailnet. missing: Tailscale is not installed on it."`
	Address  string           `json:"address,omitempty" doc:"The server's own address there."`
	Name     string           `json:"name,omitempty" doc:"What the tailnet calls it."`
	Problem  string           `json:"problem,omitempty" doc:"Why no machine gets in over Tailscale now, and the fix."`
	SignIn   bool             `json:"signIn" doc:"Kild can make a key that signs a new machine in to this tailnet (signIn of a join command): it has credentials for Tailscale's API."`
	Machines []TailnetMachine `json:"machines" nullable:"false" doc:"The Linux machines of the tailnet that are no nodes yet, those that are online first. At most cluster.tailscale.machines."`
}

// TailnetMachine could become a node. Its words come from the tailnet, so they are cleaned.
type TailnetMachine struct {
	Name    string `json:"name" doc:"What the tailnet calls it."`
	Node    string `json:"node" doc:"The same as a name for a node: valid, and not taken."`
	Address string `json:"address"`
	System  string `json:"system" example:"linux"`
	Online  bool   `json:"online"`
}

// tailnet is what was last read.
type tailnet struct {
	state  string
	why    string       // what keeps machines from connecting: this server is not on a tailnet, or lets nobody in
	ips    []netip.Addr // this server's own there; kept while Tailscale is off, as nodes go on looking there
	name   string       // its MagicDNS name, "" when names do not resolve there
	tun    bool         // false: tailscaled passes connections on to loopback
	peers  []tailnetPeer
	ends   map[netip.Addr]time.Time // when the sign-in of a Linux machine there runs out, or ran out
	mine   time.Time                // the same for this server; zero: never
	theirs string                   // who runs the tailnet, when that is not Tailscale: its address, for machines that sign in
	known  bool                     // theirs was read, so "" is Tailscale
}

type tailnetPeer struct {
	name, system string
	ips          []netip.Addr
	online       bool
}

// readTailnet asks Tailscale, unless what is known is newer than
// cluster.tailscale.refresh.
func (s *Service) readTailnet(ctx context.Context) {
	s.tailnetMu.Lock() // whoever comes second has the answer to the first
	defer s.tailnetMu.Unlock()
	if !s.tailnetDue() {
		return
	}
	next := s.askTailscale(context.WithoutCancel(ctx)) // others read it too
	s.mu.Lock()
	if next.state != stateUp { // where it was, for nodes that are away and for what they say
		next.ips, next.name, next.tun = s.tailnet.ips, s.tailnet.name, s.tailnet.tun
	}
	if !next.known {
		next.theirs, next.known = s.tailnet.theirs, s.tailnet.known
	}
	news := !reflect.DeepEqual(next, s.tailnet)
	s.tailnet, s.tailnetAt = next, s.now()
	s.mu.Unlock()
	if news {
		s.changed("")
	}
}

func (s *Service) tailnetDue() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tailnetAt.IsZero() || s.now().Sub(s.tailnetAt) >= dur(s.cfg, link.SetTailscaleRefresh)
}

// watchTailnet does the same without holding anybody up.
func (s *Service) watchTailnet(ctx context.Context) {
	if s.tailnetDue() {
		go s.readTailnet(ctx)
	}
}

const stateUp = "up"

// askTailscale puts the answer of this server's own Tailscale into what nodes need of it.
func (s *Service) askTailscale(ctx context.Context) tailnet {
	st, prefs, err := s.o.Tailscale(ctx)
	if err == nil {
		st.AuthURL = "" // whoever opens it signs this server in to their own tailnet, and not only admins read this
		err = st.Up()
	}
	known := prefs != nil
	if !known {
		prefs = &tailscale.Prefs{}
	}
	var p *tailscale.Problem
	switch {
	case errors.As(err, &p):
		p := *p
		if p.Code == "approval" && !prefs.Official() { // the console's page leads nowhere
			p.Fix = "Approve it where your tailnet is run, such as in Headscale"
		}
		state := p.Code
		if !slices.Contains([]string{"starting", "stopped", "login", "approval", "missing"}, state) {
			state = "failed"
		}
		return tailnet{state: state, why: strings.TrimRight(upper(Clean(p.Error(), 600)), ". ")}
	case err != nil:
		return tailnet{state: "failed", why: "Tailscale on this server did not answer: " + Clean(err.Error(), 400)}
	}
	t := tailnet{state: stateUp, known: known, tun: st.TUN, mine: st.Self.Ends(), ends: map[netip.Addr]time.Time{}}
	if !prefs.Official() {
		t.theirs = prefs.ControlURL
	}
	if st.Self != nil {
		t.ips = slices.DeleteFunc(addrsOf(st.Self.TailscaleIPs), func(ip netip.Addr) bool {
			return !ip.IsLoopback() && !link.Tailnet(ip.String()) // nobody gives out others, Headscale neither, and the port may be opened there
		})
	}
	if len(t.ips) == 0 {
		return tailnet{state: "starting", why: "Tailscale on this server has no address yet. Wait a few seconds; if it stays, read its log: sudo journalctl -u tailscaled -n 50 --no-pager"}
	}
	if st.CurrentTailnet != nil && st.CurrentTailnet.MagicDNSEnabled {
		if _, err := link.Address(st.FQDN(), link.DefaultPort); err == nil { // it ends up in a command for a root shell
			t.name = st.FQDN()
		}
	}
	if prefs.ShieldsUp {
		t.why = "Tailscale on this server lets nobody in (shields up). Let machines in: sudo tailscale set --shields-up=false"
	}
	for _, x := range st.Peer {
		if x == nil || !strings.EqualFold(x.OS, "linux") || x.ShareeNode {
			continue
		}
		if end := x.Ends(); !end.IsZero() {
			for _, ip := range addrsOf(x.TailscaleIPs) {
				t.ends[ip] = end
			}
		}
		if x.Expired {
			continue
		}
		label, at, _ := strings.Cut(strings.ToLower(strings.TrimSuffix(x.DNSName, ".")), ".")
		if at != "" && at != st.Suffix() && !strings.HasSuffix(at, "."+st.Suffix()) {
			continue // shared into this tailnet: Tailscale lets it open no connection, so it cannot be a node
		}
		if ips := addrsOf(x.TailscaleIPs); len(ips) > 0 {
			t.peers = append(t.peers, tailnetPeer{name: Clean(cmp.Or(label, x.HostName), 63), system: "linux", ips: ips, online: x.Online})
		}
	}
	slices.SortFunc(t.peers, func(a, b tailnetPeer) int {
		if a.online != b.online {
			return map[bool]int{true: -1, false: 1}[a.online]
		}
		return cmp.Or(cmp.Compare(a.name, b.name), a.ips[0].Compare(b.ips[0]))
	})
	return t
}

func addrsOf(list []string) []netip.Addr {
	var out []netip.Addr
	for _, a := range list {
		ip, err := netip.ParseAddr(a)
		if ip = ip.Unmap().WithZone(""); err == nil && !ip.IsUnspecified() { // also as ::ffff:0.0.0.0: the port may be opened there
			out = append(out, ip)
		}
	}
	slices.SortStableFunc(out, func(a, b netip.Addr) int { return a.BitLen() - b.BitLen() }) // IPv4 first
	return out
}

// tailnetServers are where machines of the tailnet reach this server: its address, and
// its name for the day that address changes.
func (s *Service) tailnetServers() []string {
	port := s.port()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	if len(s.tailnet.ips) > 0 {
		out = append(out, net.JoinHostPort(s.tailnet.ips[0].String(), port))
	}
	if s.tailnet.name != "" {
		out = append(out, net.JoinHostPort(s.tailnet.name, port))
	}
	return out
}

// tailnetShut is why no machine gets in over Tailscale, as far as Tailscale and the
// address of the node port say. "" while nothing is known yet. Callers hold mu.
func (s *Service) tailnetShut() string {
	t := &s.tailnet
	if t.state == "" || t.why != "" {
		return t.why
	}
	at := cmp.Or(link.SetListen.Get(s.cfg, config.Instance), link.SetListenDefault.Get(s.cfg, config.Instance))
	only, err := netip.ParseAddr(hostOf(at))
	if err != nil || only.IsUnspecified() || slices.Contains(t.ips, only.Unmap()) || !t.tun && only.IsLoopback() {
		return ""
	}
	return "Nodes are let in at " + only.String() + " only (cluster.listen), and not at this server's Tailscale address. Let them in at every address: kild config set cluster.listen :" + portOf(at)
}

// tailnetMachines are the machines that could become nodes, those that are online first.
func (s *Service) tailnetMachines(most int) []TailnetMachine {
	s.mu.Lock()
	mine := map[netip.Addr]bool{}
	for _, m := range s.members {
		for _, a := range addrsOf(append(slices.Clone(m.rec.Facts.Addresses), m.rec.Address)) {
			mine[a] = true
		}
	}
	peers := s.tailnet.peers
	s.mu.Unlock()
	out := []TailnetMachine{}
	for _, p := range peers {
		if len(out) < most && !slices.ContainsFunc(p.ips, func(a netip.Addr) bool { return mine[a] }) {
			out = append(out, TailnetMachine{Name: p.name, Node: s.freeName(p.name), Address: p.ips[0].String(), System: p.system, Online: p.online})
		}
	}
	return out
}

// Tailnet is what the page shows of it.
func (s *Service) Tailnet() Tailnet {
	out := Tailnet{Machines: s.tailnetMachines(link.SetTailscaleMachines.Get(s.cfg, config.Instance))}
	s.mu.Lock()
	defer s.mu.Unlock()
	out.State, out.Name, out.Problem = cmp.Or(s.tailnet.state, "starting"), s.tailnet.name, s.tailnetShut()
	if out.State == stateUp {
		out.Problem = s.shut(link.ViaTailscale)
	}
	if len(s.tailnet.ips) > 0 {
		out.Address = s.tailnet.ips[0].String()
	}
	out.SignIn = s.canSignIn()
	return out
}

// ReadTailnet waits for what Tailscale says now, for whoever asked for just that.
func (s *Service) ReadTailnet(ctx context.Context) {
	s.mu.Lock()
	s.tailnetAt = time.Time{}
	s.mu.Unlock()
	s.readTailnet(ctx)
}

// onTailnet: Tailscale is one of the ways here. It is while this server is on a tailnet,
// and stays one for nodes that use it, and where no other one uses the port. Callers hold mu.
func (s *Service) onTailnet() bool {
	return s.tailnet.state == stateUp || s.uses(link.ViaTailscale) || s.tailnetOnly()
}

// waiting: the tailnet has machines that are there and could become nodes.
func (s *Service) waiting() bool {
	first := s.tailnetMachines(1)
	return len(first) > 0 && first[0].Online
}

// ---- the port on the tailnet alone (D465) ----

// tailnetOnly: cluster.listen says that machines come in over Tailscale alone.
func (s *Service) tailnetOnly() bool {
	return link.SetListen.Get(s.cfg, config.Instance) == link.ListenTailscale
}

// tailnetListen are this server's addresses on its tailnet with the node port, and no
// other: none while Tailscale has not named them. Without a network device tailscaled
// passes connections on to loopback, so that one is it then.
func (s *Service) tailnetListen() []string {
	port := cmp.Or(portOf(link.SetListenDefault.Get(s.cfg, config.Instance)), link.DefaultPort)
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, ip := range s.tailnet.ips {
		if !s.tailnet.tun {
			ip = netip.AddrFrom4([4]byte{127, 0, 0, 1})
		}
		if a := net.JoinHostPort(ip.String(), port); !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}

// tailnetCaller refuses who comes from elsewhere while the port is for the tailnet alone:
// Linux takes a packet for its Tailscale address on every network it is on.
type tailnetCaller struct {
	net.Listener
	only func() bool
	log  *slog.Logger
	said []string // who was refused already: once each is enough, and the first hundred
}

func (l *tailnetCaller) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		from := hostOf(c.RemoteAddr().String())
		if !l.only() || !link.Tailnet(hostOf(c.LocalAddr().String())) || link.Tailnet(from) {
			return c, nil
		}
		_ = c.Close()
		if len(l.said) < 100 && !slices.Contains(l.said, from) {
			l.said = append(l.said, from)
			l.log.Warn("refused a machine at the node port: nodes are let in over Tailscale only (cluster.listen), and it came from an address outside the tailnet", "address", from)
		}
	}
}

// tailnetWaits is why the port is closed while it may only be open on the tailnet: ""
// until Tailscale was asked for the first time, a moment after the start.
func (s *Service) tailnetWaits() string {
	if !s.tailnetOnly() {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tailnet.state == "" {
		return ""
	}
	return "nodes are let in over Tailscale only (cluster.listen), and Kild waits for this server's address there: " + cmp.Or(s.tailnet.why, "Tailscale named none")
}

// overTailnet: a node's connection goes through the tailnet, also when somebody named
// this server's Tailscale address as one for TCP. Callers hold mu.
func (s *Service) overTailnet(r *record) bool {
	if r.via() != link.ViaTCP {
		return r.via() == link.ViaTailscale
	}
	from, err := netip.ParseAddr(r.Address)
	return err == nil && slices.ContainsFunc(s.tailnet.peers, func(p tailnetPeer) bool { return slices.Contains(p.ips, from.Unmap()) })
}

// staysOn: a node finds the port while it is open on the tailnet alone. The address where
// it came in counts as well: through a subnet router it may be any of this server's.
// Callers hold mu.
func (s *Service) staysOn(r *record) bool {
	at, err := netip.ParseAddr(r.At)
	return s.overTailnet(r) && (r.via() != link.ViaTCP || err == nil && slices.Contains(s.tailnet.ips, at))
}

// closed is why this server takes a node its way no more, "" while it does. Callers hold mu.
func (s *Service) closed(r *record) string {
	if s.tailnetOnly() && s.staysOn(r) {
		return s.shut(link.ViaTailscale)
	}
	return s.shut(r.via())
}

// besideTailnet are the nodes that come over TCP at another address. Callers hold mu.
func (s *Service) besideTailnet() []string {
	var names []string
	for _, m := range s.members {
		if m.rec.via() == link.ViaTCP && !s.staysOn(&m.rec) {
			names = append(names, m.rec.Name)
		}
	}
	slices.Sort(names)
	return names
}

// cutByOff is Cuts for a port that is switched off: only nodes on HTTP come back.
func (s *Service) cutByOff(ctx context.Context) (string, error) {
	if link.SetListen.Get(s.cfg, config.Instance) == link.ListenOff {
		return "", nil
	}
	open, err := s.Tokens(ctx)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.notLoaded(); err != nil {
		return "", err
	}
	var names, out []string
	for _, m := range s.members {
		if m.rec.via() != link.ViaHTTP {
			names = append(names, m.rec.Name)
		}
	}
	if len(names) > 0 {
		slices.Sort(names)
		out = append(out, cutOff(names, "over TCP or Tailscale", "--via http"))
	}
	if slices.ContainsFunc(open, func(t JoinToken) bool { return t.Via != link.ViaHTTP }) {
		out = append(out, "A command for TCP or Tailscale that nobody ran yet stops working too.")
	}
	return strings.Join(out, " "), nil
}

// cutOff says that these nodes cannot come back, and how to move them first.
func cutOff(names []string, how, move string) string {
	who, first, list := names[0]+" connects", names[0], ""
	if n := len(names); n > 1 {
		if most := 10; n > most {
			names = append(names[:most:most], fmt.Sprintf("and %d more", n-most))
		}
		who, list = fmt.Sprintf("%d nodes connect", n), ": "+strings.Join(names, ", ")
	}
	return who + " " + how + list + ". They stay until their connection ends and cannot come back after that. What runs there keeps running, and Kild does not reach it. Move them first: kild nodes set " + first + " " + move + "."
}

// Cuts is what giving cluster.listen this value takes away, "" for nothing: the nodes
// that come over TCP another way cannot come back.
func (s *Service) Cuts(ctx context.Context, listen string) (string, error) {
	if listen == link.ListenOff {
		return s.cutByOff(ctx)
	}
	if listen != link.ListenTailscale || s.tailnetOnly() {
		return "", nil
	}
	s.ReadTailnet(ctx)
	open, err := s.Tokens(ctx)
	if err != nil {
		return "", err
	}
	was, port := s.port(), cmp.Or(portOf(link.SetListenDefault.Get(s.cfg, config.Instance)), link.DefaultPort)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.notLoaded(); err != nil { // nobody knows whom it cuts off
		return "", err
	}
	names := s.besideTailnet()
	needs := s.uses(link.ViaTCP) || s.uses(link.ViaTailscale)
	stay := slices.ContainsFunc(open, func(t JoinToken) bool { return t.Via == link.ViaTailscale })
	for _, m := range s.members {
		stay = stay || s.staysOn(&m.rec)
	}
	var out []string
	if len(names) > 0 {
		out = append(out, cutOff(names, "over TCP and not at this server's Tailscale address", "--via tailscale, or --via http"))
	}
	if n := len(slices.DeleteFunc(open, func(t JoinToken) bool { return t.Via != link.ViaTCP })); n > 0 {
		out = append(out, "A command for TCP that nobody ran yet stops working too.")
	}
	if stay && was != port {
		out = append(out, fmt.Sprintf("The node port changes from %s to %s (cluster.listen.default). Nodes over Tailscale that are away now, and commands for Tailscale that nobody ran yet, do not find it there. To keep the port, first: kild config set cluster.listen.default :%s.", was, port, was))
	}
	if s.tailnet.state != stateUp && (needs || len(open) > 0) {
		out = append(out, "Tailscale does not work on this server now, so no node gets in at all until it does. "+sentence(s.tailnet.why))
	}
	return strings.Join(out, " "), nil
}

// ---- a sign-in that runs out ----

const signInAgain = "sudo tailscale up --force-reauth"

// signInEnds warns of the end of a machine's sign-in to the tailnet, "" while that is
// further away than cluster.tailscale.expiry_warning, and for tagged machines, whose
// sign-in never ends. Callers hold mu.
func (s *Service) signInEnds(end time.Time, whose, again string) string {
	before := dur(s.cfg, link.SetTailscaleExpiry)
	if left := end.Sub(s.now()); end.IsZero() || before == 0 || left > before {
		return ""
	}
	when := "ends on " + end.UTC().Format("2 Jan 2006") + ", and it cannot connect after that"
	if !s.now().Before(end) {
		when = "ended on " + end.UTC().Format("2 Jan 2006")
	}
	where := "turn key expiry off for it: https://login.tailscale.com/admin/machines"
	if s.tailnet.theirs != "" { // the console's page leads nowhere
		where = "turn its expiry off where your tailnet is run, such as in Headscale"
	}
	return whose + " sign-in to Tailscale " + when + ". Sign in again on it (" + again + "), or " + where
}

// nodeSignIn is the same for a node that comes over the tailnet. Callers hold mu.
func (s *Service) nodeSignIn(r *record) string {
	if !s.overTailnet(r) {
		return ""
	}
	for _, a := range addrsOf(append([]string{r.Address}, r.Facts.Addresses...)) {
		if end, ok := s.tailnet.ends[a]; ok {
			return s.signInEnds(end, "Its", signInAgain)
		}
	}
	return ""
}

// ServerWarnings are about this server's own machine, as far as nodes need it.
func (s *Service) ServerWarnings() []string {
	only := s.tailnetOnly()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	if why := s.signInEnds(s.tailnet.mine, "This server's", signInAgain+" --operator="+tailscale.User()); why != "" && (only || slices.ContainsFunc(slices.Collect(maps.Values(s.members)), func(m *member) bool { return s.overTailnet(&m.rec) })) {
		out = append(out, why)
	}
	return out
}
