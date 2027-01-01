package container

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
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
	"google.golang.org/protobuf/proto"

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
	// returns the annotations its OCI runtime finds that by, and how it starts.
	Create(ctx context.Context, in VMInput) (map[string]string, *containerv1.StartInfo, error)
	// Booted is what the guest said when it was ready to start the workload.
	Booted(handle string) (VMBoot, error)
	// Ended is why the VM ended; false when that is not known.
	Ended(handle string) (VMEnd, bool)
	// Remove deletes what Create made. The VM is gone by then.
	Remove(handle string)
	// Sweep does that for every workload that is not live.
	Sweep(live func(handle string) bool)

	Exec(ctx context.Context, handle string, x VMExec) (int32, error)
	// Dial connects from inside the VM. A host that starts with "/" is a unix socket.
	Dial(ctx context.Context, handle, host string, port uint32) (net.Conn, error)
	// Accept waits until something in the VM connects to 127.0.0.1:port.
	Accept(ctx context.Context, handle string, port uint32) (net.Conn, error)
	Files(ctx context.Context, req *filesv1.FilesRequest) (*filesv1.FilesResponse, error)
	ReadFile(ctx context.Context, req *filesv1.ReadFileRequest, send func(*filesv1.ReadFileResponse) error) error
	// WriteFile reads the content from next until it answers io.EOF.
	WriteFile(ctx context.Context, start *filesv1.WriteStart, next func() ([]byte, error)) (*filesv1.WriteFileResponse, error)
	// Reload gives a file mount new content in place.
	Reload(ctx context.Context, handle, path string, content []byte) error
	// Stats fills in what only the guest knows of a workload's use.
	Stats(ctx context.Context, handle string, pid uint32, s *containerv1.WorkloadStats) (rx, tx uint64, err error)

	// Save writes a running VM's memory and disk into dir (D359). exit: it ends with that.
	// Asked again after an answer got lost, it finishes what was begun. CodeAborted: it
	// may still be at it, and nothing may be deleted.
	Save(ctx context.Context, handle, dir string, spec *containerv1.WorkloadSpec, exit bool) (size uint64, err error)
	// Saved reports whether a VM ended by saving itself, and Save has not finished that.
	Saved(handle string) bool
	// Resume prepares a VM that ended with Save to go on from dir when its task
	// starts. undo takes that back when it did not.
	Resume(ctx context.Context, handle, dir string) (undo func(), err error)
	// Claim gives a VM that was started with SnapshotUse.hold its workload, and starts it.
	Claim(ctx context.Context, in VMInput) error
	// Tend looks after the templates in want, and deletes those in rest that no VM uses.
	Tend(want []VMTemplate, rest []string) ([]*containerv1.TemplateState, error)
}

// VMTemplate is a checkpoint that others start from.
type VMTemplate struct {
	ID, Dir string
	Copies  uint32 // of its disk, to have ready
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
	Saved      string       // the checkpoint's directory it starts from; "": none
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

// vmStart is a workload on its way into a VM.
type vmStart struct {
	o       *op
	in      buildInput
	img     containerd.Image
	ref, rt string
	logDir  string
	labels  map[string]string
	vm      VMInput
	records []string // where to note that a volume is initialised; "": it is
	args    []string
	note    string // why it does not start from the checkpoint that was asked for
}

// allCaps are for a workload that makes containers itself: its VM is what holds it.
var allCaps = append(append([]string{}, allowedCaps...), "CAP_AUDIT_CONTROL", "CAP_AUDIT_READ", "CAP_BLOCK_SUSPEND", "CAP_BPF", "CAP_CHECKPOINT_RESTORE", "CAP_DAC_READ_SEARCH",
	"CAP_IPC_LOCK", "CAP_IPC_OWNER", "CAP_LEASE", "CAP_LINUX_IMMUTABLE", "CAP_MAC_ADMIN", "CAP_MAC_OVERRIDE", "CAP_NET_ADMIN", "CAP_NET_BROADCAST", "CAP_PERFMON", "CAP_SYSLOG",
	"CAP_SYS_ADMIN", "CAP_SYS_BOOT", "CAP_SYS_MODULE", "CAP_SYS_NICE", "CAP_SYS_PACCT", "CAP_SYS_PTRACE", "CAP_SYS_RAWIO", "CAP_SYS_RESOURCE", "CAP_SYS_TIME", "CAP_SYS_TTY_CONFIG", "CAP_WAKE_ALARM")

// describeVM fills in s.vm.
func (b *backend) describeVM(ctx context.Context, s *vmStart) error {
	o, in, img := s.o, s.in, s.img
	sp := &specs.Spec{Process: &specs.Process{}, Linux: &specs.Linux{}}
	if err := withProcessArgs(in, sp); err != nil {
		return err
	}
	if err := withResources(o.spec.GetResources(), in.Cfg.DefaultPids)(ctx, nil, nil, sp); err != nil {
		return err
	}
	s.args = sp.Process.Args
	vin := VMInput{Handle: o.handle, Spec: o.spec, Image: img, Args: sp.Process.Args, Env: envFor(in), Cwd: sp.Process.Cwd, User: userFor(in),
		Hostname: hostname(in), Caps: capsFor(in.Cfg.Capabilities), Cgroup: in.CgroupsPath, Log: func(s string) { b.sysLog(o.handle, s) },
		Hosts: hostsFile(hostname(in)), ResolvConf: resolvConf(o.spec.GetNetwork())}
	if a := sp.Process.OOMScoreAdj; a != nil {
		vin.OOMScore = *a
	}
	if o.spec.Nested != nil {
		vin.Caps = allCaps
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
	s.vm, s.records = vin, records
	return nil
}

// createVM is create for a flavor with VMs, from the point where the image is
// here and the workload's last version is gone.
func (b *backend) createVM(ctx context.Context, s *vmStart, cl *containerd.Client) error {
	if err := b.describeVM(ctx, s); err != nil {
		return err
	}
	if r := s.o.spec.RestoreFrom; r != "" && s.note == "" {
		s.vm.Saved = b.checkpointDir(r)
	}
	how, err := b.bootVM(ctx, s, cl)
	// Whatever went wrong with saved memory, without it nothing of that kind can.
	if err != nil && ctx.Err() == nil && how.GetSource() == containerv1.StartSource_START_SOURCE_SNAPSHOT && s.o.spec.GetSnapshot().GetOrCold() {
		b.sysLog(s.o.handle, "it did not start from the snapshot, and starts from the image now: "+err.Error())
		s.vm.Saved, s.note = "", err.Error()
		_, err = b.bootVM(ctx, s, cl)
	}
	return err
}

func (b *backend) bootVM(ctx context.Context, s *vmStart, cl *containerd.Client) (*containerv1.StartInfo, error) {
	o, in, img, ref, rt, vin, records := s.o, s.in, s.img, s.ref, s.rt, s.vm, s.records
	fail := func(err error) error { b.fl.VM.Remove(o.handle); return explainCreate(err) }
	var fetched *containerv1.ImagePull
	begun := time.Now().UnixMilli()
	vin.Fetch = func(what string, done, total int64) {
		fetched = &containerv1.ImagePull{Ref: what, Phase: "downloading", StartedAtMs: begun, Layers: []*containerv1.PullLayer{{Id: what, Status: "downloading", Current: uint64(max(0, done)), Total: uint64(max(0, total))}}} //nolint:gosec // sizes
		b.setPull(o.handle, fetched, true)
	}
	notes, how, err := b.fl.VM.Create(ctx, vin)
	if err != nil {
		b.failPull(o.handle, err)
		return nil, fail(err)
	}
	if how.Note == "" {
		how.Note = s.note
	}
	s.labels[labelStart] = startLabel(how)
	if fetched != nil {
		b.setPull(o.handle, &containerv1.ImagePull{Ref: fetched.Ref, Phase: "done", StartedAtMs: begun, FinishedAtMs: time.Now().UnixMilli()}, true)
	}
	ctr, err := cl.NewContainer(ctx, o.handle,
		containerd.WithImageName(img.Name()),
		containerd.WithRuntime("io.containerd.runc.v2", &options.Options{BinaryName: rt}),
		// The runtime reads the annotations and nothing else of this spec; the
		// shim and the stats read the cgroup.
		containerd.WithNewSpec(oci.WithCgroup(in.CgroupsPath), oci.WithAnnotations(notes), oci.WithProcessArgs(s.args...), withOldVersion),
		containerd.WithContainerLabels(s.labels),
		containerd.WithContainerExtension(extSpec, o.spec),
	)
	if err != nil {
		return how, fail(err)
	}
	if err := b.launch(ctx, o, cl, ctr, rt, s.logDir, func() string { return b.booted(o, ref, records) }); err != nil {
		b.fl.VM.Remove(o.handle)
		return how, err
	}
	return how, nil
}

// booted takes over what the guest found out, and answers who the workload runs as.
func (b *backend) booted(o *op, ref string, records []string) string {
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

// waiting is the VM that waits for this workload (SnapshotUse.hold), if there is one.
func (b *backend) waiting(ctx context.Context, cl *containerd.Client, o *op, img containerd.Image) containerd.Container {
	if o.spec.GetSnapshot().GetHold() {
		return nil
	}
	ctr, err := b.load(ctx, cl, o.handle)
	if err != nil {
		return nil
	}
	info, err := ctr.Info(ctx, containerd.WithoutRefreshedMetadata)
	if err != nil || !canClaim(specOf(info), o.spec) {
		return nil
	}
	has, err := ctr.Image(ctx)
	if err != nil || has.Target().Digest != img.Target().Digest {
		return nil
	}
	t, err := ctr.Task(ctx, nil)
	if err != nil {
		return nil
	}
	if st, err := t.Status(ctx); err != nil || st.Status != containerd.Running {
		return nil
	}
	return ctr
}

// Owner is whose workload this is: what is saved of one environment's VM, or
// waits for it, is for no other. A sandbox has its own label for it.
func Owner(s *containerv1.WorkloadSpec) string {
	return cmp.Or(s.GetLabels()["kild.sandbox.environment"], s.GetLabels()["kild.environment"], s.GetLabels()["kild.project"])
}

// canClaim: what is fixed when a VM starts is what the workload wants, and it is the same environment's.
func canClaim(has, want *containerv1.WorkloadSpec) bool {
	return has.GetSnapshot().GetHold() && Owner(has) != "" && Owner(has) == Owner(want) && sameButSwap(has.Resources, want.Resources) &&
		has.GetNetwork().GetNetnsPath() == want.GetNetwork().GetNetnsPath() && proto.Equal(has.Nested, want.Nested) && len(want.Mounts) == 0
}

// claimVM starts the workload in the VM that waits for it.
func (b *backend) claimVM(ctx context.Context, s *vmStart, ctr containerd.Container) error {
	if err := b.describeVM(ctx, s); err != nil {
		return err
	}
	b.setOp(s.o, containerv1.WorkloadState_WORKLOAD_STATE_STARTING, "")
	if err := b.fl.VM.Claim(ctx, s.vm); err != nil {
		return err
	}
	b.giveSwap(ctx, ctr, s.o.spec.GetResources())
	runAs := b.booted(s.o, s.ref, nil)
	err := ctr.Update(context.WithoutCancel(ctx), func(_ context.Context, _ *containerd.Client, c *containers.Container) error {
		for k := range c.Labels {
			if strings.HasPrefix(k, labelUser) {
				delete(c.Labels, k)
			}
		}
		maps.Copy(c.Labels, s.labels)
		c.Labels[labelRunAs], c.Labels[labelStarted] = runAs, strconv.FormatInt(time.Now().UnixMilli(), 10)
		c.Labels[labelStart] = startLabel(&containerv1.StartInfo{Source: containerv1.StartSource_START_SOURCE_HELD})
		return setSpecExtension(c, s.o.spec)
	})
	if err != nil {
		return fmt.Errorf("note down that the workload has started: %w", err)
	}
	b.sysLog(s.o.handle, "started in a VM that was ready")
	b.startProbe(s.o.handle, s.o.spec)
	return nil
}

// startLabel is a StartInfo as a label. containerd's limit for one is 4096 bytes.
func startLabel(s *containerv1.StartInfo) string {
	note := s.Note
	if len(note) > 1000 {
		note = strings.ToValidUTF8(note[:1000], "") + "…"
	}
	return strconv.Itoa(int(s.Source)) + "|" + note
}

func startInfo(label string) *containerv1.StartInfo {
	n, note, ok := strings.Cut(label, "|")
	source, err := strconv.ParseInt(n, 10, 32)
	if !ok || err != nil {
		return nil
	}
	return &containerv1.StartInfo{Source: containerv1.StartSource(source), Note: note}
}

// saveVM is Checkpoint for a VM: its monitor saves it, and not containerd.
func (b *backend) saveVM(ctx context.Context, ctr containerd.Container, m *containerv1.CheckpointRequest, status containerd.ProcessStatus) (*connect.Response[containerv1.CheckpointResponse], error) {
	exit := !m.LeaveRunning
	if status != containerd.Running && (!exit || status != containerd.Stopped) {
		return nil, errNotRunning(m.Handle)
	}
	dir := b.checkpointDir(m.CheckpointId)
	if _, err := os.Stat(filepath.Join(dir, checkpointMeta)); err == nil {
		return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("checkpoint %s already exists; delete it first or pick another id", m.CheckpointId))
	}
	info, err := ctr.Info(ctx, containerd.WithoutRefreshedMetadata)
	if err != nil {
		return nil, unreadable(m.Handle, err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	start := time.Now()
	b.sysLog(m.Handle, "saving checkpoint "+m.CheckpointId)
	spec := specOf(info)
	if spec.GetSnapshot().GetHold() { // when it is cut off and nobody asks for it again, TendTemplates deletes it
		if err := os.WriteFile(filepath.Join(dir, checkpointTpl), nil, 0o600); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	size, err := b.fl.VM.Save(ctx, m.Handle, dir, spec, exit)
	ctx = context.WithoutCancel(ctx) // whoever asked may be gone: what became of the VM is noted down all the same
	if err != nil {
		return nil, b.saveFailed(m, dir, err, func() bool { return b.vmRunning(ctx, m.Handle) == nil })
	}
	rec := checkpointRecord{ID: m.CheckpointId, Handle: m.Handle, CreatedMs: start.UnixMilli(), DurationMs: time.Since(start).Milliseconds(), SizeBytes: size, Template: spec.GetSnapshot().GetHold()}
	caps := &containerv1.Capabilities{}
	b.extendCaps(caps)
	rec.HostKey, rec.BuildKey = caps.GetWarmPool().GetHostKey(), caps.GetWarmPool().GetBuildKey()
	return b.noteSaved(ctx, ctr, m, dir, rec)
}

// saveFailed answers a save that did not work out. Only a clear no may say that
// the workload keeps running: the core forgets the checkpoint then.
func (b *backend) saveFailed(m *containerv1.CheckpointRequest, dir string, err error, running func() bool) error {
	switch {
	case b.fl.VM.Saved(m.Handle): // the VM is over and all of it is there: only putting it away failed
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("checkpoint %s was written and could not be put away: %w. Ask for the same checkpoint again", m.CheckpointId, err))
	case connect.CodeOf(err) == connect.CodeAborted:
		return connect.NewError(connect.CodeAborted, fmt.Errorf("checkpoint %s may still be being written: %w. Ask for the same checkpoint again", m.CheckpointId, err))
	}
	_ = os.RemoveAll(dir)
	what := "The workload has ended, and nothing of it was saved"
	if running() {
		what = "The workload keeps running"
	}
	return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("checkpoint %s: %w. %s", m.Handle, err, what))
}

// TendTemplates (D359): the core decides which templates there are.
func (b *backend) TendTemplates(_ context.Context, req *connect.Request[containerv1.TendTemplatesRequest]) (*connect.Response[containerv1.TendTemplatesResponse], error) {
	if b.fl.VM == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, fmt.Errorf("%s has no templates (capabilities.warm_pool is not set)", b.id()))
	}
	var want []VMTemplate
	named := map[string]bool{}
	for _, t := range req.Msg.Templates {
		if err := checkpointID(t.CheckpointId); err != nil {
			return nil, err
		}
		named[t.CheckpointId] = true
		if _, err := b.loadCheckpoint(t.CheckpointId); err == nil {
			want = append(want, VMTemplate{ID: t.CheckpointId, Dir: b.checkpointDir(t.CheckpointId), Copies: t.Copies})
		}
	}
	var rest []string
	es, _ := os.ReadDir(b.checkpointDir(""))
	for _, e := range es {
		if named[e.Name()] || b.atWork(e.Name()) {
			continue
		}
		dir := b.checkpointDir(e.Name())
		_, tpl := os.Stat(filepath.Join(dir, checkpointTpl)) // also of one whose save was cut off, which has no record
		if tpl == nil {
			rest = append(rest, dir)
		}
	}
	states, err := b.fl.VM.Tend(want, rest)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return connect.NewResponse(&containerv1.TendTemplatesResponse{Templates: states}), nil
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
