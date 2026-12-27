package kvm

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/container/vmnet"
)

// What there is: machines as workloads, and the following of Incus' events.

var handlePattern = regexp.MustCompile(`^kild-[0-9a-f]{16}$`)

func noMachine(handle string) error {
	return connect.NewError(connect.CodeNotFound, fmt.Errorf("there is no machine %s in Incus. See what is there with `sudo incus list --all-projects`", handle))
}

// get reads a machine. An instance that Kild did not make is not there, as far as this component goes.
func (b *backend) get(ctx context.Context, cl *client, handle string) (*instance, *machine, error) {
	if !handlePattern.MatchString(handle) {
		return nil, nil, noMachine(handle)
	}
	in, err := cl.instance(ctx, handle)
	if isCode(err, http.StatusNotFound) {
		return nil, nil, noMachine(handle)
	}
	if err != nil {
		return nil, nil, err
	}
	m, ok := read(in)
	if !ok {
		return in, nil, noMachine(handle)
	}
	return in, m, nil
}

// instance reads one instance with its state and snapshots, or without them
// when Incus cannot read those now (its storage is away, for one).
func (c *client) instance(ctx context.Context, name string) (*instance, error) {
	var in instance
	_, err := c.call(ctx, http.MethodGet, c.url(url.Values{"recursion": {"1"}}, "instances", name), nil, &in)
	var refused *apiError
	if err == nil || !errors.As(err, &refused) || refused.Code == http.StatusNotFound {
		return &in, err
	}
	in = instance{}
	if _, bare := c.call(ctx, http.MethodGet, c.url(nil, "instances", name), nil, &in); bare != nil {
		return nil, err
	}
	in.unread = refused.Msg
	return &in, nil
}

func isMissing(err error) bool { return connect.CodeOf(err) == connect.CodeNotFound }

// all reads every instance of the project. depth 2 is with state and snapshots.
func (b *backend) all(ctx context.Context, cl *client, depth string) ([]*instance, error) {
	var ins []*instance
	_, err := cl.call(ctx, http.MethodGet, cl.url(url.Values{"recursion": {depth}}, "instances"), nil, &ins)
	if isCode(err, http.StatusNotFound) || err != nil && strings.Contains(err.Error(), "Project not found") {
		return nil, nil // no project, no machines: somebody deleted it, and follow or create makes it again
	}
	if err != nil {
		return nil, err
	}
	// Of an instance that it cannot read, Incus lists the name and nothing else
	// (cmd/incusd/instances_get.go). Such a machine is there, and not deleted.
	//
	// One that cannot be read by itself either is shown as it last was, so that
	// it does not hide the others.
	//
	// shortcut: one that was never read since this component started fails the
	// whole list, because leaving it out would say that it is gone. Keep what was
	// read on disk if Incus clusters, where a member can be away for long, are supported.
	out := ins[:0]
	for _, in := range ins {
		if in.StatusCode == statusError && len(in.Config) == 0 && handlePattern.MatchString(in.Name) {
			name := in.Name
			if in, err = cl.instance(ctx, name); isCode(err, http.StatusNotFound) {
				continue
			} else if err != nil {
				b.mu.Lock()
				old := b.last[name]
				b.mu.Unlock()
				if old == nil || isDown(err) {
					return nil, err
				}
				c := *old
				c.StatusCode, c.State, c.Snapshots, c.unread = statusError, nil, nil, text(err)
				in = &c
			}
		}
		out = append(out, in)
	}
	b.mu.Lock()
	for _, in := range out {
		if in.unread == "" {
			b.last[in.Name] = in
		}
	}
	b.mu.Unlock()
	return out, nil
}

// describe is a machine as the core sees it.
func (b *backend) describe(in *instance, m *machine) *containerv1.Workload {
	if w := b.unmade(m.Handle); w != nil {
		return w
	}
	w := &containerv1.Workload{Handle: m.Handle, WorkloadId: m.Workload, CreatedAtMs: in.CreatedAt.UnixMilli(),
		Spec: &containerv1.WorkloadSpec{WorkloadId: m.Workload, Labels: maps.Clone(m.Labels),
			Resources: &containerv1.Resources{CpuMillis: uint32(min(m.CPUs, 1<<20) * 1000), MemoryBytes: m.Memory}, //nolint:gosec // capped
			Vm:        &containerv1.VmSpec{Image: m.Image, DiskBytes: m.Disk, StaticAddress: m.Static}},            // never cloud-init: it may hold secrets
		Vm: &containerv1.VmStatus{Image: m.Image, DiskBytes: m.Disk, RetiredAtMs: m.Retired}}
	if m.Net != nil {
		w.Spec.Network = &containerv1.NetworkJoin{NetnsPath: m.Net.Netns, DnsServers: m.Net.DNS, Hostname: m.Net.Hostname}
	}
	if m.NoSecureBoot {
		w.Vm.FirmwareNote = "Secure Boot is off: this system's boot loader is not signed for it."
	}
	if in.LastUsedAt.Unix() > 0 {
		w.StartedAtMs = in.LastUsedAt.UnixMilli()
	}
	for _, s := range in.Snapshots {
		if strings.HasPrefix(s.Name, exportSnapshot) {
			continue
		}
		v := &containerv1.VmSnapshot{Name: s.Name, CreatedAtMs: s.CreatedAt.UnixMilli(), Clean: slices.Contains(m.Clean, s.Name)}
		if s.Size > 0 {
			v.SizeBytes = uint64(s.Size)
		}
		w.Vm.Snapshots = append(w.Vm.Snapshots, v)
	}
	slices.SortStableFunc(w.Vm.Snapshots, func(a, b *containerv1.VmSnapshot) int { return int(b.CreatedAtMs - a.CreatedAtMs) })
	if in.State != nil {
		if d := in.State.Disk["root"]; d.Usage > 0 {
			w.Vm.DiskUsedBytes = uint64(d.Usage)
		}
	}
	switch {
	case !m.Ready && in.neverRan():
		w.Vm.Image, w.Vm.DiskBytes = "", 0 // see making.workload
		w.State, w.Message = containerv1.WorkloadState_WORKLOAD_STATE_FAILED, "Kild's agent was restarted while this machine was being made, and what there was of it cannot be used. Nothing of yours was on it. Deploy again"
	case in.StatusCode == statusRunning, in.StatusCode == statusReady:
		w.State, w.Message = containerv1.WorkloadState_WORKLOAD_STATE_RUNNING, b.trouble(m)
	case in.StatusCode == statusFrozen:
		w.State = containerv1.WorkloadState_WORKLOAD_STATE_RUNNING
		w.Message = fmt.Sprintf("The machine is paused in Incus, so nothing in it goes on. Go on with: sudo incus resume --project %s %s", b.cfg.Get().Project, m.Handle)
	case in.StatusCode == statusStarting:
		w.State = containerv1.WorkloadState_WORKLOAD_STATE_STARTING
	case in.StatusCode == statusStopping:
		w.State = containerv1.WorkloadState_WORKLOAD_STATE_STOPPING
	case in.StatusCode == statusStopped:
		w.State = containerv1.WorkloadState_WORKLOAD_STATE_EXITED
		if m.Restoring != "" {
			w.Message = text(halfRestored(m))
		}
		switch m.Stop {
		case stopAsked, stopForced:
			w.Vm.StopReason = containerv1.VmStopReason_VM_STOP_REASON_ASKED
		case stopGuest:
			w.Vm.StopReason = containerv1.VmStopReason_VM_STOP_REASON_GUEST
		}
	default:
		// Not EXITED: QEMU does not answer Incus, and the machine may well run.
		w.Message = fmt.Sprintf("Incus cannot say how this machine is. Ask it: sudo incus info --project %s --show-log %s", b.cfg.Get().Project, m.Handle)
	}
	if in.unread != "" {
		w.Message = join(w.Message, "Incus cannot read all of this machine now ("+in.unread+"), so its snapshots are not shown. Look at the storage pool: sudo incus storage info "+m.Pool)
	}
	if w.State != containerv1.WorkloadState_WORKLOAD_STATE_FAILED {
		w.Message = join(w.Message, m.drift(in))
	}
	if in.on() && in.State != nil && in.State.Processes >= 0 {
		w.Vm.Agent = true
		w.Vm.CloudInit = b.cloudInit(m, in)
	}
	return w
}

// unmade is a machine that is being made, or could not be; nil: it is neither.
func (b *backend) unmade(handle string) *containerv1.Workload {
	b.mu.Lock()
	defer b.mu.Unlock()
	if mk := b.making[handle]; mk != nil {
		return mk.workload(handle)
	}
	return nil
}

// join puts two messages into one.
func join(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return strings.TrimSuffix(a, ".") + ". " + b
}

// one is a machine with everything that is known of it.
func (b *backend) one(ctx context.Context, cl *client, handle string) (*containerv1.Workload, error) {
	in, m, err := b.get(ctx, cl, handle)
	if w := b.unmade(handle); w != nil {
		return w, nil
	}
	if err != nil {
		return nil, err
	}
	return b.describe(in, m), nil
}

func (b *backend) list(ctx context.Context, labels map[string]string) ([]*containerv1.Workload, error) {
	cl, err := b.conn()
	if err != nil {
		return nil, err
	}
	ins, err := b.all(ctx, cl, "2")
	if err != nil {
		return nil, err // never an empty list: the machines are there, only not seen
	}
	by := map[string]*containerv1.Workload{}
	for _, in := range ins {
		if m, ok := read(in); ok {
			by[m.Handle] = b.describe(in, m)
		}
	}
	b.mu.Lock()
	for h, mk := range b.making {
		by[h] = mk.workload(h)
	}
	b.mu.Unlock()
	var out []*containerv1.Workload
	for _, h := range slices.Sorted(maps.Keys(by)) {
		if w := by[h]; !lacks(w.GetSpec().GetLabels(), labels) {
			out = append(out, w)
		}
	}
	return out, nil
}

func lacks(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return true
		}
	}
	return false
}

func (b *backend) List(ctx context.Context, req *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	ws, err := b.list(ctx, req.Msg.Labels)
	if err != nil {
		return nil, answer(err)
	}
	return connect.NewResponse(&containerv1.ListResponse{Workloads: ws}), nil
}

func (b *backend) Recover(ctx context.Context, _ *connect.Request[containerv1.RecoverRequest]) (*connect.Response[containerv1.RecoverResponse], error) {
	ws, err := b.list(ctx, nil)
	if err != nil {
		return nil, answer(err)
	}
	return connect.NewResponse(&containerv1.RecoverResponse{Workloads: ws}), nil
}

// ---- Watch ----

func (b *backend) Watch(ctx context.Context, req *connect.Request[containerv1.WatchRequest], stream *connect.ServerStream[containerv1.WatchResponse]) error {
	want := map[string]bool{}
	for _, h := range req.Msg.Handles {
		want[h] = true
	}
	ch := make(chan *containerv1.WatchResponse, 256)
	b.mu.Lock() // before the current state, so that nothing falls between
	b.watchers[ch] = want
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.watchers, ch)
		b.mu.Unlock()
	}()
	if req.Msg.IncludeCurrent {
		ws, err := b.list(ctx, nil)
		if err != nil {
			return answer(err)
		}
		for _, w := range ws {
			if len(want) == 0 || want[w.Handle] {
				if err := stream.Send(&containerv1.WatchResponse{Type: containerv1.EventType_EVENT_TYPE_STATE, Workload: w, TimeMs: time.Now().UnixMilli()}); err != nil {
					return err
				}
			}
		}
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-b.ctx.Done():
			return connect.NewError(connect.CodeUnavailable, errors.New("c/kvm is stopping"))
		case ev, ok := <-ch:
			if !ok {
				return connect.NewError(connect.CodeResourceExhausted, errors.New("watcher too slow; reconnect with include_current"))
			}
			if err := stream.Send(ev); err != nil {
				return err
			}
		}
	}
}

// sight is what of a machine is worth telling when it changes.
func sight(w *containerv1.Workload) string {
	v := w.GetVm()
	return fmt.Sprint(w.State, w.Message, v.GetStopReason(), v.GetAgent(), v.GetCloudInit().GetStatus(), len(v.GetSnapshots()))
}

func (b *backend) known(w *containerv1.Workload) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.seen[w.Handle] == sight(w)
}

// tell sends a machine's state to watchers. always: also when it is what they know.
func (b *backend) tell(w *containerv1.Workload, always bool) {
	typ := containerv1.EventType_EVENT_TYPE_STATE
	if w.State == containerv1.WorkloadState_WORKLOAD_STATE_EXITED {
		typ = containerv1.EventType_EVENT_TYPE_EXITED
	}
	now := sight(w)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.seen[w.Handle] == now && !always {
		return
	}
	b.seen[w.Handle] = now
	b.send(&containerv1.WatchResponse{Type: typ, Workload: w, TimeMs: time.Now().UnixMilli()})
}

// send needs b.mu. A watcher that cannot keep up is dropped, and told so.
func (b *backend) send(ev *containerv1.WatchResponse) {
	for ch, want := range b.watchers {
		if len(want) > 0 && !want[ev.Workload.Handle] {
			continue
		}
		select {
		case ch <- proto.Clone(ev).(*containerv1.WatchResponse):
		default:
			delete(b.watchers, ch)
			close(ch)
		}
	}
}

// gone forgets a deleted machine.
func (b *backend) gone(handle string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.seen[handle]; ok {
		b.send(&containerv1.WatchResponse{Type: containerv1.EventType_EVENT_TYPE_DELETED, Workload: &containerv1.Workload{Handle: handle}, TimeMs: time.Now().UnixMilli()})
	}
	delete(b.seen, handle)
	delete(b.inits, handle)
	delete(b.died, handle)
	delete(b.notes, handle)
	delete(b.ours, handle)
	delete(b.last, handle)
}

// ---- following Incus ----

type event struct {
	Type     string `json:"type"`
	Project  string `json:"project"`
	Metadata struct {
		// lifecycle
		Action string `json:"action"`
		Source string `json:"source"`
		// logging
		Message string            `json:"message"`
		Context map[string]string `json:"context"`
	} `json:"metadata"`
}

// watchIncus follows Incus until the component stops. Its events are not
// repeated, so everything is looked at again after each new connection.
func (b *backend) watchIncus(cl *client) {
	c := b.cfg.Get()
	down := false
	for b.ctx.Err() == nil {
		began := time.Now()
		err := b.follow(cl)
		if b.ctx.Err() != nil {
			return
		}
		if time.Since(began) > secs(c.EventRetry)+time.Second {
			down = false // it was there meanwhile
		}
		if !down { // once, and not every two seconds
			b.env.Logger.Warn("Kild does not hear from Incus right now; machines run on, and it asks again", "err", text(err))
		}
		down = true
		sleep(b.ctx, secs(c.EventRetry))
	}
}

func (b *backend) follow(cl *client) error {
	ctx, cancel := context.WithCancel(b.ctx)
	defer cancel()
	perr := b.ensureProject(ctx, cl) // first: of one that is not there, Incus has no events (404)
	ws, err := cl.socket(ctx, cl.url(url.Values{"type": {"lifecycle,logging"}}, "events"))
	if err != nil {
		return cmp.Or(perr, err)
	}
	defer func() { _ = ws.CloseNow() }()
	if perr != nil {
		b.env.Logger.Warn("Kild's project in Incus", "err", text(perr))
	}
	if info, _, err := b.look(ctx, cl); err == nil && info.Version != "" { // it may be another version than before
		b.mu.Lock()
		b.info = info
		b.mu.Unlock()
	}
	if err := b.sync(ctx, cl); err != nil {
		return err
	}
	go func() {
		for sleep(ctx, secs(b.cfg.Get().Reconcile)) {
			err := b.sync(ctx, cl)
			switch {
			case err == nil || ctx.Err() != nil:
			case isDown(err): // it hangs, and its events may never come again
				cancel()
			default:
				b.env.Logger.Warn("look at all machines", "err", text(err))
			}
		}
	}()
	for {
		_, data, err := ws.Read(ctx)
		if err != nil {
			return err
		}
		b.heard(ctx, cl, data)
	}
}

// heard acts on one event.
func (b *backend) heard(ctx context.Context, cl *client, data []byte) {
	var e event
	if json.Unmarshal(data, &e) != nil {
		return
	}
	if e.Type == "logging" {
		h, why := e.Metadata.Context["instance"], e.Metadata.Context
		switch {
		case why["project"] != cl.project || !handlePattern.MatchString(h):
		case e.Metadata.Message == "Instance stopped" && why["reason"] == "disconnect":
			// The only sign that QEMU ended by itself and not by a shutdown: both
			// give the event instance-shutdown, which comes after this line.
			b.mu.Lock()
			b.died[h] = time.Now()
			b.mu.Unlock()
		case e.Metadata.Message == "Failed to cleanly stop instance":
			// Such as a restart from inside of which only the first half worked: no
			// lifecycle event comes then. The machine is off without a reason, and
			// the core starts it again (superviseVM), as one whose process ended.
			if strings.Contains(why["err"], `busy running a "restart"`) {
				b.log(h, "It restarted from inside, and Incus left it off. That is a fault of some builds of Incus, which an update ends: https://github.com/lxc/incus/issues/4698")
			} else {
				b.log(h, "Incus failed while it went off or restarted: "+vmnet.Printable(why["err"], 500))
			}
		}
		return
	}
	u, err := url.Parse(e.Metadata.Source)
	if e.Type != "lifecycle" || err != nil || e.Project != "" && e.Project != cl.project {
		return
	}
	h, ok := strings.CutPrefix(u.Path, "/1.0/instances/")
	if h, _, _ = strings.Cut(h, "/"); !ok || !handlePattern.MatchString(h) {
		return
	}
	switch e.Metadata.Action {
	case "instance-started", "instance-restarted", "instance-stopped", "instance-shutdown", "instance-paused", "instance-resumed", "instance-deleted":
		go b.refresh(ctx, cl, h, e.Metadata.Action)
	}
}

// refresh looks at one machine, after an event (action) or without one. Whoever
// changes a machine holds its lock until the reason is written, so that what is
// seen here is the end of it.
func (b *backend) refresh(ctx context.Context, cl *client, handle, action string) {
	wait := ctx
	if action == "" { // somebody works on it, and will tell
		var cancel context.CancelFunc
		wait, cancel = context.WithTimeout(ctx, 10*time.Millisecond)
		defer cancel()
	}
	unlock, err := b.lock(wait, handle)
	if err != nil {
		return
	}
	defer unlock()
	in, m, err := b.get(ctx, cl, handle)
	// Incus tells of a shutdown before its own work on it ends, and says until
	// then that the machine runs (onStop and statusCode in driver_qemu.go).
	for n := 0; action == "instance-shutdown" && err == nil && in.on() && n < 20 && sleep(ctx, 100*time.Millisecond); n++ {
		in, m, err = b.get(ctx, cl, handle)
	}
	if isMissing(err) {
		b.unwire(ctx, handle, "")
		b.gone(handle)
		return
	}
	if err != nil {
		return
	}
	if err := b.settle(ctx, cl, in, m, action); err != nil {
		b.env.Logger.Warn("look at a machine", "machine", handle, "err", text(err))
	}
}

// settle makes what belongs to a machine fit to how Incus says it is: its
// network when it runs, its stop reason when it is off. It needs the lock.
func (b *backend) settle(ctx context.Context, cl *client, in *instance, m *machine, action string) error {
	b.mu.Lock()
	_, busy := b.making[m.Handle]
	at, died := b.died[m.Handle]
	ours := b.ours[m.Handle]
	if in.on() {
		if in.LastUsedAt.After(at) { // else it was read just before its process ended
			delete(b.died, m.Handle)
		}
		delete(b.ours, m.Handle)
	}
	b.mu.Unlock()
	if busy {
		return nil // whoever makes it does this too
	}
	var err error
	switch {
	case in.on():
		if action == "instance-restarted" {
			b.log(m.Handle, "Restarted from inside")
		}
		_ = b.join(ctx, m, "") // noted on the machine
	case in.StatusCode == statusStopped:
		netns := ""
		if m.Net != nil {
			netns = m.Net.Netns
		}
		if b.wire(m.Handle) != nil || action != "" {
			b.unwire(ctx, m.Handle, netns)
		}
		// Nobody writes a reason while the agent is down, and Incus does not keep
		// one. So a machine that was shut down from inside meanwhile is taken for
		// one that lost its power (UNSPECIFIED), and is started again.
		if action == "instance-shutdown" && m.Stop == "" && !ours {
			if died {
				b.log(m.Handle, "It went off by itself: its process ended")
			} else {
				// While the whole server goes off, Incus shuts its machines down and
				// refuses this note. They were not shut down from inside, and run
				// again when the server does.
				m.Stop = stopGuest
				if err = b.mark(ctx, cl, in, m); err != nil {
					m.Stop = ""
				} else {
					b.log(m.Handle, "Shut down from inside")
				}
			}
		}
	}
	b.tell(b.describe(in, m), false)
	return err
}

// save writes what changed of a machine.
func (b *backend) save(ctx context.Context, cl *client, in *instance, m *machine) error {
	return cl.patch(ctx, m.applied().change(in), m.Handle)
}

// mark writes Kild's notes on a machine and leaves its settings, which somebody
// may have changed: only a deployment puts those back.
func (b *backend) mark(ctx context.Context, cl *client, in *instance, m *machine) error {
	return cl.patch(ctx, m.marks(in), m.Handle)
}

func (c *client) patch(ctx context.Context, p *instancePatch, handle string) error {
	if p == nil {
		return nil
	}
	return c.run(ctx, http.MethodPatch, c.url(nil, "instances", handle), p)
}

// sync looks at every machine: after a start, a new connection, and from time to time.
func (b *backend) sync(ctx context.Context, cl *client) error {
	// Restarting nftables or firewalld removes everybody's rules.
	guard := b.net.Guard(ctx)
	b.mu.Lock()
	said := fmt.Sprint(b.unguarded) == fmt.Sprint(guard)
	b.unguarded = guard
	b.mu.Unlock()
	if guard != nil && !said { // once, and not at every look
		b.env.Logger.Warn("keep machines off this server's own network until they are in theirs", "err", guard)
	}
	ins, err := b.all(ctx, cl, "2")
	if err != nil {
		return err
	}
	there := map[string]bool{}
	for _, in := range ins {
		if in.temporary() {
			b.clean(ctx, cl, in)
			continue
		}
		m, ok := read(in)
		if !ok {
			continue
		}
		there[m.Handle] = true
		b.sweepSnapshots(ctx, cl, in)
		b.mu.Lock()
		_, busy := b.making[m.Handle]
		b.mu.Unlock()
		if busy {
			continue
		}
		if !m.Ready && in.neverRan() {
			b.resume(ctx, cl, m.Handle)
			continue
		}
		w := b.wire(m.Handle)
		joined := w != nil && w.Alive() && m.Net != nil && w.netns == m.Net.Netns
		if want := in.on() && m.Net != nil; joined != want || !b.known(b.describe(in, m)) {
			b.refresh(ctx, cl, m.Handle, "") // it may have changed since the list was made
		}
	}
	b.mu.Lock()
	var left []string
	for h := range b.seen {
		if !there[h] && b.making[h] == nil {
			left = append(left, h)
		}
	}
	b.mu.Unlock()
	for _, h := range left { // deleted with Incus' own tools, or made since the list was read
		b.refresh(ctx, cl, h, "")
	}
	return nil
}

// sweepSnapshots deletes what an earlier run of this component left of a backup
// that it was making. Such a snapshot keeps space, and is shown to nobody.
func (b *backend) sweepSnapshots(ctx context.Context, cl *client, in *instance) {
	for _, s := range in.Snapshots {
		b.mu.Lock()
		busy := b.busy[s.Name]
		b.mu.Unlock()
		if busy || !strings.HasPrefix(s.Name, exportSnapshot) {
			continue
		}
		func() {
			short, cancel := context.WithTimeout(ctx, 10*time.Millisecond) // as refresh: whoever works on it goes first
			defer cancel()
			unlock, err := b.lock(short, in.Name)
			if err != nil {
				return
			}
			defer unlock()
			ctx, cancel := context.WithTimeout(ctx, secs(b.cfg.Get().StartTimeout))
			defer cancel()
			if err := cl.run(ctx, http.MethodDelete, cl.instanceURL(nil, in.Name, "snapshots", s.Name), nil); err != nil && !isCode(err, http.StatusNotFound) {
				b.env.Logger.Warn("delete a backup's snapshot that was left", "machine", in.Name, "snapshot", s.Name, "err", text(err))
			}
		}()
	}
}

// clean deletes a temporary copy that an earlier run of this component left.
func (b *backend) clean(ctx context.Context, cl *client, in *instance) {
	b.mu.Lock()
	busy := b.busy[in.Name]
	b.mu.Unlock()
	if busy || in.StatusCode != statusStopped {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, secs(b.cfg.Get().StartTimeout)) // the machines wait for this
	defer cancel()
	if err := cl.run(ctx, http.MethodDelete, cl.url(nil, "instances", in.Name), nil); err != nil {
		b.env.Logger.Warn("delete a temporary copy that was left", "instance", in.Name, "err", text(err))
	}
}
