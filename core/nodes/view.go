package nodes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/oxums/kild/core/buildhost"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/nodematch"
	"github.com/oxums/kild/core/nodes/link"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/update"
)

// Check is one thing a machine needs.
type Check struct {
	Step    string `json:"step" enum:"containerd,network,sandboxes,system,builds" doc:"Which part of being ready it belongs to."`
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	Detail  string `json:"detail,omitempty"`
	Fix     string `json:"fix,omitempty" doc:"What is wrong and how to fix it, when not ok."`
	Command string `json:"command,omitempty" doc:"The command for that machine."`
}

// Step is one line of the checklist a joining machine works through.
type Step struct {
	ID    string `json:"id" enum:"command,certificate,connected,containerd,network,builds,ready"`
	Title string `json:"title"`
	State string `json:"state" enum:"waiting,running,done,failed"`
}

// Drain is a drain as shown.
type Drain struct {
	StartedAt time.Time `json:"startedAt"`
	By        string    `json:"by,omitempty"`
	AsksAt    time.Time `json:"asksAt" doc:"When it stops waiting for work in use and asks."`
	Asks      bool      `json:"asks" doc:"It waited long enough: finish it with force, or cancel."`
	Done      bool      `json:"done"`
}

// Node is a machine.
type Node struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Server bool     `json:"server" doc:"The server's own machine: always there, never joined."`
	State  string   `json:"state" enum:"joining,unreachable,draining,drained,cordoned,needs_update,not_ready,ready"`
	Detail string   `json:"detail,omitempty" doc:"The state in words, with the fix when there is one."`
	Usable bool     `json:"usable" doc:"New work may be placed here."`
	Role   string   `json:"role" enum:"services_and_builds,services,builds,none" doc:"What the machine is for: running services, building images, or both. A machine that builds sees the source and the build secrets of what it builds. none: nothing new, only for the server itself, with placement.use_server and build.nodes.use_server off."`
	Builds *Check   `json:"builds,omitempty" doc:"Whether images can be built there, if it is for that."`
	Region string   `json:"region,omitempty" doc:"Which region it counts for when a service picks regions."`
	Labels []string `json:"labels,omitempty" nullable:"false" doc:"What an admin calls it by, such as ssd. Needs can ask for them (required and prefers)."`
	Public bool     `json:"public" doc:"It accepts public traffic: a router runs on it, and the domains' DNS records can point to it."`
	// What an admin set, empty: found by itself.
	PublicAddresses []string `json:"publicAddresses,omitempty" doc:"Where visitors reach it, when that is not where its connection comes from."`
	CarriesPorts    bool     `json:"carriesPorts" doc:"TCP and UDP ports of services that run on other machines may open here (D436). It gets the traffic of those ports, and no website, certificate or key. On unless the machine only builds."`
	PortName        string   `json:"portName,omitempty" doc:"The name people connect to those ports by."`
	Swap            string   `json:"swap,omitempty" enum:"kild,system" doc:"Who manages its swap, as somebody picked. Missing: nobody did, so memory.swap.manage counts."`
	Facts
	Address      string        `json:"address,omitempty" doc:"Where its connection comes from. Over HTTP that is what the proxies in between say, and missing when they say nothing."`
	Via          string        `json:"via,omitempty" enum:"tcp,http,tailscale" doc:"How it connects, as somebody picked. http is slower and works without an open port."`
	Direct       string        `json:"direct,omitempty" doc:"The address of this server that somebody named for it. It tries that first for TCP."`
	Blocked      *Blocked      `json:"blocked,omitempty" doc:"It is away because TCP or Tailscale does not get through, as it says at the dashboard's address."`
	Closed       string        `json:"closed,omitempty" doc:"The server itself takes no node its way now: what is switched off or in the way, and the fix. Connected, it stays until its connection ends."`
	JoinedAt     *time.Time    `json:"joinedAt,omitempty"`
	LastSeen     *time.Time    `json:"lastSeen,omitempty"`
	Certificate  *time.Time    `json:"certificateExpiresAt,omitempty" doc:"Nodes renew it on their own."`
	Cordoned     bool          `json:"cordoned"`
	Drain        *Drain        `json:"drain,omitempty"`
	NeedsUpdate  bool          `json:"needsUpdate"`
	UpdateFailed string        `json:"updateFailed,omitempty"`
	Updating     bool          `json:"updating"`
	Usage        *Usage        `json:"usage,omitempty"`
	Stale        bool          `json:"stale" doc:"The numbers are from its last answer, not from now."`
	Checks       []Check       `json:"checks" nullable:"false"`
	CheckedAt    *time.Time    `json:"checkedAt,omitempty"`
	Checking     bool          `json:"checking"`
	Steps        []Step        `json:"steps" nullable:"false" doc:"The checklist of a machine that is joining."`
	Warnings     []string      `json:"warnings" nullable:"false"`
	Work         []Work        `json:"work" nullable:"false" doc:"What runs there."`
	Ports        []CarriedPort `json:"ports,omitempty" nullable:"false" doc:"Public ports that open here for services, wherever those run."`
}

// CarriedPort is a public port of a service that a machine carries (D436).
type CarriedPort struct {
	Kind          string `json:"kind" enum:"tcp,udp"`
	Port          int    `json:"port" doc:"The public port."`
	ResourceID    string `json:"resourceId"`
	Name          string `json:"name" doc:"The service."`
	ProjectID     string `json:"projectId"`
	EnvironmentID string `json:"environmentId"`
	State         string `json:"state,omitempty" doc:"As at the service (routePorts)."`
}

// away reports whether a node counts as unreachable. Callers hold mu. After a
// server restart every node gets the same time to come back.
func (s *Service) away(m *member) bool {
	if s.connected(m) {
		return false
	}
	seen := m.lastSeen
	if s.started.After(seen) {
		seen = s.started
	}
	return s.now().Sub(seen) >= dur(s.cfg, link.SetHeartbeatTimeout)
}

func (s *Service) connected(m *member) bool {
	for _, t := range m.conns {
		if t.live() {
			return true
		}
	}
	return false
}

func (m *member) missing() *Check {
	for i, c := range m.checks {
		if !c.OK {
			return &m.checks[i]
		}
	}
	return nil
}

// seen is status in words that people see who are no admins: what keeps TCP from
// getting through names addresses. Callers hold mu.
func (s *Service) seen(m *member) (state, why string) {
	state, why = s.status(m)
	if b := s.blockedNow(m); b != nil {
		why = link.Word(b.Via) + " does not get through to it"
	}
	return state, why
}

// status is a node's state and its words. Callers hold mu.
func (s *Service) status(m *member) (state, detail string) {
	name := m.rec.Name
	_, skew := Skew(s.o.Version, m.rec.Facts.Version)
	switch {
	case s.blockedNow(m) != nil && (m.rec.ConnectedAt.IsZero() || s.away(m)):
		b, st, keeps := s.blockedNow(m), StateUnreachable, " What runs on it keeps running."
		if m.rec.ConnectedAt.IsZero() {
			st, keeps = StateJoining, "" // nothing does yet
		}
		if b.Switches {
			return st, link.Word(b.Via) + " does not get through to it. It takes what you picked the next time it asks, within " + dur(s.cfg, link.SetMaxBackoff).String()
		}
		return st, link.Word(b.Via) + " does not get through: " + b.Reason + "." + keeps + " Open the way for " + link.Word(b.Via) + ", or use HTTP instead: kild nodes set " + name + " --via http"
	case m.rec.ConnectedAt.IsZero() && s.closed(&m.rec) != "":
		return StateJoining, upper(s.closed(&m.rec))
	case m.rec.ConnectedAt.IsZero():
		return StateJoining, "It has its certificate and has not connected yet"
	case s.away(m) && s.closed(&m.rec) != "":
		return StateUnreachable, sentence(upper(s.closed(&m.rec))) + " What runs on it keeps running"
	case s.away(m):
		return StateUnreachable, fmt.Sprintf("Unreachable since %s. What runs on it keeps running. Check that the machine is on and online, then on it: sudo journalctl -u kild-agent -n 50", since(m.lastSeen, s.now()))
	case m.rec.Drain != nil && m.rec.Drain.Done:
		return StateDrained, "Nothing runs here, and it gets no new work until you allow it again. What was paused is kept on it"
	case m.rec.Drain != nil:
		return StateDraining, "Moving work away"
	case m.rec.Cordoned:
		return StateCordoned, "No new work. What runs there stays"
	case skew != "":
		return StateNeedsUpdate, skew
	case m.rec.role() == RoleBuilds: // it needs nothing of what services need
		if c := m.buildCheck(); !c.OK {
			return StateNotReady, c.Words()
		}
		return StateReady, ""
	case m.missing() != nil:
		return StateNotReady, m.missing().Name + ": " + m.missing().Fix
	case m.checkedAt.IsZero() && m.problem != "":
		return StateNotReady, m.problem
	case m.checkedAt.IsZero():
		return StateNotReady, "Checking what " + name + " has installed"
	}
	return StateReady, ""
}

// Skew decides whether a node's version may take new work: the server's own, or
// one minor version older, never newer. Development builds count as the same.
func Skew(server, node string) (ok bool, why string) {
	sv, ok1 := update.ParseVersion(server)
	nv, ok2 := update.ParseVersion(node)
	if !ok1 || !ok2 {
		return true, ""
	}
	switch {
	case nv.Compare(sv) > 0:
		return false, fmt.Sprintf("It runs Kild %s, newer than the server's %s. Update the server first: kild update", nv.Raw, sv.Raw)
	case nv.Major != sv.Major || sv.Minor-nv.Minor > 1:
		return false, fmt.Sprintf("It runs Kild %s and the server %s; one minor version older is the most that works. Update the node: kild nodes update <name>. What runs there stays", nv.Raw, sv.Raw)
	}
	return true, ""
}

// view is a node as shown, without its work. Callers hold mu.
func (s *Service) view(m *member) Node {
	r := &m.rec
	state, detail := s.status(m)
	builds := m.buildCheck()
	n := Node{ID: m.id, Name: r.Name, State: state, Detail: detail, Usable: state == StateReady, Role: r.role(), Builds: &builds, Region: r.Region, Labels: r.Labels, Public: r.Public, PublicAddresses: r.PublicAddrs, CarriesPorts: r.carries(), PortName: r.PortName, Swap: r.Swap, Facts: r.Facts, Address: r.Address, Via: r.via(), Direct: r.Direct, Blocked: s.blockedNow(m), Closed: s.closed(r),
		JoinedAt: &r.JoinedAt, Certificate: &r.Expires, Cordoned: r.Cordoned, Usage: m.usage, Stale: !s.connected(m),
		UpdateFailed: m.updateErr, Updating: !m.updating.IsZero() && s.now().Sub(m.updating) < dur(s.cfg, SetUpdateTimeout) && m.updateErr == "",
		Checks: append([]Check{}, m.checks...), Checking: m.checking, Steps: s.steps(m), Warnings: []string{}, Work: []Work{}}
	if ip, err := netip.ParseAddr(r.Address); r.via() != link.ViaTCP && err == nil && ip.IsLoopback() {
		n.Address = "" // a proxy on the server that names nobody, and tailscaled in userspace mode does not either
	}
	joined, expires := r.JoinedAt, r.Expires
	n.JoinedAt, n.Certificate = &joined, &expires
	if seen := m.lastSeen; !seen.IsZero() {
		n.LastSeen = &seen
	}
	if at := m.checkedAt; !at.IsZero() {
		n.CheckedAt = &at
	}
	ok, _ := Skew(s.o.Version, r.Facts.Version)
	n.NeedsUpdate = !ok
	if d := r.Drain; d != nil {
		asks := d.StartedAt.Add(dur(s.cfg, link.SetDrainTimeout))
		n.Drain = &Drain{StartedAt: d.StartedAt, By: d.By, AsksAt: asks, Done: d.Done, Asks: !d.Done && !s.now().Before(asks)}
	}
	if m.twin != "" && s.now().Sub(m.twinAt) < 10*dur(s.cfg, link.SetMaxBackoff) { // a copy's agent asks again at least that often
		n.Warnings = append(n.Warnings, m.twin)
	}
	if !builds.OK && r.role() == RoleBoth && s.connected(m) && m.usage != nil && (m.builds == nil || m.builds.code != buildhost.Checking) {
		n.Warnings = append(n.Warnings, "It is for builds too, and cannot build. "+builds.Words())
	}
	if d := m.skew.Abs(); d > dur(s.cfg, link.SetClockTolerance) {
		n.Warnings = append(n.Warnings, fmt.Sprintf("Its clock is %s off the server's, so its certificate will stop working. On it, run: sudo timedatectl set-ntp true", d.Round(time.Second)))
	}
	if m.updateErr != "" {
		n.Warnings = append(n.Warnings, "Its last update did not finish: "+m.updateErr)
	}
	if m.stays != "" {
		n.Warnings = append(n.Warnings, m.stays)
	}
	if why := s.breaksNow(m); why != "" {
		n.Warnings = append(n.Warnings, why)
	}
	if n.Closed != "" && s.connected(m) {
		n.Warnings = append(n.Warnings, "It cannot come back once its connection ends: "+n.Closed)
	}
	if why := s.nodeSignIn(r); why != "" {
		n.Warnings = append(n.Warnings, why)
	}
	if left := r.Expires.Sub(s.now()); left < 0 && !s.connected(m) {
		n.Warnings = append(n.Warnings, fmt.Sprintf("Its certificate ran out. It renews by itself when it comes back before %s", stamp(r.Expires.Add(dur(s.cfg, link.SetExpiredGrace)))))
	}
	return n
}

// steps is the checklist: each step is done, running, failed or still waiting
// for the one before it.
func (s *Service) steps(m *member) []Step {
	out := []Step{{ID: "command", Title: "Command run", State: "done"}, {ID: "certificate", Title: "Certificate issued", State: "done"}}
	add := func(id, title string, done, failed bool) {
		state := "waiting"
		prev := out[len(out)-1].State
		switch {
		case done:
			state = "done"
		case failed:
			state = "failed"
		case prev == "done":
			state = "running"
		}
		out = append(out, Step{ID: id, Title: title, State: state})
	}
	up, checked := s.connected(m), !m.checkedAt.IsZero()
	add("connected", "Connected", up, s.blockedNow(m) != nil)
	state, _ := s.status(m)
	if m.rec.role() == RoleBuilds {
		c := m.buildCheck()
		wait := m.usage == nil || m.builds != nil && m.builds.code == buildhost.Checking
		add("builds", "Builds images", up && c.OK, up && !c.OK && !wait)
		add("ready", "Ready", state == StateReady, up && state != StateReady && !wait)
		return out
	}
	bad := map[string]bool{}
	for _, c := range m.checks {
		if !c.OK {
			bad[c.Step] = true
		}
	}
	add("containerd", "containerd found", up && checked && !bad["containerd"], up && bad["containerd"])
	add("network", "Network found", up && checked && !bad["network"], up && bad["network"])
	add("ready", "Ready", state == StateReady, up && checked && state != StateReady)
	return out
}

// List is every joined node, oldest first, without asking any of them: a node
// that hangs shows its last answer, marked as old.
func (s *Service) List(ctx context.Context) ([]Node, error) {
	out := []Node{}
	s.mu.Lock()
	err := s.notLoaded()
	s.mu.Unlock()
	ids := s.ids()
	if err != nil || len(ids) == 0 {
		return out, err
	}
	work, err := s.placed(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if m := s.members[id]; m != nil {
			n := s.view(m)
			n.Work = append(n.Work, work[id]...)
			out = append(out, n)
		}
	}
	return out, nil
}

// placed is what is on every node.
func (s *Service) placed(ctx context.Context) (map[string][]Work, error) {
	if s.work == nil {
		return nil, nil
	}
	return s.work.On(ctx)
}

// Get is one node by name or id, with its work.
func (s *Service) Get(ctx context.Context, ref string) (*Node, error) {
	m, err := s.find(ref)
	if err != nil {
		return nil, err
	}
	work, err := s.placed(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.view(m)
	n.Work = append(n.Work, work[m.id]...)
	return &n, nil
}

// Ready is a node that may get new work, with its free memory.
type Ready struct {
	ID, Name, Arch string
	MemoryFree     uint64
}

// Ready lists the nodes that may get new work other than builds.
func (s *Service) Ready() []Ready {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Ready
	for _, m := range s.members {
		if st, _ := s.status(m); st == StateReady && s.connected(m) && m.usage != nil && m.rec.role() != RoleBuilds {
			out = append(out, Ready{ID: m.id, Name: m.rec.Name, Arch: m.rec.Facts.Arch, MemoryFree: m.usage.MemoryAvailable})
		}
	}
	return out
}

// Machine is a node as the network between nodes sees it (core/mesh, D353).
type Machine struct {
	ID, Name   string
	Addresses  []string // those an admin named, and its own, as it says
	Address    string   // where its connection comes from; "" over HTTP, where only proxies say so
	Via        string   // how that is made: link.ViaTCP, link.ViaHTTP or link.ViaTailscale
	Connected  bool
	OnlyBuilds bool
	Carries    bool // ports of services that run elsewhere may go through it (D436)
}

// Machines lists the nodes that have connected at least once; false until they are known.
func (s *Service) Machines() ([]Machine, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Machine, 0, len(s.members))
	for _, m := range s.members {
		if !m.rec.ConnectedAt.IsZero() {
			x := Machine{ID: m.id, Name: m.rec.Name, Addresses: slices.Concat(m.rec.PublicAddrs, m.rec.Facts.Addresses), Via: m.rec.via(), Connected: s.connected(m), OnlyBuilds: m.rec.role() == RoleBuilds, Carries: m.rec.carries()}
			if !m.rec.HTTPS {
				x.Address = m.rec.Address
			}
			out = append(out, x)
		}
	}
	return out, s.loaded
}

// Place is a machine as placement sees it (core/placement, D356).
type Place struct {
	ID, Name, Region, Arch string
	Out                    string // why it takes nothing new, with the fix; "": it does
	OnlyBuilds             bool   // it is no place for anything but builds
	Away                   bool   // nobody can reach it
	Connected, Draining    bool
	Since                  time.Time // when it was last heard of, by this server's clock and never before this server started
	Public                 bool
	Addresses              []string // where visitors reach it
	Interfaces             []string // the addresses it says it has itself
	Carries                bool     // ports of services that run elsewhere may go through it (D436)
	PortName               string   // the name people connect to those by
	MemoryFree             int64    // negative: it never said
	MemoryTotal            int64
	DiskFree               uint64 // 0: it never said
	Labels                 []string
}

// cgnat is the range providers and Tailscale share out behind one address.
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// Public says whether visitors from the internet could reach this address. A
// machine in the server's own network connects from a private one, and that
// must not get into public DNS records by itself; an admin may still name it.
func Public(address string) bool {
	ip, err := netip.ParseAddr(address)
	ip = ip.Unmap()
	return err == nil && ip.IsGlobalUnicast() && !ip.IsPrivate() && !cgnat.Contains(ip)
}

// Places are the machines that joined, oldest first; false until they are known.
func (s *Service) Places() ([]Place, bool) {
	ids := s.ids()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Place, 0, len(ids))
	for _, id := range ids {
		m := s.members[id]
		if m == nil || m.rec.ConnectedAt.IsZero() {
			continue
		}
		r := &m.rec
		p := Place{ID: id, Name: r.Name, Region: r.Region, Arch: r.Facts.Arch, OnlyBuilds: r.role() == RoleBuilds, Away: s.away(m), Connected: s.connected(m), Since: m.lastSeen, Public: r.Public,
			Addresses: slices.Clone(r.PublicAddrs), Interfaces: slices.Clone(r.Facts.Addresses), Carries: r.carries(), PortName: r.PortName, MemoryFree: -1}
		if s.started.After(p.Since) {
			p.Since = s.started
		}
		if st, why := s.seen(m); st != StateReady {
			p.Out, p.Draining = "It is "+stateWord(st), r.Drain != nil
			if why != "" {
				p.Out += ": " + why
			}
		} else if !p.Connected {
			p.Out = "Its connection just ended"
		} else if p.OnlyBuilds {
			p.Out = onlyBuilds
		}
		if len(p.Addresses) == 0 && !r.HTTPS && Public(r.Address) {
			p.Addresses = []string{r.Address}
		}
		if m.usage != nil {
			p.MemoryFree, p.MemoryTotal = int64(m.usage.MemoryAvailable), int64(m.usage.MemoryTotal) //nolint:gosec // UsageOf keeps them below
			p.DiskFree = m.usage.DiskFree
		}
		p.Labels = slices.Clone(r.Labels)
		out = append(out, p)
	}
	return out, s.loaded || s.none
}

// mostKept bounds what somebody can make this keep of each node.
const mostKept = time.Hour

// Readings are what each node has, averaged over window, at most an hour: by its id, and without
// the server's own machine. A window that is longer than any before gets its reports from now on.
func (s *Service) Readings(window time.Duration) map[string]nodematch.Reading {
	stale, speed := dur(s.cfg, nodematch.SetStale), nodematch.Speed(s.cfg)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keep = max(s.keep, min(window, mostKept))
	out := make(map[string]nodematch.Reading, len(s.members))
	for id, m := range s.members {
		out[id] = m.meter.Read(s.now(), window, stale, speed)
	}
	return out
}

// Window is how long reports are kept: the longest time somebody averages over.
func (s *Service) Window() time.Duration {
	w := dur(s.cfg, nodematch.SetWindow)
	s.mu.Lock()
	defer s.mu.Unlock()
	return max(w, s.keep)
}

// regionRE keeps regions usable in a project file, a URL and an environment variable.
var regionRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

// CheckRegion says why a region's name cannot be used.
func CheckRegion(name string) error {
	if name == "" || regionRE.MatchString(name) {
		return nil
	}
	return problem(422, "invalid", "Region not valid", fmt.Sprintf("%q cannot name a region. Use 1 to 40 lowercase letters, digits and dashes, such as eu-west", name))
}

// CheckLabels is a list of labels as it is saved, or what is wrong with it.
func CheckLabels(in []string, cfg *config.Resolver) ([]string, error) {
	out, err := nodematch.Labels(in)
	if err != nil {
		return nil, problem(422, "invalid", "Label not valid", err.Error())
	}
	return out, fewLabels(out, cfg)
}

// ChangeLabels is have with some added and some taken away, or what is wrong with that.
func ChangeLabels(have, add, remove []string, cfg *config.Resolver) ([]string, error) {
	out, err := nodematch.ChangeLabels(have, add, remove)
	if err != nil {
		return nil, problem(422, "invalid", "Label not valid", err.Error())
	}
	if len(out) <= len(have) {
		return out, nil // also where the limit was lowered since
	}
	return out, fewLabels(out, cfg)
}

func fewLabels(out []string, cfg *config.Resolver) error {
	if most := nodematch.SetLabels.Get(cfg, config.Instance); len(out) > most {
		return problem(422, "invalid", "Too many labels", fmt.Sprintf("these are %d labels, and a node can have %d. Take some away, or raise the limit: kild config set nodes.labels.max %d", len(out), most, len(out)))
	}
	return nil
}

// Serving is what an admin says about a machine; nil: as it is.
type Serving struct {
	Region       *string
	Public       *bool
	Addresses    *[]string
	CarriesPorts *bool
	PortName     *string
	Swap         *string   // "kild", "system"; "default": what memory.swap.manage says
	Labels       *[]string // all of them
	AddLabels    *[]string // to those it has at that moment
	RemoveLabels *[]string
}

// hostRE is a name with at least one dot, as DNS has it.
var hostRE = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

// SetServing changes which region a node counts for, whether it serves public
// traffic, whether and by which name it carries ports of services, and who manages its swap.
func (s *Service) SetServing(ctx context.Context, ref string, v Serving) error {
	m, err := s.find(ref)
	if err != nil {
		return err
	}
	if v.Region != nil {
		if err := CheckRegion(*v.Region); err != nil {
			return err
		}
	}
	if v.Addresses != nil {
		for _, a := range *v.Addresses {
			if ip, err := netip.ParseAddr(a); err != nil || !ip.IsGlobalUnicast() {
				return problem(422, "invalid", "Address not valid", fmt.Sprintf("%q is no address visitors could reach. Give the machine's public IPv4 or IPv6 address, such as 203.0.113.7", a))
			}
		}
	}
	if v.PortName != nil {
		name := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(*v.PortName)), ".")
		if name != "" && (len(name) > 253 || !hostRE.MatchString(name)) {
			return problem(422, "invalid", "Name not valid", fmt.Sprintf("%q is no name people could connect to. Give a full DNS name that leads to this machine, such as tcp.example.com, without a port; leave it empty to use the machine's address", *v.PortName))
		}
		v.PortName = &name
	}
	if v.Labels != nil {
		l, err := CheckLabels(*v.Labels, s.cfg)
		if err != nil {
			return err
		}
		v.Labels = &l
	}
	err = s.update(ctx, m.id, func(r *record) error {
		if v.Labels != nil {
			r.Labels = *v.Labels
		}
		if v.AddLabels != nil || v.RemoveLabels != nil {
			var add, remove []string
			if v.AddLabels != nil {
				add = *v.AddLabels
			}
			if v.RemoveLabels != nil {
				remove = *v.RemoveLabels
			}
			l, err := ChangeLabels(r.Labels, add, remove, s.cfg)
			if err != nil {
				return err
			}
			r.Labels = l
		}
		if v.Region != nil {
			r.Region = *v.Region
		}
		if v.CarriesPorts != nil {
			r.Carries = v.CarriesPorts
		}
		if v.PortName != nil {
			r.PortName = *v.PortName
		}
		if v.Public != nil {
			r.Public = *v.Public
		}
		if v.Swap != nil {
			r.Swap = strings.TrimPrefix(*v.Swap, "default")
		}
		if v.Addresses != nil {
			r.PublicAddrs = slices.Clone(*v.Addresses)
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.audit(ctx, "node.serving", m.id, s.Name(m.id), v)
	s.changed(m.id)
	return nil
}

// Option is a machine as people who may create sandboxes see it: no addresses, no sizes.
type Option struct {
	ID     string   `json:"id" doc:"server: the server's own machine."`
	Name   string   `json:"name"`
	Arch   string   `json:"arch,omitempty"`
	Region string   `json:"region,omitempty"`
	Labels []string `json:"labels,omitempty" nullable:"false"`
	Usable bool     `json:"usable" doc:"It takes new work now."`
	Reason string   `json:"reason,omitempty" doc:"Why it takes none."`
	// NoPorts is the exception, so that is what is said.
	NoPorts bool `json:"noPorts,omitempty" doc:"It carries no public ports of services that run elsewhere."`
}

// Names lists the nodes for a picker, oldest first; empty while no machine joined.
func (s *Service) Names() []Option {
	var out []Option
	ids := s.ids()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if m := s.members[id]; m != nil {
			o := Option{ID: m.id, Name: m.rec.Name, Arch: m.rec.Facts.Arch, Region: m.rec.Region, Labels: m.rec.Labels, NoPorts: !m.rec.carries()}
			st, _ := s.status(m)
			if o.Usable = st == StateReady; !o.Usable {
				o.Reason = "It is " + stateWord(st)
			} else if m.rec.role() == RoleBuilds {
				o.Usable, o.Reason = false, onlyBuilds
			}
			out = append(out, o)
		}
	}
	return out
}

// Usable resolves a node someone picked for new work, or says why it cannot take any.
func (s *Service) Usable(ref string) (Ready, error) {
	m, err := s.find(ref)
	if err != nil {
		return Ready{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, why := s.seen(m); st != StateReady {
		return Ready{}, problem(409, "node_not_usable", "This node takes no new work", fmt.Sprintf("node %s is %s. %s. Pick another node, or fix this one on Settings, Nodes", m.rec.Name, stateWord(st), why))
	}
	if m.rec.role() == RoleBuilds {
		return Ready{}, problem(409, "node_not_usable", "This node takes no new work", fmt.Sprintf("node %s only builds images. Pick another node, or let it run services too: kild nodes role %s both", m.rec.Name, m.rec.Name))
	}
	r := Ready{ID: m.id, Name: m.rec.Name, Arch: m.rec.Facts.Arch}
	if m.usage != nil {
		r.MemoryFree = m.usage.MemoryAvailable
	}
	return r, nil
}

func stateWord(st string) string {
	switch st {
	case StateNotReady:
		return "not ready"
	case StateNeedsUpdate:
		return "waiting for an update"
	case StateCordoned:
		return "closed for new work"
	}
	return st
}

// announce publishes states that changed on their own, such as a node going
// quiet, and tells the admins about nodes that went and came back.
func (s *Service) announce(ctx context.Context) {
	type change struct{ id, name, from, to, detail string }
	var changes []change
	s.mu.Lock()
	for _, m := range s.members {
		st, detail := s.status(m)
		if st != m.announced {
			changes = append(changes, change{m.id, m.rec.Name, m.announced, st, detail})
			m.announced = st
		}
	}
	s.mu.Unlock()
	for _, c := range changes {
		s.changed(c.id)
		switch {
		case c.to == StateUnreachable && c.from != "":
			s.o.Notify(ctx, "Node "+c.name+" is unreachable", c.detail, true)
		case c.from == StateUnreachable:
			s.o.Notify(ctx, "Node "+c.name+" is back", "It is connected again.", false)
		}
	}
}

// ---- drain and remove ----

// StartDrain closes a node for new work and moves what it can away: idle work
// at once, work in use when it ends or when an admin says so with force.
func (s *Service) StartDrain(ctx context.Context, ref string, force bool) error {
	m, err := s.find(ref)
	if err != nil {
		return err
	}
	s.mu.Lock()
	away := s.away(m) || !s.connected(m)
	s.mu.Unlock()
	if away {
		return s.asProblem(s.unreachable(m.id))
	}
	started := false
	err = s.update(ctx, m.id, func(r *record) error {
		if r.Drain == nil {
			started = true
			r.Drain = &drain{StartedAt: s.now().UTC(), By: store.Actor(ctx), WasCordoned: r.Cordoned}
		}
		r.Cordoned = true
		return nil
	})
	if err != nil {
		return err
	}
	if started {
		s.audit(ctx, "node.drain", m.id, s.Name(m.id), nil)
	}
	s.changed(m.id)
	if s.work == nil {
		return nil
	}
	did, err := s.work.Clear(ctx, m.id, force)
	if force || len(did) > 0 {
		s.audit(ctx, "node.drain.clear", m.id, s.Name(m.id), map[string]any{"force": force, "did": did})
	}
	return err
}

// CancelDrain goes back to how the node was before the drain.
func (s *Service) CancelDrain(ctx context.Context, ref string) error {
	m, err := s.find(ref)
	if err != nil {
		return err
	}
	err = s.update(ctx, m.id, func(r *record) error {
		if r.Drain == nil {
			return problem(409, "conflict", "Not draining", "node "+r.Name+" is not being drained, so there is nothing to cancel")
		}
		r.Cordoned, r.Drain = r.Drain.WasCordoned, nil
		return nil
	})
	if err != nil {
		return err
	}
	s.audit(ctx, "node.drain.cancel", m.id, s.Name(m.id), nil)
	s.changed(m.id)
	return nil
}

// watchDrains finishes drains whose node became empty, and moves work that went idle.
func (s *Service) watchDrains(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.now().Sub(s.drainsAt) < dur(s.cfg, link.SetHeartbeat) {
		return
	}
	s.drainsAt = s.now()
	for id, m := range s.members {
		if d := m.rec.Drain; d == nil || d.Done || m.stepping || !s.connected(m) {
			continue
		}
		m.stepping = true
		go func() { // each on its own: a node that never answers holds up no other
			if err := s.stepDrain(ctx, id); err != nil && ctx.Err() == nil {
				s.log.Warn("draining a node", "node", id, "err", err)
			}
			s.mu.Lock()
			m.stepping = false
			s.mu.Unlock()
		}()
	}
}

func (s *Service) stepDrain(ctx context.Context, id string) error {
	if s.work != nil {
		if _, err := s.work.Clear(ctx, id, false); err != nil {
			return err
		}
		left, err := s.placed(ctx)
		if err != nil {
			return err
		}
		for _, w := range left[id] {
			if w.Running {
				return nil
			}
		}
	}
	err := s.update(ctx, id, func(r *record) error {
		if r.Drain != nil {
			r.Drain.Done = true
		}
		return nil
	})
	s.changed(id)
	return err
}

// How Remove treats what is on the node.
const (
	RemoveDelete = "delete" // all of it is deleted first, which needs the node connected
	RemoveLeave  = "leave"  // nothing there is touched: it is marked lost
)

// Remove takes a node out of Kild. how is what the admin agreed to; "" picks
// delete for a connected node and leave for an unreachable one. A connected node
// can be left too: one that is broken, or no longer trusted, may never finish deleting.
func (s *Service) Remove(ctx context.Context, ref, how string) (left string, err error) {
	m, err := s.find(ref)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	name, up, gone := m.rec.Name, s.connected(m), s.away(m) || m.rec.ConnectedAt.IsZero()
	s.mu.Unlock()
	switch {
	case how == RemoveDelete && !up:
		return "", s.asProblem(s.unreachable(m.id))
	case how == "" && up:
		how = RemoveDelete
	case how == "" && gone:
		how = RemoveLeave
	case how == "":
		return "", problem(409, "node_reconnecting", "Its connection just ended", "node "+name+" lost its connection a moment ago and is probably about to come back. Wait until it is back or counts as unreachable, "+
			"or say what to do with what runs there: work=delete once it is back, work=leave to stop nothing there")
	}
	if how == RemoveDelete && s.work != nil {
		if err := s.work.Arriving(ctx, m.id); err != nil {
			return "", err
		}
	}
	if err := s.update(ctx, m.id, func(r *record) error { r.Cordoned = true; return nil }); err != nil { // nothing new arrives meanwhile
		return "", err
	}
	all, err := s.placed(ctx)
	if err != nil {
		return "", err
	}
	if how == RemoveDelete && s.work != nil {
		if err := s.work.Delete(ctx, m.id); err != nil {
			return "", problem(502, "node_work_stays", "Not everything on it could be deleted",
				fmt.Sprintf("node %s is still part of Kild and closed for new work. %s Try again, or remove it without stopping what is left there (kild nodes remove %s --leave-work)", name, sentence(Clean(connectMessage(err), 2000)), name))
		}
	}
	if err := s.forget(ctx, m); err != nil {
		return "", err
	}
	s.audit(ctx, "node.remove", m.id, name, map[string]any{"work": how, "connected": up})
	if how == RemoveLeave {
		if s.work != nil { // after the node is gone, so nothing waits for an answer from it; the owners of the work catch up by themselves if this fails
			if err := s.work.Lost(ctx, m.id); err != nil {
				s.log.Warn("marking what ran on a removed node", "node", m.id, "err", err)
			}
		}
		running := 0
		for _, w := range all[m.id] {
			if w.Running && w.Kind != WorkBuild {
				running++
			}
		}
		if running > 0 {
			left = fmt.Sprintf("%d of its sandboxes and services may still run on that machine. ", running)
		}
		left += "Nothing there was stopped. To clean the machine up, run on it: sudo kild agent leave"
	}
	s.changed(m.id)
	return left, nil
}

func sentence(s string) string { return strings.TrimRight(s, ". ") + "." }

// forget deletes a node's record and ends its connections and open commands.
func (s *Service) forget(ctx context.Context, m *member) error {
	s.wmu.Lock()
	err := s.revokeFor(ctx, s.st, m.id)
	if err == nil {
		err = s.countTokens(ctx)
	}
	if err == nil {
		err = s.st.Tx(ctx, func(tx store.Tx) error {
			if err := tx.PutRecord(ctx, &store.Record{Kind: kindRemoved, ID: m.id, Scope: "instance", Data: []byte(`{}`)}); err != nil {
				return err
			}
			return tx.DeleteRecord(ctx, kindNode, m.id)
		})
	}
	var open []func()
	if err == nil {
		s.mu.Lock()
		open = m.cut()
		delete(s.members, m.id)
		s.mu.Unlock()
	}
	s.wmu.Unlock()
	for _, end := range open {
		end()
	}
	return err
}

func (s *Service) asProblem(err error) error {
	var u *Unreachable
	if errors.As(err, &u) {
		_, code, title, detail := u.Problem()
		return problem(503, code, title, detail)
	}
	return err
}

// ---- checks and updates ----

// Check asks a node what it has installed, now.
func (s *Service) Check(ctx context.Context, ref string) (*Node, error) {
	m, err := s.find(ref)
	if err != nil {
		return nil, err
	}
	s.lookAtBuilds(ctx, m)
	if err := s.check(ctx, m, true); err != nil {
		return nil, s.asProblem(err)
	}
	return s.Get(ctx, m.id)
}

func (s *Service) check(ctx context.Context, m *member, fresh bool) error {
	s.mu.Lock()
	if s.o.Inspect == nil || m.rec.role() == RoleBuilds { // that needs nothing of what is looked for
		m.checks, m.problem, m.checkedAt = nil, "", s.now()
		s.mu.Unlock()
		return nil
	}
	m.checking = true
	s.mu.Unlock()
	s.changed(m.id)
	cctx, cancel := context.WithTimeout(ctx, dur(s.cfg, SetCheckTimeout))
	defer cancel()
	checks, err := s.o.Inspect(cctx, m.id, fresh)
	s.mu.Lock()
	m.checking = false
	for i := range checks { // parts of them are the machine's own words
		c := &checks[i]
		c.Name, c.Detail, c.Fix = Clean(c.Name, 80), Clean(c.Detail, 600), Clean(c.Fix, 600)
	}
	if err == nil {
		m.checks, m.checkedAt, m.problem = checks, s.now(), ""
	} else {
		m.problem = "Its check did not finish: " + Clean(err.Error(), 400) + ". Run it again with: kild nodes check " + m.rec.Name
	}
	s.mu.Unlock()
	s.changed(m.id)
	return err
}

// FirstSetup runs f once for each time a machine joins as this node: what
// people change there afterwards stays, and a machine that takes its place
// starts anew. While f says false or fails, the next check runs it again.
func (s *Service) FirstSetup(ctx context.Context, node string, f func() (done bool, err error)) error {
	s.mu.Lock()
	m := s.members[node]
	if m == nil {
		s.mu.Unlock()
		return errNoNode
	}
	joined, over := m.rec.JoinedAt, !m.rec.SetUp.IsZero() && m.rec.SetUp.Equal(m.rec.JoinedAt)
	s.mu.Unlock()
	if over {
		return nil
	}
	if done, err := f(); err != nil || !done {
		return err
	}
	return s.update(ctx, node, func(r *record) error { r.SetUp = joined; return nil })
}

// keepChecking checks a node that connected, and again until nothing is
// missing: a component may still start after a reboot, and what a person fixes
// over there then shows without another click. It ends when the node is gone or
// has connected anew, which begins its own.
func (s *Service) keepChecking(ctx context.Context, m *member) {
	s.mu.Lock()
	m.checkRun++
	run := m.checkRun
	s.mu.Unlock()
	told := false
	for {
		err := s.check(ctx, m, true)
		if err != nil && ctx.Err() == nil && !told {
			told = true
			s.log.Warn("checking a node", "node", m.id, "err", Clean(err.Error(), 400))
		}
		for again := false; !again; {
			wait := dur(s.cfg, SetCheckRetry)
			again = wait > 0
			select {
			case <-ctx.Done():
				return
			case <-time.After(cmp.Or(wait, time.Minute)): // turned off now, maybe not later
			}
			s.mu.Lock()
			over := m.checkRun != run || len(m.conns) == 0 || m.problem == "" && !slices.ContainsFunc(m.checks, func(c Check) bool { return !c.OK })
			s.mu.Unlock()
			if over {
				return
			}
		}
	}
}

// Update starts a node's own updater for the server's version, one node at a
// time: a bad release then stops at the first.
func (s *Service) Update(ctx context.Context, ref string) error {
	m, err := s.find(ref)
	if err != nil {
		return err
	}
	if _, ok := update.ParseVersion(s.o.Version); !ok {
		return problem(409, "conflict", "The server is a development build", "Nodes update to the server's released version, and "+s.o.Version+" is not one. Copy the binary to the node by hand and restart its agent")
	}
	s.mu.Lock()
	for _, o := range s.members {
		if o != m && !o.updating.IsZero() && o.updateErr == "" && s.now().Sub(o.updating) < dur(s.cfg, SetUpdateTimeout) {
			s.mu.Unlock()
			return problem(409, "conflict", "Another node is updating", "Nodes update one at a time, and "+o.rec.Name+" is not back yet. Try again when it is ready")
		}
	}
	t := func() *tunnel {
		for _, t := range m.conns {
			if t.live() {
				return t
			}
		}
		return nil
	}()
	if t != nil {
		m.updating, m.updateErr = s.now(), ""
	}
	s.mu.Unlock()
	if t == nil {
		return s.asProblem(s.unreachable(m.id))
	}
	if err := t.update(ctx, s.o.Version, dur(s.cfg, SetCheckTimeout)); err != nil {
		s.mu.Lock()
		m.updating = time.Time{}
		s.mu.Unlock()
		return problem(502, "update_failed", "The node did not start its update", Clean(connectMessage(err), 400))
	}
	s.audit(ctx, "node.update", m.id, s.Name(m.id), map[string]string{"version": s.o.Version})
	s.changed(m.id)
	return nil
}

// SetUpdateTimeout: a node that is not back by then no longer blocks the next one.
var SetUpdateTimeout = config.NewDuration("cluster.update.timeout", 10*time.Minute, config.GroupOf("Nodes"), config.IsAdvanced(), config.UnitOf("ms"), config.Range(30_000, 3_600_000),
	config.Desc("Update timeout", "How long a node may take to update and come back before the next one may start."))

// SetCheckTimeout is longer than a page waits: a check may boot a throwaway sandbox.
var SetCheckTimeout = config.NewDuration("cluster.check.timeout", time.Minute, config.GroupOf("Nodes"), config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 600_000),
	config.Desc("Check timeout", "How long Run checks waits for a node to look at what it has installed."))

// SetCheckRetry is how soon a node that lacks something is looked at again.
var SetCheckRetry = config.NewDuration("cluster.check.retry", time.Minute, config.GroupOf("Nodes"), config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 3_600_000), config.ZeroMeans("never"),
	config.Desc("Check again after", "A connected node that is not ready is checked again this often, until nothing is missing. Check again on its page does it at once."))
