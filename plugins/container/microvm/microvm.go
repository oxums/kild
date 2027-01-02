// Package microvm is c/microvm (docs/05-runtime-backends.md "c/microvm",
// D357): every workload in a virtual machine of its own, with its own kernel,
// on Firecracker.
//
// It is c/container's runtime library (containerd 2, the host image service,
// logs, probes, Watch, Recover) with another OCI runtime, as c/gvisor is.
// containerd's runc v2 shim runs a small wrapper that runs this same binary as
// the runtime (runtime.go). `create` starts a monitor per VM (monitor_linux.go,
// session.go), which makes the network (net.go) and the jail (jail_linux.go),
// boots the guest and speaks with its first process, kild-init
// (tools/kild-init), over vsock (wire.go, proto/kild/guest/v1).
//
// What a VM is made of: a read-only ext4 of the image, shared by all VMs that
// run it (rootfs.go), an empty disk for what the workload writes, and one disk
// file per volume (v/image). The host never mounts a filesystem that a guest
// wrote to, and never runs a program on one.
//
// Who is trusted with what is in docs/35-microvm-security.md, with the
// test of each point.
package microvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/telemetry/cgroup"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	guestv1 "github.com/lu2000luk/kild/gen/kild/guest/v1"
	"github.com/lu2000luk/kild/plugins/container/container"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/plugins/volume/cow"
	"github.com/lu2000luk/kild/plugins/volume/image"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
)

const ID = "c/microvm"

// guide is the user's page about this component.
const guide = "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/microvms.mdx"

// settingsAt is where a user finds this component's settings: by the name it
// gets when it is added, not by its ID.
const settingsAt = "Settings → Components → microvm"

func init() { sdk.Register(ID, New) }

// Config is c/microvm's own part of the instance config; the rest is
// c/container's (container.Config), read from the same object. The defaults
// are the schema's.
type Config struct {
	OverheadMemoryMiB int     `json:"overheadMemoryMiB"`
	HostMemoryMiB     int     `json:"hostMemoryMiB"`
	DefaultMemoryMiB  int     `json:"defaultMemoryMiB"`
	MaxVCPUs          int     `json:"maxVcpus"`
	CPUTemplate       string  `json:"cpuTemplate"`
	Balloon           bool    `json:"balloon"`
	MaxMapCount       int     `json:"maxMapCount"`
	WritableDiskGiB   float64 `json:"writableDiskGiB"`
	MaxImageGiB       float64 `json:"maxImageGiB"`
	MaxImageFiles     int64   `json:"maxImageFiles"`
	ImageKeepHours    float64 `json:"imageKeepHours"`
	SweepMinutes      float64 `json:"sweepMinutes"`
	BootTimeoutMs     int     `json:"bootTimeoutMs"`
	PrepareTimeoutMs  int     `json:"prepareTimeoutMs"`
	GuestTimeoutMs    int     `json:"guestTimeoutMs"`
	GuestPingMs       int     `json:"guestPingMs"`
	RequestTimeoutMs  int     `json:"requestTimeoutMs"`
	StatsTimeoutMs    int     `json:"statsTimeoutMs"`
	UnmountTimeoutMs  int     `json:"unmountTimeoutMs"`
	SaveTimeoutMs     int     `json:"saveTimeoutMs"`
	WarmupTimeoutMs   int     `json:"warmupTimeoutMs"`
	HookTimeoutMs     int     `json:"hookTimeoutMs"`
	GraceMs           int     `json:"graceMs"`
	ClockSyncMs       int     `json:"clockSyncMs"`
	VolumePollMs      int     `json:"volumePollMs"`
	ConsoleKiB        int     `json:"consoleKiB"`
	ConsoleKiBSec     int     `json:"consoleKiBPerSecond"`
	CrashLines        int     `json:"crashLines"`
	ConsoleDir        string  `json:"consoleDir"`
	ConsoleFileMiB    int     `json:"consoleFileMiB"`
	ConsoleFiles      int     `json:"consoleFiles"`
	ConsoleVerbose    bool    `json:"consoleVerbose"`
	JailMiB           int     `json:"jailMiB"`
	HostPids          int     `json:"hostPids"`
	HostFiles         int     `json:"hostFiles"`
	MkfsPath          string  `json:"mkfsPath"`
	MkfsTimeoutMs     int     `json:"mkfsTimeoutMs"`
	Kernel            string  `json:"kernel"`
	Init              string  `json:"init"`
	BootCheck         bool    `json:"bootCheck"`
}

// props are added to c/container's schema.
const props = `{
  "overheadMemoryMiB": {"type": "integer", "default": 48, "minimum": 24, "maximum": 4096, "title": "Extra memory per VM",
    "description": "Added to a service's memory for the VM's own kernel, so that the service gets all of the memory it is set to. The kernel also needs about 1.8% of the service's memory to manage it, which Kild adds by itself.", "x-ui": {"group": "VMs", "order": 1, "unit": "MiB"}},
  "defaultMemoryMiB": {"type": "integer", "default": 512, "minimum": 32, "maximum": 1048576, "title": "Memory without a limit",
    "description": "A VM has a fixed amount of memory. A service without a memory limit gets this much.", "x-ui": {"group": "VMs", "order": 2, "unit": "MiB"}},
  "writableDiskGiB": {"type": "number", "default": 10, "minimum": 0.1, "maximum": 65536, "title": "Writable disk",
    "description": "How much a service can write outside its volumes. It takes space only as it is filled, and is empty again after every start.", "x-ui": {"group": "VMs", "order": 3, "unit": "GiB"}},
  "maxVcpus": {"type": "integer", "default": 32, "minimum": 1, "maximum": 32, "title": "Most processors per VM",
    "description": "A VM gets as many processors as its CPU limit, rounded up to one or an even number. A service without a limit gets this machine's, up to this many. Firecracker's most is 32.", "x-ui": {"group": "VMs", "order": 4, "advanced": true}},
  "cpuTemplate": {"type": "string", "default": "", "enum": ["", "T2", "T2S", "T2CL", "T2A", "C3", "V1N1"], "title": "CPU template",
    "description": "Hides what differs between processors, so that VMs see the same one on different machines. Which one fits is in Firecracker's docs/cpu_templates. Empty: the VM sees this machine's processor.", "x-ui": {"group": "VMs", "order": 5, "advanced": true}},
  "balloon": {"type": "boolean", "default": true, "title": "Give free memory back",
    "description": "Memory a VM has freed goes back to this machine. Off: a VM keeps what it once used.", "x-ui": {"group": "VMs", "order": 6, "advanced": true}},
  "maxMapCount": {"type": "integer", "default": 1048576, "minimum": 65530, "maximum": 2147483647, "title": "Memory areas per process",
    "description": "The VM kernel's vm.max_map_count. OpenSearch does not start with less than 262144, and Elasticsearch recommends 1048576. It takes no memory until a program uses it. The smallest value is the kernel's own default.", "x-ui": {"group": "VMs", "order": 7, "advanced": true}},
  "maxImageGiB": {"type": "number", "default": 32, "minimum": 0.1, "maximum": 4096, "title": "Largest image",
    "description": "An image that unpacks to more than this is refused.", "x-ui": {"group": "Images", "order": 60.5, "unit": "GiB"}},
  "maxImageFiles": {"type": "integer", "default": 2000000, "minimum": 1000, "maximum": 1000000000, "title": "Most files of an image",
    "description": "An image with more files and folders than this is refused.", "x-ui": {"group": "Images", "order": 60.55, "advanced": true}},
  "imageKeepHours": {"type": "number", "default": 168, "minimum": 0, "maximum": 87600, "title": "Keep unused image disks for",
    "description": "Each image is written once as a disk that its VMs share. One that no VM uses is deleted after this long, and made again when it is needed.", "x-ui": {"group": "Images", "order": 60.6, "unit": "h", "advanced": true}},
  "sweepMinutes": {"type": "number", "default": 60, "minimum": 1, "maximum": 10080, "title": "Look for unused files every",
    "description": "How often Kild deletes unused image disks and old console files. It also does so whenever a VM is removed.", "x-ui": {"group": "Images", "order": 60.7, "unit": "min", "advanced": true}},
  "bootTimeoutMs": {"type": "integer", "default": 10000, "minimum": 500, "maximum": 600000, "title": "Boot timeout",
    "description": "How long a VM may take until its kernel answers. It usually takes well under a second.", "x-ui": {"group": "Timeouts", "order": 71, "unit": "ms"}},
  "prepareTimeoutMs": {"type": "integer", "default": 900000, "minimum": 1000, "maximum": 86400000, "title": "Preparation timeout",
    "description": "How long a VM may take after that until its service can start. It mounts its volumes, and fills a new one with the image's files.", "x-ui": {"group": "Timeouts", "order": 71.5, "unit": "ms", "advanced": true}},
  "guestTimeoutMs": {"type": "integer", "default": 30000, "minimum": 2000, "maximum": 3600000, "title": "Silence before a VM counts as dead",
    "description": "A VM whose kernel answers nothing for this long is switched off, and its service starts again.", "x-ui": {"group": "Timeouts", "order": 72, "unit": "ms"}},
  "guestPingMs": {"type": "integer", "default": 5000, "minimum": 200, "maximum": 600000, "title": "How often a VM is asked", "x-ui": {"group": "Timeouts", "order": 73, "unit": "ms", "advanced": true}},
  "requestTimeoutMs": {"type": "integer", "default": 10000, "minimum": 100, "maximum": 600000, "title": "Request timeout",
    "description": "How long opening a terminal, a file or a connection in a VM may take, and each piece of a file.", "x-ui": {"group": "Timeouts", "order": 74, "unit": "ms", "advanced": true}},
  "statsTimeoutMs": {"type": "integer", "default": 2000, "minimum": 50, "maximum": 60000, "title": "Metrics timeout", "description": "How long a VM may take to answer how much it uses.", "x-ui": {"group": "Timeouts", "order": 75, "unit": "ms", "advanced": true}},
  "unmountTimeoutMs": {"type": "integer", "default": 10000, "minimum": 500, "maximum": 600000, "title": "Shutdown timeout",
    "description": "After a service ended: how long its VM may take to write everything to its volumes.", "x-ui": {"group": "Timeouts", "order": 76, "unit": "ms"}},
  "saveTimeoutMs": {"type": "integer", "default": 600000, "minimum": 1000, "maximum": 86400000, "title": "Snapshot timeout",
    "description": "How long saving a VM may take. All of its memory is written: about a second per GiB on a fast disk.", "x-ui": {"group": "Timeouts", "order": 76.1, "unit": "ms"}},
  "warmupTimeoutMs": {"type": "integer", "default": 600000, "minimum": 1000, "maximum": 86400000, "title": "Warm-up timeout",
    "description": "How long the command may take that is run once before a ready VM is saved, when whoever asks for it sets no limit.", "x-ui": {"group": "Timeouts", "order": 76.2, "unit": "ms", "advanced": true}},
  "hookTimeoutMs": {"type": "integer", "default": 30000, "minimum": 100, "maximum": 3600000, "title": "Resume hook timeout",
    "description": "How long the command may take that is run after each resume, when whoever asks for it sets no limit. Nothing reaches the workload before it has ended.", "x-ui": {"group": "Timeouts", "order": 76.3, "unit": "ms", "advanced": true}},
  "graceMs": {"type": "integer", "default": 5000, "minimum": 500, "maximum": 600000, "title": "Time for small steps",
    "description": "How long a step may take that is usually done in a moment, such as a change to a running VM or the end of one that is switched off. Raise it on a machine that is very slow.", "x-ui": {"group": "Timeouts", "order": 76.5, "unit": "ms", "advanced": true}},
  "clockSyncMs": {"type": "integer", "default": 60000, "minimum": 1000, "maximum": 86400000, "title": "Clock interval", "description": "How often a VM's clock is set to this machine's.", "x-ui": {"group": "Timeouts", "order": 77, "unit": "ms", "advanced": true}},
  "volumePollMs": {"type": "integer", "default": 5000, "minimum": 200, "maximum": 3600000, "title": "Volume size interval", "description": "How often a VM's volumes are looked at for a new size.", "x-ui": {"group": "Timeouts", "order": 78, "unit": "ms", "advanced": true}},
  "consoleKiB": {"type": "integer", "default": 64, "minimum": 4, "maximum": 4096, "title": "Console kept", "description": "How much of what a VM's kernel writes is kept, to say why it ended.", "x-ui": {"group": "Diagnostics", "order": 90, "unit": "KiB", "advanced": true}},
  "crashLines": {"type": "integer", "default": 20, "minimum": 0, "maximum": 1000, "title": "Console lines after a crash", "description": "How many of the kernel's last lines go into the service's log when its VM crashed.", "x-ui": {"group": "Diagnostics", "order": 91, "advanced": true}},
  "consoleKiBPerSecond": {"type": "integer", "default": 64, "minimum": 1, "maximum": 65536, "title": "Console speed", "description": "What a VM's kernel writes faster than this is dropped, so it cannot keep this machine busy with it.", "x-ui": {"group": "Diagnostics", "order": 92, "unit": "KiB/s", "advanced": true}},
  "consoleDir": {"type": "string", "default": "", "title": "Keep consoles in", "description": "To find out why VMs do not start: a directory on this machine where each VM's console and Firecracker's log are written to a file of their own, from its last start on. After a VM is gone its file stays for a while (Console files kept). Empty: only the last part is kept, in memory.", "x-ui": {"group": "Diagnostics", "order": 92.1, "advanced": true}},
  "consoleFileMiB": {"type": "integer", "default": 4, "minimum": 1, "maximum": 1024, "title": "Largest console file", "description": "What a VM writes to its console after this much is not in its file.", "x-ui": {"group": "Diagnostics", "order": 92.2, "unit": "MiB", "advanced": true}},
  "consoleFiles": {"type": "integer", "default": 50, "minimum": 1, "maximum": 100000, "title": "Console files kept", "description": "How many files of VMs that are gone are kept. The oldest are deleted first. A running VM's file always stays.", "x-ui": {"group": "Diagnostics", "order": 92.25, "advanced": true}},
  "consoleVerbose": {"type": "boolean", "default": false, "title": "Everything on the console", "description": "VMs' kernels and Firecracker write all they have to say to the console, not only errors. Starts take longer.", "x-ui": {"group": "Diagnostics", "order": 92.3, "advanced": true}},
  "bootCheck": {"type": "boolean", "default": true, "title": "Start a test VM", "description": "When the component starts, it starts an empty VM the way every service gets one, and deletes it. The Doctor shows the result.", "x-ui": {"group": "Diagnostics", "order": 93}},
  "hostMemoryMiB": {"type": "integer", "default": 128, "minimum": 32, "maximum": 4096, "title": "Host memory per VM",
    "description": "The most that Firecracker and its monitor may use on top of the VM's own memory. They usually need about 40 MiB. Kild adds 0.4% of the VM's memory by itself, for the tables that describe it. The machine's page cache for the VM's disks counts here too, and gives way.", "x-ui": {"group": "Host", "order": 80, "unit": "MiB", "advanced": true}},
  "hostPids": {"type": "integer", "default": 128, "minimum": 48, "maximum": 4096, "title": "Host threads per VM", "description": "The most threads Firecracker and its monitor may have. A service's own processes are inside the VM and do not count.", "x-ui": {"group": "Host", "order": 81, "advanced": true}},
  "hostFiles": {"type": "integer", "default": 2048, "minimum": 256, "maximum": 1048576, "title": "Open files of Firecracker", "x-ui": {"group": "Host", "order": 82, "advanced": true}},
  "jailMiB": {"type": "integer", "default": 16, "minimum": 8, "maximum": 1024, "title": "Size of the jail", "description": "Each Firecracker sees only a small filesystem of its own, in memory, with a copy of its program.", "x-ui": {"group": "Host", "order": 83, "unit": "MiB", "advanced": true}},
  "mkfsPath": {"type": "string", "default": "mkfs.ext4", "minLength": 1, "title": "mkfs.ext4", "description": "The program that makes a VM's writable disk: a name on PATH or a full path.", "x-ui": {"group": "Host", "order": 84, "advanced": true}},
  "mkfsTimeoutMs": {"type": "integer", "default": 60000, "minimum": 1000, "maximum": 3600000, "title": "mkfs.ext4 timeout", "x-ui": {"group": "Host", "order": 85, "unit": "ms", "advanced": true}},
  "kernel": {"type": "string", "default": "", "title": "Guest kernel", "description": "Path of a kernel to start VMs with instead of the one Kild brings (vmlinux on x86_64, Image on arm64). What it needs is in tools/guest-kernel.", "x-ui": {"group": "Host", "order": 86, "advanced": true}},
  "init": {"type": "string", "default": "", "title": "kild-init", "description": "Path of a kild-init to use instead of the one Kild brings. It has to be of this release.", "x-ui": {"group": "Host", "order": 87, "advanced": true}}
}`

// maxVolumes is how many disks a VM can have besides the image's and its own:
// an x86_64 one has 19 interrupts for devices, and the rest of them takes 8.
const maxVolumes = 11

// dropped are c/container settings that mean nothing here: the runtime is not
// a choice, no other architecture is emulated, users are the VM's own, no
// snapshot of an image is made, and no VM gets a GPU.
var dropped = []string{"runtime", "allowedRuntimes", "emulation", "emulatedArchitectures", "binfmtDir", "userNamespaces", "idBase", "idRanges", "apparmorProfile", "snapshotter", "filesListLimit", "prepareProgressMs",
	"gpu", "gpuExclude", "gpuCdiDirs", "gpuMinToolkit", "gpuTestImage", "gpuTimeoutMs", "gpuRefreshMs", "gpuMetricsMs"}

// instanceSchema is c/container's with this component's settings. defaults is
// the same as a config, under what the instance sets.
var instanceSchema, defaults = func() ([]byte, []byte) {
	var sc map[string]any
	if err := json.Unmarshal(container.InstanceSchema(), &sc); err != nil {
		panic(err)
	}
	sc["title"] = "microVMs (containerd + Firecracker)"
	all := sc["properties"].(map[string]any)
	for _, k := range dropped {
		delete(all, k)
	}
	set := func(k, field string, v any) { all[k].(map[string]any)[field] = v }
	set("namespace", "default", "kild-microvm")
	set("volumeRoot", "default", "/var/lib/kild-agent/block-volumes")
	set("volumeRoot", "title", "v/image volume directory")
	set("volumeRoot", "description", "Where v/image keeps volumes; mounts are resolved here and nowhere else.")
	set("volumeRoots", "default", []string{})
	set("volumeRoots", "description", "Directories of more v/image instances, searched after the first one. Mounts are resolved under these and nowhere else.")
	set("maxMounts", "maximum", maxVolumes)
	set("capabilities", "description", "What root may do inside the VM. Only Docker's default set can be listed.")
	set("defaultPids", "description", "Used when a service sets none. It counts inside the VM.")
	var own, def map[string]any
	if err := json.Unmarshal([]byte(props), &own); err != nil {
		panic(err)
	}
	def = map[string]any{}
	for k, v := range own {
		all[k] = v
		def[k] = v.(map[string]any)["default"]
	}
	schema, err := json.Marshal(sc)
	if err != nil {
		panic(err)
	}
	d, err := json.Marshal(def)
	if err != nil {
		panic(err)
	}
	return schema, d
}()

func readConfig(raw json.RawMessage) (Config, error) {
	var c Config
	if err := json.Unmarshal(defaults, &c); err != nil {
		return c, err
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &c); err != nil {
			return c, fmt.Errorf("decode config: %w", err)
		}
	}
	return c, nil
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	m := &vms{log: env.Logger, instance: env.InstanceID, host: thisHost(), closed: make(chan struct{})}
	p, err := container.NewFlavor(container.Flavor{
		Info: sdk.Info{
			ID: ID, Kind: "container", Version: "0.1.0", DisplayName: "microVMs", Icon: "cpu",
			Description:    "Runs each service in a virtual machine of its own, with its own kernel, on Firecracker. The strongest isolation. Needs a Linux machine with KVM. Starts in about a second and uses some more memory than a container. Volumes come from v/image.",
			DocsURL:        guide,
			Contracts:      map[string][]string{"container": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: false,
			Provides:     []string{"netns", "exec.tty", "restart-survival", image.Provides},
			Requirements: append([]require.Requirement{hostreq.KVM, hostreq.Containerd}, tools...),
		},
		Runtime:      m.runtime,
		Capabilities: m.capabilities,
		Checkpoints:  true,
		Validate:     validate,
		Fingerprint: func(_ context.Context, attrs map[string]string) {
			if t := m.tested.Load(); t != nil {
				if b, err := json.Marshal(t); err == nil {
					attrs[selfTestAttr] = string(b)
				}
			}
		},
		StartFailed: func(_ string, _ time.Time, err error) ([]string, error) { return nil, plain(err) },
		VM:          m,
		NoPause:     "a machine that stands still does not answer its network, so callers lose it. A sleeping one is stopped",
	})(env)
	if err != nil {
		return nil, err
	}
	closeAll := p.Close
	p.Close = func() {
		m.closeOnce.Do(func() { close(m.closed) })
		if closeAll != nil {
			closeAll()
		}
	}
	return p, nil
}

// vms is container.VM.
type vms struct {
	log      *slog.Logger
	instance string
	host     host
	s        atomic.Pointer[settings] // nil: not configured yet
	tested   atomic.Pointer[selfTest]

	closed    chan struct{} // ends what runs beside the requests
	closeOnce sync.Once
	sweeping  sync.Once
}

// settings is what one Configure settled.
type settings struct {
	c            Config
	cc           container.Config
	instance     string
	stateDir     string
	cgroupParent string
	wrapper      string // the OCI runtime
	images       *rootfs

	fetch  chan struct{} // held by the one who gets a and initrd (assets.go)
	a      assets
	initrd string

	warm              atomic.Bool // warmPool has answered once
	keysOnce          sync.Once   // snapshot.go
	hostKey, guestKey string
	tend              tending
}

func (s *settings) vmDir() string { return filepath.Join(s.stateDir, "vms") }
func (s *settings) config(handle string) string {
	return filepath.Join(s.vmDir(), handle+".json")
}
func (s *settings) disk(handle string) string { return filepath.Join(s.vmDir(), handle+".disk") }

// run is a VM's directory, where the shim tells the runtime to keep its state.
func (s *settings) run(handle string) runDir {
	return runDir(filepath.Join("/run/containerd/runc", s.cc.Namespace, handle))
}

// runtime is container.Flavor.Runtime: it checks the machine, gets what VMs
// are made of and writes the wrapper the shim executes.
func (m *vms) runtime(ctx context.Context, cc container.Config, raw json.RawMessage, stateDir string) (string, error) {
	c, err := readConfig(raw)
	if err != nil {
		return "", err
	}
	if err := m.host.check(); err != nil {
		return "", err
	}
	if c.GuestTimeoutMs < 2*c.GuestPingMs {
		return "", fmt.Errorf("a VM would count as dead after %d ms but is asked only every %d ms. Set guestTimeoutMs to at least twice guestPingMs", c.GuestTimeoutMs, c.GuestPingMs)
	}
	if c.ConsoleDir != "" && !filepath.IsAbs(c.ConsoleDir) {
		return "", fmt.Errorf("consoleDir is %q, which means another directory to every process. Set the full path, such as /var/log/kild-vms, or leave it empty", c.ConsoleDir)
	}
	if stateDir == "" {
		return "", errors.New("c/microvm needs a state directory for its VMs' disks; the host gave none")
	}
	s := &settings{c: c, cc: cc, instance: m.instance, stateDir: stateDir, cgroupParent: cc.CgroupParent, wrapper: filepath.Join(stateDir, "bin", "microvm-kild"),
		images: &rootfs{dir: filepath.Join(stateDir, "images"), free: cow.StatfsFree}, fetch: make(chan struct{}, 1), tend: tending{busy: map[string]bool{}, bad: map[string]string{}}}
	for _, d := range []string{s.vmDir(), s.images.dir, filepath.Dir(s.wrapper)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return "", fmt.Errorf("make the component's directory: %w", err)
		}
	}
	if err := writeWrapper(s.wrapper); err != nil {
		return "", err
	}
	if err := m.getAssets(ctx, s); err != nil {
		return "", err
	}
	s.sweep(true, s.keep())
	m.s.Store(s)
	m.sweeping.Do(func() { go m.sweepLater() })
	m.tested.Store(&selfTest{Status: "skip", Value: "not tested", Detail: "The test VM is off (bootCheck), or has not ended yet."})
	if c.BootCheck {
		go m.test(s)
	}
	return s.wrapper, nil
}

// test starts a VM of nothing and tells the log and the Doctor how that went.
func (m *vms) test(s *settings) {
	took := ""
	err := s.ready(context.Background(), nil) // a download takes as long as it takes
	ctx, cancel := context.WithTimeout(context.Background(), ms(2*s.c.BootTimeoutMs+s.c.UnmountTimeoutMs+s.c.MkfsTimeoutMs))
	defer cancel()
	if err == nil {
		err = probeNet(ctx)
	}
	if err == nil {
		took, err = s.testVM(ctx)
	}
	t := m.host.verdict(took, err)
	m.tested.Store(&t)
	if t.Status == "ok" {
		m.log.Info("the test VM started", "took", took, "firecracker", filepath.Base(s.a.firecracker))
		return
	}
	m.log.Warn("microVMs: "+t.Value, "why", t.Detail, "fix", t.Fix)
}

// sweepLater looks for unused files from time to time. Removing a VM does it as
// well, but an image's disk is kept for days after its last VM.
func (m *vms) sweepLater() {
	last := time.Now()
	t := time.NewTicker(time.Minute) // a changed setting counts from the next minute on
	defer t.Stop()
	for {
		select {
		case <-m.closed:
			return
		case <-t.C:
			if s := m.s.Load(); s != nil && time.Since(last) >= time.Duration(s.c.SweepMinutes*float64(time.Minute)) {
				s.sweep(false, s.keep())
				last = time.Now()
			}
		}
	}
}

func writeWrapper(p string) error {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return fmt.Errorf("find this binary, which is also the microVM runtime: %w", err)
	}
	quoted := "'" + strings.ReplaceAll(exe, "'", `'\''`) + "'"
	script := "#!/bin/sh\n# Written by Kild's c/microvm (D357). containerd's runc v2 shim runs this as its OCI runtime.\n# Rewritten on every start of the component.\nexec " + quoted + " " + RuntimeArg + " \"$@\"\n"
	tmp := p + ".tmp"
	if err := errors.Join(os.WriteFile(tmp, []byte(script), 0o700), os.Chmod(tmp, 0o700)); err != nil { //nolint:gosec // an executable the shim runs as root
		return err
	}
	return os.Rename(tmp, p)
}

// justPicked is how long an image's disk is safe from sweep in any case: its
// VM's description, which says that it is used, is written once the writable disk is made.
func (s *settings) justPicked() time.Duration { return ms(s.c.MkfsTimeoutMs) + time.Minute }

// keep is how long an unused image's disk stays.
func (s *settings) keep() time.Duration {
	return max(time.Duration(s.c.ImageKeepHours*float64(time.Hour)), s.justPicked())
}

// sweep deletes the disks of images that no VM uses and none used for keep, and
// the oldest console files. At the start also what an earlier process left half
// made. It returns the bytes that image disks took.
func (s *settings) sweep(start bool, keep time.Duration) uint64 {
	used, consoles := map[string]bool{}, map[string]bool{}
	es, _ := os.ReadDir(s.vmDir())
	for _, e := range es {
		p := filepath.Join(s.vmDir(), e.Name())
		if strings.HasSuffix(p, ".tmp") && start {
			_ = os.Remove(p)
			continue
		}
		var v vmFile
		if strings.HasSuffix(p, ".json") && readJSON(p, &v) == nil {
			used[v.Root], consoles[v.ConsoleFile] = true, true
		}
	}
	freed := s.images.sweep(used, keep, start)
	if s.c.ConsoleDir != "" {
		sweepConsoles(s.c.ConsoleDir, consoles, s.c.ConsoleFiles)
	}
	if start {
		old, _ := filepath.Glob(filepath.Join(s.stateDir, "test-*"))
		for _, p := range old {
			_ = os.RemoveAll(p)
		}
	}
	return freed
}

// consoleEnd is what the name of a console file ends in. The folder is the
// user's: nothing else in it is touched.
const consoleEnd = ".vm-console.log"

// sweepConsoles deletes the oldest console files of VMs that are gone, all but
// most: every deployment, job and sandbox is a VM with a file of its own.
func sweepConsoles(dir string, inUse map[string]bool, most int) {
	type file struct {
		path string
		at   time.Time
	}
	var old []file
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		p := filepath.Join(dir, e.Name())
		if !strings.HasSuffix(e.Name(), consoleEnd) || inUse[p] {
			continue
		}
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() {
			old = append(old, file{p, fi.ModTime()})
		}
	}
	slices.SortFunc(old, func(a, b file) int { return b.at.Compare(a.at) })
	for _, f := range old[min(len(old), max(0, most)):] {
		_ = os.Remove(f.path)
	}
}

func (m *vms) settings() (*settings, error) {
	if s := m.s.Load(); s != nil {
		return s, nil
	}
	return nil, errors.New("c/microvm is not configured yet")
}

// memory is what a VM gets for a service of limitMiB, and what its host side may
// use on top. Both grow with the VM.
//
// The guest: 64 bytes describe each page of 4 KiB (struct page), which is 1/64,
// and the kernel sizes some tables by the memory it finds. Together that is
// under 1/56. The host: each page has an entry of 8 bytes in the processor's
// second-level page table and one in Firecracker's own, which is 1/256, and
// both count in the VM's cgroup.
func (c Config) memory(limitMiB int) (guest, host int) {
	guest = limitMiB + c.OverheadMemoryMiB + limitMiB/56
	return guest, c.HostMemoryMiB + (guest+255)/256
}

// vmFile is a VM with everything the settings decide, for a service of limitMiB.
func (s *settings) vmFile(handle string, millis uint32, limitMiB int) *vmFile {
	c := s.c
	memoryMiB, hostMiB := c.memory(limitMiB)
	n := vcpus(millis, runtime.NumCPU(), c.MaxVCPUs)
	console := ""
	if c.ConsoleDir != "" {
		console = filepath.Join(c.ConsoleDir, handle+consoleEnd)
	}
	return &vmFile{
		Handle: handle, Firecracker: s.a.firecracker, Jailer: s.a.jailer, Kernel: s.a.kernel, Initrd: s.initrd, UID: vmUser(handle),
		VCPUs: n, MemoryMiB: memoryMiB, HostMiB: hostMiB, CPUMillis: millis, HostPids: c.HostPids + n,
		Balloon: c.Balloon, MaxMapCount: c.MaxMapCount, CPUTemplate: c.CPUTemplate, MaxOpen: c.HostFiles, ConsoleKiB: c.ConsoleKiB, JailMiB: c.JailMiB, CrashLines: c.CrashLines,
		BootMs: c.BootTimeoutMs, PrepareMs: c.PrepareTimeoutMs, StopMs: c.UnmountTimeoutMs, GraceMs: c.GraceMs, PingMs: c.GuestPingMs, SilenceMs: c.GuestTimeoutMs, ClockMs: c.ClockSyncMs, GrowMs: c.VolumePollMs,
		SerialBps: c.ConsoleKiBSec << 10, ConsoleFile: console, ConsoleFileMiB: c.ConsoleFileMiB, Verbose: c.ConsoleVerbose,
	}
}

func mib(bytes uint64) int { return int((bytes + 1<<20 - 1) >> 20) } //nolint:gosec // a memory size

// memory is what a workload gets.
func (s *settings) memory(spec *containerv1.WorkloadSpec) uint64 {
	if limit := spec.GetResources().GetMemoryBytes(); limit > 0 {
		return limit
	}
	return uint64(max(1, s.c.DefaultMemoryMiB)) << 20 //nolint:gosec // bounded by the schema
}

// Create makes the VM's disks and its description.
func (m *vms) Create(ctx context.Context, in container.VMInput) (map[string]string, *containerv1.StartInfo, error) {
	s, err := m.settings()
	if err != nil {
		return nil, nil, err
	}
	r, limit := in.Spec.GetResources(), s.memory(in.Spec)
	if r.GetMemoryBytes() == 0 {
		in.Log(fmt.Sprintf("this service has no memory limit, and a VM has a fixed amount of memory: it gets %s (defaultMemoryMiB in the c/microvm settings). Set a limit on the service for more", sizeText(limit)))
	}
	if err := s.ready(ctx, in.Fetch); err != nil {
		return nil, nil, err
	}
	v := s.vmFile(in.Handle, r.GetCpuMillis(), mib(limit))
	v.Netns, v.Cgroup, v.IOWeight, v.OOMScore = in.Spec.GetNetwork().GetNetnsPath(), in.Cgroup, r.GetIoWeight(), in.OOMScore
	if l := r.GetMemoryLowBytes(); l > 0 {
		v.MemoryLow = l + uint64(max(0, v.MemoryMiB-mib(limit)+v.HostMiB))<<20 //nolint:gosec // bounded by the schema
	}
	v.Disk, v.SnapDir, v.SaveMs = s.disk(in.Handle), s.snaps(in.Handle), s.c.SaveTimeoutMs
	use := in.Spec.GetSnapshot()
	v.Hold, v.Warmup, v.WarmupMs = use.GetHold(), use.GetWarmup(), int(use.GetWarmupTimeoutMs())
	if v.WarmupMs == 0 {
		v.WarmupMs = s.c.WarmupTimeoutMs
	}
	if err := s.describe(v, in); err != nil {
		return nil, nil, err
	}
	// The VM's user passes through it to the files that are made for it there (jail_linux.go).
	if err := errors.Join(os.RemoveAll(v.SnapDir), os.Mkdir(v.SnapDir, 0o711), os.Chmod(v.SnapDir, 0o711)); err != nil { //nolint:gosec // in a private directory
		return nil, nil, fmt.Errorf("make the VM's directory: %w", err)
	}
	start := &containerv1.StartInfo{Source: containerv1.StartSource_START_SOURCE_COLD}
	from := in.Saved
	if from != "" {
		if err := s.from(ctx, v, in, from); err != nil {
			if !use.GetOrCold() || ctx.Err() != nil {
				return nil, nil, fmt.Errorf("start from the snapshot %s: %w", filepath.Base(from), err)
			}
			from, start.Note = "", err.Error()
			in.Log("this start is not from the snapshot " + filepath.Base(in.Saved) + ": " + start.Note)
		}
	}
	if v.Load != nil {
		start.Source = containerv1.StartSource_START_SOURCE_SNAPSHOT
	}
	if from == "" {
		if v.Root, err = s.imageDisk(ctx, in); err != nil {
			return nil, nil, err
		}
		if err := s.makeDisk(ctx, v.Disk, int64(s.c.WritableDiskGiB*(1<<30))); err != nil {
			return nil, nil, err
		}
	}
	if err := writeJSON(s.config(in.Handle), v); err != nil {
		return nil, nil, fmt.Errorf("write the VM's settings: %w", err)
	}
	return map[string]string{annConfig: s.config(in.Handle)}, start, nil
}

// describe writes down what the guest is told, and which volumes it gets.
func (s *settings) describe(v *vmFile, in container.VMInput) error {
	r, p := in.Spec.GetResources(), in.Spec.GetProcess()
	pids := r.GetPids()
	if pids == 0 {
		pids = s.cc.DefaultPids
	}
	v.Hook, v.HookMs = in.Spec.GetSnapshot().GetResumeHook(), int(in.Spec.GetSnapshot().GetResumeHookTimeoutMs())
	if v.HookMs == 0 {
		v.HookMs = s.c.HookTimeoutMs
	}
	v.Volumes, v.Files = nil, nil
	g := &guestv1.Configure{
		Hostname: in.Hostname, Args: in.Args, Env: in.Env, Cwd: in.Cwd, User: in.User, Tty: p.GetTty(), Capabilities: in.Caps,
		NoFile: s.cc.NoFile, ShmBytes: uint64(s.cc.ShmSizeMiB) << 20, Network: &guestv1.Network{Hosts: in.Hosts, ResolvConf: in.ResolvConf},
		Limit: &guestv1.Limit{MemoryBytes: s.memory(in.Spec), MemoryHighBytes: r.GetMemoryHighBytes(), Pids: pids, OomGroup: r.GetMemoryOomGroup()},
	}
	if n := in.Spec.GetNested(); n != nil {
		g.Nested, g.Scratch = true, n.Scratch
	}
	for _, vol := range in.Volumes {
		mt := vol.Mount
		name := mt.Name
		if name == "" {
			name = mt.VolumeId
		}
		v.Volumes = append(v.Volumes, vmDisk{Path: vol.Disk, ReadOnly: mt.ReadOnly, Name: name})
		g.Volumes = append(g.Volumes, &guestv1.Volume{Path: path.Clean(mt.Path), ReadOnly: mt.ReadOnly, Name: name, Init: vol.Init, NoCopy: mt.NoCopy, Owner: mt.Owner,
			CopyMaxBytes: uint64(max(0, s.cc.CopyUpMaxMiB)) << 20}) //nolint:gosec // bounded by the schema
	}
	for _, f := range in.Spec.Files {
		g.Files = append(g.Files, &guestv1.File{Path: path.Clean(f.Path), Mode: f.Mode, Uid: f.Uid, Gid: f.Gid})
		v.Files = append(v.Files, f.Content)
	}
	var err error
	if v.Configure, err = proto.Marshal(g); err != nil {
		return fmt.Errorf("describe the workload to its VM: %w. A variable or argument that is not valid UTF-8 is the usual cause", err)
	}
	if len(v.Configure) > maxFrame {
		return fmt.Errorf("the service's variables and command are %s together, and a VM takes at most %s. Move large values into file mounts", sizeText(uint64(len(v.Configure))), sizeText(uint64(maxFrame)))
	}
	return nil
}

// imageDisk returns the image as a disk. When this machine's disk is full, the
// disks of images that nothing uses go, and it is tried once more.
func (s *settings) imageDisk(ctx context.Context, in container.VMInput) (string, error) {
	return s.withSpace(in.Log, func() (string, error) {
		return s.images.ensure(ctx, in.Image, int64(s.c.MaxImageGiB*(1<<30)), s.c.MaxImageFiles, in.Log)
	})
}

func (s *settings) withSpace(log func(string), try func() (string, error)) (string, error) {
	before := s.images.cleared.Load()
	p, err := try()
	if err == nil || !diskFull(err) {
		return p, err
	}
	freed := s.sweep(false, s.justPicked())
	switch {
	case freed == 0 && s.images.cleared.Load() == before:
		return "", err
	case freed == 0: // another start made room since this one began
		return try()
	}
	log(fmt.Sprintf("the disk is full. Deleted the disks of images that no VM uses (%s), and trying again", sizeText(freed)))
	return try()
}

// makeDisk makes the empty disk the workload's changes go to. It is only ever
// made by mkfs on a new file and never mounted here. No journal: after a crash
// it is thrown away, not repaired.
func (s *settings) makeDisk(ctx context.Context, p string, size int64) error {
	if err := os.Remove(p); err != nil && !isMissing(err) {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("make the VM's writable disk: %w", err)
	}
	if err := errors.Join(f.Truncate(size&^(1<<20-1)), f.Close()); err != nil {
		return fmt.Errorf("make the VM's writable disk of %s: %w", sizeText(uint64(max(0, size))), err) //nolint:gosec // a disk's size
	}
	ctx, cancel := context.WithTimeout(ctx, ms(s.c.MkfsTimeoutMs))
	defer cancel()
	// discard: the file is one hole and stays one (plugins/volume/image mkfsArgs).
	out, err := exec.CommandContext(ctx, s.c.MkfsPath, "-q", "-F", "-t", "ext4", "-b", "4096", "-I", "256", "-m", "0", "-O", "^has_journal", "-E", "discard,root_owner=0:0", p).CombinedOutput() //nolint:gosec // the configured mkfs, our own file
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return fmt.Errorf("%s is missing on this machine, so a VM has no disk to write to. %s; if it is somewhere unusual, set mkfsPath to its full path", s.c.MkfsPath, image.E2fsprogs.Fix())
	case err != nil:
		return fmt.Errorf("make the VM's writable disk: %s: %w: %s", s.c.MkfsPath, err, printable(string(out), 600))
	}
	return nil
}

func (m *vms) Booted(handle string) (container.VMBoot, error) {
	s, err := m.settings()
	if err != nil {
		return container.VMBoot{}, err
	}
	var b bootFile
	if err := readJSON(s.run(handle).boot(), &b); err != nil {
		return container.VMBoot{}, err
	}
	out := container.VMBoot{UID: b.UID, GID: b.GID, Note: fmt.Sprintf("its VM is up after %d ms (kernel %s, %s of memory)", b.BootMs, b.Kernel, sizeText(b.MemoryTotal))}
	for _, v := range b.Volumes {
		out.Volumes = append(out.Volumes, container.VMVolumeInit(v))
	}
	return out, nil
}

func (m *vms) Ended(handle string) (container.VMEnd, bool) {
	s, err := m.settings()
	if err != nil {
		return container.VMEnd{}, false
	}
	var e endFile
	if err := readJSON(s.run(handle).end(), &e); err != nil {
		return container.VMEnd{}, false
	}
	return container.VMEnd{OOM: e.OOM, Message: e.Message}, true
}

func (m *vms) Remove(handle string) {
	s, err := m.settings()
	if err != nil {
		return
	}
	if !s.putBack(m.log, handle) {
		return
	}
	for _, p := range []string{s.disk(handle), s.root(handle), s.config(handle)} {
		if err := os.Remove(p); err != nil && !isMissing(err) {
			m.log.Warn("a file of a deleted VM stays", "file", p, "err", err)
		}
	}
	if err := os.RemoveAll(s.snaps(handle)); err != nil {
		m.log.Warn("a file of a deleted VM stays", "file", s.snaps(handle), "err", err)
	}
	s.sweep(false, s.keep())
}

// putBack gives the disk of a VM that goes back to the snapshot it was taken from.
// false: that did not work, so nothing of the VM may be deleted.
func (s *settings) putBack(log *slog.Logger, handle string) bool {
	var v vmFile
	if readJSON(s.config(handle), &v) != nil {
		return true
	}
	err := v.giveBack()
	if err != nil {
		log.Warn("the files of a VM stay: its disk belongs to a snapshot and could not be put back", "disk", v.Disk, "snapshot", filepath.Dir(v.Load.Mark), "err", err)
	}
	return err == nil
}

// Sweep deletes the files of VMs that are gone: the component, or the whole
// machine, ended before it could.
func (m *vms) Sweep(live func(handle string) bool) {
	s, err := m.settings()
	if err != nil {
		return
	}
	es, _ := os.ReadDir(s.vmDir())
	for _, e := range es {
		p := filepath.Join(s.vmDir(), e.Name())
		ext := filepath.Ext(p)
		handle := strings.TrimSuffix(e.Name(), ext)
		if ext != ".json" && ext != ".disk" && ext != ".snap" && ext != ".root" || live(handle) || !s.putBack(m.log, handle) {
			continue
		}
		err := os.RemoveAll(p)
		m.log.Info("deleted a file of a VM that is gone", "file", p, "err", err)
	}
}

// to is where a VM's guest answers, and how long a request may take.
func (m *vms) to(handle string) (sock string, wait time.Duration, err error) {
	s, err := m.settings()
	if err != nil {
		return "", 0, err
	}
	return s.run(handle).vsock(), ms(s.c.RequestTimeoutMs), nil
}

func (m *vms) Exec(ctx context.Context, handle string, x container.VMExec) (int32, error) {
	sock, wait, err := m.to(handle)
	if err != nil {
		return -1, err
	}
	return guestExec(ctx, sock, wait, x)
}

func (m *vms) Dial(ctx context.Context, handle, host string, port uint32) (net.Conn, error) {
	sock, wait, err := m.to(handle)
	if err != nil {
		return nil, err
	}
	return guestDial(ctx, sock, wait, host, port)
}

func (m *vms) Accept(ctx context.Context, handle string, port uint32) (net.Conn, error) {
	sock, _, err := m.to(handle)
	if err != nil {
		return nil, err
	}
	c, _, err := open(ctx, sock, &guestv1.Open{What: &guestv1.Open_Dial{Dial: &guestv1.Dial{Port: port, Listen: true}}})
	if err != nil {
		return nil, err
	}
	return &dialled{guestConn: c}, nil
}

func (m *vms) Files(ctx context.Context, req *filesv1.FilesRequest) (*filesv1.FilesResponse, error) {
	sock, wait, err := m.to(req.Target)
	if err != nil {
		return nil, err
	}
	return guestFiles(ctx, sock, wait, req)
}

func (m *vms) ReadFile(ctx context.Context, req *filesv1.ReadFileRequest, send func(*filesv1.ReadFileResponse) error) error {
	sock, wait, err := m.to(req.Target)
	if err != nil {
		return err
	}
	return guestReadFile(ctx, sock, wait, req, send)
}

func (m *vms) WriteFile(ctx context.Context, start *filesv1.WriteStart, next func() ([]byte, error)) (*filesv1.WriteFileResponse, error) {
	sock, wait, err := m.to(start.Target)
	if err != nil {
		return nil, err
	}
	return guestWriteFile(ctx, sock, wait, start, next)
}

func (m *vms) Reload(ctx context.Context, handle, p string, content []byte) error {
	sock, wait, err := m.to(handle)
	if err != nil {
		return err
	}
	return guestReload(ctx, sock, wait, p, content)
}

func (m *vms) Stats(ctx context.Context, handle string, pid uint32, out *containerv1.WorkloadStats) (rx, tx uint64, err error) {
	s, err := m.settings()
	if err != nil {
		return 0, 0, err
	}
	g, err := guestStats(ctx, s.run(handle).vsock(), ms(s.c.StatsTimeoutMs))
	if err != nil {
		return 0, 0, err
	}
	out.MemoryBytes, out.MemoryLimitBytes, out.Pids, out.OomKills = g.MemoryBytes, g.MemoryLimitBytes, g.Pids, g.OomKills
	out.MemoryHighBytes, out.MemoryHighEvents, out.MemoryPressure = g.MemoryHighBytes, g.MemoryHighEvents, g.MemoryPressure
	n, _ := cgroup.NetDev(int(pid), tapName) // the tap counts the same traffic again
	return n.RxBytes, n.TxBytes, nil
}

func (m *vms) capabilities(c *containerv1.Capabilities) {
	c.Isolation = containerv1.Isolation_ISOLATION_VM
	c.Checkpoint, c.WarmPool = containerv1.Checkpoint_CHECKPOINT_MEMORY, m.warmPool()
	c.EmulatedArchitectures = nil
	c.MemorySoftLimit, c.MemorySoftLimitReason = true, "" // the guest's kernel has it, whatever this one's cgroups are
}

// maxFiles is kild-init's limit for all file mounts of a workload together.
const maxFiles = 64 << 20

func validate(spec *containerv1.WorkloadSpec, d *componentv1.Diagnostics) {
	errs := d.Errors[:0]
	for _, e := range d.Errors {
		if e.Path != "/architecture" { // c/container's message would offer emulation
			errs = append(errs, e)
		}
	}
	d.Errors = errs
	bad := func(p, code, msg string) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: p, Code: code, Message: msg})
	}
	if a := spec.GetArchitecture(); a != containerv1.Architecture_ARCHITECTURE_UNSPECIFIED && !strings.EqualFold(strings.TrimPrefix(a.String(), "ARCHITECTURE_"), runtime.GOARCH) {
		bad("/architecture", "unsupported", fmt.Sprintf("a microVM runs this node's own architecture (%s) only. Set the service's architecture to %s, or run it on c/container with emulation", runtime.GOARCH, runtime.GOARCH))
	}
	if use := spec.GetSnapshot(); use.GetHold() && len(spec.GetMounts()) > 0 {
		bad("/mounts", "unsupported", "a VM that waits to be used has no volumes: whoever gets it brings their own")
	}
	for i, p := range spec.GetNested().GetScratch() {
		if !path.IsAbs(p) || path.Clean(p) != p || p == "/" {
			bad(fmt.Sprintf("/nested/scratch/%d", i), "pattern", fmt.Sprintf("%q is not a directory's full path, such as /var/lib/buildkit", p))
		}
	}
	total := 0
	for _, f := range spec.GetFiles() {
		total += len(f.Content)
	}
	if total > maxFiles {
		bad("/files", "limit", fmt.Sprintf("the file mounts are %s together, and a microVM takes at most %s. Put large files into a volume or the image", sizeText(uint64(total)), sizeText(maxFiles)))
	}
}

// plain takes containerd's words off what the runtime said about a start.
func plain(err error) error {
	msg := err.Error()
	for _, mark := range []string{"OCI runtime create failed: ", "OCI runtime start failed: "} {
		if _, after, ok := strings.Cut(msg, mark); ok {
			return errors.New(strings.TrimSuffix(after, ": unknown"))
		}
	}
	return err
}
