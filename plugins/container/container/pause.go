package container

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	containerd "github.com/containerd/containerd/v2/client"

	"github.com/lu2000luk/kild/core/gpu"
	"github.com/lu2000luk/kild/core/hostmem"
	"github.com/lu2000luk/kild/core/telemetry/cgroup"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Pause and Unpause (D466): containerd freezes the workload's cgroup. The
// kernel goes on answering for it on the network, so its connections stay and
// what arrives is kept until it goes on (sockets.go).

// labelPaused is on a workload that is to be held, and since when. It is
// written before the pause and removed after the end of it, so whatever stands
// still by our hand is known as that after a crash too.
const labelPaused = "kild.paused-ms"

// noPause says why this backend cannot hold a workload ("": it can).
func (b *backend) noPause() string {
	switch {
	case b.fl.NoPause != "":
		return b.fl.NoPause
	case runtime.GOOS != "linux":
		return "it needs Linux (the cgroup v2 freezer)"
	}
	return ""
}

// pauseLock lets one call at a time hold a workload or let it go on.
func (b *backend) pauseLock(handle string) (unlock func()) {
	h := fnv.New32a()
	_, _ = h.Write([]byte(handle))
	mu := &b.pausing[h.Sum32()%uint32(len(b.pausing))] // strangers share one now and then: a pause takes milliseconds
	mu.Lock()
	return mu.Unlock
}

func (b *backend) Pause(ctx context.Context, req *connect.Request[containerv1.PauseRequest]) (*connect.Response[containerv1.PauseResponse], error) {
	if why := b.noPause(); why != "" {
		return nil, connect.NewError(connect.CodeUnimplemented, fmt.Errorf("%s does not pause workloads: %s", b.id(), why))
	}
	h := req.Msg.Handle
	ctx, cancel := detached(ctx)
	defer cancel()
	defer b.pauseLock(h)()
	ctr, t, err := b.task(ctx, h)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, errNotRunning(h)
	}
	b.mu.Lock()
	ends := b.stopping[h]
	b.mu.Unlock()
	if ends { // it would never see the signal
		return nil, errNotRunning(h)
	}
	if b.beingSaved(h) {
		return nil, connect.NewError(connect.CodeAborted, fmt.Errorf("workload %s is still being saved or restored. Ask again in a moment", h))
	}
	st, err := t.Status(ctx)
	if err != nil {
		return nil, unreadable(h, err)
	}
	labels, err := ctr.Labels(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if labels[gpu.Label] != "" { // it would keep its card and all that is in the card's memory
		return nil, connect.NewError(connect.CodeUnimplemented, fmt.Errorf("workload %s has a GPU, which nobody else gets while it is paused", h))
	}
	held := st.Status == containerd.Paused
	if !held {
		if st.Status != containerd.Running || labelMs(labels, labelStarted) == 0 {
			return nil, errNotRunning(h)
		}
		if b.commanded(h) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("workload %s is not at rest: a command runs in it", h))
		}
		if err := b.atRest(h, t.Pid(), time.Duration(req.Msg.QuietMs)*time.Millisecond); err != nil {
			return nil, err
		}
	}
	if !held || labels[labelPaused] == "" {
		if _, err := ctr.SetLabels(ctx, map[string]string{labelPaused: strconv.FormatInt(time.Now().UnixMilli(), 10)}); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("note down that workload %s is paused: %w", h, err))
		}
	}
	if !held {
		if err := t.Pause(ctx); err != nil {
			if st, serr := t.Status(ctx); serr != nil || st.Status != containerd.Paused {
				return nil, connect.NewError(connect.CodeInternal, errors.Join(fmt.Errorf("containerd could not pause workload %s: %w", h, err), b.thaw(ctx, ctr, t, true)))
			}
		}
	}
	b.looks.Delete(h)
	// What came between the look and the freeze would wait for nobody.
	if err := b.atRest(h, t.Pid(), 0); err != nil {
		if terr := b.thaw(ctx, ctr, t, true); terr != nil {
			return nil, connect.NewError(connect.CodeInternal, terr)
		}
		return nil, err
	}
	b.mu.Lock()
	if p := b.probes[h]; p != nil { // nothing can answer a check now
		p.stop()
		delete(b.probes, h)
	}
	b.mu.Unlock()
	if !held {
		b.sysLog(h, "paused while its service sleeps")
	}
	if ctr, _, err = b.task(ctx, h); err != nil { // the one from before does not know its new label
		return nil, err
	}
	w, err := b.describe(ctx, ctr)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	b.broadcast(containerv1.EventType_EVENT_TYPE_STATE, w)
	return connect.NewResponse(&containerv1.PauseResponse{Workload: w}), nil
}

func (b *backend) Unpause(ctx context.Context, req *connect.Request[containerv1.UnpauseRequest]) (*connect.Response[containerv1.UnpauseResponse], error) {
	ctx, cancel := detached(ctx)
	defer cancel()
	ctr, t, err := b.task(ctx, req.Msg.Handle)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, errNotRunning(req.Msg.Handle)
	}
	if err := b.goOn(ctx, ctr, t, true); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if req.Msg.ReadAhead > 0 {
		go b.readAhead(ctr, req.Msg.ReadAhead)
	}
	w, err := b.describe(ctx, ctr)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if w.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
		return nil, errNotRunning(req.Msg.Handle)
	}
	b.broadcast(containerv1.EventType_EVENT_TYPE_STATE, w)
	return connect.NewResponse(&containerv1.UnpauseResponse{Workload: w}), nil
}

// readAhead has the memory of a workload that goes on read back from swap, as far as half of the room
// on this machine goes: more could push out what others need. Those that go on together share that.
func (b *backend) readAhead(ctr containerd.Container, most uint64) {
	if b.fl.VM != nil {
		return
	}
	ctx, cancel := context.WithTimeout(b.ctx, time.Minute)
	defer cancel()
	h, err := hostmem.Read("/proc")
	if err != nil {
		return
	}
	spec, err := ctr.Spec(ctx)
	if err != nil || spec.Linux == nil || strings.Trim(spec.Linux.CgroupsPath, "/") == "" {
		return
	}
	b.mu.Lock()
	room := h.Room(0) / 2
	most = min(most, room-min(room, b.ahead))
	b.ahead += most
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.ahead -= most
	}()
	if err := cgroup.BringBack(ctx, spec.Linux.CgroupsPath, most); err != nil {
		b.env.Logger.Debug("a workload's memory comes back from swap as it is used", "workload", ctr.ID(), "err", err)
	}
}

// goOn lets a workload go on that stands still, whoever paused it: what ends or
// changes it comes too late otherwise, or never. probe: it is to serve again.
func (b *backend) goOn(ctx context.Context, ctr containerd.Container, t containerd.Task, probe bool) error {
	h := ctr.ID()
	defer b.pauseLock(h)()
	if b.beingSaved(h) {
		return nil // containerd paused it, and lets it go on itself
	}
	labels, err := ctr.Labels(ctx)
	if err != nil {
		return err
	}
	noted := labels[labelPaused] != ""
	if err := b.thaw(ctx, ctr, t, noted); err != nil {
		return err
	}
	if probe && noted {
		if info, err := ctr.Info(ctx, containerd.WithoutRefreshedMetadata); err == nil {
			b.startProbe(h, specOf(info))
		}
	}
	return nil
}

// thaw resumes a paused task and forgets the pause, when one was noted down.
// The caller has the pauseLock.
func (b *backend) thaw(ctx context.Context, ctr containerd.Container, t containerd.Task, noted bool) error {
	frozen := func() (bool, error) {
		st, err := t.Status(ctx)
		return st.Status == containerd.Paused || st.Status == containerd.Pausing, err
	}
	if yes, err := frozen(); err != nil {
		if !noted {
			return nil // a dead runtime, most likely: nothing to let go on
		}
		return fmt.Errorf("the state of workload %s cannot be read: %w", ctr.ID(), err)
	} else if yes {
		if rerr := t.Resume(ctx); rerr != nil {
			if yes, err := frozen(); yes || err != nil {
				return fmt.Errorf("containerd could not let workload %s go on: %w. On its machine: sudo ctr -n %s tasks resume %s", ctr.ID(), rerr, b.cfg.Get().Namespace, ctr.ID())
			}
		}
		b.sysLog(ctr.ID(), "goes on after a pause")
	}
	b.looks.Delete(ctr.ID())
	if !noted {
		return nil
	}
	_, err := ctr.SetLabels(ctx, map[string]string{labelPaused: ""})
	return err
}

// listPaused is what labelPaused is on: containerd picks them, no other workload is read.
func (b *backend) listPaused(ctx context.Context, labels map[string]string) ([]*containerv1.Workload, error) {
	cl, err := b.conn()
	if err != nil {
		return nil, err
	}
	cs, err := cl.Containers(ctx, b.managedFilter()+`,labels."`+labelPaused+`"`)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("containerd did not list the paused workloads: %w", err))
	}
	var out []*containerv1.Workload
	for _, c := range cs {
		if w := b.read(ctx, c); w != nil {
			out = append(out, w)
		}
	}
	return matching(out, labels), nil
}

// command notes that one runs inside a workload, until done: whoever started it (a
// terminal, a dump, a health check) would wait for one that stands still.
func (b *backend) command(handle string) (done func()) {
	add := func(n int) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.commands == nil {
			b.commands = map[string]int{}
		}
		if b.commands[handle] += n; b.commands[handle] <= 0 {
			delete(b.commands, handle)
		}
	}
	unlock := b.pauseLock(handle) // a pause that is under way ends first, and the command is refused then
	add(1)
	unlock()
	return func() { add(-1) }
}

func (b *backend) commanded(handle string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.commands[handle] > 0
}

func (b *backend) beingSaved(handle string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, yes := b.saving[handle]
	return yes
}

// atRest is an error while somebody waits for the workload, or used it within quiet.
func (b *backend) atRest(handle string, pid uint32, quiet time.Duration) error {
	socks, err := sockets(pid)
	if err != nil { // who waits cannot be seen: not now, and not later
		return connect.NewError(connect.CodeInternal, fmt.Errorf("workload %s cannot be paused: %w", handle, err))
	}
	if why := busy(socks, quiet); why != "" {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("workload %s is not at rest: %s", handle, why))
	}
	return nil
}

// look is what the last look at a paused workload's sockets found.
type look struct {
	net     string // /proc/<pid>/net/dev
	settled bool   // it had not moved since the look before
	wanted  bool
}

// wanted: somebody waits for a paused workload. It is asked every second, and
// a look walks the kernel's whole table of connections, so nothing is looked
// at again while the workload's network counters stand still. They count a
// packet a moment before its socket has it, hence the second look.
func (b *backend) wanted(handle string, pid uint32) bool {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/net/dev", pid)) // as it is, so that lo counts too
	net := string(raw)
	last, _ := b.looks.Load(handle)
	l, had := last.(look)
	same := had && err == nil && l.net == net
	if same && l.settled {
		return l.wanted
	}
	socks, err := sockets(pid)
	l = look{net: net, settled: same, wanted: err != nil || anyWaiting(socks)}
	if err != nil {
		b.env.Logger.Warn("who waits for a paused workload cannot be seen, so it is woken", "handle", handle, "err", err)
	}
	b.looks.Store(handle, l)
	return l.wanted
}
