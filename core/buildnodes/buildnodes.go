// Package buildnodes has images built on other machines of this Kild (docs/36
// `buildnodes`, D412 to D414). core/buildhost is the other end, on the machine.
//
// A build goes to one machine after another until one manages it, each at most
// once. For every try the machine gets a right: a random name in the paths of the
// requests it makes. With it the machine fetches the packed source and hands in
// one image (registry.Grant). The right ends with the try, whatever the machine
// goes on doing.
//
// Nothing a machine answers is believed. What it says about a build is shown, cut
// to size, and not acted on: which image it is, for which processor and under
// which name is read here. It names what went wrong there by a code, and the words
// and the way out are this server's (words.go).
package buildnodes

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/dustin/go-humanize"

	"github.com/oxums/kild/core/build"
	"github.com/oxums/kild/core/buildhost"
	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/logmark"
	"github.com/oxums/kild/core/nodes"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/registry"
	"github.com/oxums/kild/core/router/gate"
	builderv1 "github.com/oxums/kild/gen/kild/builder/v1"
	"github.com/oxums/kild/gen/kild/builder/v1/builderv1connect"
)

var (
	group = config.GroupOf("Builders")

	// SetUseServer is what the server's own machine is for, together with placement.use_server (D413).
	SetUseServer = config.NewBool("build.nodes.use_server", true, group,
		config.Desc("Build on the server", "Whether images are built on the server's own machine. Off keeps its power for what it runs, and every build waits for another machine that may build (Settings, Nodes). GitHub Actions, GitLab CI and Forgejo build on their own machines and go on."))
	setAtOnce = config.NewInt("build.nodes.concurrency", 1, group, config.Range(1, 64),
		config.Desc("Builds at once on a node", "How many images one node builds at the same time. More builds wait in a queue. Each has a BuildKit and a cache of its own there, so more at once also need more disk space. The server's own number is Parallel builds in the settings of the builder."))
	setCPU = config.NewInt("build.nodes.cpu_percent", 0, group, config.UnitOf("%"), config.Range(0, 100), config.ZeroMeans("Automatic"),
		config.Desc("Processor for builds on a node", "The part of a node's processor that all its builds together may use, so that its services keep the rest. Automatic: 50% where services run too, 90% on a machine that only builds."))
	setMemory = config.NewInt("build.nodes.memory_percent", 0, group, config.UnitOf("%"), config.Range(0, 100), config.ZeroMeans("Automatic"),
		config.Desc("Memory for builds on a node", "The part of a node's memory that all its builds together may use, so that its services keep the rest. A build that needs more is ended and says so. Automatic: 50% where services run too, 90% on a machine that only builds."))
	setWeight = config.NewInt("build.nodes.weight", 20, group, config.IsAdvanced(), config.Range(1, 10_000),
		config.Desc("Weight of builds on a node", "How much of a busy processor and disk builds get next to services, which have 100 each. While services are idle, builds may use all they are allowed to."))
	setMinDisk = config.NewInt("build.nodes.min_free_disk", 5_000_000_000, group, config.UnitOf("bytes"), config.Range(1<<30, 1<<50),
		config.Desc("Free disk space for a build on a node", "A node with less free space deletes its build caches, and starts no build when that is not enough. A build that runs is ended at half of it, before the disk is full. The server takes no image from a node either when it has less than half of it left."))
	setMinMemory = config.NewInt("build.nodes.min_free_memory", 512<<20, group, config.UnitOf("bytes"), config.IsAdvanced(), config.Range(0, 1<<40),
		config.Desc("Free memory for a build on a node", "A node with less free memory gets no new build until it has more."))
	setIdle = config.NewDuration("build.nodes.idle_timeout", 10*time.Minute, group, config.UnitOf("ms"), config.Range(0, 24*3_600_000),
		config.Desc("Keep BuildKit running on a node", "BuildKit starts on a node with its first build and stops when none came for this long. Its cache stays."))
	setUpload = config.NewInt("build.nodes.upload_max", 10_000_000_000, group, config.UnitOf("bytes"), config.Range(1<<20, 1<<50),
		config.Desc("Largest image from a node", "The most a build on a node may upload to the server. Layers that the server has already do not count."))
	setLogMax = config.NewInt("build.nodes.log_max", 64<<20, group, config.UnitOf("bytes"), config.IsAdvanced(), config.Range(1<<16, 1<<34),
		config.Desc("Longest log from a node", "What a build on a node prints beyond this is not kept. The build goes on."))
	setWait = config.NewDuration("build.nodes.wait", 10*time.Minute, group, config.UnitOf("ms"), config.Range(0, 24*3_600_000),
		config.Desc("Wait for a machine to build on", "How long a build waits while every machine that may build it is away or short of memory. Then one that is short takes it, unless it has less than build.nodes.min_free_memory left, or it fails and says why. A build that waits for others to end is in the queue, for as long as they take."))
	setDetach = config.NewDuration("build.nodes.reconnect_timeout", time.Minute, group, config.UnitOf("ms"), config.IsAdvanced(), config.Range(1000, 3_600_000),
		config.Desc("Wait for a node during a build", "When the connection to a node breaks during a build, the build goes on there for this long and continues when the node is back. Then the next machine builds it, and the node stops."))
	setLook = config.NewDuration("build.nodes.look_interval", 5*time.Second, group, config.UnitOf("ms"), config.IsAdvanced(), config.Range(100, 600_000),
		config.Desc("Look for a free machine", "How often builds that wait look again whether a machine can take them. The end of another build and a node that comes back are noticed at once."))
	// SetBases counts for the code of a fork too, wherever it is built.
	SetBases = config.NewInt("build.nodes.base_images_max", 20, group, config.IsAdvanced(), config.Range(0, 1000),
		config.Desc("Base images to ask about after a build", "How many base images of one build the server looks up at their registries, so that it can say when there is a newer one. It counts where the list could be made up: for a build on a node, and for the code of a fork. The rest is left out."))
	// SetSmart counts on both ways of an image: to the server, and from there to where it runs.
	SetSmart = config.NewBool("build.smart_layer_transfer", true, group, config.ClientVisible(), config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment),
		config.Desc("Smart layer transfer", "Machines send each other only the layers that were built. The layers of a public base image, such as alpine:latest, come from the registry they are from. The server keeps a copy of every layer, so an image works also when its base is gone there. Where that registry cannot be reached, the layers are sent."))
	setRefusals = config.NewInt("build.nodes.audit_refusals", 20, group, config.IsAdvanced(), config.Range(1, 10_000),
		config.Desc("Refused requests in the audit log", "How many requests per hour that a node had no right to are written into the audit log. The rest is only counted in the server's log."))
)

// Machines are the nodes of this Kild (*nodes.Service).
type Machines interface {
	BuildPlaces() ([]nodes.BuildPlace, error)
	Conn(node, name string) component.Conn
	Name(id string) string
}

// Options make a Manager.
type Options struct {
	Config   *config.Resolver
	Log      *slog.Logger
	Registry func() *registry.Registry // images arrive in it. nil: it is off
	Machines Machines
	Dir      string // packed sources; only this package writes there
	// Settings are those of a builder on this server, without what is secret in them.
	Settings func(ctx context.Context, instance string) (json.RawMessage, error)
	// Audit writes down what a machine tried. nil: nobody does.
	Audit func(ctx context.Context, action, node string, meta any)
	// Short says why no build should start on a node now, "" when one may. nil: always.
	Short func(node string) string
	// Cache is the tool cache gateway, where a build's cache folders come from and go to
	// (D470). nil: builds on other machines start with empty ones.
	Cache http.Handler
	// Lists are the Build Lists. nil: every machine that may build does, the server last.
	Lists *Lists
	// Server is what the server's own machine has free: bytes, and processors. nil: nobody knows.
	Server func() (memory int64, cpu float64)
	// Changed hears that a machine has another build, or none any more. nil: nobody listens.
	Changed func(node string)

	free func(dir string) uint64          // tests
	node func(ctx context.Context) string // tests
}

// Manager decides where images are built, and has other machines build them.
type Manager struct {
	o       Options
	refused *gate.Limiter
	unsaid  atomic.Int64 // refused, and in no log

	telling sync.Mutex // before mu: builds that wait hear their news in order
	mu      sync.Mutex
	queue   []*waiting
	here    map[string]int      // builds on the server's own machine, by the builder's instance
	tries   map[string]*try     // by right; the ones that are over stay for keepRights
	full    map[string]fullDisk // machines that had too little disk space, also without their build caches
}

// fullDisk is what a build needed, and what the machine had last said it has: that
// was from before, so only another number says that there is space again.
type fullDisk struct{ need, said uint64 }

// Job is an image that has to be built, on whatever machine.
type Job struct {
	build.IsolatedBuild
	Component, Instance string // the builder
	// Builder is the server's own, which packs the source for other machines.
	Builder builderv1connect.BuilderServiceClient
	// Request is what another machine may get of it: nothing that only works on this server.
	Request  *builderv1.BuildRequest
	Emulate  bool               // build.nodes.emulate
	List     string             // the build list the service chose by itself, "" for what build.list says
	Warm     map[string]float64 // by machine: what its cache is worth for this service, 0 to 1
	Stays    string             // why only this server can build it, "" when others can too
	Progress time.Duration      // how often At hears how much of the image has come. 0: only at the end
	// Server builds it on this server, and Node reads a build from another machine.
	Server func() error
	Node   func(builderv1connect.BuilderServiceClient) error

	src   *source
	slots int  // builds at once of the server's own builder
	asked bool // only asked about (Each): then a wait in the server's own builder is one too
}

// arch is the processor its image is for.
func (j *Job) arch() string { return ArchOf(j.Request) }

// ArchOf is the processor that an image is asked for.
func ArchOf(r *builderv1.BuildRequest) string {
	for _, p := range r.GetPlatforms() {
		if len(p) > len("linux/") {
			return p[len("linux/"):]
		}
	}
	return runtime.GOARCH
}

// New makes a Manager, and deletes the sources that one before it left.
func New(o Options) *Manager {
	if o.free == nil {
		o.free = buildhost.Free
	}
	if o.node == nil {
		o.node = nodes.NodeOf
	}
	m := &Manager{o: o, refused: gate.NewLimiter(10_000), here: map[string]int{}, tries: map[string]*try{}, full: map[string]fullDisk{}}
	if err := os.RemoveAll(o.Dir); err != nil {
		o.Log.Warn("could not delete sources that were packed for builds on nodes. They only take space", "folder", o.Dir, "err", err)
	}
	return m
}

// Offers says whether there is a choice at all: another machine may build, or
// the server may not, or a list keeps it free. Without one everything is as with a
// single machine, also when the nodes could not be read: the server must not stop
// building over that.
func (m *Manager) Offers() bool {
	if m == nil || m.o.Registry() == nil {
		return false
	}
	places, err := m.o.Machines.BuildPlaces()
	return errors.Is(err, nodes.ErrNotYet) || !SetUseServer.Get(m.o.Config, config.Instance) || slices.ContainsFunc(places, func(p nodes.BuildPlace) bool { return nodes.Builds(p.Role) }) || m.o.Lists.spare()
}

// Nothing is the error of a build that no machine took. Its text is all there is to say.
type Nothing struct{ Text string }

func (n *Nothing) Error() string { return n.Text }

// Build has j built by the machine that is right for it, and by the next one when
// it is the machine's fault that nothing came of it. What is wrong with the code
// fails at once: it would fail everywhere.
func (m *Manager) Build(ctx context.Context, j *Job) error {
	if j.Tried == nil {
		j.Tried = map[string]string{}
	}
	defer func() { j.src.remove() }()
	j.slots = m.slots(ctx, j.Instance)
	for {
		c, t, err := m.pick(ctx, j)
		if err != nil {
			return err
		}
		name, trouble := placement.Server, ""
		if t == nil {
			err = func() error {
				defer m.left(j)
				j.at(build.Place{Node: c.Node, Name: name, Arch: runtime.GOARCH, Emulated: c.Emulated, List: c.List.Name, Why: &c.Why})
				j.Log(logmark.Step(building(name, runtime.GOARCH, j.arch())))
				j.why(c)
				return j.Server()
			}()
			if err != nil && connect.CodeOf(err) == connect.CodeUnavailable && m.other(j) {
				trouble = "Its builder does not answer: " + message(err)
			} // with no other machine left, who asked tries again: a builder that starts again answers in a moment
		} else {
			name = t.place.Name
			j.at(t.is(build.Place{List: c.List.Name, Why: &c.Why}))
			j.Log(logmark.Step(building(name, t.place.Arch, j.arch())))
			j.why(c)
			trouble, err = t.run()
		}
		if trouble == "" || ctx.Err() != nil {
			return err
		}
		m.next(j, c.Node, name, trouble)
	}
}

func (j *Job) at(p build.Place) {
	if j.At != nil {
		j.At(p)
	}
}

// why says in the log which list picked the machine, once somebody made one.
func (j *Job) why(c Choice) {
	if j.On != "" {
		j.Log("This machine was chosen for this build")
		return
	}
	if j.List != "" && c.List.ID != "" && c.List.ID != j.List && !strings.EqualFold(c.List.Name, j.List) {
		j.Log("Note: there is no build list " + nodes.Clean(j.List, 64) + " any more, so this service builds by " + c.List.Name + ". Pick another one in its Build settings")
	}
	if c.List.Revision > 0 {
		j.Log("Build list " + c.List.Name + ": " + c.Why.Reason)
	}
}

// slots are the builds the server's own builder does at once.
func (m *Manager) slots(ctx context.Context, instance string) int {
	var c struct {
		MaxParallel int `json:"maxParallel"`
	}
	if m.o.Settings != nil {
		raw, err := m.o.Settings(ctx, instance)
		if err == nil {
			err = json.Unmarshal(raw, &c)
		}
		if err != nil { // then its own queue keeps them apart
			m.o.Log.Warn("how many builds the server's builder does at once could not be read", "builder", instance, "err", err)
		}
	}
	return c.MaxParallel
}

// left says that a build on the server's own machine is over.
func (m *Manager) left(j *Job) {
	m.mu.Lock()
	if m.here[j.Instance]--; m.here[j.Instance] <= 0 {
		delete(m.here, j.Instance)
	}
	m.mu.Unlock()
	m.assign()
}

// next writes down why a machine did not manage it.
func (m *Manager) next(j *Job, node, name, why string) {
	j.Tried[node] = why
	j.Log(logmark.Color("yellow", capital(named(name))+" did not build it. "+why))
	m.o.Log.Info("a build goes to the next machine", "build", j.Deployment, "node", node, "why", why)
}

// other says whether a machine that was not tried could take it now.
func (m *Manager) other(j *Job) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	tried := map[string]string{placement.Server: "."}
	for n, why := range j.Tried {
		tried[n] = why
	}
	c := m.decide(j, tried, false)
	return c.Node != "" || c.Busy
}

// Choice is where a build goes, and by which list.
type Choice struct {
	placement.BuildChoice
	List BuildList
}

// Choice is where j would be built if it started now, and why. With draft it is by
// that list, which need not be saved.
func (m *Manager) Choice(ctx context.Context, j *Job, draft *BuildList) Choice {
	if m.o.Lists != nil {
		_ = m.o.Lists.ready(ctx) // decide says why not
	}
	j.slots = m.slots(ctx, j.Instance)
	m.mu.Lock()
	defer m.mu.Unlock()
	if draft != nil {
		return m.by(*draft, j, j.Tried, false)
	}
	return m.decide(j, j.Tried, false)
}

// Each is what would become of j on each machine if somebody chose that one, by
// its id. j is asked as an admin may: a machine for services only is no reason.
func (m *Manager) Each(ctx context.Context, j *Job) map[string]Choice {
	j.slots = m.slots(ctx, j.Instance)
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]Choice{}
	j.On, j.Anyway, j.asked = placement.Server, true, true
	for _, x := range m.machines(j, false) {
		j.On = x.ID
		out[x.ID] = m.decide(j, nil, false)
	}
	return out
}

// decide picks the machine for j by the list it has now. Callers hold mu.
func (m *Manager) decide(j *Job, tried map[string]string, late bool) Choice {
	if m.o.Lists == nil || j.On != "" {
		return m.by(BuildList{}, j, tried, late)
	}
	l, err := m.o.Lists.of(j.Chain, j.List)
	if err != nil {
		return Choice{BuildChoice: placement.BuildChoice{Soon: true, Why: placement.Why{Looked: []placement.Look{}, Reason: err.Error()}}}
	}
	return m.by(l, j, tried, late)
}

func (m *Manager) by(l BuildList, j *Job, tried map[string]string, late bool) Choice {
	r := placement.BuildRequest{Arch: j.arch(), Emulate: j.Emulate, Memory: int64(setMinMemory.Get(m.o.Config, config.Instance)), Tried: tried, On: j.On}
	if m.o.Lists != nil && j.On == "" {
		r.List = m.o.Lists.Rule(l)
	}
	if j.On != "" && j.On != placement.Server { // not known yet is not gone
		if _, err := m.o.Machines.BuildPlaces(); err != nil {
			return Choice{BuildChoice: placement.BuildChoice{Soon: errors.Is(err, nodes.ErrNotYet), Why: placement.Why{Looked: []placement.Look{}, Reason: capital(err.Error())}}}
		}
	}
	machines := m.machines(j, late)
	if l.Cache == CacheShare { // whoever built it last, the others have half of that
		most := 0.0
		for _, x := range machines {
			most = max(most, x.Warm)
		}
		for i := range machines {
			machines[i].Warm = max(machines[i].Warm, most*setSharedWorth.Get(m.o.Config, config.Instance))
		}
	}
	if r.List.Made() || j.asked { // the one everybody starts with leaves the server's queue to its builder
		server := &machines[0]
		server.AtOnce = j.slots
		if m.o.Server != nil {
			server.MemoryFree, server.CPUFree = m.o.Server()
		}
	}
	return Choice{placement.DecideBuild(r, machines), l}
}

// machines are all of them as the choice sees them. late: it waited long enough for memory
// to come back. Callers hold mu.
func (m *Manager) machines(j *Job, late bool) []placement.BuildMachine {
	// How much is left changes all the time, and a build that waits writes down every new reason.
	short := func(node string) bool { return !late && m.o.Short != nil && m.o.Short(node) != "" }
	server := placement.BuildMachine{ID: placement.Server, Name: placement.Server, Arch: runtime.GOARCH, MemoryFree: -1, Running: m.here[j.Instance], Warm: j.Warm[placement.Server]}
	if !SetUseServer.Get(m.o.Config, config.Instance) && (!j.Anyway || j.On != placement.Server) {
		server.Out = "It does not build (build.nodes.use_server)"
	}
	places, err := m.o.Machines.BuildPlaces()
	switch {
	case errors.Is(err, nodes.ErrNotYet):
		server.Out, server.Soon = "Which machines there are is still being read from the database", true
	case err != nil && server.Out != "":
		server.Out += ". " + err.Error()
	}
	out := []placement.BuildMachine{server}
	running := map[string]int{}
	for _, t := range m.tries {
		if !t.over {
			running[t.place.ID]++
		}
	}
	for _, p := range places {
		b := placement.BuildMachine{ID: p.ID, Name: p.Name, Arch: p.Arch, Only: p.Role == nodes.RoleBuilds, Out: p.Out, Soon: p.Away, Running: running[p.ID],
			AtOnce: setAtOnce.Get(m.o.Config, config.Instance), MemoryFree: p.MemoryFree, CPUFree: p.CPUFree, Warm: j.Warm[p.ID]}
		disk, full := m.full[p.ID]
		if full && p.DiskFree >= disk.need && p.DiskFree != disk.said {
			delete(m.full, p.ID)
			full = false
		}
		switch {
		case !nodes.Builds(p.Role) && (!j.Anyway || j.On != p.ID):
			b.Out, b.Soon = "It is for services only", false
		case m.o.Registry() == nil:
			b.Out, b.Soon = "Kild's own registry is off, where its images would go", false
		case j.Stays != "": // whatever else is in the way
			b.Out, b.Soon = "Only the server can build this: "+j.Stays, false
		case b.Out != "":
		case full:
			b.Out = fmt.Sprintf("Its disk has less free space than a build needs: %s (build.nodes.min_free_disk)", size(disk.need))
		case short(p.ID): // it comes back, so it is worth a wait
			b.Out, b.Soon, b.Short = "It is short of memory", true, true
		}
		out = append(out, b)
	}
	if out[0].Out == "" && slices.ContainsFunc(out, func(b placement.BuildMachine) bool { return b.ID != out[0].ID && b.Out == "" && b.Arch == out[0].Arch }) && short("") {
		out[0].Out, out[0].Soon, out[0].Short = "It is short of memory", true, true // alone it waits by itself (deploy.WaitForMemory)
	}
	return out
}

// ---- the queue ----

// waiting is a build that has no machine yet.
type waiting struct {
	j     *Job
	since time.Time // that no machine could take it, although one may soon
	late  bool      // that took build.nodes.wait once: being short of memory keeps no machine from it any more
	said  string
	got   chan offer // one, once
}

// offer is what became of the wait: a machine, or none and why.
type offer struct {
	Choice
	t *try // on another machine
}

// pick waits until j has a machine. t is nil on the server's own. On another one
// it counts as a build from then on, until run or drop.
func (m *Manager) pick(ctx context.Context, j *Job) (c Choice, t *try, err error) {
	w := &waiting{j: j, got: make(chan offer, 1)}
	m.mu.Lock()
	m.queue = append(m.queue, w)
	m.mu.Unlock()
	m.assign()
	look := time.NewTicker(setLook.Get(m.o.Config, config.Instance))
	defer look.Stop()
	for {
		select {
		case o := <-w.got:
			if o.Node == "" {
				return o.Choice, nil, m.nothing(j, o.Choice)
			}
			return o.Choice, o.t, nil
		case <-look.C:
			m.assign()
		case <-ctx.Done():
			m.mu.Lock()
			m.queue = slices.DeleteFunc(m.queue, func(x *waiting) bool { return x == w })
			m.mu.Unlock()
			select {
			case o := <-w.got: // it got one at this moment
				if o.t.drop(); o.Node == placement.Server {
					m.left(j)
				}
			default:
				m.assign() // those behind it move up
			}
			return c, nil, ctx.Err()
		}
	}
}

// Kick looks at once whether a build that waits can start: a machine changed.
// It returns before that, as who tells it may hold a lock.
func (m *Manager) Kick() {
	if m != nil {
		go m.assign()
	}
}

// assign gives the builds that wait their machines, and writes down whose turn that was.
func (m *Manager) assign() {
	for list := range m.give() {
		m.o.Lists.keep(list)
	}
}

// give does it, first come first served. One that waits for a busy machine keeps no
// later one from another machine. turns are the lists where a turn was taken.
func (m *Manager) give() (turns map[string]bool) {
	m.telling.Lock()
	defer m.telling.Unlock()
	if m.o.Lists != nil { // here, as it may ask the database
		ctx, cancel := context.WithTimeout(context.Background(), setLook.Get(m.o.Config, config.Instance))
		_ = m.o.Lists.ready(ctx) // a build that waits says why not
		cancel()
	}
	type news struct {
		w    *waiting
		text string
	}
	var say []news
	turns = map[string]bool{}
	m.mu.Lock()
	ahead := map[string]int{}
	still := m.queue[:0]
	for _, w := range m.queue {
		over := !w.since.IsZero() && time.Since(w.since) >= setWait.Get(m.o.Config, config.Instance)
		w.late = w.late || over
		c := m.decide(w.j, w.j.Tried, w.late)
		text := ""
		switch {
		case c.Node != "":
			if c.List.Strategy == placement.BuildTurns && !slices.Contains(c.List.Fallbacks, c.Node) { // the pool goes on where it was
				m.o.Lists.had(c.List.ID, c.Node)
				turns[c.List.ID] = true
			}
			w.got <- offer{c, m.start(w.j, c.Node)}
			continue
		case c.Busy:
			ahead[c.Next]++
			text = "Waiting for " + named(m.o.Machines.Name(c.Next)) + ": " + humanize.Ordinal(ahead[c.Next]) + " in the queue"
			w.since = time.Time{}
		case c.Soon && !over:
			if w.since.IsZero() {
				w.since = time.Now()
			}
			text = "Waiting for a machine to build on. " + sentence(c.Why.Reason)
		default:
			w.got <- offer{Choice: c}
			continue
		}
		still = append(still, w)
		if text != w.said {
			w.said = text
			say = append(say, news{w, text})
		}
	}
	clear(m.queue[len(still):])
	m.queue = still
	m.mu.Unlock()
	for _, n := range say { // outside the lock: who hears it may ask something here
		n.w.j.at(build.Place{Wait: n.text})
		n.w.j.Log(n.text)
	}
	return turns
}

// start makes the try of j on a machine, nil on the server's own. Callers hold mu.
func (m *Manager) start(j *Job, node string) *try {
	if node == placement.Server {
		m.here[j.Instance]++
		return nil
	}
	t := &try{m: m, j: j, place: m.place(node), right: rand.Text() + rand.Text(),
		build: Running{node, j.Deployment, cmp.Or(j.Name, j.Deployment), j.Project, j.Environment, j.Service}}
	m.tries[t.right] = t
	return t
}

// place is what is known of a machine now.
func (m *Manager) place(node string) nodes.BuildPlace {
	places, _ := m.o.Machines.BuildPlaces()
	if i := slices.IndexFunc(places, func(p nodes.BuildPlace) bool { return p.ID == node }); i >= 0 {
		return places[i]
	}
	return nodes.BuildPlace{ID: node, Name: m.o.Machines.Name(node)}
}

// ---- for the pages ----

// Running is a build on another machine.
type Running struct {
	Node, Deployment, Name, Project, Environment, Service string
}

// Running lists the builds on other machines, by nobody's order.
func (m *Manager) Running() []Running {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Running
	for _, t := range m.tries {
		if !t.over {
			out = append(out, t.build)
		}
	}
	slices.SortFunc(out, func(a, b Running) int { return cmp.Compare(a.Deployment, b.Deployment) })
	return out
}

// Here is how many builds the server's own machine has of those that came through here.
func (m *Manager) Here() (n int) {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range m.here {
		n += k
	}
	return n
}

// Lists are the Build Lists, nil without a data directory.
func (m *Manager) Lists() *Lists {
	if m == nil {
		return nil
	}
	return m.o.Lists
}

func (m *Manager) changed(node string) {
	if m.o.Changed != nil {
		m.o.Changed(node)
	}
}

var errEvicted = errors.New("the machine is being emptied")

// Evict ends the builds on a machine. They start again on the next one.
func (m *Manager) Evict(node string) (n int) {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.tries {
		if t.place.ID == node && t.cancel != nil {
			t.cancel(errEvicted)
			n++
		}
	}
	return n
}
