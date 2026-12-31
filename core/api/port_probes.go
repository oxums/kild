package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/sync/singleflight"

	"github.com/lu2000luk/kild/core/agent"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/portprobe"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
	"github.com/lu2000luk/kild/gen/kild/node/v1/nodev1connect"
)

// Whether people outside get to a port of a machine (D437). That machine waits
// for a secret question at the port (core/portprobe), another machine of this
// Kild asks it at the public address, and only the right answer counts. What
// the one that asks saw counts only when it stands outside: behind the same
// router it would tell about that router. And it asks at a port that sent nothing
// out itself, so no NAT has an opening there for those that machine talked to,
// which gave AutoNAT its wrong answers
// (https://probelab.io/blog/performance-audit-of-libp2ps-autonat/). So the answer
// is yes, no, or "not checked", and never a guess.
//
// shortcut: a firewall that lets in this Kild's own servers and nobody else passes
// the check; to notice that, somebody who is not part of this Kild has to try.
//
// Nobody can point this at a stranger: the addresses asked are the ones this
// server's own list has for a machine, never one that a request or a node names.

var (
	setViaCheckEvery = config.NewDuration("net.ports.via.check_interval", 5*time.Minute, config.GroupOf("Networking"), config.UnitOf("ms"), config.Range(0, 86_400_000),
		config.Desc("Check public ports from outside every", "With a second server: how often another server of this Kild tries to reach the public TCP and UDP ports that are open, so that a port nobody gets to says so. The app behind the port does not notice. 0: never."))
	setViaCheckAge = config.NewDuration("net.ports.via.check_age", 2*time.Minute, config.GroupOf("Networking"), config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 86_400_000),
		config.Desc("Reuse a check for", "How long an answer to \"do people get to this server?\" counts when somebody picks a server for a port. A port that says nobody gets to it is tried again after this long too."))
	setViaCheckTimeout = config.NewDuration("net.ports.via.check_timeout", 3*time.Second, config.GroupOf("Networking"), config.IsAdvanced(), config.UnitOf("ms"), config.Range(200, 60_000),
		config.Desc("Give up on a check after", "How long one server waits for an answer from another one's public port before it counts as not reachable."))
	setViaProbeOpen = config.NewDuration("net.ports.via.probe_open", 15*time.Second, config.GroupOf("Networking"), config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 60_000),
		config.Desc("Longest check", "How long a server may keep a port open for a check, with all its addresses and all servers that try it."))
	setViaFailures = config.NewInt("net.ports.via.failures", 2, config.GroupOf("Networking"), config.IsAdvanced(), config.Range(1, 100),
		config.Desc("Failed checks before a port counts as not reachable", "A single failed check may be the network's fault for a moment, so a port says so only after this many in a row."))
	setViaRetry = config.NewDuration("net.ports.via.retry", 30*time.Second, config.GroupOf("Networking"), config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 3_600_000),
		config.Desc("Try a failed check again after", "A port that a check just did not get to is tried again after this long, until that happened often enough in a row to say so. Checks that fail closer together count as one."))
	setViaPeek = config.NewDuration("net.ports.via.peek", 300*time.Millisecond, config.GroupOf("Networking"), config.IsAdvanced(), config.UnitOf("ms"), config.Range(20, 5000),
		config.Desc("Longest wait of a visitor during a check", "While a port that is in use is checked, its router looks whether a new TCP connection is the check. A visitor who says nothing at first, as a client of MySQL does, waits this long before the app gets the connection."))
	setViaAtOnce = config.NewInt("net.ports.via.check_at_once", 4, config.GroupOf("Networking"), config.IsAdvanced(), config.Range(1, 100),
		config.Desc("Checks at once", "How many ports of one server are checked at the same time. A check that finds no room for as long as one may take does not begin."))
)

// How a check of a port of a machine ended.
const (
	portReached    = "reached"
	portNotReached = "not_reached"
	portNotChecked = "not_checked"
	portTaken      = "taken" // another program there has it
	portOffline    = "offline"
)

type probeKey struct {
	node, proto string
	port        int // 0: any free one
}

// verdict is what a check found out.
type verdict struct {
	state        string
	why          string
	fix, command string   // of a port nobody gets to, or of a check that was not possible
	on           string   // the machine to run command on; "": wherever the CLI is
	addresses    []string // those people get to it at, by the last check that could tell
	owner        string   // taken: by which program. For admins
	at           time.Time
	fails        int       // in a row
	failed       time.Time // when the last of those was counted
	idle         bool      // nobody had to do anything to find it out, so it can be looked at again soon
}

// openPort is a public port the routers have open, as the last route sync saw it.
type openPort struct {
	via, host string
	at        time.Time
	nodes     []string // the machines people come to by its name; nil: not looked up yet
}

type portProbes struct {
	s      *Server
	kick   chan struct{}
	flight singleflight.Group

	mu    sync.Mutex
	seen  map[probeKey]verdict
	open  map[portKey]*openPort
	busy  map[string]chan struct{} // a machine's checks now
	turns map[string]chan struct{} // a person's request now

	ownAt time.Time // when own was looked up
	own   []string

	ask askPort // how this server asks; tests have their own
}

// askPort is portprobe.Dial.
type askPort func(ctx context.Context, proto string, to netip.AddrPort, question []byte) (met string, answer []byte, err error)

func newPortProbes(s *Server) *portProbes {
	return &portProbes{s: s, ask: portprobe.Dial, kick: make(chan struct{}, 1), seen: map[probeKey]verdict{}, open: map[portKey]*openPort{}, busy: map[string]chan struct{}{}, turns: map[string]chan struct{}{}}
}

// target is a machine people may open ports on.
type target struct {
	id, name  string
	addresses []string // where people reach it, by this server's own list
	own       []string // of its interfaces, as it says
	away      string   // why it cannot be asked now
}

// targets are this server and the machines that joined.
func (x *portProbes) targets(ctx context.Context) map[string]target {
	list, _ := x.s.nodes.Places()
	f, _ := agent.ThisMachine(cmp.Or(x.s.dataDir, "."))
	out := map[string]target{placement.Server: {id: placement.Server, name: placement.Server, addresses: x.serverAddresses(ctx), own: nodes.FactsOf(f).Addresses}}
	for _, p := range list {
		t := target{id: p.ID, name: p.Name, addresses: p.Addresses, own: p.Interfaces}
		if !p.Connected {
			t.away = p.Name + " is not connected to Kild now"
		}
		out[p.ID] = t
	}
	return out
}

// serverAddresses are where people reach this machine: what an admin set, else
// where the dashboard's name leads when that is no proxy, else public
// addresses it has itself. None behind a tunnel or a router that nobody named.
func (x *portProbes) serverAddresses(ctx context.Context) []string {
	x.mu.Lock()
	own, at := x.own, x.ownAt
	x.mu.Unlock()
	if time.Since(at) < time.Minute {
		return own
	}
	own = nil
	if x.s.dns != nil {
		ctx, cancel := context.WithTimeout(ctx, setViaCheckTimeout.Get(x.s.cfg, config.Instance))
		for _, a := range x.s.dns.Addresses(ctx) {
			if ip, err := netip.ParseAddr(a); err == nil && !x.s.deploy.IsCloudflare(ip) {
				own = append(own, a)
			}
		}
		cancel()
	}
	if len(own) == 0 {
		f, _ := agent.ThisMachine(cmp.Or(x.s.dataDir, "."))
		own = slices.DeleteFunc(nodes.FactsOf(f).Addresses, func(a string) bool { return !nodes.Public(a) })
	}
	x.mu.Lock()
	x.own, x.ownAt = own, time.Now()
	x.mu.Unlock()
	return own
}

// sameSite reports whether two public addresses belong to one place: the same
// one, or IPv6 addresses out of the range a provider gives one customer.
func sameSite(a, b netip.Addr) bool {
	a, b = a.Unmap(), b.Unmap()
	if a.Is6() && b.Is6() {
		pa, _ := a.Prefix(56)
		return pa.Contains(b)
	}
	return a == b
}

func publicOf(lists ...[]string) (out []netip.Addr) {
	for _, s := range slices.Concat(lists...) {
		if ip, err := netip.ParseAddr(s); err == nil && nodes.Public(s) {
			out = append(out, ip.Unmap())
		}
	}
	return out
}

// outside reports whether d stands outside of the place c is in, so that what it
// finds at address a holds for everybody. false also while nobody can tell.
func (x *portProbes) outside(d, c target, a netip.Addr) bool {
	at, of := publicOf(d.addresses, d.own), publicOf(c.addresses, c.own)
	if seen := x.s.mesh.Seen(c.id, d.id); seen.IsValid() { // what a router in front of d makes of it
		at = append(at, publicOf([]string{seen.String()})...)
	}
	for _, p := range at {
		if slices.ContainsFunc(of, func(q netip.Addr) bool { return sameSite(p, q) }) {
			return false
		}
	}
	// With no public address known of d, c has to have a itself: then no router of d's place is in front of it.
	return len(at) > 0 || slices.Contains(c.own, a.String()) && nodes.Public(a.String())
}

// proves reports whether the right answer, to a question that came from an
// address, shows that people get to c at a.
func (x *portProbes) proves(from netip.Addr, d, c target, a netip.Addr) bool {
	if !nodes.Public(a.String()) || x.outside(d, c, a) { // an admin named an address of the own network: it is about that one
		return true
	}
	return nodes.Public(from.String()) && !slices.ContainsFunc(publicOf(c.addresses, c.own), func(q netip.Addr) bool { return sameSite(from, q) })
}

// wait opens a port on a machine that answers the question until stop is called.
func (x *portProbes) wait(ctx context.Context, k probeKey, question, answer []byte) (res *nodev1.OpenProbeResponse, stop func(), err error) {
	open := setViaProbeOpen.Get(x.s.cfg, config.Instance)
	peek := setViaPeek.Get(x.s.cfg, config.Instance)
	low, high := x.pool()
	if k.node == placement.Server {
		o, err := portprobe.Open(portprobe.Ask{Proto: k.proto, Port: k.port, Low: low, High: high, Question: question, Answer: answer, Peek: peek, Wait: open})
		switch {
		case errors.Is(err, portprobe.ErrTaken):
			res = &nodev1.OpenProbeResponse{Taken: true}
			if k.port > 0 && k.proto == "tcp" {
				res.Owner = doctorProbe().PortOwner(k.port)
			}
			return res, func() {}, nil
		case err != nil:
			return &nodev1.OpenProbeResponse{Problem: err.Error()}, func() {}, nil
		}
		return &nodev1.OpenProbeResponse{Port: uint32(o.Port)}, o.Close, nil //nolint:gosec // a port
	}
	ctx, cancel := context.WithCancel(ctx)
	stream, err := x.node(k.node).OpenProbe(ctx, connect.NewRequest(&nodev1.OpenProbeRequest{Protocol: k.proto, Port: uint32(k.port), Low: uint32(low), High: uint32(high), Question: question, Answer: answer, //nolint:gosec // ports
		OpenMs: uint32(open.Milliseconds()), PeekMs: uint32(peek.Milliseconds())})) //nolint:gosec // settings with a range
	if err != nil {
		cancel()
		return nil, nil, err
	}
	stop = func() { cancel(); _ = stream.Close() }
	if !stream.Receive() {
		defer stop()
		return nil, nil, cmp.Or(stream.Err(), errors.New("it said nothing"))
	}
	return stream.Msg(), stop, nil
}

func (x *portProbes) node(id string) nodev1connect.NodeAgentServiceClient {
	return nodev1connect.NewNodeAgentServiceClient(x.s.nodes.Client(id), "http://kild-agent", connect.WithReadMaxBytes(64<<10))
}

// dial has a machine ask the question at an address of another one.
func (x *portProbes) dial(ctx context.Context, by, proto string, to netip.AddrPort, question []byte) (met string, answer []byte, err error) {
	limit := setViaCheckTimeout.Get(x.s.cfg, config.Instance)
	if by == placement.Server {
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		x.mu.Lock()
		ask := x.ask
		x.mu.Unlock()
		return ask(ctx, proto, to, question)
	}
	ctx, cancel := context.WithTimeout(ctx, limit+2*time.Second) // and the way to that machine and back
	defer cancel()
	res, err := x.node(by).DialProbe(ctx, connect.NewRequest(&nodev1.DialProbeRequest{Protocol: proto, Address: to.String(), Question: question, TimeoutMs: uint32(limit.Milliseconds())})) //nolint:gosec // a setting with a range
	if err != nil {
		return "", nil, err
	}
	return res.Msg.Met, res.Msg.Answer, nil
}

// askers are the machines that may try c, at most as many as a check needs: the
// ones that are known to stand outside first.
func (x *portProbes) askers(all map[string]target, c target, a netip.Addr) []target {
	var out []target
	for _, t := range all {
		if t.id != c.id && t.away == "" {
			out = append(out, t)
		}
	}
	rank := func(t target) int {
		switch {
		case !x.outside(t, c, a):
			return 2
		case t.id == placement.Server: // no call over the network to ask it
			return 0
		}
		return 1
	}
	slices.SortFunc(out, func(a, b target) int { return cmp.Or(rank(a)-rank(b), strings.Compare(a.name, b.name)) })
	return out
}

const (
	probeAddresses = 4 // of one machine that are tried: an admin may name ten
	probeAskers    = 2 // that say something about one address
)

// tried is how it went at one address of a machine.
type tried struct {
	reached, asked, late bool
	failed               string   // what the first one met that can tell
	near, old, nowhere   []string // those who could not
}

// tryAt has other machines ask at one address until one of them proves that people get
// to it, or as many as it takes say that they do not.
func (x *portProbes) tryAt(ctx context.Context, all map[string]target, c target, proto string, to netip.AddrPort, question, answer []byte) (r tried) {
	a, said := to.Addr(), 0
	for _, d := range x.askers(all, c, a) {
		if said >= probeAskers {
			break
		}
		r.asked = true
		met, got, err := x.dial(ctx, d.id, proto, to, question)
		from, right := portprobe.Right(got, answer)
		switch {
		case right && x.proves(from, d, c, a):
			r.reached = true
			return r
		case ctx.Err() != nil: // no time was left for an answer, so none came
			r.late = said == 0
			return r
		case connect.CodeOf(err) == connect.CodeUnimplemented:
			r.old = append(r.old, d.name)
		case err != nil:
		case met == portprobe.NoRoute:
			r.nowhere = append(r.nowhere, d.name)
		case right || !x.outside(d, c, a):
			r.near = append(r.near, d.name)
		default:
			if said++; said == 1 {
				r.failed = fmt.Sprintf("a connection from %s to %s %s", d.name, a, cmp.Or(metWords[met], "got no answer"))
			}
		}
	}
	return r
}

var metWords = map[string]string{portprobe.Refused: "was turned away", portprobe.Answered: "was answered by something else"}

// look tries one port of one machine.
func (x *portProbes) look(ctx context.Context, k probeKey) verdict {
	all := x.targets(ctx)
	c, ok := all[k.node]
	up := strings.ToUpper(k.proto)
	switch {
	case !ok:
		return verdict{state: portOffline, idle: true, why: "This server is not part of this Kild any more"}
	case c.away != "":
		return verdict{state: portOffline, idle: true, why: c.away}
	case len(c.addresses) == 0:
		v := verdict{state: portNotChecked, idle: true, why: "Kild does not know at which address people reach " + c.name, fix: "Say which it is"}
		if v.command = "kild nodes set " + c.name + " --address <its public IP>"; c.id == placement.Server {
			v.command = "kild config set dns.address.ipv4 <its public IP>"
		}
		return v
	}
	question, answer := portprobe.New()
	res, stop, err := x.wait(ctx, k, question, answer)
	switch {
	case connect.CodeOf(err) == connect.CodeUnimplemented:
		return verdict{state: portNotChecked, why: c.name + " runs an older Kild, which cannot check ports", fix: "Update it", command: "kild nodes update " + c.name}
	case err != nil:
		return verdict{state: portOffline, why: c.name + " did not answer: " + nodes.Clean(deploy.ConnectMsg(err), 200)}
	}
	defer stop()
	switch {
	case res.Taken:
		return verdict{state: portTaken, owner: nodes.Clean(res.Owner, 80)}
	case res.Port == 0 || res.Port > 65535 || k.port > 0 && res.Port != uint32(k.port): //nolint:gosec // a port
		what := fmt.Sprintf("%s port %d", up, k.port)
		if k.port == 0 {
			what = "any " + up + " port"
		}
		return verdict{state: portNotChecked, why: strings.TrimSuffix(fmt.Sprintf("%s could not open %s for the check: %s", c.name, what, nodes.Clean(res.Problem, 200)), ": ")}
	}
	tries := make([]tried, min(len(c.addresses), probeAddresses))
	var wg sync.WaitGroup
	for i := range tries { // at the same time: a firewall that says nothing costs each of them the whole wait
		if a, err := netip.ParseAddr(c.addresses[i]); err == nil {
			wg.Go(func() {
				tries[i] = x.tryAt(ctx, all, c, k.proto, netip.AddrPortFrom(a, uint16(res.Port)), question, answer) //nolint:gosec // looked at above
			})
		}
	}
	wg.Wait()
	var v verdict
	var failed, near, old, nowhere []string
	asked, late := false, false
	for i, r := range tries {
		if r.reached {
			v.addresses = append(v.addresses, c.addresses[i])
		}
		if r.failed != "" {
			failed = append(failed, r.failed)
		}
		near, old, nowhere = append(near, r.near...), append(old, r.old...), append(nowhere, r.nowhere...)
		asked, late = asked || r.asked, late || r.late
	}
	switch {
	case len(v.addresses) > 0:
		v.state = portReached
	case late:
		v.state, v.why = portNotChecked, "The servers that tried it took too long to say what they found"
	case len(failed) > 0:
		v.state = portNotReached
		v.why = fmt.Sprintf("Nobody outside gets to %s port %d of %s: %s", up, res.Port, c.name, strings.Join(failed, ", and "))
		v.fix, v.command, v.on = x.letIn(c, k)
	default:
		v.state = portNotChecked
		switch {
		case len(near) > 0:
			v.why = fmt.Sprintf("%s could try it, but from the same network as %s, or from one Kild cannot tell apart from it, and that says nothing about the way from outside", nameList(near), c.name)
		case len(nowhere) > 0:
			v.why = fmt.Sprintf("%s has no way to %s, so nobody could try", nameList(nowhere), strings.Join(c.addresses, " or "))
		case len(old) > 0:
			v.why, v.fix, v.command = fmt.Sprintf("%s runs an older Kild, which cannot check ports", old[0]), "Update it", "kild nodes update "+old[0]
		case asked:
			v.why = "The servers that could try it did not answer"
		default:
			v.why, v.idle = "No other server of this Kild is connected that could try it from outside", true
		}
	}
	return v
}

func nameList(list []string) string {
	slices.Sort(list)
	list = slices.Compact(list)
	if len(list) > 3 {
		list = append(list[:3:3], fmt.Sprintf("%d more", len(list)-3))
	}
	if len(list) == 1 {
		return list[0]
	}
	return strings.Join(list[:len(list)-1], ", ") + " and " + list[len(list)-1]
}

// pool is the range that public ports are picked from.
func (x *portProbes) pool() (low, high int) {
	low, high = config.UIDomainsTCPMin.Get(x.s.cfg, config.Instance), config.UIDomainsTCPMax.Get(x.s.cfg, config.Instance)
	return low, max(low, high)
}

// letIn is how to open the way to a port of a machine: to all that may be picked while none is.
func (x *portProbes) letIn(c target, k probeKey) (fix, command, on string) {
	low, high, what := k.port, k.port, fmt.Sprintf("%s port %d", strings.ToUpper(k.proto), k.port)
	if k.port == 0 {
		low, high = x.pool()
		what = fmt.Sprintf("%s ports %d to %d", strings.ToUpper(k.proto), low, high)
	}
	command = x.s.mesh.Opens(c.id, k.proto, low, high)
	return fmt.Sprintf("Let %s in at the firewall of %s. When its provider has a firewall too, or a router is in front of it, let them in there as well", what, c.name), command, c.name
}

// check tries a port of a machine, or takes the answer of a check that is on its way.
// It is nobody's own, so it goes on when whoever asked leaves, and ends after twice
// net.ports.via.probe_open at the latest.
func (x *portProbes) check(k probeKey) verdict {
	got, _, _ := x.flight.Do(fmt.Sprintf("%s %s %d", k.node, k.proto, k.port), func() (any, error) { return x.try(k), nil })
	return got.(verdict)
}

func (x *portProbes) try(k probeKey) verdict {
	open, room := setViaProbeOpen.Get(x.s.cfg, config.Instance), x.room(k.node)
	select {
	case room <- struct{}{}:
		defer func() { <-room }()
	case <-time.After(open): // that says nothing about the port, so nobody remembers it
		return verdict{state: portNotChecked, why: "Other checks of that server take long, so this one did not begin. Try again in a moment", at: time.Now()}
	}
	ctx, cancel := context.WithTimeout(cmp.Or(x.s.routers.ctx, context.Background()), open) // the server's life
	defer cancel()
	v := x.look(ctx, k)
	v.at = time.Now()
	x.mu.Lock()
	was := x.seen[k]
	switch v.state {
	case portNotReached:
		v.fails, v.failed = was.fails, was.failed
		if v.fails == 0 || v.at.Sub(v.failed) >= setViaRetry.Get(x.s.cfg, config.Instance) {
			v.fails, v.failed = v.fails+1, v.at
		}
	case portNotChecked, portOffline:
		v.addresses = was.addresses
	}
	x.seen[k] = v
	news := x.says(was) != x.says(v)
	x.mu.Unlock()
	if news {
		x.s.deploy.ResyncRoutes() // the port says so
	}
	return v
}

// inTurn does what a person asked for, and goes on with it when they leave. Everybody has
// one request at a time, so nobody takes the room for checks from the others.
func inTurn[T any](ctx context.Context, x *portProbes, who string, work func() T) (out T, err error) {
	x.mu.Lock()
	turn := x.turns[who]
	if turn == nil {
		turn = make(chan struct{}, 1)
		x.turns[who] = turn
	}
	x.mu.Unlock()
	select {
	case turn <- struct{}{}:
	case <-ctx.Done():
		return out, ctx.Err()
	}
	done := make(chan T, 1)
	go func() {
		defer func() { <-turn }()
		done <- work()
	}()
	select {
	case out = <-done:
		return out, nil
	case <-ctx.Done():
		return out, ctx.Err()
	}
}

// room holds a machine's checks to as many as there may be at once.
func (x *portProbes) room(node string) chan struct{} {
	n := setViaAtOnce.Get(x.s.cfg, config.Instance)
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.busy[node] == nil || cap(x.busy[node]) != n {
		x.busy[node] = make(chan struct{}, n)
	}
	return x.busy[node]
}

// known is what the last check said, when it is younger than max.
func (x *portProbes) known(k probeKey, most time.Duration) (verdict, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	v, ok := x.seen[k]
	return v, ok && time.Since(v.at) < most
}

// address is where people reach a machine: the first of its addresses that a
// check got to, else the first one. "" while none is known.
func (x *portProbes) address(node string, addresses []string) string {
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, a := range addresses {
		for k, v := range x.seen {
			if k.node == node && slices.Contains(v.addresses, a) {
				return a
			}
		}
	}
	if len(addresses) == 0 {
		return ""
	}
	return addresses[0]
}

// unreached says why nobody outside gets to a port that is open, "" while that
// is not known, and whether that holds for all machines it is open on. The engine
// asks at every route sync, which is how this knows what there is to check.
func (x *portProbes) unreached(p deploy.RoutePort) (why string, everywhere bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	k := portKey{p.Kind, p.Port}
	o := x.open[k]
	if o == nil || o.via != p.Via || o.host != p.Host() {
		o = &openPort{via: p.Via, host: p.Host()}
		x.open[k] = o
		select {
		case x.kick <- struct{}{}:
		default:
		}
	}
	o.at = time.Now()
	return x.verdictOf(k, o)
}

// verdictOf is why nobody gets to a port at a machine it is open on, and whether
// that is so at all of them. Callers hold mu.
func (x *portProbes) verdictOf(k portKey, o *openPort) (why string, everywhere bool) {
	everywhere = len(o.nodes) > 0
	for _, n := range o.nodes {
		says := x.says(x.seen[probeKey{n, k.proto, k.port}])
		why, everywhere = cmp.Or(why, says), everywhere && says != ""
	}
	return why, everywhere
}

// says is what a port tells people of a check: nothing until it failed often enough.
func (x *portProbes) says(v verdict) string {
	if v.state != portNotReached || v.fails < setViaFailures.Get(x.s.cfg, config.Instance) {
		return ""
	}
	return v.words() + ". If you let only some addresses in on purpose, all is well."
}

// words are what a check found and what to do about it.
func (v verdict) words() string {
	out := v.why
	if v.fix != "" {
		out += ". " + v.fix
	}
	if v.command != "" {
		out += ": " + v.command
		if v.on != "" {
			out += " (on " + v.on + ")"
		}
	}
	return out
}

// outsideSteps are the steps of a connection test about people outside: one for
// each machine they come to by the port's name. None with one machine. try: the
// servers try it now. Else they say what the last check found.
func (x *portProbes) outsideSteps(ctx context.Context, p deploy.RoutePort, try bool) []PortCheck {
	if !x.s.nodes.Exists() {
		return nil
	}
	all, at := x.targets(ctx), []string{p.Via}
	if p.Via == "" {
		at = x.leadsTo(all, p.Host())
	}
	out := make([]PortCheck, len(at))
	var wg sync.WaitGroup
	for i, n := range at {
		wg.Go(func() {
			k := probeKey{n, p.Kind, p.Port}
			v, _ := x.known(k, math.MaxInt64)
			if try {
				v = x.check(k)
			}
			c := PortCheck{Name: fmt.Sprintf("People outside get to %s port %d of %s", strings.ToUpper(p.Kind), p.Port, all[n].name), Result: "ok"}
			switch v.state {
			case "":
				c.Result, c.Detail = "skipped", "No other server has tried it yet. Somebody who may change the service can have it tried now, with this test."
			case portReached:
			case portNotReached:
				c.Result, c.Detail = "failed", v.words()
			case portTaken: // by a router that knows nothing of these questions
				c.Result, c.Detail = "skipped", "The router there does not answer checks, so nobody could try."
			default:
				c.Result, c.Detail = "skipped", v.words()
			}
			if !try && !v.at.IsZero() {
				c.Detail = strings.TrimPrefix(strings.TrimSuffix(c.Detail, ".")+". Tried on "+v.at.UTC().Format("2006-01-02 15:04 UTC")+".", ". ")
			}
			out[i] = c
		})
	}
	wg.Wait()
	return out
}

// run checks the ports that are open, until ctx ends.
func (x *portProbes) run(ctx context.Context) {
	for {
		tick := setViaRetry.Get(x.s.cfg, config.Instance)
		if every := setViaCheckEvery.Get(x.s.cfg, config.Instance); every > 0 {
			tick = min(tick, every)
		}
		select {
		case <-ctx.Done():
			return
		case <-x.kick:
			select { // the router that is to answer may be opening the port now
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		case <-time.After(tick):
		}
		x.round(ctx)
	}
}

// due reports whether it is time to check an open port again, after v or for the first time.
func (x *portProbes) due(v verdict, every time.Duration) bool {
	wait := every
	switch {
	case v.idle, v.state == portNotReached && x.says(v) == "":
		wait = min(every, setViaRetry.Get(x.s.cfg, config.Instance))
	case v.state == portNotReached: // somebody may be at the firewall now
		wait = min(every, setViaCheckAge.Get(x.s.cfg, config.Instance))
	}
	return time.Since(v.at) >= wait
}

// round starts a check of every open port that is due. It does not wait for them, so a
// machine that hangs holds up its own ports only.
func (x *portProbes) round(ctx context.Context) {
	every := setViaCheckEvery.Get(x.s.cfg, config.Instance)
	if every <= 0 || !x.s.nodes.Exists() {
		x.mu.Lock()
		clear(x.open)
		clear(x.seen)
		x.mu.Unlock()
		return
	}
	x.mu.Lock()
	maps.DeleteFunc(x.open, func(_ portKey, o *openPort) bool { return time.Since(o.at) > 5*time.Minute }) // the routes are synced twice a minute
	maps.DeleteFunc(x.seen, func(_ probeKey, v verdict) bool { return time.Since(v.at) > 2*every+time.Hour })
	open := maps.Clone(x.open)
	x.mu.Unlock()
	all := x.targets(ctx)
	news := false
	for k, o := range open {
		at := []string{o.via}
		if o.via == "" {
			at = x.leadsTo(all, o.host)
		}
		x.mu.Lock()
		was, wasAll := x.verdictOf(k, o)
		o.nodes = at
		now, nowAll := x.verdictOf(k, o)
		x.mu.Unlock()
		news = news || now != was || nowAll != wasAll
		for _, n := range at {
			pk := probeKey{n, k.proto, k.port}
			if v, _ := x.known(pk, every); x.due(v, every) {
				x.s.wg.Go(func() { x.check(pk) })
			}
		}
	}
	if news {
		x.s.deploy.ResyncRoutes()
	}
}

// leadsTo are the machines a public port without a server of its own is open
// on, and that its name leads to: this one, and those that accept public
// traffic. A name that leads anywhere else says nothing Kild could check.
func (x *portProbes) leadsTo(all map[string]target, host string) []string {
	at := x.s.deploy.NameLeads(host)
	open := map[string]bool{placement.Server: true}
	if FlagPlacement.On(x.s.cfg, config.Instance) {
		list, _ := x.s.nodes.Places()
		for _, p := range list {
			open[p.ID] = p.Public
		}
	}
	var out []string
	for id, t := range all {
		if open[id] && slices.ContainsFunc(t.addresses, func(s string) bool {
			a, err := netip.ParseAddr(s)
			return err == nil && slices.Contains(at, a.Unmap())
		}) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}
