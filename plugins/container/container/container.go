// Package container is c/container, the default container backend
// (docs/05-runtime-backends.md): it drives the node's containerd 2 with crun
// as the runtime binary (runc as the fallback), executed as separate programs.
//
// Workloads run under containerd shims, never as children of this component,
// the agent or the server, so restarting or upgrading any of them leaves
// workloads running; on start c/container re-adopts them from containerd
// (Recover, List) and resumes applies that were in flight.
//
// The workload spec is an allowlist: buildSpec turns the platform spec into an
// OCI spec that can only ever contain what is listed there (a user namespace,
// a dropped capability set, no-new-privileges, the default seccomp profile,
// cgroup v2 limits, volume mounts resolved by c/container itself). There is no
// field for privileged mode, host namespaces, devices, host paths or added
// capabilities, so nothing upstream can ask for them. A spec can ask for a
// number of GPUs, and only core/gpu says which devices that means, once an
// admin turned GPUs on (gpu.go).
//
// Logs: each shim runs this binary as its logging driver (`log-driver`), which
// writes rotated JSON-lines files that outlive the component.
//
// Sources: containerd 2 client and binary logging (containerd/containerd
// core/runtime/v2/README.md "Logging"), the OCI runtime spec, Docker's default
// capability set and seccomp profile (moby/profiles), and Kubernetes' user
// namespace design (KEP-127) for per-workload ID ranges.
package container

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"

	"connectrpc.com/connect"
	containerd "github.com/containerd/containerd/v2/client"
	"golang.org/x/sync/singleflight"

	"github.com/oxums/kild/core/gpu"
	"github.com/oxums/kild/core/image"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	"github.com/oxums/kild/gen/kild/container/v1/containerv1connect"
	"github.com/oxums/kild/plugins/hostreq"
	sdk "github.com/oxums/kild/sdk/go"
	"github.com/oxums/kild/sdk/go/require"
)

const ID = "c/container"

func init() { sdk.Register(ID, New) }

// LogDriverArg is the first argument the shim passes to this binary to run it
// as a logging driver. The standalone c-container binary and `kild` both
// handle it (see RunLogDriver).
const LogDriverArg = "log-driver"

// Config is the instance config. Every tunable of the backend lives here.
type Config struct {
	ContainerdAddress string           `json:"containerdAddress"`
	Namespace         string           `json:"namespace"`
	Snapshotter       string           `json:"snapshotter"`
	Runtime           string           `json:"runtime"` // auto | crun | runc
	AllowedRuntimes   []string         `json:"allowedRuntimes"`
	CgroupParent      string           `json:"cgroupParent"`
	VolumeRoot        string           `json:"volumeRoot"`
	RequireLease      bool             `json:"requireLease"`
	NetnsRoots        []string         `json:"netnsRoots"`
	MaxMounts         int              `json:"maxMounts"`
	CopyUpMaxMiB      int              `json:"copyUpMaxMiB"`
	UserNamespaces    bool             `json:"userNamespaces"`
	IDBase            uint32           `json:"idBase"`
	IDRanges          uint32           `json:"idRanges"`
	Capabilities      []string         `json:"capabilities"`
	ApparmorProfile   string           `json:"apparmorProfile"`
	NoFile            uint64           `json:"noFile"`
	DefaultPids       uint32           `json:"defaultPids"`
	ShmSizeMiB        uint32           `json:"shmSizeMiB"`
	MaxFiles          int              `json:"maxFiles"`
	MaxFileKiB        int              `json:"maxFileKiB"`
	StopGraceMs       uint32           `json:"stopGraceMs"`
	LogMaxMiB         float64          `json:"logMaxMiB"`
	LogFiles          int              `json:"logFiles"`
	LogPollMs         int              `json:"logPollMs"`
	MinStatsMs        int              `json:"minStatsMs"`
	PullMinFreeGiB    float64          `json:"pullMinFreeGiB"`
	PullConcurrency   int              `json:"pullConcurrency"`
	PullProgressMs    int              `json:"pullProgressMs"`
	PullStallMs       int              `json:"pullStallMs"`    // 0: a config saved before it (its default)
	SourceMinSpeed    *int             `json:"sourceMinSpeed"` // nil: a config saved before it (its default)
	PrepareProgressMs int              `json:"prepareProgressMs"`
	CertsDir          string           `json:"certsDir"`
	Registries        []image.Registry `json:"registries"`
	RegistryAuth      string           `json:"registryAuth"`
	EventRetryMs      int              `json:"eventRetryMs"`
	CleanupTimeoutMs  int              `json:"cleanupTimeoutMs"` // the runtime's forced delete (taskend.go, D147)
	HealthDefaults    HealthDefaults   `json:"healthDefaults"`
	// P3 (D91, D92): emulated architectures, and more volume directories (v/nfs).
	Emulation             bool     `json:"emulation"`
	EmulatedArchitectures []string `json:"emulatedArchitectures"`
	BinfmtDir             string   `json:"binfmtDir"`
	VolumeRoots           []string `json:"volumeRoots"`
	FilesListLimit        int      `json:"filesListLimit"`
	// GPUs (D381, gpu.go).
	gpu.Settings
	GPUCDIDirs []string `json:"gpuCdiDirs"`
}

// HealthDefaults fill probe fields a spec leaves at zero.
type HealthDefaults struct {
	IntervalMs    uint32 `json:"intervalMs"`
	TimeoutMs     uint32 `json:"timeoutMs"`
	Retries       uint32 `json:"retries"`
	StartPeriodMs uint32 `json:"startPeriodMs"`
	FirstMs       uint32 `json:"firstMs"` // the first checks while a workload starts (pace); 0: a config saved before it
	SoonMs        uint32 `json:"soonMs"`  // the longest wait between two of them; 0: the same
	LaterMs       uint32 `json:"laterMs"` // the longest wait once it has been starting for LaterAfterMs
	LaterAfterMs  uint32 `json:"laterAfterMs"`
}

// defaultCaps is Docker's default set without NET_RAW, MKNOD and AUDIT_WRITE:
// what ordinary images need (binding low ports, changing users, chown).
var defaultCaps = []string{"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_FOWNER", "CAP_FSETID", "CAP_KILL", "CAP_NET_BIND_SERVICE",
	"CAP_SETFCAP", "CAP_SETGID", "CAP_SETPCAP", "CAP_SETUID", "CAP_SYS_CHROOT"}

// allowedCaps is the most an admin may grant: Docker's default set. Nothing
// that reaches the host (SYS_ADMIN, NET_ADMIN, SYS_PTRACE, SYS_MODULE…) is listable.
var allowedCaps = append(append([]string{}, defaultCaps...), "CAP_NET_RAW", "CAP_MKNOD", "CAP_AUDIT_WRITE")

var instanceSchema = func() []byte {
	caps, _ := json.Marshal(allowedCaps)
	defCaps, _ := json.Marshal(defaultCaps)
	return []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Containers (containerd + crun)",
  "properties": {
    "containerdAddress": {"type": "string", "default": "/run/containerd/containerd.sock", "title": "containerd socket", "x-ui": {"group": "Runtime", "order": 1}},
    "namespace": {"type": "string", "default": "kild", "pattern": "^[a-z0-9][a-z0-9._-]{0,62}$", "title": "containerd namespace",
      "description": "Kild's workloads and images live here, apart from Docker's (moby) and Kubernetes' (k8s.io).", "x-ui": {"group": "Runtime", "order": 2, "advanced": true}},
    "snapshotter": {"type": "string", "default": "overlayfs", "title": "Snapshotter", "x-ui": {"group": "Runtime", "order": 3, "advanced": true}},
    "runtime": {"type": "string", "default": "auto", "enum": ["auto", "crun", "runc"], "title": "OCI runtime",
      "description": "auto uses crun when installed, else runc.", "x-ui": {"group": "Runtime", "order": 4}},
    "allowedRuntimes": {"type": "array", "items": {"type": "string"}, "default": ["crun", "runc"], "title": "Runtimes workloads may pick",
      "description": "Values the container/runtime hint may name (binary names or absolute paths).", "x-ui": {"group": "Runtime", "order": 5, "advanced": true}},
    "cgroupParent": {"type": "string", "default": "/kild", "title": "cgroup parent", "x-ui": {"group": "Runtime", "order": 6, "advanced": true}},
    "volumeRoot": {"type": "string", "default": "/var/lib/kild-agent/volumes", "title": "v/dir volume directory",
      "description": "Where v/dir keeps volumes; mounts are resolved here and nowhere else.", "x-ui": {"group": "Volumes", "order": 10}},
    "volumeRoots": {"type": "array", "items": {"type": "string"}, "default": ["/var/lib/kild-agent/nfs"], "title": "More volume directories",
      "description": "Other volume drivers' directories with v/dir's layout, searched after the v/dir one: v/nfs mounts its export at its mount point (D92). Mounts are resolved under these and nowhere else.", "x-ui": {"group": "Volumes", "order": 10.5, "advanced": true}},
    "requireLease": {"type": "boolean", "default": true, "title": "Require a volume lease",
      "description": "Refuse a mount unless the volume is attached to this workload (single writer).", "x-ui": {"group": "Volumes", "order": 11, "advanced": true}},
    "maxMounts": {"type": "integer", "default": 3, "minimum": 1, "maximum": 16, "title": "Volumes per workload",
      "description": "Keep in step with limits.service.volumes.", "x-ui": {"group": "Volumes", "order": 12}},
    "copyUpMaxMiB": {"type": "integer", "default": 10240, "minimum": 0, "maximum": 1048576, "title": "Largest image copy into a new volume",
      "description": "A new volume gets the image's files at its mount path, like Docker (D71). Above this size the start fails with how to proceed instead of filling the disk (0: no limit). Turn copying off with volumes.copy_up.",
      "x-ui": {"group": "Volumes", "order": 13, "unit": "MiB", "advanced": true}},
    "netnsRoots": {"type": "array", "items": {"type": "string"}, "default": ["/run/netns", "/var/run/netns"], "title": "Network namespace directories",
      "description": "A workload may only join a network namespace under one of these.", "x-ui": {"group": "Network", "order": 20, "advanced": true}},
    "userNamespaces": {"type": "boolean", "default": true, "title": "User namespace per workload",
      "description": "Root inside a workload is an unprivileged user on the host.", "x-ui": {"group": "Security", "order": 30}},
    "idBase": {"type": "integer", "default": 1000000, "minimum": 65536, "maximum": 4000000000, "title": "First host ID for workloads", "x-ui": {"group": "Security", "order": 31, "advanced": true}},
    "idRanges": {"type": "integer", "default": 4096, "minimum": 1, "maximum": 60000, "title": "ID ranges", "description": "Each workload gets 65536 IDs; this many ranges are available.", "x-ui": {"group": "Security", "order": 32, "advanced": true}},
    "capabilities": {"type": "array", "items": {"type": "string", "enum": ` + string(caps) + `}, "uniqueItems": true, "default": ` + string(defCaps) + `,
      "title": "Capabilities", "description": "Granted inside the workload's user namespace. Only Docker's default set can be listed.", "x-ui": {"group": "Security", "order": 33, "advanced": true}},
    "apparmorProfile": {"type": "string", "default": "", "title": "AppArmor profile", "description": "Empty: none (the host may not have AppArmor).", "x-ui": {"group": "Security", "order": 34, "advanced": true}},
    "noFile": {"type": "integer", "default": 1048576, "minimum": 1024, "maximum": 1073741816, "title": "Open files limit", "x-ui": {"group": "Limits", "order": 40, "advanced": true}},
    "defaultPids": {"type": "integer", "default": 4096, "minimum": 16, "maximum": 4194304, "title": "Default process limit", "description": "Used when a spec sets none.", "x-ui": {"group": "Limits", "order": 41}},
    "shmSizeMiB": {"type": "integer", "default": 64, "minimum": 1, "maximum": 65536, "title": "/dev/shm size", "x-ui": {"group": "Limits", "order": 42, "unit": "MiB", "advanced": true}},
    "maxFiles": {"type": "integer", "default": 64, "minimum": 0, "maximum": 1024, "title": "File mounts per workload", "x-ui": {"group": "Limits", "order": 43, "advanced": true}},
    "filesListLimit": {"type": "integer", "default": 5000, "minimum": 1, "maximum": 1000000, "title": "Files listed per directory",
      "description": "The file browser and the sandbox file API list at most this many entries of one directory when files are read through tools inside the workload (c/gvisor).", "x-ui": {"group": "Limits", "order": 43.5, "advanced": true}},
    "maxFileKiB": {"type": "integer", "default": 1024, "minimum": 1, "maximum": 65536, "title": "Largest file mount", "x-ui": {"group": "Limits", "order": 44, "unit": "KiB", "advanced": true}},
    "stopGraceMs": {"type": "integer", "default": 10000, "minimum": 0, "maximum": 3600000, "title": "Default stop grace period", "x-ui": {"group": "Limits", "order": 45, "unit": "ms"}},
    "logMaxMiB": {"type": "number", "default": 20, "minimum": 0.1, "maximum": 10240, "title": "Log file size", "description": "A workload's log file rotates at this size.", "x-ui": {"group": "Logs", "order": 50, "unit": "MiB"}},
    "logFiles": {"type": "integer", "default": 5, "minimum": 1, "maximum": 100, "title": "Log files kept", "x-ui": {"group": "Logs", "order": 51}},
    "logPollMs": {"type": "integer", "default": 250, "minimum": 20, "maximum": 10000, "title": "Log follow interval", "x-ui": {"group": "Logs", "order": 52, "unit": "ms", "advanced": true}},
    "minStatsMs": {"type": "integer", "default": 250, "minimum": 50, "maximum": 60000, "title": "Fastest stats interval", "x-ui": {"group": "Logs", "order": 53, "unit": "ms", "advanced": true}},
    "pullMinFreeGiB": {"type": "number", "default": 2, "minimum": 0, "maximum": 1048576, "title": "Free space floor for pulls", "x-ui": {"group": "Images", "order": 60, "unit": "GiB"}},
    "pullConcurrency": {"type": "integer", "default": 3, "minimum": 1, "maximum": 32, "title": "Parallel layer downloads", "x-ui": {"group": "Images", "order": 61, "advanced": true}},
    "pullStallMs": {"type": "integer", "default": 120000, "minimum": 1000, "maximum": 3600000, "title": "Stalled pull limit", "description": "A pull that receives nothing for this long is ended and reported as stalled, instead of waiting for a registry that no longer answers.", "x-ui": {"group": "Images", "order": 63, "unit": "ms", "advanced": true}},
    "sourceMinSpeed": {"type": "integer", "default": 65536, "minimum": 0, "maximum": 1073741824, "title": "Slowest registry for base layers", "description": "With Smart layer transfer, a registry that sends less than this per second is left for the server, which has the layer too (0: never).", "x-ui": {"group": "Images", "order": 63.5, "unit": "bytes", "advanced": true}},
    "pullProgressMs": {"type": "integer", "default": 500, "minimum": 50, "maximum": 60000, "title": "Pull progress interval", "description": "How often a pull's per-layer progress is read from the content store and handed to Kild (the deployment's pull card).", "x-ui": {"group": "Images", "order": 62, "unit": "ms", "advanced": true}},
    "prepareProgressMs": {"type": "integer", "default": 10000, "minimum": 0, "maximum": 600000, "title": "File copy progress interval", "description": "How often the deploy log reports a slow copy of an image's files for a user namespace (0: never).", "x-ui": {"group": "Images", "order": 62.5, "unit": "ms", "advanced": true}},
    "certsDir": {"type": "string", "default": "/etc/containerd/certs.d", "title": "Registry hosts directory", "description": "containerd hosts.toml and CA files per registry.", "x-ui": {"group": "Images", "order": 63, "advanced": true}},
    "registries": {"type": "array", "default": [], "title": "Registries", "description": "Hosts that need plain HTTP. Logins are in Settings, Registries.", "x-ui": {"group": "Images", "order": 64},
      "items": {"type": "object", "properties": {
        "host": {"type": "string", "title": "Host", "default": ""},
        "insecure": {"type": "boolean", "title": "Plain HTTP", "default": false}}}},
    "registryAuth": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Registry logins",
      "description": "The old place for logins, as a Docker config.json. Settings, Registries is easier: it checks each login, and works for workspaces and projects too. A login there wins over one here. Encrypted at rest.",
      "x-ui": {"group": "Images", "order": 65, "widget": "textarea"}},
    "emulation": {"type": "boolean", "default": false, "title": "Allow emulation",
      "description": "Run services set to another CPU architecture under QEMU user-mode emulation (several times slower). Turned on together with the emulator by Turn on on the machine's page (Settings, Nodes).",
      "x-ui": {"group": "Architectures", "order": 80}},
    "emulatedArchitectures": {"type": "array", "items": {"type": "string", "enum": ["amd64", "arm64", "riscv64"]}, "uniqueItems": true, "default": ["amd64", "arm64", "riscv64"],
      "title": "Architectures to emulate", "description": "Which foreign architectures may run emulated. This node's own is always native.", "x-ui": {"group": "Architectures", "order": 81}},
    "binfmtDir": {"type": "string", "default": "/proc/sys/fs/binfmt_misc", "title": "binfmt_misc directory", "description": "Where the kernel lists registered interpreters.", "x-ui": {"group": "Architectures", "order": 82, "advanced": true}},` + gpuSchema + `
    "eventRetryMs": {"type": "integer", "default": 1000, "minimum": 50, "maximum": 60000, "title": "Event reconnect delay", "x-ui": {"group": "Runtime", "order": 7, "unit": "ms", "advanced": true}},
    "cleanupTimeoutMs": {"type": "integer", "default": 20000, "minimum": 1000, "maximum": 600000, "title": "Runtime cleanup timeout",
      "description": "When a workload is deleted and containerd cannot delete its task (its runtime died), the OCI runtime's own forced delete clears what is left. How long that may take.", "x-ui": {"group": "Runtime", "order": 8, "unit": "ms", "advanced": true}},
    "healthDefaults": {"type": "object", "title": "Health check defaults", "x-ui": {"group": "Health", "order": 70},
      "properties": {
        "intervalMs": {"type": "integer", "default": 10000, "minimum": 100, "maximum": 3600000, "title": "Interval", "x-ui": {"unit": "ms"}},
        "timeoutMs": {"type": "integer", "default": 5000, "minimum": 100, "maximum": 600000, "title": "Timeout", "x-ui": {"unit": "ms"}},
        "retries": {"type": "integer", "default": 3, "minimum": 1, "maximum": 100, "title": "Failures before unhealthy"},
        "startPeriodMs": {"type": "integer", "default": 0, "minimum": 0, "maximum": 3600000, "title": "Start period", "x-ui": {"unit": "ms"}},
        "firstMs": {"type": "integer", "default": 100, "minimum": 10, "maximum": 3600000, "title": "First checks", "description": "While a service starts or wakes it is asked this soon, then a little less often, so that a quick start is seen at once. Failures in between do not count.", "x-ui": {"unit": "ms"}},
        "soonMs": {"type": "integer", "default": 500, "minimum": 10, "maximum": 3600000, "title": "Checks while it starts", "description": "At least this often while a service starts or wakes.", "x-ui": {"unit": "ms"}},
        "laterAfterMs": {"type": "integer", "default": 5000, "minimum": 1, "maximum": 3600000, "title": "Slow start after", "description": "A service that starts for longer than this is asked less often.", "x-ui": {"unit": "ms"}},
        "laterMs": {"type": "integer", "default": 1000, "minimum": 10, "maximum": 3600000, "title": "Checks of a slow start", "description": "At least this often until it is healthy. An HTTP check that got no answer for this long is asked again beside the first, then after twice as long.", "x-ui": {"unit": "ms"}}}}
  }
}`)
}()

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	b := newBackend(env)
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "container", Version: "0.1.0", DisplayName: "Containers", Icon: "box",
			Description:    "Runs workloads as hardened containers with containerd and crun. The default backend.",
			Contracts:      map[string][]string{"container": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: false,
			Provides:     []string{"netns", "exec.tty", "restart-survival", "volume.dir", "pause"},
			Requirements: []require.Requirement{hostreq.Containerd, hostreq.OCIRuntime, hostreq.Qemu},
		},
		Configure: b.configure,
		Test:      b.test,
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(containerv1connect.NewContainerServiceHandler(b, opts...))
		},
		Health: b.health,
		Close:  b.close,
	}, nil
}

func newBackend(env *sdk.Env) *backend {
	b := &backend{env: env, ops: map[string]*op{}, watchers: map[chan *containerv1.WatchResponse]watchFilter{},
		stopping: map[string]bool{}, probes: map[string]*prober{}, samples: map[string]statSample{}, pulls: map[string]*containerv1.ImagePull{}, gpu: &gpu.Host{}, gpuVendors: gpu.Vendors}
	b.ctx, b.cancel = context.WithCancel(context.Background())
	return b
}

type watchFilter map[string]bool

type backend struct {
	containerv1connect.UnimplementedContainerServiceHandler
	env *sdk.Env
	fl  Flavor // zero for c/container itself (flavor.go)
	cfg sdk.Config[Config]

	ctx    context.Context // ends on Close
	cancel context.CancelFunc

	mu       sync.Mutex
	client   *containerd.Client
	images   *image.Service
	runtime  string // resolved runtime binary
	ids      *idAllocator
	ops      map[string]*op                    // in-flight or failed applies, by handle
	pulls    map[string]*containerv1.ImagePull // image pull of each workload's apply, by handle, until it is deleted
	watchers map[chan *containerv1.WatchResponse]watchFilter
	stopping map[string]bool
	saving   map[string]string // workloads a checkpoint or restore is working on, and which checkpoint (checkpoint.go)
	probes   map[string]*prober
	samples  map[string]statSample
	started  bool
	gpu      *gpu.Host // this machine's GPUs (gpu.go)

	statErrs   sync.Map // handle → the last stats error warned about (stats.go)
	gpuTrial   gpu.Trial
	gpuEnds    singleflight.Group // kills of containers with a GPU, by handle (taskend.go)
	gpuVendors []gpu.Vendor       // others in tests

	pausing  [64]sync.Mutex // pauseLock (pause.go)
	commands map[string]int // handle → commands that run in it now (pause.go); under mu
	ahead    uint64         // what is being read back from swap now (readAhead); under mu
	looks    sync.Map       // handle → look, of paused workloads
}

func (b *backend) close() {
	b.cancel()
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, p := range b.probes {
		p.stop()
	}
	if b.client != nil {
		_ = b.client.Close() // closing the connection only; workloads keep running
	}
}

// conn returns the containerd client once configured.
func (b *backend) conn() (*containerd.Client, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.client == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("c/container is not configured yet"))
	}
	return b.client, nil
}
