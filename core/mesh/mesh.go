// Package mesh makes one private network over all machines of this Kild (D353,
// docs/06-networking.md "Between nodes"): it gives every environment its own
// address range on each machine, tells the machines about each other's keys and
// addresses, decides which pairs talk through the server, and spreads the names
// of what runs where.
//
// It starts with the second machine. A server alone has none of it: no
// interface, no open port, and its network component picks ranges as before.
//
// What a machine says about itself is a claim. Its ranges, its address in the
// mesh and the names of its workloads come from this server; a key counts only
// while no other machine has it; an address of a workload only inside the
// machine's own ranges. The rest (where it can be reached, how a path does) can
// hurt nobody but itself. The threat model in docs/06 goes through each.
package mesh

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/config"
	kconnect "github.com/lu2000luk/kild/core/connect"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/store"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
)

const (
	kindInstall = "mesh"
	kindShare   = "mesh.share"
	installID   = "installation"
)

// Options make a Service.
type Options struct {
	Store   store.Store
	Config  *config.Resolver
	Logger  *slog.Logger
	Publish func(domain.Event)
	// Machines are the nodes that joined; false until they are known.
	Machines func() ([]nodes.Machine, bool)
	// Instance is the id of the network component every environment on a machine uses, "" for none.
	Instance func(ctx context.Context, machine string) string
	// Network reaches that component.
	Network func(instance string) (networkv1connect.NetworkServiceClient, error)
	// BridgePool is what the server's own component takes ranges from: the pool until network.ipv4_pool says otherwise.
	BridgePool func(context.Context) string
	// Addresses are where other machines may reach the server, host names or IP addresses, its own interfaces included.
	Addresses func(context.Context) []string
	// Taken are ranges Kild uses for something else (kild connect).
	Taken func() []netip.Prefix
	// Gone reports whether an environment was deleted.
	Gone func(ctx context.Context, env string) (bool, error)
	// Install is the command that installs the WireGuard tools on a machine.
	Install func(ctx context.Context, machine string) string
	// Serve opens the image registry on the server's own address, or closes it
	// for an invalid one, and answers its port, 0 while it is not open.
	Serve func(netip.Addr) int
	// Carry has a node's packets go over its connection to the server when UDP does
	// not get through (D427), given the ports the server's and the node's WireGuard
	// listen on. It answers what stands in for the other one, on the server and on
	// the node; invalid for a node that cannot. nil: none can.
	Carry func(node string, own, its uint16) (here, there netip.AddrPort)
	// Visit is called for every connected node in every round.
	Visit func(ctx context.Context, node string)
	// Moved is called when an environment got another range on the server; its old gateway address goes on for a while.
	Moved func(env string)
	Now   func() time.Time
}

// install is what the installation has once.
type install struct {
	Own6   netip.Prefix      `json:"own6,omitzero"`  // its /48
	Nodes  netip.Prefix      `json:"nodes,omitzero"` // the machines' own addresses
	Hosts  map[string]int    `json:"hosts,omitempty"`
	Keys   map[string]string `json:"keys,omitempty"`   // public ones; whoever had one first keeps it
	Relay  map[string]bool   `json:"relay,omitempty"`  // paths an admin sends through the server
	Direct map[string]bool   `json:"direct,omitempty"` // paths in use without it, so a restarted server changes none
	Last   int               `json:"last"`             // the range given last
	On     map[string]bool   `json:"on,omitempty"`     // machines that were told to take part
	// Routed: node → the environments its own router serves (Route). Kept, so a
	// restarted server does not cut those routers off until it has a route table.
	Routed map[string][]string `json:"routed,omitempty"`
}

// machine is a computer with its live side.
type machine struct {
	id   string
	turn chan struct{} // one message at a time, so the newest state is also the last to arrive

	// All below is guarded by Service.mu.
	nodes.Machine

	gen      uint64
	sent     *networkv1.SetMeshRequest // held by it, as far as known
	namesGen uint64
	names    *networkv1.SetRemoteNamesRequest
	status   *networkv1.MeshStatus
	at       time.Time // of status
	nets     []netip.Prefix
	port     uint32                  // where it listens, as the others were told
	v6       bool                    // IPv6 can cross it, as the others were told
	told     time.Time               // when that, its key or its addresses last changed (steady)
	slow     time.Time               // when a call last took too long: nobody waits for it for a while
	side     int                     // calls nobody waits for
	err      string                  // why it does not take part
	old      bool                    // its component knows no network between nodes
	refused  string                  // it answers and does not take what it is told
	install  string                  // the command that installs what it misses
	twin     string                  // the machine that has its key
	has      map[string]netip.Prefix // by network: the range in use there
	here     netip.AddrPort          // what Carry answered
	there    netip.AddrPort
}

// Service keeps the network between nodes.
type Service struct {
	o   Options
	st  store.Store
	cfg *config.Resolver
	log *slog.Logger

	round sync.Mutex // one tick at a time
	wmu   sync.Mutex // one change to the records at a time; taken before mu
	kick  chan struct{}

	mu      sync.Mutex
	loaded  bool
	ready   bool // the network is wanted, and what runs on the server is known
	in      install
	shares  map[string]*share
	live    map[string]*machine // the server too
	paths   map[pair]*path
	pools   []netip.Prefix
	addrs   []netip.Addr // the server's
	server  string       // its component's id
	relists time.Time
	cleaned time.Time
	full    string // why there is no range left
	shown   string // what was last announced
	logged  string
	serves  int               // the registry's port for nodes
	own     map[string][]work // network → names of the server itself on its gateway there (client.go, SetServices)
	saved   map[string]string // the keys as last written
}

// path is what is known about two machines.
type path struct {
	relay   bool // what the plans say
	settled bool // what both ends were last told
	first   time.Time
	state   string
	since   time.Time
}

// New makes a Service. Nothing happens before Start.
func New(o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Service{o: o, st: o.Store, cfg: o.Config, log: o.Logger, kick: make(chan struct{}, 1),
		shares: map[string]*share{}, live: map[string]*machine{}, paths: map[pair]*path{}}
}

func (s *Service) dur(d config.DurationSetting) time.Duration { return d.Get(s.cfg, config.Instance) }

// Start loads what was given out and keeps the machines current until ctx ends.
func (s *Service) Start(ctx context.Context) error {
	if err := s.load(ctx); err != nil {
		return fmt.Errorf("load the address ranges of the network between nodes: %w", err)
	}
	go func() {
		for {
			s.tick(ctx)
			select {
			case <-ctx.Done():
				return
			case <-s.kick:
			case <-time.After(s.dur(setInterval)):
			}
		}
	}()
	return nil
}

// Kick has the machines looked at now.
func (s *Service) Kick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *Service) load(ctx context.Context) error {
	var in install
	r, err := s.st.GetRecord(ctx, kindInstall, installID)
	if err == nil {
		err = json.Unmarshal(r.Data, &in)
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	shares := map[string]*share{}
	for after := ""; ; {
		l, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: kindShare}, store.Page{After: after, Limit: 500})
		if err != nil {
			return err
		}
		for _, r := range l.Items {
			x := &share{}
			if err := json.Unmarshal(r.Data, x); err != nil {
				return fmt.Errorf("range %s: %w", r.ID, err)
			}
			shares[x.key()] = x
		}
		if after = l.Next; after == "" {
			break
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.in, s.shares, s.loaded = in, shares, true
	for _, m := range []*map[string]bool{&s.in.Relay, &s.in.Direct, &s.in.On} {
		if *m == nil {
			*m = map[string]bool{}
		}
	}
	if s.in.Hosts == nil {
		s.in.Hosts = map[string]int{}
	}
	if s.in.Keys == nil {
		s.in.Keys = map[string]string{}
	}
	return nil
}

// ---- records ----

func (s *Service) saveInstall(ctx context.Context) error {
	s.mu.Lock()
	data, err := json.Marshal(s.in)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.st.PutRecord(ctx, &store.Record{Kind: kindInstall, ID: installID, Scope: "instance", Data: data})
}

// saveShare writes one range; what runs on the server is read from its component instead.
func (s *Service) saveShare(ctx context.Context, x share) error {
	if x.Node == nodes.ServerID {
		x.Work = nil
	}
	data, err := json.Marshal(x)
	if err != nil {
		return err
	}
	return s.st.PutRecord(ctx, &store.Record{Kind: kindShare, ID: x.key(), Scope: "node", ScopeID: x.Node, Data: data})
}

// change alters one share and saves it before it counts. A nil copy from f leaves all as it is.
func (s *Service) change(ctx context.Context, key string, f func(x *share) bool) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.mu.Lock()
	x := s.shares[key]
	if x == nil {
		s.mu.Unlock()
		return nil
	}
	next := *x
	next.Old, next.Work = slices.Clone(x.Old), maps.Clone(x.Work)
	s.mu.Unlock()
	if !f(&next) {
		return nil
	}
	if next.Node != nodes.ServerID || next.V4 != x.V4 || next.V6 != x.V6 || !slices.Equal(next.Old, x.Old) {
		if err := s.saveShare(ctx, next); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.shares[key] = &next
	s.mu.Unlock()
	return nil
}

func (s *Service) drop(ctx context.Context, keys ...string) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	for _, k := range keys {
		if err := s.st.DeleteRecord(ctx, kindShare, k); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		s.mu.Lock()
		delete(s.shares, k)
		s.mu.Unlock()
	}
	return nil
}

// ---- one round ----

func (s *Service) tick(ctx context.Context) {
	s.round.Lock()
	defer s.round.Unlock()
	joined, known := s.o.Machines()
	s.mu.Lock()
	loaded := s.loaded
	s.mu.Unlock()
	if !known || !loaded || ctx.Err() != nil {
		return
	}
	err := func() error {
		if err := s.meet(ctx, joined); err != nil {
			return err
		}
		if len(joined) == 0 || !setEnabled.Get(s.cfg, config.Instance) {
			return s.stop(ctx)
		}
		return s.run(ctx)
	}()
	why := ""
	if err != nil {
		why = err.Error()
	}
	s.mu.Lock()
	fresh := why != s.logged
	s.logged = why
	s.mu.Unlock()
	if fresh && why != "" && ctx.Err() == nil {
		s.log.Warn("the network between nodes is not current; tried again", "err", err)
	}
	s.announce()
}

// meet takes in who is there, and gives back the ranges of who is not any more.
func (s *Service) meet(ctx context.Context, joined []nodes.Machine) error {
	s.mu.Lock()
	now := s.o.Now()
	there := map[string]bool{}
	for _, m := range append([]nodes.Machine{{ID: nodes.ServerID, Name: nodes.ServerID, Connected: true}}, joined...) {
		there[m.ID] = true
		l := s.live[m.ID]
		if l == nil {
			l = &machine{id: m.ID, turn: make(chan struct{}, 1)}
			s.live[m.ID] = l
		} else if moved := m.Address != l.Address || !slices.Equal(m.Addresses, l.Addresses); moved && s.steady(l, now) {
			m.Address, m.Addresses = l.Address, l.Addresses
		} else if moved {
			l.told = now
		}
		l.Machine = m
	}
	maps.DeleteFunc(s.live, func(id string, _ *machine) bool { return !there[id] })
	maps.DeleteFunc(s.paths, func(p pair, _ *path) bool { return !there[p.a] || !there[p.b] })
	var gone []string
	for k, x := range s.shares {
		if !there[x.Node] {
			gone = append(gone, k)
		}
	}
	s.mu.Unlock()
	return s.drop(ctx, gone...)
}

// steady reports whether what a machine says about itself has to stay for now:
// its key, port and addresses are part of every other machine's plan, so one
// that changes them all the time would keep all of them busy. Callers hold mu.
func (s *Service) steady(m *machine, now time.Time) bool {
	return !m.told.IsZero() && now.Sub(m.told) < s.dur(setRefresh)
}

func (s *Service) run(ctx context.Context) error {
	// Asked first: the machines' own addresses must not be ones of a network a machine is in.
	s.each(ctx, func(ctx context.Context, m *machine) error {
		err := s.ask(ctx, m, nil)
		s.mu.Lock()
		missing := m.status.GetProblem() == networkv1.MeshProblem_MESH_PROBLEM_NO_TOOLS && m.install == ""
		s.mu.Unlock()
		if missing {
			cmd := s.o.Install(ctx, m.id)
			s.mu.Lock()
			m.install = cmd
			s.mu.Unlock()
		}
		return err
	})
	if err := s.prepare(ctx); err != nil {
		return err
	}
	s.carry()
	s.judge()
	for range 3 { // a machine's first answer brings its key, which the others then need
		if !s.tell(ctx) {
			break
		}
		s.judge()
	}
	if !s.settle() {
		s.tell(ctx)
	}
	s.each(ctx, s.tellNames)
	s.each(ctx, func(ctx context.Context, m *machine) error {
		if m.id != nodes.ServerID {
			s.o.Visit(ctx, m.id)
		}
		return nil
	})
	return s.keep(ctx)
}

// carry learns which nodes can have their packets carried. Carry takes locks of
// its own, so it is asked without mu.
func (s *Service) carry() {
	if s.o.Carry == nil {
		return
	}
	s.mu.Lock()
	ports := map[string]uint16{}
	for id, m := range s.live {
		if p := m.status.GetListenPort(); p < 1<<16 {
			ports[id] = uint16(p) //nolint:gosec // just checked
		}
	}
	s.mu.Unlock()
	for id, its := range ports {
		if id == nodes.ServerID {
			continue
		}
		here, there := s.o.Carry(id, ports[nodes.ServerID], its)
		s.mu.Lock()
		if m := s.live[id]; m != nil {
			m.here, m.there = here, there
		}
		s.mu.Unlock()
	}
}

// each does something with every connected machine at once. One that hangs is
// waited for once in mesh.refresh.interval, and served on the side in between:
// a machine cannot keep the others from hearing what is new.
func (s *Service) each(ctx context.Context, f func(context.Context, *machine) error) {
	limit := s.dur(setAnswer)
	one := func(m *machine) {
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		began := time.Now()
		if err := f(ctx, m); err != nil {
			s.log.Debug("network between nodes", "machine", m.id, "err", err)
		}
		s.mu.Lock()
		if time.Since(began) > limit/2 {
			m.slow = time.Now()
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	var wg sync.WaitGroup
	for _, m := range s.live {
		switch {
		case !m.Connected:
		case m.slow.IsZero() || time.Since(m.slow) > s.dur(setRefresh):
			wg.Go(func() { one(m) })
		case m.side < 4: // a round: what it holds, what it should, names, visit
			m.side++
			go func() {
				one(m)
				s.mu.Lock()
				m.side--
				s.mu.Unlock()
			}()
		}
	}
	s.mu.Unlock()
	wg.Wait()
}

func (s *Service) client(ctx context.Context, id string) (networkv1connect.NetworkServiceClient, error) {
	inst := s.o.Instance(ctx, id)
	if inst == "" {
		return nil, errors.New("this server has no network component. Add net/bridge in Settings, Components")
	}
	return s.o.Network(inst)
}

// prepare gets the server's own networks, the installation's ranges and every
// machine's number ready. Ranges the server has already are taken in before any
// is given out.
func (s *Service) prepare(ctx context.Context) error {
	now := s.o.Now()
	s.mu.Lock()
	due := !s.ready || now.Sub(s.relists) >= s.dur(setRefresh)
	s.mu.Unlock()
	if due {
		if err := s.relist(ctx, now); err != nil {
			return err
		}
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.mu.Lock()
	err, dirty := s.number()
	if err == nil {
		s.ready = true
	}
	s.mu.Unlock()
	if err == nil && dirty {
		err = s.saveInstall(ctx)
	}
	if err == nil {
		s.serve()
	}
	return err
}

// serve opens or closes the registry for nodes. The address is there once the
// network is up on the server, so the first round finds none.
func (s *Service) serve() {
	var at netip.Addr
	if s.mu.Lock(); s.ready && SetRegistry.Get(s.cfg, config.Instance) && s.in.On[nodes.ServerID] {
		at = s.addrOf(nodes.ServerID)
	}
	s.mu.Unlock()
	port := s.o.Serve(at)
	s.mu.Lock()
	s.serves = port
	s.mu.Unlock()
}

// Registry is where nodes reach the image registry, invalid while they cannot.
func (s *Service) Registry() netip.AddrPort {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ready || s.serves == 0 {
		return netip.AddrPort{}
	}
	return netip.AddrPortFrom(s.addrOf(nodes.ServerID), uint16(s.serves)) //nolint:gosec // a port
}

// number gives every machine its address. Callers hold wmu and mu.
func (s *Service) number() (err error, dirty bool) { //nolint:revive // the error decides
	if !s.in.Own6.IsValid() {
		if s.in.Own6, err = newOwn6(); err != nil {
			return err, false
		}
		dirty = true
	}
	alone := true // no node takes part yet, so another range for the machines changes nothing for anybody
	for id := range s.in.On {
		alone = alone && id == nodes.ServerID
	}
	if !s.in.Nodes.IsValid() || alone {
		p, ok := s.better(s.pools)
		if !ok {
			return s.exhausted(nil), dirty
		}
		if p != s.in.Nodes {
			s.in.Nodes, dirty = p, true
		}
	}
	for id := range s.in.Hosts {
		if s.live[id] == nil {
			delete(s.in.Hosts, id)
			dirty = true
		}
	}
	for id := range s.in.Keys {
		if s.live[id] == nil {
			delete(s.in.Keys, id)
			delete(s.in.On, id)
			dirty = true
		}
	}
	for _, m := range []map[string]bool{s.in.Relay, s.in.Direct} {
		for k := range m {
			if a, b, _ := strings.Cut(k, "~"); s.live[a] == nil || s.live[b] == nil {
				delete(m, k)
				dirty = true
			}
		}
	}
	used := map[int]bool{1: true}
	for _, n := range s.in.Hosts {
		used[n] = true
	}
	for _, id := range slices.Sorted(maps.Keys(s.live)) {
		if s.in.Hosts[id] != 0 {
			continue
		}
		n := 1
		for id != nodes.ServerID && used[n] {
			n++
		}
		if n > maxNumber {
			continue // trouble says it on that node
		}
		s.in.Hosts[id], used[n], dirty = n, true, true
	}
	return nil, dirty
}

// maxNumber is the last number a machine can have in a /24.
const maxNumber = 254

// better is the range for the machines' own addresses: the one there is, unless
// another is in the way of fewer of them. Callers hold mu.
func (s *Service) better(pools []netip.Prefix) (netip.Prefix, bool) {
	cur, avoid := s.in.Nodes, s.inUse(nil, "")
	free := cur.IsValid() && !overlaps(avoid, cur)
	if free && inWay(s.nets(), cur) == 0 {
		return cur, true
	}
	p, ok := last4(pools, s.taken(), avoid, s.nets())
	if free && (!ok || inWay(s.nets(), p) >= inWay(s.nets(), cur)) {
		return cur, true
	}
	return p, ok
}

func (s *Service) addrOf(id string) netip.Addr {
	n := s.in.Hosts[id]
	if n == 0 || !s.in.Nodes.IsValid() {
		return netip.Addr{}
	}
	b := s.in.Nodes.Addr().As4()
	b[3] = byte(n) //nolint:gosec // 1 to 254
	return netip.AddrFrom4(b)
}

// taken are the ranges in use, with those the machines' components say they
// have: a range picked before there was a network between nodes may still have workloads.
func (s *Service) taken() map[netip.Prefix]bool {
	out := map[netip.Prefix]bool{}
	if s.in.Nodes.IsValid() {
		out[s.in.Nodes] = true
	}
	for _, x := range s.shares {
		for _, p := range x.ranges() {
			out[p] = true
		}
	}
	return out
}

// nets are the networks each node says it is in. Callers hold mu.
func (s *Service) nets() [][]netip.Prefix {
	var out [][]netip.Prefix
	for id, m := range s.live {
		if id != nodes.ServerID && len(m.nets) > 0 {
			out = append(out, m.nets)
		}
	}
	return out
}

// suggest is a range to add to the pool that is in nobody's way. Callers hold mu.
func (s *Service) suggest() string {
	return suggest(slices.Concat(append(s.nets(), s.inUse(nil, ""))...), s.pools)
}

// relist reads what every machine's component has: networks and who is attached.
func (s *Service) relist(ctx context.Context, now time.Time) error {
	pools, err := s.readPools(ctx)
	if err != nil {
		return err
	}
	addrs := resolve(ctx, s.o.Addresses(ctx))
	inst := s.o.Instance(ctx, nodes.ServerID)
	s.mu.Lock()
	s.pools, s.addrs, s.server = pools, addrs, inst
	server := s.live[nodes.ServerID]
	s.mu.Unlock()
	if err := s.list(ctx, server); err != nil { // without it nothing is known about the ranges in use
		return fmt.Errorf("read the server's own networks: %w", err)
	}
	s.each(ctx, func(ctx context.Context, m *machine) error {
		if m == server {
			return nil
		}
		return s.list(ctx, m)
	})
	s.mu.Lock()
	s.relists = now
	clean := now.Sub(s.cleaned) >= s.dur(setCleanup)
	if clean {
		s.cleaned = now
	}
	s.mu.Unlock()
	if clean {
		s.clean(ctx)
	}
	return nil
}

func (s *Service) readPools(ctx context.Context) ([]netip.Prefix, error) {
	r := s.cfg.Resolve(setPool.Key, config.Instance)
	if r.Source == config.FromDefault {
		if p, err := parsePools(s.o.BridgePool(ctx)); err == nil {
			return p, nil
		}
	}
	return parsePools(setPool.Get(s.cfg, config.Instance))
}

// list brings the shares of a machine in line with what is there. The server's
// component is this server's own word; from a node only absence is taken.
func (s *Service) list(ctx context.Context, m *machine) error {
	cl, err := s.client(ctx, m.id)
	if err != nil {
		return err
	}
	began := s.o.Now()
	nw, err := cl.ListNetworks(ctx, connect.NewRequest(&networkv1.ListNetworksRequest{}))
	if err != nil {
		return err
	}
	at, err := cl.ListAttachments(ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{}))
	if err != nil {
		return err
	}
	has := map[string]netip.Prefix{}
	specs := map[string]*networkv1.NetworkSpec{}
	six := map[string]netip.Prefix{}
	for _, n := range nw.Msg.Networks {
		id := n.GetSpec().GetId()
		p, err := netip.ParsePrefix(n.Ipv4Cidr)
		if id == "" || err != nil || !p.Addr().Is4() || p.Bits() != 24 {
			continue // another component's idea of a range: it is not routed
		}
		has[id], specs[id] = p.Masked(), n.Spec
		if p, err := netip.ParsePrefix(n.Ipv6Cidr); err == nil && p.Bits() == 64 {
			six[id] = p.Masked()
		}
	}
	by := map[string][]*networkv1.Attachment{}
	for _, a := range at.Msg.Attachments {
		by[a.NetworkId] = append(by[a.NetworkId], a)
	}
	s.mu.Lock()
	m.has = maps.Clone(has) // client.go adds to it
	var keys []string
	for k, x := range s.shares {
		if x.Node == m.id {
			keys = append(keys, k)
		}
	}
	s.mu.Unlock()
	server := m.id == nodes.ServerID
	if server {
		for _, id := range slices.Sorted(maps.Keys(has)) {
			if err := s.adopt(ctx, id, specs[id], has[id], six[id]); err != nil {
				return err
			}
		}
	}
	for _, k := range keys {
		var gone bool
		err := s.change(ctx, k, func(x *share) bool {
			// One just asked for may not be there yet, and its range must not go to somebody else meanwhile.
			if _, ok := has[x.Network]; !ok && x.asked.Before(began.Add(-s.dur(setRefresh))) && (server || len(x.Work) == 0) {
				gone = true
				return false
			}
			next := reconcile(*x, by[x.Network], []netip.Prefix{has[x.Network], six[x.Network]}, server, began)
			changed := len(next.Old) != len(x.Old) || !maps.EqualFunc(next.Work, x.Work, work.equal)
			*x = next
			return changed
		})
		if err == nil && gone {
			err = s.drop(ctx, k)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (k work) equal(o work) bool {
	return k.Attachment == o.Attachment && k.V4 == o.V4 && k.V6 == o.V6 && slices.Equal(k.Aliases, o.Aliases)
}

// reconcile drops what is no longer attached, and old ranges nobody is in any
// more and that are not in use (cur). A list that began before a workload was
// attached says nothing about it.
func reconcile(x share, there []*networkv1.Attachment, cur []netip.Prefix, server bool, began time.Time) share {
	next := map[string]work{}
	ids := map[string]bool{}
	for _, a := range there {
		ids[a.Id] = true
		if server {
			k := work{Attachment: a.Id, Aliases: slices.Sorted(slices.Values(a.Aliases))}
			k.V4, k.V6 = addr(a.Ipv4), addr(a.Ipv6)
			next[a.WorkloadId] = k
		}
	}
	for id, k := range x.Work {
		if _, ok := next[id]; !ok && (k.Since.After(began) || !server && ids[k.Attachment]) {
			next[id] = k
		}
	}
	x.Work = next
	x.Old = slices.DeleteFunc(slices.Clone(x.Old), func(p netip.Prefix) bool {
		if x.Given.After(began) || slices.Contains(cur, p) {
			return false
		}
		return !slices.ContainsFunc(there, func(a *networkv1.Attachment) bool {
			return p.Contains(addr(a.Ipv4)) || p.Contains(addr(a.Ipv6))
		})
	})
	return x
}

func addr(s string) netip.Addr {
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}
	}
	return a.Unmap().WithZone("")
}

// adopt takes in a network the server's component has: what exists keeps its
// range. One it picked itself while there was no network between nodes counts
// like one that was given, and wins over a node's if both have it.
func (s *Service) adopt(ctx context.Context, id string, spec *networkv1.NetworkSpec, v4, v6 netip.Prefix) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.mu.Lock()
	x := s.shares[nodes.ServerID+"/"+id]
	if x != nil && (x.V4 == v4 || slices.Contains(x.Old, v4)) {
		s.mu.Unlock()
		return nil
	}
	if v6.IsValid() && !s.in.Own6.IsValid() { // it has IPv6 already: its /48 stays until Renumber
		s.in.Own6 = netip.PrefixFrom(v6.Addr(), 48).Masked()
	}
	s.mu.Unlock()
	next := share{Node: nodes.ServerID, Network: id, Environment: spec.GetEnvironmentId(), Project: spec.GetProjectId(), V4: v4, V6: v6, Given: s.o.Now()}
	if err := s.saveShare(ctx, next); err != nil {
		return err
	}
	s.mu.Lock()
	s.shares[next.key()] = &next
	s.mu.Unlock()
	return nil
}

// clean removes networks of environments that were deleted, which hold a range
// for nothing: only empty ones, and on nodes only those this server made there.
func (s *Service) clean(ctx context.Context) {
	s.mu.Lock()
	idle := map[string][]*share{}
	for _, x := range s.shares {
		if len(x.Work) == 0 && x.Environment != "" && s.live[x.Node] != nil && s.live[x.Node].Connected {
			idle[x.Environment] = append(idle[x.Environment], x)
		}
	}
	s.mu.Unlock()
	for env, list := range idle {
		if gone, err := s.o.Gone(ctx, env); err != nil || !gone {
			continue
		}
		for _, x := range list {
			cl, err := s.client(ctx, x.Node)
			if err == nil { // without force: one that is in use after all stays
				_, err = cl.DeleteNetwork(ctx, connect.NewRequest(&networkv1.DeleteNetworkRequest{Id: x.Network}))
			}
			if connect.CodeOf(err) == connect.CodeNotFound {
				err = nil
			}
			if err == nil {
				err = s.drop(ctx, x.key())
			}
			if err != nil {
				s.log.Debug("removing the network of a deleted environment", "machine", x.Node, "network", x.Network, "err", err)
			}
		}
	}
}

// ---- talking to the machines ----

// world is what the planner sees now. Callers hold mu.
func (s *Service) world() *world {
	w := &world{nodes: s.in.Nodes, set: settings{port: setListenPort.Get(s.cfg, config.Instance), mtu: setMTU.Get(s.cfg, config.Instance),
		keepalive: s.dur(setKeepalive), deadAfter: s.dur(setDeadAfter), try: s.dur(setEndpointTry), check: s.dur(setInterval),
		after: s.dur(setCarryAfter), retry: s.dur(setCarryRetry), retryMax: s.dur(setCarryRetryMax)},
		relay: func(p pair) bool { return s.pathOf(p).relay }, idle: s.idle, serves: uint32(s.serves), routed: s.in.Routed, own: s.own} //nolint:gosec // a port
	ids := slices.Sorted(maps.Keys(s.live))
	slices.SortStableFunc(ids, func(a, b string) int { return cmp.Compare(btoi(a != nodes.ServerID), btoi(b != nodes.ServerID)) })
	for _, id := range ids {
		m := s.live[id]
		w.hosts = append(w.hosts, &host{id: id, addr: s.addrOf(id), key: s.in.Keys[id], v6: m.v6, nets: m.nets, here: m.here, there: m.there,
			endpoints: func(from *host) []string { return s.endpoints(m, from.nets) }})
	}
	w.shares = s.ordered()
	return w
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Service) ordered() []*share {
	return slices.SortedFunc(maps.Values(s.shares), func(a, b *share) int {
		return cmp.Or(a.Given.Compare(b.Given), cmp.Compare(a.key(), b.key()))
	})
}

// pathOf is what is known about a path; a new one starts through the server,
// unless it was direct when this server last ran.
func (s *Service) pathOf(p pair) *path {
	x := s.paths[p]
	if x == nil {
		relay := p.a != nodes.ServerID && !s.in.Direct[p.String()] && setRelay.Get(s.cfg, config.Instance) != relayNever
		x = &path{relay: relay, settled: relay, first: s.o.Now()}
		s.paths[p] = x
	}
	return x
}

func (m *machine) take(ctx context.Context) error {
	select {
	case m.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ask reads a machine's status. Generation 0 is never newer than what it holds, so nothing changes there.
func (s *Service) ask(ctx context.Context, m *machine, probe []string) error {
	if err := m.take(ctx); err != nil {
		return err
	}
	defer func() { <-m.turn }()
	cl, err := s.client(ctx, m.id)
	if err != nil {
		return err
	}
	res, err := cl.SetMesh(ctx, connect.NewRequest(&networkv1.SetMeshRequest{Probe: probe}))
	return s.heard(m, res, err)
}

// tell sends every connected machine whose wanted state changed the new one. It reports whether any did.
func (s *Service) tell(ctx context.Context) bool {
	var mu sync.Mutex
	told := false
	s.each(ctx, func(ctx context.Context, m *machine) error {
		sent, err := s.tellOne(ctx, m)
		mu.Lock()
		told = told || sent
		mu.Unlock()
		return err
	})
	mu.Lock()
	defer mu.Unlock()
	return told
}

func (s *Service) tellOne(ctx context.Context, m *machine) (sent bool, err error) {
	if err := m.take(ctx); err != nil {
		return false, err
	}
	defer func() { <-m.turn }()
	s.mu.Lock()
	want := s.world().plan(m.id)
	if want == nil && s.in.On[m.id] { // it cannot take part any more: its own network has the same addresses now
		want = &networkv1.SetMeshRequest{}
	}
	if !s.ready || want == nil || m.status == nil || m.sent != nil && proto.Equal(want, m.sent) && m.status.Generation == m.gen {
		s.mu.Unlock()
		return false, nil
	}
	m.gen = max(m.gen, m.status.Generation, uint64(s.o.Now().UnixMilli())-1) + 1 //nolint:gosec // after 1970
	req := proto.CloneOf(want)
	req.Generation = m.gen
	fresh := !s.in.On[m.id]
	s.in.On[m.id] = true
	s.mu.Unlock()
	if fresh { // saved first: whoever was told to take part has to be told to stop one day
		s.wmu.Lock()
		err = s.saveInstall(ctx)
		s.wmu.Unlock()
		if err != nil {
			s.mu.Lock()
			delete(s.in.On, m.id)
			s.mu.Unlock()
			return false, err
		}
	}
	cl, err := s.client(ctx, m.id)
	if err != nil {
		return false, err
	}
	res, err := cl.SetMesh(ctx, connect.NewRequest(req))
	s.mu.Lock()
	m.sent, m.refused = nil, ""
	switch code := connect.CodeOf(err); {
	case err == nil && res.Msg.GetStatus().GetGeneration() == req.Generation:
		m.sent = want
	case err != nil && code != connect.CodeUnavailable && code != connect.CodeDeadlineExceeded && code != connect.CodeCanceled:
		m.refused = "It did not take the network between nodes: " + nodes.Clean(err.Error(), 300)
	}
	s.mu.Unlock()
	return true, s.heard(m, res, err)
}

// tellNames sends a machine the names of what runs on the others.
func (s *Service) tellNames(ctx context.Context, m *machine) error {
	if err := m.take(ctx); err != nil {
		return err
	}
	defer func() { <-m.turn }()
	s.mu.Lock()
	if !s.ready || !m.sent.GetEnabled() {
		s.mu.Unlock()
		return nil
	}
	want := s.world().names(m.id, s.dur(setNamesTTL))
	if m.names != nil && proto.Equal(want, m.names) {
		s.mu.Unlock()
		return nil
	}
	m.namesGen = max(m.namesGen, uint64(s.o.Now().UnixMilli())-1) + 1 //nolint:gosec // after 1970
	req := proto.CloneOf(want)
	req.Generation = m.namesGen
	s.mu.Unlock()
	cl, err := s.client(ctx, m.id)
	if err != nil {
		return err
	}
	res, err := cl.SetRemoteNames(ctx, connect.NewRequest(req))
	s.mu.Lock()
	defer s.mu.Unlock()
	m.names = nil
	if err == nil {
		if got := res.Msg.Generation; got == req.Generation {
			m.names = want
		} else if got < 1<<62 { // it holds a newer one, of a server whose clock was ahead: go on from there
			m.namesGen = got
		}
	}
	return err
}

// heard takes in what a machine answered. A node's words are cleaned and
// counted, and its key is taken only when no other machine has it.
func (s *Service) heard(m *machine, res *connect.Response[networkv1.SetMeshResponse], err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		switch connect.CodeOf(err) {
		case connect.CodeUnimplemented:
			m.old = true
			m.err = "Its Kild is too old for the network between nodes. Update it: kild nodes update " + m.Name
			if m.id == nodes.ServerID {
				m.err = "The network component of the server cannot connect machines. Use net/bridge (Settings, Components)"
			}
		}
		return err
	}
	st := res.Msg.GetStatus()
	if st == nil {
		st = &networkv1.MeshStatus{}
	}
	st.Message = nodes.Clean(st.Message, 300)
	if st.Generation >= 1<<62 {
		st.Generation = 0 // no time gets there: made up, so that nothing this server says would count as newer
	}
	if st.Generation == 0 {
		m.sent, m.names = nil, nil // it lost what it was told
	}
	m.nets = m.nets[:0:0]
	for _, n := range st.HostNetworks[:min(len(st.HostNetworks), 256)] {
		if p, err := netip.ParsePrefix(n); err == nil && p.Bits() > 0 {
			m.nets = append(m.nets, p.Masked())
		}
	}
	now := s.o.Now()
	m.status, m.at, m.err, m.twin, m.old = st, now, "", "", false
	k := st.PublicKey
	if k == "" { // not told to take part yet
		return nil
	}
	if k != s.in.Keys[m.id] {
		if b, err := kconnect.ParseKey(k); err != nil || base64.StdEncoding.EncodeToString(b) != k || !slices.ContainsFunc(b, func(x byte) bool { return x != 0 }) { // one spelling per key, or two could be one
			m.err = "It sent a key that is none. Restart its agent: sudo systemctl restart kild-agent"
			return nil
		}
		for id, other := range s.in.Keys {
			if other == k && s.live[id] != nil {
				m.twin = id
				if s.in.Keys[m.id] != "" && !s.steady(m, now) {
					delete(s.in.Keys, m.id)
					m.told = now
				}
				return nil
			}
		}
	}
	port := st.ListenPort
	if port == 0 || port >= 1<<16 {
		port = cmp.Or(m.port, uint32(setListenPort.Get(s.cfg, config.Instance))) //nolint:gosec // a port
	}
	if k == s.in.Keys[m.id] && port == m.port && st.Ipv6Forwarding == m.v6 || m.port != 0 && s.steady(m, now) { // port 0: its first word
		return nil
	}
	s.in.Keys[m.id], m.port, m.v6, m.told = k, port, st.Ipv6Forwarding, now
	return nil
}

// ---- paths ----

func (s *Service) sight(from, to string) sight {
	m := s.live[from]
	now := s.o.Now()
	if m == nil || !m.Connected || m.status == nil || m.status.Problem != 0 || m.err != "" || m.refused != "" || now.Sub(m.at) > s.dur(setDeadAfter)/2 || overlaps(m.nets, s.in.Nodes) {
		return sight{}
	}
	out := sight{known: true}
	for _, p := range m.status.Peers {
		if p.NodeId == to {
			out.arriving, out.rtt = p.Arriving, time.Duration(p.RttMicros)*time.Microsecond
			out.carried, out.narrow = p.Carried, p.Narrow
			if p.SilentMs >= 0 {
				out.heard, out.silent = true, time.Duration(p.SilentMs)*time.Millisecond+now.Sub(m.at)
			}
		}
	}
	return out
}

func (s *Service) eachPair(f func(pair)) {
	ids := slices.Sorted(maps.Keys(s.live))
	for i, a := range ids {
		for _, b := range ids[i+1:] {
			f(pairOf(a, b))
		}
	}
}

// judge decides anew which nodes talk through the server.
func (s *Service) judge() {
	s.mu.Lock()
	defer s.mu.Unlock()
	mode, dead := setRelay.Get(s.cfg, config.Instance), s.dur(setDeadAfter)
	s.eachPair(func(p pair) {
		x := s.pathOf(p)
		if p.a == nodes.ServerID {
			return
		}
		a, b := s.sight(p.a, p.b), s.sight(p.b, p.a)
		if !a.known || !b.known {
			x.relay = x.settled // one end may not hear of a change now
			return
		}
		x.relay = relayed(mode, s.in.Relay[p.String()], x.relay, a, b, dead)
	})
}

// settle notes what both ends were told, and puts back what only one was: then
// packets would go one way and be refused the other. false: tell them again.
func (s *Service) settle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	open := false
	s.eachPair(func(p pair) { x := s.pathOf(p); open = open || x.relay != x.settled })
	if !open {
		return true
	}
	ok := true
	w := s.world()
	current := map[string]bool{}
	for id, m := range s.live {
		current[id] = sameWay(m.sent, w.plan(id))
	}
	s.eachPair(func(p pair) {
		x := s.pathOf(p)
		if x.relay == x.settled {
			return
		}
		if current[p.a] && current[p.b] {
			x.settled = x.relay
		} else {
			x.relay, ok = x.settled, false
		}
	})
	return ok
}

// keep saves what a restarted server has to know.
func (s *Service) keep(ctx context.Context) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.mu.Lock()
	direct := map[string]bool{}
	for p, x := range s.paths {
		if p.a != nodes.ServerID && !x.settled {
			direct[p.String()] = true
		}
	}
	keys := maps.Clone(s.in.Keys)
	same := maps.Equal(direct, s.in.Direct) && maps.Equal(keys, s.saved)
	s.in.Direct = direct
	s.mu.Unlock()
	if same {
		return nil
	}
	if err := s.saveInstall(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	s.saved = keys
	s.mu.Unlock()
	return nil
}

// stop takes the network down where it was up: with one machine left, or when
// it is turned off. A machine that is away hears it when it is back.
func (s *Service) stop(ctx context.Context) error {
	s.mu.Lock()
	s.ready = false
	open, was := s.serves != 0, len(s.in.On)
	for id := range s.in.On {
		if s.live[id] == nil {
			delete(s.in.On, id)
		}
	}
	s.mu.Unlock()
	if open {
		s.serve()
	}
	if was == 0 {
		return nil
	}
	s.each(ctx, func(ctx context.Context, m *machine) error {
		s.mu.Lock()
		on := s.in.On[m.id]
		s.mu.Unlock()
		if !on {
			return nil
		}
		if err := s.ask(ctx, m, nil); err != nil { // what it holds, so that this is newer
			return err
		}
		if err := m.take(ctx); err != nil {
			return err
		}
		defer func() { <-m.turn }()
		cl, err := s.client(ctx, m.id)
		if err != nil {
			return err
		}
		s.mu.Lock()
		m.gen = max(m.gen, m.status.Generation, uint64(s.o.Now().UnixMilli())-1) + 1 //nolint:gosec // after 1970
		gen := m.gen
		m.sent, m.names = nil, nil
		s.mu.Unlock()
		res, err := cl.SetMesh(ctx, connect.NewRequest(&networkv1.SetMeshRequest{Generation: gen}))
		if err == nil && res.Msg.GetStatus().GetGeneration() == gen {
			s.mu.Lock()
			delete(s.in.On, m.id)
			m.status = nil
			s.mu.Unlock()
		}
		return err
	})
	s.mu.Lock()
	same := len(s.in.On) == was
	s.mu.Unlock()
	if same { // one that is away, asked again next time
		return nil
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return s.saveInstall(ctx)
}
