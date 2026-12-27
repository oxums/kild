package kvm

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/container/vmnet"
)

// ---- what a specification may say ----

const (
	maxCloudInit = 512 << 10 // Incus takes requests of 1 MiB
	maxKeys      = 100
	maxLabel     = 4096
	gib          = 1 << 30
)

// check says what is wrong with a specification. made: the machine is there,
// so the parts that are only read when it is made do not matter.
func (b *backend) check(ctx context.Context, spec *containerv1.WorkloadSpec, made bool) (*image, []*componentv1.FieldError) {
	var errs []*componentv1.FieldError
	bad := func(path, code, format string, a ...any) {
		errs = append(errs, &componentv1.FieldError{Path: path, Code: code, Message: fmt.Sprintf(format, a...)})
	}
	v := spec.GetVm()
	if v == nil {
		bad("/vm", "required", "c/kvm runs virtual machines only, and this is a service. Choose another backend for it: c/container, or c/microvm to give it a kernel of its own")
		return nil, errs
	}
	if !workloadPattern.MatchString(spec.WorkloadId) {
		bad("/workload_id", "format", "the workload id %q has characters that a machine's name cannot have", vmnet.Printable(spec.WorkloadId, 80))
	}
	for _, k := range slices.Sorted(maps.Keys(spec.Labels)) {
		switch {
		case !labelPattern.MatchString(k):
			bad("/labels", "format", "the label %q has a name that Incus cannot keep: letters, digits, '.', '_', '/' and '-', at most 128", vmnet.Printable(k, 80))
		case len(spec.Labels[k]) > maxLabel || strings.ContainsAny(spec.Labels[k], "\x00\n\r"):
			bad("/labels", "format", "the label %s is longer than %d characters, or has more than one line", k, maxLabel)
		}
	}
	if a := spec.Architecture; a != 0 && a != archOf(b.arch) {
		bad("/architecture", "unsupported", "a virtual machine runs on the server's own processor architecture (%s) only. Remove the architecture setting", b.arch)
	}
	if m := spec.GetResources().GetMemoryBytes(); m != 0 && m < 64<<20 {
		bad("/resources/memory_bytes", "minimum", "a virtual machine needs at least 64 MiB of memory for its system")
	}
	if len(spec.Mounts) > 0 || len(spec.Files) > 0 {
		bad("/mounts", "unsupported", "a virtual machine takes no volumes and no mounted files. It has a disk of its own; copy files with scp")
	}
	if n := spec.GetNetwork(); n.GetNetnsPath() != "" {
		if clean := path.Clean(n.NetnsPath); !path.IsAbs(n.NetnsPath) || path.Base(clean) == ".." || !slices.ContainsFunc(b.cfg.Get().NetnsRoots, func(r string) bool { return path.Dir(clean) == path.Clean(r) }) {
			bad("/network/netns_path", "forbidden", "the network namespace %q is not directly in one of netnsRoots (%s), where the network component makes them", vmnet.Printable(n.NetnsPath, 200), strings.Join(b.cfg.Get().NetnsRoots, ", "))
		}
		if _, err := joinOf(n); err != nil {
			bad("/network/dns_servers", "format", "%s", err)
		}
	}
	if made || v.MustExist {
		return nil, errs
	}
	if !aliasPattern.MatchString(v.Image) {
		bad("/vm/image", "format", "%q is not the name of a system. They look like debian/13/cloud. `kild vm images` lists them", vmnet.Printable(v.Image, 80))
		return nil, errs
	}
	errs = append(errs, checkFirst(v)...)
	list, err := b.images.get(ctx, b.cfg.Get(), b.arch)
	if err != nil {
		bad("/vm/image", "unavailable", "%s", text(err))
		return nil, errs
	}
	img := find(list, v.Image)
	switch {
	case img == nil:
		bad("/vm/image", "unknown", "%s has no system %s for this server's processor (%s). Systems leave the list when their maker stops caring for them. `kild vm images` lists what there is", b.cfg.Get().ImageRemote, v.Image, b.arch)
	case !img.CloudInit && (v.CloudInit != "" || len(v.SshKeys) > 0 || v.StaticAddress):
		what := "SSH keys, cloud-init and a static address are"
		bad("/vm/image", "no_cloud_init", "%s put into a system by cloud-init, and %s does not have it. Take %s, or remove them", what, v.Image, cloudOf(list, img))
	}
	return img, errs
}

// checkFirst looks at what cloud-init reads on the first start.
func checkFirst(v *containerv1.VmSpec) (errs []*componentv1.FieldError) {
	bad := func(path, code, format string, a ...any) {
		errs = append(errs, &componentv1.FieldError{Path: path, Code: code, Message: fmt.Sprintf(format, a...)})
	}
	if len(v.CloudInit) > maxCloudInit {
		bad("/vm/cloud_init", "maximum", "the cloud-init text is larger than %d KiB. Put the large parts on a server, and have it fetch them (#include, or runcmd with curl)", maxCloudInit>>10)
	}
	if len(v.SshKeys) > maxKeys {
		bad("/vm/ssh_keys", "maximum", "there are more than %d SSH keys", maxKeys)
	}
	for i, k := range v.SshKeys {
		if err := sshKey(k); err != nil {
			bad(fmt.Sprintf("/vm/ssh_keys/%d", i), "format", "SSH key %d is not one (%v). It is one line, as in a .pub file: ssh-ed25519 AAAA… you@laptop", i+1, err)
		}
	}
	return errs
}

// cloudOf names the same system with cloud-init.
func cloudOf(list []image, img *image) string {
	for _, i := range list {
		if i.CloudInit && i.Os == img.Os && i.Release == img.Release {
			return i.Alias
		}
	}
	return "one whose name ends in /cloud"
}

func (b *backend) Validate(ctx context.Context, req *connect.Request[containerv1.ValidateRequest]) (*connect.Response[containerv1.ValidateResponse], error) {
	made := false
	if cl := b.cl.Load(); cl != nil && req.Msg.Spec.GetVm() != nil {
		in, _, err := b.get(ctx, cl, handleOf(req.Msg.Spec.WorkloadId))
		made = err == nil && !in.neverRan()
	}
	_, errs := b.check(ctx, req.Msg.Spec, made)
	return connect.NewResponse(&containerv1.ValidateResponse{Diagnostics: &componentv1.Diagnostics{Errors: errs}}), nil
}

// refusal is check's answer as Apply's error.
func refusal(errs []*componentv1.FieldError) error {
	if len(errs) == 0 {
		return nil
	}
	code, all := connect.CodeInvalidArgument, make([]string, len(errs))
	for i, e := range errs {
		all[i] = e.Message
		if e.Code == "unavailable" {
			code = connect.CodeUnavailable
		}
	}
	return connect.NewError(code, errors.New(strings.Join(all, ". ")))
}

// ---- making a machine ----

// making is a machine that is being made, or could not be. It is kept in
// memory: after a restart of the agent, resume goes on from what Incus has.
type making struct {
	spec    *containerv1.WorkloadSpec // without cloud-init
	state   containerv1.WorkloadState
	message string
	pull    *containerv1.ImagePull
	at      int64
	cancel  context.CancelFunc
	done    chan struct{}
	off     bool // stopped meanwhile: leave it off
	retired int64
}

func (mk *making) failed() bool { return mk.state == containerv1.WorkloadState_WORKLOAD_STATE_FAILED }

// workload needs the backend's lock.
func (mk *making) workload(handle string) *containerv1.Workload {
	w := &containerv1.Workload{Handle: handle, WorkloadId: mk.spec.WorkloadId, State: mk.state, Message: mk.message, CreatedAtMs: mk.at, Spec: proto.Clone(mk.spec).(*containerv1.WorkloadSpec),
		Vm: &containerv1.VmStatus{RetiredAtMs: mk.retired}}
	// There is no disk yet, and after a failure no system either: the next try
	// may have another. Saying one would make the core hold on to it.
	if !mk.failed() {
		w.Vm.Image = mk.spec.GetVm().GetImage()
	}
	if mk.pull != nil {
		w.Pull = proto.Clone(mk.pull).(*containerv1.ImagePull)
	}
	return w
}

func (b *backend) Apply(ctx context.Context, req *connect.Request[containerv1.ApplyRequest]) (*connect.Response[containerv1.ApplyResponse], error) {
	spec := req.Msg.Spec
	if spec == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no specification was given"))
	}
	cl, err := b.conn()
	if err != nil {
		return nil, err
	}
	w, err := b.apply(ctx, cl, spec)
	if err != nil {
		return nil, answer(err)
	}
	return connect.NewResponse(&containerv1.ApplyResponse{Workload: w}), nil
}

func (b *backend) apply(ctx context.Context, cl *client, spec *containerv1.WorkloadSpec) (*containerv1.Workload, error) {
	if _, errs := b.check(ctx, spec, true); len(errs) > 0 { // before the id is used for anything
		return nil, refusal(errs)
	}
	handle := handleOf(spec.WorkloadId)
	unlock, err := b.lock(ctx, handle)
	if err != nil {
		return nil, err
	}
	defer unlock()
	ctx, cancel := b.detached(ctx) // half a change is worse than one that nobody waits for
	defer cancel()
	b.mu.Lock()
	mk := b.making[handle]
	if mk != nil && !mk.failed() { // what differs is changed when it is made
		mk.spec, mk.off, mk.retired = shown(spec), false, 0
		w := mk.workload(handle)
		b.mu.Unlock()
		return w, nil
	}
	b.mu.Unlock()

	in, m, err := b.get(ctx, cl, handle)
	switch {
	case err != nil && !isMissing(err):
		return nil, err
	case err != nil && in != nil:
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("Incus has an instance %s in the project %s that Kild did not make, and Kild leaves it alone. Rename or delete it with Incus' own tools, then deploy again", handle, cl.project)) //nolint:staticcheck // a name
	case err == nil && (m.Ready || !in.neverRan()):
		// Made, and never started: it may take what was corrected since. One from a
		// backup has nothing here, and cloud-init must not run over its system.
		if in.neverRan() && in.Config[keyVendorData]+in.Config[keyUserData] != "" {
			if errs := checkFirst(spec.Vm); len(errs) > 0 {
				return nil, refusal(errs)
			}
			m.Pristine, m.UserData, m.VendorData, m.NetConfig = true, spec.Vm.CloudInit, vendorData(spec.Vm.SshKeys, hostOf(spec)), in.Config[keyNetConfig]
		}
		b.forget(handle)
		return b.change(ctx, cl, in, m, spec)
	}
	if spec.Vm.MustExist && in == nil && mk == nil { // one that could not be made was listed, but never had anything on it
		return nil, noMachine(handle)
	}
	spec = proto.Clone(spec).(*containerv1.WorkloadSpec)
	spec.Vm.MustExist = false
	img, errs := b.check(ctx, spec, false)
	if len(errs) > 0 {
		return nil, refusal(errs)
	}
	return b.begin(handle, spec, func(ctx context.Context, mk *making) error { return b.create(ctx, cl, handle, spec, img, mk) }), nil
}

// hostOf is the name that the machine's system gets, or "".
func hostOf(spec *containerv1.WorkloadSpec) string {
	if j, _ := joinOf(spec.Network); j != nil {
		return j.Hostname
	}
	return ""
}

// shown is a specification without what may be secret.
func shown(spec *containerv1.WorkloadSpec) *containerv1.WorkloadSpec {
	s := proto.Clone(spec).(*containerv1.WorkloadSpec)
	s.Vm.CloudInit = ""
	return s
}

// forget drops a failed attempt.
func (b *backend) forget(handle string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if mk := b.making[handle]; mk != nil && mk.failed() {
		delete(b.making, handle)
	}
}

// begin makes a machine in the background.
func (b *backend) begin(handle string, spec *containerv1.WorkloadSpec, work func(context.Context, *making) error) *containerv1.Workload {
	limit := mins(b.cfg.Get().MakeTimeout)
	ctx, cancel := context.WithTimeout(b.ctx, limit)
	mk := &making{spec: shown(spec), state: containerv1.WorkloadState_WORKLOAD_STATE_CREATING, message: "Preparing", at: time.Now().UnixMilli(), cancel: cancel, done: make(chan struct{})}
	b.mu.Lock()
	if old := b.making[handle]; old != nil && !old.failed() {
		defer b.mu.Unlock()
		cancel()
		return old.workload(handle)
	}
	b.making[handle] = mk
	w := mk.workload(handle)
	b.mu.Unlock()
	b.tell(w, true)
	go func() {
		defer close(mk.done)
		defer cancel()
		err := work(ctx, mk)
		if b.ctx.Err() != nil {
			return // it goes on in Incus, and resume finds it
		}
		if err == nil {
			err = b.finish(ctx, handle, mk)
		}
		b.mu.Lock()
		if err == nil || b.making[handle] != mk || errors.Is(err, errDeleted) {
			b.mu.Unlock()
			return
		}
		why := text(err)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			why = fmt.Sprintf("Making the machine took longer than %s, and was given up. Deploy again: what was downloaded of the system is kept once it is complete. A slow connection needs a higher makeTimeout in %s", limit.Round(time.Second), settingsAt)
		}
		mk.state, mk.message = containerv1.WorkloadState_WORKLOAD_STATE_FAILED, why
		if p := mk.pull; p != nil && p.Phase != "done" {
			p.Phase, p.Error, p.FinishedAtMs = "failed", why, time.Now().UnixMilli()
		}
		w := mk.workload(handle)
		b.mu.Unlock()
		b.log(handle, "It could not be made: "+why)
		b.tell(w, true)
	}()
	return w
}

var errDeleted = errors.New("deleted while it was made")

func (b *backend) progress(handle string, mk *making, message string, pull *containerv1.ImagePull) {
	b.mu.Lock()
	if b.making[handle] != mk || mk.failed() {
		b.mu.Unlock()
		return
	}
	mk.message = message
	if pull != nil {
		mk.pull = pull
	}
	w := mk.workload(handle)
	b.mu.Unlock()
	b.tell(w, false)
}

// create asks Incus for the machine and waits until it is there, off.
func (b *backend) create(ctx context.Context, cl *client, handle string, spec *containerv1.WorkloadSpec, img *image, mk *making) error {
	if err := b.ensureProject(ctx, cl); err != nil {
		return err
	}
	c := b.cfg.Get()
	pool, err := findPool(ctx, cl, c.StoragePool)
	if err != nil {
		return err
	}
	// What an earlier try left. It never ran, so there is nothing of anybody on it.
	if in, _, err := b.get(ctx, cl, handle); err == nil {
		if !in.neverRan() {
			return errors.New("the machine is there after all. Deploy again")
		}
		if op, err := cl.find(ctx, handle, "creating instance"); err != nil {
			return err
		} else if op != nil { // Incus is still at it, from before the agent was restarted
			return b.awaitCreate(ctx, cl, handle, img.Alias, op.ID, img.SizeBytes, mk)
		}
		if err := cl.run(ctx, http.MethodDelete, cl.instanceURL(nil, handle), nil); err != nil && !isCode(err, http.StatusNotFound) {
			return err
		}
	} else if !isMissing(err) {
		return err
	}
	// The download, and the disk it unpacks to, which is about three times as large.
	if err := b.room(ctx, cl, pool.Name, pool.Driver, 4*img.SizeBytes, "this system"); err != nil {
		return err
	}

	m := &machine{Handle: handle, Workload: spec.WorkloadId, Image: img.Alias, Labels: spec.Labels, Pool: pool.Name, Static: spec.Vm.StaticAddress,
		CPUs: c.Processors, Memory: c.MemoryMiB << 20, Disk: c.DiskGiB * gib, NoSecureBoot: img.noSecureBoot, AgentDrive: img.agentDrive, UserData: spec.Vm.CloudInit}
	b.size(m, spec)
	if spec.Vm.DiskBytes > 0 {
		m.Disk = spec.Vm.DiskBytes
	}
	if m.Net, err = joinOf(spec.Network); err != nil {
		return err
	}
	if m.Net != nil {
		l, err := b.net.Look(ctx, m.Net.Netns)
		if err != nil {
			return err
		}
		m.MTU = l.MTU
		if m.Static {
			if !l.address().IsValid() {
				return errors.New("the environment's network gave the machine no IPv4 address to write into it. Deploy it again")
			}
			m.NetConfig = networkConfig(macOf(handle), l, m.Net.DNS)
		}
	}
	if img.CloudInit {
		m.VendorData = vendorData(spec.Vm.SshKeys, hostOf(spec))
	}
	pull := &containerv1.ImagePull{Ref: img.Alias, Phase: "resolving", StartedAtMs: time.Now().UnixMilli()}
	b.progress(handle, mk, "Getting "+img.Alias, pull)
	b.log(handle, fmt.Sprintf("Making it from %s, with its disk (%d GiB) in the storage pool %s", img.Alias, m.Disk/gib, pool.Name))
	op, err := cl.call(ctx, http.MethodPost, cl.url(nil, "instances"), map[string]any{
		"name": handle, "type": typeVM, "profiles": []string{}, "start": false, "config": m.applied().config(), "devices": m.devices(),
		"source": map[string]string{"type": "image", "mode": "pull", "protocol": "simplestreams", "server": strings.TrimSuffix(c.ImageRemote, "/"), "alias": img.Alias},
	}, nil)
	if err != nil {
		return err
	}
	if op == nil {
		return errors.New("incus answered without saying that it makes the machine")
	}
	return b.awaitCreate(ctx, cl, handle, img.Alias, op.ID, img.SizeBytes, mk)
}

// size takes processors and memory from a specification that has them.
func (b *backend) size(m *machine, spec *containerv1.WorkloadSpec) {
	if n := spec.GetResources().GetCpuMillis(); n > 0 {
		m.CPUs = (uint64(n) + 999) / 1000
	}
	if n := spec.GetResources().GetMemoryBytes(); n > 0 {
		m.Memory = min(n, math.MaxInt64)
	}
}

var percent = regexp.MustCompile(`([0-9]{1,3})%`)

// awaitCreate shows how far Incus is until the machine is there.
func (b *backend) awaitCreate(ctx context.Context, cl *client, handle, alias, op string, size uint64, mk *making) error {
	started, downloading := time.Now().UnixMilli(), false
	show := func(phase string, now uint64, message string) {
		p := &containerv1.ImagePull{Ref: alias, Phase: phase, StartedAtMs: started, Cached: phase == "done" && !downloading}
		if downloading {
			p.Layers = []*containerv1.PullLayer{{Id: "disk", Status: phase, Current: now, Total: size}}
		}
		if phase == "done" {
			p.FinishedAtMs = time.Now().UnixMilli()
		}
		b.progress(handle, mk, message, p)
	}
	_, err := cl.wait(ctx, op, func(o *operation) {
		for k, v := range o.Metadata {
			s, _ := v.(string)
			switch {
			case strings.HasSuffix(k, "download_progress") || k == "download_progress":
				downloading = true
				n := uint64(0)
				if m := percent.FindStringSubmatch(s); m != nil {
					n, _ = strconv.ParseUint(m[1], 10, 64)
				}
				show("downloading", size/100*min(n, 100), fmt.Sprintf("Downloading %s: %s", alias, vmnet.Printable(strings.TrimPrefix(s, "rootfs: "), 60)))
				return
			case strings.HasSuffix(k, "_progress"):
				show("extracting", size, "Writing its disk: "+vmnet.Printable(s, 60))
				return
			}
		}
	})
	if errors.Is(err, errGone) { // Incus was restarted: the machine itself says how that went
		if in, _, gerr := b.get(ctx, cl, handle); gerr == nil && in.StatusCode == statusStopped {
			err = errors.New("Incus was restarted while it made this machine, and what there was of it cannot be used. Deploy again") //nolint:staticcheck // a name
		}
	}
	if err != nil {
		if ctx.Err() != nil && b.ctx.Err() == nil { // given up here: not left to go on there
			stop, cancel := context.WithTimeout(b.ctx, cl.timeout)
			defer cancel()
			_, _ = cl.call(stop, http.MethodDelete, cl.url(nil, "operations", op), nil, nil)
		}
		return err
	}
	show("done", size, "Its disk is made")
	return nil
}

// find looks for the newest operation on an instance that does what desc says, in lower case. nil: there is none.
func (c *client) find(ctx context.Context, name, desc string) (*operation, error) {
	var by map[string][]*operation
	if _, err := c.call(ctx, http.MethodGet, c.url(url.Values{"recursion": {"1"}}, "operations"), nil, &by); err != nil {
		return nil, err
	}
	var found *operation
	for _, ops := range by {
		for _, op := range ops {
			on := slices.ContainsFunc(op.Resources["instances"], func(r string) bool { return path.Base(strings.SplitN(r, "?", 2)[0]) == name })
			if on && strings.Contains(strings.ToLower(op.Desc), desc) && (found == nil || op.CreatedAt.After(found.CreatedAt)) {
				found = op
			}
		}
	}
	return found, nil
}

// resume goes on with a machine that an earlier run of this component began.
// Without an operation there is nothing to wait for: its page says what to do,
// and the next Apply removes the rest and makes it again.
func (b *backend) resume(ctx context.Context, cl *client, handle string) {
	unlock, err := b.lock(ctx, handle)
	if err != nil {
		return
	}
	defer unlock()
	in, m, err := b.get(ctx, cl, handle)
	if err != nil || m.Ready || !in.neverRan() {
		return // it was made since the list was read
	}
	op, err := cl.find(ctx, handle, "creating instance")
	if err != nil {
		return
	}
	if op == nil {
		if w := b.describe(in, m); !b.known(w) {
			b.tell(w, false)
		}
		return
	}
	spec := &containerv1.WorkloadSpec{WorkloadId: m.Workload, Labels: m.Labels, Resources: &containerv1.Resources{CpuMillis: uint32(min(m.CPUs, 1<<20) * 1000), MemoryBytes: m.Memory}, //nolint:gosec // capped
		Vm: &containerv1.VmSpec{Image: m.Image, DiskBytes: m.Disk, StaticAddress: m.Static}}
	if m.Net != nil {
		spec.Network = &containerv1.NetworkJoin{NetnsPath: m.Net.Netns, DnsServers: m.Net.DNS, Hostname: m.Net.Hostname}
	}
	b.log(m.Handle, "Kild's agent was restarted, and goes on making it")
	b.begin(m.Handle, spec, func(ctx context.Context, mk *making) error {
		return b.awaitCreate(ctx, cl, m.Handle, m.Image, op.ID, 0, mk)
	})
}

// finish marks a machine as made, gives it what was asked for meanwhile, and starts it.
func (b *backend) finish(ctx context.Context, handle string, mk *making) error {
	cl, err := b.conn()
	if err != nil {
		return err
	}
	unlock, err := b.lock(ctx, handle)
	if err != nil {
		return err
	}
	defer unlock()
	in, m, err := b.get(ctx, cl, handle)
	if err != nil {
		return err
	}
	b.mu.Lock()
	if b.making[handle] != mk { // Delete was faster
		b.mu.Unlock()
		return errDeleted
	}
	off, retired, spec := mk.off, mk.retired, mk.spec
	b.mu.Unlock()
	m.Ready = true
	if off {
		m.Stop, m.Retired = stopAsked, retired
		if err := b.save(ctx, cl, in, m); err != nil {
			return err
		}
	} else {
		if err := b.save(ctx, cl, in, m); err != nil { // before its first start: from then on nothing removes it
			return err
		}
		if in, m, err = b.get(ctx, cl, handle); err != nil {
			return err
		}
		if _, err := b.change(ctx, cl, in, m, spec); err != nil {
			return err
		}
	}
	b.mu.Lock()
	if b.making[handle] == mk {
		delete(b.making, handle)
	}
	b.mu.Unlock()
	if w, err := b.one(ctx, cl, handle); err == nil {
		b.tell(w, true)
	}
	return nil
}

// ---- changing a machine ----

// ignored: the system did not shut down. Nothing was changed, and it runs on.
func (b *backend) ignored(waited time.Duration) error {
	return connect.NewError(connect.CodeAborted, fmt.Errorf("the system in this machine did not shut down within %s of being asked, and runs on. Nothing was changed. "+
		"Shut it down from inside, on the console or over SSH, and try again. A system that needs longer: raise stopTimeout in %s. Or force it off, which is like pulling the plug", waited.Round(time.Second), settingsAt))
}

// change makes a machine what a specification says, and starts it. A machine
// that cannot be changed is left as it was. It needs the lock.
func (b *backend) change(ctx context.Context, cl *client, in *instance, was *machine, spec *containerv1.WorkloadSpec) (*containerv1.Workload, error) {
	if in.StatusCode == statusError {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("its process does not answer Incus, which cannot say whether it runs, and Kild starts no second one on the same disk. Nothing was changed. Use Force off in its menu, then deploy again. Incus says more with: sudo incus info --project %s --show-log %s", cl.project, was.Handle))
	}
	if was.Restoring != "" && !in.on() {
		return nil, halfRestored(was)
	}
	m := was.clone()
	m.Labels, m.Retired, m.Stop, m.Restoring, m.Ready = maps.Clone(spec.Labels), 0, "", "", true
	b.size(m, spec)
	if want := spec.Vm.DiskBytes; want > 0 {
		switch {
		case was.Disk == 0:
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("Kild cannot read how large the machine's disk is (%q), so it does not change it. Set it in bytes: sudo incus config device set --project %s %s root size=%d", in.Devices["root"]["size"], cl.project, m.Handle, want)) //nolint:staticcheck // a name
		case want < was.Disk:
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("the disk has %s and cannot become smaller (%s was asked for): the end of it would be cut off with what is on it. Nothing was changed. Set the size back to at least %d bytes. To have a smaller one, make a second machine and copy your files", inGiB(was.Disk), inGiB(want), was.Disk))
		}
		m.Disk = want
	}
	var err error
	if m.Net, err = joinOf(spec.Network); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	from := ""
	if was.Net != nil && m.Net != nil && was.Net.Netns != m.Net.Netns {
		from = was.Net.Netns
	}
	if m.Net != nil {
		if _, err := b.net.Look(ctx, m.Net.Netns); err != nil {
			return nil, err
		}
	}

	restart := false
	if in.on() {
		restart = m.CPUs != was.CPUs || m.Memory != was.Memory
		if !restart && m.Net != nil && errors.Is(b.join(ctx, m, from), errNoTap) {
			restart = true // only a start makes the card again
		}
	}
	if restart {
		b.log(m.Handle, "Shutting it down for its new size")
		if err := b.shutdown(ctx, cl, m.Handle, secs(b.cfg.Get().StopTimeout)); err != nil {
			return nil, err
		}
		if in, _, err = b.get(ctx, cl, m.Handle); err != nil {
			return nil, err
		}
	}
	if !in.on() && m.Net != nil {
		if l, err := b.net.Look(ctx, m.Net.Netns); err == nil {
			m.MTU = l.MTU
		}
	}
	if m.Disk > was.Disk {
		b.log(m.Handle, fmt.Sprintf("Its disk grows from %s to %s", inGiB(was.Disk), inGiB(m.Disk)))
	}
	if err := b.save(ctx, cl, in, m); err != nil {
		if restart { // back to how it ran
			if serr := b.start(ctx, cl, was); serr != nil {
				b.log(m.Handle, "It could not be started again: "+text(serr))
			}
		}
		return nil, err
	}
	if !in.on() {
		if err := b.start(ctx, cl, m); err != nil {
			if restart && b.back(ctx, cl, was, m.Disk) {
				return nil, connect.NewError(connect.CodeOf(answer(err)), errors.New(join(text(err), "It runs again with the processors and memory it had")))
			}
			return nil, err
		}
	}
	if in, m, err = b.get(ctx, cl, m.Handle); err != nil {
		return nil, err
	}
	b.mu.Lock()
	_, busy := b.making[m.Handle]
	b.mu.Unlock()
	w := b.describe(in, m)
	if !busy {
		b.tell(w, true)
	}
	return w, nil
}

// back starts a machine again as it ran, after its new size did not start.
// Only its disk keeps the new size.
func (b *backend) back(ctx context.Context, cl *client, was *machine, disk uint64) bool {
	in, _, err := b.get(ctx, cl, was.Handle)
	if err != nil || !in.off() {
		return false
	}
	m := was.clone()
	m.Disk, m.Stop = disk, ""
	if err = b.save(ctx, cl, in, m); err == nil {
		err = b.start(ctx, cl, m)
	}
	if err != nil {
		b.log(m.Handle, "It could not be started again with its old size: "+text(err))
	}
	return err == nil
}

func inGiB(n uint64) string {
	return strconv.FormatFloat(float64(n)/gib, 'f', -1, 64) + " GiB"
}

// start turns a machine on and puts it into its network.
func (b *backend) start(ctx context.Context, cl *client, m *machine) error {
	b.mu.Lock()
	delete(b.died, m.Handle)
	b.mu.Unlock()
	netns := ""
	if m.Net != nil {
		netns = m.Net.Netns
	}
	b.unwire(ctx, m.Handle, netns)
	wait, cancel := context.WithTimeout(ctx, secs(b.cfg.Get().StartTimeout))
	defer cancel()
	err := cl.run(wait, http.MethodPut, cl.instanceURL(nil, m.Handle, "state"), map[string]any{"action": "start", "timeout": -1})
	if err != nil && wait.Err() != nil && ctx.Err() == nil {
		err = connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("Incus did not start the machine within %s, and may still be at it. What it does: sudo incus info --project %s --show-log %s. A slow server needs a higher startTimeout in %s", secs(b.cfg.Get().StartTimeout), cl.project, m.Handle, settingsAt)) //nolint:staticcheck // a name
	}
	if err != nil && !strings.Contains(strings.ToLower(err.Error()), "already running") {
		b.log(m.Handle, "It did not start: "+text(err))
		return err
	}
	b.mu.Lock()
	delete(b.ours, m.Handle)
	b.mu.Unlock()
	b.log(m.Handle, "Started")
	_ = b.join(ctx, m, "") // what goes wrong is noted on the machine, which runs
	return nil
}

// shutdown asks the system to shut down. One that does not is left running.
func (b *backend) shutdown(ctx context.Context, cl *client, handle string, wait time.Duration) error {
	return b.powerOff(ctx, cl, handle, wait, false)
}

func (b *backend) powerOff(ctx context.Context, cl *client, handle string, wait time.Duration, force bool) (err error) {
	defer func() {
		if err == nil { // else the shutdown is taken for one from inside when the start after it fails
			b.mu.Lock()
			b.ours[handle] = true
			b.mu.Unlock()
		}
	}()
	limit, cancel := context.WithTimeout(ctx, wait+secs(b.cfg.Get().StartTimeout))
	defer cancel()
	err = cl.run(limit, http.MethodPut, cl.instanceURL(nil, handle, "state"), map[string]any{"action": "stop", "timeout": int(math.Ceil(wait.Seconds())), "force": force})
	if err == nil {
		return nil
	}
	// Whatever the operation says, what counts is whether it is off.
	in, _, gerr := b.get(ctx, cl, handle)
	switch {
	case gerr != nil:
		return gerr
	case in.off():
		return nil
	case !force && in.StatusCode == statusError:
		return connect.NewError(connect.CodeAborted, errors.New("the machine cannot be asked to shut down: its process does not answer Incus. Nothing was changed. Force it off, which is like pulling the plug, and start it again"))
	case force || isDown(err) || errors.Is(err, errGone):
		return err
	case strings.Contains(err.Error(), "deadline exceeded") || strings.Contains(strings.ToLower(err.Error()), "failed shutting down"):
		return b.ignored(wait)
	}
	return err
}
