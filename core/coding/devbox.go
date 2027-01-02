package coding

// Dev boxes (D212, D291-D294): a person's long-lived development
// environment, a coding workspace without an agent. Named "dev box" in code,
// API and UI so it is never confused with a Kild workspace (domain.Workspace,
// the team). A dev box is a sandbox (core/sandbox, c/gvisor) with:
//   - a persistent volume (the environment's v/* driver) mounted at
//     /workspaces, holding the checkout; stop pauses the sandbox (memory and
//     files checkpointed), and when it cannot resume or the sandbox is gone it
//     starts again from the image with the same volume (a cold start);
//   - a subset of devcontainer.json (devbox_devcontainer.go) and features
//     (devbox_features.go) set up inside it;
//   - a browser editor (openvscode-server inside the box, on a private port),
//     shells and SSH through Kild's terminal and SSH gateway (the sandbox's);
//   - idle stop through the sandbox's own timer (D151: nothing runs down
//     while a terminal or SSH session is attached or it is held), plus an
//     activity probe for the editor, forwarded ports in use and CPU
//     (devbox_idle.go);
//   - prebuilds (devbox_prebuild.go) and quotas per person and per project.
//
// Every operation is serialised per dev box; a background setup carries the
// generation it was started for and writes nothing once another operation
// moved the dev box on, so start, stop and rebuild never interleave.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/gpu"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/store"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

const devGroup = "Dev boxes"

var devScoped = config.In(config.ScopeWorkspace, config.ScopeProject)

var (
	SetDevEnabled = config.NewBool("devbox.enabled", true, devScoped, config.GroupOf(devGroup),
		config.Desc("Dev boxes", "Personal development environments from a repository and its devcontainer.json: a browser editor, shells, SSH and forwarded ports, stopped when idle."))
	SetDevImage = config.NewString("devbox.default_image", "mcr.microsoft.com/devcontainers/base:bookworm", devScoped, config.GroupOf(devGroup),
		config.Desc("Default image", "The image of a dev box whose repository has no devcontainer.json (and the one that reads it first). It needs git, curl and a shell."))
	SetDevIdle = config.NewDuration("devbox.idle_timeout", 30*time.Minute, config.UnitOf("ms"), config.Range(5*60_000, 24*3_600_000), devScoped, config.GroupOf(devGroup),
		config.Desc("Idle timeout", "A dev box with no editor, shell, SSH session, forwarded port in use or busy CPU for this long stops (its memory and files are kept). At most sandbox.timeout_max."))
	SetDevMaxRunning = config.NewInt("devbox.user.max_running", 2, config.Range(0, 1000), devScoped, config.GroupOf(devGroup),
		config.Desc("Running per person", "Dev boxes one person may have running (or starting) at once in a project."))
	SetDevMaxTotal = config.NewInt("devbox.user.max_total", 10, config.Range(0, 10_000), devScoped, config.GroupOf(devGroup),
		config.Desc("Dev boxes per person", "Dev boxes one person may keep in a project, running or stopped."))
	SetDevUserDisk = config.NewInt("devbox.user.max_disk", 50<<30, config.Range(1<<30, 1<<44), config.UnitOf("bytes"), devScoped, config.GroupOf(devGroup),
		config.Desc("Disk per person", "The most disk one person's dev boxes in a project may reserve together."))
	SetDevProjectRunning = config.NewInt("devbox.project.max_running", 10, config.Range(0, 10_000), devScoped, config.GroupOf(devGroup),
		config.Desc("Running per project", "Dev boxes a project may have running (or starting) at once, everyone's together."))
	SetDevProjectTotal = config.NewInt("devbox.project.max_total", 50, config.Range(0, 100_000), devScoped, config.GroupOf(devGroup),
		config.Desc("Dev boxes per project", "Dev boxes a project may keep, everyone's together."))
	SetDevDisk = config.NewInt("devbox.disk.default", 10<<30, config.Range(1<<30, 1<<42), config.UnitOf("bytes"), devScoped, config.GroupOf(devGroup),
		config.Desc("Disk", "The size of a dev box's volume when neither the request nor hostRequirements.storage asks."))
	SetDevDiskMax = config.NewInt("devbox.disk.max", 20<<30, config.Range(1<<30, 1<<44), config.UnitOf("bytes"), devScoped, config.GroupOf(devGroup),
		config.Desc("Largest disk", "The most one dev box's volume may be."))
	SetDevCPU = config.NewFloat("devbox.cpu", 2, config.Range(0.25, 64), config.StepOf(0.25), config.UnitOf("vCPU"), devScoped, config.GroupOf(devGroup),
		config.Desc("CPU", "vCPUs of a dev box when the request and hostRequirements.cpus ask for none (at most sandbox.cpu.max)."))
	SetDevMemory = config.NewInt("devbox.memory", 4<<30, config.Range(256<<20, 1<<40), config.UnitOf("bytes"), devScoped, config.GroupOf(devGroup),
		config.Desc("Memory", "Memory of a dev box when the request and hostRequirements.memory ask for none (at most sandbox.memory.max)."))
	SetDevCreateTimeout = config.NewDuration("devbox.create.timeout", 30*time.Minute, config.UnitOf("ms"), config.Range(60_000, 24*3_600_000), devScoped, config.GroupOf(devGroup),
		config.Desc("Setup time limit", "Longest a dev box's setup may take (image, clone, features and create commands) before it stops in setup failed."))
	SetDevFeaturesAllow = config.NewString("devbox.features.allow", "ghcr.io/devcontainers/features/*", devScoped, config.GroupOf(devGroup),
		config.Desc("Allowed features", "Comma-separated feature references dev boxes may install; a trailing * allows any below it. Features kept in the repository (./name) are always allowed. Features asking for privileges are refused whatever this says."))
	SetDevFeaturesMax = config.NewInt("devbox.features.max_bytes", 16<<20, config.Range(1<<20, 1<<30), config.UnitOf("bytes"), devScoped, config.GroupOf(devGroup), config.IsAdvanced(),
		config.Desc("Feature size", "Largest feature download."))
	SetDevPrebuildKeep = config.NewInt("devbox.prebuilds.keep", 3, config.Range(1, 50), devScoped, config.GroupOf(devGroup),
		config.Desc("Prebuilds kept", "Ready prebuilds kept per repository and branch; older ones are deleted with their snapshots."))
	SetDevHashFiles = config.NewString("devbox.prebuilds.hash_files",
		"package-lock.json,npm-shrinkwrap.json,yarn.lock,pnpm-lock.yaml,bun.lock,bun.lockb,go.sum,Cargo.lock,poetry.lock,uv.lock,Pipfile.lock,requirements.txt,Gemfile.lock,composer.lock,mix.lock,pubspec.lock,flake.lock",
		devScoped, config.GroupOf(devGroup), config.IsAdvanced(),
		config.Desc("Prebuild key files", "Comma-separated files (from the repository root) whose content, with the devcontainer.json and its Dockerfile, keys a prebuild: when one changes, the prebuild is stale and a dev box sets itself up from scratch."))
	SetDevProbeEvery = config.NewDuration("devbox.idle.probe_interval", time.Minute, config.UnitOf("ms"), config.Range(10_000, 3_600_000), config.GroupOf(devGroup), config.IsAdvanced(),
		config.Desc("Activity check interval", "How often running dev boxes are checked for an editor, ports in use and CPU, and their owners for membership."))
	SetDevCPUActive = config.NewFloat("devbox.idle.cpu_threshold", 0.2, config.Range(0, 64), config.StepOf(0.05), config.UnitOf("vCPU"), devScoped, config.GroupOf(devGroup), config.IsAdvanced(),
		config.Desc("Busy CPU", "A dev box using at least this much CPU is not idle (a long build with no output). 0: CPU never keeps it up."))
	SetDevPortsActive = config.NewBool("devbox.idle.ports_count", true, devScoped, config.GroupOf(devGroup), config.IsAdvanced(),
		config.Desc("Ports in use count", "An open connection to the editor or a forwarded port keeps a dev box up."))
	SetDevMemberGrace = config.NewDuration("devbox.member_grace", 7*24*time.Hour, config.UnitOf("ms"), config.Range(0, 365*24*3_600_000), devScoped, config.GroupOf(devGroup),
		config.Desc("After leaving a project", "A person who leaves a project has their dev boxes there stopped at once and deleted after this long (in case they come back). 0: deleted at once."))
	SetDevIDE = config.NewBool("devbox.ide.enabled", true, devScoped, config.GroupOf(devGroup),
		config.Desc("Browser editor", "Run VS Code in the browser (openvscode-server) in each dev box, on a private port only its owner opens."))
	SetDevIDEPort = config.NewInt("devbox.ide.port", 13337, config.Range(1024, 65535), devScoped, config.GroupOf(devGroup), config.IsAdvanced(),
		config.Desc("Editor port", "The port the browser editor listens on inside the dev box."))
	SetDevIDEVersion = config.NewString("devbox.ide.version", "1.109.5", devScoped, config.GroupOf(devGroup), config.IsAdvanced(),
		config.Desc("Editor version", "openvscode-server release the editor downloads (https://github.com/gitpod-io/openvscode-server/releases), cached on the dev box's volume."))
	SetDevIDECommand = config.NewString("devbox.ide.command", defaultIDECommand, devScoped, config.GroupOf(devGroup), config.IsAdvanced(),
		config.Desc("Editor command", "Shell lines that start the editor in the background. $KILD_IDE_VERSION, $KILD_IDE_PORT, $KILD_FOLDER, $KILD_EXTENSIONS (space-separated ids) and $KILD_IDE_TOKEN (what Open adds to its address as tkn, so nobody else on a shared network gets in) are set."))
	SetDevLogLines = config.NewInt("devbox.log.max_lines", 2000, config.Range(50, 100_000), config.GroupOf(devGroup), config.IsAdvanced(),
		config.Desc("Setup log", "Most recent lines of a dev box's setup log kept."))
	SetDevPoll = config.NewDuration("devbox.poll_interval", 500*time.Millisecond, config.UnitOf("ms"), config.Range(10, 60_000), config.GroupOf(devGroup), config.IsAdvanced(),
		config.Desc("Start check interval", "How often a starting dev box's sandbox is checked."))
)

// DevFlag lists devbox.enabled on the Flags page (core/flags, D100).
var DevFlag = flags.Adopt(SetDevEnabled, flags.Beta)

const defaultIDECommand = `d="/workspaces/.kild/editor/$KILD_IDE_VERSION"
if [ ! -x "$d/bin/openvscode-server" ]; then
  case "$(uname -m)" in x86_64) a=x64 ;; aarch64|arm64) a=arm64 ;; armv7l) a=armhf ;; *) echo "no editor build for $(uname -m)" >&2; exit 1 ;; esac
  mkdir -p "$d.tmp" && curl -fsSL "https://github.com/gitpod-io/openvscode-server/releases/download/openvscode-server-v$KILD_IDE_VERSION/openvscode-server-v$KILD_IDE_VERSION-linux-$a.tar.gz" | tar -xz -C "$d.tmp" --strip-components=1 && rm -rf "$d" && mv "$d.tmp" "$d" || { echo "could not download editor $KILD_IDE_VERSION from github.com" >&2; exit 1; }
fi
for x in $KILD_EXTENSIONS; do "$d/bin/openvscode-server" --install-extension "$x" >/dev/null 2>&1 || echo "Note: extension $x was not installed. The editor gets extensions from open-vsx.org: look there whether it has this one."; done
nohup "$d/bin/openvscode-server" --host 0.0.0.0 --port "$KILD_IDE_PORT" --connection-token "$KILD_IDE_TOKEN" --default-folder "$KILD_FOLDER" >/tmp/kild-editor.log 2>&1 &`

// Record kinds.
const (
	KindDevbox      = "devbox"           // scope project
	KindPrebuild    = "devbox.prebuild"  // scope project
	KindPrebuildCfg = "devbox.prebuilds" // scope project, id = project id
)

// Dev box states.
const (
	DevCreating    = "creating"     // its sandbox is starting
	DevSettingUp   = "setting_up"   // clone, features, create commands
	DevRunning     = "running"      // ready
	DevStopping    = "stopping"     // pausing
	DevStopped     = "stopped"      // paused (or its sandbox gone): Start brings it back
	DevStarting    = "starting"     // resuming, or a cold start
	DevSetupFailed = "setup_failed" // a step failed: the log says which; Rebuild retries
	DevFailed      = "failed"       // its sandbox or volume could not be made
)

// Where a dev box's volume is mounted, and its own files on it (outside the checkout).
const (
	DevVolumePath = "/workspaces"
	devKildDir    = DevVolumePath + "/.kild"
)

// DevboxPort is a forwarded port.
type DevboxPort struct {
	Port    int    `json:"port"`
	Label   string `json:"label,omitempty" doc:"portsAttributes label, or Editor."`
	Editor  bool   `json:"editor,omitempty" doc:"The browser editor's port."`
	URL     string `json:"url,omitempty"`
	OpenURL string `json:"openUrl,omitempty" doc:"Only for the owner: the URL with the token that lets the browser in (a private port answers 401 without it)."`
	State   string `json:"state" enum:"provisioning,ready,paused,error,not_listening" doc:"not_listening: the router serves it but nothing in the dev box listens on it (on 0.0.0.0) yet."`
	Message string `json:"message,omitempty"`
}

// Devbox is a dev box as the API shows it.
type Devbox struct {
	ID            string        `json:"id" doc:"devbox_… id."`
	ProjectID     string        `json:"projectId"`
	EnvironmentID string        `json:"environmentId" doc:"The environment its sandbox runs in."`
	OwnerID       string        `json:"ownerId" doc:"The person it belongs to: only they open its editor, shells and ports."`
	Name          string        `json:"name"`
	Repository    string        `json:"repository" doc:"owner/name"`
	Source        string        `json:"source" doc:"The source provider instance (g/*) it clones with."`
	Branch        string        `json:"branch,omitempty"`
	State         string        `json:"state" enum:"creating,setting_up,running,stopping,stopped,starting,setup_failed,failed"`
	Message       string        `json:"message,omitempty" doc:"What it is doing, or what went wrong, why and how to fix it."`
	Notice        string        `json:"notice,omitempty" doc:"Something to know about its last start (a cold start after a failed resume)."`
	Step          string        `json:"step,omitempty" doc:"The setup step running."`
	Node          string        `json:"node,omitempty" doc:"The node it is on, with its files. Absent: the server's own machine."`
	NodeName      string        `json:"nodeName,omitempty"`
	SandboxID     string        `json:"sandboxId,omitempty"`
	Image         string        `json:"image,omitempty"`
	CPU           float64       `json:"cpu"`
	MemoryBytes   int64         `json:"memoryBytes"`
	DiskBytes     int64         `json:"diskBytes" doc:"Its volume's size."`
	GPU           bool          `json:"gpu,omitempty" doc:"Its sandbox has a GPU for itself (hostRequirements.gpu), until it stops."`
	Network       string        `json:"network" enum:"isolated,private" doc:"private: attached to the environment's private network."`
	Service       string        `json:"service,omitempty" doc:"The service whose variables it has (attached)."`
	VolumeDriver  string        `json:"volumeDriver,omitempty" doc:"Empty: no volume driver, so its files live only in its sandbox."`
	Prebuild      string        `json:"prebuild,omitempty" doc:"The prebuild it started from."`
	Folder        string        `json:"folder" doc:"The checkout in the dev box (workspaceFolder)."`
	GitHost       string        `json:"gitHost,omitempty" doc:"Its checkout's git host (origin's), known after setup: personal git credentials for it let its owner push (D306)."`
	GitHelper     bool          `json:"gitHelper,omitempty" doc:"Kild's git credential helper is set up in it (it needs server.public_url)."`
	Config        *Devcontainer `json:"config,omitempty" doc:"Its devcontainer.json as read."`
	Ports         []DevboxPort  `json:"ports,omitempty" nullable:"false"`
	IdleAt        *time.Time    `json:"idleAt,omitempty" doc:"While running: when it stops if nothing uses it (its sandbox's timer). Absent while something keeps it up."`
	IdleReason    string        `json:"idleReason,omitempty" doc:"Why it is not counting down: terminal, held."`
	RemovedAt     *time.Time    `json:"removedAt,omitempty" doc:"Its owner left the project: it is deleted devbox.member_grace after this."`
	CreatedAt     time.Time     `json:"createdAt"`
	UpdatedAt     time.Time     `json:"updatedAt"`
	StartedAt     *time.Time    `json:"startedAt,omitempty"`
	StoppedAt     *time.Time    `json:"stoppedAt,omitempty"`

	EditorKey string `json:"-"` // what its editor's address needs besides the port's token (its owner's only)
	Up        bool   `json:"-"` // its setup failed and its sandbox still runs, so it counts as running
}

// devVol is one volume of a dev box.
type devVol struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

// devRecord is what is stored.
type devRecord struct {
	Devbox
	Gen       int64    `json:"gen"` // bumped by every operation; a setup of an older one writes nothing
	TokenHash string   `json:"tokenHash,omitempty"`
	Log       []string `json:"log,omitempty"`
	Volumes   []devVol `json:"volumes,omitempty"`
	Profile   []string `json:"profile,omitempty"` // export lines: features' containerEnv, remoteEnv
	Vars      bool     `json:"vars,omitempty"`    // the service's variables go into its sandbox
	BootKey   string   `json:"bootKey,omitempty"` // what its sandbox was started with (bootKey)
	// Card is what its sandbox asks the machine for, when it has a GPU.
	Card gpu.Request `json:"card,omitzero"`

	EditorToken string `json:"editorToken,omitempty"`
	// The sizes its owner chose: hostRequirements does not change them.
	Asked struct {
		CPU    bool `json:"cpu,omitempty"`
		Memory bool `json:"memory,omitempty"`
		Disk   bool `json:"disk,omitempty"`
	} `json:"asked,omitzero"`
}

// source is where a new sandbox of it gets its files from.
func (r *devRecord) source() string {
	if len(r.Volumes) == 0 {
		return "the repository"
	}
	return "its volume"
}

// bootKey sums what a sandbox is started with: a different one needs a new sandbox.
func bootKey(image string, dc *Devcontainer, cpu float64, mem int64, gpu bool) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\n%g\n%d\n", image, cpu, mem)
	if gpu {
		h.Write([]byte("gpu\n"))
	}
	if dc != nil {
		env, _ := json.Marshal(dc.ContainerEnv) // map keys are sorted
		mounts, _ := json.Marshal(dc.Mounts)
		h.Write(env)
		h.Write(mounts)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (r *devRecord) running() bool {
	switch r.State {
	case DevCreating, DevSettingUp, DevRunning, DevStarting, DevStopping:
		return true
	}
	return false
}

// Boxes is what dev boxes need of the sandbox manager (*sandbox.Manager).
type Boxes interface {
	Create(ctx context.Context, env sandbox.Env, actor string, req sandbox.SandboxCreate, wait bool) (*sandbox.Sandbox, error)
	Get(ctx context.Context, id string) (*sandbox.Sandbox, error)
	Pause(ctx context.Context, id string) (*sandbox.Sandbox, error)
	Resume(ctx context.Context, id string, timeoutSeconds int) (*sandbox.Sandbox, error)
	Delete(ctx context.Context, id string) error
	// Forget is Delete that removes the record even when the backend cannot delete it; left: what stays on the host.
	Forget(ctx context.Context, id string) (left string, err error)
	// NodeGone reports whether a node was removed from Kild (false while that is not known).
	NodeGone(id string) bool
	Run(ctx context.Context, id string, req sandbox.SandboxExec) (*sandbox.SandboxExecResult, error)
	KeepAlive(ctx context.Context, id string) (*sandbox.Sandbox, error)
	// Attach keeps its time from running down until release.
	Attach(id string) (release func())
	Expose(ctx context.Context, id, actor string, req sandbox.PortExpose) (*sandbox.SandboxPort, *sandbox.SandboxPortList, error)
	Ports(ctx context.Context, id string) (*sandbox.SandboxPortList, error)
	Listening(ctx context.Context, id string) ([]sandbox.ListeningPort, error)
	TakeSnapshot(ctx context.Context, id, name, actor string) (*sandbox.SandboxSnapshot, error)
	DeleteSnapshot(ctx context.Context, id string) error
}

var _ Boxes = (*sandbox.Manager)(nil)

// DevBuild is a Dockerfile to build for a dev box.
type DevBuild struct {
	Env                      sandbox.Env
	Node                     string // the machine that will run the image; "": the server's own
	Repository, Branch       string
	Commit                   string
	Dockerfile, Context, Tag string
	Args                     map[string]string
	Log                      func(line string)
}

// Devboxes runs dev boxes.
type Devboxes struct {
	Store   store.Store
	Config  *config.Resolver
	Boxes   Boxes
	Sources Sources
	Log     *slog.Logger
	Now     func() time.Time
	// Volumes reaches a v/* instance; VolumeDriver is an environment's ("" when none).
	Volumes      func(id string) (volumev1connect.VolumeServiceClient, error)
	VolumeDriver func(ctx context.Context, envID string) (string, error)
	// NodeFor resolves the node of a new dev box ("": the server's own machine),
	// NodeUse says why nothing can start on one now. nil: there are no other machines.
	NodeFor func(env sandbox.Env, want string) (id, name string, err error)
	NodeUse func(id string, fresh bool) error
	// BackendFits says why a dev box cannot run on the backend the settings name on
	// the server's own machine. driver has its files; "" for one not made yet.
	BackendFits func(ctx context.Context, env sandbox.Env, driver string) error
	// GPU is the one that a dev box on node can have now, or why it cannot (devbox_gpu.go).
	// box: its sandbox, if it has one. had: it is counted as having a GPU already.
	GPU func(ctx context.Context, env DevEnv, node, box string, had bool) (gpu.Request, error)
	// NodeImage is an image as a node asks for it, or says why the node cannot get it now.
	NodeImage func(id, image string) (string, error)
	// Build builds a Dockerfile and answers the image; nil: Dockerfiles are refused with the fix.
	Build func(ctx context.Context, b DevBuild) (string, error)
	// WaitForMemory waits before a prebuild while the server is short of memory, and says so once. nil: it never is.
	WaitForMemory func(ctx context.Context, say func(why string))
	// Vars opens a service's variables (its running deployment's).
	Vars func(ctx context.Context, envID, resourceID string) (map[string]string, error)
	// Allowed reports whether a person may still use an environment (membership, D294).
	Allowed func(ctx context.Context, userID, envID string) (bool, error)
	// CPU is a sandbox's latest CPU use in vCPUs (telemetry), false when unknown.
	CPU func(sandboxID string) (float64, bool)
	// KildURL is the address the git credential helper calls ("" : none, no helper).
	KildURL func() string
	// Fetch fetches an OCI feature (default: fetchOCI).
	Fetch FetchFeature
	// Login is the login for a feature in a private registry, in the context's
	// project (registry.InProject); no password: none.
	Login func(ctx context.Context, ref string) (user, password string)

	mu    sync.Mutex
	locks map[string]*sync.Mutex
	jobs  map[string]*devJob
	quota sync.Mutex
	pb    map[string]*pbRun // prebuilds running, by project|repository|branch
	base  context.Context
	stop  context.CancelFunc
	wg    sync.WaitGroup
}

type devJob struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// NewDevboxes fills defaults.
func NewDevboxes(d *Devboxes) *Devboxes {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Fetch == nil {
		d.Fetch = d.fetchOCI
	}
	d.locks, d.jobs, d.pb = map[string]*sync.Mutex{}, map[string]*devJob{}, map[string]*pbRun{}
	d.base, d.stop = context.WithCancel(context.Background())
	return d
}

// Problem is an error a person can act on (what, why, how to fix it).
type Problem = sandbox.Problem

func problem(status int, code, title, detail string) *Problem {
	return &Problem{Status: status, Code: code, Title: title, Detail: detail}
}

func (d *Devboxes) mutex(id string) *sync.Mutex {
	d.mu.Lock()
	defer d.mu.Unlock()
	l := d.locks[id]
	if l == nil {
		l = &sync.Mutex{}
		d.locks[id] = l
	}
	return l
}

func (d *Devboxes) lock(id string) func() {
	l := d.mutex(id)
	l.Lock()
	return l.Unlock
}

// ---- records ----

func (d *Devboxes) load(ctx context.Context, ops store.Ops, id string) (*devRecord, error) {
	rec, err := ops.GetRecord(ctx, KindDevbox, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, problem(404, "not_found", "No such dev box", id+" does not exist: it was deleted.")
		}
		return nil, err
	}
	var r devRecord
	if err := json.Unmarshal(rec.Data, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (d *Devboxes) put(ctx context.Context, tx store.Tx, r *devRecord) error {
	r.UpdatedAt = d.Now().UTC()
	if mx := SetDevLogLines.Get(d.Config, config.Instance); len(r.Log) > mx {
		r.Log = r.Log[len(r.Log)-mx:]
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := tx.PutRecord(ctx, &store.Record{Kind: KindDevbox, ID: r.ID, Scope: "project", ScopeID: r.ProjectID, Data: data}); err != nil {
		return err
	}
	return tx.Emit(store.NewEvent(ctx, domain.TopicProject(r.ProjectID), "devbox.updated", r.ID, r.Devbox))
}

// save stores r as is (the caller holds the dev box's lock).
func (d *Devboxes) save(ctx context.Context, r *devRecord) error {
	return d.Store.Tx(ctx, func(tx store.Tx) error { return d.put(ctx, tx, r) })
}

// errStale: another operation moved the dev box on; this setup stops.
var errStale = errors.New("the dev box was changed by another operation")

// update applies f to the stored dev box if it is still at generation gen.
func (d *Devboxes) update(ctx context.Context, id string, gen int64, f func(r *devRecord)) (*devRecord, error) {
	var out *devRecord
	err := d.Store.Tx(ctx, func(tx store.Tx) error {
		r, err := d.load(ctx, tx, id)
		if err != nil {
			return err
		}
		if r.Gen != gen {
			return errStale
		}
		f(r)
		out = r
		return d.put(ctx, tx, r)
	})
	return out, err
}

func (d *Devboxes) list(ctx context.Context, f store.RecordFilter) ([]*devRecord, error) {
	var out []*devRecord
	page := store.Page{Limit: 500}
	for {
		l, err := d.Store.ListRecords(ctx, f, page)
		if err != nil {
			return nil, err
		}
		for _, rec := range l.Items {
			var r devRecord
			if json.Unmarshal(rec.Data, &r) == nil {
				out = append(out, &r)
			}
		}
		if l.Next == "" {
			return out, nil
		}
		page.After = l.Next
	}
}

// ---- reads ----

// Get loads a dev box with its live state (callers check access on its project).
func (d *Devboxes) Get(ctx context.Context, id string) (*Devbox, []string, error) {
	r, err := d.load(ctx, d.Store, id)
	if err != nil {
		return nil, nil, err
	}
	d.live(ctx, r, nil)
	d.listening(ctx, r)
	r.EditorKey = r.EditorToken
	return &r.Devbox, r.Log, nil
}

// SandboxOf is the id of the sandbox a dev box is in now (callers check access to it).
func (d *Devboxes) SandboxOf(ctx context.Context, id string) (string, error) {
	r, err := d.load(ctx, d.Store, id)
	if err != nil {
		return "", err
	}
	if r.SandboxID == "" {
		return "", problem(409, "not_running", "The dev box is not running", "It is "+strings.ReplaceAll(r.State, "_", " ")+" and has no sandbox now. Start it, or Rebuild it when its setup failed.")
	}
	return r.SandboxID, nil
}

// listening marks served ports nothing listens on yet (one call; Get only).
func (d *Devboxes) listening(ctx context.Context, r *devRecord) {
	if r.State != DevRunning || r.SandboxID == "" || len(r.Ports) == 0 {
		return
	}
	ls, err := d.Boxes.Listening(ctx, r.SandboxID)
	if err != nil {
		return
	}
	on := map[int]bool{} // port → loopback only
	for _, l := range ls {
		on[l.Port] = l.Loopback
	}
	for i := range r.Ports {
		p := &r.Ports[i]
		if p.State != sandbox.PortReady {
			continue
		}
		switch loop, ok := on[p.Port]; {
		case !ok && p.Editor:
			p.State, p.Message = PortNotListening, "The editor does not answer. It takes up to a minute after a start. If it stays like this, /tmp/kild-editor.log in the dev box says why; Rebuild starts it again."
		case !ok:
			p.State, p.Message = PortNotListening, fmt.Sprintf("Nothing in the dev box listens on port %d yet. Start your app on it (on 0.0.0.0), and the URL opens it.", p.Port)
		case loop:
			p.State, p.Message = PortNotListening, fmt.Sprintf("Port %d listens on 127.0.0.1 only, which the router cannot reach. Make the app listen on 0.0.0.0 (e.g. --host 0.0.0.0).", p.Port)
		}
	}
}

// PortNotListening: the router serves the port, but nothing in the dev box listens on it.
const PortNotListening = "not_listening"

// List lists a project's dev boxes (owner "" : everyone's), newest first, with
// their live state: one sandbox read per running dev box.
func (d *Devboxes) List(ctx context.Context, projectID, owner string) ([]*Devbox, error) {
	recs, err := d.list(ctx, store.RecordFilter{Kind: KindDevbox, Scope: "project", ScopeIDs: []string{projectID}})
	if err != nil {
		return nil, err
	}
	out := make([]*Devbox, 0, len(recs))
	for _, r := range recs {
		if owner != "" && r.OwnerID != owner {
			continue
		}
		d.live(ctx, r, nil)
		out = append(out, &r.Devbox)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// live overlays its sandbox's state: a running dev box whose sandbox the
// idle timer paused shows as stopped; the idle countdown comes from the timer.
func (d *Devboxes) live(ctx context.Context, r *devRecord, sb *sandbox.Sandbox) {
	r.IdleAt, r.IdleReason, r.Up = nil, "", false
	if d.nodeGone(r) {
		r.lose()
		return
	}
	if r.SandboxID != "" && r.State == DevSetupFailed {
		sb, err := d.Boxes.Get(ctx, r.SandboxID)
		r.Up = err == nil && sb.State == sandbox.StateRunning
		return
	}
	if r.SandboxID == "" || r.State != DevRunning {
		return
	}
	if sb == nil {
		var err error
		if sb, err = d.Boxes.Get(ctx, r.SandboxID); err != nil {
			if isNotFound(err) { // any other error says nothing about it
				r.State, r.Message = DevStopped, "Its sandbox is gone; Start sets it up again from "+r.source()+"."
			}
			return
		}
	}
	switch sb.State {
	case sandbox.StatePaused:
		r.State, r.Message = DevStopped, "Stopped after it was idle for devbox.idle_timeout. Start picks up where it left off."
	case sandbox.StatePausing:
		r.State, r.Message = DevStopping, sb.Message
	case sandbox.StateResuming:
		r.State, r.Message = DevStarting, sb.Message
	case sandbox.StateLost:
		r.State, r.Message = DevStopped, sb.Message
	case sandbox.StateRunning:
		if t := sb.Timer; t != nil {
			switch t.State {
			case sandbox.TimerTicking:
				at := sb.TimeoutAt
				r.IdleAt = &at
			default:
				r.IdleReason = t.State
			}
		}
	case sandbox.StateFailed, sandbox.StateStopped:
		r.State, r.Message = DevStopped, "Its sandbox "+sb.State+": "+sb.Message+" Start sets it up again from "+r.source()+"."
	}
	for i := range r.Ports {
		for _, p := range sb.Ports {
			if p.Port == r.Ports[i].Port {
				r.Ports[i].URL, r.Ports[i].State, r.Ports[i].Message = p.URL, p.State, p.Message
			}
		}
	}
}

// ---- create ----

// DevboxCreate makes a dev box.
type DevboxCreate struct {
	Repository    string  `json:"repository" minLength:"3" maxLength:"300" doc:"owner/name of the repository."`
	Branch        string  `json:"branch,omitempty" maxLength:"250" doc:"Default: the repository's default branch."`
	Source        string  `json:"source,omitempty" maxLength:"128" doc:"Source provider instance (g/*). Default: the default one."`
	Name          string  `json:"name,omitempty" maxLength:"63" doc:"Default: the repository's name and branch."`
	EnvironmentID string  `json:"environmentId,omitempty" doc:"Environment its sandbox runs in. Default: the project's first environment."`
	Attach        bool    `json:"attach,omitempty" doc:"Join the environment's private network (it reaches the services there by name). Needs deploy rights on it (a protected environment's grant)."`
	Service       string  `json:"service,omitempty" doc:"With attach: a service whose variables the dev box gets (its running deployment's)."`
	CPU           float64 `json:"cpu,omitempty" minimum:"0" doc:"Default: hostRequirements.cpus, else devbox.cpu."`
	MemoryBytes   int64   `json:"memoryBytes,omitempty" minimum:"0" doc:"Default: hostRequirements.memory, else devbox.memory."`
	DiskBytes     int64   `json:"diskBytes,omitempty" minimum:"0" doc:"Default: hostRequirements.storage, else devbox.disk.default; at most devbox.disk.max."`
	Node          string  `json:"node,omitempty" maxLength:"64" doc:"The node it runs on, by name or id. Default: the node sandbox.node names, else the server's own machine. A dev box stays on its node, and is set up there from scratch: prebuilds are saved on the server's machine."`
}

var reBranch = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,250}$`)

// DevEnv is where a dev box runs.
type DevEnv struct{ ID, ProjectID, WorkspaceID string }

func (e DevEnv) chain() config.Chain {
	return Env(e).chain()
}

func (e DevEnv) sandbox() sandbox.Env {
	return sandbox.Env{ID: e.ID, ProjectID: e.ProjectID, WorkspaceID: e.WorkspaceID}
}

func (r *devRecord) env(ws string) DevEnv {
	return DevEnv{ID: r.EnvironmentID, ProjectID: r.ProjectID, WorkspaceID: ws}
}

// Create checks the request and the quotas, makes the volume and starts the
// sandbox (so a missing backend or driver answers at once), then sets the
// dev box up in the background.
func (d *Devboxes) Create(ctx context.Context, env DevEnv, owner string, in DevboxCreate) (*Devbox, error) {
	chain := env.chain()
	if !SetDevEnabled.Get(d.Config, chain) {
		return nil, problem(403, "devboxes_disabled", "Dev boxes are off here", "devbox.enabled is off for this project. Turn it on in Settings → Dev boxes, or on the Flags page.")
	}
	in.Repository, in.Branch = strings.TrimSpace(in.Repository), strings.TrimSpace(in.Branch)
	if !repoName.MatchString(in.Repository) {
		return nil, problem(422, "invalid", "Repository not valid", fmt.Sprintf("%q: give it as owner/name, e.g. acme/web.", in.Repository))
	}
	if in.Branch != "" && (!reBranch.MatchString(in.Branch) || strings.Contains(in.Branch, "..")) {
		return nil, problem(422, "invalid", "Branch not valid", fmt.Sprintf("%q is not a branch name.", in.Branch))
	}
	if in.Name != "" && !devName.MatchString(in.Name) {
		return nil, problem(422, "invalid", "Name not valid", "Use 1-63 letters, digits, spaces, '.', '_' and '-', starting with a letter or digit.")
	}
	if in.Service != "" && !in.Attach {
		return nil, problem(422, "invalid", "Service needs attach", "A service's variables come with the environment's network: set attach too.")
	}
	src, err := d.CloneSource(ctx, in.Source)
	if err != nil {
		return nil, err
	}
	now := d.Now().UTC()
	id := domain.NewID("devbox")
	r := &devRecord{Devbox: Devbox{ID: id, ProjectID: env.ProjectID, EnvironmentID: env.ID, OwnerID: owner, Name: in.Name, Repository: in.Repository,
		Source: src, Branch: in.Branch, State: DevCreating, Message: "Starting its sandbox.", Network: sandbox.NetIsolated, Service: in.Service,
		CPU: in.CPU, MemoryBytes: in.MemoryBytes, DiskBytes: in.DiskBytes, Folder: DevVolumePath + "/" + repoBase(in.Repository), CreatedAt: now}, Vars: in.Service != ""}
	r.Asked.CPU, r.Asked.Memory, r.Asked.Disk = in.CPU > 0, in.MemoryBytes > 0, in.DiskBytes > 0
	if r.Name == "" {
		r.Name = repoBase(in.Repository)
		if in.Branch != "" {
			r.Name += " " + in.Branch
		}
		if rs := []rune(r.Name); len(rs) > 63 {
			r.Name = string(rs[:63])
		}
	}
	if in.Attach {
		r.Network = sandbox.NetPrivate
	}
	r.CPU = firstNonZero(r.CPU, SetDevCPU.Get(d.Config, chain))
	r.MemoryBytes = firstNonZero(r.MemoryBytes, int64(SetDevMemory.Get(d.Config, chain)))
	r.DiskBytes = firstNonZero(r.DiskBytes, int64(SetDevDisk.Get(d.Config, chain)))
	if mx := int64(SetDevDiskMax.Get(d.Config, chain)); r.DiskBytes > mx {
		return nil, problem(422, "too_large", "Disk too large", fmt.Sprintf("Asked for %s; devbox.disk.max allows %s here. Ask for less, or raise the setting.", gibs(r.DiskBytes), gibs(mx)))
	}
	if d.NodeFor != nil {
		if r.Node, r.NodeName, err = d.NodeFor(env.sandbox(), in.Node); err != nil {
			return nil, err
		}
	}
	if err := d.takes(ctx, env, r, SetDevImage.Get(d.Config, chain)); err != nil {
		return nil, err
	}
	pb := d.newestPrebuild(ctx, env, r)
	unlock := d.lock(id)
	defer unlock()
	d.quota.Lock() // counts and the new record in one step: two creates never both pass the last slot
	err = d.checkQuota(ctx, env, owner, id, r.DiskBytes, true)
	if err == nil {
		err = d.save(ctx, r)
	}
	d.quota.Unlock()
	if err != nil {
		return nil, err
	}
	save := func() error { return d.save(ctx, r) }
	if err = d.boot(ctx, env, r, pb, "", save); err == nil {
		err = save()
	}
	if err != nil {
		bg := context.WithoutCancel(ctx)
		if left, derr := d.discard(bg, r, true); left != "" || derr != nil {
			d.Log.Warn("devbox: one that could not start left something behind", "devbox", r.ID, "left", left, "err", derr)
			if derr != nil { // it is still listed: say what to do with it
				r.State, r.Message = DevSetupFailed, "It could not start, and could not be deleted either. Delete it again. "+err.Error()
				_ = d.save(bg, r)
			}
		}
		return nil, err
	}
	d.spawn(r, env, func(ctx context.Context, gen int64) { d.setup(ctx, env, r.ID, gen, pb, "") })
	return &r.Devbox, nil
}

var devName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,62}$`)

func repoBase(repo string) string { return repo[strings.LastIndex(repo, "/")+1:] }

func gibs(n int64) string { return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30)) }

// CloneSource picks the source provider: the one asked for, else the default g/*, else the only one.
func (d *Devboxes) CloneSource(ctx context.Context, want string) (string, error) {
	if want != "" {
		return want, nil
	}
	list, err := d.Sources.Instances(ctx, "g")
	if err != nil {
		return "", err
	}
	var on []*domain.ComponentInstance
	for _, ci := range list {
		if !ci.Enabled {
			continue
		}
		if ci.IsDefault {
			return ci.ID, nil
		}
		on = append(on, ci)
	}
	if len(on) == 0 {
		return "", problem(409, "no_source", "No source provider", "A dev box clones its repository through a source provider (g/github, g/gitlab, g/gitea, g/git). Add one in Settings → Components.")
	}
	return on[0].ID, nil
}

// checkQuota counts a person's and the project's dev boxes (the caller holds d.quota).
// creating: a new dev box (total and disk count too); otherwise a start.
func (d *Devboxes) checkQuota(ctx context.Context, env DevEnv, owner, id string, disk int64, creating bool) error {
	chain := env.chain()
	recs, err := d.list(ctx, store.RecordFilter{Kind: KindDevbox, Scope: "project", ScopeIDs: []string{env.ProjectID}})
	if err != nil {
		return err
	}
	var mine, mineRunning, all, allRunning []*devRecord
	var mineDisk int64
	for _, r := range recs {
		if r.ID == id {
			continue
		}
		if r.State == DevRunning || r.State == DevSetupFailed {
			d.live(ctx, r, nil) // the idle timer may have paused it: then it does not count as running
		}
		run := r.running() && r.State != DevStopping || r.Up
		all = append(all, r)
		if run {
			allRunning = append(allRunning, r)
		}
		if r.OwnerID == owner {
			mine = append(mine, r)
			mineDisk += r.DiskBytes
			if run {
				mineRunning = append(mineRunning, r)
			}
		}
	}
	names := func(rs []*devRecord) string {
		var n []string
		for _, r := range rs {
			n = append(n, r.Name)
		}
		sort.Strings(n)
		if len(n) > 5 {
			n = append(n[:5], fmt.Sprintf("and %d more", len(n)-5))
		}
		return strings.Join(n, ", ")
	}
	if mx := SetDevMaxRunning.Get(d.Config, chain); len(mineRunning) >= mx {
		return problem(409, "quota_running", "Too many running dev boxes", fmt.Sprintf("You have %d running here (%s), the most devbox.user.max_running allows. "+
			"Stop one first, or ask an admin to raise the setting.", len(mineRunning), names(mineRunning)))
	}
	if mx := SetDevProjectRunning.Get(d.Config, chain); len(allRunning) >= mx {
		return problem(409, "quota_project_running", "This project runs as many dev boxes as it may", fmt.Sprintf("%d are running here, the most devbox.project.max_running allows. "+
			"Stop one that is not in use, or ask an admin to raise the setting.", len(allRunning)))
	}
	if !creating {
		return nil
	}
	if mx := SetDevMaxTotal.Get(d.Config, chain); len(mine) >= mx {
		return problem(409, "quota_total", "Too many dev boxes", fmt.Sprintf("You keep %d dev boxes here (%s), the most devbox.user.max_total allows. "+
			"Delete one you no longer need (its volume goes with it), or ask an admin to raise the setting.", len(mine), names(mine)))
	}
	if mx := SetDevProjectTotal.Get(d.Config, chain); len(all) >= mx {
		return problem(409, "quota_project_total", "This project keeps as many dev boxes as it may", fmt.Sprintf("It keeps %d, the most devbox.project.max_total allows. "+
			"Delete unused ones, or ask an admin to raise the setting.", len(all)))
	}
	if mx := int64(SetDevUserDisk.Get(d.Config, chain)); mineDisk+disk > mx {
		return problem(409, "quota_disk", "Not enough disk left", fmt.Sprintf("Your dev boxes here reserve %s and this one asks for %s; devbox.user.max_disk allows %s together. "+
			"Ask for a smaller disk, delete a dev box (%s), or ask an admin to raise the setting.", gibs(mineDisk), gibs(disk), gibs(mx), names(mine)))
	}
	return nil
}

// ---- volumes ----

func volID(devID, suffix string) string {
	v := strings.ReplaceAll(strings.ToLower(devID), "_", "-")
	if suffix != "" {
		v += "." + suffix
	}
	return v
}

var notVolChar = regexp.MustCompile(`[^a-z0-9-]+`)

// extraVolID names the volume of a mounts entry: the dev box's own, whatever the source says.
func extraVolID(devID, source string) string {
	s := strings.Trim(notVolChar.ReplaceAllString(strings.ToLower(source), "-"), "-")
	if len(s) > 28 {
		s = s[:28]
	}
	return volID(devID, firstNonEmpty(s, "data"))
}

// plan names the dev box's volumes; none when the environment has no volume driver.
func (d *Devboxes) plan(ctx context.Context, r *devRecord, extra []DevMount) error {
	if r.VolumeDriver == "" && len(r.Volumes) == 0 {
		drv, err := d.volumeDriver(ctx, r)
		if err != nil || drv == "" {
			return err
		}
		r.VolumeDriver = drv
		r.Volumes = []devVol{{ID: volID(r.ID, ""), Path: DevVolumePath}}
	}
	if r.VolumeDriver == "" {
		return nil
	}
	for _, m := range extra {
		if !slices.ContainsFunc(r.Volumes, func(v devVol) bool { return v.Path == m.Target }) {
			r.Volumes = append(r.Volumes, devVol{ID: extraVolID(r.ID, m.Source), Path: m.Target})
		}
	}
	return nil
}

// volumes creates (idempotent) the volumes plan named and leases them to the
// sandbox about to start.
func (d *Devboxes) volumes(ctx context.Context, r *devRecord, sbID string) ([]sandbox.Mount, error) {
	if len(r.Volumes) == 0 {
		return nil, nil
	}
	v, err := d.Volumes(r.VolumeDriver)
	if err != nil {
		return nil, problem(503, "volume_driver", "The volume driver is not running", fmt.Sprintf("%s did not answer (%v). Check it in Settings → Components.", r.VolumeDriver, err))
	}
	var out []sandbox.Mount
	size := uint64(max(r.DiskBytes, 0)) //nolint:gosec // positive
	for _, vol := range r.Volumes {
		if _, err := v.Create(ctx, connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: vol.ID, SizeBytes: size,
			Labels: map[string]string{"kild.project": r.ProjectID, "kild.environment": r.EnvironmentID, "kild.devbox": r.ID}}})); err != nil {
			return nil, problem(502, "volume", "Its volume could not be made", fmt.Sprintf("%s could not create volume %s: %s", r.VolumeDriver, vol.ID, connectMsg(err)))
		}
		att, err := v.Attach(ctx, connect.NewRequest(&volumev1.AttachRequest{VolumeId: vol.ID, WorkloadId: sbID, TakeOver: true}))
		if err != nil {
			return nil, problem(502, "volume", "Its volume could not be attached", fmt.Sprintf("%s could not attach volume %s: %s", r.VolumeDriver, vol.ID, connectMsg(err)))
		}
		out = append(out, sandbox.Mount{VolumeID: vol.ID, Path: vol.Path, Lease: att.Msg.GetLease().GetGeneration()})
	}
	return out, nil
}

func connectMsg(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

// deleteVolume deletes a volume whose sandbox is gone. A driver only detaches
// for the workload it names, and that can be a sandbox no record names any more.
func deleteVolume(ctx context.Context, v volumev1connect.VolumeServiceClient, id string) error {
	got, err := v.Get(ctx, connect.NewRequest(&volumev1.GetRequest{VolumeId: id}))
	if err == nil {
		if l := got.Msg.GetVolume().GetLease(); l != nil {
			_, err = v.Detach(ctx, connect.NewRequest(&volumev1.DetachRequest{VolumeId: id, WorkloadId: l.WorkloadId}))
		}
	}
	if err == nil {
		_, err = v.Delete(ctx, connect.NewRequest(&volumev1.DeleteRequest{VolumeId: id}))
	}
	if err != nil && connect.CodeOf(err) != connect.CodeNotFound {
		return err
	}
	return nil
}

// dropVolumes deletes the dev box's volumes, or says which are still there.
func (d *Devboxes) dropVolumes(ctx context.Context, r *devRecord) error {
	if r.VolumeDriver == "" || len(r.Volumes) == 0 {
		return nil
	}
	v, err := d.Volumes(r.VolumeDriver)
	if r.Node != "" && errors.Is(err, component.ErrNotFound) { // its node was removed: nobody is left to ask
		return nil
	}
	var bad []string
	for _, vol := range r.Volumes {
		verr := err
		if verr == nil {
			verr = deleteVolume(ctx, v, vol.ID)
		}
		if verr != nil {
			bad = append(bad, fmt.Sprintf("%s could not delete volume %s: %s", r.VolumeDriver, vol.ID, connectMsg(verr)))
		}
	}
	if len(bad) > 0 {
		return errors.New(strings.Join(bad, "; "))
	}
	return nil
}

// ---- the sandbox ----

// boot starts the dev box's sandbox: from the prebuild's snapshot, else from
// image (the default image when ""). The old sandbox, if any, is deleted first.
// save stores r: what is about to be made is in it before it is made, so a
// restart in between leaves nothing that no record names.
func (d *Devboxes) boot(ctx context.Context, env DevEnv, r *devRecord, pb *Prebuild, image string, save func() error) (err error) {
	chain := env.chain()
	if image == "" {
		image = SetDevImage.Get(d.Config, chain)
	}
	if err := d.takes(ctx, env, r, image); err != nil { // before its old sandbox goes
		return err
	}
	if pb == nil {
		d.giveGPU(ctx, env, r, r.Config, save) // without one it starts too, and readConfig says why
	} else {
		r.GPU, r.Card = false, gpu.Request{}
	}
	if r.SandboxID != "" {
		if err := d.Boxes.Delete(ctx, r.SandboxID); err != nil && !isNotFound(err) {
			return err
		}
		r.SandboxID = ""
	}
	cfg := r.Config
	if pb != nil {
		cfg = pb.Config
	}
	envVars, err := d.sandboxEnv(ctx, r, cfg)
	if err != nil {
		return err
	}
	sbID := domain.NewID("sandbox")
	r.SandboxID = sbID
	defer func() {
		if err != nil {
			if _, gerr := d.Boxes.Get(context.WithoutCancel(ctx), sbID); isNotFound(gerr) {
				r.SandboxID = ""
			}
		}
	}()
	if pb != nil && len(r.Volumes) == 0 { // its volume starts as the prebuild's
		r.VolumeDriver, r.Volumes = pb.VolumeDriver, []devVol{{ID: volID(r.ID, ""), Path: DevVolumePath}}
		if err := save(); err != nil {
			return err
		}
		if err := d.cloneVolume(ctx, r, pb); err != nil {
			d.Log.Info("devbox: prebuild volume not usable; starting without the prebuild", "devbox", r.ID, "prebuild", pb.ID, "err", err)
			pb, r.VolumeDriver, r.Volumes = nil, "", nil
		} else if cfg != nil {
			r.Folder = firstNonEmpty(cfg.WorkspaceFolder, r.Folder) // where the prebuild put the checkout
		}
	}
	var extra []DevMount
	if cfg != nil {
		extra = cfg.Mounts
		d.fit(chain, r, cfg)
	}
	if err := d.plan(ctx, r, extra); err != nil {
		return err
	}
	if err := save(); err != nil {
		return err
	}
	mounts, err := d.volumes(ctx, r, sbID)
	if err != nil {
		return err
	}
	idle := int(SetDevIdle.Get(d.Config, chain) / time.Second)
	req := sandbox.SandboxCreate{ID: sbID, Name: "devbox-" + r.ID[len(r.ID)-6:], Image: image, CPU: r.CPU, MemoryBytes: r.MemoryBytes, Network: r.Network,
		TimeoutSeconds: idle, Env: envVars, Mounts: mounts, PauseOnTimeout: true, OnlyCopy: len(mounts) == 0, Node: r.sandboxNode(), GPU: r.Card,
		Metadata: map[string]string{MetaDevbox: r.ID, MetaDevboxOwner: r.OwnerID}}
	if pb != nil {
		req.Snapshot, req.Image = pb.SnapshotID, ""
		r.Prebuild = pb.ID
	}
	sb, err := d.Boxes.Create(ctx, env.sandbox(), r.OwnerID, req, false)
	if err != nil && pb != nil { // the snapshot is gone or does not fit: from the image instead
		d.Log.Info("devbox: prebuild snapshot not usable; starting from the image", "devbox", r.ID, "prebuild", pb.ID, "err", err)
		r.Prebuild, req.Snapshot, req.Image = "", "", image
		if pb.Image != "" {
			req.Image = pb.Image
		}
		sb, err = d.Boxes.Create(ctx, env.sandbox(), r.OwnerID, req, false)
	}
	if err != nil {
		return err
	}
	r.SandboxID, r.Image = sb.ID, sb.Image
	if r.Prebuild == "" {
		cfg = r.Config
	}
	r.BootKey = bootKey(firstNonEmpty(image, sb.Image), cfg, r.CPU, r.MemoryBytes, r.GPU)
	return nil
}

// Sandbox metadata keys of a dev box's sandbox (core/api keeps them owner-only).
const (
	MetaDevbox      = "kild.devbox"
	MetaDevboxOwner = "kild.devbox.owner"
)

func isNotFound(err error) bool {
	var p *Problem
	return errors.Is(err, store.ErrNotFound) || errors.As(err, &p) && p.Status == 404 && p.Code != codeDeleteFailed // that one is still there
}

// sandboxEnv is the environment of the dev box's sandbox: containerEnv, and
// the attached service's variables. Never given to a prebuild.
func (d *Devboxes) sandboxEnv(ctx context.Context, r *devRecord, cfg *Devcontainer) (map[string]string, error) {
	out := map[string]string{}
	if cfg != nil {
		for k, v := range cfg.ContainerEnv {
			out[k] = v
		}
	}
	if r.Vars && r.Service != "" && d.Vars != nil {
		vars, err := d.Vars(ctx, r.EnvironmentID, r.Service)
		if err != nil {
			return nil, problem(409, "service_variables", "The service's variables could not be read", err.Error()+" Deploy the service first, or create the dev box without it.")
		}
		for k, v := range vars {
			out[k] = v
		}
	}
	return out, nil
}

// fit gives the dev box the CPU and memory hostRequirements asks for, unless its
// owner chose them, and no more than a sandbox may have. notes: what it does not get.
func (d *Devboxes) fit(chain config.Chain, r *devRecord, dc *Devcontainer) (notes []string) {
	cpu, mem := sandbox.Largest(d.Config, chain)
	if dc.CPUs > r.CPU {
		if r.Asked.CPU {
			notes = append(notes, fmt.Sprintf("devcontainer.json asks for %g CPUs, and this dev box was created with %g.", dc.CPUs, r.CPU))
		} else if r.CPU = max(r.CPU, min(dc.CPUs, cpu)); r.CPU < dc.CPUs {
			notes = append(notes, fmt.Sprintf("devcontainer.json asks for %g CPUs, and it gets %g, the most sandbox.cpu.max allows.", dc.CPUs, r.CPU))
		}
	}
	if dc.MemoryBytes > r.MemoryBytes {
		if r.Asked.Memory {
			notes = append(notes, fmt.Sprintf("devcontainer.json asks for %s of memory, and this dev box was created with %s.", gibs(dc.MemoryBytes), gibs(r.MemoryBytes)))
		} else if r.MemoryBytes = max(r.MemoryBytes, min(dc.MemoryBytes, mem)); r.MemoryBytes < dc.MemoryBytes {
			notes = append(notes, fmt.Sprintf("devcontainer.json asks for %s of memory, and it gets %s, the most sandbox.memory.max allows.", gibs(dc.MemoryBytes), gibs(r.MemoryBytes)))
		}
	}
	return notes
}

// waitRunning waits for the sandbox to run, or says why it did not.
func (d *Devboxes) waitRunning(ctx context.Context, sbID string) error {
	every := SetDevPoll.Get(d.Config, config.Instance)
	for {
		sb, err := d.Boxes.Get(ctx, sbID)
		if err != nil {
			return err
		}
		switch sb.State {
		case sandbox.StateRunning:
			return nil
		case sandbox.StateFailed, sandbox.StateStopped:
			return errors.New(archHint(sb.Message))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
	}
}

// archHint explains a start that failed on the image's architecture: sandboxes
// run the host's architecture only (gVisor does not emulate), so an image
// without a variant for it is refused with the fix.
func archHint(msg string) string {
	low := strings.ToLower(msg)
	if strings.Contains(low, "no match for platform") || strings.Contains(low, "exec format error") || strings.Contains(low, "does not provide the specified platform") {
		return msg + ". The image has no build for this machine's architecture, and dev boxes never run emulated (gVisor runs native code only). " +
			"Use a multi-architecture image (the mcr.microsoft.com/devcontainers images are), or build one for this architecture."
	}
	return msg
}

// ---- background work ----

// spawn runs f for the dev box's current generation; one job per dev box.
func (d *Devboxes) spawn(r *devRecord, env DevEnv, f func(ctx context.Context, gen int64)) {
	chain := env.chain()
	ctx, cancel := context.WithTimeout(d.base, SetDevCreateTimeout.Get(d.Config, chain))
	j := &devJob{cancel: cancel, done: make(chan struct{})}
	d.mu.Lock()
	d.jobs[r.ID] = j
	d.mu.Unlock()
	gen := r.Gen
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer close(j.done)
		defer cancel()
		defer func() {
			d.mu.Lock()
			if d.jobs[r.ID] == j {
				delete(d.jobs, r.ID)
			}
			d.mu.Unlock()
		}()
		defer func() { // a bug in one setup fails that dev box, never the server
			if p := recover(); p != nil {
				d.Log.Error("devbox setup panicked", "devbox", r.ID, "panic", p, "stack", string(debug.Stack()))
				_, _ = d.update(context.WithoutCancel(ctx), r.ID, gen, func(r *devRecord) {
					r.State, r.Step, r.Message = DevSetupFailed, "", fmt.Sprintf("An internal error stopped the setup (%v). This is a Kild bug: report it with the server log, then Rebuild.", p)
				})
			}
		}()
		f(ctx, gen)
	}()
}

// halt cancels the dev box's job and waits for it (never while holding its lock's work).
func (d *Devboxes) halt(id string) {
	d.mu.Lock()
	j := d.jobs[id]
	d.mu.Unlock()
	if j != nil {
		j.cancel()
		<-j.done
	}
}

// ---- operations ----

// begin locks a dev box for an operation: its job stops, and the generation moves on.
func (d *Devboxes) begin(ctx context.Context, id string) (*devRecord, func(), error) {
	unlock := d.lock(id)
	d.halt(id) // jobs never take the lock, so waiting for one under it is safe
	r, err := d.load(ctx, d.Store, id)
	if err != nil {
		unlock()
		return nil, nil, err
	}
	r.Gen++
	if d.nodeGone(r) { // and the server stopped before the dev box said so
		r.lose()
	}
	return r, unlock, nil
}

// Stop pauses a dev box (memory and files kept); on a backend that cannot
// checkpoint its sandbox is deleted and its volume kept (the next start is
// cold). An error leaves the sandbox as it was: still running, or, when no clear
// answer came, stopping until Probe gets one.
func (d *Devboxes) Stop(ctx context.Context, env DevEnv, id string) (*Devbox, error) {
	r, unlock, err := d.begin(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if r.State == DevStopped {
		return &r.Devbox, nil
	}
	was := r.State
	r.State, r.Step, r.Message = DevStopping, "", "Saving its memory and files."
	if err := d.save(ctx, r); err != nil {
		return nil, err
	}
	err = d.stopNow(ctx, env, r, was)
	if serr := d.save(context.WithoutCancel(ctx), r); err == nil {
		err = serr
	}
	if err != nil {
		return nil, err
	}
	return &r.Devbox, nil
}

const stoppedMsg = "Stopped. Start picks up where it left off."

// stopNow stops the dev box's sandbox and puts in r what is true after that
// (the caller saves it). was: its state before the stop. Without a clear answer
// it stays stopping, which Probe finishes; so does a removed member's, whatever
// the answer.
func (d *Devboxes) stopNow(ctx context.Context, env DevEnv, r *devRecord, was string) error {
	err := d.stopSandbox(ctx, r)
	var p *Problem
	switch {
	case err == nil:
		now := d.Now().UTC()
		r.State, r.Step, r.StoppedAt, r.Message = DevStopped, "", &now, stoppedMsg
		if r.SandboxID == "" {
			r.Message = "Stopped. Its memory was not kept, so Start sets it up again from " + r.source() + "."
		}
		if r.RemovedAt != nil {
			r.Message = fmt.Sprintf("Stopped because its owner no longer has access to the project. It is deleted on %s unless they are added back; a project admin can delete it now.",
				r.RemovedAt.Add(SetDevMemberGrace.Get(d.Config, env.chain())).Format("2 Jan 2006 15:04 MST"))
		}
	case r.RemovedAt != nil || !errors.As(err, &p) || sandbox.Unclear(err):
		r.State, r.Step, r.Message = DevStopping, "", "It is not stopped yet, and Kild tries again on its own. "+err.Error()
	case was == DevRunning || r.StartedAt != nil && (was == DevStarting || was == DevStopping):
		r.State, r.Message = DevRunning, "It could not be stopped, so it still runs. "+err.Error()
	default: // stopping it ended its setup
		r.State, r.Message = DevSetupFailed, "Its setup is not finished, and its sandbox could not be stopped, so it still runs. Stop it again, or Rebuild it. "+err.Error()
	}
	return err
}

// stopSandbox saves the dev box's sandbox. It deletes one with nothing to save
// (it ended, or its backend cannot checkpoint), and a removed member's that its
// backend refuses to save: the volume keeps the files. On an error everything is
// left as it is.
func (d *Devboxes) stopSandbox(ctx context.Context, r *devRecord) error {
	sb, err := d.settled(ctx, r)
	if err != nil {
		return err
	}
	if sb == nil {
		r.SandboxID, r.GPU = "", false
		return nil
	}
	switch sb.State {
	case sandbox.StatePaused:
		return nil
	case sandbox.StateCreating, sandbox.StateStopped, sandbox.StateFailed:
	default:
		_, err := d.Boxes.Pause(ctx, r.SandboxID)
		var p *Problem
		no := errors.As(err, &p) && !sandbox.Unclear(err)
		cannot := no && !sb.CanCheckpoint && p.Code == "unsupported"
		must := no && r.RemovedAt != nil && len(r.Volumes) > 0 // its owner may not go on using it, and the volume keeps the files
		if cannot && len(r.Volumes) == 0 {
			return problem(409, "only_copy", "Stopping it would delete its files", "This environment has no volume driver, so its files are only in its sandbox, and the sandbox backend cannot save that. "+
				"Push your work, then delete the dev box. For dev boxes that can stop, add a volume driver (v/dir) in Settings → Components.")
		}
		if err == nil || !cannot && !must && !sandbox.Ended(err) {
			return err
		}
	}
	if err := d.Boxes.Delete(ctx, r.SandboxID); err != nil && !isNotFound(err) {
		return err
	}
	r.SandboxID, r.GPU = "", false
	return nil
}

// settled reads the dev box's sandbox. When the answer to a pause or a resume of
// it was lost, it asks for the same again first. nil: there is no sandbox. An
// error: what became of it is not known, so nothing may be deleted for it.
func (d *Devboxes) settled(ctx context.Context, r *devRecord) (*sandbox.Sandbox, error) {
	if r.SandboxID == "" {
		return nil, nil
	}
	sb, err := d.Boxes.Get(ctx, r.SandboxID)
	if err == nil && (sb.State == sandbox.StatePausing || sb.State == sandbox.StateResuming) {
		if sb.State == sandbox.StatePausing {
			_, err = d.Boxes.Pause(ctx, r.SandboxID)
		} else {
			_, err = d.Boxes.Resume(ctx, r.SandboxID, 0)
		}
		if sandbox.Unclear(err) {
			return nil, err
		}
		sb, err = d.Boxes.Get(ctx, r.SandboxID) // a clear no settled it too
	}
	if isNotFound(err) {
		return nil, nil
	}
	return sb, err
}

// Start resumes a stopped dev box; when its sandbox cannot resume it starts
// cold from the image with the same volume and says so.
func (d *Devboxes) Start(ctx context.Context, env DevEnv, id string) (*Devbox, error) {
	r, unlock, err := d.begin(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	switch r.State {
	case DevRunning:
		d.live(ctx, r, nil)
		if r.State == DevRunning {
			return &r.Devbox, nil
		}
	case DevStopped, DevStopping, DevFailed:
	default:
		return nil, problem(409, "conflict", "Not stopped", "It is "+r.State+". Wait for it, or Stop it first.")
	}
	if err := d.nodeUse(r.Node, false); err != nil {
		return nil, err
	}
	d.quota.Lock()
	err = d.checkQuota(ctx, env, r.OwnerID, r.ID, 0, false)
	if err == nil {
		r.GPU = r.hasGPU()
		r.State, r.Step, r.Message, r.Notice = DevStarting, "", "Resuming.", ""
		err = d.save(ctx, r)
	}
	d.quota.Unlock()
	if err != nil {
		return nil, err
	}
	d.spawn(r, env, func(ctx context.Context, gen int64) { d.resume(ctx, env, id, gen) })
	return &r.Devbox, nil
}

// Rebuild sets the dev box up again from its devcontainer.json (after it
// changed, or to retry a failed setup): a new sandbox, the same volume.
func (d *Devboxes) Rebuild(ctx context.Context, env DevEnv, id string) (*Devbox, error) {
	r, unlock, err := d.begin(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := d.takes(ctx, env, r, firstNonEmpty(r.Image, SetDevImage.Get(d.Config, env.chain()))); err != nil {
		return nil, err
	}
	d.quota.Lock() // as in Create: nobody else gets the slot between the count and the save
	if !r.running() || r.State == DevStopping {
		err = d.checkQuota(ctx, env, r.OwnerID, r.ID, 0, false)
	}
	if err == nil {
		r.GPU = r.hasGPU()
		r.State, r.Step, r.Message, r.Notice, r.Log, r.Prebuild = DevCreating, "", "Rebuilding: starting a new sandbox.", "", nil, ""
		err = d.save(ctx, r)
	}
	d.quota.Unlock()
	if err != nil {
		return nil, err
	}
	d.spawn(r, env, func(ctx context.Context, gen int64) { d.cold(ctx, env, id, gen, "") })
	return &r.Devbox, nil
}

// Delete removes a dev box, its sandbox and its volumes. When one of those
// cannot be deleted the dev box stays, so it can be tried again.
func (d *Devboxes) Delete(ctx context.Context, id string) error {
	_, err := d.delete(ctx, id, false)
	return err
}

// Forget deletes a dev box like Delete, and removes Kild's record even when its
// sandbox or a volume cannot be deleted. left is what is still on the host then.
func (d *Devboxes) Forget(ctx context.Context, id string) (left string, err error) {
	return d.delete(ctx, id, true)
}

func (d *Devboxes) delete(ctx context.Context, id string, force bool) (string, error) {
	r, unlock, err := d.begin(ctx, id)
	if err != nil {
		return "", err
	}
	defer unlock()
	left, err := d.discard(ctx, r, force)
	if err != nil {
		before := r.State + r.Message
		switch r.State { // begin ended its job
		case DevCreating, DevSettingUp:
			r.State = DevSetupFailed
		case DevStarting:
			r.State = DevStopped
		}
		if r.SandboxID == "" {
			r.State = DevStopped
		}
		r.Step, r.Message = "", "It could not be deleted. "+err.Error()
		if before != r.State+r.Message {
			if serr := d.save(context.WithoutCancel(ctx), r); serr != nil {
				d.Log.Warn("devbox: saving a failed delete", "devbox", id, "err", serr)
			}
		}
		return "", err
	}
	d.mu.Lock()
	delete(d.locks, id)
	d.mu.Unlock()
	return left, nil
}

const codeDeleteFailed = "delete_failed" // core/sandbox's too

// discard deletes what the dev box holds, then its record. What cannot be
// deleted ends it there, or with force is left on the host and named in left.
func (d *Devboxes) discard(ctx context.Context, r *devRecord, force bool) (left string, err error) {
	var stays []string
	if r.SandboxID != "" {
		if force {
			left, err = d.Boxes.Forget(ctx, r.SandboxID)
		} else {
			err = d.Boxes.Delete(ctx, r.SandboxID)
		}
		if err != nil && !isNotFound(err) {
			return "", err
		}
		if left != "" {
			stays = append(stays, left)
		}
		r.SandboxID = ""
	}
	if err := d.dropVolumes(ctx, r); err != nil {
		if !force {
			return "", problem(502, codeDeleteFailed, "Its files could not be deleted", err.Error()+". If that cannot be fixed, remove it from Kild anyway (Remove anyway; in the API, DELETE with ?force=true): "+
				"Kild forgets the dev box, and what could not be deleted stays on the host until it is removed there.")
		}
		stays = append(stays, err.Error())
	}
	return strings.Join(stays, "\n"), d.Store.Tx(ctx, func(tx store.Tx) error {
		if err := tx.DeleteRecord(ctx, KindDevbox, r.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return tx.Emit(store.NewEvent(ctx, domain.TopicProject(r.ProjectID), "devbox.deleted", r.ID, map[string]string{"id": r.ID}))
	})
}

// Token mints the dev box's git helper token: kdbx_<id>.<secret>; only its hash is kept.
func newDevToken(id string) (token, hash string) {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	token = "kdbx_" + id + "." + hex.EncodeToString(b)
	return token, tokenHash(token)
}

func tokenHash(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

func firstNonZero[T comparable](a, b T) T {
	var zero T
	if a != zero {
		return a
	}
	return b
}
