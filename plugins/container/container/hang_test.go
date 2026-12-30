package container

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/containerd/containerd/api/services/tasks/v1"
	"github.com/containerd/containerd/api/types/task"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/oci"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/lu2000luk/kild/core/gpu"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// nobody is a number no process has, so nothing here is really killed.
const nobody = 1 << 30

// shimLimit is how long this containerd waits for a state, 2 s in the real one.
const shimLimit = 60 * time.Millisecond

// hanging is a containerd whose one container does not end when it is killed, as
// one does not that waits for a card that failed. It ends when it is set to.
type hanging struct {
	tasks.TasksClient
	mu    sync.Mutex
	state task.Status
	pid   uint32        // nobody's, if 0
	limit int           // the backend's gpuTimeoutMs, 200 if 0
	dies  bool          // it does end on SIGKILL
	lost  bool          // the connection breaks during the next wait: somebody starts containerd again
	slow  time.Duration // how long its deletion takes after its end
	kills time.Duration // how long a kill of all its programs takes
	shim  chan struct{} // full while its shim is at work: that does one thing at a time, and answers nothing meanwhile
	asked []string
	store oneStore
}

// backend is one on this containerd, whose one container is k-x.
func (h *hanging) backend(t *testing.T, labels map[string]string) *backend {
	t.Helper()
	labels = maps.Clone(labels)
	labels[labelManaged], labels[labelStarted] = ID, "1"
	h.shim = make(chan struct{}, 1)
	h.store = oneStore{&listStore{has: map[string]containers.Container{"k-x": {ID: "k-x", Spec: &anypb.Any{}, Labels: labels}}}, &h.mu}
	return h.backendIn(t, &sdk.Env{StateDir: t.TempDir()})
}

// backendIn is one that starts, maybe again.
func (h *hanging) backendIn(t *testing.T, env *sdk.Env) *backend {
	t.Helper()
	b := newBackend(env)
	t.Cleanup(b.cancel)
	_, err := b.cfg.Set(fmt.Appendf(nil, `{"gpuTimeoutMs": %d}`, cmp.Or(h.limit, 200)))
	if err == nil {
		b.client, err = containerd.New("", containerd.WithServices(containerd.WithContainerStore(h.store), containerd.WithTaskClient(h)))
	}
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// withCard are the labels of a container that has a GPU.
var withCard = map[string]string{gpu.Label: "nvidia.com/gpu=GPU-1"}

// saidStuck counts how often the log of k-x says why it does not end.
func saidStuck(b *backend) (n int) {
	for _, l := range readWhole(filepath.Join(b.env.StateDir, "logs", "k-x", systemLog)) {
		if l.M == errHangs.Error() {
			n++
		}
	}
	return n
}

// removal is what the removal of k-x says. One that never came back would hold up
// the supervisor, and with it all services.
func removal(t *testing.T, b *backend) error {
	t.Helper()
	said := make(chan error, 1)
	go func() { said <- b.remove(t.Context(), "k-x", true) }()
	select {
	case err := <-said:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("its removal never comes back")
		return nil
	}
}

// stop sends k-x a signal, and the kill after a grace period.
func stop(t *testing.T, b *backend, graceMs uint32) {
	t.Helper()
	if _, err := b.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: "k-x", GracePeriodMs: graceMs})); err != nil {
		t.Fatal(err)
	}
}

func (h *hanging) set(s task.Status) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.state = s
}

// now is the container's state, and notes what somebody wanted of it.
func (h *hanging) now(asked ...string) task.Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.asked = append(h.asked, asked...)
	return h.state
}

// asks is what somebody wanted of it so far.
func (h *hanging) asks() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.asked)
}

// signals are the ones among them.
func (h *hanging) signals() string {
	return strings.Join(slices.DeleteFunc(h.asks(), func(a string) bool { return !strings.HasPrefix(a, "signal") }), ", ")
}

// killed waits until its grace period is over and it was sent SIGKILL.
func (h *hanging) killed(t *testing.T) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); h.signals() != "signal 15, signal 9"; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("its grace period is over, and it was sent %q", h.signals())
		}
	}
}

func (h *hanging) ended(asked ...string) bool {
	s := h.now(asked...)
	return s == task.Status_STOPPED || s == task.Status_UNKNOWN
}

// hold keeps the shim at work, once it is free or the caller gives up.
func (h *hanging) hold(ctx context.Context) error {
	select {
	case h.shim <- struct{}{}:
		return nil
	case <-ctx.Done():
		return status.Error(codes.DeadlineExceeded, "its time is over")
	}
}

func (h *hanging) free() { <-h.shim }

func (h *hanging) Get(ctx context.Context, _ *tasks.GetRequest, _ ...grpc.CallOption) (*tasks.GetResponse, error) {
	asked, cancel := context.WithTimeout(ctx, shimLimit)
	defer cancel()
	if err := h.hold(asked); err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		return &tasks.GetResponse{Process: &task.Process{ID: "k-x"}}, nil // its state is unknown, and so is its number
	}
	defer h.free()
	if h.now() == task.Status_UNKNOWN {
		return nil, status.Error(codes.NotFound, "no task")
	}
	return &tasks.GetResponse{Process: &task.Process{ID: "k-x", Pid: cmp.Or(h.pid, nobody), Status: h.now()}}, nil
}

func (h *hanging) Kill(ctx context.Context, r *tasks.KillRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	h.now(fmt.Sprintf("signal %d", r.Signal))
	if err := h.hold(ctx); err != nil {
		return nil, err
	}
	defer h.free()
	if h.ended() {
		return nil, status.Error(codes.NotFound, "process already finished")
	}
	if h.kills > 0 && r.All {
		select {
		case <-ctx.Done():
			return nil, status.Error(codes.DeadlineExceeded, "its time is over")
		case <-time.After(h.kills):
		}
	}
	if h.dies && r.Signal == 9 {
		h.set(task.Status_STOPPED)
	}
	return &emptypb.Empty{}, nil
}

// Wait is told how long the caller waits, like the real one, and says that the
// time is over as soon as it is: mostly before the caller's own timer has run.
func (h *hanging) Wait(ctx context.Context, _ *tasks.WaitRequest, _ ...grpc.CallOption) (*tasks.WaitResponse, error) {
	if h.lost {
		h.lost = false
		return nil, status.Error(codes.Unavailable, "connection closed")
	}
	end, limited := ctx.Deadline()
	for ended := h.ended("wait"); !ended; ended = h.ended() {
		switch left := time.Until(end); {
		case limited && left <= 0:
			return nil, status.Error(codes.DeadlineExceeded, "its time is over")
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case !limited || left > 20*time.Millisecond:
			time.Sleep(5 * time.Millisecond)
		}
	}
	return &tasks.WaitResponse{}, nil
}

func (h *hanging) Delete(ctx context.Context, _ *tasks.DeleteTaskRequest, _ ...grpc.CallOption) (*tasks.DeleteResponse, error) {
	if err := h.hold(ctx); err != nil {
		return nil, err
	}
	defer h.free()
	if !h.ended("delete") {
		return nil, status.Error(codes.FailedPrecondition, "it runs")
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(h.slow):
	}
	h.set(task.Status_UNKNOWN)
	return &tasks.DeleteResponse{}, nil
}

type oneStore struct {
	*listStore
	mu *sync.Mutex
}

func (s oneStore) Get(ctx context.Context, id string) (containers.Container, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listStore.Get(ctx, id)
}

func (s oneStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.has, id)
	return nil
}

func (s oneStore) Update(_ context.Context, c containers.Container, _ ...string) (containers.Container, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	has := s.has[c.ID]
	has.Labels = maps.Clone(has.Labels)
	maps.Copy(has.Labels, c.Labels)
	s.has[c.ID] = has
	return has, nil
}

// A container that does not end although it was killed is stopping until it has
// ended, also when Kild starts again. It is not ready for traffic meanwhile,
// whatever its last health was, its log says why, and nobody waits for it or sends
// it anything a second time, also when its shim says nothing for a moment. When its
// card comes back it ends like any other.
func TestContainerHangs(t *testing.T) {
	h := &hanging{state: task.Status_RUNNING}
	b := h.backend(t, withCard)
	b.probes["k-x"] = &prober{health: containerv1.Health_HEALTH_HEALTHY, cancel: func() {}}
	is := func(when string, want containerv1.WorkloadState) {
		t.Helper()
		ctr, err := b.load(t.Context(), b.client, "k-x")
		if err != nil {
			t.Fatal(err)
		}
		w, err := b.describe(t.Context(), ctr)
		if hangs := want == containerv1.WorkloadState_WORKLOAD_STATE_STOPPING; err != nil || w.State != want || (w.Message == errHangs.Error()) != hangs {
			t.Errorf("%s it is %v (%s), %v, want %v", when, w.GetState(), w.GetMessage(), err, want)
		}
	}
	is("before", containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)
	if err := b.ended(t.Context(), &op{handle: "k-x"}, gpu.NVIDIA, 50*time.Millisecond); err == nil || !strings.Contains(err.Error(), "did not end within 50ms. A card may hang") {
		t.Errorf("as the test container it says %v", err)
	}
	first := removal(t, b)
	if !errors.Is(first, errHangs) || !strings.HasPrefix(first.Error(), "k-x cannot be deleted yet: it was killed and does not end") {
		t.Fatalf("its removal says %v", first)
	}
	is("killed", containerv1.WorkloadState_WORKLOAD_STATE_STOPPING)
	b = h.backendIn(t, b.env)
	is("after a restart of Kild", containerv1.WorkloadState_WORKLOAD_STATE_STOPPING)

	before := h.asks()
	for _, busy := range []bool{false, true, false} {
		if busy {
			_ = h.hold(t.Context())
		}
		stop(t, b, 0)
		if again := removal(t, b); again == nil || again.Error() != first.Error() {
			t.Errorf("the next removal, its shim being busy: %v, says %v, the first %v", busy, again, first)
		}
		if busy {
			h.free()
		}
	}
	if got := h.asks(); !slices.Equal(got, before) {
		t.Errorf("after %v it was asked for %v", before, got[len(before):])
	}
	is("after its shim was busy", containerv1.WorkloadState_WORKLOAD_STATE_STOPPING)
	if n := saidStuck(b); n != 1 {
		t.Errorf("its log says %d times why it does not end", n)
	}

	h.set(task.Status_STOPPED)
	is("ended", containerv1.WorkloadState_WORKLOAD_STATE_EXITED)
	if err := removal(t, b); err != nil || len(h.store.has) != 0 {
		t.Errorf("its removal after that: %v, left are %v", err, h.store.has)
	}
}

// The connection to containerd breaks while a removal waits. Then nobody knows
// whether the container hangs: the removal comes back without saying so, and the
// next one finds out.
func TestLostWhileKilled(t *testing.T) {
	h := &hanging{state: task.Status_RUNNING, lost: true}
	b := h.backend(t, withCard)
	if err := removal(t, b); err == nil || errors.Is(err, errHangs) || !strings.Contains(err.Error(), "it is still running") || h.store.has["k-x"].Labels[labelHangs] != "" {
		t.Errorf("the first removal says %v, and the labels are %v", err, h.store.has["k-x"].Labels)
	}
	if err := removal(t, b); !errors.Is(err, errHangs) {
		t.Errorf("the second one says %v", err)
	}
}

// gVisor kills all of a sandbox only once every program in it stands still. One that
// hangs never does: the kill after the grace period does not return, and the shim
// answers nothing meanwhile. The removal waits for that kill, but not for ever, and
// sends none of its own, so that nothing keeps the shim busy again and again.
func TestShimHangs(t *testing.T) {
	h := &hanging{state: task.Status_RUNNING, kills: time.Hour}
	b := h.backend(t, withCard)
	stop(t, b, 1)
	h.killed(t)
	for i := range 2 {
		if err := removal(t, b); !errors.Is(err, errHangs) || saidStuck(b) != 1 {
			t.Errorf("removal %d says %v, and its log says %d times why", i+1, err, saidStuck(b))
		}
		stop(t, b, 1)
	}
	if got := h.signals(); got != "signal 15, signal 9" {
		t.Errorf("it was sent %q", got)
	}
}

// Containerd does not know the state of a container whose shim is at work for longer
// than it waits. A busy machine is enough for that, so it is no reason to send nothing:
// this one gets its signal and its kill, and only once each.
func TestShimSlow(t *testing.T) {
	for when, c := range map[string]struct {
		kills, stopped, over time.Duration // how long its shim is at work on the kill, before the signal, and when the grace period ends
	}{
		"for the kill": {kills: 5 * shimLimit},
		"for the first answer when it is stopped": {stopped: shimLimit * 3 / 2},
		"when it is stopped":                      {stopped: 5 * shimLimit},
		"when its grace period ends":              {over: 5 * shimLimit},
	} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			h := &hanging{state: task.Status_RUNNING, kills: c.kills, dies: true, limit: 10_000}
			b := h.backend(t, withCard)
			busy := func(d time.Duration) {
				if d > 0 {
					_ = h.hold(t.Context())
					time.AfterFunc(d, h.free)
				}
			}
			busy(c.stopped)
			stop(t, b, 1000) // long enough for the next line, also on a busy machine
			busy(c.over)
			h.killed(t)
			if err := removal(t, b); err != nil || len(h.store.has) != 0 || saidStuck(b) != 0 || h.signals() != "signal 15, signal 9" {
				t.Errorf("its removal says %v, left are %v, and it was sent %q", err, h.store.has, h.signals())
			}
		})
	}
}

// Somebody kills a container by hand. That has no limit, and until it is over the shim
// does nothing else. Whoever wants something of the container is told so in time, also
// if the time is shorter than containerd's own. A stop that did not get through leaves
// it as it was. After the kill by hand it goes away like any other.
func TestKillFromOutside(t *testing.T) {
	h := &hanging{state: task.Status_RUNNING, dies: true, limit: 50}
	b := h.backend(t, withCard)
	b.probes["k-x"] = &prober{health: containerv1.Health_HEALTH_UNHEALTHY, cancel: func() {}}
	_ = h.hold(t.Context())
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if _, err := b.Signal(ctx, connect.NewRequest(&containerv1.SignalRequest{Handle: "k-x", Signal: "SIGHUP"})); err == nil || !strings.Contains(err.Error(), "SIGHUP did not reach the container within 50ms") {
		t.Errorf("a signal says %v", err)
	}
	if _, err := b.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: "k-x"})); err == nil || !strings.Contains(err.Error(), "SIGTERM did not reach the container within 50ms") {
		t.Errorf("a stop says %v", err)
	}
	h.free()
	ctr, err := b.load(ctx, b.client, "k-x")
	if err != nil {
		t.Fatal(err)
	}
	if w, err := b.describe(ctx, ctr); err != nil || w.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING || w.Health != containerv1.Health_HEALTH_UNHEALTHY { // else nobody would restart it
		t.Errorf("after that it is %v, %v, %v", w.GetState(), w.GetHealth(), err)
	}
	_ = h.hold(t.Context())
	for i := range 2 {
		if err := removal(t, b); !errors.Is(err, errHangs) || saidStuck(b) != 1 || h.signals() != "signal 1, signal 15, signal 9" {
			t.Errorf("removal %d says %v, its log says %d times why, and it was sent %q", i+1, err, saidStuck(b), h.signals())
		}
		stop(t, b, 1)
	}
	h.free()
	if _, err := b.cfg.Set([]byte(`{"gpuTimeoutMs": 10000}`)); err != nil { // a slow machine needs more than 50 ms
		t.Fatal(err)
	}
	if err := removal(t, b); err != nil || len(h.store.has) != 0 {
		t.Errorf("after the kill by hand its removal says %v, left are %v", err, h.store.has)
	}
}

// The limit is for the end of a container with a GPU. What comes after that may
// take longer, as on a slow disk, and other containers have no such limit.
func TestKillWithGPU(t *testing.T) {
	for what, h := range map[string]*hanging{
		"had ended":              {state: task.Status_STOPPED},
		"ends when it is killed": {state: task.Status_RUNNING, dies: true},
		"was paused":             {state: task.Status_PAUSED, dies: true},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			h.limit, h.slow = 1000, 1200*time.Millisecond
			b := h.backend(t, withCard)
			if err := b.remove(t.Context(), "k-x", false); err != nil || len(h.store.has) != 0 {
				t.Errorf("its removal says %v, left are %v", err, h.store.has)
			}
			if n := saidStuck(b); n != 0 {
				t.Error("its log says that it does not end")
			}
		})
	}

	h := &hanging{state: task.Status_RUNNING}
	b := h.backend(t, map[string]string{})
	ctr, tsk, err := b.task(t.Context(), "k-x")
	if err != nil {
		t.Fatal(err)
	}
	info, _ := ctr.Info(t.Context(), containerd.WithoutRefreshedMetadata)
	began := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if err := b.taskEnd(b.client, tsk, info).kill(ctx); err == nil || errors.Is(err, errHangs) || time.Since(began) < 500*time.Millisecond {
		t.Errorf("one without a GPU is not waited for as long as the caller wants: %v", err)
	}
}

// boxed is a container with labels.
type boxed struct {
	containerd.Container
	labels map[string]string
}

func (boxed) ID() string { return "k-x" }
func (boxed) Spec(context.Context) (*oci.Spec, error) {
	return &oci.Spec{Process: &specs.Process{}, Linux: &specs.Linux{}}, nil
}
func (c boxed) Info(context.Context, ...containerd.InfoOpts) (containers.Container, error) {
	return containers.Container{Labels: c.labels}, nil
}

// output is what a command writes. It has no end until it is cut off.
type output struct {
	cio.IO
	cut    chan struct{}
	quiet  bool // it did have an end
	closed bool
}

func (o *output) Cancel() { close(o.cut) }
func (o *output) Wait() {
	if !o.quiet {
		<-o.cut
	}
}
func (o *output) Close() error { o.closed = true; return nil }

// stuckProcess is a command that goes on, also after it was killed.
type stuckProcess struct {
	containerd.Process
	out  *output
	says *containerd.ExitStatus // what containerd says of its end. nil: nothing
	late bool                   // it says so when the time is over, before the caller's own timer has run
}

func (p stuckProcess) IO() cio.IO                { return p.out }
func (stuckProcess) Pid() uint32                 { return nobody }
func (stuckProcess) Start(context.Context) error { return nil }
func (p stuckProcess) Wait(ctx context.Context) (<-chan containerd.ExitStatus, error) {
	c := make(chan containerd.ExitStatus, 1)
	if p.says != nil {
		go func() {
			for end, _ := ctx.Deadline(); p.late && time.Now().Before(end); {
			}
			c <- *p.says
		}()
	}
	return c, nil
}
func (stuckProcess) Delete(ctx context.Context, _ ...containerd.ProcessDeleteOpts) (*containerd.ExitStatus, error) {
	if _, limited := ctx.Deadline(); !limited { // one without a GPU is waited for, so here it is containerd that is away
		return nil, errors.New("connection refused")
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

type stuckTask struct {
	containerd.Task
	command stuckProcess
}

func (t stuckTask) Exec(context.Context, string, *specs.Process, cio.Creator) (containerd.Process, error) {
	return t.command, nil
}

// A command that hangs is given up some time after its own time is over, whatever
// containerd says of it: that one can be the first to say that the time is over, or
// is started again meanwhile, and both look like an end. What the command writes
// after that goes nowhere: a write to a call that is over would end the whole backend.
func TestCommandHangs(t *testing.T) {
	b := &backend{}
	if _, err := b.cfg.Set([]byte(`{"gpuTimeoutMs": 20}`)); err != nil {
		t.Fatal(err)
	}
	unknown := containerd.NewExitStatus(containerd.UnknownExitStatus, time.Time{}, errors.New("its time is over, or nobody is there"))
	for what, c := range map[string]struct {
		command stuckProcess
		quiet   bool
		time    time.Duration
		code    int32
	}{
		"hangs": {stuckProcess{}, false, 20 * time.Millisecond, -1},
		"hangs, and its time is over at the start":                                       {stuckProcess{says: unknown}, false, 0, -1},
		"hangs, and containerd goes away":                                                {stuckProcess{says: unknown}, false, 20 * time.Millisecond, -1},
		"hangs without output, and containerd is the first to say that its time is over": {stuckProcess{says: unknown, late: true}, true, 20 * time.Millisecond, -1},
		"ended, but something it left behind goes on with its output":                    {stuckProcess{says: containerd.NewExitStatus(3, time.Now(), nil)}, false, 200 * time.Millisecond, 3},
	} {
		for i := range 10 { // what comes first is up to chance
			var labels map[string]string
			if i%2 == 0 {
				labels = withCard
			}
			ctx, cancel := context.WithTimeout(t.Context(), c.time)
			c.command.out = &output{cut: make(chan struct{}), quiet: c.quiet}
			ended := make(chan struct{})
			var code int32
			var err error
			go func() {
				defer close(ended)
				code, err = b.runProcess(ctx, boxed{labels: labels}, stuckTask{command: c.command}, []string{"nvidia-smi"}, nil, false, 0, 0, nil, io.Discard, io.Discard, nil)
			}()
			select {
			case <-ended:
			case <-time.After(20 * time.Second):
				t.Fatalf("one that %s is still waited for", what)
			}
			cancel()
			_, withGPU := errors.AsType[*overtime](err)
			if code != c.code || errors.Is(err, context.DeadlineExceeded) != (c.code < 0) || withGPU != (c.code < 0 && labels != nil) {
				t.Errorf("one that %s, with the labels %v: %d, %v", what, labels, code, err)
			}
			if !c.command.out.closed {
				t.Errorf("the output of one that %s, with the labels %v, was not given up", what, labels)
			}
		}
	}
}

// leftover is what a command left behind.
type leftover struct{ hangs bool }

func (l *leftover) Hang() bool { return l.hangs }

// While a check's command hangs, the checks after it fail and start none beside it.
func TestCheckHangs(t *testing.T) {
	p, l, runs := &prober{}, &leftover{hangs: true}, 0
	slow := func() error { runs++; return &overtime{context.DeadlineExceeded, l} }
	if err := p.command(slow); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("one whose time is over says %v", err)
	}
	for range 3 {
		if err := p.command(slow); err == nil || !strings.Contains(err.Error(), "is still there although it was killed") {
			t.Errorf("the next one says %v", err)
		}
	}
	if runs != 1 {
		t.Errorf("%d were started beside the one that hangs", runs-1)
	}
	l.hangs = false
	if err := p.command(func() error { runs++; return nil }); err != nil || runs != 2 || p.last != nil {
		t.Errorf("after it ended: %v, %d were run, and it is still remembered: %v", err, runs, p.last != nil)
	}
}
