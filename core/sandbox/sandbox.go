// Package sandbox runs sandboxes (D90, docs/10): short-lived, isolated
// workloads created straight through the API, on a container backend that
// checkpoints (c/gvisor; c/fake in development). Pause is a checkpoint that
// stops the workload, resume restores it, a snapshot is a checkpoint that
// leaves it running, and a new sandbox can start from a snapshot. Operations
// follow E2B's SDK (create, commands.run, files, setTimeout, kill, list,
// pause/resume) so an E2B-compatible layer can be added later (D21).
//
// Sandboxes are runtime objects, not canvas resources: records (kind
// sandbox and sandbox.snapshot, scope environment), with sandbox.updated,
// sandbox.deleted, sandbox.snapshot.updated and sandbox.snapshot.deleted on
// env.<id>. Every limit is a sandbox.* config entry.
package sandbox

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/doctor"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/gpu"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
)

const (
	KindSandbox  = "sandbox"
	KindSnapshot = "sandbox.snapshot"
	KindLeftover = "sandbox.leftover"
	KindImage    = "sandbox.image" // the digest that a tag had last, by its reference

	LabelSandbox = "kild.sandbox"             // the sandbox id
	LabelEnv     = "kild.sandbox.environment" // its environment (one List per environment)

	StateCreating = "creating"
	StateRunning  = "running"
	StatePausing  = "pausing"
	StatePaused   = "paused"
	StateResuming = "resuming"
	StateStopped  = "stopped" // its process ended on its own
	StateFailed   = "failed"
	StateLost     = "lost" // its node was removed without stopping it; it may still run there (nodes.go)

	NetIsolated = "isolated"
	NetPrivate  = "private"
	NetNone     = "none"
)

var scopes = config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

var (
	SetEnabled = config.NewBool("sandbox.enabled", true,
		config.Desc("Sandboxes", "Allow sandboxes: isolated machines created through the API or the Sandboxes tab, for running untrusted or generated code."), scopes)
	setBackend = config.NewString("sandbox.backend", "",
		config.Desc("Sandbox backend", "Container backend instance id sandboxes run on. Empty: the first c/gvisor instance, else the agent's \"agent:gvisor\", else c/microvm, else c/fake (development). "+
			"Pause, resume and snapshots need a backend that checkpoints (c/gvisor, c/microvm). On c/microvm, which needs KVM, each sandbox has a kernel of its own and starts from a template that booted before, and new dev boxes are refused: set it only for projects without them."), scopes, config.IsAdvanced(), config.WidgetOf("instance:c"))
	setImage = config.NewString("sandbox.image", "cr.hf.co/lu2000luk/boxes:base-alpine",
		config.Desc("Default image", "The image a sandbox starts from when the request names none. It needs a shell and coreutils for files and commands."), scopes)
	setPresets = config.Register(config.Def{Key: "sandbox.image.presets", Kind: config.JSON, Default: json.RawMessage(defaultPresets),
		Title: "Image presets", Group: "sandbox", Scopes: []config.Scope{config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment},
		Description: `Images the create dialog offers in one click: [{"name":"Alpine","image":"cr.hf.co/lu2000luk/boxes:base-alpine"}]. Any image still works when typed. With "warmup":"npm ci" that command runs once when the image's template is made (sandboxes on c/microvm), and every sandbox starts with what it did.`})
	setMorePresets = config.Register(config.Def{Key: "sandbox.image.more_presets", Kind: config.JSON, Default: json.RawMessage(defaultMorePresets),
		Title: "More image presets", Group: "sandbox", Scopes: []config.Scope{config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment},
		Description: `Images listed under "View other presets" in the create dialog, same shape as sandbox.image.presets.`})
	setCommand = config.NewString("sandbox.command", `trap 'exit 0' TERM INT; while :; do sleep 3600 & wait $!; done`,
		config.Desc("Keep-alive command", "Runs as the sandbox's main process (through /bin/sh -c) so it stays up between commands. Empty: the image's own command."), scopes, config.IsAdvanced())
	// SetShell is the terminal and SSH shell in sandboxes (core/terminal picks it when empty).
	SetShell = config.NewString("sandbox.shell", "",
		config.Desc("Sandbox shell", "The program a sandbox's terminal and SSH sessions run, e.g. /bin/zsh. Empty: terminal.shell, else the image's own (its user's login shell, then $SHELL, then terminal.shells). Commands (exec) always run with /bin/sh -c."), scopes)
	setNetwork = config.NewEnum("sandbox.network", NetIsolated, []string{NetIsolated, NetPrivate, NetNone},
		config.Desc("Default network", "isolated: internet access under the project's egress policy, no route to the environment's services. "+
			"private: also on the environment's private network. none: loopback only."), scopes)
	setCPU = config.NewFloat("sandbox.cpu.default", 1,
		config.Desc("Default CPU", "vCPUs a sandbox gets when the request asks for none."), config.Range(0.25, 64), config.StepOf(0.25), config.UnitOf("vCPU"), scopes)
	setCPUMax = config.NewFloat("sandbox.cpu.max", 4,
		config.Desc("Most CPU", "The most vCPUs one sandbox may ask for."), config.Range(0.25, 256), config.StepOf(0.25), config.UnitOf("vCPU"), scopes)
	setMemory = config.NewInt("sandbox.memory.default", 1<<30,
		config.Desc("Default memory", "Memory a sandbox gets when the request asks for none."), config.Range(64<<20, 1<<40), config.UnitOf("bytes"), scopes)
	setMemoryMax = config.NewInt("sandbox.memory.max", 8<<30,
		config.Desc("Most memory", "The most memory one sandbox may ask for."), config.Range(64<<20, 1<<42), config.UnitOf("bytes"), scopes)
	setMaxPerEnv = config.NewInt("sandbox.max_per_environment", 20,
		config.Desc("Sandboxes per environment", "How many sandboxes (running or paused) an environment may hold."), config.Range(1, 10000), scopes)
	setTimeout = config.NewDuration("sandbox.timeout", 20*time.Minute,
		config.Desc("Default timeout", "A sandbox's base time: how long it lives without activity, unless the create, resume or setTimeout request asks for another length. "+
			"A command, keep_alive or its last terminal leaving refills it; time added with timeout/add is used up first and never refilled. Nothing runs down while a terminal is attached or it is held. At 0, sandbox.timeout_action happens."),
		config.UnitOf("ms"), config.Range(10_000, 30*24*3_600_000), scopes)
	setExtraMax = config.NewDuration("sandbox.extra_max", 24*time.Hour,
		config.Desc("Most added time", "The most extra time a sandbox can hold from timeout/add (\"Add 10 min\"); adding past it is cut to it, and the answer says so."),
		config.UnitOf("ms"), config.Range(0, 365*24*3_600_000), scopes)
	setHoldIdle = config.NewDuration("sandbox.hold_idle", time.Hour,
		config.Desc("Hold without requests", "A held sandbox's time does not run down; when no request touches it for this long, the hold ends by itself and its time runs down again from where it was."),
		config.UnitOf("ms"), config.Range(10_000, 30*24*3_600_000), scopes)
	setTimeoutMax = config.NewDuration("sandbox.timeout_max", 24*time.Hour,
		config.Desc("Longest timeout", "The longest timeout a request or setTimeout may ask for."), config.UnitOf("ms"), config.Range(10_000, 365*24*3_600_000), scopes)
	setForever = config.NewBool("sandbox.run_forever", true,
		config.Desc("Allow Run forever", "Whether people may switch Run forever on for a sandbox: no timeout pauses or deletes it, whatever sandbox.timeout_max allows, until somebody deletes it. Off: nobody can switch it on any more; those that have it keep it."), scopes)
	setTimeoutAction = config.NewEnum("sandbox.timeout_action", "pause", []string{"pause", "delete"},
		config.Desc("On timeout", "pause: checkpoint it (resume brings it back exactly as it was; needs a backend that checkpoints, else it is deleted). delete: delete it and what it held."), scopes)
	setPausedRetention = config.NewDuration("sandbox.paused_retention", 7*24*time.Hour,
		config.Desc("Keep paused sandboxes", "A sandbox paused this long is deleted, with its saved memory and files. 0: keep them until deleted."),
		config.UnitOf("ms"), config.Range(0, 365*24*3_600_000), scopes)
	setCreateTimeout = config.NewDuration("sandbox.create_timeout", 5*time.Minute,
		config.Desc("Start timeout", "How long pulling the image and starting a sandbox may take before it fails."), config.UnitOf("ms"), config.Range(5_000, 3_600_000), scopes)
	setImageTimeout = config.NewDuration("sandbox.image_check_timeout", 3*time.Second,
		config.Desc("Look for a newer image", "A sandbox that starts from its image first asks the registry whether the tag has a new version, for at most this long. Without an answer it takes the version it had last. 0: never ask; a machine then keeps the version that it pulled first."),
		config.UnitOf("ms"), config.Range(0, 60_000), config.IsAdvanced(), scopes)
	setSaveTimeout = config.NewDuration("sandbox.save_timeout", 10*time.Minute,
		config.Desc("Save and restore timeout", "How long saving a sandbox's memory and files, or bringing them back, may take. After that Kild goes by what the backend shows."),
		config.UnitOf("ms"), config.Range(5_000, 24*3_600_000), config.IsAdvanced(), scopes)
	setExecTimeout = config.NewDuration("sandbox.exec.timeout", time.Minute,
		config.Desc("Command timeout", "How long a command may run when the request sets no timeoutMs. 0: no limit."), config.UnitOf("ms"), config.Range(0, 24*3_600_000), scopes)
	setExecMaxOutput = config.NewInt("sandbox.exec.max_output_bytes", 10<<20,
		config.Desc("Command output kept", "A command's stdout and stderr kept for a non-streamed answer; past it the output is cut and marked truncated. Streams send everything."),
		config.Range(1024, 1<<30), config.UnitOf("bytes"), scopes)
	setMaxSnapshots = config.NewInt("sandbox.snapshots.max_per_environment", 50,
		config.Desc("Snapshots per environment", "How many sandbox snapshots an environment may keep."), config.Range(0, 10000), scopes)
	setStartPoll = config.NewDuration("sandbox.start_poll_interval", 200*time.Millisecond,
		config.Desc("Start check interval", "How often a starting sandbox is checked until it runs."), config.UnitOf("ms"), config.Range(10, 60_000), config.IsAdvanced())
	setPullPublishEvery = config.NewDuration("sandbox.pull.publish_interval", 500*time.Millisecond,
		config.Desc("Pull progress interval", "While a starting sandbox pulls its image, how often its progress (bytes, speed, time left) is sent to the people watching. Phase changes are sent at once."),
		config.UnitOf("ms"), config.Range(100, 60_000), config.IsAdvanced(), scopes)
	setPullSpeedWindow = config.NewDuration("sandbox.pull.speed_window", 5*time.Second,
		config.Desc("Pull speed smoothing", "Time constant of the moving average behind a sandbox pull's speed and time left: longer is steadier, shorter follows changes faster."),
		config.UnitOf("ms"), config.Range(500, 120_000), config.IsAdvanced(), scopes)
	setReapEvery = config.NewDuration("sandbox.reap_interval", 30*time.Second,
		config.Desc("Timeout check interval", "How often sandboxes past their timeout or paused retention are handled."), config.UnitOf("ms"), config.Range(1000, 3_600_000), config.IsAdvanced())
)

// Sandbox is one sandbox as the API shows it.
type Sandbox struct {
	ID            string            `json:"id" doc:"sandbox_… id."`
	EnvironmentID string            `json:"environmentId"`
	ProjectID     string            `json:"projectId"`
	Name          string            `json:"name"`
	Image         string            `json:"image"`
	State         string            `json:"state" enum:"creating,running,pausing,paused,resuming,stopped,failed,lost" doc:"lost: its node was removed from Kild without stopping it, so it may still run on that machine."`
	Message       string            `json:"message,omitempty" doc:"What it is doing, or what went wrong and how to fix it."`
	Backend       string            `json:"backend" doc:"The container backend instance it runs on."`
	Node          string            `json:"node,omitempty" doc:"The node it runs on, for its whole life. Absent: the server's own machine."`
	NodeName      string            `json:"nodeName,omitempty"`
	CPU           float64           `json:"cpu" doc:"vCPUs."`
	MemoryBytes   int64             `json:"memoryBytes"`
	Network       string            `json:"network" enum:"isolated,private,none"`
	Metadata      map[string]string `json:"metadata,omitempty" doc:"The caller's own key/values (E2B metadata)."`
	FromSnapshot  string            `json:"fromSnapshot,omitempty" doc:"The snapshot it started from."`
	CanCheckpoint bool              `json:"canCheckpoint" doc:"Its backend can pause, resume and snapshot it."`
	// The create request's choices for its timeout (SandboxCreate).
	DeleteOnTimeout      bool          `json:"deleteOnTimeout" doc:"Its timeout deletes it, whatever sandbox.timeout_action says."`
	SnapshotBeforeDelete bool          `json:"snapshotBeforeDelete" doc:"Its timeout saves a snapshot before deleting it."`
	RunForever           bool          `json:"runForever" doc:"No timeout pauses or deletes it, and it stays while it is paused, until somebody deletes it (POST /v1/sandboxes/{id}/run_forever)."`
	TimeoutAt            time.Time     `json:"timeoutAt" doc:"When sandbox.timeout_action happens if its time keeps running down: timer.at + timer.leftMs. While timer.state is not ticking it is where it would be if ticking resumed at timer.at."`
	Timer                *Timer        `json:"timer,omitempty" doc:"Its timeout: base and extra time left, and whether they run down (D151)."`
	PausedAt             *time.Time    `json:"pausedAt,omitempty"`
	CreatedBy            string        `json:"createdBy,omitempty"`
	CreatedAt            time.Time     `json:"createdAt"`
	UpdatedAt            time.Time     `json:"updatedAt"`
	Ports                []SandboxPort `json:"ports,omitempty" doc:"Its exposed ports (POST /v1/sandboxes/{id}/ports)."`
	BootMs               int64         `json:"bootMs,omitempty" doc:"How long its start took in milliseconds, not counting the image pull (pullMs). Absent while it starts, when it failed to start, and for sandboxes started before Kild measured it. Resume does not change it."`
	StartedFrom          string        `json:"startedFrom,omitempty" enum:"cold,snapshot,pool,resume" doc:"What it runs from since it last started or resumed. cold: its image. snapshot: saved memory, its image's template (GET /v1/sandboxes/pool) or the snapshot it was made from. pool: a machine that waited for it. resume: its own memory after a pause. Absent where the backend does not say."`
	StartMs              int64         `json:"startMs,omitempty" doc:"How long that took in milliseconds, without the image pull."`
	StartNote            string        `json:"startNote,omitempty" doc:"Why it started cold although there was a template."`
	PullMs               int64         `json:"pullMs,omitempty" doc:"How long its start spent pulling and extracting the image, in milliseconds. Absent when the image was already on the server or the backend does not report pulls."`
	// Pull is never stored: Get and List fill it in while it starts.
	Pull *deploy.PullState `json:"pull,omitempty" doc:"While it starts (state creating) and the backend reports pulls: its image pull, with phase, bytes, per-layer progress, a smoothed speed and the time left. Live updates are sandbox.pull events on env.<id> (typed kild.live.v1.ImagePull with resourceId = this sandbox's id; ephemeral)."`
}

// SandboxSnapshot is a saved sandbox (memory and files) new sandboxes can start from.
type SandboxSnapshot struct {
	ID            string    `json:"id" doc:"sbsnap_… id (the backend's checkpoint id)."`
	SandboxID     string    `json:"sandboxId" doc:"The sandbox it was taken from (it may be gone)."`
	EnvironmentID string    `json:"environmentId"`
	ProjectID     string    `json:"projectId"`
	Name          string    `json:"name"`
	Image         string    `json:"image"`
	Backend       string    `json:"backend"`
	Node          string    `json:"node,omitempty" doc:"The node it is saved on; sandboxes started from it run there. Absent: the server's own machine."`
	NodeName      string    `json:"nodeName,omitempty"`
	Lost          bool      `json:"lost,omitempty" doc:"Its node was removed from Kild, so it cannot be used any more."`
	CPU           float64   `json:"cpu"`
	MemoryBytes   int64     `json:"memoryBytes"`
	Network       string    `json:"network"`
	SizeBytes     int64     `json:"sizeBytes"`
	ImageDigest   string    `json:"imageDigest,omitempty" doc:"The image it was saved with (sha256:…), which a sandbox started from it runs even when the tag moved. Empty when the backend did not report it (older snapshots)."`
	CreatedBy     string    `json:"createdBy,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
}

// snapRecord is what is stored for a snapshot: the view plus what a restore
// must repeat exactly (gVisor validates the restored spec against the saved one).
type snapRecord struct {
	SandboxSnapshot
	Command []string `json:"command"` // see record.Command
}

// record is what is stored: the view plus the backend's handles.
type record struct {
	Sandbox
	// Command is its main process's argv as started: [] means the image's own,
	// nil means not known (started before Kild stored it; sandbox.command then).
	// A snapshot keeps it, so a sandbox started from it restores with the same argv.
	Command     []string `json:"command"`
	WorkspaceID string   `json:"workspaceId,omitempty"`
	Handle      string   `json:"handle,omitempty"`
	Checkpoint  string   `json:"checkpoint,omitempty"` // the pause checkpoint, from the moment it is asked for
	NetInstance string   `json:"netInstance,omitempty"`
	Attachment  string   `json:"attachment,omitempty"`
	AccessToken string   `json:"accessToken,omitempty"` // lets requests into its private ports (ports.go)
	Clock       clock    `json:"clock"`                 // its timeout (timer.go)
	// Set by Kild's own callers (SandboxCreate): its volumes, and a timeout that pauses.
	Mounts         []Mount `json:"mounts,omitempty"`
	PauseOnTimeout bool    `json:"pauseOnTimeout,omitempty"`
	OnlyCopy       bool    `json:"onlyCopy,omitempty"`
	// GPU is what it asks its machine for.
	GPU gpu.Request `json:"gpu,omitzero"`
	// EgressAllow is its own allow-list (SandboxCreate); it holds again after every resume.
	EgressAllow []string `json:"egressAllow,omitzero"` // empty: nothing; absent: no list of its own
	// EgressGrants are hosts that a person allowed it while it ran (SetGrants).
	EgressGrants []string `json:"egressGrants,omitempty"`
	// EgressUnsure: the network may let it reach more than this record says, since a change got no answer. The reaper asks again.
	EgressUnsure bool `json:"egressUnsure,omitempty"`
	// FromFiles: it starts from saved files and not from the memory saved with them.
	FromFiles bool `json:"fromFiles,omitempty"`
	// Since is when the pause or resume in progress began (settle.go).
	Since time.Time `json:"since,omitzero"`
}

// Components is what the manager reaches (deploy.Components satisfies it).
type Components interface {
	Container(id string) (containerv1connect.ContainerServiceClient, error)
	Network(id string) (networkv1connect.NetworkServiceClient, error)
	Instances(ctx context.Context, kind string) ([]*domain.ComponentInstance, error)
}

// Options builds a Manager.
type Options struct {
	Store      store.Store
	Config     *config.Resolver
	Components Components
	Logger     *slog.Logger
	// Egress is the project's egress policy for a sandbox's network (the
	// net agent's deploy.EgressPolicy with no resource). nil: the node's default.
	Egress func(ctx context.Context, projectID, envID string) (*networkv1.EgressPolicy, error)
	Now    func() time.Time
	// Routing reaches the routers for exposed ports (ports.go; UseRouting).
	Routing Routing
	// Nodes are the other machines. nil: there are none.
	Nodes Nodes
	// FreeMemory is the memory the server's own machine has left; ok false when unknown.
	FreeMemory func() (bytes uint64, ok bool)
	// Owners looks up who is at work now, once for any number of sandboxes. Its
	// answer says from a sandbox's metadata what it belongs to ("dev box",
	// "coding task", "" for nothing), and whether that is using it.
	Owners func(ctx context.Context) (func(metadata map[string]string) (kind string, busy bool), error)
	// Path is nil while the server and a node share a network, else why they do
	// not. Where is a workload's address on a node, "" when it has none that can
	// be reached. Image is a reference as the node has to ask for it. nil: nodes share no network.
	// Dead is Path's reason only when the way there is known to be broken, not while nobody can tell.
	Path  func(node string) error
	Dead  func(node string) error
	Where func(node, workload string) string
	Image func(node, ref string) (string, error)
	// Memory is what a node ("" the server's machine) has free and in all; ok
	// false when unknown. nil: no machine waits for a sandbox (pool.go).
	Memory func(node string) (free, total uint64, ok bool)
	// Digest asks an image's registry for its digest now. nil: nobody looks for a new version of an image.
	Digest func(ctx context.Context, ref string) (string, error)
	// Runs refuses an image that has no build for the machine of a backend
	// instance, before anything is made; nil also when nobody knows. nil: nobody is asked.
	Runs func(ctx context.Context, chain config.Chain, backend, image string) error
	// PoolChanged tells people that the warm pool looks different now.
	PoolChanged func()
	// Pull publishes a starting sandbox's image pull (pull.go). nil: not published.
	Pull func(envID string, p deploy.PullState)
}

// Manager runs sandboxes.
type Manager struct {
	st    store.Store
	cfg   *config.Resolver
	comps Components
	log   *slog.Logger
	o     Options

	mu       sync.Mutex
	locks    map[string]*sync.Mutex
	booting  map[string]context.CancelFunc
	pulls    map[string]*pullWatch // sandbox id → its start's image pull (pull.go)
	attached map[string]int        // sandbox id → terminal and SSH sessions attached (timer.go)
	commands map[string]int        // sandbox id → commands running now (exec.go)
	caps     map[string]*containerv1.Capabilities
	unkept   map[string][]string // sandbox id → of its grants only these may stay, while the store does not take that (network.go)
	reaping  map[string]bool     // node id ("" the server's machine) → a pass over it runs
	pool     *pool               // warm starts (pool.go)

	changed atomic.Bool   // a project's outbound policy may be another one since the reaper looked (network.go)
	wake    chan struct{} // the reaper looks now

	ctx  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup
}

// New builds a manager; Start runs its timeout loop.
func New(o Options) *Manager {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{st: o.Store, cfg: o.Config, comps: o.Components, log: o.Logger, o: o,
		locks: map[string]*sync.Mutex{}, booting: map[string]context.CancelFunc{}, pulls: map[string]*pullWatch{}, attached: map[string]int{}, commands: map[string]int{}, caps: map[string]*containerv1.Capabilities{}, unkept: map[string][]string{}, reaping: map[string]bool{}, pool: newPool(), wake: make(chan struct{}, 1), ctx: ctx, stop: cancel}
	m.changed.Store(true) // while nobody ran, nobody saw a change either
	return m
}

// Env is the environment a call works in.
type Env struct{ ID, ProjectID, WorkspaceID string }

// defaultPresets are the image presets offered out of the box: shells with coreutils, ready for agents.
const defaultPresets = `[
  {"name": "Alpine", "image": "cr.hf.co/lu2000luk/boxes:base-alpine"},
  {"name": "Ubuntu", "image": "cr.hf.co/lu2000luk/boxes:base-ubuntu"},
  {"name": "Debian", "image": "cr.hf.co/lu2000luk/boxes:base-debian"},
  {"name": "Nix", "image": "cr.hf.co/lu2000luk/boxes:base-nix"}
]`

// defaultMorePresets are the other tags of the same boxes repository: AI tooling and build toolchains.
const defaultMorePresets = `[
  {"name": "AI · Ubuntu", "image": "cr.hf.co/lu2000luk/boxes:ai-ubuntu"},
  {"name": "AI · Debian", "image": "cr.hf.co/lu2000luk/boxes:ai-debian"},
  {"name": "AI · NixOS", "image": "cr.hf.co/lu2000luk/boxes:ai-nixos"},
  {"name": "Build · Debian", "image": "cr.hf.co/lu2000luk/boxes:build-debian"}
]`

// ImagePreset is one entry of sandbox.image.presets.
type ImagePreset struct {
	Name   string `json:"name"`
	Image  string `json:"image"`
	Warmup string `json:"warmup,omitempty" doc:"A command (/bin/sh -c) that runs once before the image's template is saved, such as one that loads packages. Whatever it leaves is in every sandbox that starts from it, so never a secret."`
}

// Defaults are what a create that names nothing gets in an environment.
type Defaults struct {
	Presets        []ImagePreset  `json:"presets" doc:"sandbox.image.presets: images offered in one click."`
	MorePresets    []ImagePreset  `json:"morePresets" doc:"sandbox.image.more_presets: images listed under View other presets."`
	Image          string         `json:"image"`
	CPU            float64        `json:"cpu"`
	MemoryBytes    int64          `json:"memoryBytes"`
	Network        string         `json:"network"`
	TimeoutSeconds int            `json:"timeoutSeconds"`
	TimeoutAction  string         `json:"timeoutAction" enum:"pause,delete" doc:"sandbox.timeout_action: what its timeout does unless the request says."`
	RunForever     bool           `json:"runForever" doc:"sandbox.run_forever: whether Run forever may be switched on here."`
	Node           string         `json:"node,omitempty" doc:"sandbox.node: where a new one runs unless the request says. Only with nodes."`
	Nodes          []nodes.Option `json:"nodes,omitempty" doc:"The machines to pick from, the server's own first. Absent while no other machine was added."`
}

// presets reads a list of {name, image} setting; a broken one offers none (and says so in the log).
func (m *Manager) presets(key string, c config.Chain) []ImagePreset {
	var out []ImagePreset
	raw, _ := json.Marshal(m.cfg.Resolve(key, c).Value)
	if err := json.Unmarshal(raw, &out); err != nil {
		m.log.Warn("sandbox: "+key+" is not a list of {name, image}; offering none", "err", err)
	}
	return slices.DeleteFunc(out, func(p ImagePreset) bool { return strings.TrimSpace(p.Image) == "" })
}

// Defaults resolves env's sandbox.* defaults (the create dialog shows them as placeholders).
func (m *Manager) Defaults(env Env) Defaults {
	c := env.chain()
	d := Defaults{Presets: m.presets(setPresets.Key, c), MorePresets: m.presets(setMorePresets.Key, c), Image: setImage.Get(m.cfg, c), CPU: setCPU.Get(m.cfg, c), MemoryBytes: int64(setMemory.Get(m.cfg, c)),
		Network: setNetwork.Get(m.cfg, c), TimeoutSeconds: int(setTimeout.Get(m.cfg, c) / time.Second), TimeoutAction: setTimeoutAction.Get(m.cfg, c), RunForever: setForever.Get(m.cfg, c)}
	if m.o.Nodes != nil && m.o.Nodes.Exists() {
		d.Node = setNode.Get(m.cfg, c)
		d.Nodes = append([]nodes.Option{{ID: NodeServer, Name: "Server", Arch: runtime.GOARCH, Usable: true}}, m.o.Nodes.Names()...)
		for i, n := range d.Nodes {
			if n.Usable && hasGVisor(n.Name, n.Arch) != nil && (n.ID != NodeServer || setBackend.Get(m.cfg, c) == "") {
				d.Nodes[i].Usable, d.Nodes[i].Reason = false, "gVisor, which sandboxes run in, does not exist for "+n.Arch
			}
		}
	}
	return d
}

// Largest is what one sandbox may have at most (sandbox.cpu.max, sandbox.memory.max).
func Largest(cfg *config.Resolver, chain config.Chain) (cpu float64, memory int64) {
	return setCPUMax.Get(cfg, chain), int64(setMemoryMax.Get(cfg, chain))
}

func (e Env) chain() config.Chain {
	c := config.Chain{{Scope: config.ScopeInstance}}
	if e.WorkspaceID != "" {
		c = append(c, config.Ref{Scope: config.ScopeWorkspace, ID: e.WorkspaceID})
	}
	return append(c, config.Ref{Scope: config.ScopeProject, ID: e.ProjectID}, config.Ref{Scope: config.ScopeEnvironment, ID: e.ID})
}

func (r *record) env() Env {
	return Env{ID: r.EnvironmentID, ProjectID: r.ProjectID, WorkspaceID: r.WorkspaceID}
}

// Problem is an error a person can act on: what happened, why, how to fix it.
type Problem struct {
	Status              int
	Code, Title, Detail string
}

func (p *Problem) Error() string                          { return p.Title + ": " + p.Detail }
func (p *Problem) Problem() (int, string, string, string) { return p.Status, p.Code, p.Title, p.Detail }

func problem(status int, code, title, detail string) *Problem {
	return &Problem{Status: status, Code: code, Title: title, Detail: detail}
}

// backendErr explains a failed backend call.
func backendErr(what, backend string, err error) error {
	var p *Problem
	if errors.As(err, &p) {
		return err
	}
	var away interface { // a node that is out of reach explains itself (core/nodes)
		error
		Problem() (int, string, string, string)
	}
	if errors.As(err, &away) {
		return problem(away.Problem())
	}
	switch connect.CodeOf(err) {
	case connect.CodeUnimplemented:
		return problem(409, "unsupported", "The backend cannot "+what,
			fmt.Sprintf("%s does not support it (%v). Sandboxes that pause, resume and snapshot need c/gvisor or c/microvm: add one in Settings → Components and set sandbox.backend to its id.", backend, cmsg(err)))
	case connect.CodeFailedPrecondition, connect.CodeAlreadyExists:
		return problem(409, "conflict", "Cannot "+what+" now", cmsg(err))
	case connect.CodeNotFound:
		return problem(404, "not_found", "Not on the backend", cmsg(err)+". It may have been deleted on the host; delete the sandbox and create it again.")
	case connect.CodeInvalidArgument:
		return problem(422, "invalid", "Not valid", cmsg(err))
	case connect.CodeUnavailable:
		return problem(503, "backend_unavailable", "The sandbox backend is not running",
			fmt.Sprintf("%s did not answer (%v). Check it in Settings → Components; it restarts on its own after a crash.", backend, cmsg(err)))
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	return problem(502, "backend", "The sandbox backend failed to "+what, fmt.Sprintf("%s: %v", backend, cmsg(err)))
}

// cmsg is a connect error's own message, without the code prefix.
func cmsg(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return nodes.Clean(ce.Message(), maxSaid)
	}
	return nodes.Clean(err.Error(), maxSaid)
}

// lock serialises the operations on one sandbox.
func (m *Manager) lock(id string) func() {
	m.mu.Lock()
	l := m.locks[id]
	if l == nil {
		l = &sync.Mutex{}
		m.locks[id] = l
	}
	m.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// tryLock is lock for a caller that would rather not wait.
func (m *Manager) tryLock(id string) (unlock func(), ok bool) {
	m.mu.Lock()
	l := m.locks[id]
	if l == nil {
		l = &sync.Mutex{}
		m.locks[id] = l
	}
	m.mu.Unlock()
	return l.Unlock, l.TryLock()
}

// ---- records ----

func (m *Manager) load(ctx context.Context, ops store.Ops, id string) (*record, error) {
	r, err := ops.GetRecord(ctx, KindSandbox, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, problem(404, "not_found", "No such sandbox", id+" does not exist: it was deleted, or its timeout deleted it (sandbox.timeout_action).")
		}
		return nil, err
	}
	var rec record
	if err := json.Unmarshal(r.Data, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// Get loads a sandbox (callers check access on its environment).
func (m *Manager) Get(ctx context.Context, id string) (*Sandbox, error) {
	rec, err := m.load(ctx, m.st, id)
	if err != nil {
		return nil, err
	}
	m.live(ctx, rec.Backend, []*record{rec})
	m.refreshPorts(rec)
	m.withPull(rec)
	m.show(rec, m.o.Now())
	return &rec.Sandbox, nil
}

// save stores rec and tells the environment.
func (m *Manager) save(ctx context.Context, rec *record) error {
	rec.UpdatedAt = m.o.Now().UTC()
	rec.Pull = nil
	m.show(rec, m.o.Now())
	if caps, ok := m.capabilities(ctx, rec.Backend); ok { // unknown: what was saved before still holds
		rec.CanCheckpoint = canCheckpoint(caps) && rec.GPU.Count == 0
	}
	m.refreshPorts(rec)
	err := m.st.Tx(ctx, func(tx store.Tx) error {
		if err := tx.PutRecord(ctx, &store.Record{Kind: KindSandbox, ID: rec.ID, Scope: "environment", ScopeID: rec.EnvironmentID, Data: mustJSON(rec)}); err != nil {
			return err
		}
		return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(rec.EnvironmentID), "sandbox.updated", rec.ID, rec.Sandbox))
	})
	m.portsMoved(rec, err)
	return err
}

// portsMoved asks the routers for a sync when a sandbox with exposed ports
// changed (paused, resumed, gone), so its routes go or come back at once.
func (m *Manager) portsMoved(rec *record, err error) {
	if err == nil && len(rec.Ports) > 0 && m.o.Routing.Resync != nil {
		m.o.Routing.Resync()
	}
}

func (m *Manager) remove(ctx context.Context, rec *record) error {
	err := m.st.Tx(ctx, func(tx store.Tx) error {
		if err := tx.DeleteRecord(ctx, KindSandbox, rec.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(rec.EnvironmentID), "sandbox.deleted", rec.ID, map[string]string{"id": rec.ID}))
	})
	m.portsMoved(rec, err)
	return err
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// all lists every record of kind in the environments (nil: everywhere), page by page.
func all[T any](ctx context.Context, ops store.Ops, kind string, envIDs []string) ([]*T, error) {
	var out []*T
	p := store.Page{Limit: 500}
	for {
		l, err := ops.ListRecords(ctx, store.RecordFilter{Kind: kind, Scope: "environment", ScopeIDs: envIDs}, p)
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			v := new(T)
			if err := json.Unmarshal(r.Data, v); err == nil {
				out = append(out, v)
			}
		}
		if l.Next == "" {
			return out, nil
		}
		p.After = l.Next
	}
}

// Count is a number of sandboxes or snapshots of one environment (and state).
type Count struct {
	ProjectID, EnvironmentID, State string
	N                               int
	Bytes                           int64 // snapshots: their size on disk
}

// Counts counts every environment's sandboxes by state (as last recorded,
// without asking backends) and snapshots, for metrics: two record listings
// of 500 per query, no per-environment queries.
func (m *Manager) Counts(ctx context.Context) (sandboxes, snapshots []Count, err error) {
	recs, err := all[record](ctx, m.st, KindSandbox, nil)
	if err != nil {
		return nil, nil, err
	}
	snaps, err := all[SandboxSnapshot](ctx, m.st, KindSnapshot, nil)
	if err != nil {
		return nil, nil, err
	}
	type key struct{ p, e, st string }
	by := map[key]*Count{}
	add := func(k key, bytes int64) {
		c := by[k]
		if c == nil {
			c = &Count{ProjectID: k.p, EnvironmentID: k.e, State: k.st}
			by[k] = c
		}
		c.N++
		c.Bytes += bytes
	}
	for _, r := range recs {
		add(key{r.ProjectID, r.EnvironmentID, r.State}, 0)
	}
	for _, sn := range snaps {
		add(key{sn.ProjectID, sn.EnvironmentID, "snapshot"}, sn.SizeBytes)
	}
	for k, c := range by {
		if k.st == "snapshot" {
			c.State = ""
			snapshots = append(snapshots, *c)
		} else {
			sandboxes = append(sandboxes, *c)
		}
	}
	return sandboxes, snapshots, nil
}

// List lists an environment's sandboxes, newest first, with their live state (one backend call per backend).
func (m *Manager) List(ctx context.Context, envID string) ([]*Sandbox, error) {
	recs, err := all[record](ctx, m.st, KindSandbox, []string{envID})
	if err != nil {
		return nil, err
	}
	byBackend := map[string][]*record{}
	for _, r := range recs {
		byBackend[r.Backend] = append(byBackend[r.Backend], r)
	}
	var wg sync.WaitGroup
	for b, rs := range byBackend { // side by side: a node that hangs holds nobody else up
		wg.Go(func() { m.live(ctx, b, rs) })
	}
	wg.Wait()
	out := make([]*Sandbox, 0, len(recs))
	now := m.o.Now()
	for i := len(recs) - 1; i >= 0; i-- {
		m.refreshPorts(recs[i])
		m.withPull(recs[i])
		m.show(recs[i], now)
		out = append(out, &recs[i].Sandbox)
	}
	return out, nil
}

// live overlays what the backend reports on running sandboxes: a process
// that ended on its own shows as stopped (or failed) with why.
func (m *Manager) live(ctx context.Context, backend string, recs []*record) {
	c, err := m.comps.Container(backend)
	if err != nil {
		return
	}
	if node := nodeOf(backend); node != "" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, link.SetCallTimeout.Get(m.cfg, config.Instance))
		defer cancel()
	}
	labels := map[string]string{LabelEnv: recs[0].EnvironmentID}
	if len(recs) == 1 {
		labels = map[string]string{LabelSandbox: recs[0].ID}
	}
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: labels}))
	if err != nil {
		if node := nodeOf(backend); node != "" && m.o.Nodes != nil {
			for _, r := range recs {
				if r.State == StateRunning { // half-way ones say what is known themselves
					r.Message = "Kild cannot reach its node " + m.o.Nodes.Name(node) + " right now, so this is its last known state. It keeps running there."
				}
			}
		}
		return
	}
	byID := map[string]*containerv1.Workload{}
	for _, w := range res.Msg.Workloads {
		byID[w.GetSpec().GetLabels()[LabelSandbox]] = w
	}
	for _, r := range recs {
		if r.State != StateRunning {
			continue
		}
		r.overlay(byID[r.ID])
	}
}

// overlay shows a running sandbox as what its workload says it is; nil: it has none.
func (r *record) overlay(w *containerv1.Workload) {
	switch {
	case w == nil:
		r.State, r.Message = StateFailed, "Its workload is gone from "+r.Backend+" (deleted on the host, or the host was reset). Delete this sandbox and create another."
	case w.State == containerv1.WorkloadState_WORKLOAD_STATE_EXITED:
		r.State, r.Message = StateStopped, fmt.Sprintf("Its main process exited with code %d. Delete it, or check sandbox.command if it should have kept running.", w.ExitCode)
	case w.State == containerv1.WorkloadState_WORKLOAD_STATE_FAILED:
		r.State, r.Message = StateFailed, say(w)
	case w.State == containerv1.WorkloadState_WORKLOAD_STATE_UNSPECIFIED:
		r.Message = "Its state cannot be read right now: " + say(w)
	}
}

// maxSaid bounds a backend's own words: they may be another machine's.
const maxSaid = 2000

func say(w *containerv1.Workload) string { return nodes.Clean(w.GetMessage(), maxSaid) }

// ---- backends ----

// backend is the instance on the server's own machine that sandboxes of env run on.
func (m *Manager) backend(ctx context.Context, env Env) (string, error) {
	if id := setBackend.Get(m.cfg, env.chain()); id != "" && nodeOf(id) == "" {
		return id, nil
	}
	list, err := m.comps.Instances(ctx, "c")
	if err != nil {
		return "", err
	}
	fake, vm, agent := "", "", false
	for _, ci := range list {
		if !ci.Enabled {
			continue
		}
		switch ci.Component {
		case "c/gvisor":
			return ci.ID, nil
		case "c/microvm":
			vm = cmp.Or(vm, ci.ID)
		case "c/fake":
			fake = ci.ID
		}
		agent = agent || deploy.OnAgent(ci.ID)
	}
	if agent { // the root agent may run a gVisor instance named "gvisor"
		id := deploy.AgentID("", nodeBackend)
		if c, err := m.comps.Container(id); err == nil {
			if _, err := c.GetCapabilities(ctx, connect.NewRequest(&containerv1.GetCapabilitiesRequest{})); err == nil {
				return id, nil
			}
		}
	}
	if vm != "" || fake != "" {
		return cmp.Or(vm, fake), nil
	}
	return "", noBackend(runtime.GOARCH)
}

// noBackend says how a server of this processor gets a sandbox backend.
func noBackend(arch string) *Problem {
	if doctor.MissingOn(arch, "c/gvisor") != "" {
		return problem(409, "no_backend", "No sandbox backend",
			"Sandboxes run in gVisor, which does not exist for this server's processor ("+arch+"). Add an x86-64 machine in Settings → Nodes: new sandboxes run there by themselves. "+
				"Or, for code you trust, run them here as ordinary containers, which share the server's kernel: kild config set sandbox.backend agent:container")
	}
	return problem(409, "no_backend", "No sandbox backend",
		"Sandboxes run on c/gvisor (gVisor's runsc, works without KVM). Install runsc (https://gvisor.dev/docs/user_guide/install/), add a c/gvisor instance in Settings → Components, "+
			"or set sandbox.backend to a container backend instance id.")
}

// capabilities are a backend's, asked once; ok is false while it does not answer.
func (m *Manager) capabilities(ctx context.Context, backend string) (_ *containerv1.Capabilities, ok bool) {
	m.mu.Lock()
	c := m.caps[backend]
	m.mu.Unlock()
	if c != nil {
		return c, true
	}
	cl, err := m.comps.Container(backend)
	if err != nil {
		return &containerv1.Capabilities{}, false
	}
	if nodeOf(backend) != "" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, link.SetCallTimeout.Get(m.cfg, config.Instance))
		defer cancel()
	}
	res, err := cl.GetCapabilities(ctx, connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
	if err != nil || res.Msg.GetCapabilities() == nil {
		return &containerv1.Capabilities{}, false // not cached: asked again once it answers
	}
	m.mu.Lock()
	m.caps[backend] = res.Msg.GetCapabilities()
	m.mu.Unlock()
	return res.Msg.GetCapabilities(), true
}

func canCheckpoint(c *containerv1.Capabilities) bool {
	return c.GetCheckpoint() > containerv1.Checkpoint_CHECKPOINT_NONE
}

func (m *Manager) checkpoints(ctx context.Context, backend string) bool {
	c, _ := m.capabilities(ctx, backend)
	return canCheckpoint(c)
}
