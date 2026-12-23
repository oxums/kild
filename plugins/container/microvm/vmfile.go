package microvm

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"google.golang.org/protobuf/proto"

	guestv1 "github.com/lu2000luk/kild/gen/kild/guest/v1"
	"github.com/lu2000luk/kild/plugins/container/container"
)

// annConfig names the vmFile in the OCI spec: all that the runtime reads of it.
const annConfig = "dev.kild.microvm/config"

// vmFile is everything the runtime needs to run one VM. The component writes
// it before the start; only root can read it (it holds the workload's
// environment). Paths are the host's.
type vmFile struct {
	Handle      string   `json:"handle"`
	Firecracker string   `json:"firecracker"`
	Jailer      string   `json:"jailer"`
	Kernel      string   `json:"kernel"`
	Initrd      string   `json:"initrd"`
	Root        string   `json:"root"`            // the image as an ext4 file, shared by the VMs of that image
	Image       string   `json:"image,omitempty"` // the name of that file, when Root is a snapshot's own
	Disk        string   `json:"disk"`            // this VM's writable disk
	Volumes     []vmDisk `json:"volumes,omitempty"`
	Netns       string   `json:"netns,omitempty"` // "": the VM has no network
	Cgroup      string   `json:"cgroup"`
	UID         uint32   `json:"uid"` // user and group of the Firecracker process, this VM's own

	VCPUs       int    `json:"vcpus"`
	MemoryMiB   int    `json:"memoryMiB"`      // what the guest gets
	HostMiB     int    `json:"hostMiB"`        // what Firecracker and the monitor may use on top
	MemoryLow   uint64 `json:"memoryLow"`      // bytes the host leaves it under pressure; 0: none
	CPUMillis   uint32 `json:"cpuMillis"`      // 0: no limit
	HostPids    int    `json:"hostPids"`       // threads of Firecracker and the monitor
	IOWeight    uint32 `json:"ioWeight"`       // 0: the default
	OOMScore    int    `json:"oomScore"`       // of Firecracker, when the host runs out of memory
	Balloon     bool   `json:"balloon"`        // give free memory back to the host
	MaxMapCount int    `json:"maxMapCount"`    // the guest's vm.max_map_count; 0 (written before it was a setting): its kernel's own
	CPUTemplate string `json:"cpuTemplate"`    // "": none
	MaxOpen     int    `json:"maxOpen"`        // file descriptors of Firecracker
	ConsoleKiB  int    `json:"consoleKiB"`     // kept of the console, for a crash report
	JailMiB     int    `json:"jailMiB"`        // the jail's own filesystem, in memory
	CrashLines  int    `json:"crashLines"`     // console lines shown after a crash
	BootMs      int    `json:"bootMs"`         // until the guest answers
	PrepareMs   int    `json:"prepareMs"`      // from there until the workload can start: volumes are filled
	StopMs      int    `json:"stopMs"`         // from the workload's end to the VM's
	GraceMs     int    `json:"graceMs"`        // for a step of the host's that is usually done in a moment
	PingMs      int    `json:"pingMs"`         // how often the guest is asked whether it is there
	SilenceMs   int    `json:"silenceMs"`      // no answer for this long: the guest is dead
	ClockMs     int    `json:"clockMs"`        // how often the guest's clock is set
	GrowMs      int    `json:"growMs"`         // how often the volumes' sizes are looked at
	SerialBps   int    `json:"serialBytesSec"` // the console's speed, over which Firecracker drops
	Verbose     bool   `json:"verbose"`        // the kernel and Firecracker say everything, not only errors

	ConsoleFile    string `json:"consoleFile,omitempty"` // where all of the console goes as well; "": nowhere
	ConsoleFileMiB int    `json:"consoleFileMiB"`        // the most of it

	Configure []byte   `json:"configure"` // a guestv1.Configure; the network is added at the start
	Files     [][]byte `json:"files,omitempty"`

	SnapDir  string   `json:"snapDir,omitempty"` // where the VM puts its state when it is saved; "": it was started by a release that saves none
	SaveMs   int      `json:"saveMs,omitempty"`  // how long saving or loading its memory may take
	Load     *load    `json:"load,omitempty"`    // it starts from saved memory
	Hold     bool     `json:"hold,omitempty"`    // it gets ready and waits, for a claim or to be saved as a template
	Warmup   []string `json:"warmup,omitempty"`  // with Hold: run once before it waits
	WarmupMs int      `json:"warmupMs,omitempty"`
	Hook     []string `json:"hook,omitempty"` // run after each resume, before the workload goes on
	HookMs   int      `json:"hookMs,omitempty"`
}

// load is the saved memory a VM starts from (snapshot.go).
type load struct {
	Memory   string   `json:"memory"` // the files on this machine, which many VMs may map
	State    string   `json:"state"`
	Template bool     `json:"template,omitempty"` // saved before its workload started
	Machine  string   `json:"machine,omitempty"`  // the new machine id; "": the same workload goes on as who it was
	BootID   string   `json:"bootId,omitempty"`
	Boot     bootFile `json:"boot"`            // what the guest said when it booted
	Pages    string   `json:"pages,omitempty"` // which memory a start uses at once: read ahead, or noted down when there is no such file; "": neither
	Mark     string   `json:"mark,omitempty"`  // made before the VM goes on, when it took the snapshot's disk: from then on that is newer than the memory
}

// vmDisk is a volume.
type vmDisk struct {
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly,omitempty"`
	Name     string `json:"name"`
}

// end is how long a VM that was told to end may take.
func (v *vmFile) end() time.Duration { return ms(v.StopMs) + ms(v.GraceMs) }

func (v *vmFile) configure() (*guestv1.Configure, error) {
	c := &guestv1.Configure{}
	return c, proto.Unmarshal(v.Configure, c)
}

// writeJSON replaces p atomically, readable by root only.
func writeJSON(p string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// saveJSON is writeJSON for what has to be there after a power cut.
func saveJSON(p string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return container.WriteDurable(p, b)
}

func readJSON(p string, v any) error {
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s is damaged: %w", p, err)
	}
	return nil
}

// runDir is a VM's directory while it runs. It is in memory and private to
// root, and `<runtime> delete` removes it.
type runDir string

func (d runDir) state() string   { return filepath.Join(string(d), "state.json") } // the runtime's: which processes
func (d runDir) boot() string    { return filepath.Join(string(d), "boot.json") }  // bootFile
func (d runDir) end() string     { return filepath.Join(string(d), "end.json") }   // endFile
func (d runDir) control() string { return filepath.Join(string(d), "ctl.sock") }   // the monitor's
func (d runDir) shared() string  { return filepath.Join(string(d), "vm") }         // /run in the jail: Firecracker's sockets
func (d runDir) vsock() string   { return filepath.Join(d.shared(), vsockName) }
func (d runDir) api() string     { return filepath.Join(d.shared(), apiName) }

const (
	vsockName = "v.sock"
	apiName   = "api.sock"
)

// bootFile is what the guest said before the workload started.
type bootFile struct {
	UID         uint32       `json:"uid"`
	GID         uint32       `json:"gid"`
	Volumes     []bootVolume `json:"volumes,omitempty"`
	MemoryTotal uint64       `json:"memoryTotal"`
	Kernel      string       `json:"kernel"`
	Init        string       `json:"init"`
	BootMs      int64        `json:"bootMs"`
}

type bootVolume struct {
	Index   int    `json:"index"`
	Outcome string `json:"outcome"`
	Owner   string `json:"owner"`
	Files   uint64 `json:"files"`
	Bytes   uint64 `json:"bytes"`
}

// endFile is how the VM ended.
type endFile struct {
	Code    int    `json:"code"`
	OOM     bool   `json:"oom,omitempty"`
	Message string `json:"message,omitempty"`
}

// vmUser is the user and group a VM's Firecracker runs as: one per VM, so that
// one that broke out of its guest cannot touch another's files or processes.
// The range is one systemd leaves unused (systemd.io/UIDS-GIDS); two of a
// thousand VMs share a number once in about five hundred machines.
func vmUser(handle string) uint32 {
	sum := sha256.Sum256([]byte("microvm uid " + handle))
	return 0x70000000 | binary.BigEndian.Uint32(sum[:4])&0x0fffffff
}

// jailID is the jailer's id for a VM: letters, digits and hyphens, at most 64.
func jailID(handle string) string {
	sum := sha256.Sum256([]byte(handle))
	return "vm-" + hex.EncodeToString(sum[:10])
}

// vcpus is how many processors a guest gets for a limit: Firecracker takes one
// or an even number. The time they get is limited on the host, for the whole VM.
func vcpus(millis uint32, host, most int) int {
	n := int(millis+999) / 1000
	if millis == 0 {
		n = host
	}
	n = max(1, min(n, most, max(1, host)))
	if n > 1 && n%2 == 1 {
		if n+1 <= most {
			return n + 1
		}
		return n - 1
	}
	return n
}

func isMissing(err error) bool { return errors.Is(err, fs.ErrNotExist) }
