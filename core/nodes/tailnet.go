package nodes

import (
	"cmp"
	"context"
	"errors"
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
	state string
	why   string       // what keeps machines from connecting: this server is not on a tailnet, or lets nobody in
	ips   []netip.Addr // this server's own there; kept while Tailscale is off, as nodes go on looking there
	name  string       // its MagicDNS name, "" when names do not resolve there
	tun   bool         // false: tailscaled passes connections on to loopback
	peers []tailnetPeer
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
	if prefs == nil {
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
	t := tailnet{state: stateUp, tun: st.TUN}
	if st.Self != nil {
		t.ips = addrsOf(st.Self.TailscaleIPs)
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
		if x == nil || !strings.EqualFold(x.OS, "linux") || x.Expired || x.ShareeNode {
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
		if ip, err := netip.ParseAddr(a); err == nil {
			out = append(out, ip.Unmap())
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
// and stays one for nodes that use it. Callers hold mu.
func (s *Service) onTailnet() bool { return s.tailnet.state == stateUp || s.uses(link.ViaTailscale) }

// waiting: the tailnet has machines that are there and could become nodes.
func (s *Service) waiting() bool {
	first := s.tailnetMachines(1)
	return len(first) > 0 && first[0].Online
}
