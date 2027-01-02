// Package nodes adds machines to this Kild (D350, docs/33-p4-build.md). A
// machine joins with a single-use token, gets a certificate from the
// installation's own authority, and keeps a few connections open to the server;
// the server calls the machine's agent back through them, so the machine needs
// no open port and no address of its own.
//
// What a node may ask of the server is little: join, renew, open a tunnel, have
// WireGuard's packets carried, and what Handle was given. Who it is comes from its
// certificate, never from what it says.
package nodes

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/big"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oxums/kild/core/audit"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/flags"
	"github.com/oxums/kild/core/nodematch"
	"github.com/oxums/kild/core/nodes/link"
	"github.com/oxums/kild/core/router/gate"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/tailscale"
)

// Flag switches adding nodes. Nodes that joined stay connected while it is off.
var Flag = flags.Define("nodes", true, flags.Beta, "Nodes",
	"Add more machines to this Kild and run services, databases, sandboxes, coding tasks and dev boxes on them.")

const (
	// IDPrefix starts every node id.
	IDPrefix = "nd"
	// ServerID names the server's own machine in lists and paths. It never joined, so it has no record.
	ServerID = "server"

	kindNode      = "node"
	kindJoin      = "node.join"
	kindRemoved   = "node.removed" // a removed node's id, so its agent is told to stop asking
	kindAuthority = "node.authority"
)

// Node states, in the order they win.
const (
	StateJoining     = "joining"
	StateUnreachable = "unreachable"
	StateDraining    = "draining"
	StateDrained     = "drained"
	StateCordoned    = "cordoned"
	StateNeedsUpdate = "needs_update"
	StateNotReady    = "not_ready"
	StateReady       = "ready"
)

// Facts is what a machine said about itself, cleaned for display.
type Facts struct {
	Hostname  string   `json:"hostname,omitempty"`
	Version   string   `json:"version,omitempty" doc:"The Kild version it runs."`
	OS        string   `json:"os,omitempty" example:"Debian GNU/Linux 13 (trixie)"`
	Arch      string   `json:"arch,omitempty" example:"arm64"`
	Kernel    string   `json:"kernel,omitempty"`
	Machine   string   `json:"-"`
	Addresses []string `json:"addresses,omitempty" doc:"The machine's own addresses."`
}

// record is a node as saved.
type record struct {
	Name        string    `json:"name"`
	Facts       Facts     `json:"facts"`
	Machine     string    `json:"machine,omitempty"` // salted hash of its machine id: a hint only
	Address     string    `json:"address,omitempty"` // where its connection last came from
	HTTPS       bool      `json:"https,omitempty"`   // it connects over HTTP, so Address is what a proxy says
	At          string    `json:"at,omitempty"`      // this server's address where it came in, not over HTTP
	Direct      string    `json:"direct,omitempty"`  // this server's address that somebody named for it, for TCP
	Serial      string    `json:"serial"`            // hex; the newest certificate a tunnel was opened with
	Issued      string    `json:"issued,omitempty"`  // hex; the newest one made for it
	Proven      bool      `json:"proven,omitempty"`  // Issued went to the machine that was connected then, so whoever shows it is no copy
	Refused     []string  `json:"refused,omitempty"` // boot ids of copies that were turned away
	Expires     time.Time `json:"expires"`           // that certificate's end
	JoinedAt    time.Time `json:"joinedAt"`
	SetUp       time.Time `json:"setUp,omitzero"`       // the JoinedAt its first setup was for (FirstSetup)
	Key         string    `json:"key,omitempty"`        // hash of the public key it joined with
	Took        bool      `json:"took,omitempty"`       // it joined in the place of a node that had been in use
	ConnectedAt time.Time `json:"connectedAt,omitzero"` // its first tunnel; zero: half joined
	LastSeen    time.Time `json:"lastSeen,omitzero"`
	Cordoned    bool      `json:"cordoned,omitempty"`
	Drain       *drain    `json:"drain,omitempty"`
	Tailscale   bool      `json:"tailscale,omitempty"`       // it connects over Tailscale (D463), unless HTTPS says otherwise
	Region      string    `json:"region,omitempty"`          // placement (D356)
	Public      bool      `json:"public,omitempty"`          // it runs a router and serves public traffic
	PublicAddrs []string  `json:"publicAddresses,omitempty"` // where visitors reach it; empty: where its connection comes from
	Carries     *bool     `json:"carriesPorts,omitempty"`    // it may carry ports of services that run elsewhere (D436); nil: unless it only builds
	PortName    string    `json:"portName,omitempty"`        // the name people connect to those ports by
	Role        string    `json:"role,omitempty"`            // what it is for (D413); empty: RoleServices
	Labels      []string  `json:"labels,omitempty"`          // what an admin calls it by (D514)
	Swap        string    `json:"swap,omitempty"`            // who manages its swap (D408); empty: memory.swap.manage
}

type drain struct {
	StartedAt   time.Time `json:"startedAt"`
	By          string    `json:"by,omitempty"`
	WasCordoned bool      `json:"wasCordoned,omitempty"` // what cancelling goes back to
	Done        bool      `json:"done,omitempty"`
}

// carries reports whether ports of services that run elsewhere may go through it.
func (r *record) carries() bool {
	if r.Carries != nil {
		return *r.Carries
	}
	return r.role() != RoleBuilds
}

func (r *record) serial() *big.Int { return number(r.Serial) }

// floor is what the next certificate's number has to be above, so that none
// that was made before, used or not, counts as newer.
func (r *record) floor() *big.Int {
	if used, made := r.serial(), number(r.Issued); used.Cmp(made) < 0 {
		return made
	} else {
		return used
	}
}

func number(hex string) *big.Int {
	n, ok := new(big.Int).SetString(hex, 16)
	if !ok {
		return new(big.Int)
	}
	return n
}

// member is a node in memory: its record and its live side.
type member struct {
	id  string
	rec record

	admit sync.Mutex // one tunnel is let in at a time, so two copies of a machine cannot race
	turn  sync.Mutex // it is told one way at a time, so the last one somebody picked is the one it keeps

	// All below is guarded by Service.mu.
	conns     []*tunnel
	retiring  []*tunnel // replaced ones that wait for their last call to end
	boot      string
	lastSeen  time.Time
	usage     *Usage
	meter     *nodematch.Meter // its last reports, for comparing machines (D514); nil until it connects
	builds    *building        // whether it can build (D413); nil: it never said
	skew      time.Duration
	twin      string    // the warning about another machine with this one's certificate
	twinAt    time.Time // when that one last tried
	rotate    bool      // the connected machine is asked to renew, which ends the certificate the copy has
	checks    []Check
	checkedAt time.Time
	checking  bool
	checkRun  int    // the connection whose checks repeat (keepChecking)
	problem   string // why the last check did not finish
	updating  time.Time
	updateErr string
	announced string // the state last published
	stepping  bool   // a look at its drain is under way
	held      map[*held]struct{}
	blocked   *Blocked      // it said that TCP does not get through (way.go)
	wish      *wish         // and what somebody picked for it since
	stays     string        // that came to nothing, and why
	breaks    *Blocked      // what it last said when TCP let it through and then cut it off
	carrier   *link.Carrier // carries WireGuard's packets (D427); nil until the node asks for it
	socket    uint16        // the node's end of that, on its loopback
}

// cut takes everything that is open with m, for the caller to end. Callers hold Service.mu.
func (m *member) cut() []func() {
	var all []func()
	for _, t := range append(m.conns, m.retiring...) {
		all = append(all, t.close)
	}
	for h := range m.held {
		all = append(all, h.end)
	}
	if m.carrier != nil {
		all = append(all, m.carrier.Close)
	}
	m.conns, m.retiring, m.held, m.carrier, m.socket = nil, nil, nil, nil, 0
	return all
}

// Usage is a machine's size and load.
type Usage struct {
	CPUCores        float64 `json:"cpuCores"`
	Load            float64 `json:"load" doc:"One minute load average."`
	MemoryTotal     uint64  `json:"memoryTotal"`
	MemoryAvailable uint64  `json:"memoryAvailable"`
	SwapTotal       uint64  `json:"swapTotal" doc:"0: no swap, or an older version of Kild that does not say."`
	SwapFree        uint64  `json:"swapFree"`
	DiskTotal       uint64  `json:"diskTotal"`
	DiskFree        uint64  `json:"diskFree"`
}

// Work is something that runs on a node.
type Work struct {
	Kind      string `json:"kind" example:"sandbox"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	ProjectID string `json:"projectId,omitempty"`
	EnvID     string `json:"environmentId,omitempty" doc:"Where a service or a volume is, or what a build is for."`
	// ResourceID: a build's id is its deployment, which is shown on the service.
	ResourceID string `json:"resourceId,omitempty" doc:"The service an image is built for. Missing for a function, a dev box and a template."`
	State      string `json:"state"`
	Running    bool   `json:"running" doc:"It uses the machine: false for something paused."`
	InUse      bool   `json:"inUse" doc:"Someone or something is using it now, so draining waits for it."`
}

// Workloads is what the packages that place work on nodes tell this one.
type Workloads interface {
	// On lists what is on each node, by node id.
	On(ctx context.Context) (map[string][]Work, error)
	// Clear stops what runs on the node: work that can be saved is paused, the
	// rest is deleted. Work in use is left alone unless force is set. It returns
	// what it did, one line each.
	Clear(ctx context.Context, node string, force bool) ([]string, error)
	// Arriving is why the node cannot be emptied yet: something is on its way to it that can go
	// nowhere else. It is asked before anything is changed.
	Arriving(ctx context.Context, node string) error
	// Delete deletes everything on a reachable node.
	Delete(ctx context.Context, node string) error
	// Lost marks everything on the node as lost: the machine was removed while
	// nobody could reach it, so it may well still run there.
	Lost(ctx context.Context, node string) error
}

// Options make a Service.
type Options struct {
	Store   store.Store
	Config  *config.Resolver
	Logger  *slog.Logger
	Version string
	Publish func(domain.Event) // the live bus; nil: nobody listens
	// Host is the instance's own host name or address, for the command a node dials with.
	Host func(context.Context) string
	// Inspect looks at what a node has installed and makes it ready for work.
	Inspect func(ctx context.Context, node string, fresh bool) ([]Check, error)
	// Proxied reports whether the instance's own address leads to a tunnel, or to
	// Cloudflare, which pass web requests on and no other port.
	Proxied func(context.Context) bool
	// Public is the address the dashboard opens with elsewhere, "https://kild.example.com",
	// when it is one other machines can trust; "" otherwise. The context may hold a request.
	Public func(context.Context) string
	// Own are the server's own IP addresses.
	Own func() []string
	// Machine is the salted hash of the server's own machine, "" when unknown.
	Machine func(rootHash string) string
	// PortOwner names the program on a taken port, "" when unknown.
	PortOwner func(port string) string
	// Tailscale asks the server's own Tailscale; nil: it has none. Its settings may be missing.
	Tailscale func(context.Context) (*tailscale.Status, *tailscale.Prefs, error)
	// TailscaleAPI is Kild's access to Tailscale's API; nil, also what it returns: it has none.
	TailscaleAPI func() *tailscale.API
	// Notify tells the instance's admins; nil: nobody is told.
	Notify func(ctx context.Context, title, body string, bad bool)
	Now    func() time.Time // nil: time.Now
	Outer  *tls.Config      // for looking at Public; nil: this machine's own authorities
}

// Service keeps the nodes.
type Service struct {
	o     Options
	st    store.Store
	cfg   *config.Resolver
	log   *slog.Logger
	fails *gate.Limiter

	work  Workloads // set by SetWorkloads before Start
	extra map[string]http.Handler
	https *handed // the WebSockets that come to the dashboard's address

	wmu   sync.Mutex // one change to the records at a time
	lisMu sync.Mutex // one change to the listener at a time; taken before wmu

	tailnetMu sync.Mutex // Tailscale is asked by one at a time; taken before mu

	mu        sync.Mutex
	started   time.Time
	authority *authority
	members   map[string]*member
	loaded    bool
	none      bool // the list was read, and is empty: known also when the rest could not be loaded
	loadErr   error
	tokens    int         // open join tokens, as last counted: they keep the listener open
	tokensEnd time.Time   // when the last of them expires
	lis       []*listener // the open node port: at one address, or at each of this server's on its tailnet
	lisErr    string
	lisPart   string              // why an address beside the first one is shut, as it was logged; under lisMu
	webLis    *listener           // on https
	fronts    map[string]*front   // by the dashboard's address, of which there can be more than one
	asking    map[string]*Blocked // machines with a join command whose TCP is blocked, by token
	keys      map[string]*signKey // Tailscale keys of join commands that were not revoked yet, by token
	keep      time.Duration       // the longest time Readings was asked for
	moving    int                 // nodes that go over to TCP now: the port has to be open
	tailnet   tailnet             // what Tailscale on this server said last (tailnet.go)
	tailnetAt time.Time           // when that was
	drainsAt  time.Time           // when drains were last looked at
	ctx       context.Context     // ends with Start's
}

// New makes a Service. Start loads the nodes and opens the listener if there is a reason to.
func New(o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Publish == nil {
		o.Publish = func(domain.Event) {}
	}
	if o.Host == nil {
		o.Host = func(context.Context) string { return "" }
	}
	if o.Proxied == nil {
		o.Proxied = func(context.Context) bool { return false }
	}
	if o.Public == nil {
		o.Public = func(context.Context) string { return "" }
	}
	if o.Own == nil {
		o.Own = func() []string { return nil }
	}
	if o.Machine == nil {
		o.Machine = func(string) string { return "" }
	}
	if o.PortOwner == nil {
		o.PortOwner = func(string) string { return "" }
	}
	if o.Tailscale == nil {
		o.Tailscale = func(context.Context) (*tailscale.Status, *tailscale.Prefs, error) {
			return nil, nil, tailscale.Missing("tailscale", nil)
		}
	}
	if o.TailscaleAPI == nil {
		o.TailscaleAPI = func() *tailscale.API { return nil }
	}
	if o.Notify == nil {
		o.Notify = func(context.Context, string, string, bool) {}
	}
	return &Service{o: o, st: o.Store, cfg: o.Config, log: o.Logger, fails: gate.NewLimiter(100_000), members: map[string]*member{}, asking: map[string]*Blocked{}, keys: map[string]*signKey{}, fronts: map[string]*front{}, ctx: context.Background(),
		extra: map[string]http.Handler{}, https: &handed{conns: make(chan net.Conn), done: make(chan struct{})}}
}

// SetWorkloads says who places work on nodes. Call it before Start.
func (s *Service) SetWorkloads(w Workloads) { s.work = w }

func (s *Service) now() time.Time { return s.o.Now() }

func dur(cfg *config.Resolver, d config.DurationSetting) time.Duration {
	return d.Get(cfg, config.Instance)
}

// Problem is an error with an HTTP status and a fix.
type Problem struct {
	Status              int
	Code, Title, Detail string
}

func (p *Problem) Error() string                          { return p.Title + ": " + p.Detail }
func (p *Problem) Problem() (int, string, string, string) { return p.Status, p.Code, p.Title, p.Detail }

func problem(status int, code, title, detail string) *Problem {
	return &Problem{Status: status, Code: code, Title: title, Detail: detail}
}

// Start loads the nodes, opens the listener when there is a reason to, and keeps
// both current until ctx ends.
func (s *Service) Start(ctx context.Context) error {
	if err := s.load(ctx); err != nil {
		s.mu.Lock()
		s.loadErr = err
		s.mu.Unlock()
		return fmt.Errorf("load the nodes: %w", err)
	}
	web := &listener{ln: s.https}
	web.srv = s.serve(web.ln, true, func(err error) {
		s.log.Error("nodes cannot connect over HTTP any more until kild restarts", "err", err)
	})
	s.mu.Lock()
	s.ctx, s.started, s.webLis = ctx, s.now(), web
	s.mu.Unlock()
	s.syncListener(ctx)
	go s.loop(ctx)
	return nil
}

func (s *Service) load(ctx context.Context) error {
	members := map[string]*member{}
	for after := ""; ; {
		l, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: kindNode}, store.Page{After: after, Limit: 500})
		if err != nil {
			return err
		}
		for _, r := range l.Items {
			m := &member{id: r.ID}
			if err := json.Unmarshal(r.Data, &m.rec); err != nil {
				return fmt.Errorf("node %s: %w", r.ID, err)
			}
			m.rec.Facts.Machine, m.lastSeen = m.rec.Machine, m.rec.LastSeen
			members[r.ID] = m
		}
		if after = l.Next; after == "" {
			break
		}
	}
	s.mu.Lock()
	s.none = len(members) == 0
	s.mu.Unlock()
	a, err := loadAuthority(ctx, s.st)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.authority, s.members, s.loaded = a, members, true
	s.mu.Unlock()
	return s.countTokens(ctx)
}

// loop keeps the listener, the saved last-seen times and the announced states
// current. The tick only compares values in memory.
func (s *Service) loop(ctx context.Context) {
	const tick = time.Second
	t := time.NewTicker(tick)
	defer t.Stop()
	lastPrune := s.now()
	for {
		select {
		case <-ctx.Done():
			s.closeAll()
			return
		case <-t.C:
		}
		s.mu.Lock()
		tails := s.uses(link.ViaTailscale)
		s.mu.Unlock()
		if tails || s.tailnetOnly() { // they hear of a new address of this server, and the port moves there
			s.watchTailnet(ctx)
		}
		s.syncListener(ctx)
		s.endKeys(ctx)
		s.saveSeen(ctx)
		s.announce(ctx)
		s.watchDrains(ctx)
		if n := s.now(); n.Sub(lastPrune) > time.Hour {
			lastPrune = n
			if err := s.pruneTokens(ctx); err != nil && ctx.Err() == nil {
				s.log.Warn("removing old join tokens", "err", err)
			}
		}
	}
}

func (s *Service) closeAll() {
	s.mu.Lock()
	open, web := s.lis, s.webLis
	s.lis = nil
	var ends []func()
	for _, m := range s.members {
		ends = append(ends, m.cut()...)
	}
	s.mu.Unlock()
	for _, l := range open {
		l.close()
	}
	web.close()
	for _, end := range ends {
		end()
	}
}

// saveSeen writes last-seen times, at most once per write interval and node.
func (s *Service) saveSeen(ctx context.Context) {
	every := dur(s.cfg, link.SetLastSeenWrite)
	s.mu.Lock()
	var due []string
	for id, m := range s.members {
		if m.lastSeen.Sub(m.rec.LastSeen) >= every {
			due = append(due, id)
		}
	}
	s.mu.Unlock()
	for _, id := range due {
		if err := s.update(ctx, id, func(*record) error { return nil }); err != nil && ctx.Err() == nil && !errors.Is(err, errNoNode) {
			s.log.Warn("saving when a node was last seen", "node", id, "err", err)
		}
	}
}

var errNoNode = problem(404, "node_not_found", "No such node", "No node has that name or id. List them with: kild nodes list")

// update changes one node's record: read, change, save, then publish, with one
// change at a time. The last-seen time is saved along.
func (s *Service) update(ctx context.Context, id string, change func(*record) error) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return s.updateLocked(ctx, id, change)
}

func (s *Service) updateLocked(ctx context.Context, id string, change func(*record) error) error {
	s.mu.Lock()
	m := s.members[id]
	if m == nil {
		s.mu.Unlock()
		return errNoNode
	}
	rec := m.rec
	if m.lastSeen.After(rec.LastSeen) {
		rec.LastSeen = m.lastSeen
	}
	if rec.Drain != nil {
		d := *rec.Drain
		rec.Drain = &d
	}
	s.mu.Unlock()
	if err := change(&rec); err != nil {
		return err
	}
	if err := putNode(ctx, s.st, id, &rec); err != nil {
		return err
	}
	s.mu.Lock()
	m.rec = rec
	s.mu.Unlock()
	return nil
}

func putNode(ctx context.Context, ops store.Ops, id string, rec *record) error {
	rec.Machine = rec.Facts.Machine
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return ops.PutRecord(ctx, &store.Record{Kind: kindNode, ID: id, Scope: "instance", Data: data})
}

// changed tells open pages to read the nodes again.
func (s *Service) changed(id string) {
	s.o.Publish(domain.Event{Topic: domain.TopicNodes, Kind: "node.changed", SubjectID: id, Time: s.now().UTC()})
}

func (s *Service) audit(ctx context.Context, action, id, name string, meta any) {
	if err := audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: action, TargetKind: "node", TargetID: id, TargetName: name, Meta: meta}); err != nil {
		s.log.Warn("writing the audit log", "action", action, "node", id, "err", err)
	}
}

// notLoaded is why nothing is known about nodes. An empty list then means
// nothing: no node may be taken for removed. Callers hold mu.
func (s *Service) notLoaded() error {
	if s.loadErr == nil {
		return nil
	}
	return problem(503, "nodes_not_loaded", "The nodes could not be read",
		"Kild could not read its list of nodes when it started: "+s.loadErr.Error()+". What runs on them keeps running. Fix that, then restart Kild (sudo systemctl restart kild)")
}

// Loaded is nil when it is known which nodes there are, else why not.
func (s *Service) Loaded() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notLoaded()
}

// find resolves a name or an id.
func (s *Service) find(ref string) (*member, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.notLoaded(); err != nil {
		return nil, err
	}
	if m := s.members[ref]; m != nil {
		return m, nil
	}
	for _, m := range s.members {
		if m.rec.Name == ref {
			return m, nil
		}
	}
	return nil, errNoNode
}

// Exists reports whether any machine joined: with none, every page looks as it did before nodes.
func (s *Service) Exists() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.members) > 0
}

// Away reports whether a node of this Kild has no connection now. Most are back in a moment.
func (s *Service) Away(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.members[id]
	return m != nil && !s.connected(m)
}

// Has reports whether a node is part of this Kild, reachable or not. Until the
// nodes are loaded it says yes: what is on them must not be taken for lost.
func (s *Service) Has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.members[id] != nil || !s.loaded
}

// Reach is nil while a node is connected, and otherwise says since when it is not.
func (s *Service) Reach(id string) error {
	s.mu.Lock()
	m := s.members[id]
	up := m != nil && s.connected(m)
	s.mu.Unlock()
	if up {
		return nil
	}
	return s.asProblem(s.unreachable(id))
}

// MayWake says whether something saved on a node may run again there: not
// while the node is being emptied. A node closed for new work still wakes what it has.
func (s *Service) MayWake(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.members[id]; m != nil && m.rec.Drain != nil {
		return problem(409, "node_draining", "Its node is being emptied",
			fmt.Sprintf("node %s is drained for maintenance, so nothing starts on it. Its saved memory and files are kept there. Once an admin allows new work again (kild nodes uncordon %s) it can start", m.rec.Name, m.rec.Name))
	}
	return nil
}

// Expiring is when the authority behind every node's certificate ends, once
// that is less than cluster.root.warn_before away.
func (s *Service) Expiring() (at time.Time, soon bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.authority == nil || len(s.members) == 0 {
		return time.Time{}, false
	}
	at = s.authority.root.NotAfter
	return at, at.Sub(s.now()) < dur(s.cfg, link.SetRootWarn)
}

// Name is a node's name, its id when it is gone.
func (s *Service) Name(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.members[id]; m != nil {
		return m.rec.Name
	}
	return id
}

// Arch is a node's architecture (GOARCH), "" when it is gone or never said.
func (s *Service) Arch(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.members[id]; m != nil {
		return m.rec.Facts.Arch
	}
	return ""
}

var (
	nameRE   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)
	noNameRE = regexp.MustCompile(`[^a-z0-9]+`)
)

func checkName(name string) error {
	if !nameRE.MatchString(name) || name == ServerID || name == "mesh" || name == "emulation" || strings.HasPrefix(name, IDPrefix+"_") {
		return problem(422, "invalid", "Name not valid",
			fmt.Sprintf("%q cannot name a node. Use 1 to 40 lowercase letters, digits and dashes, starting and ending with a letter or digit, and not %q, \"mesh\" or \"emulation\"", name, ServerID))
	}
	if name == "any" || name == "all" || strings.Trim(name, "0123456789") == "" { // places of replicas, and their names: any, all.api.internal, 2.api.internal
		return problem(422, "invalid", "Name not valid",
			fmt.Sprintf("%q cannot name a node, because it means something else where the replicas of a service are named: any is every node, and all.api.internal and 2.api.internal are addresses on the private network. Use node-%s, for example", name, name))
	}
	return nil
}

// nameTaken reports whether another node has the name. Callers hold wmu.
func (s *Service) nameTaken(name, except string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, m := range s.members {
		if id != except && m.rec.Name == name {
			return true
		}
	}
	return false
}

// freeName makes a valid, unused name from what the machine calls itself.
func (s *Service) freeName(host string) string {
	base := strings.Trim(noNameRE.ReplaceAllString(strings.ToLower(strings.SplitN(host, ".", 2)[0]), "-"), "-")
	base = strings.Trim(base[:min(len(base), 34)], "-")
	if checkName(base) != nil {
		base = "node"
	}
	for i, name := 2, base; ; i, name = i+1, fmt.Sprintf("%s-%d", base, i) {
		if !s.nameTaken(name, "") {
			return name
		}
	}
}

// Rename changes a node's name. Its id, and so everything on it, stays.
func (s *Service) Rename(ctx context.Context, ref, name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	m, err := s.find(ref)
	if err != nil {
		return err
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if s.nameTaken(name, m.id) {
		return problem(409, "conflict", "Name taken", fmt.Sprintf("another node is already called %s. Pick another name, or rename that one first", name))
	}
	old := ""
	if err := s.updateLocked(ctx, m.id, func(r *record) error { old, r.Name = r.Name, name; return nil }); err != nil {
		return err
	}
	s.audit(ctx, "node.rename", m.id, name, map[string]string{"from": old, "to": name})
	s.changed(m.id)
	return nil
}

// Cordon stops new work on a node, or allows it again. What runs there stays.
func (s *Service) Cordon(ctx context.Context, ref string, on bool) error {
	m, err := s.find(ref)
	if err != nil {
		return err
	}
	err = s.update(ctx, m.id, func(r *record) error {
		r.Cordoned = on
		if !on {
			r.Drain = nil
		}
		return nil
	})
	if err != nil {
		return err
	}
	action := "node.uncordon"
	if on {
		action = "node.cordon"
	}
	s.audit(ctx, action, m.id, s.Name(m.id), nil)
	s.changed(m.id)
	return nil
}

// Clean makes a string a machine sent safe to show: printable, short, one line.
func Clean(s string, n int) string { return link.Clean(s, n) }

// ids lists the nodes, oldest first (ids sort by time).
func (s *Service) ids() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.members))
}
