// Package docker is c/docker (D49, docs/05-runtime-backends.md): an optional
// container backend that drives an existing Docker or Podman daemon over its
// API socket instead of running crun/runc itself like c/container.
//
// One component, two engines: it speaks the Docker Engine API, pinned to one
// version (apiVersion, default 1.41: the oldest Docker 29 still accepts, and
// the version Podman 4 and 5 serve on their Docker-compatible socket). The
// engine is detected from /version and its differences are reported as
// capabilities, never discovered by a failing deploy.
//
// The daemon owns the containers, so they keep running while Kild restarts;
// c/docker re-adopts them by label (kild.managed-by, kild.instance) on start,
// as Coolify, Portainer and Dozzle find their objects by label. Objects
// without both labels are never touched, and c/docker never prunes.
//
// Access to the daemon's socket is root-equivalent on that host. Kild never
// mounts it into a workload, and the spec is the same allowlist as
// c/container: createBody (spec.go) has no field for privileged mode, host
// namespaces, devices, host paths or added capabilities beyond Docker's
// default set, so nothing upstream can ask for them.
//
// Why a thin client and not github.com/moby/moby/client: c/docker needs about
// twenty calls. The moby client drags in the API types tree, OpenTelemetry
// instrumentation and its own version-negotiation rules into the single kild
// binary, and SCA scanners flag the module for daemon-side CVEs. net/http over
// the socket with the documented JSON is a few hundred lines we control.
//
// Sources: Docker Engine API reference v1.41 and the version matrix
// (docs.docker.com/reference/api/engine), "Protect the Docker daemon socket"
// (docs.docker.com/engine/security/protect-access), Podman's REST API and its
// compatibility notes (docs.podman.io/en/latest/_static/api.html,
// podman.io/blogs/2020/07/01/rest-versioning), rootless Podman's cgroup v2
// delegation (github.com/containers/podman/blob/main/troubleshooting.md), and
// the docker CLI's ssh connhelper (`docker system dial-stdio`).
package docker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "c/docker"

func init() { sdk.Register(ID, New) }

// Config is the instance config. Every tunable of the backend lives here.
type Config struct {
	Endpoint              string         `json:"endpoint"`
	APIVersion            string         `json:"apiVersion"`
	TLSCA                 string         `json:"tlsCA"`
	TLSCert               string         `json:"tlsCert"`
	TLSKey                string         `json:"tlsKey"`
	TLSServerName         string         `json:"tlsServerName"`
	SSHCommand            string         `json:"sshCommand"`
	SSHArgs               []string       `json:"sshArgs"`
	SSHRemoteCommand      string         `json:"sshRemoteCommand"`
	ConnectTimeoutMs      int            `json:"connectTimeoutMs"`
	RequestTimeoutMs      int            `json:"requestTimeoutMs"`
	IdleConnMs            int            `json:"idleConnMs"`
	NamePrefix            string         `json:"namePrefix"`
	NetworkPerEnvironment bool           `json:"networkPerEnvironment"`
	NetworkDriver         string         `json:"networkDriver"`
	AliasDomain           string         `json:"aliasDomain"`
	AttachNetworks        []string       `json:"attachNetworks"`
	VolumeDriver          string         `json:"volumeDriver"`
	SingleWriter          bool           `json:"singleWriter"`
	MaxMounts             int            `json:"maxMounts"`
	Capabilities          []string       `json:"capabilities"`
	Runtime               string         `json:"runtime"`
	RestartPolicy         string         `json:"restartPolicy"`
	NoFile                int64          `json:"noFile"`
	DefaultPids           uint32         `json:"defaultPids"`
	ShmSizeMiB            uint32         `json:"shmSizeMiB"`
	MaxFiles              int            `json:"maxFiles"`
	MaxFileKiB            int            `json:"maxFileKiB"`
	StopGraceMs           uint32         `json:"stopGraceMs"`
	LogDriver             string         `json:"logDriver"`
	LogMaxMiB             float64        `json:"logMaxMiB"`
	LogFiles              int            `json:"logFiles"`
	SystemLogLines        int            `json:"systemLogLines"`
	MinStatsMs            int            `json:"minStatsMs"`
	PullPolicy            string         `json:"pullPolicy"`
	PullProgressMs        int            `json:"pullProgressMs"`
	PullStallMs           int            `json:"pullStallMs"` // 0: a config saved before it (its default)
	RegistryAuth          string         `json:"registryAuth"`
	EmulatedArchitectures []string       `json:"emulatedArchitectures"`
	EventRetryMs          int            `json:"eventRetryMs"`
	ExecExitWaitMs        int            `json:"execExitWaitMs"`
	FilesListLimit        int            `json:"filesListLimit"`
	FilesListScanMiB      int            `json:"filesListScanMiB"`
	FilesChunkKiB         int            `json:"filesChunkKiB"`
	FilesMaxWriteMiB      int            `json:"filesMaxWriteMiB"`
	PortForwardTools      []string       `json:"portForwardTools"`
	PortForwardImage      string         `json:"portForwardImage"`
	PortForwardSettleMs   int            `json:"portForwardSettleMs"`
	HealthDefaults        HealthDefaults `json:"healthDefaults"`
}

// HealthDefaults fill probe fields a spec leaves at zero.
type HealthDefaults struct {
	IntervalMs    uint32 `json:"intervalMs"`
	TimeoutMs     uint32 `json:"timeoutMs"`
	Retries       uint32 `json:"retries"`
	StartPeriodMs uint32 `json:"startPeriodMs"`
	FirstMs       uint32 `json:"firstMs"` // the checks while a workload starts (healthFor); 0: a config saved before it
}

// defaultCaps and allowedCaps match c/container: Docker's default set without
// NET_RAW, MKNOD and AUDIT_WRITE, and at most Docker's default set.
var defaultCaps = []string{"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_FOWNER", "CAP_FSETID", "CAP_KILL", "CAP_NET_BIND_SERVICE",
	"CAP_SETFCAP", "CAP_SETGID", "CAP_SETPCAP", "CAP_SETUID", "CAP_SYS_CHROOT"}

var allowedCaps = append(append([]string{}, defaultCaps...), "CAP_NET_RAW", "CAP_MKNOD", "CAP_AUDIT_WRITE")

var instanceSchema = func() []byte {
	caps, _ := json.Marshal(allowedCaps)
	defCaps, _ := json.Marshal(defaultCaps)
	return []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Docker / Podman",
  "description": "Runs workloads on an existing Docker or Podman daemon. Access to its socket is root-equivalent on that host: anyone who can use the socket can start a privileged container. Kild never mounts the socket into a workload.",
  "properties": {
    "endpoint": {"type": "string", "default": "auto", "title": "Daemon endpoint",
      "description": "auto tries unix:///var/run/docker.sock, then rootful Podman unix:///run/podman/podman.sock, then rootless Podman unix://$XDG_RUNTIME_DIR/podman/podman.sock. Also tcp://host:2376 (TLS client certificate required) or ssh://user@host.",
      "x-ui": {"group": "Connection", "order": 1}},
    "apiVersion": {"type": "string", "default": "1.41", "pattern": "^1\\.[0-9]{2}$", "title": "Engine API version",
      "description": "Every call is pinned to this version. 1.41 works with Docker 20.10+ and Podman 4+.", "x-ui": {"group": "Connection", "order": 2, "advanced": true}},
    "tlsCA": {"type": "string", "default": "", "title": "TLS CA (ca.pem)", "x-ui": {"group": "Connection", "order": 3, "widget": "textarea", "advanced": true}},
    "tlsCert": {"type": "string", "default": "", "title": "TLS client certificate (cert.pem)", "x-ui": {"group": "Connection", "order": 4, "widget": "textarea", "advanced": true}},
    "tlsKey": {"type": "string", "writeOnly": true, "x-secret": true, "title": "TLS client key (key.pem)", "x-ui": {"group": "Connection", "order": 5, "widget": "textarea", "advanced": true}},
    "tlsServerName": {"type": "string", "default": "", "title": "TLS server name", "description": "Empty: the endpoint's host.", "x-ui": {"group": "Connection", "order": 6, "advanced": true}},
    "sshCommand": {"type": "string", "default": "ssh", "title": "ssh binary", "x-ui": {"group": "Connection", "order": 7, "advanced": true}},
    "sshArgs": {"type": "array", "items": {"type": "string"}, "default": ["-o", "BatchMode=yes", "-o", "ConnectTimeout=10"], "title": "ssh options", "x-ui": {"group": "Connection", "order": 8, "advanced": true}},
    "sshRemoteCommand": {"type": "string", "default": "docker system dial-stdio", "title": "Remote command",
      "description": "Run on the ssh host to reach its daemon. For Podman: podman system dial-stdio.", "x-ui": {"group": "Connection", "order": 9, "advanced": true}},
    "connectTimeoutMs": {"type": "integer", "default": 10000, "minimum": 100, "maximum": 300000, "title": "Connect timeout", "x-ui": {"group": "Connection", "order": 10, "unit": "ms", "advanced": true}},
    "requestTimeoutMs": {"type": "integer", "default": 60000, "minimum": 1000, "maximum": 3600000, "title": "Request timeout", "description": "For calls that are not streams (create, start, inspect).", "x-ui": {"group": "Connection", "order": 11, "unit": "ms", "advanced": true}},
    "idleConnMs": {"type": "integer", "default": 90000, "minimum": 1000, "maximum": 3600000, "title": "Idle connection lifetime", "x-ui": {"group": "Connection", "order": 12, "unit": "ms", "advanced": true}},
    "namePrefix": {"type": "string", "default": "kild-", "pattern": "^[a-z0-9][a-z0-9_.-]{0,30}$", "title": "Object name prefix",
      "description": "Containers, networks and volumes Kild creates are named with this prefix and carry kild.* labels.", "x-ui": {"group": "Objects", "order": 20, "advanced": true}},
    "networkPerEnvironment": {"type": "boolean", "default": true, "title": "One network per environment",
      "description": "A user-defined bridge per environment; services reach each other by hostname and <hostname>.<aliasDomain>. Kild's isolation holds between environments' networks only.", "x-ui": {"group": "Network", "order": 30}},
    "networkDriver": {"type": "string", "default": "bridge", "title": "Network driver", "x-ui": {"group": "Network", "order": 31, "advanced": true}},
    "aliasDomain": {"type": "string", "default": "internal", "pattern": "^[a-z0-9.-]*$", "title": "Alias domain", "description": "Each service also answers to <hostname>.<this>. Empty: hostname only.", "x-ui": {"group": "Network", "order": 32, "advanced": true}},
    "attachNetworks": {"type": "array", "items": {"type": "string"}, "default": [], "title": "Extra networks",
      "description": "Existing daemon networks every workload also joins, for example the one Kild's router container runs on.", "x-ui": {"group": "Network", "order": 33, "advanced": true}},
    "volumeDriver": {"type": "string", "default": "local", "title": "Volume driver",
      "description": "Named volumes have no size limit unless the daemon's storage supports quotas (XFS with pquota).", "x-ui": {"group": "Volumes", "order": 40, "advanced": true}},
    "singleWriter": {"type": "boolean", "default": true, "title": "One writer per volume", "description": "Refuse to mount a volume another running workload has mounted.", "x-ui": {"group": "Volumes", "order": 41, "advanced": true}},
    "maxMounts": {"type": "integer", "default": 3, "minimum": 1, "maximum": 16, "title": "Volumes per workload", "description": "Keep in step with limits.service.volumes.", "x-ui": {"group": "Volumes", "order": 42}},
    "capabilities": {"type": "array", "items": {"type": "string", "enum": ` + string(caps) + `}, "uniqueItems": true, "default": ` + string(defCaps) + `,
      "title": "Capabilities", "description": "Everything else is dropped. Only Docker's default set can be listed.", "x-ui": {"group": "Security", "order": 50, "advanced": true}},
    "runtime": {"type": "string", "default": "", "title": "OCI runtime", "description": "A runtime registered with the daemon (runc, crun, runsc). Empty: the daemon's default.", "x-ui": {"group": "Security", "order": 51, "advanced": true}},
    "restartPolicy": {"type": "string", "default": "no", "enum": ["no", "unless-stopped"], "title": "Daemon restart policy",
      "description": "no: Kild decides restarts. unless-stopped: the daemon also restarts workloads after a host reboot, before Kild is up.", "x-ui": {"group": "Limits", "order": 60, "advanced": true}},
    "noFile": {"type": "integer", "default": 1048576, "minimum": 1024, "maximum": 1073741816, "title": "Open files limit", "x-ui": {"group": "Limits", "order": 61, "advanced": true}},
    "defaultPids": {"type": "integer", "default": 4096, "minimum": 16, "maximum": 4194304, "title": "Default process limit", "description": "Used when a spec sets none.", "x-ui": {"group": "Limits", "order": 62}},
    "shmSizeMiB": {"type": "integer", "default": 64, "minimum": 1, "maximum": 65536, "title": "/dev/shm size", "x-ui": {"group": "Limits", "order": 63, "unit": "MiB", "advanced": true}},
    "maxFiles": {"type": "integer", "default": 64, "minimum": 0, "maximum": 1024, "title": "File mounts per workload", "x-ui": {"group": "Limits", "order": 64, "advanced": true}},
    "maxFileKiB": {"type": "integer", "default": 1024, "minimum": 1, "maximum": 65536, "title": "Largest file mount", "x-ui": {"group": "Limits", "order": 65, "unit": "KiB", "advanced": true}},
    "stopGraceMs": {"type": "integer", "default": 10000, "minimum": 0, "maximum": 3600000, "title": "Default stop grace period", "x-ui": {"group": "Limits", "order": 66, "unit": "ms"}},
    "logDriver": {"type": "string", "default": "json-file", "title": "Log driver", "description": "Must keep logs readable through the API (json-file, local, journald; Podman: k8s-file, journald).", "x-ui": {"group": "Logs", "order": 70, "advanced": true}},
    "logMaxMiB": {"type": "number", "default": 20, "minimum": 0.1, "maximum": 10240, "title": "Log file size", "x-ui": {"group": "Logs", "order": 71, "unit": "MiB"}},
    "logFiles": {"type": "integer", "default": 5, "minimum": 1, "maximum": 100, "title": "Log files kept", "x-ui": {"group": "Logs", "order": 72}},
    "systemLogLines": {"type": "integer", "default": 200, "minimum": 0, "maximum": 10000, "title": "Backend messages kept per workload", "description": "Pulled, started, stopping…, kept in memory.", "x-ui": {"group": "Logs", "order": 73, "advanced": true}},
    "minStatsMs": {"type": "integer", "default": 500, "minimum": 100, "maximum": 60000, "title": "Fastest stats interval", "x-ui": {"group": "Logs", "order": 74, "unit": "ms", "advanced": true}},
    "pullPolicy": {"type": "string", "default": "missing", "enum": ["missing", "always"], "title": "Pull images", "description": "missing: only when the daemon does not have the image. always: every start asks the registry, except when a sleeping service wakes. Images pinned by digest are never pulled twice.", "x-ui": {"group": "Images", "order": 80}},
    "pullStallMs": {"type": "integer", "default": 120000, "minimum": 1000, "maximum": 3600000, "title": "Stalled pull limit", "description": "A pull that receives nothing for this long is ended and reported as stalled, instead of waiting for a registry that no longer answers.", "x-ui": {"group": "Images", "order": 82, "unit": "ms", "advanced": true}},
    "pullProgressMs": {"type": "integer", "default": 500, "minimum": 50, "maximum": 60000, "title": "Pull progress interval", "description": "How often a pull's per-layer progress is handed to Kild (the deployment's pull card).", "x-ui": {"group": "Images", "order": 81, "unit": "ms", "advanced": true}},
    "registryAuth": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Registry logins",
      "description": "The old place for logins, as a Docker config.json. Settings, Registries is easier: it checks each login, and works for workspaces and projects too. A login there wins over one here. Encrypted at rest. Plain-HTTP registries must be listed in the daemon's own config (daemon.json insecure-registries, or Podman's registries.conf).",
      "x-ui": {"group": "Images", "order": 81, "widget": "textarea"}},
    "emulatedArchitectures": {"type": "array", "items": {"type": "string", "enum": ["amd64", "arm64", "riscv64"]}, "uniqueItems": true, "default": [], "title": "Emulated architectures",
      "description": "Architectures the daemon can run under emulation. Detected by itself on this machine; list them here for remote daemons. Install with: docker run --privileged --rm tonistiigi/binfmt --install arm64,riscv64", "x-ui": {"group": "Images", "order": 82, "advanced": true}},
    "eventRetryMs": {"type": "integer", "default": 1000, "minimum": 50, "maximum": 60000, "title": "Event reconnect delay", "x-ui": {"group": "Connection", "order": 13, "unit": "ms", "advanced": true}},
    "execExitWaitMs": {"type": "integer", "default": 5000, "minimum": 100, "maximum": 60000, "title": "Exec exit-code wait", "description": "How long to wait for the daemon to record an exec's exit code after its output ends.", "x-ui": {"group": "Connection", "order": 14, "unit": "ms", "advanced": true}},
    "filesListLimit": {"type": "integer", "default": 10000, "minimum": 10, "maximum": 1000000, "title": "Files listed per folder", "description": "The file browser shows at most this many entries of one folder (the same cap as c/container).", "x-ui": {"group": "Files", "order": 100, "advanced": true}},
    "filesListScanMiB": {"type": "integer", "default": 256, "minimum": 1, "maximum": 65536, "title": "Folder scan limit", "description": "The archive API sends a folder with its contents; listing stops after this much and is marked truncated.", "x-ui": {"group": "Files", "order": 101, "unit": "MiB", "advanced": true}},
    "filesChunkKiB": {"type": "integer", "default": 64, "minimum": 4, "maximum": 4096, "title": "Read chunk size", "x-ui": {"group": "Files", "order": 102, "unit": "KiB", "advanced": true}},
    "filesMaxWriteMiB": {"type": "integer", "default": 1024, "minimum": 1, "maximum": 1048576, "title": "Largest file written", "description": "Uploads are staged in a temporary file on Kild's host before the archive API takes them.", "x-ui": {"group": "Files", "order": 103, "unit": "MiB", "advanced": true}},
    "portForwardTools": {"type": "array", "items": {"type": "string", "minLength": 1}, "default": ["nc {host} {port}", "busybox nc {host} {port}", "socat - TCP:{host}:{port}"], "title": "Port-forward relays",
      "description": "Commands tried in the workload (no shell) to reach {host}:{port} from inside its network. The first one the image has is used.", "x-ui": {"group": "Port forwarding", "order": 110, "advanced": true}},
    "portForwardImage": {"type": "string", "default": "docker.io/library/busybox:1.37", "title": "Port-forward helper image",
      "description": "For images without a relay: a small container that shares the workload's network, runs as nobody with no capabilities, and is removed with the workload. Empty: no helper; forwarding then needs nc in the image.", "x-ui": {"group": "Port forwarding", "order": 111}},
    "portForwardSettleMs": {"type": "integer", "default": 250, "minimum": 0, "maximum": 10000, "title": "Relay connect wait", "description": "How long a relay may take to fail before the forward counts as connected.", "x-ui": {"group": "Port forwarding", "order": 112, "unit": "ms", "advanced": true}},
    "healthDefaults": {"type": "object", "title": "Health check defaults", "x-ui": {"group": "Health", "order": 90},
      "properties": {
        "intervalMs": {"type": "integer", "default": 10000, "minimum": 100, "maximum": 3600000, "title": "Interval", "x-ui": {"unit": "ms"}},
        "timeoutMs": {"type": "integer", "default": 5000, "minimum": 100, "maximum": 600000, "title": "Timeout", "x-ui": {"unit": "ms"}},
        "retries": {"type": "integer", "default": 3, "minimum": 1, "maximum": 100, "title": "Failures before unhealthy"},
        "startPeriodMs": {"type": "integer", "default": 0, "minimum": 0, "maximum": 3600000, "title": "Start period", "x-ui": {"unit": "ms"}},
        "firstMs": {"type": "integer", "default": 500, "minimum": 10, "maximum": 3600000, "title": "First checks", "description": "How often the daemon checks a service while it starts, so that a quick start is seen at once. Needs Docker 25 or newer; older daemons and Podman wait a whole interval.", "x-ui": {"unit": "ms"}}}}
  }
}`)
}()

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	b := newBackend(env)
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "container", Version: "0.1.0", DisplayName: "Docker / Podman", Icon: "box",
			Description:    "Runs workloads on an existing Docker or Podman daemon over its API socket. Optional; c/container stays the default.",
			Contracts:      map[string][]string{"container": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: false,
			Provides: []string{"exec.tty", "restart-survival", "volume.named", "network.foreign"},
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
		stopping: map[string]bool{}, sysLogs: map[string][]*containerv1.LogEntry{}, pulls: map[string]*containerv1.ImagePull{}}
	b.ctx, b.cancel = context.WithCancel(context.Background())
	return b
}

type watchFilter map[string]bool

type backend struct {
	containerv1connect.UnimplementedContainerServiceHandler
	env *sdk.Env
	cfg sdk.Config[Config]

	ctx    context.Context // ends on Close
	cancel context.CancelFunc

	mu       sync.Mutex
	cl       *client
	engine   engineInfo
	ops      map[string]*op // applies in flight or failed, by handle
	watchers map[chan *containerv1.WatchResponse]watchFilter
	stopping map[string]bool
	sysLogs  map[string][]*containerv1.LogEntry
	pulls    map[string]*containerv1.ImagePull // image pull of each workload's apply, by handle, until it is deleted
	started  bool

	helperMu sync.Mutex // one port-forward helper is made at a time
}

func (b *backend) close() {
	b.cancel() // the daemon keeps every workload running
}

// conn returns the client once configured.
func (b *backend) conn() (*client, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cl == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("c/docker is not configured yet"))
	}
	return b.cl, nil
}

func (b *backend) info() engineInfo {
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.engine // emulation can be turned on while the daemon runs
	e.Emulated = emulated(b.cfg.Get().EmulatedArchitectures, e.Arch, strings.HasPrefix(e.Endpoint, "unix://"))
	return e
}
