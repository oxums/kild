package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/containerd/containerd/api/types/runc/options"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/oxums/kild/core/gpu"
	"github.com/oxums/kild/core/image"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	"github.com/oxums/kild/plugins/volume/dir"
)

const labelLogDir = "kild.log-dir"

// op is an apply in flight (pull, create, start) or one that failed. Applies
// are persisted, so a restarted backend resumes them.
type op struct {
	handle    string
	spec      *containerv1.WorkloadSpec
	hash      string
	state     containerv1.WorkloadState
	message   string
	createdMs int64
	auth      *image.Auth    // for the pull, in memory only
	from      *image.Sources // where else layers of it are, in memory only
	lostAuth  bool           // it had one when the agent stopped in the middle of it
	gpu       *gpu.Given     // what it got (gpu.go); nil: no GPU
	cancel    context.CancelFunc
	done      chan struct{}
}

func (o *op) workload() *containerv1.Workload {
	return &containerv1.Workload{Handle: o.handle, WorkloadId: o.spec.WorkloadId, State: o.state, Message: o.message,
		CreatedAtMs: o.createdMs, Spec: proto.Clone(o.spec).(*containerv1.WorkloadSpec)}
}

type persistedOp struct {
	Spec      json.RawMessage `json:"spec"`
	Failed    bool            `json:"failed"`
	Message   string          `json:"message,omitempty"`
	CreatedMs int64           `json:"createdMs"`
	Login     bool            `json:"login,omitempty"` // the core gave a login for the image, which is not kept
}

func (b *backend) opPath(handle string) string {
	return filepath.Join(b.env.StateDir, "applies", handle+".json")
}

func (b *backend) saveOp(o *op) {
	spec, _ := protojson.Marshal(o.spec)
	data, _ := json.Marshal(persistedOp{Spec: spec, Failed: o.state == containerv1.WorkloadState_WORKLOAD_STATE_FAILED, Message: o.message, CreatedMs: o.createdMs, Login: o.auth != nil || o.lostAuth})
	tmp := b.opPath(o.handle) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err == nil {
		_ = os.Rename(tmp, b.opPath(o.handle))
	}
}

func (b *backend) Apply(ctx context.Context, req *connect.Request[containerv1.ApplyRequest]) (*connect.Response[containerv1.ApplyResponse], error) {
	spec := req.Msg.Spec
	if d := b.validateSpec(spec); len(d.Errors) > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(d.Errors[0].Path+": "+d.Errors[0].Message))
	}
	cl, err := b.conn()
	if err != nil {
		return nil, err
	}
	handle, hash := handleFor(spec.WorkloadId), specHash(spec)
	b.mu.Lock()
	prev := b.ops[handle]
	if prev != nil && prev.hash == hash && prev.state != containerv1.WorkloadState_WORKLOAD_STATE_FAILED {
		w := prev.workload()
		b.mu.Unlock()
		return connect.NewResponse(&containerv1.ApplyResponse{Workload: w}), nil // idempotent
	}
	b.mu.Unlock()
	if prev != nil { // a different spec supersedes the running apply
		prev.cancel()
		<-prev.done
	}
	if ctr, err := b.load(ctx, cl, handle); err == nil {
		if labels, _ := ctr.Labels(ctx); labels[labelHash] == hash {
			if t, err := ctr.Task(ctx, nil); err == nil && labels[labelPaused] != "" { // it is to run
				if err := b.goOn(ctx, ctr, t, true); err != nil {
					return nil, connect.NewError(connect.CodeInternal, err)
				}
			}
			w, err := b.describe(ctx, ctr)
			if err != nil {
				return nil, connect.NewError(connect.CodeInternal, err)
			}
			return connect.NewResponse(&containerv1.ApplyResponse{Workload: w}), nil // idempotent
		}
	}
	o := b.startOp(handle, proto.Clone(spec).(*containerv1.WorkloadSpec), hash, time.Now().UnixMilli(), authOf(req.Msg.ImageAuth), sourcesOf(req.Msg.ImageSources), false)
	b.mu.Lock()
	w := o.workload()
	b.mu.Unlock()
	return connect.NewResponse(&containerv1.ApplyResponse{Workload: w}), nil
}

func (b *backend) startOp(handle string, spec *containerv1.WorkloadSpec, hash string, created int64, auth *image.Auth, from *image.Sources, lostAuth bool) *op {
	ctx, cancel := context.WithCancel(b.ctx)
	o := &op{handle: handle, spec: spec, hash: hash, state: containerv1.WorkloadState_WORKLOAD_STATE_PENDING, createdMs: created, auth: auth, from: from, lostAuth: lostAuth, cancel: cancel, done: make(chan struct{})}
	b.mu.Lock()
	b.ops[handle] = o
	b.mu.Unlock()
	b.saveOp(o)
	go b.run(ctx, o)
	return o
}

// authOf is the login the core looked up for this image (core/reglogin); nil: the settings' own.
func authOf(a *containerv1.ImageAuth) *image.Auth {
	if a.GetPassword() == "" {
		return nil
	}
	return &image.Auth{Host: a.Server, Username: a.Username, Password: a.Password}
}

// sourcesOf is where else layers of the image are (Smart layer transfer); nil: nowhere.
func sourcesOf(s *containerv1.ImageSources) *image.Sources {
	out := &image.Sources{Layers: map[string]string{}, Wait: time.Duration(s.GetWaitMs()) * time.Millisecond, Retry: time.Duration(s.GetRetryAfterMs()) * time.Millisecond}
	for _, f := range s.GetFrom() {
		for _, l := range f.Layers {
			out.Layers[l] = f.Repository
		}
	}
	if len(out.Layers) == 0 {
		return nil
	}
	return out
}

func (b *backend) setOp(o *op, st containerv1.WorkloadState, msg string) {
	b.mu.Lock()
	o.state, o.message = st, msg
	w := o.workload()
	b.mu.Unlock()
	b.broadcast(containerv1.EventType_EVENT_TYPE_STATE, w)
}

// run pulls, creates and starts one workload.
func (b *backend) run(ctx context.Context, o *op) {
	defer close(o.done)
	defer o.cancel()
	err := b.create(ctx, o)
	if o.gpu != nil { // from here on it has them as long as it runs
		b.gpus().Release(ctx, o.handle)
	}
	switch {
	case err == nil:
		b.mu.Lock()
		if b.ops[o.handle] == o {
			delete(b.ops, o.handle)
		}
		b.mu.Unlock()
		_ = os.Remove(b.opPath(o.handle))
		b.publish(b.ctx, o.handle, containerv1.EventType_EVENT_TYPE_STATE)
	case ctx.Err() != nil:
		// superseded, deleted or shutting down: the persisted op resumes on the next start
	default:
		b.env.Logger.Warn("apply failed", "handle", o.handle, "err", err)
		b.sysLog(o.handle, "failed: "+err.Error())
		b.setOp(o, containerv1.WorkloadState_WORKLOAD_STATE_FAILED, err.Error())
		b.saveOp(o)
	}
}

func (b *backend) create(ctx context.Context, o *op) error {
	c := b.cfg.Get()
	cl, err := b.conn()
	if err != nil {
		return err
	}
	b.setOp(o, containerv1.WorkloadState_WORKLOAD_STATE_CREATING, "pulling "+o.spec.GetImage().GetRef())
	ref, err := image.WithDigest(o.spec.GetImage().GetRef(), o.spec.GetImage().GetDigest())
	if err != nil {
		return err
	}
	var saved *checkpointRecord // create from a snapshot (D90): fail before the pull when it cannot restore
	pinned, cold, asked := false, "", ref
	orCold := b.fl.VM != nil && o.spec.GetSnapshot().GetOrCold()
	if r := o.spec.RestoreFrom; r != "" {
		if saved, err = b.loadCheckpoint(r); err != nil && orCold {
			cold = fmt.Sprintf("the snapshot %s is not on this node any more", r)
		} else if err != nil {
			return err
		}
	}
	if r := o.spec.RestoreFrom; saved != nil {
		if c.UserNamespaces {
			return fmt.Errorf("this backend cannot start a workload from checkpoint %s while userNamespaces is on: each workload gets its own ID range, so the restored one never matches the saved one. "+
				"Turn off userNamespaces in this backend's settings, or start from the image instead", r)
		}
		// Its tag moved, or the image was pruned: start the image the checkpoint ran, not what the tag names now.
		if d := saved.ImageDigest; d != "" && o.spec.GetImage().GetDigest() == "" {
			if have, err := cl.GetImage(ctx, ref); err != nil || have.Target().Digest.String() != d {
				if ref, err = image.WithDigest(ref, d); err != nil {
					return err
				}
				pinned = true
			}
		}
	}
	b.mu.Lock()
	imgs, rt, ids := b.images, b.runtime, b.ids
	b.mu.Unlock()
	start := time.Now()
	b.setPull(o.handle, &containerv1.ImagePull{Ref: ref, Phase: "resolving", StartedAtMs: start.UnixMilli()}, true)
	pull := func() (containerd.Image, error) {
		return imgs.EnsureFrom(ctx, ref, ociArch(o.spec.Architecture), o.auth, o.from, func(p image.Progress) { b.setPull(o.handle, pullOf(ref, start, p), false) })
	}
	img, err := pull()
	if err != nil && pinned && orCold && ctx.Err() == nil {
		cold, pinned, ref = fmt.Sprintf("the image it was made of (%s) is not here any more", saved.ImageDigest), false, asked
		img, err = pull()
	}
	if err != nil {
		if o.lostAuth && ctx.Err() == nil {
			err = fmt.Errorf("the kild agent restarted while it got this image, and a registry login is never kept on its disk. Deploy again: %w", err)
		}
		b.failPull(o.handle, err)
		if pinned {
			return fmt.Errorf("the image %s changed since this snapshot, and the one it was saved with (%s) is not on this node and could not be pulled: %w. "+
				"If the registry no longer has it, start from the image instead", o.spec.GetImage().GetRef(), saved.ImageDigest, err)
		}
		return err
	}
	b.sysLog(o.handle, fmt.Sprintf("image %s ready (%s, %s)", ref, platforms.Format(image.Platform(ociArch(o.spec.Architecture))), time.Since(start).Round(time.Millisecond)))
	var ready containerd.Container
	if b.fl.VM != nil {
		ready = b.waiting(ctx, cl, o, img)
	}
	// Stop-before-start: a workload being replaced is removed first, so volumes
	// are never mounted twice.
	gone := func() error {
		if err := b.remove(ctx, o.handle, false); err != nil {
			return fmt.Errorf("remove the previous version of this workload: %w", err)
		}
		return nil
	}
	if ready == nil {
		if err := gone(); err != nil {
			return err
		}
	}
	b.setOp(o, containerv1.WorkloadState_WORKLOAD_STATE_STARTING, "")

	var idr *idRange
	if c.UserNamespaces {
		key := o.spec.Labels["kild.resource"]
		if key == "" {
			key = o.spec.WorkloadId
		}
		base, err := ids.get(key)
		if err != nil {
			return err
		}
		idr = &idRange{Base: base}
	}
	var binds []bindMount
	if b.fl.VM == nil { // a VM's volumes are block devices, and its files are written by the guest (vm.go)
		if binds, err = b.prepareMounts(o, *c, idr); err != nil {
			return err
		}
	}
	imgSpec, err := img.Spec(ctx)
	if err != nil {
		return fmt.Errorf("read the image config of %s: %w", ref, err)
	}
	if rt, err = b.runtimeFor(o.spec.RuntimeHints["container/runtime"], rt); err != nil {
		return err
	}
	logDir := filepath.Join(b.env.StateDir, "logs", o.handle)
	if err := writeDriverConfig(logDir, *c); err != nil {
		return err
	}
	labels := map[string]string{labelManaged: b.id(), labelWorkload: o.spec.WorkloadId, labelHash: o.hash,
		labelCreated: strconv.FormatInt(o.createdMs, 10), labelLogDir: logDir}
	for k, v := range o.spec.Labels {
		labels[labelUser+k] = v
	}
	if v := encodeImageCmd(append(slices.Clone(imgSpec.Config.Entrypoint), imgSpec.Config.Cmd...)); v != "" {
		labels[labelImageCmd] = v
	}
	if v := imgSpec.Config.StopSignal; v != "" {
		labels[containerd.StopSignalLabel] = v
	}
	gpus, err := b.takeGPU(ctx, o, labels)
	if err != nil {
		return err
	}
	in := buildInput{Spec: o.spec, Handle: o.handle, Image: imgSpec.Config, Cfg: *c, Binds: binds, IDs: idr,
		CgroupsPath: cgroupPathFor(c.CgroupParent, o.handle), GPU: gpus}
	if b.fl.VM != nil {
		s := &vmStart{o: o, in: in, img: img, ref: ref, rt: rt, logDir: logDir, labels: labels, note: cold}
		if ready != nil {
			err := b.claimVM(ctx, s, ready)
			if err == nil || ctx.Err() != nil {
				return err
			}
			b.sysLog(o.handle, "the VM that was ready could not be used, and another one starts: "+err.Error())
			if err := gone(); err != nil {
				return err
			}
		}
		return b.createVM(ctx, s, cl)
	}
	snap, unlock := containerd.WithNewSnapshot(o.handle, img), func() {}
	copying := false
	if idr != nil {
		var fast bool
		if snap, fast = remappedSnapshot(ctx, cl, c.Snapshotter, o.handle, img, idr.Base); !fast {
			b.sysLog(o.handle, "copying the image's files for this service's user namespace: the "+c.Snapshotter+" snapshotter has no idmapped mounts here (they need Linux 5.19+). "+
				"The first start of each image per service takes a while on large images; later starts reuse the copy. Turn off userNamespaces in the c/container settings to skip it")
			// containerd prepares the shared "<id>-remap" snapshot without a lock:
			// replicas of one service (same ID range) starting together collide on it.
			mu, _ := remapLocks.LoadOrStore(idr.Base, &sync.Mutex{})
			if !mu.(*sync.Mutex).TryLock() {
				b.sysLog(o.handle, "waiting for another start of this service to finish copying the image's files")
				mu.(*sync.Mutex).Lock()
			}
			stop := b.copyProgress(ctx, o.handle, cl, c.Snapshotter, img, time.Duration(c.PrepareProgressMs)*time.Millisecond)
			unlock = func() { stop(); mu.(*sync.Mutex).Unlock() }
			copying = true
		}
	}
	newContainer := func() (containerd.Container, error) {
		return cl.NewContainer(ctx, o.handle,
			containerd.WithImageName(img.Name()),
			containerd.WithSnapshotter(c.Snapshotter),
			snap,
			containerd.WithRuntime("io.containerd.runc.v2", &options.Options{BinaryName: rt}),
			containerd.WithNewSpec(specOpts(in)...),
			containerd.WithContainerLabels(labels),
			containerd.WithContainerExtension(extSpec, o.spec),
		)
	}
	ctr, err := newContainer()
	// A copy cut short (its deployment cancelled or timed out) leaves its "-remap"
	// snapshot behind, and every later start fails on it. This ID range's lock is
	// held, so nothing else uses it: remove it and copy again.
	if key := staleRemap(err); copying && key != "" {
		if rerr := cl.SnapshotService(c.Snapshotter).Remove(ctx, key); rerr == nil {
			b.sysLog(o.handle, "removed an unfinished copy of the image's files left by an earlier start; copying again")
			ctr, err = newContainer()
		}
	}
	unlock()
	if err != nil {
		return explainCreate(err)
	}
	// The user the process runs as, names resolved from the image by containerd.
	user, runAs := [2]uint32{}, ""
	if sp, err := ctr.Spec(ctx); err == nil && sp.Process != nil {
		user = [2]uint32{sp.Process.User.UID, sp.Process.User.GID}
		runAs = fmt.Sprintf("%d:%d", user[0], user[1])
	}
	if err := b.initVolumes(ctx, cl, *c, o, ref, img, user, idr); err != nil {
		b.discard(ctr)
		return err
	}
	var topts []containerd.NewTaskOpts
	if saved != nil { // create from a snapshot (D90): resume the checkpointed process instead of starting the image's
		if err := restoreCheck(ctx, ctr, saved, rt); err != nil {
			b.discard(ctr)
			return err
		}
		topts = append(topts, containerd.WithRestoreImagePath(b.checkpointDir(saved.ID)))
		b.sysLog(o.handle, "starting from checkpoint "+saved.ID)
	}
	return b.launch(ctx, o, cl, ctr, rt, logDir, func() string { return runAs }, topts...)
}

// launch runs a container's task and records it as started. runAs is asked once the task exists.
func (b *backend) launch(ctx context.Context, o *op, cl *containerd.Client, ctr containerd.Container, rt, logDir string, runAs func() string, topts ...containerd.NewTaskOpts) error {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		b.discard(ctr)
		return fmt.Errorf("find this binary for the logging driver: %w", err)
	}
	if o.gpu != nil {
		if err := b.gpus().Starts(ctx, o.handle); err != nil {
			b.discard(ctr)
			return err
		}
	}
	begun := b.starting(o.handle, o.spec.GetNetwork().GetNetnsPath())
	failed := func(err error) error {
		if err = b.startFailed(o.handle, begun, err); o.gpu != nil {
			err = b.gpus().Explain(err)
		}
		return err
	}
	task, err := ctr.NewTask(ctx, cio.BinaryIO(exe, map[string]string{LogDriverArg: logDir}), topts...)
	if err != nil {
		b.discard(ctr)
		return failed(err)
	}
	user := runAs()
	if o.gpu != nil {
		err = b.gpus().Seen(int(task.Pid()), o.handle)
	}
	if err == nil {
		err = task.Start(ctx)
	}
	if err != nil {
		b.dropTask(ctx, cl, ctr, task)
		b.discard(ctr)
		return failed(err)
	}
	b.giveSwap(ctx, ctr, o.spec.GetResources())
	_, _ = ctr.SetLabels(context.WithoutCancel(ctx), map[string]string{labelStarted: strconv.FormatInt(time.Now().UnixMilli(), 10), labelRunAs: user})
	b.sysLog(o.handle, fmt.Sprintf("started (pid %d, runtime %s)", task.Pid(), filepath.Base(rt)))
	b.startProbe(o.handle, o.spec)
	return nil
}

var reStaleRemap = regexp.MustCompile(`snapshot "([^"]+-remap)": already exists`)

// staleRemap is the key of the "-remap" snapshot err says already exists ("": another error).
func staleRemap(err error) string {
	if err == nil || !errdefs.IsAlreadyExists(err) {
		return ""
	}
	if m := reStaleRemap.FindStringSubmatch(err.Error()); m != nil {
		return m[1]
	}
	return ""
}

// remapLocks serializes remapped-snapshot creation per ID range base.
var remapLocks sync.Map

func (b *backend) discard(ctr containerd.Container) {
	_ = ctr.Delete(context.WithoutCancel(b.ctx), containerd.WithSnapshotCleanup)
}

// starting tells the flavor a task is about to be created in netns, and returns when.
func (b *backend) starting(handle, netns string) time.Time {
	if b.fl.Starting != nil {
		for _, l := range b.fl.Starting(handle, netns) {
			b.sysLog(handle, l)
		}
	}
	return time.Now()
}

// startFailed explains a task that was not created or did not start, adding
// what the flavor's runtime logged about it to the workload's log.
func (b *backend) startFailed(handle string, since time.Time, err error) error {
	err = explainCreate(err)
	if b.fl.StartFailed == nil {
		return err
	}
	lines, out := b.fl.StartFailed(handle, since, err)
	for _, l := range lines {
		b.sysLog(handle, l)
	}
	return out
}

func explainCreate(err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "no space left"):
		return fmt.Errorf("the disk is full: %w. Free space (kild agent images prune) and redeploy", err)
	case strings.Contains(msg, "executable file not found") || strings.Contains(msg, "no such file or directory") && strings.Contains(msg, "exec"):
		return fmt.Errorf("the start command was not found in the image: %w. Check the custom start command or the image's entrypoint", err)
	case strings.Contains(msg, "permission denied") && strings.Contains(msg, "exec"):
		return fmt.Errorf("the start command is not executable for the workload's user: %w", err)
	}
	return err
}

// openVolume is what the volume driver wrote about a volume, or an error when
// it is closed (D356): its data moved to another machine or has not arrived
// whole, so it must not be written here, whether leases are checked or not. A
// folder made by hand has no meta.json, and an empty Meta.
func openVolume(root, id string) (*dir.Meta, error) {
	m, err := dir.ReadMeta(root, id)
	if errors.Is(err, fs.ErrNotExist) {
		return &dir.Meta{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("volume %s: %w", id, err)
	}
	return m, m.ClosedErr()
}

// leaseHeld checks that a volume is attached to this workload (single writer).
func leaseHeld(meta *dir.Meta, workload string, m *containerv1.Mount) error {
	l := meta.Lease
	if l != nil && l.WorkloadID == workload && l.Generation == m.LeaseGeneration {
		return nil
	}
	holder := "nobody"
	if l != nil {
		holder = fmt.Sprintf("workload %s (generation %d)", l.WorkloadID, l.Generation)
	}
	return fmt.Errorf("volume %s is leased to %s, not to this workload with generation %d: attach it to %s first (single writer)",
		m.VolumeId, holder, m.LeaseGeneration, workload)
}

func hostsFile(host string) []byte {
	return []byte("127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\n127.0.1.1\t" + host + "\n")
}

// resolvConf is nil without DNS servers: the image keeps its own.
func resolvConf(n *containerv1.NetworkJoin) []byte {
	if len(n.GetDnsServers()) == 0 {
		return nil
	}
	var sb strings.Builder
	for _, s := range n.DnsServers {
		sb.WriteString("nameserver " + s + "\n")
	}
	if len(n.DnsSearch) > 0 {
		sb.WriteString("search " + strings.Join(n.DnsSearch, " ") + "\n")
	}
	return []byte(sb.String())
}

func checkNetns(np string, roots []string) error {
	if _, ok := netnsAllowed(np, roots); !ok {
		return fmt.Errorf("network namespace %s is outside the allowed directories", np)
	}
	if _, err := os.Stat(np); err != nil {
		return fmt.Errorf("network namespace %s is missing: attach the workload to its network (kild.network.v1 Attach) first: %w", np, err)
	}
	return nil
}

// prepareMounts resolves volumes (inside the v/dir root only, with a valid
// lease), writes file mounts and network files, and returns bind mounts.
func (b *backend) prepareMounts(o *op, c Config, idr *idRange) ([]bindMount, error) {
	var binds []bindMount
	shift := uint32(0)
	if idr != nil {
		shift = idr.Base
	}
	for i, m := range o.spec.Mounts {
		if !dir.ValidID(m.VolumeId) {
			return nil, fmt.Errorf("mount %d: %q is not a volume id", i, m.VolumeId)
		}
		root := volumeRootFor(c, m.VolumeId) // v/dir's, or one of volumeRoots (v/nfs, D92)
		data := dir.DataPath(root, m.VolumeId)
		for _, p := range []string{filepath.Dir(data), data} {
			st, err := os.Lstat(p)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				return nil, fmt.Errorf("volume %s does not exist under %s: create it with the volume driver first. A v/nfs volume? Add its mount point to volumeRoots in this backend's settings", m.VolumeId, strings.Join(allVolumeRoots(c), ", "))
			case err != nil:
				return nil, err
			case !st.IsDir() || st.Mode()&fs.ModeSymlink != 0:
				return nil, fmt.Errorf("volume %s: %s is not a plain directory; refusing to mount it", m.VolumeId, p)
			}
		}
		meta, err := openVolume(root, m.VolumeId)
		if err != nil {
			return nil, err
		}
		if c.RequireLease {
			if err := leaseHeld(meta, o.spec.WorkloadId, m); err != nil {
				return nil, err
			}
		}
		if idr != nil {
			if err := dir.WriteIDs(filepath.Dir(data), idr.Base); err != nil { // before: a copy to another machine needs it
				return nil, fmt.Errorf("volume %s: note the owner ids of its files: %w", m.VolumeId, err)
			}
			if err := shiftOwnership(data, idr.Base, c.IDBase); err != nil {
				return nil, fmt.Errorf("volume %s: give the workload's user namespace ownership: %w", m.VolumeId, err)
			}
		}
		binds = append(binds, bindMount{Source: data, Dest: path.Clean(m.Path), ReadOnly: m.ReadOnly})
	}

	fdir := filepath.Join(b.env.StateDir, "files", o.handle)
	if err := os.RemoveAll(fdir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(fdir, 0o711); err != nil {
		return nil, err
	}
	write := func(name string, content []byte, mode os.FileMode, uid, gid uint32) (string, error) {
		p := filepath.Join(fdir, name)
		if err := os.WriteFile(p, content, mode); err != nil {
			return "", err
		}
		if err := os.Chmod(p, mode); err != nil { // WriteFile's mode is masked by the umask
			return "", err
		}
		return p, chown(p, uid+shift, gid+shift)
	}
	for i, f := range o.spec.Files {
		mode := os.FileMode(f.Mode & 0o7777)
		if mode == 0 {
			mode = 0o644
		}
		p, err := write("f"+strconv.Itoa(i), f.Content, mode, f.Uid, f.Gid)
		if err != nil {
			return nil, fmt.Errorf("file mount %s: %w", f.Path, err)
		}
		binds = append(binds, bindMount{Source: p, Dest: path.Clean(f.Path), ReadOnly: true})
	}
	n := o.spec.GetNetwork()
	host := n.GetHostname()
	if host == "" {
		host = o.handle
	}
	p, err := write("hosts", hostsFile(host), 0o644, 0, 0)
	if err != nil {
		return nil, err
	}
	binds = append(binds, bindMount{Source: p, Dest: "/etc/hosts", ReadOnly: true})
	if conf := resolvConf(n); conf != nil {
		p, err := write("resolv.conf", conf, 0o644, 0, 0)
		if err != nil {
			return nil, err
		}
		binds = append(binds, bindMount{Source: p, Dest: "/etc/resolv.conf", ReadOnly: true})
	}
	if np := n.GetNetnsPath(); np != "" {
		if err := checkNetns(np, c.NetnsRoots); err != nil {
			return nil, err
		}
	}
	return binds, nil
}

// remove kills and deletes a workload's task and container. Missing parts are fine.
func (b *backend) remove(ctx context.Context, handle string, all bool) error {
	cl, err := b.conn()
	if err != nil {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	b.mu.Lock()
	if p := b.probes[handle]; p != nil {
		p.stop()
		delete(b.probes, handle)
	}
	delete(b.stopping, handle)
	delete(b.samples, handle)
	b.mu.Unlock()
	b.looks.Delete(handle)
	ctr, err := b.load(ctx, cl, handle)
	if errdefs.IsNotFound(err) {
		if b.fl.VM != nil {
			b.fl.VM.Remove(handle)
		}
		return nil
	}
	if err != nil {
		return err
	}
	info, _ := ctr.Info(ctx, containerd.WithoutRefreshedMetadata)
	labels := info.Labels
	ns := b.cfg.Get().Namespace
	if task, err := ctr.Task(ctx, nil); err == nil {
		if running, err := b.taskEnd(cl, task, info).end(ctx); err != nil {
			return taskLeft(handle, ns, running, err)
		}
	}
	// A shim that died leaves the runtime's state behind, and the next start of this workload would find its id taken.
	if err := b.runtimeDelete(ctx, info, handle); err != nil {
		b.env.Logger.Warn("clearing the runtime's state of a deleted workload", "handle", handle, "err", err)
	}
	if err := ctr.Delete(ctx, containerd.WithSnapshotCleanup); err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("containerd could not delete the container %s: %w. Remove it on the host with `sudo ctr -n %s containers delete %s`, then try again", handle, err, ns, handle)
	}
	if all {
		if d := labels[labelLogDir]; d != "" && strings.HasPrefix(d, filepath.Join(b.env.StateDir, "logs")) {
			_ = os.RemoveAll(d)
		}
		_ = os.RemoveAll(filepath.Join(b.env.StateDir, "files", handle))
	}
	if b.fl.VM != nil {
		b.fl.VM.Remove(handle)
	}
	return nil
}

// taskLeft explains a task that could not be deleted, with the command for the host.
func taskLeft(handle, ns string, running bool, err error) error {
	if errors.Is(err, errHangs) { // a kill by hand changes nothing, and would keep gVisor's shim busy
		return fmt.Errorf("%s cannot be deleted yet: %w", handle, err)
	}
	if running {
		return fmt.Errorf("containerd could not kill the task of %s: %w. Its process is stuck: kill it on the host with `sudo ctr -n %s tasks kill --signal SIGKILL --all %s`, then delete it here again",
			handle, err, ns, handle)
	}
	return fmt.Errorf("containerd could not delete the task of %s, which is not running or cannot be read: %w. Delete it on the host with `sudo ctr -n %s tasks delete %s`, then delete it here again",
		handle, err, ns, handle)
}

// resumeApplies restarts applies persisted by a previous run.
func (b *backend) resumeApplies(ctx context.Context) {
	entries, _ := os.ReadDir(filepath.Join(b.env.StateDir, "applies"))
	for _, e := range entries {
		handle, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		data, err := os.ReadFile(filepath.Join(b.env.StateDir, "applies", e.Name()))
		if err != nil {
			continue
		}
		var p persistedOp
		spec := &containerv1.WorkloadSpec{}
		if json.Unmarshal(data, &p) != nil || protojson.Unmarshal(p.Spec, spec) != nil || handleFor(spec.WorkloadId) != handle {
			_ = os.Remove(filepath.Join(b.env.StateDir, "applies", e.Name()))
			continue
		}
		if p.Failed {
			b.mu.Lock()
			b.ops[handle] = &op{handle: handle, spec: spec, hash: specHash(spec), state: containerv1.WorkloadState_WORKLOAD_STATE_FAILED,
				message: p.Message, createdMs: p.CreatedMs, cancel: func() {}, done: closed()}
			b.mu.Unlock()
			continue
		}
		if cl, err := b.conn(); err == nil { // crashed after the start but before forgetting the op
			if ctr, err := b.load(ctx, cl, handle); err == nil {
				if l, _ := ctr.Labels(ctx); l[labelHash] == specHash(spec) && l[labelStarted] != "" {
					_ = os.Remove(filepath.Join(b.env.StateDir, "applies", e.Name()))
					continue
				}
			}
		}
		b.env.Logger.Info("resuming apply", "handle", handle)
		b.startOp(handle, spec, specHash(spec), p.CreatedMs, nil, nil, p.Login) // the image's own registry has every layer
	}
}

func closed() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}
