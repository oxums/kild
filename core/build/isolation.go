package build

// Builds in a microVM (D359): BuildKit runs in a VM of its own, started for one
// build and gone after it. The builder reaches it through a unix socket that
// this file serves. The VM reaches the outside through a network of its own,
// and Kild's registry through registry_gate.go.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/dustin/go-humanize"

	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/registry"
	buildcachev1 "github.com/oxums/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/oxums/kild/gen/kild/builder/v1"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	"github.com/oxums/kild/gen/kild/container/v1/containerv1connect"
	networkv1 "github.com/oxums/kild/gen/kild/network/v1"
	"github.com/oxums/kild/gen/kild/network/v1/networkv1connect"
)

// Values of builder.isolation.
const (
	inContainer = "container"
	inMicroVM   = "microvm"
)

var (
	buildScopes = config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)
	buildGroup  = config.GroupOf("Builders")

	setIsolation = config.NewEnum("builder.isolation", inContainer, []string{inContainer, inMicroVM}, buildScopes, buildGroup,
		config.Desc("Where builds run", "container: in the BuildKit all builds of this machine share, on its kernel. microvm: each build gets a BuildKit in a microVM of its own, with its own kernel, that is gone after it. "+
			"It starts with an empty BuildKit, so only the build cache makes it faster. Needs KVM and the MicroVMs component (c/microvm); without them the build fails and never runs in a container instead. When the whole server asks for a microVM, a workspace or project cannot undo it."))
	setUntrusted = config.NewEnum("builder.isolation.untrusted", inContainer, []string{inContainer, inMicroVM}, buildScopes, buildGroup,
		config.Desc("Where builds of forks run", "The same for code nobody on the team wrote: previews of pull requests from forks. The stricter of this and builder.isolation counts, and a workspace or project cannot undo what the whole server asks for. In a microVM such a build gets no login of a registry, no key of a cache and no pull-through cache, so it gets base images itself."))
	setImage = config.NewString("builder.microvm.image", "docker.io/moby/buildkit:v0.35.2@sha256:806a47f64ca083ba5729962932a9a5221cce2caf09948e20e671161835091f0c", buildGroup, config.IsAdvanced(),
		config.Desc("BuildKit image for microVMs", "What a build's microVM starts from. Keep it on the version the builders use, and pinned by its digest."))
	setMemory = config.NewInt("builder.microvm.memory", 4<<30, buildScopes, buildGroup, config.UnitOf("bytes"), config.Range(512<<20, 1<<40),
		config.Desc("Memory of a build's microVM", "What BuildKit and all steps of one build in a microVM have together, where builder.limits.memory is not set. With that one set, it counts for builds in microVMs too and this one does not. A build that needs more fails and says so. No build gets more than builder.microvm.max_memory, which is the whole server's."))
	setMaxMemory = config.NewInt("builder.microvm.max_memory", 60, buildGroup, config.UnitOf("%"), config.Range(1, 100),
		config.Desc("Memory for builds in microVMs", "The most of this machine's memory the microVMs of all builds may have together, counted at their full size. A build that does not fit waits for others to end, and one that asks for more than this for itself (builder.limits.memory, or builder.microvm.memory without it) fails and says so."))
	setMaxUpload = config.NewInt("builder.microvm.max_upload", 20<<30, buildGroup, config.IsAdvanced(), config.UnitOf("bytes"), config.Range(0, 1<<50), config.ZeroMeans("No limit"),
		config.Desc("What a build in a microVM may push", "The most one build may send to Kild's registry: its image and its build cache. Every step of a build can reach the registry, so without a limit one build could fill this machine's disk. 0: no limit."))
	setCPU = config.NewFloat("builder.microvm.cpu", 2, buildScopes, buildGroup, config.UnitOf("vCPU"), config.Range(0.25, 256), config.StepOf(0.25),
		config.Desc("CPU of a build's microVM", "How many vCPUs one build in a microVM has, where builder.limits.cpu is not set. With that one set, it counts for builds in microVMs too and this one does not."))
	setPids = config.NewInt("builder.microvm.pids", 16384, buildScopes, buildGroup, config.IsAdvanced(), config.Range(256, 4_000_000),
		config.Desc("Processes in a build's microVM", "The most processes and threads one build may have at a time."))
	setStart = config.NewDuration("builder.microvm.start_timeout", 5*time.Minute, buildGroup, config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 3_600_000),
		config.Desc("Starting a build's microVM", "How long BuildKit may take to answer in its microVM. The first build also fetches its image in this time."))
	setStop = config.NewDuration("builder.microvm.stop_timeout", 30*time.Second, buildGroup, config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 600_000),
		config.Desc("Removing a build's microVM", "How long a build waits for its microVM and its network to be removed. What is left after it is removed later (builder.microvm.sweep_interval)."))
	setSweep = config.NewDuration("builder.microvm.sweep_interval", time.Minute, buildGroup, config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 86_400_000),
		config.Desc("Looking for left microVMs", "How often Kild removes microVMs and networks of builds that ended without it, such as when the server was stopped in the middle of one."))
	setConnections = config.NewInt("builder.microvm.registry_connections", 4, buildGroup, config.IsAdvanced(), config.Range(1, 64),
		config.Desc("Connections waiting for the registry", "How many connections from a build's microVM to Kild's registry are picked up at the same moment. It does not limit how many are open."))
)

// LabelBuild marks the microVM of a build with its deployment.
const LabelBuild = "kild.build"

// The registry's own setting for the same thing.
const idleKey = "registry.http.idle_timeout"

const (
	vmPrefix   = "bld" // of the VM's id, which is its network's too
	vmSocket   = "/run/buildkit/buildkitd.sock"
	vmRoot     = "/var/lib/buildkit"
	vmTOML     = "/etc/buildkit/buildkitd.toml"
	vmAWS      = "/etc/buildkit/aws-credentials"
	vmPoll     = 100 * time.Millisecond
	maxSunPath = 100 // a unix socket's path is at most 107 bytes
	// kild-init passes 80 connections on at most and BuildKit's headers are
	// small, so only a VM whose kernel was taken over gets to these.
	maxGateConns  = 128
	maxGateHeader = 64 << 10
)

// IsolationComponents is what an Isolator needs of deploy.Components.
type IsolationComponents interface {
	Host
	Container(id string) (containerv1connect.ContainerServiceClient, error)
	Network(id string) (networkv1connect.NetworkServiceClient, error)
	Instances(ctx context.Context, kind string) ([]*domain.ComponentInstance, error)
}

// Isolator starts microVMs for builds.
type Isolator struct {
	Config *config.Resolver
	Comps  IsolationComponents
	Dir    string // where the sockets are, only for the user kild runs as
	Log    *slog.Logger
	// Registry is the embedded registry and its login. nil handler: it is off.
	Registry func() (h http.Handler, user, password string)
	// Egress is the project's egress policy. An error fails the build.
	Egress func(ctx context.Context, projectID, envID string) (*networkv1.EgressPolicy, error)
	// Memory is how much this machine has in all, 0 when that is not known.
	Memory func() uint64

	mu    sync.Mutex
	owned map[string]uint64 // ids of the VMs this process has, and the memory of each
	queue []string          // ids of the builds that wait for memory, the first one first
}

// IsolatedBuild is one build that gets a microVM, or a machine (core/buildnodes).
type IsolatedBuild struct {
	Deployment, Project, Environment string
	Service                          string   // the resource it is for, "" when it is for none
	ImageRef                         string   // where its image goes
	Repository                       string   // what all of Kild's images are under: "127.0.0.1:5100/kild"
	Reads                            []string // more images in Kild's registry it may read
	Untrusted                        bool
	Cache                            *buildcachev1.CacheDescriptors
	Chain                            config.Chain
	Log                              func(line string)

	// Only for the choice of a machine, D414. Each may be unset.
	Name    string                   // of what is built, for people
	Secrets []*builderv1.SecretMount // the ones another machine may get. No others are sent
	List    string                   // the build list it has by its own choice, "" for what build.list says
	On      string                   // the machine somebody chose for this build, "" for what the list says
	Anyway  bool                     // an admin chose it although it is for services only
	Share   bool                     // another machine reads and writes the caches of Cache that are in Kild's registry
	Tried   map[string]string        // machines that did not manage it and why, kept over the tries of one build
	At      func(Place)              // hears where it is; from any goroutine
}

// Place is where a build is.
type Place struct {
	Wait     string // it has no machine yet, and why
	Node     string // "server": this one
	Name     string // of the machine
	Arch     string // its processor (GOARCH)
	Emulated bool   // the image is for another one
	// Sent of the Size bytes that are known of have come back from another machine. Done: all have.
	Sent, Size int64
	Done       bool
	// With Done: bytes that were not sent, and the registries they came from.
	Saved     int64
	SavedFrom string
	// With Node: the build list that picked it, "" when somebody did, and why.
	List string
	Why  *placement.Why
}

// IsolationFor says whether a build has to run in a microVM, and which setting
// asks for it. What the whole server asks for holds: whoever manages a project
// can ask for more there, and not for less.
func IsolationFor(cfg *config.Resolver, chain config.Chain, untrusted bool) (setting string, vm bool) {
	for _, c := range []config.Chain{config.Instance, chain} {
		if setIsolation.Get(cfg, c) == inMicroVM {
			return setIsolation.Key, true
		}
		if untrusted && setUntrusted.Get(cfg, c) == inMicroVM {
			return setUntrusted.Key, true
		}
	}
	return "", false
}

// CheckIsolation is an error when it cannot be told what the settings of a
// build ask for. Where the database does not answer, or holds something else
// than the two values, the resolver goes on with the next layer. That is right
// for every other setting, but here a build that has to be in a microVM would
// run beside everything else. chain names every scope, the workspace too;
// stored reads what they have set (store.Store.ListOverrides).
func CheckIsolation(ctx context.Context, cfg *config.Resolver, chain config.Chain, stored func(context.Context, []config.Ref) ([]config.Override, error)) error {
	unread := func(err error) error { // for a moment: worth another try
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("whether this build has to run in a microVM could not be read, so nothing was built: %w. Try again", err))
	}
	rows, err := stored(ctx, chain)
	if err != nil {
		return unread(err)
	}
	for _, key := range []string{setIsolation.Key, setUntrusted.Key} {
		d, _ := config.Lookup(key)
		unknown := func(where, value, fix string) error {
			return refuse("%s is %s %s, and this version of Kild knows %s and %s only. It could ask for a microVM, so nothing was built. %s", key, value, where, inContainer, inMicroVM, fix)
		}
		if bad := cfg.Refused(d); len(bad) > 0 {
			return unknown("in "+bad[0].Where, fmt.Sprintf("%q", fmt.Sprint(bad[0].Value)), "Correct it there and restart kild")
		}
		locked := cfg.Resolve(key, config.Instance).Locked != ""
		for _, o := range rows {
			if o.Key != key || locked && o.Scope == config.ScopeInstance {
				continue
			}
			v, err := d.Normalize(o.Value)
			if err != nil {
				at, scope := "for the whole server", ""
				if o.Scope != config.ScopeInstance {
					at, scope = "for the "+string(o.Scope)+" "+o.ID, " --scope "+string(o.Scope)+" --id "+o.ID
				}
				return unknown(at, string(o.Value), "Set it again: kild config set "+key+" "+inMicroVM+scope)
			}
			if cfg.Resolve(key, config.Chain{o.Ref}).Value != v {
				return unread(errors.New("the setting " + key + " did not answer"))
			}
		}
	}
	return nil
}

// WayOut is the last sentence of every refusal: how to build without a microVM.
func WayOut(setting string, untrusted bool) string {
	s := "To build without one: kild config set " + setting + " " + inContainer + " (or where the project sets it). Builds then share this machine's kernel with everything on it"
	if untrusted {
		return s + ", and this code comes from a fork, so nobody on the team wrote it"
	}
	return s
}

// Isolated is the microVM of one build. Close ends it.
type Isolated struct {
	ID      string // new for every try, so a builder never replays the try before
	Address string // for BuildRequest.isolation

	i      *Isolator
	b      IsolatedBuild
	c      containerv1connect.ContainerServiceClient
	net    networkv1connect.NetworkServiceClient
	handle string
	limits Limits
	reg    *registryGate
	sock   net.Listener
	ctx    context.Context // ends with the VM: every connection to it hangs on it
	cancel context.CancelFunc
	once   sync.Once
}

// refuse is an error that trying again does not change.
func refuse(format string, a ...any) error {
	return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(format, a...))
}

// said is a component's error with what was being done, and its code.
func said(doing string, err error) error {
	return connect.NewError(connect.CodeOf(err), fmt.Errorf("%s: %s", doing, message(err)))
}

func message(err error) string {
	if ce := new(connect.Error); errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

// Start boots a VM for b and returns when BuildKit answers in it.
func (i *Isolator) Start(ctx context.Context, b IsolatedBuild) (_ *Isolated, err error) {
	host, port, err := i.registryPort()
	if err != nil {
		return nil, err
	}
	id, err := i.instance(ctx)
	if err != nil {
		return nil, err
	}
	c, err := i.Comps.Container(id)
	if err != nil {
		return nil, said("reach the MicroVMs component "+id, err)
	}
	limits, err := i.LimitsFor(b.Chain)
	if err != nil {
		return nil, err
	}
	v := &Isolated{ID: domain.NewID(vmPrefix), i: i, b: b, c: c, limits: limits}
	// Its own context: a cancelled build still has to be put away in order.
	v.ctx, v.cancel = context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, v.cancel) // while it starts
	defer func() {
		if err != nil || !stop() {
			err = cmp.Or(ctx.Err(), err)
			v.Close()
		}
	}()
	if err := i.room(ctx, v); err != nil {
		return nil, err
	}
	began := time.Now()
	if v.sock, v.Address, err = i.listen(v.ID); err != nil {
		return nil, err
	}
	join, err := v.attach(ctx)
	if err != nil {
		return nil, err
	}
	spec := v.spec(host, join)
	res, err := c.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: spec}))
	if err != nil {
		return nil, said("start the build's microVM", err)
	}
	v.handle = res.Msg.GetWorkload().GetHandle()
	v.serveRegistry(port)
	if err := v.ready(ctx); err != nil {
		return nil, err
	}
	go v.serveSocket()
	b.Log(fmt.Sprintf("Building in a microVM (%g vCPUs, %s), ready in %.1f s", float64(spec.Resources.CpuMillis)/1000, size(spec.Resources.MemoryBytes), time.Since(began).Seconds()))
	for _, n := range limits.Notes {
		b.Log("Note: " + n)
	}
	return v, nil
}

// MaxMemory is what the VMs of all builds may have together, 0 when nobody
// knows what this machine has.
func (i *Isolator) MaxMemory() uint64 {
	if i.Memory == nil {
		return 0
	}
	return i.Memory() * uint64(setMaxMemory.Get(i.Config, config.Instance)) / 100 &^ (1<<20 - 1) //nolint:gosec // 1 to 100
}

// LimitsFor is the size of a build's VM. A project sets it, and the server
// says how much there is to have.
func (i *Isolator) LimitsFor(chain config.Chain) (Limits, error) {
	m := Machine{CPUMillis: uint32(runtime.NumCPU() * 1000)} //nolint:gosec // a machine's processors
	if i.Memory != nil {
		m.MemoryBytes = i.Memory()
	}
	l, err := LimitsFor(i.Config, chain, m, true)
	if err != nil {
		return l, err
	}
	want, limit := l.Memory.Value, i.MaxMemory()
	if limit == 0 || want <= limit {
		return l, nil
	}
	if !l.Memory.set { // nobody asked for that much, and this is a small machine
		l.Memory.Value = limit
		return l, nil
	}
	pct, more := setMaxMemory.Get(i.Config, config.Instance), ""
	if need := want*100/i.Memory() + 1; need <= 100 {
		more = fmt.Sprintf(", or let builds have more: kild config set %s %d", setMaxMemory.Key, need)
	}
	return Limits{}, refuse("the build asks for a microVM with %s (%s), and the microVMs of all builds may have %s together, %d%% of this machine's memory (%s). Ask for less where the project sets it, for example %s%s",
		size(want), l.Memory.Key, size(limit), pct, setMaxMemory.Key, l.Memory.command(limit), more)
}

// room waits until v's memory fits beside the VMs of the other builds, first
// come, first served, and owns v from then on.
func (i *Isolator) room(ctx context.Context, v *Isolated) error {
	i.mu.Lock()
	i.queue = append(i.queue, v.ID)
	i.mu.Unlock()
	for tries := 1; ; tries++ {
		limit := i.MaxMemory()
		i.mu.Lock()
		var used uint64
		for _, m := range i.owned {
			used += m
		}
		mine := i.queue[0] == v.ID && (limit == 0 || used == 0 || used+v.limits.Memory.Value <= limit)
		if mine {
			if i.owned == nil {
				i.owned = map[string]uint64{}
			}
			i.owned[v.ID] = v.limits.Memory.Value
		}
		if mine || ctx.Err() != nil {
			i.queue = slices.DeleteFunc(i.queue, func(id string) bool { return id == v.ID })
		}
		i.mu.Unlock()
		if mine || ctx.Err() != nil {
			return ctx.Err()
		}
		if tries == 3 { // not for builds that only started at the same moment
			v.b.Log(fmt.Sprintf("Waiting for other builds: their microVMs have %s of the %s that builds may have together (%s), and this one needs %s", size(used), size(limit), setMaxMemory.Key, size(v.limits.Memory.Value)))
		}
		nap(ctx, vmPoll)
	}
}

func (i *Isolator) disown(id string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.owned, id)
}

func (i *Isolator) owns(id string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	_, ok := i.owned[id]
	return ok
}

// registryPort is where a build expects the registry, which in the VM is the
// gate. It refuses a registry the VM could reach without the gate.
func (i *Isolator) registryPort() (host string, port uint32, err error) {
	host = registry.RefHost(i.Config)
	name, p, err := net.SplitHostPort(host)
	n, perr := strconv.ParseUint(p, 10, 16)
	if err != nil || perr != nil || name != "127.0.0.1" && name != "localhost" {
		return "", 0, refuse("a build in a microVM reaches Kild's registry as 127.0.0.1, and registry.listen is %s. Set it back (kild config set registry.listen 127.0.0.1:5100) and restart kild", host)
	}
	listen, _ := i.Config.Resolve("registry.listen", config.Instance).Value.(string)
	if _, user, _ := i.Registry(); user == "" && !strings.HasPrefix(listen, name+":") {
		return "", 0, refuse("Kild's registry listens on %s without a login, so a build in a microVM could go around its limits and read or replace every image. "+
			"Keep it on this machine (kild config set registry.listen 127.0.0.1:%d) or give it a login (registry.auth.username and registry.auth.password), then restart kild", listen, n)
	}
	return host, uint32(n), nil
}

// instance is the c/microvm instance of the server's own machine: the builder
// and the registry are there too.
func (i *Isolator) instance(ctx context.Context) (string, error) {
	list, err := i.Comps.Instances(ctx, "c")
	if err != nil {
		return "", said("look for the MicroVMs component", err)
	}
	var pick *domain.ComponentInstance
	off := false
	for _, ci := range list {
		if ci.Component != "c/microvm" {
			continue
		}
		if !ci.Enabled {
			off = true
		} else if pick == nil || ci.IsDefault {
			pick = ci
		}
	}
	switch {
	case pick == nil && off:
		return "", refuse("the MicroVMs component (c/microvm) is turned off. Turn it on in Settings, Components")
	case pick == nil:
		return "", refuse("there is no MicroVMs component (c/microvm) on this server. Add it in Settings, Components. It needs a machine with KVM (/dev/kvm)")
	}
	for _, s := range i.Comps.List() {
		if s.ID == pick.ID && (s.State == component.StateDegraded || s.State == component.StateStopped) {
			return "", refuse("the MicroVMs component %s is %s: %s. Settings, Components shows its checks and how to fix them", cmp.Or(pick.Name, pick.ID), s.State, cmp.Or(s.Reason, s.LastError, "it gave no reason"))
		}
	}
	return pick.ID, nil
}

// listen makes the socket the builder connects to.
func (i *Isolator) listen(id string) (net.Listener, string, error) {
	p := filepath.Join(i.Dir, id[len(id)-12:]+".sock") // the random end of the id: paths of sockets are short
	if len(p) > maxSunPath {
		return nil, "", refuse("the path of the build's socket, %s, is %d bytes, and a unix socket takes about %d. Move Kild's data directory to a shorter path, such as /var/lib/kild", p, len(p), maxSunPath)
	}
	if err := os.MkdirAll(i.Dir, 0o700); err != nil {
		return nil, "", refuse("make the directory of the build's socket: %w. The user kild runs as has to be able to write there", err)
	}
	l, err := net.Listen("unix", p)
	if err != nil {
		return nil, "", refuse("make the build's socket: %w", err)
	}
	if err := os.Chmod(p, 0o600); err != nil { // the directory keeps others out until then
		_ = l.Close()
		return nil, "", refuse("make the build's socket private: %w", err)
	}
	return l, "unix://" + p, nil
}

// attach gives the VM a network of its own, with nothing else in it, and the
// project's egress policy.
func (v *Isolated) attach(ctx context.Context) (*containerv1.NetworkJoin, error) {
	n, err := v.i.network(ctx)
	if err != nil {
		return nil, err
	}
	var egress *networkv1.EgressPolicy
	if v.i.Egress != nil {
		if egress, err = v.i.Egress(ctx, v.b.Project, v.b.Environment); err != nil {
			return nil, refuse("the project's egress policy cannot be applied to the build: %w", err)
		}
	}
	if egress.GetAllowlist() { // never an open network instead
		caps, err := n.GetCapabilities(ctx, connect.NewRequest(&networkv1.GetCapabilitiesRequest{}))
		if err != nil {
			return nil, said("ask the network what it enforces", err)
		}
		if !caps.Msg.GetCapabilities().GetEgressAllowlist() {
			return nil, refuse("the project has an egress allow-list, and the network component does not support one. Use net/bridge, or remove the list in the project's egress settings")
		}
	}
	v.net = n // from here on there is something to remove
	ens, err := n.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{
		Id: v.ID, ProjectId: v.b.Project, EnvironmentId: v.b.Environment, Ipv4: true}}))
	if err != nil {
		return nil, said("make the build's network", err)
	}
	name := strings.ReplaceAll(v.ID, "_", "-") // hostnames have no "_"
	att, err := n.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: v.ID, WorkloadId: v.ID, Aliases: []string{name},
		Kind: networkv1.AttachmentKind_ATTACHMENT_KIND_NETNS, Egress: egress}))
	if err != nil {
		return nil, said("attach the build's network", err)
	}
	join := &containerv1.NetworkJoin{NetnsPath: att.Msg.GetAttachment().GetNetnsPath(), Hostname: name}
	nw := ens.Msg.GetNetwork()
	for _, dns := range []string{nw.GetDns(), nw.GetGatewayIpv4(), nw.GetGatewayIpv6()} {
		if dns != "" {
			join.DnsServers = append(join.DnsServers, dns)
			if dns == nw.GetDns() {
				break
			}
		}
	}
	return join, nil
}

// network is the network component: the default one, or the only enabled one.
func (i *Isolator) network(ctx context.Context) (networkv1connect.NetworkServiceClient, error) {
	list, err := i.Comps.Instances(ctx, "net")
	if err != nil {
		return nil, said("look for the network component", err)
	}
	list = slices.DeleteFunc(slices.Clone(list), func(ci *domain.ComponentInstance) bool { return !ci.Enabled })
	k := slices.IndexFunc(list, func(ci *domain.ComponentInstance) bool { return ci.IsDefault })
	if k < 0 && len(list) == 1 {
		k = 0
	}
	if k < 0 {
		return nil, refuse("a build in a microVM needs a network, and no network component is the default one. Add net/bridge in Settings, Components, or make one the default")
	}
	n, err := i.Comps.Network(list[k].ID)
	if err != nil {
		return nil, said("reach the network component "+list[k].ID, err)
	}
	return n, nil
}

func (v *Isolated) spec(registryHost string, join *containerv1.NetworkJoin) *containerv1.WorkloadSpec {
	cfg, chain := v.i.Config, v.b.Chain
	toml := fmt.Sprintf("[registry.%q]\n  http = true\n", registryHost)
	if registry.MirrorEnabled(cfg) && !v.b.Untrusted {
		toml = registry.BuildkitTOML(cfg, registryHost, true)
	}
	files := []*containerv1.FileMount{{Path: vmTOML, Content: []byte(toml), Mode: 0o600}}
	// BuildKit empties the root cgroup and turns its controllers on, as
	// Docker's hack/dind does: without it no step gets a cgroup of its own.
	env := map[string]string{"BUILDKIT_SETUP_CGROUPV2_ROOT": "1"}
	if keys := s3Credentials(v.b.Cache); keys != "" && !v.b.Untrusted {
		files = append(files, &containerv1.FileMount{Path: vmAWS, Content: []byte(keys), Mode: 0o600})
		env["AWS_SHARED_CREDENTIALS_FILE"], env["AWS_PROFILE"] = vmAWS, "default"
	}
	return &containerv1.WorkloadSpec{
		WorkloadId: v.ID,
		Image:      &containerv1.Image{Ref: setImage.Get(cfg, config.Instance)},
		// Not the image's entrypoint: that one only makes a cgroup namespace, which a VM has.
		Process: &containerv1.Process{User: "0:0", Entrypoint: []string{"buildkitd"}, Command: []string{"--addr", "unix://" + vmSocket, "--config", vmTOML, "--root", vmRoot,
			"--containerd-worker=false", "--oci-worker=true", "--oci-worker-gc=false"}}, // nothing outlives the build, so there is nothing to collect
		Env: env, Files: files,
		Resources: &containerv1.Resources{CpuMillis: uint32(v.limits.CPU.Value), MemoryBytes: v.limits.Memory.Value, Pids: uint32(setPids.Get(cfg, chain))}, //nolint:gosec // bounded by config
		Stop:      &containerv1.StopPolicy{Signal: "SIGKILL"},                                                                                               // nothing in it is kept
		Labels:    map[string]string{LabelBuild: v.b.Deployment, "kild.environment": v.b.Environment},
		Network:   join,
		Nested:    &containerv1.Nested{Scratch: []string{vmRoot}}, // on the VM's own disk, whose size is c/microvm's writableDiskGiB
	}
}

// s3Credentials is the AWS credentials file with the keys of the build's S3
// cache, "" without one. BuildKit reads them on its own side (moby/buildkit
// cache/remotecache/s3). One build has one set: the builder leaves out a cache
// that wants another.
func s3Credentials(c *buildcachev1.CacheDescriptors) string {
	for _, r := range slices.Concat(c.GetImports(), c.GetExports()) {
		s := r.GetSecretAttrs()
		if r.GetType() != "s3" || len(s) == 0 {
			continue
		}
		body := "[default]\naws_access_key_id = " + s["access_key_id"] + "\naws_secret_access_key = " + s["secret_access_key"] + "\n"
		if t := s["session_token"]; t != "" {
			body += "aws_session_token = " + t + "\n"
		}
		return body
	}
	return ""
}

// serveRegistry puts the gate behind the registry's port in the VM.
func (v *Isolated) serveRegistry(port uint32) {
	l := &vmListener{ctx: v.ctx, conns: make(chan net.Conn)}
	open := make(chan struct{}, maxGateConns)
	for range setConnections.Get(v.i.Config, config.Instance) {
		go func() {
			for {
				select {
				case open <- struct{}{}:
				case <-v.ctx.Done():
					return
				}
				c, err := v.open(&containerv1.PortForwardStart{Port: port, Listen: true}) // waits for one from inside
				if err != nil {
					<-open
					nap(v.ctx, vmPoll) // it boots, or it is gone
					continue
				}
				c = &countedConn{Conn: c, closed: sync.OnceFunc(func() { <-open })}
				select {
				case l.conns <- c:
				case <-v.ctx.Done():
					_ = c.Close()
				}
			}
		}()
	}
	v.reg = v.b.gate(registry.RefHost(v.i.Config), registry.MirrorPrefix(v.i.Config), v.i.Registry)
	v.reg.Max = int64(setMaxUpload.Get(v.i.Config, config.Instance))
	idle, _ := v.i.Config.Resolve(idleKey, config.Instance).Value.(float64)
	srv := &http.Server{Handler: v.reg, ReadHeaderTimeout: time.Minute, IdleTimeout: time.Duration(idle) * time.Millisecond, MaxHeaderBytes: maxGateHeader,
		ErrorLog: slog.NewLogLogger(v.i.Log.Handler(), slog.LevelDebug)}
	go func() { _ = srv.Serve(l) }() // ends with the listener
	context.AfterFunc(v.ctx, func() { _ = srv.Close() })
}

// gate is what this build may do in the registry at host.
func (b *IsolatedBuild) gate(host, mirror string, reg func() (http.Handler, string, string)) *registryGate {
	g := &registryGate{Registry: reg}
	// The pull-through cache has logins of its own (the instance's, core/reglogin), and
	// gives what it got with them to everybody who asks.
	if mirror != "" && !b.Untrusted {
		g.Under = append(g.Under, mirror)
	}
	if own, ok := embeddedRepo(b.ImageRef, host); ok {
		g.Write = append(g.Write, own)
		if base, ok := embeddedRepo(strings.ToLower(b.Repository), host); ok && !b.Untrusted {
			g.Under = append(g.Under, base+"/"+strings.ToLower(b.Project))
		}
	}
	for _, ref := range b.Reads {
		if repo, ok := embeddedRepo(ref, host); ok {
			g.Read = append(g.Read, repo)
		}
	}
	for _, r := range b.Cache.GetExports() {
		if repo, ok := embeddedRepo(r.GetAttrs()["ref"], host); ok && r.GetType() == "registry" {
			g.Write = append(g.Write, repo)
		}
	}
	for _, r := range b.Cache.GetImports() {
		if repo, ok := embeddedRepo(r.GetAttrs()["ref"], host); ok && r.GetType() == "registry" {
			g.Read = append(g.Read, repo)
		}
	}
	return g
}

// SharedCache is what of c is in Kild's own registry, where other machines reach
// it through the server: each ref without its host, and no login.
func SharedCache(c *buildcachev1.CacheDescriptors, cfg *config.Resolver) *buildcachev1.CacheDescriptors {
	pick := func(from []*buildcachev1.CacheRef) (out []*buildcachev1.CacheRef) {
		for _, r := range from {
			_, rest, _ := strings.Cut(r.GetAttrs()["ref"], "/")
			if _, ok := embeddedRepo(r.GetAttrs()["ref"], registry.RefHost(cfg)); !ok || r.GetType() != "registry" || strings.Contains(rest, "@") {
				continue
			}
			attrs := map[string]string{"ref": rest}
			for _, k := range []string{"mode", "compression"} {
				if v := r.Attrs[k]; v != "" {
					attrs[k] = v
				}
			}
			out = append(out, &buildcachev1.CacheRef{Type: r.Type, Attrs: attrs})
		}
		return out
	}
	return &buildcachev1.CacheDescriptors{Imports: pick(c.GetImports()), Exports: pick(c.GetExports())}
}

// InKild says whether a registry, as host:port, is Kild's own.
func InKild(host string, cfg *config.Resolver) bool {
	_, ok := embeddedRepo(host+"/x", registry.RefHost(cfg))
	return ok
}

// embeddedRepo is the repository of a ref in the registry at host, without its tag and digest.
func embeddedRepo(ref, host string) (string, bool) {
	at, repo, ok := strings.Cut(ref, "/")
	_, port, _ := net.SplitHostPort(host)
	if !ok || at != host && at != "127.0.0.1:"+port && at != "localhost:"+port {
		return "", false
	}
	repo, _, _ = strings.Cut(repo, "@")
	if k := strings.LastIndexByte(repo, ':'); k > strings.LastIndexByte(repo, '/') {
		repo = repo[:k]
	}
	return repo, repo != ""
}

// DropLogins takes the login of Kild's own registry out of c: the gate adds
// it, and the VM must not learn it.
func DropLogins(c *buildcachev1.CacheDescriptors, cfg *config.Resolver) {
	for _, r := range slices.Concat(c.GetImports(), c.GetExports()) {
		if _, ok := embeddedRepo(r.GetAttrs()["ref"], registry.RefHost(cfg)); ok && r.GetType() == "registry" {
			r.SecretAttrs = nil
		}
	}
}

// countedConn says when it is closed.
type countedConn struct {
	net.Conn
	closed func()
}

func (c *countedConn) Close() error {
	defer c.closed()
	return c.Conn.Close()
}

// vmListener gives a server the connections that come out of the VM.
type vmListener struct {
	ctx   context.Context
	conns chan net.Conn
}

func (l *vmListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.ctx.Done():
		return nil, net.ErrClosed
	}
}
func (l *vmListener) Close() error   { return nil } // ends with ctx
func (l *vmListener) Addr() net.Addr { return &net.UnixAddr{Net: "unix", Name: "microvm"} }

// serveSocket passes every connection of the builder on to BuildKit.
func (v *Isolated) serveSocket() {
	for {
		c, err := v.sock.Accept()
		if err != nil {
			return // closed with the VM
		}
		go func() {
			defer func() { _ = c.Close() }()
			vm, err := v.open(&containerv1.PortForwardStart{UnixPath: vmSocket})
			if err != nil {
				v.i.Log.Debug("a build's connection to its microVM", "build", v.b.Deployment, "vm", v.ID, "err", err)
				return
			}
			go func() {
				_, _ = io.Copy(vm, c)
				_ = vm.Close()
			}()
			_, _ = io.Copy(c, vm)
		}()
	}
}

// open is one connection to or from the VM. It ends with the VM at the latest.
func (v *Isolated) open(start *containerv1.PortForwardStart) (net.Conn, error) {
	start.Handle = v.handle
	ctx, cancel := context.WithCancel(v.ctx)
	st := v.c.PortForward(ctx)
	// Cancelling is not enough: net/http looks at the context of a running
	// HTTP/2 request only once its body ended. CloseResponse resets the stream.
	reset := func() { cancel(); _ = st.CloseResponse() }
	stop := context.AfterFunc(v.ctx, reset)
	err := st.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_Start{Start: start}})
	if err == nil || errors.Is(err, io.EOF) { // on EOF Receive says why
		var first *containerv1.PortForwardResponse
		if first, err = st.Receive(); err == nil && !first.GetConnected() {
			err = errors.New("the MicroVMs component did not connect")
		}
	}
	if err != nil {
		stop()
		reset()
		return nil, err
	}
	ours, theirs := net.Pipe()
	go func() { // into the VM
		_, _ = io.Copy(streamWriter{st}, theirs)
		_ = st.CloseRequest() // the other side closes its connection, then the stream
	}()
	go func() { // out of it
		defer func() { stop(); reset(); _ = theirs.Close() }()
		for {
			m, err := st.Receive()
			if err != nil {
				return
			}
			if _, err := theirs.Write(m.GetData()); err != nil {
				return
			}
		}
	}()
	return ours, nil
}

type streamWriter struct {
	st *connect.BidiStreamForClient[containerv1.PortForwardRequest, containerv1.PortForwardResponse]
}

func (w streamWriter) Write(p []byte) (int, error) {
	return len(p), w.st.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_Data{Data: p}})
}

// size is "4 GiB", or "1.5 GiB".
func size(n uint64) string { return strings.Replace(humanize.IBytes(n), ".0 ", " ", 1) }

func nap(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// ready waits until BuildKit answers.
func (v *Isolated) ready(ctx context.Context) error {
	limit := setStart.Get(v.i.Config, config.Instance)
	end := time.Now().Add(limit)
	fetching := false
	for {
		var last string
		c, err := v.open(&containerv1.PortForwardStart{UnixPath: vmSocket})
		if err == nil {
			return c.Close()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		w, err := v.workload(ctx)
		switch {
		case err != nil:
			last = message(err) // the component restarts, or is busy: the limit ends this
		case w == nil:
			return connect.NewError(connect.CodeAborted, errors.New("the build's microVM was removed while it started. Deploy again"))
		case w.State == containerv1.WorkloadState_WORKLOAD_STATE_FAILED || w.State == containerv1.WorkloadState_WORKLOAD_STATE_EXITED:
			return connect.NewError(connect.CodeAborted, fmt.Errorf("the build's microVM did not start: %s", v.last(ctx, w)))
		default:
			last = "it is " + strings.ToLower(strings.TrimPrefix(w.State.String(), "WORKLOAD_STATE_"))
			if p := w.GetPull().GetPhase(); !fetching && (p == "downloading" || p == "extracting") {
				fetching = true
				v.b.Log("Fetching BuildKit for the microVM (" + w.Pull.Ref + "). Later builds have it")
			}
		}
		if time.Now().After(end) {
			return connect.NewError(connect.CodeAborted, fmt.Errorf("BuildKit did not answer in its microVM within %s (builder.microvm.start_timeout): %s. Raise it on a slow connection or machine, or see the log of the MicroVMs component in Settings, Components", limit, last))
		}
		nap(ctx, vmPoll)
	}
}

// workload is the VM as its component sees it, nil when it has none.
func (v *Isolated) workload(ctx context.Context) (*containerv1.Workload, error) {
	res, err := v.c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelBuild: v.b.Deployment}}))
	if err != nil {
		return nil, err
	}
	for _, w := range res.Msg.Workloads {
		if w.Handle == v.handle {
			return w, nil
		}
	}
	return nil, nil
}

// last is how a VM ended, with the last lines BuildKit wrote.
func (v *Isolated) last(ctx context.Context, w *containerv1.Workload) string {
	msg := cmp.Or(w.Message, fmt.Sprintf("BuildKit ended with exit code %d", w.ExitCode))
	logs, err := v.c.Logs(ctx, connect.NewRequest(&containerv1.LogsRequest{Handle: v.handle, TailLines: 5}))
	if err != nil {
		return msg
	}
	defer func() { _ = logs.Close() }()
	for logs.Receive() {
		for _, e := range logs.Msg().Entries {
			if t := strings.TrimSpace(e.Text); t != "" {
				msg += "\n  " + t
			}
		}
	}
	return msg
}

// Explain adds to a failed build's error what its VM knows about it: that the
// memory or the disk was full, or that the VM itself ended. Call it before Close.
func (v *Isolated) Explain(ctx context.Context, err error) error {
	ctx, cancel := context.WithTimeout(ctx, setStop.Get(v.i.Config, config.Instance))
	defer cancel()
	s := vmSigns{memory: v.limits.Memory, max: v.i.MaxMemory()}
	if b := uint64(setLimitMaxMemory.Get(v.i.Config, config.Instance)); b > 0 { //nolint:gosec // bounded by config
		s.most = b
	}
	if v.reg.full.Load() {
		s.sent = uint64(v.reg.Max) //nolint:gosec // not negative
	}
	if w, werr := v.workload(ctx); werr == nil {
		s.gone = w == nil || w.State == containerv1.WorkloadState_WORKLOAD_STATE_EXITED || w.State == containerv1.WorkloadState_WORKLOAD_STATE_FAILED
		s.oom, s.message = w.GetOomKilled(), w.GetMessage()
	}
	if !s.gone {
		if st, serr := v.c.Stats(ctx, connect.NewRequest(&containerv1.StatsRequest{Handles: []string{v.handle}})); serr == nil {
			for st.Receive() {
				for _, x := range st.Msg().Stats {
					s.oom = s.oom || x.Handle == v.handle && x.OomKills > 0
				}
			}
			_ = st.Close()
		}
	}
	why := s.explain(message(err))
	if why == "" {
		return err
	}
	return connect.NewError(connect.CodeAborted, errors.New(strings.TrimRight(message(err), ". ")+". "+why)) // not Unavailable: trying again ends the same way
}

// vmSigns is what is known of a VM whose build failed.
type vmSigns struct {
	oom     bool // the kernel in it ended a process because memory was full (its cgroup's oom_kill)
	gone    bool
	message string // how it ended
	memory  Limit  // what it had
	most    uint64 // what the server gives one build at most, 0: no such bound
	max     uint64 // what all builds may have together, 0: not known
	sent    uint64 // the most it could send to the registry, when it wanted to send more
}

func (s vmSigns) explain(failed string) string {
	switch {
	case s.sent > 0:
		return fmt.Sprintf("The build wanted to send more than %s to Kild's registry (builder.microvm.max_upload). Make the image or the build cache smaller, or raise it, for example to %s with kild config set builder.microvm.max_upload %d", size(s.sent), size(s.sent*2), s.sent*2)
	// BuildKit looks at the same counter of a step's own cgroup and then says
	// this instead of the exit code. An exit code of 137 alone proves nothing.
	case s.oom, strings.Contains(failed, "did not complete successfully: cannot allocate memory"):
		next := s.memory.more(s.max)
		how := fmt.Sprintf("Raise it, for example to %s with %s,", size(next), s.memory.command(next))
		if next == 0 {
			how = "That is all the microVMs of builds may have together (builder.microvm.max_memory), so raise that one first if this machine has memory to spare,"
		} else if s.most > 0 && s.memory.Key != setLimitMaxMemory.Key && next > s.most {
			if next = s.most; next > s.memory.Value {
				how = fmt.Sprintf("Raise it, for example to %s with %s,", size(next), s.memory.command(next))
			} else {
				how = "That is the most this server gives a build (builder.limits.max_memory), which an administrator can raise,"
			}
		}
		return fmt.Sprintf("The build's microVM ran out of memory, and its kernel ended a process to free some. It has %s (%s). %s or make the build use less, such as with fewer parallel jobs", size(s.memory.Value), s.memory.where(), how)
	case strings.Contains(failed, "no space left on device"):
		return `The disk of the build's microVM is full. Raise "Writable disk" (writableDiskGiB) of the MicroVMs component in Settings, Components, or make the build write less`
	case s.gone:
		return "The build's microVM ended in the middle of it (" + cmp.Or(s.message, "it is gone") + "). Deploy again. When it happens again, see the log of the MicroVMs component in Settings, Components"
	}
	return ""
}

// Close removes the VM, its network and its socket. What cannot be removed now
// is found by Sweep.
func (v *Isolated) Close() {
	v.once.Do(func() {
		if v.sock != nil {
			_ = v.sock.Close() // removes the file too
		}
		v.cancel()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(v.ctx), setStop.Get(v.i.Config, config.Instance))
		defer cancel()
		if v.handle != "" {
			v.i.gone("microVM", v.ID, remove(ctx, v.c, v.handle))
		}
		if v.net != nil {
			v.i.gone("network", v.ID, unplug(ctx, v.net, v.ID))
		}
		v.i.disown(v.ID)
	})
}

func (i *Isolator) gone(what, id string, err error) {
	if err != nil {
		i.Log.Warn("removing the "+what+" of a build; it is tried again later", "id", id, "err", err)
	}
}

func remove(ctx context.Context, c containerv1connect.ContainerServiceClient, handle string) error {
	_, err := c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: handle}))
	return found(err)
}

func unplug(ctx context.Context, n networkv1connect.NetworkServiceClient, id string) error {
	_, err := n.DeleteNetwork(ctx, connect.NewRequest(&networkv1.DeleteNetworkRequest{Id: id, Force: true}))
	return found(err)
}

// found forgets that something to be removed was not there.
func found(err error) error {
	if connect.CodeOf(err) == connect.CodeNotFound {
		return nil
	}
	return err
}

// Run sweeps now and then until ctx ends.
func (i *Isolator) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := i.Sweep(ctx); err != nil && ctx.Err() == nil {
			i.Log.Debug("looking for microVMs that builds left", "err", err)
		}
		nap(ctx, setSweep.Get(i.Config, config.Instance))
	}
}

// Sweep removes the VMs, networks and sockets of builds this process does not
// run: the server was stopped in the middle of them. Their deployments build
// again, in a new VM.
func (i *Isolator) Sweep(ctx context.Context) error {
	socks, _ := filepath.Glob(filepath.Join(i.Dir, "*.sock"))
	i.mu.Lock()
	for id := range i.owned {
		socks = slices.DeleteFunc(socks, func(p string) bool { return strings.HasSuffix(id, strings.TrimSuffix(filepath.Base(p), ".sock")) })
	}
	i.mu.Unlock()
	for _, p := range socks {
		_ = os.Remove(p)
	}
	// A network can be left where the VMs' component is off or gone by now.
	return errors.Join(i.sweepVMs(ctx), i.sweepNetworks(ctx))
}

func (i *Isolator) sweepVMs(ctx context.Context) error {
	id, err := i.instance(ctx)
	if err != nil {
		return err
	}
	c, err := i.Comps.Container(id)
	if err != nil {
		return err
	}
	// Listed before owned is asked: a VM is owned before it exists.
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{}))
	if err != nil {
		return err
	}
	for _, w := range res.Msg.Workloads {
		if vm := w.GetWorkloadId(); w.GetSpec().GetLabels()[LabelBuild] != "" && !i.owns(vm) {
			i.Log.Info("removing the microVM a build left", "id", vm, "deployment", w.Spec.Labels[LabelBuild])
			i.gone("microVM", vm, remove(ctx, c, w.Handle))
		}
	}
	return nil
}

func (i *Isolator) sweepNetworks(ctx context.Context) error {
	n, err := i.network(ctx)
	if err != nil {
		return err
	}
	nets, err := n.ListNetworks(ctx, connect.NewRequest(&networkv1.ListNetworksRequest{}))
	if err != nil {
		return err
	}
	for _, x := range nets.Msg.Networks {
		if id := x.GetSpec().GetId(); strings.HasPrefix(id, vmPrefix+"_") && !i.owns(id) {
			i.gone("network", id, unplug(ctx, n, id))
		}
	}
	return nil
}
