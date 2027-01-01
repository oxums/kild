// Package kvm is c/kvm (docs/05-runtime-backends.md "c/kvm", D368): whole
// virtual machines, each with a disk that is its user's data, on the Incus that
// an admin installed on this server.
//
// Incus does the work: QEMU, disks, images, the console, snapshots. This
// package makes it a container backend: Apply changes the one machine of a
// workload in place (apply.go), its network card moves into the namespace that
// the network component made (net.go), and everybody who looks at the console
// shares its one connection (console.go).
//
// Whoever reaches Incus' socket is root on this server, so:
//   - Only this component, in the agent, opens it.
//   - It works in a project of its own that is restricted (projectConfig), and only
//     touches instances that carry Kild's labels and the name Kild gives them.
//   - The configuration and the devices of an instance are made in machine.go
//     and nowhere else, from a fixed list of keys. What a person gives is a
//     value there and never a key.
//   - Nothing but Delete ever removes a disk that was used.
//
// Why a client of our own (client.go) and not Incus' Go client: its module for
// version 6 ends at 6.23, the one for version 7 needs Go 1.26.10, and both
// bring about 65 direct requirements (SFTP, logrus, umoci, OIDC, gorilla) for
// some twenty calls. net/http over the unix socket and the websocket library
// that Kild has already are enough.
//
// Facts about Incus here were read from its source, versions 6.0.6, 7.0.2 and
// 7.8.0 (github.com/lxc/incus), and are tried by `just test-incus`.
package kvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	"github.com/lu2000luk/kild/plugins/hostreq"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
)

const ID = "c/kvm"

// guide is the user's page about virtual machines.
const guide = "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/virtual-machines.mdx"

// settingsAt is where a user finds this component's settings.
const settingsAt = "Settings → Components → kvm"

func init() { sdk.Register(ID, New) }

// Config is the instance config. The defaults are the schema's.
type Config struct {
	Socket           string   `json:"socket"`
	Project          string   `json:"project"`
	StoragePool      string   `json:"storagePool"`
	MinFreeGiB       float64  `json:"minFreeGiB"`
	RequestTimeout   float64  `json:"requestTimeout"`
	ImageRemote      string   `json:"imageRemote"`
	ImageListMinutes float64  `json:"imageListMinutes"`
	MakeTimeout      float64  `json:"makeTimeout"`
	Processors       uint64   `json:"processors"`
	MemoryMiB        uint64   `json:"memoryMiB"`
	DiskGiB          uint64   `json:"diskGiB"`
	StopTimeout      float64  `json:"stopTimeout"`
	StartTimeout     float64  `json:"startTimeout"`
	FreezeTimeout    float64  `json:"freezeTimeout"`
	GuestTimeout     float64  `json:"guestTimeout"`
	StatusCache      float64  `json:"statusCache"`
	ConsoleIdle      float64  `json:"consoleIdle"`
	ConsoleBuffer    int      `json:"consoleBuffer"`
	FirmwareWait     *float64 `json:"firmwareWait"` // nil: set up before there was one
	LeaseMinutes     float64  `json:"leaseMinutes"`
	AddressWait      float64  `json:"addressWait"`
	NetnsRoots       []string `json:"netnsRoots"`
	Reconcile        float64  `json:"reconcileInterval"`
	EventRetry       float64  `json:"eventRetry"`
	MinStatsMs       int      `json:"minStatsMs"`
	LogKiB           int      `json:"logKiB"`
}

func secs(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }
func mins(m float64) time.Duration { return time.Duration(m * float64(time.Minute)) }

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "x-action": "test",
  "title": "Virtual machines",
  "description": "Runs virtual machines on the Incus that is installed on this server, in a project of its own. Whoever may talk to Incus is root on the server: only Kild's agent does.",
  "properties": {
    "project": {"type": "string", "default": "kild", "pattern": "^[a-z][a-z0-9-]{0,40}$", "title": "Incus project",
      "description": "Kild makes this project in Incus, restricts it and works only inside it. After a change, machines of the old project are left alone and no longer shown.", "x-ui": {"group": "Incus", "order": 1}},
    "storagePool": {"type": "string", "default": "", "pattern": "^[A-Za-z0-9._-]{0,64}$", "title": "Storage pool",
      "description": "Where the disks of new machines go. Existing ones stay where they are. Empty: the only pool, or the one named default. To see them: sudo incus storage list", "x-ui": {"group": "Incus", "order": 2}},
    "minFreeGiB": {"type": "number", "default": 1, "minimum": 0, "maximum": 1048576, "title": "Free space floor",
      "description": "What has to stay free in the storage pool, and where Incus puts a backup before it unpacks it. Kild makes no machine, snapshot or backup that would leave less: a full pool stops the machines on it.", "x-ui": {"group": "Incus", "order": 3, "unit": "GiB"}},
    "socket": {"type": "string", "default": "", "pattern": "^(/.*)?$", "title": "Incus socket",
      "description": "Empty: /run/incus/unix.socket, or /var/lib/incus/unix.socket.", "x-ui": {"group": "Incus", "order": 4, "advanced": true}},
    "requestTimeout": {"type": "number", "default": 30, "minimum": 1, "maximum": 3600, "title": "Request timeout",
      "description": "How long Incus may take to answer. Work that it does afterwards, such as copying a disk, has no such limit.", "x-ui": {"group": "Incus", "order": 5, "unit": "s", "advanced": true}},
    "imageRemote": {"type": "string", "default": "https://images.linuxcontainers.org", "pattern": "^https://[^/?#@]+(/[^?#]*)?$", "title": "Image server",
      "description": "Where the systems come from: a server that speaks simplestreams. Machines run what it offers, so take one you trust.", "x-ui": {"group": "Systems", "order": 10}},
    "imageListMinutes": {"type": "number", "default": 60, "minimum": 1, "maximum": 10080, "title": "Read the list of systems every", "x-ui": {"group": "Systems", "order": 11, "unit": "min", "advanced": true}},
    "makeTimeout": {"type": "number", "default": 60, "minimum": 1, "maximum": 1440, "title": "Longest time to make a machine",
      "description": "With the download of its system. After this it has failed, and deploying again starts over.", "x-ui": {"group": "Systems", "order": 12, "unit": "min", "advanced": true}},
    "processors": {"type": "integer", "default": 2, "minimum": 1, "maximum": 1024, "title": "Processors", "description": "Of a machine that sets none.", "x-ui": {"group": "Size when none is set", "order": 20}},
    "memoryMiB": {"type": "integer", "default": 2048, "minimum": 128, "maximum": 67108864, "title": "Memory", "description": "Of a machine that sets none.", "x-ui": {"group": "Size when none is set", "order": 21, "unit": "MiB"}},
    "diskGiB": {"type": "integer", "default": 20, "minimum": 1, "maximum": 1048576, "title": "Disk", "description": "Of a new machine that sets none. A disk only grows.", "x-ui": {"group": "Size when none is set", "order": 22, "unit": "GiB"}},
    "stopTimeout": {"type": "number", "default": 60, "minimum": 1, "maximum": 3600, "title": "Wait for a shutdown",
      "description": "How long a system may take to shut down when it is asked. One that takes longer runs on, and Kild asks before it cuts the power.", "x-ui": {"group": "Start and stop", "order": 30, "unit": "s"}},
    "startTimeout": {"type": "number", "default": 120, "minimum": 5, "maximum": 3600, "title": "Wait for a start", "description": "How long Incus may take to start a machine, or to cut its power.", "x-ui": {"group": "Start and stop", "order": 31, "unit": "s", "advanced": true}},
    "freezeTimeout": {"type": "number", "default": 30, "minimum": 1, "maximum": 600, "title": "Hold writes for a snapshot for at most",
      "description": "The guest agent holds the machine's writes while a snapshot is taken. After this long the machine goes on by itself, and the snapshot counts as not clean.", "x-ui": {"group": "Guest agent", "order": 40, "unit": "s", "advanced": true}},
    "guestTimeout": {"type": "number", "default": 10, "minimum": 1, "maximum": 300, "title": "Guest agent timeout", "description": "How long the machine may take to say how cloud-init went.", "x-ui": {"group": "Guest agent", "order": 41, "unit": "s", "advanced": true}},
    "statusCache": {"type": "number", "default": 10, "minimum": 1, "maximum": 3600, "title": "Ask again after", "description": "How often the machine is asked about cloud-init until that has ended.", "x-ui": {"group": "Guest agent", "order": 42, "unit": "s", "advanced": true}},
    "consoleIdle": {"type": "number", "default": 30, "minimum": 0.1, "maximum": 10080, "title": "Keep an unwatched console for", "description": "The connection to a console stays this long after the last person left, so that its last lines are there for the next one.", "x-ui": {"group": "Console", "order": 50, "unit": "min"}},
    "consoleBuffer": {"type": "integer", "default": 256, "minimum": 4, "maximum": 16384, "title": "Console lines kept", "description": "What somebody who opens the console sees of before, for each machine.", "x-ui": {"group": "Console", "order": 51, "unit": "KiB", "advanced": true}},
    "firmwareWait": {"type": "number", "default": 15, "minimum": 0, "maximum": 300, "title": "Leave a starting machine alone for", "description": "When a console is closed to open the screen, Incus sends an Esc to the machine. Its boot menu would stop at that. So for this long after a start, the screen waits for an open console. Keep it below vm.display.open_timeout.", "x-ui": {"group": "Console", "order": 52, "unit": "s", "advanced": true}},
    "addressWait": {"type": "number", "default": 120, "minimum": 1, "maximum": 3600, "title": "Warn without an address after", "description": "A system that has not asked for its address (DHCP) this long after its start gets a note on its page.", "x-ui": {"group": "Network", "order": 60, "unit": "s", "advanced": true}},
    "leaseMinutes": {"type": "number", "default": 1440, "minimum": 2, "maximum": 525600, "title": "Address lease", "description": "How long a system keeps its address without asking again. It always gets the same one.", "x-ui": {"group": "Network", "order": 61, "unit": "min", "advanced": true}},
    "netnsRoots": {"type": "array", "items": {"type": "string", "pattern": "^/"}, "default": ["/run/netns", "/var/run/netns"], "title": "Network namespace directories", "description": "Only namespaces directly in these are joined. The network component makes them there.", "x-ui": {"group": "Network", "order": 62, "advanced": true}},
    "reconcileInterval": {"type": "number", "default": 15, "minimum": 1, "maximum": 3600, "title": "Look at all machines every", "description": "Besides Incus' own messages, which are followed all the time.", "x-ui": {"group": "Watching", "order": 70, "unit": "s", "advanced": true}},
    "eventRetry": {"type": "number", "default": 2, "minimum": 0.01, "maximum": 300, "title": "Reconnect after", "description": "How long to wait before asking an Incus again that did not answer.", "x-ui": {"group": "Watching", "order": 71, "unit": "s", "advanced": true}},
    "minStatsMs": {"type": "integer", "default": 500, "minimum": 100, "maximum": 60000, "title": "Fastest stats interval", "x-ui": {"group": "Watching", "order": 72, "unit": "ms", "advanced": true}},
    "logKiB": {"type": "integer", "default": 256, "minimum": 4, "maximum": 65536, "title": "Log of each machine", "description": "Kild's own lines about it: made, started, shut down. What the system writes is on its console.", "x-ui": {"group": "Watching", "order": 73, "unit": "KiB", "advanced": true}}
  }
}`)

// tools are the programs of the host this component runs, and what Incus needs.
var tools = []require.Requirement{
	hostreq.Incus,
	kvmRequirement(),
	because(hostreq.IPRoute, "Hands an environment's network to a machine."),
	because(hostreq.NFTables, "Lets a machine send from its own address only."),
}

func because(r require.Requirement, why string) require.Requirement {
	r.Why = why
	return r
}

func kvmRequirement() require.Requirement {
	r := because(hostreq.KVM, "Every virtual machine runs on it. If the command fails, virtualization is turned off in the server's firmware, or this is a virtual server "+
		"whose provider allows no VMs inside: take one with nested virtualization, or a dedicated server.")
	r.DocsURL = guide + "#what-the-machine-needs"
	return r
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	return newBackend(env, dialUnix, newHostNet()).plugin(), nil
}

func newBackend(env *sdk.Env, dial dialFunc, net hostNet) *backend {
	b := &backend{env: env, dial: dial, net: net, arch: runtime.GOARCH, installed: func() error { _, err := hostreq.Incus.Find(); return err },
		watchers: map[chan *containerv1.WatchResponse]map[string]bool{}, making: map[string]*making{}, locks: map[string]chan struct{}{}, wires: map[string]*joined{},
		consoles: map[string]*console{}, screens: map[string]*screen{}, screenLeft: map[string]time.Time{}, inits: map[string]*initStatus{}, died: map[string]time.Time{}, ours: map[string]bool{}, last: map[string]*instance{}, notes: map[string]string{}, seen: map[string]string{}, busy: map[string]bool{}}
	b.ctx, b.cancel = context.WithCancel(context.Background())
	return b
}

func (b *backend) plugin() *sdk.Plugin {
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "container", Version: "0.1.0", DisplayName: "Virtual machines", Icon: "monitor",
			Description: "Runs whole virtual machines (Debian, Ubuntu, Fedora and others) with a disk of their own, on the Incus that you install on this server. For services, use c/container.",
			DocsURL:     guide,
			Contracts:   map[string][]string{"container": {"1.0"}}, InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: false,
			Provides:     []string{"netns", "exec.tty", "restart-survival", "vm"},
			Requirements: tools,
		},
		Configure: b.configure,
		Validate:  b.checkConfig,
		Test:      b.test,
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(containerv1connect.NewContainerServiceHandler(b, opts...))
		},
		// No Health: three failures restart the component, and an Incus that is
		// down is neither its fault nor cured by that. Calls say so instead.
		Close: b.cancel, // Incus keeps every machine running
	}
}

type backend struct {
	containerv1connect.UnimplementedContainerServiceHandler
	env       *sdk.Env
	cfg       sdk.Config[Config]
	dial      dialFunc
	net       hostNet
	arch      string
	installed func() error

	ctx    context.Context // ends on Close
	cancel context.CancelFunc
	cl     atomic.Pointer[client] // nil: not configured yet
	images imageList

	mu         sync.Mutex
	info       serverInfo
	watchers   map[chan *containerv1.WatchResponse]map[string]bool // the handles it wants; empty: all
	making     map[string]*making
	locks      map[string]chan struct{} // held while a machine is changed
	wires      map[string]*joined
	consoles   map[string]*console
	screens    map[string]*screen   // the ones somebody looks at (display.go)
	screenLeft map[string]time.Time // when the last viewer of a screen left, for a moment
	inits      map[string]*initStatus
	died       map[string]time.Time // when its QEMU ended by itself, as Incus' log said
	ours       map[string]bool      // Kild turned it off, and has not started it since
	last       map[string]*instance // as it was last read, for when Incus cannot read it
	notes      map[string]string    // what is wrong with a running machine, for its page
	seen       map[string]string    // the state that watchers know
	busy       map[string]bool      // temporary instances in use
	unguarded  error                // why the rule for new taps is not there, as the log says

	logMu sync.Mutex
}

// conn is the client, once configured.
func (b *backend) conn() (*client, error) {
	if c := b.cl.Load(); c != nil {
		return c, nil
	}
	return nil, connect.NewError(connect.CodeUnavailable, errors.New("c/kvm is not configured yet. If this stays, "+settingsAt+" says why"))
}

func (b *backend) server() serverInfo {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.info
}

// lock waits for a machine to be free to change.
func (b *backend) lock(ctx context.Context, handle string) (unlock func(), err error) {
	b.mu.Lock()
	l := b.locks[handle]
	if l == nil {
		l = make(chan struct{}, 1)
		b.locks[handle] = l
	}
	b.mu.Unlock()
	select {
	case l <- struct{}{}:
		return func() { <-l }, nil
	case <-ctx.Done():
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("something else is being done with this machine: it is started, stopped or put back. Try again when that has ended"))
	}
}

// detached is ctx for work that must come to its end when the caller leaves:
// it ends with this component only.
func (b *backend) detached(ctx context.Context) (context.Context, context.CancelFunc) {
	d, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(b.ctx, cancel)
	return d, func() { stop(); cancel() }
}

// path is a machine's log file.
func (b *backend) logPath(handle string) string {
	if b.env.StateDir == "" {
		return ""
	}
	return filepath.Join(b.env.StateDir, "logs", handle, "system.log")
}

// ---- configuration ----

func (b *backend) checkConfig(_ context.Context, raw json.RawMessage, binding bool) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	if c, err := sdk.Decode[Config](raw); err == nil && !binding && c.Project == "default" {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/project", Code: "reserved",
			Message: "default is Incus' own project, where your other instances are, and Kild restricts the project it works in. Take another name, such as kild"})
	}
	return d
}

func (b *backend) configure(ctx context.Context, raw json.RawMessage) error {
	c, err := b.cfg.Set(raw)
	if err != nil {
		return err
	}
	if b.cl.Load() != nil {
		return nil // settings apply on the next start (LiveReload is off)
	}
	if err := b.net.Check(); err != nil {
		return cannotStart(err)
	}
	cl := newClient(c, b.dial)
	early, cancel := before(ctx)
	info, _, err := b.look(early, cl)
	cancel()
	if err != nil {
		return cannotStart(err)
	}
	if err := b.net.Guard(ctx); err != nil {
		return cannotStart(fmt.Errorf("keep machines off this server's own network until they are in theirs: %w", err))
	}
	b.mu.Lock()
	b.info = info
	b.mu.Unlock()
	b.cl.Store(cl)
	go b.watchIncus(cl)
	return nil
}

// cannotStart is err for this component's page. The agent looks again slowly.
func cannotStart(err error) error {
	return errors.New(join(text(err), "Kild looks again every few minutes (component.supervisor.degraded.retry); to have it look now: sudo systemctl restart kild-agent"))
}

// ---- what this server can do ----

func (b *backend) GetCapabilities(context.Context, *connect.Request[containerv1.GetCapabilitiesRequest]) (*connect.Response[containerv1.GetCapabilitiesResponse], error) {
	v := &containerv1.VmSupport{}
	if s := b.server(); s.Version != "" {
		v.Version = "Incus " + s.Version
	}
	return connect.NewResponse(&containerv1.GetCapabilitiesResponse{Capabilities: &containerv1.Capabilities{
		Isolation: containerv1.Isolation_ISOLATION_VM, ExecTty: true, Checkpoint: containerv1.Checkpoint_CHECKPOINT_FS,
		Network: containerv1.NetworkAttachment_NETWORK_ATTACHMENT_NETNS, NativeArchitectures: []containerv1.Architecture{archOf(b.arch)},
		RestartSurvival: true, Vm: v, PauseReason: "a virtual machine does not sleep"}}), nil
}

func archOf(goarch string) containerv1.Architecture {
	switch goarch {
	case "amd64":
		return containerv1.Architecture_ARCHITECTURE_AMD64
	case "arm64":
		return containerv1.Architecture_ARCHITECTURE_ARM64
	case "riscv64":
		return containerv1.Architecture_ARCHITECTURE_RISCV64
	}
	return containerv1.Architecture_ARCHITECTURE_UNSPECIFIED
}

// selfTest is what the Doctor shows of this component (core/doctor SelfTest).
type selfTest struct {
	Status  string `json:"status"` // ok | warn | skip
	Value   string `json:"value"`
	Detail  string `json:"detail,omitempty"`
	Fix     string `json:"fix,omitempty"`
	Command string `json:"command,omitempty"`
}

func (b *backend) Fingerprint(ctx context.Context, _ *connect.Request[containerv1.FingerprintRequest]) (*connect.Response[containerv1.FingerprintResponse], error) {
	cl, err := b.conn()
	if err != nil {
		return nil, err
	}
	info, steps, err := b.look(ctx, cl)
	t := selfTest{Status: "ok", Value: "Incus " + info.Version}
	if err != nil {
		steps = append(steps, &componentv1.TestStep{Message: text(err)})
	}
	for _, s := range steps {
		if !s.Ok {
			t = selfTest{Status: "warn", Value: "not everything works", Detail: s.Message, Fix: "Do what it says, then look again with Test connection in " + settingsAt + ". Machines that run go on running meanwhile"}
			break
		}
	}
	if t.Status == "ok" && info.oldImport() {
		t.Status, t.Detail, t.Fix = "warn", "Backups of machines can be made, but not restored: "+info.Version+" cannot put one back into a restricted project.", "Update Incus to 7.0.2 (long-term support), or to 7.6 or newer: "+guide+"#what-the-machine-needs"
	}
	attrs := map[string]string{"engine": "incus", "engineVersion": info.Version, "project": cl.project, "storageDriver": info.PoolDriver, "socketIsRootEquivalent": "true"}
	if j, err := json.Marshal(t); err == nil {
		attrs["kild.selftest"] = string(j)
	}
	res := &containerv1.FingerprintResponse{Os: "linux", Kernel: info.Kernel, Architecture: archOf(b.arch), CpuCores: uint32(runtime.NumCPU()), Runtimes: []string{"qemu"}, Attributes: attrs} //nolint:gosec // fits
	var hw struct {
		Memory struct {
			Total uint64 `json:"total"`
		} `json:"memory"`
	}
	if _, err := cl.call(ctx, http.MethodGet, cl.url(nil, "resources"), nil, &hw); err == nil {
		res.MemoryBytes = hw.Memory.Total
	}
	return connect.NewResponse(res), nil
}

// before ends a bit earlier than ctx: whoever asked gives up at that time, and
// would not hear at which step an Incus hangs.
func before(ctx context.Context) (context.Context, context.CancelFunc) {
	end, ok := ctx.Deadline()
	if !ok {
		return ctx, func() {}
	}
	return context.WithDeadline(ctx, end.Add(-time.Until(end)/5))
}

// test backs "Test connection".
func (b *backend) test(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
	c, err := sdk.Decode[Config](raw)
	if err == nil {
		err = b.net.Check()
	}
	if err != nil {
		return &componentv1.TestConfigResponse{Message: err.Error()}
	}
	cl := newClient(&c, b.dial)
	ctx, cancel := before(ctx)
	defer cancel()
	info, steps, err := b.lookWith(ctx, &c, cl)
	res := &componentv1.TestConfigResponse{Ok: err == nil, Steps: steps, Message: "Incus " + info.Version + " runs virtual machines here"}
	for _, s := range steps {
		if !s.Ok {
			res.Ok, res.Message = false, s.Message
			break
		}
	}
	return res
}

// ---- the server ----

type serverInfo struct {
	Version    string
	Kernel     string
	Pool       string // for new machines
	PoolDriver string
}

// oldImport: versions known to refuse an archive in a restricted project.
// They keep the archive's volatile.* keys, which such a project forbids. The
// change (StripRestrictedVolatileConfig) is in 7.6 and went back into 7.0.2, and
// 7.1 to 7.5 are without it.
func (s serverInfo) oldImport() bool {
	from := func(v string) bool { return require.Compare(s.Version, v) >= 0 }
	return s.Version != "" && !from("7.6") && (!from("7.0.2") || from("7.1"))
}

// imageServers is the extension of Incus' API that limits a project to one
// image server. 6.0.6 and 6.22 have it, and the versions between do not.
const imageServers = "projects_restricted_image_servers"

func (b *backend) look(ctx context.Context, cl *client) (serverInfo, []*componentv1.TestStep, error) {
	return b.lookWith(ctx, b.cfg.Get(), cl)
}

// lookWith asks everything a machine needs, in order. err: this component
// cannot work until somebody changes something. A step that is not Ok without
// err may pass by itself: Incus is restarted, the image server is away.
func (b *backend) lookWith(ctx context.Context, c *Config, cl *client) (info serverInfo, steps []*componentv1.TestStep, _ error) {
	began := time.Now()
	step := func(name string, err error, ok string) error {
		s := &componentv1.TestStep{Name: name, Ok: err == nil, Message: ok, DurationMs: time.Since(began).Milliseconds()}
		if err != nil {
			s.Message = text(err)
		}
		steps, began = append(steps, s), time.Now()
		return err
	}
	var srv struct {
		Auth        string   `json:"auth"`
		Extensions  []string `json:"api_extensions"`
		Environment struct {
			Version string `json:"server_version"`
			Driver  string `json:"driver"`
			Kernel  string `json:"kernel_version"`
		} `json:"environment"`
	}
	_, err := cl.call(ctx, http.MethodGet, cl.url(nil), nil, &srv)
	if isDown(err) {
		missing := b.installed()
		if missing != nil {
			return info, steps, step("Reach Incus", fmt.Errorf("Incus is not installed on this server, or too old (%w), and virtual machines run on it. %s", missing, hostreq.Incus.Fix()), "") //nolint:staticcheck // a name
		}
		_ = step("Reach Incus", err, "")
		return info, steps, nil
	}
	if err == nil && srv.Auth != "trusted" {
		err = fmt.Errorf("Incus answers on %s, but does not let Kild's agent do anything. This may be the socket for users (incus-user). Set the main one in %s: %s", cl.where, settingsAt, sockets[0]) //nolint:staticcheck // a name
	}
	if step("Reach Incus", err, "It answers on "+cl.where) != nil {
		return info, steps, err
	}
	info.Version, info.Kernel = srv.Environment.Version, srv.Environment.Kernel
	if require.Compare(info.Version, hostreq.Incus.MinVersion) < 0 || !slices.Contains(srv.Extensions, imageServers) {
		err = fmt.Errorf("Incus is version %s here, and Kild needs %s, or 6.22 or newer: others cannot limit a project to one image server. The packages of Debian and Ubuntu are older. %s", //nolint:staticcheck // a name
			info.Version, hostreq.Incus.MinVersion, hostreq.Incus.Fix())
	}
	said := "Incus " + info.Version
	if info.oldImport() {
		said += ". It can make backups of machines, but not put them back: that takes 7.0.2 (long-term support), or 7.6 or newer"
	}
	if step("Version", err, said) != nil {
		return info, steps, err
	}
	if !strings.Contains(srv.Environment.Driver, "qemu") {
		err = b.whyNoVMs(ctx, cl)
	}
	if step("Virtual machines", err, "KVM and QEMU work") != nil {
		return info, steps, err
	}
	pool, err := findPool(ctx, cl, c.StoragePool)
	info.Pool, info.PoolDriver = pool.Name, pool.Driver
	said = fmt.Sprintf("Disks go to %s (%s)", pool.Name, pool.Driver)
	if pool.Driver == "dir" {
		said += ". On ZFS or btrfs a snapshot takes no time; here it copies the whole disk"
	}
	if _ = step("Storage pool", err, said); isDown(err) {
		return info, steps, nil
	}
	var p project
	if _, err = cl.call(ctx, http.MethodGet, cl.url(nil, "projects", cl.project), nil, &p); isCode(err, http.StatusNotFound) {
		err = step("Project", nil, "Kild makes "+cl.project+", a project of its own")
	} else {
		if err == nil {
			err = p.owned(cl.project)
		}
		err = step("Project", err, cl.project+" is Kild's own")
	}
	if isDown(err) {
		return info, steps, nil
	}
	if err != nil {
		return info, steps, err
	}
	list, err := b.images.get(ctx, c, b.arch)
	_ = step("Image server", err, fmt.Sprintf("%s offers %d systems for this server", c.ImageRemote, len(list)))
	return info, steps, nil
}

// whyNoVMs reads the reason from Incus' warnings.
func (b *backend) whyNoVMs(ctx context.Context, cl *client) error {
	var ws []struct {
		Type string `json:"type"`
		Last string `json:"last_message"`
	}
	why := "it did not say why; `sudo journalctl -u incus | grep -i qemu` does"
	if _, err := cl.call(ctx, http.MethodGet, cl.url(url.Values{"recursion": {"1"}}, "warnings"), nil, &ws); err == nil {
		for _, w := range ws {
			if strings.EqualFold(w.Type, "Instance type not operational") && w.Last != "" {
				why = w.Last
			}
		}
	}
	return errors.New(text(&apiError{http.StatusBadRequest, `Instance type "virtual-machine" is not supported on this server: ` + why}))
}

type pool struct {
	Name   string `json:"name"`
	Driver string `json:"driver"`
	Status string `json:"status"`
}

// findPool is the storage pool for new machines.
func findPool(ctx context.Context, cl *client, want string) (pool, error) {
	var all []pool
	if _, err := cl.call(ctx, http.MethodGet, cl.url(url.Values{"recursion": {"1"}}, "storage-pools"), nil, &all); err != nil {
		return pool{}, err
	}
	names := make([]string, len(all))
	for i, p := range all {
		names[i] = p.Name
	}
	if want == "" && len(all) > 1 {
		want = "default"
	}
	i := slices.Index(names, want)
	switch {
	case len(all) == 0:
		return pool{}, errors.New("Incus has no storage pool, the place where disks are kept. Make one in a plain directory: sudo incus admin init --minimal. Or choose one on ZFS or btrfs, whose snapshots take no time: sudo incus admin init") //nolint:staticcheck // a name
	case want == "":
		return all[0], nil
	case i < 0:
		return pool{}, fmt.Errorf("Incus has no storage pool named %s; there are %s. Set one of them as the storage pool in %s", want, strings.Join(names, ", "), settingsAt) //nolint:staticcheck // a name
	}
	return all[i], nil
}

type project struct {
	Config map[string]string `json:"config"`
}

const keyManaged = "user.kild.managed"

// owned refuses a project that somebody else made: restricting it would break what is in it.
func (p project) owned(name string) error {
	if p.Config[keyManaged] == "true" {
		return nil
	}
	return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("Incus has a project named %s that Kild did not make, and Kild works only in one of its own. Set another name as the Incus project in %s, or, if nothing is in that one, delete it: sudo incus project delete %s", name, settingsAt, name)) //nolint:staticcheck // a name
}

// projectConfig restricts Kild's project: no directories of the host, no raw
// configuration, images from one server. So a mistake in this package would
// still not hand out the host.
func projectConfig(imageRemote string) map[string]string {
	host := ""
	if u, err := url.Parse(imageRemote); err == nil {
		host = u.Host
	}
	return map[string]string{
		keyManaged: "true", "features.images": "true", "features.profiles": "true", "features.storage.volumes": "true", "features.networks": "false",
		"restricted": "true", "restricted.devices.nic": "allow", "restricted.devices.disk": "block", "restricted.snapshots": "allow", "restricted.backups": "allow",
		"restricted.images.servers": host,
	}
}

// ensureProject makes Kild's project, and puts its restrictions back if somebody changed them.
func (b *backend) ensureProject(ctx context.Context, cl *client) error {
	want := projectConfig(b.cfg.Get().ImageRemote)
	const says = "Kild's virtual machines. Made and used by Kild only"
	var p project
	_, err := cl.call(ctx, http.MethodGet, cl.url(nil, "projects", cl.project), nil, &p)
	if isCode(err, http.StatusNotFound) {
		_, err = cl.call(ctx, http.MethodPost, cl.url(nil, "projects"), map[string]any{"name": cl.project, "description": says, "config": want}, nil)
		return err
	}
	if err != nil {
		return err
	}
	if err := p.owned(cl.project); err != nil {
		return err
	}
	config, same := maps.Clone(want), true
	for k, v := range p.Config {
		if w, ok := want[k]; ok {
			same = same && w == v
		} else if strings.HasPrefix(k, "restricted.") {
			same = false // loosened by hand
		} else {
			config[k] = v // a limit that the admin set
		}
	}
	if same && len(config) == len(p.Config) {
		return nil
	}
	b.env.Logger.Warn("putting the restrictions of Kild's Incus project back", "project", cl.project)
	_, err = cl.call(ctx, http.MethodPut, cl.url(nil, "projects", cl.project), map[string]any{"description": says, "config": config}, nil)
	return err
}
