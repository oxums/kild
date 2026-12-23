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
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/dustin/go-humanize"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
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
		config.Desc("Memory of a build's microVM", "What BuildKit and all steps of one build have together. A build that needs more fails and says so."))
	setCPU = config.NewFloat("builder.microvm.cpu", 2, buildScopes, buildGroup, config.UnitOf("vCPU"), config.Range(0.25, 256), config.StepOf(0.25),
		config.Desc("CPU of a build's microVM", "How many vCPUs one build has."))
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

const (
	vmPrefix   = "bld" // of the VM's id, which is its network's too
	vmSocket   = "/run/buildkit/buildkitd.sock"
	vmRoot     = "/var/lib/buildkit"
	vmTOML     = "/etc/buildkit/buildkitd.toml"
	vmAWS      = "/etc/buildkit/aws-credentials"
	vmPoll     = 100 * time.Millisecond
	maxSunPath = 100 // a unix socket's path is at most 107 bytes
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

	mu    sync.Mutex
	owned map[string]bool // ids of the VMs this process has
}

// IsolatedBuild is one build that gets a microVM.
type IsolatedBuild struct {
	Deployment, Project, Environment string
	ImageRef                         string   // where its image goes
	Repository                       string   // what all of Kild's images are under: "127.0.0.1:5100/kild"
	Reads                            []string // more images in Kild's registry it may read
	Untrusted                        bool
	Cache                            *buildcachev1.CacheDescriptors
	Chain                            config.Chain
	Log                              func(line string)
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
	began := time.Now()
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
	v := &Isolated{ID: domain.NewID(vmPrefix), i: i, b: b, c: c}
	// Its own context: a cancelled build still has to be put away in order.
	v.ctx, v.cancel = context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, v.cancel) // while it starts
	i.own(v.ID, true)
	defer func() {
		if err != nil || !stop() {
			err = cmp.Or(ctx.Err(), err)
			v.Close()
		}
	}()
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
	return v, nil
}

func (i *Isolator) own(id string, mine bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.owned == nil {
		i.owned = map[string]bool{}
	}
	if mine {
		i.owned[id] = true
	} else {
		delete(i.owned, id)
	}
}

func (i *Isolator) owns(id string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.owned[id]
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
		Resources: &containerv1.Resources{CpuMillis: uint32(setCPU.Get(cfg, chain) * 1000), MemoryBytes: uint64(setMemory.Get(cfg, chain)), Pids: uint32(setPids.Get(cfg, chain))}, //nolint:gosec // bounded by config
		Stop:      &containerv1.StopPolicy{Signal: "SIGKILL"},                                                                                                                      // nothing in it is kept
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
	for range setConnections.Get(v.i.Config, config.Instance) {
		go func() {
			for v.ctx.Err() == nil {
				c, err := v.open(&containerv1.PortForwardStart{Port: port, Listen: true}) // waits for one from inside
				if err != nil {
					nap(v.ctx, vmPoll) // it boots, or it is gone
					continue
				}
				select {
				case l.conns <- c:
				case <-v.ctx.Done():
					_ = c.Close()
				}
			}
		}()
	}
	srv := &http.Server{Handler: v.b.gate(registry.RefHost(v.i.Config), registry.MirrorPrefix(v.i.Config), v.i.Registry), ReadHeaderTimeout: time.Minute, ErrorLog: slog.NewLogLogger(v.i.Log.Handler(), slog.LevelDebug)}
	go func() { _ = srv.Serve(l) }() // ends with the listener
	context.AfterFunc(v.ctx, func() { _ = srv.Close() })
}

// gate is what this build may do in the registry at host.
func (b *IsolatedBuild) gate(host, mirror string, reg func() (http.Handler, string, string)) *registryGate {
	g := &registryGate{Registry: reg}
	// The pull-through cache has logins of its own (registry.mirror.logins), and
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
	var s vmSigns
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
	why := s.explain(message(err), uint64(setMemory.Get(v.i.Config, v.b.Chain))) //nolint:gosec // bounded by config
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
}

func (s vmSigns) explain(failed string, memory uint64) string {
	switch {
	// BuildKit looks at the same counter of a step's own cgroup and then says
	// this instead of the exit code. An exit code of 137 alone proves nothing.
	case s.oom, strings.Contains(failed, "did not complete successfully: cannot allocate memory"):
		return fmt.Sprintf("The build's microVM ran out of memory, and its kernel ended a process to free some. It has %s (builder.microvm.memory). Raise it, for example to %s with kild config set builder.microvm.memory %d, or make the build use less, such as with fewer parallel jobs",
			size(memory), size(memory*2), memory*2)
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
		v.i.own(v.ID, false)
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
