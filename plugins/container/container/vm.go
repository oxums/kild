package container

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/containerd/containerd/api/types/runc/options"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/oci"
	specs "github.com/opencontainers/runtime-spec/specs-go"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	"github.com/lu2000luk/kild/plugins/volume/dir"
	imagevol "github.com/lu2000luk/kild/plugins/volume/image"
)

// VM is a flavor whose workloads have a kernel of their own (c/microvm, D357).
// The shim, the logs, the image pulls, the probes, Watch and Recover are this
// package's as for any flavor. What a container does with files and namespaces
// on the host, a VM does by asking the guest: the host never looks into a
// guest's filesystem and never joins its processes.
type VM interface {
	// Create makes what the VM boots from (its disks, its configuration) and
	// returns the annotations its OCI runtime finds that by.
	Create(ctx context.Context, in VMInput) (map[string]string, error)
	// Booted is what the guest said when it was ready to start the workload.
	Booted(handle string) (VMBoot, error)
	// Ended is why the VM ended; false when that is not known.
	Ended(handle string) (VMEnd, bool)
	// Remove deletes what Create made. The VM is gone by then.
	Remove(handle string)
	// Sweep does that for every workload that is not live.
	Sweep(live func(handle string) bool)

	Exec(ctx context.Context, handle string, x VMExec) (int32, error)
	// Dial connects from inside the VM.
	Dial(ctx context.Context, handle, host string, port uint32) (net.Conn, error)
	Files(ctx context.Context, req *filesv1.FilesRequest) (*filesv1.FilesResponse, error)
	ReadFile(ctx context.Context, req *filesv1.ReadFileRequest, send func(*filesv1.ReadFileResponse) error) error
	// WriteFile reads the content from next until it answers io.EOF.
	WriteFile(ctx context.Context, start *filesv1.WriteStart, next func() ([]byte, error)) (*filesv1.WriteFileResponse, error)
	// Reload gives a file mount new content in place.
	Reload(ctx context.Context, handle, path string, content []byte) error
	// Stats fills in what only the guest knows of a workload's use.
	Stats(ctx context.Context, handle string, pid uint32, s *containerv1.WorkloadStats) (rx, tx uint64, err error)
}

// VMInput is a workload as a VM gets it: the image's settings and the spec's
// are merged as for a container, and volumes are block devices.
type VMInput struct {
	Handle     string
	Spec       *containerv1.WorkloadSpec
	Image      containerd.Image
	Args, Env  []string
	Cwd, User  string // User may be a name: the guest looks it up in the image
	Hostname   string
	Hosts      []byte
	ResolvConf []byte // empty: the image's own
	Caps       []string
	Volumes    []VMVolume
	Cgroup     string // for the whole VM, below the configured parent
	OOMScore   int
	Log        func(string) // a line for the workload's log
	// Fetch shows a download as the workload's progress row, as an image's.
	Fetch func(what string, done, total int64)
}

// VMVolume is a volume as a block device.
type VMVolume struct {
	Disk  string // the file on the host
	Mount *containerv1.Mount
	Init  bool // never initialised (D71)
}

// VMBoot is what the guest found out about the workload.
type VMBoot struct {
	UID, GID uint32
	Volumes  []VMVolumeInit
	Note     string // for the log: the guest's kernel, how long it took to boot
}

// VMVolumeInit is how the guest initialised a volume.
type VMVolumeInit struct {
	Index          int // into VMInput.Volumes
	Outcome, Owner string
	Files, Bytes   uint64
}

// VMEnd is how a VM ended.
type VMEnd struct {
	OOM     bool
	Message string // "": the workload simply ended
}

// VMExec is a command to run in a VM.
type VMExec struct {
	Args           []string
	Env            map[string]string
	TTY            bool
	Cols, Rows     uint32
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	Started        func(resizer)
}

// blockVolume finds the root that holds a volume's disk, and checks that this
// workload may use the volume.
func blockVolume(c Config, spec *containerv1.WorkloadSpec, m *containerv1.Mount) (string, error) {
	if !dir.ValidID(m.VolumeId) {
		return "", fmt.Errorf("%q is not a volume id", m.VolumeId)
	}
	for _, root := range allVolumeRoots(c) {
		if root == "" || !filepath.IsAbs(root) {
			continue
		}
		p := imagevol.DiskPath(root, m.VolumeId)
		st, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if !st.Mode().IsRegular() {
			return "", fmt.Errorf("volume %s: %s is not a plain file; refusing to attach it", m.VolumeId, p)
		}
		meta, err := openVolume(root, m.VolumeId)
		if err != nil {
			return "", err
		}
		if c.RequireLease {
			if err := leaseHeld(meta, spec.WorkloadId, m); err != nil {
				return "", err
			}
		}
		return root, nil
	}
	return "", fmt.Errorf("volume %s has no disk image under %s. A microVM mounts volumes of the %s driver only, not directories (v/dir). "+
		"Add %s in Settings → Components if it is not there. Then set the service's Container backend to Default and to the microVM backend again, which gives it that driver, and deploy. "+
		"In a project file, set its bindings.volumeDriver to the driver's instance. For a dev box, reset the setting sandbox.backend: dev boxes do not run in microVMs. The volume starts empty there: what it holds now stays with the other driver, so restore a backup into it", m.VolumeId, strings.Join(allVolumeRoots(c), ", "), imagevol.ID, imagevol.ID)
}

// createVM is create for a flavor with VMs, from the point where the image is
// here and the workload's last version is gone.
func (b *backend) createVM(ctx context.Context, o *op, in buildInput, cl *containerd.Client, img containerd.Image, ref, rt, logDir string, labels map[string]string) error {
	fail := func(err error) error { b.fl.VM.Remove(o.handle); return explainCreate(err) }
	sp := &specs.Spec{Process: &specs.Process{}, Linux: &specs.Linux{}}
	if err := withProcessArgs(in, sp); err != nil {
		return err
	}
	if err := withResources(o.spec.GetResources(), in.Cfg.DefaultPids)(ctx, nil, nil, sp); err != nil {
		return err
	}
	vin := VMInput{Handle: o.handle, Spec: o.spec, Image: img, Args: sp.Process.Args, Env: envFor(in), Cwd: sp.Process.Cwd, User: userFor(in),
		Hostname: hostname(in), Caps: capsFor(in.Cfg.Capabilities), Cgroup: in.CgroupsPath, Log: func(s string) { b.sysLog(o.handle, s) },
		Hosts: hostsFile(hostname(in)), ResolvConf: resolvConf(o.spec.GetNetwork())}
	if a := sp.Process.OOMScoreAdj; a != nil {
		vin.OOMScore = *a
	}
	if np := o.spec.GetNetwork().GetNetnsPath(); np != "" {
		if err := checkNetns(np, in.Cfg.NetnsRoots); err != nil {
			return err
		}
	}
	records := make([]string, len(o.spec.Mounts))
	for i, m := range o.spec.Mounts {
		root, err := blockVolume(in.Cfg, o.spec, m)
		if err != nil {
			return err
		}
		rec, err := readInit(initRecordPath(root, m.VolumeId))
		if err != nil {
			return err
		}
		v := VMVolume{Disk: imagevol.DiskPath(root, m.VolumeId), Mount: m, Init: !m.ReadOnly && (rec == nil || rec.State != initDone)}
		if v.Init {
			records[i] = initRecordPath(root, m.VolumeId)
		}
		vin.Volumes = append(vin.Volumes, v)
	}
	var fetched *containerv1.ImagePull
	begun := time.Now().UnixMilli()
	vin.Fetch = func(what string, done, total int64) {
		fetched = &containerv1.ImagePull{Ref: what, Phase: "downloading", StartedAtMs: begun, Layers: []*containerv1.PullLayer{{Id: what, Status: "downloading", Current: uint64(max(0, done)), Total: uint64(max(0, total))}}} //nolint:gosec // sizes
		b.setPull(o.handle, fetched, true)
	}
	notes, err := b.fl.VM.Create(ctx, vin)
	if err != nil {
		b.failPull(o.handle, err)
		return fail(err)
	}
	if fetched != nil {
		b.setPull(o.handle, &containerv1.ImagePull{Ref: fetched.Ref, Phase: "done", StartedAtMs: begun, FinishedAtMs: time.Now().UnixMilli()}, true)
	}
	ctr, err := cl.NewContainer(ctx, o.handle,
		containerd.WithImageName(img.Name()),
		containerd.WithRuntime("io.containerd.runc.v2", &options.Options{BinaryName: rt}),
		// The runtime reads the annotations and nothing else of this spec; the
		// shim and the stats read the cgroup.
		containerd.WithNewSpec(oci.WithCgroup(in.CgroupsPath), oci.WithAnnotations(notes), oci.WithProcessArgs(sp.Process.Args...), withOldVersion),
		containerd.WithContainerLabels(labels),
		containerd.WithContainerExtension(extSpec, o.spec),
	)
	if err != nil {
		return fail(err)
	}
	runAs := func() string {
		boot, err := b.fl.VM.Booted(o.handle)
		if err != nil {
			b.sysLog(o.handle, "the VM's boot report cannot be read, so its volumes are initialised again at the next start: "+err.Error())
			return ""
		}
		if boot.Note != "" {
			b.sysLog(o.handle, boot.Note)
		}
		for _, v := range boot.Volumes {
			if v.Index >= len(records) || records[v.Index] == "" {
				continue
			}
			m := o.spec.Mounts[v.Index]
			if err := writeInit(records[v.Index], &initRecord{State: initDone, Image: ref, Path: path.Clean(m.Path), Outcome: v.Outcome, Owner: v.Owner}); err != nil {
				b.sysLog(o.handle, fmt.Sprintf("volume %s: could not note that it is initialised: %v", volName(m), err))
			}
			if v.Outcome == "copied" {
				b.sysLog(o.handle, fmt.Sprintf("volume %s: copied %d files (%s) from the image's %s", volName(m), v.Files, humanBytes(v.Bytes), path.Clean(m.Path)))
			}
		}
		return fmt.Sprintf("%d:%d", boot.UID, boot.GID)
	}
	if err := b.launch(ctx, o, cl, ctr, rt, logDir, runAs); err != nil {
		b.fl.VM.Remove(o.handle)
		return err
	}
	return nil
}

// withProcessArgs is the part of withProcess that needs no root filesystem.
func withProcessArgs(in buildInput, s *specs.Spec) error {
	in.Spec = cloneWithUser(in.Spec, "0:0")
	return withProcess(in)(context.Background(), nil, &containers.Container{}, s)
}

func cloneWithUser(s *containerv1.WorkloadSpec, user string) *containerv1.WorkloadSpec {
	out := &containerv1.WorkloadSpec{Env: s.Env, Mounts: s.Mounts, Process: &containerv1.Process{User: user,
		Command: s.GetProcess().GetCommand(), Entrypoint: s.GetProcess().GetEntrypoint(), Workdir: s.GetProcess().GetWorkdir(), Tty: s.GetProcess().GetTty()}}
	return out
}

func userFor(in buildInput) string {
	if u := in.Spec.GetProcess().GetUser(); u != "" {
		return u
	}
	return in.Image.User
}

// vmRunning checks that a workload runs, for a request the guest answers.
func (b *backend) vmRunning(ctx context.Context, handle string) error {
	_, err := b.pid(ctx, handle)
	return err
}

func (b *backend) vmReadFile(ctx context.Context, req *filesv1.ReadFileRequest, stream *connect.ServerStream[filesv1.ReadFileResponse]) error {
	if err := b.vmRunning(ctx, req.Target); err != nil {
		return err
	}
	return b.fl.VM.ReadFile(ctx, req, stream.Send)
}

func (b *backend) vmWriteFile(ctx context.Context, stream *connect.ClientStream[filesv1.WriteFileRequest]) (*connect.Response[filesv1.WriteFileResponse], error) {
	if !stream.Receive() || stream.Msg().GetStart() == nil {
		if err := stream.Err(); err != nil {
			return nil, err
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the first WriteFile message must be start"))
	}
	start := stream.Msg().GetStart()
	if err := b.vmRunning(ctx, start.Target); err != nil {
		return nil, err
	}
	res, err := b.fl.VM.WriteFile(ctx, start, func() ([]byte, error) {
		if stream.Receive() {
			return stream.Msg().GetData(), nil
		}
		if err := stream.Err(); err != nil {
			return nil, err
		}
		return nil, io.EOF
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// vmExited publishes how a VM ended, before its workload is published as exited.
func (b *backend) vmExited(handle string) {
	end, ok := b.fl.VM.Ended(handle)
	if !ok {
		return
	}
	if end.Message != "" {
		b.sysLog(handle, end.Message)
	}
	if end.OOM {
		b.markOOM(handle)
		b.publish(b.ctx, handle, containerv1.EventType_EVENT_TYPE_OOM)
	}
}

// httpIn is a client that connects from inside a VM.
func (b *backend) httpIn(handle string, timeout time.Duration) *http.Transport {
	return &http.Transport{DisableKeepAlives: true, ResponseHeaderTimeout: timeout, DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return nil, err
		}
		return b.fl.VM.Dial(ctx, handle, host, uint32(n))
	}}
}

// runtimeFor is the OCI runtime a hint names. A VM's runtime is not a choice.
func (b *backend) runtimeFor(hint, rt string) (string, error) {
	if hint == "" || b.fl.VM != nil {
		return rt, nil
	}
	p, err := exec.LookPath(hint)
	if err != nil {
		return "", fmt.Errorf("runtime %q (container/runtime hint) is not installed on this node: %w", hint, err)
	}
	return p, nil
}

// volumeKinds are what the flavor's workloads mount.
func (b *backend) volumeKinds() []string {
	if b.fl.VM != nil {
		return []string{imagevol.Kind}
	}
	return []string{"dir"}
}
