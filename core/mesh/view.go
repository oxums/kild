package mesh

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/nodes/link"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// Path states.
const (
	Direct   = "direct"
	Carried  = "carried"  // between the server and a node, over the node's connection to the server: slower, and it works
	Relayed  = "relayed"  // through the server: slower, and it works
	Down     = "down"     // the two cannot talk
	Starting = "starting" // new, still looking for a way
	Unknown  = "unknown"  // a machine is away, so nobody can say
)

// Path is how two machines talk.
type Path struct {
	ID          string     `json:"id" example:"server~nd_x" doc:"Both machine ids, the server first, else in order."`
	A           string     `json:"a" doc:"A machine's id; server for the server's own."`
	AName       string     `json:"aName"`
	B           string     `json:"b"`
	BName       string     `json:"bName"`
	State       string     `json:"state" enum:"direct,carried,relayed,down,starting,unknown" doc:"carried: UDP does not get through between the server and this machine, so their packets go over the machine's own connection to the server."`
	Via         string     `json:"via,omitempty" enum:"tcp,http,tailscale" doc:"carried: how that connection is made."`
	LatencyMs   float64    `json:"latencyMs,omitempty" doc:"There and back, over the way in use. Missing: not measured yet."`
	Since       *time.Time `json:"since,omitempty" doc:"When it got into this state."`
	Reason      string     `json:"reason,omitempty" doc:"Why it is not direct."`
	Fix         string     `json:"fix,omitempty"`
	Command     string     `json:"command,omitempty" doc:"The command that fixes it."`
	On          string     `json:"on,omitempty" doc:"The name of the machine to run it on."`
	PreferRelay bool       `json:"preferRelay" doc:"An admin sends it through the server."`
}

// Member is a machine's side of the network.
type Member struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Connected bool     `json:"connected"`
	Address   string   `json:"address,omitempty" doc:"Its own address in the network between nodes."`
	Port      int      `json:"port,omitempty" doc:"UDP port it listens on. Not mesh.listen_port when that was taken there."`
	Endpoints []string `json:"endpoints" nullable:"false" doc:"Where other machines try to reach it."`
	PublicKey string   `json:"publicKey,omitempty"`
	MTU       int      `json:"mtu,omitempty"`
	Networks  int      `json:"networks" doc:"Environments with a range on it."`
	Refused   uint64   `json:"refused" doc:"Packets from other machines that were dropped because they were not for the environment they came from."`
	Problem   string   `json:"problem,omitempty" doc:"Why it works alone."`
	Fix       string   `json:"fix,omitempty"`
	Command   string   `json:"command,omitempty"`
}

// Move is an environment that gets a new range with its next deployment.
type Move struct {
	Node          string `json:"node"`
	NodeName      string `json:"nodeName"`
	EnvironmentID string `json:"environmentId"`
	ProjectID     string `json:"projectId,omitempty"`
	From          string `json:"from,omitempty"`
	To            string `json:"to,omitempty" doc:"Empty: picked when it happens."`
}

// Pool is how many ranges there are.
type Pool struct {
	Ranges []string `json:"ranges" nullable:"false" doc:"network.ipv4_pool."`
	Total  int      `json:"total"`
	Used   int      `json:"used"`
	IPv6   string   `json:"ipv6,omitempty" doc:"The installation's own /48."`
}

// Overview is the network between nodes.
type Overview struct {
	On      bool     `json:"on" doc:"There is one: mesh.enabled, and a second machine joined."`
	Enabled bool     `json:"enabled" doc:"The setting mesh.enabled."`
	Relay   string   `json:"relay" enum:"auto,never,always"`
	Problem string   `json:"problem,omitempty" doc:"Why the server could not bring it up to date."`
	Members []Member `json:"members" nullable:"false" doc:"The server first."`
	Total   int      `json:"total" doc:"Paths there are."`
	Direct  int      `json:"direct"`
	Carried int      `json:"carried"`
	Relayed int      `json:"relayed"`
	Down    int      `json:"down"`
	Paths   []Path   `json:"paths" nullable:"false" doc:"All of them, or with more than mesh.list.max_paths those that are not direct. The rest of one machine's: ?node=."`
	Listed  bool     `json:"listed" doc:"Paths holds all of them."`
	Moves   []Move   `json:"moves" nullable:"false" doc:"Environments that get a new address range with their next deployment. Until then they keep the one they have."`
	Pool    Pool     `json:"pool"`
}

func problem(status int, code, title, detail string) error {
	return &nodes.Problem{Status: status, Code: code, Title: title, Detail: detail}
}

// Overview is the network as last seen, without asking anybody. node narrows the paths to one machine's.
func (s *Service) Overview(node string) Overview {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.overview(node)
}

func (s *Service) overview(node string) Overview {
	out := Overview{On: s.ready, Enabled: setEnabled.Get(s.cfg, config.Instance), Relay: setRelay.Get(s.cfg, config.Instance), Problem: s.logged,
		Members: []Member{}, Paths: []Path{}, Moves: []Move{}, Listed: true, Pool: Pool{Ranges: []string{}}}
	if !s.ready {
		return out
	}
	taken := s.taken()
	for _, p := range s.pools {
		out.Pool.Ranges = append(out.Pool.Ranges, p.String())
	}
	out.Pool.Total = poolSize(s.pools)
	for p := range taken {
		if overlaps(s.pools, p) {
			out.Pool.Used++
		}
	}
	if setIPv6.Get(s.cfg, config.Instance) {
		out.Pool.IPv6 = s.in.Own6.String()
	}
	has := claims(s.ordered())
	count := map[string]int{}
	for _, x := range s.ordered() {
		if s.live[x.Node] == nil {
			continue
		}
		count[x.Node]++
		cur, there := s.live[x.Node].has[x.Network]
		to := x.V4
		if s.moves(x, has) {
			to = netip.Prefix{}
		}
		if there && cur != to {
			out.Moves = append(out.Moves, Move{Node: x.Node, NodeName: s.live[x.Node].Name, EnvironmentID: x.Environment, ProjectID: x.Project, From: str(cur), To: str(to)})
		}
	}
	ids := slices.Sorted(maps.Keys(s.live))
	slices.SortStableFunc(ids, func(a, b string) int { return cmp.Compare(btoi(a != nodes.ServerID), btoi(b != nodes.ServerID)) })
	for _, id := range ids {
		m := s.live[id]
		v := Member{ID: id, Name: m.Name, Connected: m.Connected, Networks: count[id], PublicKey: s.in.Keys[id], Endpoints: s.endpoints(m, nil),
			Port: int(m.status.GetListenPort()), MTU: int(m.status.GetMtu()), Refused: m.status.GetRefusedPackets()}
		if a := s.addrOf(id); a.IsValid() {
			v.Address = a.String()
		}
		if v.Endpoints == nil {
			v.Endpoints = []string{}
		}
		v.Problem, v.Fix, v.Command = s.trouble(m)
		out.Members = append(out.Members, v)
	}
	most := setListMax.Get(s.cfg, config.Instance)
	n := len(ids)
	out.Total = n * (n - 1) / 2
	s.eachPair(func(p pair) {
		v := s.show(p)
		switch v.State {
		case Direct:
			out.Direct++
		case Carried:
			out.Carried++
		case Relayed:
			out.Relayed++
		case Down:
			out.Down++
		}
		if node != "" && p.a != node && p.b != node {
			return
		}
		if node == "" && out.Total > most && v.State == Direct {
			out.Listed = false
			return
		}
		out.Paths = append(out.Paths, v)
	})
	slices.SortFunc(out.Paths, func(a, b Path) int {
		return cmp.Or(cmp.Compare(btoi(a.A != nodes.ServerID), btoi(b.A != nodes.ServerID)), cmp.Compare(a.ID, b.ID))
	})
	return out
}

func str(p netip.Prefix) string {
	if !p.IsValid() {
		return ""
	}
	return p.String()
}

// trouble is why a machine takes no part, in words, with the fix. Callers hold mu.
func (s *Service) trouble(m *machine) (text, fix, command string) {
	name := s.nameOf(m.id)
	st := m.status
	switch {
	case m.twin != "":
		return "It has the same key as " + s.nameOf(m.twin) + ", so it is probably a copy of its disk", "Give it its own: on it, leave and join again with a new command from Add a node", "sudo kild agent leave"
	case m.err != "":
		return m.err, "", ""
	case m.refused != "":
		return m.refused, "Restart its agent, then test the path again", "sudo systemctl restart kild-agent"
	case st == nil && m.Connected:
		return "", "", ""
	case s.ready && s.in.Hosts[m.id] == 0:
		return fmt.Sprintf("The network between nodes has room for %d nodes, and %s is one more, so it works alone", maxNumber-1, name), "Remove a node you no longer need", ""
	case s.ready && overlaps(m.nets, s.in.Nodes):
		text = fmt.Sprintf("The network %s that %s is in overlaps %s, the addresses the machines have between each other, so it works alone",
			m.nets[slices.IndexFunc(m.nets, s.in.Nodes.Overlaps)], name, s.in.Nodes)
		if _, ok := last4(s.pools, s.taken(), append(s.inUse(nil, ""), m.nets...), nil); !ok {
			return text, "Give Kild a range that is free in all your networks. The machines get their addresses out of it too", fmt.Sprintf("kild config set network.ipv4_pool %q && kild nodes mesh renumber", s.suggest())
		}
		return text, "Give the machines other addresses", "kild nodes mesh renumber"
	}
	switch st.GetProblem() {
	case networkv1.MeshProblem_MESH_PROBLEM_NO_TOOLS:
		return "WireGuard's tools are missing on " + name + ", so it works alone", "Install them there. Kild notices by itself", cmp.Or(m.install, "sudo apt-get install -y wireguard-tools")
	case networkv1.MeshProblem_MESH_PROBLEM_NO_MODULE:
		return "The kernel of " + name + " has no WireGuard, so it works alone", "WireGuard is part of Linux since 5.6. Load it, and if that says it is not found, install your system's current kernel and restart the machine", "sudo modprobe wireguard"
	case networkv1.MeshProblem_MESH_PROBLEM_NO_PORT:
		return fmt.Sprintf("UDP port %d and the ones after it are taken on %s, so it works alone", setListenPort.Get(s.cfg, config.Instance), name), "Pick a free port for all machines", "kild config set mesh.listen_port 52871"
	case networkv1.MeshProblem_MESH_PROBLEM_UNSPECIFIED:
		return "", "", ""
	}
	return "The network between nodes did not come up on " + name + ": " + strings.TrimSpace(st.GetMessage()), "Look at the log of its agent", "sudo journalctl -u kild-agent -n 50 --no-pager"
}

// show is a path in words. Callers hold mu.
func (s *Service) show(p pair) Path {
	now, x := s.o.Now(), s.pathOf(p)
	v := s.view(p, x, now)
	if v.State != x.state {
		x.state, x.since = v.State, now
	}
	since := x.since
	v.Since = &since
	return v
}

func (s *Service) view(p pair, x *path, now time.Time) Path {
	a, b := s.live[p.a], s.live[p.b]
	v := Path{ID: p.String(), A: p.a, AName: a.Name, B: p.b, BName: b.Name, PreferRelay: s.in.Relay[p.String()]}
	for _, m := range []*machine{a, b} {
		if text, fix, cmd := s.trouble(m); text != "" {
			v.State, v.Reason, v.Fix, v.Command = Down, text, fix, cmd
			if cmd != "" && !strings.HasPrefix(cmd, "kild ") {
				v.On = m.Name
			}
			return v
		}
	}
	for _, m := range []*machine{a, b} {
		if !m.Connected {
			v.State, v.Reason = Unknown, fmt.Sprintf("%s is not connected, so nobody can say. What talks over this path goes on without the server", m.Name)
			return v
		}
	}
	dead := s.dur(setDeadAfter)
	ab, ba := s.sight(p.a, p.b), s.sight(p.b, p.a)
	rtt := ab.rtt
	if rtt == 0 || ba.rtt > 0 && ba.rtt < rtt {
		rtt = ba.rtt
	}
	fresh := now.Sub(x.first) < s.dur(setGrace)
	if fresh && (!ab.known || !ba.known) {
		v.State = Starting
		return v
	}
	if !ab.known || !ba.known {
		v.State, v.Reason = Unknown, "One of them did not answer the server in time"
		return v
	}
	if !x.relay && ab.alive(dead) && ba.alive(dead) {
		v.State, v.LatencyMs = Direct, ms(rtt)
		switch {
		case !ab.carried && !ba.carried:
		case fresh:
			v.State, v.Via, v.Reason = Carried, b.Via, "Its packets go over "+link.Word(b.Via)+" while UDP is tried"
		default:
			v.State, v.Via = Carried, b.Via
			s.diagnose(&v, a, b, ab, ba, dead)
		}
		return v
	}
	if x.relay && s.leg(p.a, dead) && s.leg(p.b, dead) {
		v.State, v.LatencyMs = Relayed, ms(rtt)
		switch {
		case setRelay.Get(s.cfg, config.Instance) == relayAlways:
			v.Reason = "mesh.relay is always, so all nodes talk through the server"
		case v.PreferRelay:
			v.Reason = "You chose to send this path through the server"
		case fresh:
			v.State, v.LatencyMs = Starting, 0
		default:
			s.diagnose(&v, a, b, ab, ba, dead)
			var slow []string
			for _, m := range []*machine{a, b} {
				if s.sight(nodes.ServerID, m.id).carried || s.sight(m.id, nodes.ServerID).carried {
					slow = append(slow, m.Name+" over "+link.Word(m.Via))
				}
			}
			if len(slow) > 0 {
				v.Reason += ". The server talks to " + strings.Join(slow, " and to ") + ", because UDP does not get through there either"
			}
		}
		return v
	}
	if fresh {
		v.State = Starting
		return v
	}
	v.State = Down
	if x.relay { // the way through the server is what is broken, so that is what to fix
		for _, m := range []*machine{a, b} {
			if !s.leg(m.id, dead) {
				server := s.live[nodes.ServerID]
				s.diagnose(&v, server, m, s.sight(nodes.ServerID, m.id), s.sight(m.id, nodes.ServerID), dead)
				v.Reason = "They cannot reach each other directly, and " + m.Name + " cannot reach the server's network either. " + v.Reason
				return v
			}
		}
	}
	s.diagnose(&v, a, b, ab, ba, dead)
	return v
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// leg reports whether a node and the server hear each other.
func (s *Service) leg(id string, dead time.Duration) bool {
	return s.sight(nodes.ServerID, id).alive(dead) && s.sight(id, nodes.ServerID).alive(dead)
}

// diagnose says what stands between two machines that are both there.
// Packets that arrive and are not answered are dropped on that machine; packets
// that never arrive are lost before it, and no command on it changes that.
func (s *Service) diagnose(v *Path, a, b *machine, ab, ba sight, dead time.Duration) {
	if ab.narrow || ba.narrow {
		v.Reason = fmt.Sprintf("Between %s and %s only small UDP packets get through: the network in between takes no full ones", s.nameOf(a.id), s.nameOf(b.id))
		if setMTU.Get(s.cfg, config.Instance) > leastMTU {
			v.Fix, v.Command = "Make them smaller, for all machines", fmt.Sprintf("kild config set mesh.mtu %d", leastMTU)
		}
		return
	}
	for _, e := range []struct {
		m, other *machine
		see      sight
	}{{a, b, ab}, {b, a, ba}} {
		if e.see.alive(dead) && !e.see.carried || !e.see.arriving {
			continue
		}
		port := cmp.Or(int(e.m.status.GetListenPort()), setListenPort.Get(s.cfg, config.Instance))
		v.Reason = fmt.Sprintf("Packets from %s arrive at %s and are dropped there, most likely by its firewall", s.nameOf(e.other.id), s.nameOf(e.m.id))
		v.Fix, v.On = fmt.Sprintf("Let UDP port %d in on %s", port, s.nameOf(e.m.id)), e.m.Name
		v.Command = opens(e.m.status.GetFirewall(), "udp", port, port)
		if e.m.status.GetFirewall() == networkv1.HostFirewall_HOST_FIREWALL_UNSPECIFIED {
			v.Fix += ". This is for nftables: use the names of your own table and chain"
		}
		return
	}
	pa, pb := cmp.Or(int(a.status.GetListenPort()), setListenPort.Get(s.cfg, config.Instance)), cmp.Or(int(b.status.GetListenPort()), setListenPort.Get(s.cfg, config.Instance))
	v.Reason = fmt.Sprintf("Packets between %s and %s get lost on the way: a firewall of your provider, or a router that lets nothing in", s.nameOf(a.id), s.nameOf(b.id))
	v.Fix = fmt.Sprintf("In your provider's firewall, allow incoming UDP port %d for %s or port %d for %s. One of the two is enough", pa, s.nameOf(a.id), pb, s.nameOf(b.id))
	if a.id == nodes.ServerID {
		v.Fix = fmt.Sprintf("In your provider's firewall, allow incoming UDP port %d for the server", pa)
		if ab.carried || ba.carried { // the node may as well be the one that is open
			or := "to"
			if pa != pb {
				or = fmt.Sprintf("port %d to", pb)
			}
			v.Fix = fmt.Sprintf("Let UDP port %d in to the server or %s %s, in the router or firewall in front of it. One of the two is enough", pa, or, s.nameOf(b.id))
		}
	}
}

func opens(f networkv1.HostFirewall, proto string, low, high int) string {
	ports := strconv.Itoa(low)
	if high > low {
		ports += "-" + strconv.Itoa(high)
	}
	switch f {
	case networkv1.HostFirewall_HOST_FIREWALL_UFW:
		return fmt.Sprintf("sudo ufw allow %s/%s", strings.Replace(ports, "-", ":", 1), proto)
	case networkv1.HostFirewall_HOST_FIREWALL_FIREWALLD:
		return fmt.Sprintf("sudo firewall-cmd --add-port=%s/%s && sudo firewall-cmd --permanent --add-port=%s/%s", ports, proto, ports, proto)
	}
	return fmt.Sprintf("sudo nft insert rule inet filter input %s dport %s accept", proto, ports)
}

// Opens is the command that lets ports in at a machine's own firewall, ""
// while nobody knows which one it has.
func (s *Service) Opens(id, proto string, low, high int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.live[id]; m != nil && m.status.GetFirewall() != networkv1.HostFirewall_HOST_FIREWALL_UNSPECIFIED {
		return opens(m.status.Firewall, proto, low, high)
	}
	return ""
}

// Way is how two machines talk now.
func (s *Service) Way(a, b string) Path {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case a == b:
		return Path{A: a, B: b, State: Direct}
	case !s.ready || s.live[a] == nil || s.live[b] == nil:
		return Path{A: a, B: b, State: Unknown}
	}
	p := pairOf(a, b)
	return s.view(p, s.pathOf(p), s.o.Now())
}

// Seen is where one machine gets another's packets from, invalid while none
// come over a path of their own: what the networks in between make of its address.
func (s *Service) Seen(at, other string) netip.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	see := s.sight(at, other)
	if !s.ready || !see.heard || see.carried || !see.alive(s.dur(setDeadAfter)) {
		return netip.Addr{}
	}
	for _, p := range s.live[at].status.Peers {
		if from, err := netip.ParseAddrPort(p.Endpoint); err == nil && p.NodeId == other {
			return from.Addr().Unmap()
		}
	}
	return netip.Addr{}
}

// announce tells open pages when something they show changed. Latencies count
// in steps, so a path that swings by a hair does not redraw every page.
func (s *Service) announce() {
	s.mu.Lock()
	o := s.overview("")
	var b strings.Builder
	fmt.Fprint(&b, o.On, o.Enabled, o.Relay, o.Problem, o.Total, len(o.Moves), o.Pool)
	for _, m := range o.Members {
		fmt.Fprint(&b, m.ID, m.Name, m.Connected, m.Port, m.Networks, m.Problem)
	}
	for _, p := range o.Paths {
		step := 0
		for x := p.LatencyMs; x > 1; x /= 1.2 {
			step++
		}
		fmt.Fprint(&b, p.ID, p.State, p.Reason, p.PreferRelay, step)
	}
	now := b.String()
	fresh := now != s.shown
	s.shown = now
	s.mu.Unlock()
	if fresh && s.o.Publish != nil {
		s.o.Publish(domain.Event{Topic: domain.TopicNodes, Kind: "mesh.changed", SubjectID: "mesh", Time: s.o.Now().UTC()})
	}
}

// ---- what admins and the rest of the server ask ----

// Reaches is nil when the server and a node hear each other, so its router and
// its registry can be used there. Otherwise it says why not and what to do.
func (s *Service) Reaches(node string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.live[node]
	if !s.ready || m == nil {
		return problem(409, "no_network_between_nodes", "The machines share no network", "The network between nodes is off, so what runs on other machines cannot be reached from here. Turn it on: kild config set mesh.enabled true")
	}
	p := pairOf(nodes.ServerID, node)
	if v := s.view(p, s.pathOf(p), s.o.Now()); v.State != Direct && v.State != Carried {
		why := cmp.Or(v.Reason, "The path is still being set up")
		if v.Fix != "" {
			why += ". " + v.Fix
		}
		if v.Command != "" {
			why += ": " + v.Command
		}
		return problem(503, "node_no_path", "The server cannot reach "+m.Name+" over the network between nodes", why+". Test it with: kild nodes mesh test server "+m.Name)
	}
	return nil
}

// IsCarried reports whether packets between the server and a node go over the
// node's connection to it now. What is large does better on a connection of its own then.
func (s *Service) IsCarried(node string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ready || s.live[node] == nil {
		return false
	}
	p := pairOf(nodes.ServerID, node)
	return s.view(p, s.pathOf(p), s.o.Now()).State == Carried
}

// Dead is what Reaches says, but only when the way to a node is known to be
// broken: nil while nobody can tell, such as right after a restart of the
// server. When the node's agent is away the server's own end decides: a node
// whose kernel still answers goes on, one that is off or cut off does not.
func (s *Service) Dead(node string) error {
	err := s.Reaches(node)
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.live[node]
	if err == nil || !s.ready || m == nil {
		return nil
	}
	p, now, dead := pairOf(nodes.ServerID, node), s.o.Now(), s.dur(setDeadAfter)
	x := s.pathOf(p)
	if m.Connected {
		if s.view(p, x, now).State != Down {
			return nil
		}
		return err
	}
	if see := s.sight(nodes.ServerID, node); !see.known || see.alive(dead) || !see.heard && now.Sub(x.first) < dead {
		return nil
	}
	return problem(503, "node_no_path", "The server cannot reach "+m.Name+" over the network between nodes",
		fmt.Sprintf("%s has not answered for %s and its agent is not connected, so it is switched off or has no network. Start it, or check its network, then look again: kild nodes mesh test server %s", m.Name, dead, m.Name))
}

// Where is a workload's address on a node, "" when it has none the server can
// send to: it is off, or was attached before the machines shared a network.
// Right after a restart of the server that is known already, and the kernel still has the way there.
func (s *Service) Where(node, workload string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !setEnabled.Get(s.cfg, config.Instance) {
		return ""
	}
	for _, x := range s.shares {
		if k, ok := x.Work[workload]; ok && x.Node == node && k.V4.IsValid() {
			return k.V4.String()
		}
	}
	return ""
}

// Ranges are the addresses an environment has on the other machines, those of before included.
func (s *Service) Ranges(network string) (out []netip.Prefix) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.shares {
		if x.Network == network && x.Node != nodes.ServerID && x.V4.IsValid() {
			out = append(append(out, x.V4), slices.DeleteFunc(slices.Clone(x.Old), func(p netip.Prefix) bool { return !p.Addr().Is4() })...)
		}
	}
	slices.SortFunc(out, func(a, b netip.Prefix) int { return a.Addr().Compare(b.Addr()) })
	return out
}

// Names changes what a workload on a node is found under, without asking the
// node; nil: nothing of it is known any more. For a machine that does not
// answer: its copies must not be handed out while others work (D356).
func (s *Service) Names(ctx context.Context, node, workload string, aliases []string) {
	s.mu.Lock()
	var keys []string
	for key, x := range s.shares {
		if _, ok := x.Work[workload]; ok && x.Node == node {
			keys = append(keys, key)
		}
	}
	s.mu.Unlock()
	aliases = slices.Sorted(slices.Values(aliases))
	changed := false
	for _, key := range keys {
		if err := s.change(ctx, key, func(x *share) bool {
			k, ok := x.Work[workload]
			switch {
			case !ok || len(aliases) > 0 && slices.Equal(k.Aliases, aliases):
				return false
			case len(aliases) == 0:
				delete(x.Work, workload)
			default:
				k.Aliases = aliases
				x.Work[workload] = k
			}
			changed = true
			return true
		}); err != nil {
			s.log.Warn("changing where a workload is found (the next look at the node repairs it)", "node", node, "workload", workload, "err", err)
		}
	}
	if changed {
		s.Kick()
	}
}

// Route says which environments the routers on other nodes serve (D356): those
// nodes may open connections to every workload of these environments, wherever
// it runs. The whole state; nil: none has a router.
func (s *Service) Route(ctx context.Context, routed map[string][]string) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.mu.Lock()
	if !s.loaded || len(routed) == 0 && len(s.in.Routed) == 0 || maps.EqualFunc(routed, s.in.Routed, slices.Equal[[]string]) {
		loaded := s.loaded
		s.mu.Unlock()
		if !loaded && len(routed) > 0 {
			return problem(503, "mesh_starting", "The network between nodes is starting", "The server reads which machines are in it. This is tried again by itself.")
		}
		return nil
	}
	was := s.in.Routed
	s.in.Routed = routed
	s.mu.Unlock()
	if err := s.saveInstall(ctx); err != nil {
		s.mu.Lock()
		s.in.Routed = was
		s.mu.Unlock()
		return err
	}
	s.Kick()
	return nil
}

// Address is a machine's own address in the network, invalid while there is none.
func (s *Service) Address(id string) netip.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ready {
		return netip.Addr{}
	}
	return s.addrOf(id)
}

// Warnings are what a node's page should say about it: it works, and is less than it could be.
func (s *Service) Warnings(node string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.live[node]
	if !s.ready || m == nil {
		return nil
	}
	var out []string
	if text, fix, cmd := s.trouble(m); text != "" {
		if fix != "" {
			text += ". " + fix
		}
		if cmd != "" {
			text += ": " + cmd
		}
		out = append(out, text)
	}
	var shut []string
	for _, x := range s.ordered() {
		if x.Node != node && x.spans() && overlaps(m.nets, x.V4) {
			shut = append(shut, x.V4.String())
		}
	}
	if len(shut) > 0 {
		out = append(out, fmt.Sprintf("It is in a network that overlaps address ranges environments have on other machines (%s), so it cannot reach those. Give them others: kild config set network.ipv4_pool %q, then kild nodes mesh renumber",
			strings.Join(shut[:min(len(shut), 3)], ", "), s.suggest()))
	}
	return out
}

// Check is what makes a new node unusable: no range is left that would work
// there, because its own networks use the pool (case 2 of D353). It asks the node now.
func (s *Service) Check(ctx context.Context, node string) []nodes.Check {
	s.tick(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.live[node]
	if !s.ready || m == nil || m.status == nil {
		return nil
	}
	var in []string
	for _, p := range m.nets {
		if overlaps(s.pools, p) {
			in = append(in, p.String())
		}
	}
	c := nodes.Check{Step: "network", Name: "Address ranges", OK: true, Detail: list(s.pools)}
	if len(in) == 0 {
		return []nodes.Check{c}
	}
	if overlaps(m.nets, s.in.Nodes) {
		c.OK = false
		c.Detail, c.Fix, c.Command = s.trouble(m)
		return []nodes.Check{c}
	}
	c.Detail = fmt.Sprintf("It is in %s, and Kild gives out %s", strings.Join(in, ", "), list(s.pools))
	if _, _, ok := free4(s.pools, s.in.Last, s.taken(), m.nets, nil); !ok {
		c.OK, c.Fix = false, "The networks this machine is in use every address range Kild could give its environments. Give Kild another one that is free in all your networks, then run the checks again"
		c.Command = "kild config set network.ipv4_pool " + strconv.Quote(s.suggest())
	}
	return []nodes.Check{c}
}

// find resolves a machine by id or name.
func (s *Service) find(ref string) (*machine, error) {
	if m := s.live[ref]; m != nil {
		return m, nil
	}
	for _, m := range s.live {
		if m.Name == ref {
			return m, nil
		}
	}
	return nil, problem(404, "node_not_found", "No such node", "No machine has that name or id. List them with: kild nodes list")
}

func (s *Service) findPair(a, b string) (*machine, *machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ready {
		return nil, nil, s.off()
	}
	x, err := s.find(a)
	if err != nil {
		return nil, nil, err
	}
	y, err := s.find(b)
	if err == nil && x == y {
		err = problem(422, "invalid", "Two machines needed", "A path is between two different machines. Name another one for b")
	}
	return x, y, err
}

func (s *Service) off() error {
	if !setEnabled.Get(s.cfg, config.Instance) {
		return problem(409, "mesh_off", "The network between nodes is off", "Turn it on first: kild config set mesh.enabled true")
	}
	if s.logged != "" {
		return problem(503, "mesh_not_ready", "The network between nodes is not up yet", s.logged)
	}
	return problem(409, "mesh_off", "There is only one machine", "The network between nodes starts with the second one. Add it with: kild nodes add")
}

// Test has both ends try all of each other's addresses now, and waits until they
// hear each other or mesh.test.timeout is over.
func (s *Service) Test(ctx context.Context, a, b string) (Path, error) {
	x, y, err := s.findPair(a, b)
	if err != nil {
		return Path{}, err
	}
	p := pairOf(x.id, y.id)
	ctx, cancel := context.WithTimeout(ctx, s.dur(setTest))
	defer cancel()
	for {
		var wg sync.WaitGroup
		for _, e := range [][2]*machine{{x, y}, {y, x}} {
			s.mu.Lock()
			up := e[0].Connected
			s.mu.Unlock()
			if up {
				wg.Go(func() { _ = s.ask(ctx, e[0], []string{e[1].id}) })
			}
		}
		wg.Wait()
		s.mu.Lock()
		both := s.sight(p.a, p.b).alive(s.dur(setDeadAfter)) && s.sight(p.b, p.a).alive(s.dur(setDeadAfter))
		s.mu.Unlock()
		if both || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	s.tick(context.WithoutCancel(ctx)) // what was found counts at once
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.live[p.a] == nil || s.live[p.b] == nil {
		return Path{}, problem(404, "node_not_found", "No such node", "One of them was removed meanwhile")
	}
	if x := s.pathOf(p); s.o.Now().Sub(x.first) < s.dur(setGrace) {
		x.first = s.o.Now().Add(-s.dur(setGrace)) // it was looked at as long as it takes: an answer, not "starting"
	}
	return s.show(p), nil
}

// Prefer sends a path between two nodes through the server, or lets it be direct again.
func (s *Service) Prefer(ctx context.Context, a, b string, relay bool) (Path, error) {
	x, y, err := s.findPair(a, b)
	if err != nil {
		return Path{}, err
	}
	p := pairOf(x.id, y.id)
	if p.a == nodes.ServerID {
		return Path{}, problem(409, "conflict", "The server is the relay", "Every relayed path goes through the server, so its own paths are always direct. Pick two nodes")
	}
	if mode := setRelay.Get(s.cfg, config.Instance); relay && mode == relayNever {
		return Path{}, problem(409, "conflict", "Relaying is off", "mesh.relay is never. Allow it first: kild config set mesh.relay auto")
	}
	s.wmu.Lock()
	s.mu.Lock()
	was := s.in.Relay[p.String()]
	if relay {
		s.in.Relay[p.String()] = true
	} else {
		delete(s.in.Relay, p.String())
	}
	s.mu.Unlock()
	if err = s.saveInstall(ctx); err != nil {
		s.mu.Lock()
		s.in.Relay[p.String()] = was
		s.mu.Unlock()
	}
	s.wmu.Unlock()
	if err != nil {
		return Path{}, err
	}
	s.tick(context.WithoutCancel(ctx))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.live[p.a] == nil || s.live[p.b] == nil {
		return Path{}, problem(404, "node_not_found", "No such node", "One of them was removed meanwhile")
	}
	return s.show(p), nil
}

// Renumbering is what Renumber does.
type Renumbering struct {
	IPv6  string `json:"ipv6,omitempty" doc:"The new /48."`
	Moves []Move `json:"moves" nullable:"false" doc:"Environments that get a new range with their next deployment."`
}

// Renumber gives the installation a new /48, and new ranges to environments
// whose range is not in network.ipv4_pool, is in use in a network of a machine,
// or is had by two. Nothing moves now: every environment keeps its addresses
// until its next deployment, and both sets work in between. Only the machines'
// own addresses change at once, when they are in the way of one: no container has them.
func (s *Service) Renumber(ctx context.Context) (Renumbering, error) {
	s.mu.Lock()
	ready := s.ready
	var err error
	if !ready {
		err = s.off()
	}
	s.mu.Unlock()
	if err != nil {
		return Renumbering{}, err
	}
	pools, err := s.readPools(ctx)
	if err != nil {
		return Renumbering{}, err
	}
	own, err := newOwn6()
	if err != nil {
		return Renumbering{}, err
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.mu.Lock()
	s.pools = pools
	has, taken := claims(s.ordered()), s.taken()
	in, nets := s.in, s.nets()
	in.Nodes, _ = s.better(pools)
	if !in.Nodes.IsValid() {
		err = s.exhausted(nil)
	}
	taken[in.Nodes] = true
	_, _, room := free4(pools, in.Last, taken, nil, nil)
	var next []share
	for _, x := range s.ordered() {
		n := *x
		n.Old = slices.Clone(x.Old)
		must := !overlaps(pools, x.V4) || s.moves(x, has)
		if must || inWay(nets, x.V4) > 0 {
			p, last, ok := free4(pools, in.Last, taken, s.inUse(s.live[x.Node], x.Network), nets)
			if !ok && must && !room {
				err = s.exhausted(s.live[x.Node])
				break
			} // with room, that machine's own networks leave it none: its page says so, and the others do not wait for it
			if ok && (must || inWay(nets, p) < inWay(nets, x.V4)) {
				n.V4, in.Last, taken[p] = p, last, true
				if x.V4.IsValid() {
					n.Old = append(n.Old, x.V4)
				}
			}
		}
		if x.V6.IsValid() {
			n.Old = append(n.Old, x.V6)
			n.V6 = free6(own, n.V4, taken)
			taken[n.V6] = true
		}
		if n.V4 != x.V4 || n.V6 != x.V6 {
			n.Given = s.o.Now()
			next = append(next, n)
		}
	}
	in.Own6 = own
	s.mu.Unlock()
	if err != nil { // none was changed
		return Renumbering{}, problem(409, "pool_exhausted", "Not enough address ranges", err.Error())
	}
	for _, n := range next {
		if err := s.saveShare(ctx, n); err != nil {
			return Renumbering{}, err
		}
		s.mu.Lock()
		s.shares[n.key()] = &n
		s.mu.Unlock()
	}
	s.mu.Lock()
	s.in.Own6, s.in.Last, s.in.Nodes = own, in.Last, in.Nodes
	s.mu.Unlock()
	if err := s.saveInstall(ctx); err != nil {
		return Renumbering{}, err
	}
	s.Kick()
	o := s.Overview("")
	return Renumbering{IPv6: o.Pool.IPv6, Moves: o.Moves}, nil
}

// ---- where a machine can be reached ----

// never are addresses no packet of ours should go to, whoever names them: cloud
// metadata services outside the link-local range.
var never = []netip.Addr{netip.MustParseAddr("100.100.100.200"), netip.MustParseAddr("168.63.129.16"), netip.MustParseAddr("fd00:ec2::254")}

func (s *Service) usable(a netip.Addr) bool {
	return a.IsValid() && a.IsGlobalUnicast() && !slices.Contains(never, a) && a != netip.AddrFrom4([4]byte{255, 255, 255, 255}) &&
		!slices.ContainsFunc(append([]netip.Prefix{s.in.Nodes, s.in.Own6}, s.pools...), func(p netip.Prefix) bool { return p.Contains(a) })
}

// maxEndpoints bounds how many addresses of a machine others try, one after the other.
const maxEndpoints = 8

// endpoints are where a machine may be reached from one in the networks from,
// best guess first: in a network both are in, where the server's WireGuard hears
// it from (behind a router that is the only one that works, with the router's
// port), where its connection to the server comes from, and the rest of its own.
// Callers hold mu.
func (s *Service) endpoints(m *machine, from []netip.Prefix) []string {
	port := uint16(cmp.Or(m.port, uint32(setListenPort.Get(s.cfg, config.Instance)))) //nolint:gosec // a port
	own := s.addrs
	if m.id != nodes.ServerID {
		own = nil
		for _, x := range m.Addresses[:min(len(m.Addresses), 32)] {
			own = append(own, addr(x))
		}
	}
	v6 := from == nil || slices.ContainsFunc(from, func(p netip.Prefix) bool {
		return p.Addr().Is6() && !p.Addr().IsLinkLocalUnicast() && !p.Addr().IsPrivate()
	})
	var out []string
	add := func(a netip.AddrPort) {
		near := slices.ContainsFunc(from, func(p netip.Prefix) bool { return p.Contains(a.Addr()) })
		if s.usable(a.Addr()) && a.Port() != 0 && (a.Addr().Is4() || v6 || near) && !slices.Contains(out, a.String()) && len(out) < maxEndpoints {
			out = append(out, a.String())
		}
	}
	at := func(a netip.Addr) netip.AddrPort { return netip.AddrPortFrom(a, port) }
	for _, a := range own {
		if slices.ContainsFunc(from, func(p netip.Prefix) bool { return p.Contains(a) }) {
			add(at(a))
		}
	}
	for _, p := range s.live[nodes.ServerID].status.GetPeers() {
		if ap, err := netip.ParseAddrPort(p.Endpoint); err == nil && p.NodeId == m.id && p.SilentMs >= 0 {
			add(netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()))
		}
	}
	add(at(addr(m.Address)))
	for _, private := range []bool{false, true} {
		for _, a := range own {
			if a.IsPrivate() == private {
				add(at(a))
			}
		}
	}
	return out
}

// resolve turns host names into addresses; one that does not resolve is left out.
func resolve(ctx context.Context, hosts []string) []netip.Addr {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var out []netip.Addr
	for _, h := range hosts {
		if a := addr(h); a.IsValid() {
			out = append(out, a)
			continue
		}
		if h == "" {
			continue
		}
		got, err := net.DefaultResolver.LookupNetIP(ctx, "ip", h)
		if err != nil {
			continue
		}
		slices.SortFunc(got, netip.Addr.Compare) // resolvers shuffle, and every change is a new plan
		for _, a := range got {
			out = append(out, a.Unmap())
		}
	}
	return slices.CompactFunc(out, func(a, b netip.Addr) bool { return a == b })
}
