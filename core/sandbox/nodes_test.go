package sandbox_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/sandbox"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// farm is a second machine: a container backend of its own, reached as a
// node's. The connection to a real one is tested in core/nodes and core/agent.
type farm struct {
	w     *world
	inst  string
	node  nodes.Ready
	gone  bool // it never joined, or was removed
	away  bool // nobody can reach it
	full  bool // it takes no new work
	drain bool
	spec  *containerv1.WorkloadSpec // what it was last asked to start
	fault map[string]string         // by call: "cut" does it and loses the answer, "lost" loses the call, "says no" and "not now" refuse it, the rest are what List says of every workload: "unreadable", "still running", "exited"
	first func(call string)         // runs before each call
}

const nd = "nd_berlin"

var onBerlin = deploy.AgentID(nd, "gvisor")

func newFarm(t *testing.T) (*world, *farm) {
	t.Helper()
	w := newWorld(t)
	f := &farm{w: w, node: nodes.Ready{ID: nd, Name: "berlin-1", Arch: "arm64", MemoryFree: 8 << 30}}
	snap, err := w.c.Host.Create(w.ctx, component.CreateRequest{Component: "c/fake", Name: "berlin", Config: []byte(`{"pullSeconds":0.01,"startSeconds":0.05,"stopSeconds":0.02,"healthSeconds":0.1,"logLinesPerMinute":0,"tickMillis":20}`)})
	must(t, err)
	f.inst = snap.ID
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if s, err := w.c.Host.Get(f.inst); err == nil && s.State == component.StateServing {
			break
		} else if time.Now().After(end) {
			t.Fatal("the node's backend never ran")
		}
	}
	w.c.Nodes = f
	f.serve(0)
	return w, f
}

// serve makes the manager anew, with that much free memory on the server.
func (f *farm) serve(free uint64) {
	w := f.w
	w.m = sandbox.New(sandbox.Options{Store: w.st, Config: w.cfg, Components: w.c, Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return w.now }, Nodes: f,
		FreeMemory: func() (uint64, bool) { return free, true }})
}

func (f *farm) Exists() bool       { return !f.gone }
func (f *farm) Has(id string) bool { return id == nd && !f.gone }
func (f *farm) Name(id string) string {
	if f.Has(id) {
		return f.node.Name
	}
	return id
}

func (f *farm) Ready() []nodes.Ready {
	if f.gone || f.away || f.full || f.drain {
		return nil
	}
	return []nodes.Ready{f.node}
}

func (f *farm) Usable(ref string) (nodes.Ready, error) {
	if f.gone || ref != nd && ref != f.node.Name {
		return nodes.Ready{}, &nodes.Problem{Status: 404, Code: "node_not_found", Title: "No such node"}
	}
	if len(f.Ready()) == 0 {
		return nodes.Ready{}, &nodes.Problem{Status: 409, Code: "node_not_usable", Title: "This node takes no new work", Detail: "node berlin-1 is closed for new work"}
	}
	return f.node, nil
}

func (f *farm) Reach(string) error {
	if f.away {
		return &nodes.Problem{Status: 503, Code: "node_unreachable", Title: "Node not reachable"}
	}
	return nil
}

func (f *farm) MayWake(string) error {
	if f.drain {
		return &nodes.Problem{Status: 409, Code: "node_draining", Title: "Its node is being emptied"}
	}
	return nil
}

func (f *farm) Names() []nodes.Option {
	if f.gone {
		return nil
	}
	return []nodes.Option{{ID: nd, Name: f.node.Name, Arch: f.node.Arch, Usable: len(f.Ready()) > 0}}
}

func (f *farm) Conn(_, name string) component.Conn {
	inst := f.inst
	if name == "bridge" {
		inst = f.w.c.inst[1].ID // any fake network does for the node's
	}
	c, err := f.w.c.Host.Conn(inst)
	if err != nil {
		panic(err)
	}
	c.HTTPClient = listener{c.HTTPClient, f}
	return c
}

// listener keeps what the node is asked to start, and loses or refuses what the test says.
type listener struct {
	connect.HTTPClient
	f *farm
}

func (l listener) Do(r *http.Request) (*http.Response, error) {
	if l.f.away {
		return silent{}.Do(r)
	}
	call := path.Base(r.URL.Path)
	cut := connect.NewError(connect.CodeUnknown, &nodes.Unknown{Node: "berlin-1", Call: call})
	switch l.f.fault[call] {
	case "cut":
		if res, err := l.HTTPClient.Do(r); err == nil {
			_, _ = io.Copy(io.Discard, res.Body)
			_ = res.Body.Close()
		}
		return nil, cut
	case "lost":
		return nil, cut
	case "says no":
		return nil, connect.NewError(connect.CodeInternal, errors.New("the disk is full"))
	case "not now":
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("it is running; only a stopped workload can be restored"))
	case "unreadable":
		return l.list(r, containerv1.WorkloadState_WORKLOAD_STATE_UNSPECIFIED, "containerd reports its state as unknown")
	case "still running":
		return l.list(r, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING, "")
	case "exited":
		return l.list(r, containerv1.WorkloadState_WORKLOAD_STATE_EXITED, "")
	}
	if l.f.first != nil {
		l.f.first(call)
	}
	if strings.HasSuffix(r.URL.Path, "/Apply") {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		var q containerv1.ApplyRequest
		if err := proto.Unmarshal(b, &q); err != nil {
			return nil, err
		}
		l.f.spec = q.Spec
		r.Body = io.NopCloser(bytes.NewReader(b))
	}
	return l.HTTPClient.Do(r)
}

// list answers a list with every workload in one state.
func (l listener) list(r *http.Request, state containerv1.WorkloadState, message string) (*http.Response, error) {
	r.Header.Del("Accept-Encoding")
	res, err := l.HTTPClient.Do(r)
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	var list containerv1.ListResponse
	if err = errors.Join(err, proto.Unmarshal(b, &list)); err != nil {
		return nil, err
	}
	for _, w := range list.Workloads {
		w.State, w.Message = state, message
	}
	b, err = proto.Marshal(&list)
	res.Body, res.ContentLength = io.NopCloser(bytes.NewReader(b)), int64(len(b))
	res.Header.Del("Content-Length")
	return res, err
}

type silent struct{}

func (silent) Do(*http.Request) (*http.Response, error) {
	return nil, connect.NewError(connect.CodeUnavailable, &nodes.Unreachable{Node: "berlin-1", Detail: "node berlin-1 has been unreachable since 14:02 UTC"})
}

// running counts the workloads in a backend.
func (w *world) running(t *testing.T, backend string) int {
	t.Helper()
	c, err := w.c.Container(backend)
	must(t, err)
	l, err := c.List(w.ctx, connect.NewRequest(&containerv1.ListRequest{}))
	must(t, err)
	n := 0
	for _, wl := range l.Msg.Workloads {
		if wl.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
			n++
		}
	}
	return n
}

func (w *world) make(t *testing.T, req sandbox.SandboxCreate) *sandbox.Sandbox {
	t.Helper()
	sb, err := w.m.Create(w.ctx, w.env, "usr_test", req, true)
	must(t, err)
	if sb.State != sandbox.StateRunning {
		t.Fatalf("%s: %s", sb.State, sb.Message)
	}
	return sb
}

func code(err error) string {
	var s *sandbox.Problem
	var n *nodes.Problem
	switch {
	case errors.As(err, &s):
		return s.Code
	case errors.As(err, &n):
		return n.Code
	case err != nil:
		return err.Error()
	}
	return ""
}

// 26: with one machine nothing about sandboxes changes, not even a key in the JSON.
func TestSingleNodeUnchanged(t *testing.T) {
	w, f := newFarm(t)
	f.gone = true
	sb := w.make(t, sandbox.SandboxCreate{Name: "a"})
	if sb.Backend != w.cont {
		t.Fatalf("backend %s, want %s", sb.Backend, w.cont)
	}
	for _, v := range []any{sb, w.m.Defaults(w.env)} {
		b, err := json.Marshal(v)
		must(t, err)
		if strings.Contains(strings.ToLower(string(b)), `"node`) {
			t.Fatalf("a field about nodes: %s", b)
		}
	}
	if on, err := w.m.Work(w.ctx); err != nil || len(on) != 0 {
		t.Fatalf("%v %v", on, err)
	}
}

// Where a new sandbox goes: the request, then sandbox.backend, then
// sandbox.node, and with auto the machine with the most free memory.
func TestSandboxPlacement(t *testing.T) {
	w, f := newFarm(t)
	set := func(key, v string) { must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, "")) }
	at := func(name, node, want string) {
		t.Helper()
		sb := w.make(t, sandbox.SandboxCreate{Name: name, Node: node})
		if sb.Backend != want || (want == onBerlin) != (sb.Node == nd && sb.NodeName == "berlin-1") {
			t.Fatalf("%s: on %s (node %q %q), want %s", name, sb.Backend, sb.Node, sb.NodeName, want)
		}
	}
	at("auto takes the bigger", "", onBerlin)
	at("asked for the server", "server", w.cont)
	at("by name", "berlin-1", onBerlin)
	at("by id", nd, onBerlin)
	set("sandbox.node", "server")
	at("the setting", "", w.cont)
	at("auto beats the setting", "auto", onBerlin)
	set("sandbox.node", "auto")
	set("sandbox.backend", w.cont)
	at("sandbox.backend", "", w.cont)
	at("the request beats it", "berlin-1", onBerlin)
	set("sandbox.backend", "")
	f.serve(16 << 30)
	at("auto takes the server", "", w.cont)
	f.serve(0)

	// What needs the server's machine stays there, and says so when a node was named.
	sb := w.make(t, sandbox.SandboxCreate{Network: sandbox.NetPrivate})
	if sb.Backend != w.cont {
		t.Fatalf("a private network on %s", sb.Backend)
	}
	if _, err := w.m.Create(w.ctx, w.env, "usr_test", sandbox.SandboxCreate{Network: sandbox.NetPrivate, Node: "berlin-1"}, true); code(err) != "needs_server" || !strings.Contains(err.Error(), "the environment's services") {
		t.Fatal(err)
	}

	f.full = true
	at("auto skips a closed node", "", w.cont)
	if _, err := w.m.Create(w.ctx, w.env, "usr_test", sandbox.SandboxCreate{Node: "berlin-1"}, true); code(err) != "node_not_usable" {
		t.Fatal(err)
	}
	if _, err := w.m.Create(w.ctx, w.env, "usr_test", sandbox.SandboxCreate{Node: "nope"}, true); code(err) != "node_not_found" {
		t.Fatal(err)
	}
	d := w.m.Defaults(w.env)
	if len(d.Nodes) != 2 || d.Nodes[0].ID != "server" || d.Nodes[1].Usable || d.Node != "auto" || d.TimeoutAction != "pause" {
		t.Fatalf("%+v %q %q", d.Nodes, d.Node, d.TimeoutAction)
	}
}

// gVisor does not exist for riscv64: such a node gets no sandbox and no dev box, unless somebody chose a backend on it.
func TestNodeWithoutGVisor(t *testing.T) {
	w, f := newFarm(t)
	f.node.Arch = "riscv64"
	if sb := w.make(t, sandbox.SandboxCreate{}); sb.Backend != w.cont {
		t.Fatalf("auto took %s", sb.Backend)
	}
	if _, err := w.m.Create(w.ctx, w.env, "usr_test", sandbox.SandboxCreate{Node: "berlin-1"}, true); code(err) != "no_gvisor" || !strings.Contains(err.Error(), "berlin-1 (riscv64)") {
		t.Fatal(err)
	}
	if _, _, err := w.m.NodeFor(w.env, "berlin-1"); code(err) != "no_gvisor" {
		t.Fatal(err)
	}
	if d := w.m.Defaults(w.env); d.Nodes[1].Usable || !strings.Contains(d.Nodes[1].Reason, "riscv64") {
		t.Fatalf("offered: %+v", d.Nodes)
	}
	must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "sandbox.backend", deploy.AgentID(nd, "container"), ""))
	if id, _, err := w.m.NodeFor(w.env, ""); id != nd || err != nil {
		t.Fatalf("a backend somebody chose: %q %v", id, err)
	}
}

// A sandbox stays on its machine for life, and so does what is started from its snapshot.
func TestSandboxLifeOnNode(t *testing.T) {
	w, f := newFarm(t)
	sb := w.make(t, sandbox.SandboxCreate{Name: "a", Node: "berlin-1"})
	if n, m := w.running(t, w.cont), w.running(t, onBerlin); n != 0 || m != 1 {
		t.Fatalf("%d on the server, %d on the node", n, m)
	}
	w.write(t, sb.ID, "/notes.txt", "on berlin")
	_, err := w.m.Pause(w.ctx, sb.ID)
	must(t, err)
	f.full = true // closed for new work: what is there still wakes
	_, err = w.m.Resume(w.ctx, sb.ID, 0)
	must(t, err)
	f.full = false
	if got := w.read(t, sb.ID, "/notes.txt"); got != "on berlin" {
		t.Fatalf("%q", got)
	}
	snap, err := w.m.TakeSnapshot(w.ctx, sb.ID, "warm", "usr_test")
	must(t, err)
	if snap.Node != nd || snap.NodeName != "berlin-1" || snap.Lost {
		t.Fatalf("%+v", snap)
	}
	if _, err := w.m.Create(w.ctx, w.env, "usr_test", sandbox.SandboxCreate{Snapshot: snap.ID, Node: "server"}, true); code(err) != "snapshot_elsewhere" {
		t.Fatal(err)
	}
	fork := w.make(t, sandbox.SandboxCreate{Snapshot: snap.ID})
	if fork.Backend != onBerlin || w.read(t, fork.ID, "/notes.txt") != "on berlin" {
		t.Fatalf("on %s", fork.Backend)
	}
	// Ports need a network between the machines.
	if _, _, err := w.m.Expose(w.ctx, sb.ID, "usr_test", sandbox.PortExpose{Port: 3000}); err == nil || !strings.Contains(err.Error(), "node") {
		t.Fatalf("exposed a port on another node: %v", err)
	}
	must(t, w.m.DeleteNode(w.ctx, nd))
	if n := w.running(t, onBerlin); n != 0 {
		t.Fatalf("%d left running", n)
	}
	if snaps, _ := w.m.Snapshots(w.ctx, w.env.ID); len(snaps) != 0 {
		t.Fatalf("%d snapshots left", len(snaps))
	}
}

// 15: emptying a node pauses what nobody uses and leaves the rest until told.
func TestClearNode(t *testing.T) {
	w, f := newFarm(t)
	here := w.make(t, sandbox.SandboxCreate{Name: "here", Node: "server"})
	idle := w.make(t, sandbox.SandboxCreate{Name: "idle", Node: "berlin-1"})
	busy := w.make(t, sandbox.SandboxCreate{Name: "busy", Node: "berlin-1"})
	w.now = w.now.Add(2 * time.Minute) // longer than cluster.drain.idle
	release := w.m.Attach(busy.ID)     // somebody has a terminal open
	defer release()

	on, err := w.m.Work(w.ctx)
	must(t, err)
	for _, x := range on[nd] {
		if !x.Running || x.InUse != (x.ID == busy.ID) {
			t.Fatalf("%+v", x)
		}
	}
	did, err := w.m.ClearNode(w.ctx, nd, false)
	must(t, err)
	if !slices.Equal(did, []string{"Paused idle"}) {
		t.Fatal(did)
	}
	state := func(id string) string { sb, err := w.m.Get(w.ctx, id); must(t, err); return sb.State }
	if state(idle.ID) != sandbox.StatePaused || state(busy.ID) != sandbox.StateRunning || state(here.ID) != sandbox.StateRunning {
		t.Fatal(state(idle.ID), state(busy.ID), state(here.ID))
	}
	f.drain = true
	if _, err := w.m.Resume(w.ctx, idle.ID, 0); code(err) != "node_draining" {
		t.Fatalf("woke up on a node that is being emptied: %v", err)
	}
	did, err = w.m.ClearNode(w.ctx, nd, true)
	must(t, err)
	if !slices.Equal(did, []string{"Paused busy"}) || state(here.ID) != sandbox.StateRunning {
		t.Fatal(did, state(here.ID))
	}
}

// TestLongestIdle: when the server is short of memory, the sandbox there that
// nobody has used for longest is paused, and only if that is still so.
func TestLongestIdle(t *testing.T) {
	w, _ := newFarm(t)
	const idle = 5 * time.Minute
	w.make(t, sandbox.SandboxCreate{Name: "elsewhere", Node: "berlin-1"})
	old := w.make(t, sandbox.SandboxCreate{Name: "old", Node: "server"})
	busy := w.make(t, sandbox.SandboxCreate{Name: "busy", Node: "server"})
	w.make(t, sandbox.SandboxCreate{Name: "forever", Node: "server", RunForever: true})
	w.make(t, sandbox.SandboxCreate{Name: "throwaway", Node: "server", DeleteOnTimeout: true})
	release := w.m.Attach(busy.ID)
	defer release()
	w.now = w.now.Add(time.Minute)
	young := w.make(t, sandbox.SandboxCreate{Name: "young", Node: "server"})
	if name, pause := w.m.LongestIdle(w.ctx, "", idle); pause != nil {
		t.Fatalf("%s was used a minute ago", name)
	}
	w.now = w.now.Add(idle)
	name, pause := w.m.LongestIdle(w.ctx, "", idle)
	if name != "old" {
		t.Fatalf("%q, want old", name)
	}
	must(t, pause(w.ctx))
	sb, err := w.m.Get(w.ctx, old.ID)
	must(t, err)
	if sb.State != sandbox.StatePaused {
		t.Fatalf("it is %s", sb.State)
	}
	if name, pause = w.m.LongestIdle(w.ctx, "", idle); name != "young" {
		t.Fatalf("%q, want young", name)
	}
	done := w.m.Attach(young.ID) // somebody comes back at that moment
	defer done()
	if err := pause(w.ctx); code(err) != "conflict" {
		t.Fatalf("it is in use: %v", err)
	}
	if name, pause = w.m.LongestIdle(w.ctx, "", idle); pause != nil {
		t.Fatalf("nothing is left to pause: %s", name)
	}
}

// A sandbox used a moment ago counts as in use, and so does one whose owner works in it.
func TestInUse(t *testing.T) {
	w, f := newFarm(t)
	w.m = sandbox.New(sandbox.Options{Store: w.st, Config: w.cfg, Components: w.c, Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return w.now }, Nodes: f,
		Owners: func(context.Context) (func(map[string]string) (string, bool), error) {
			return func(md map[string]string) (string, bool) { return md["kind"], md["busy"] == "yes" }, nil
		}})
	w.make(t, sandbox.SandboxCreate{Name: "plain", Node: nd})
	w.make(t, sandbox.SandboxCreate{Name: "task", Node: nd, Metadata: map[string]string{"kind": "coding task", "busy": "yes"}})
	w.make(t, sandbox.SandboxCreate{Name: "forever", Node: nd, RunForever: true})
	use := func() map[string]nodes.Work {
		on, err := w.m.Work(w.ctx)
		must(t, err)
		out := map[string]nodes.Work{}
		for _, x := range on[nd] {
			out[x.Name] = x
		}
		return out
	}
	if u := use(); !u["plain"].InUse || !u["task"].InUse || u["task"].Kind != "coding task" {
		t.Fatalf("%+v", u)
	}
	w.now = w.now.Add(2 * time.Minute)
	if u := use(); u["plain"].InUse || !u["task"].InUse || !u["forever"].InUse {
		t.Fatalf("%+v", u)
	}
}

// Out of reach is not gone: no timeout and no missing answer deletes anything,
// and the sandbox says what is known.
func TestUnreachableNodeDeletesNothing(t *testing.T) {
	w, f := newFarm(t)
	sb := w.make(t, sandbox.SandboxCreate{Name: "a", Node: "berlin-1", DeleteOnTimeout: true})
	f.away = true
	w.now = w.now.Add(90 * 24 * time.Hour)
	w.m.Reap(w.ctx)
	got, err := w.m.Get(w.ctx, sb.ID)
	must(t, err)
	if got.State != sandbox.StateRunning || !strings.Contains(got.Message, "berlin-1") || !strings.Contains(got.Message, "keeps running") {
		t.Fatalf("%s %q", got.State, got.Message)
	}
	if _, err := w.m.Run(w.ctx, sb.ID, sandbox.SandboxExec{Command: "echo x"}); err == nil || !strings.Contains(err.Error(), "unreachable since") {
		t.Fatalf("a command on a node that is away: %v", err)
	}
	f.away = false
	w.now = w.now.Add(90 * 24 * time.Hour) // the command counted as use
	w.m.Reap(w.ctx)                        // back: now its time is up
	if _, err := w.m.Get(w.ctx, sb.ID); !strings.Contains(code(err), "not") {
		t.Fatalf("%v", err)
	}
}

// 16: removed while out of reach: lost, not deleted, and only off the list when someone says so.
func TestLostSandboxes(t *testing.T) {
	w, f := newFarm(t)
	sb := w.make(t, sandbox.SandboxCreate{Name: "a", Node: "berlin-1"})
	snap, err := w.m.TakeSnapshot(w.ctx, sb.ID, "warm", "usr_test")
	must(t, err)
	f.away = true
	must(t, w.m.LoseNode(w.ctx, nd))
	f.gone, f.away = true, false
	w.now = w.now.Add(90 * 24 * time.Hour)
	w.m.Reap(w.ctx)
	got, err := w.m.Get(w.ctx, sb.ID)
	must(t, err)
	if got.State != sandbox.StateLost || !strings.Contains(got.Message, "may still run") || !strings.Contains(got.Message, "sudo kild agent leave") || strings.Contains(got.Message, "was deleted") {
		t.Fatalf("%s %q", got.State, got.Message)
	}
	if _, err := w.m.Resume(w.ctx, sb.ID, 0); err == nil {
		t.Fatal("resumed a lost sandbox")
	}
	if s, err := w.m.GetSnapshot(w.ctx, snap.ID); err != nil || !s.Lost {
		t.Fatalf("%+v %v", s, err)
	}
	if _, err := w.m.Create(w.ctx, w.env, "usr_test", sandbox.SandboxCreate{Snapshot: snap.ID}, true); err == nil {
		t.Fatal("started from a lost snapshot")
	}
	must(t, w.m.Delete(w.ctx, sb.ID))
	must(t, w.m.DeleteSnapshot(w.ctx, snap.ID))
}

// 18: the server's architecture says nothing about the node's, so a sandbox
// names none and each machine pulls its own.
func TestNodeArchitecturePull(t *testing.T) {
	w, f := newFarm(t)
	w.make(t, sandbox.SandboxCreate{Node: "berlin-1"})
	if f.spec == nil || f.spec.Image.GetRef() == "" || f.spec.Architecture != containerv1.Architecture_ARCHITECTURE_UNSPECIFIED {
		t.Fatalf("the node was asked for %+v", f.spec)
	}
}

// ---- answers that get lost on the way ----

func (w *world) state(t *testing.T, id string) *sandbox.Sandbox {
	t.Helper()
	sb, err := w.m.Get(w.ctx, id)
	must(t, err)
	return sb
}

// 14: the connection ended while a sandbox was being saved. It was saved, so it
// is paused, with its files. Nothing is started over and nothing is deleted.
func TestPauseAnswerLost(t *testing.T) {
	w, f := newFarm(t)
	sb := w.make(t, sandbox.SandboxCreate{Name: "a", Node: "berlin-1"})
	w.write(t, sb.ID, "/notes.txt", "kept")
	f.fault = map[string]string{"Checkpoint": "cut"}
	p, err := w.m.Pause(w.ctx, sb.ID)
	must(t, err)
	if p.State != sandbox.StatePaused {
		t.Fatalf("%s %q", p.State, p.Message)
	}
	f.fault = nil
	_, err = w.m.Resume(w.ctx, sb.ID, 0)
	must(t, err)
	if got := w.read(t, sb.ID, "/notes.txt"); got != "kept" {
		t.Fatalf("%q", got)
	}
}

// Nobody knows yet: it stays half-way with nothing deleted, whatever its timeout
// says, and is settled when the node answers again, also after a restart.
func TestPauseOutcomeUnknown(t *testing.T) {
	for _, did := range []string{"cut", "lost"} {
		t.Run(did, func(t *testing.T) {
			w, f := newFarm(t)
			sb := w.make(t, sandbox.SandboxCreate{Name: "a", Node: "berlin-1"})
			w.write(t, sb.ID, "/notes.txt", "kept")
			f.fault = map[string]string{"Checkpoint": did, "List": "lost"}
			w.now = w.now.Add(time.Hour) // past its timeout, so the reaper is what pauses it
			w.m.Reap(w.ctx)
			got := w.state(t, sb.ID)
			if got.State != sandbox.StatePausing || !strings.Contains(got.Message, "Nothing was deleted") {
				t.Fatalf("%s %q", got.State, got.Message)
			}
			if _, err := w.m.Pause(w.ctx, sb.ID); !sandbox.Unclear(err) || sandbox.Ended(err) {
				t.Fatalf("still nobody knows: %v", err)
			}
			f.serve(0) // a restart in between
			f.fault = nil
			w.m.Reap(w.ctx)
			if got = w.state(t, sb.ID); got.State != sandbox.StatePaused {
				t.Fatalf("%s %q", got.State, got.Message)
			}
			_, err := w.m.Resume(w.ctx, sb.ID, 0)
			must(t, err)
			if got := w.read(t, sb.ID, "/notes.txt"); got != "kept" {
				t.Fatalf("%q", got)
			}
		})
	}
}

// A backend that says no leaves the sandbox running, and its timeout does not delete it for that.
func TestPauseRefused(t *testing.T) {
	w, f := newFarm(t)
	sb := w.make(t, sandbox.SandboxCreate{Name: "a", Node: "berlin-1"})
	f.fault = map[string]string{"Checkpoint": "says no"}
	w.now = w.now.Add(time.Hour)
	w.m.Reap(w.ctx) // it may still be at work on it, whatever it says
	if got := w.state(t, sb.ID); got.State != sandbox.StatePausing {
		t.Fatalf("%s %q", got.State, got.Message)
	}
	w.now = w.now.Add(time.Hour) // longer than sandbox.save_timeout
	w.m.Reap(w.ctx)
	if got := w.state(t, sb.ID); got.State != sandbox.StateRunning || !strings.Contains(got.Message, "the disk is full") {
		t.Fatalf("%s %q", got.State, got.Message)
	}
	if n := w.running(t, onBerlin); n != 1 {
		t.Fatalf("%d run", n)
	}
	f.fault = nil
	w.m.Reap(w.ctx)
	if got := w.state(t, sb.ID); got.State != sandbox.StatePaused {
		t.Fatalf("%s %q", got.State, got.Message)
	}
}

// Its process is gone and nothing was saved: that is the one case a timeout may delete.
func TestPauseFindsNothing(t *testing.T) {
	w, _ := newFarm(t)
	sb := w.make(t, sandbox.SandboxCreate{Name: "a", Node: "berlin-1"})
	wl, _, err := w.m.Workload(w.ctx, sb.ID)
	must(t, err)
	_, err = wl.Backend.Stop(w.ctx, connect.NewRequest(&containerv1.StopRequest{Handle: wl.Replica.Handle}))
	must(t, err)
	time.Sleep(200 * time.Millisecond) // stopSeconds
	if _, err := w.m.Pause(w.ctx, sb.ID); !sandbox.Ended(err) {
		t.Fatalf("%v", err)
	}
}

// The same for waking up: done counts as done, and a lost call keeps the checkpoint.
func TestResumeAnswerLost(t *testing.T) {
	w, f := newFarm(t)
	sb := w.make(t, sandbox.SandboxCreate{Name: "a", Node: "berlin-1"})
	w.write(t, sb.ID, "/notes.txt", "kept")
	_, err := w.m.Pause(w.ctx, sb.ID)
	must(t, err)
	f.fault = map[string]string{"Restore": "lost"}
	if _, err := w.m.Resume(w.ctx, sb.ID, 0); !sandbox.Unclear(err) {
		t.Fatalf("%v", err)
	}
	if got := w.state(t, sb.ID); got.State != sandbox.StateResuming {
		t.Fatalf("%s %q", got.State, got.Message)
	}
	w.now = w.now.Add(30 * 24 * time.Hour) // no timeout and no retention applies to it
	f.fault = map[string]string{"Restore": "cut"}
	w.m.Reap(w.ctx)
	f.fault = nil
	for end := time.Now().Add(10 * time.Second); w.state(t, sb.ID).State == sandbox.StateResuming && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		w.m.Reap(w.ctx) // until it has started
	}
	if got := w.state(t, sb.ID); got.State != sandbox.StateRunning {
		t.Fatalf("%s %q", got.State, got.Message)
	}
	if got := w.read(t, sb.ID, "/notes.txt"); got != "kept" {
		t.Fatalf("%q", got)
	}
}

// A node that hangs holds up only its own sandboxes.
func TestHangingNodeHoldsUpNobody(t *testing.T) {
	w, f := newFarm(t)
	here := w.make(t, sandbox.SandboxCreate{Name: "here", Node: "server"})
	w.make(t, sandbox.SandboxCreate{Name: "there", Node: "berlin-1"})
	f.fault = map[string]string{"Checkpoint": "lost"}
	hang := make(chan struct{})
	f.first = func(call string) {
		if call == "List" {
			<-hang
		}
	}
	w.now = w.now.Add(time.Hour)
	done := make(chan struct{})
	go func() { w.m.Reap(w.ctx); close(done) }()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if w.state(t, here.ID).State == sandbox.StatePaused {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the server's own sandbox waits for the node")
		}
	}
	select {
	case <-done:
		t.Fatal("the node did not hang, so this shows nothing")
	default:
	}
	close(hang)
	<-done
}

// A sandbox that never answered its start may run: without a list it is not forgotten.
func TestDeleteNeedsAnAnswer(t *testing.T) {
	w, f := newFarm(t)
	f.fault = map[string]string{"Apply": "cut"}
	sb, err := w.m.Create(w.ctx, w.env, "usr_test", sandbox.SandboxCreate{Name: "a", Node: "berlin-1"}, true)
	must(t, err)
	if sb.State != sandbox.StateFailed {
		t.Fatalf("%s", sb.State)
	}
	f.fault = map[string]string{"List": "lost"}
	if err := w.m.Delete(w.ctx, sb.ID); err == nil {
		t.Fatal("deleted without knowing whether it runs")
	}
	w.state(t, sb.ID)
	f.fault = nil
	time.Sleep(100 * time.Millisecond) // startSeconds
	must(t, w.m.Delete(w.ctx, sb.ID))
	if n := w.running(t, onBerlin); n != 0 {
		t.Fatalf("%d left running", n)
	}
}

// sandbox.backend can name a node's backend: a closed node takes nothing that way either.
func TestBackendOnClosedNode(t *testing.T) {
	w, f := newFarm(t)
	must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "sandbox.backend", onBerlin, ""))
	w.make(t, sandbox.SandboxCreate{Name: "a"})
	f.full = true
	if _, err := w.m.Create(w.ctx, w.env, "usr_test", sandbox.SandboxCreate{}, true); code(err) != "node_not_usable" {
		t.Fatal(err)
	}
}

// 16: the server stopped between removing a node and marking its sandboxes: the next pass does it.
func TestRemovedNodeIsNoticed(t *testing.T) {
	w, f := newFarm(t)
	sb := w.make(t, sandbox.SandboxCreate{Name: "a", Node: "berlin-1", DeleteOnTimeout: true})
	f.gone = true
	w.now = w.now.Add(24 * time.Hour)
	w.m.Reap(w.ctx)
	if got := w.state(t, sb.ID); got.State != sandbox.StateLost || !strings.Contains(got.Message, "berlin-1") {
		t.Fatalf("%s %q", got.State, got.Message)
	}
}

// Emptying a machine for good also takes what Kild no longer lists, and nothing that is not a sandbox.
func TestDeleteNodeSweeps(t *testing.T) {
	w, _ := newFarm(t)
	c, err := w.c.Container(onBerlin)
	must(t, err)
	for id, labels := range map[string]map[string]string{"sandbox_forgotten": {sandbox.LabelSandbox: "sandbox_forgotten"}, "web": {"app": "web"}} {
		_, err := c.Apply(w.ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: &containerv1.WorkloadSpec{WorkloadId: id, Image: &containerv1.Image{Ref: "alpine"}, Labels: labels}}))
		must(t, err)
	}
	w.make(t, sandbox.SandboxCreate{Name: "a", Node: "berlin-1"})
	must(t, w.m.DeleteNode(w.ctx, nd))
	res, err := c.List(w.ctx, connect.NewRequest(&containerv1.ListRequest{}))
	must(t, err)
	if len(res.Msg.Workloads) != 1 || res.Msg.Workloads[0].Spec.WorkloadId != "web" {
		t.Fatalf("left: %v", res.Msg.Workloads)
	}
}

// While a save runs, its backend cannot say what the sandbox does. That is not
// its end: nothing is deleted for it, however long it takes and whatever its timeout says.
func TestUnreadableIsNotEnded(t *testing.T) {
	w, f := newFarm(t)
	sb := w.make(t, sandbox.SandboxCreate{Name: "a", Node: "berlin-1"})
	w.write(t, sb.ID, "/notes.txt", "kept")
	f.fault = map[string]string{"List": "unreadable"}
	if got := w.state(t, sb.ID); got.State != sandbox.StateRunning || !strings.Contains(got.Message, "cannot be read right now") {
		t.Fatalf("%s %q", got.State, got.Message)
	}
	f.fault["Checkpoint"] = "not now"
	if _, err := w.m.Pause(w.ctx, sb.ID); !sandbox.Unclear(err) || sandbox.Ended(err) { // a clear no says nothing about what is left
		t.Fatalf("%v", err)
	}
	f.fault["Checkpoint"] = "lost"
	for range 4 {
		w.now = w.now.Add(time.Hour)
		w.m.Reap(w.ctx)
		if got := w.state(t, sb.ID); got.State != sandbox.StatePausing {
			t.Fatalf("%s %q", got.State, got.Message)
		}
	}
	if _, err := w.m.Pause(w.ctx, sb.ID); !sandbox.Unclear(err) || sandbox.Ended(err) {
		t.Fatalf("%v", err)
	}
	f.fault = nil
	w.m.Reap(w.ctx)
	_, err := w.m.Resume(w.ctx, sb.ID, 0)
	must(t, err)
	if got := w.read(t, sb.ID, "/notes.txt"); got != "kept" {
		t.Fatalf("%q", got)
	}
}

// Asking twice for a resume whose first try may still be at work does not call
// the sandbox paused again, so nobody starts it a second time or deletes its checkpoint.
func TestResumeAskedAgainTooEarly(t *testing.T) {
	w, f := newFarm(t)
	sb := w.make(t, sandbox.SandboxCreate{Name: "a", Node: "berlin-1"})
	w.write(t, sb.ID, "/notes.txt", "kept")
	_, err := w.m.Pause(w.ctx, sb.ID)
	must(t, err)
	for _, fault := range []string{"lost", "not now", "not now"} {
		f.fault = map[string]string{"Restore": fault}
		if _, err := w.m.Resume(w.ctx, sb.ID, 0); !sandbox.Unclear(err) {
			t.Fatalf("%s: %v", fault, err)
		}
		if got := w.state(t, sb.ID); got.State != sandbox.StateResuming {
			t.Fatalf("%s: %s %q", fault, got.State, got.Message)
		}
	}
	w.now = w.now.Add(24 * time.Hour) // longer than any save takes: now the answer counts
	w.m.Reap(w.ctx)
	if got := w.state(t, sb.ID); got.State != sandbox.StatePaused || !strings.Contains(got.Message, "Its checkpoint is kept") {
		t.Fatalf("%s %q", got.State, got.Message)
	}
	f.fault = nil
	_, err = w.m.Resume(w.ctx, sb.ID, 0)
	must(t, err)
	if got := w.read(t, sb.ID, "/notes.txt"); got != "kept" {
		t.Fatalf("%q", got)
	}
}

// A pass can take minutes. A sandbox whose owner gave it more time meanwhile is left alone.
func TestReaperLooksAgain(t *testing.T) {
	w, f := newFarm(t)
	var ids []string
	for _, name := range []string{"a", "b"} {
		ids = append(ids, w.make(t, sandbox.SandboxCreate{Name: name, Node: "berlin-1"}).ID)
	}
	w.now = w.now.Add(time.Hour)
	var kept string
	f.first = func(call string) {
		if call != "Checkpoint" || kept != "" {
			return
		}
		for _, id := range ids { // the first is being saved, the other waits for its turn
			if w.state(t, id).State == sandbox.StateRunning {
				kept = id
			}
		}
		_, err := w.m.SetTimeout(w.ctx, kept, 600)
		if err != nil {
			t.Error(err)
		}
	}
	w.m.Reap(w.ctx)
	for _, id := range ids {
		if got, want := w.state(t, id).State, map[bool]string{true: sandbox.StateRunning, false: sandbox.StatePaused}[id == kept]; got != want {
			t.Errorf("%s: %s, want %s", id, got, want)
		}
	}
}

// Resumed right after a pause, while the saved process is still on its way out:
// the backend refuses, and what it lists as running is not the resumed sandbox.
// Its checkpoint is all there is of it, so it stays.
func TestResumeRightAfterPause(t *testing.T) {
	w, f := newFarm(t)
	sb := w.make(t, sandbox.SandboxCreate{Name: "a", Node: "berlin-1"})
	w.write(t, sb.ID, "/notes.txt", "kept")
	_, err := w.m.Pause(w.ctx, sb.ID)
	must(t, err)
	f.fault = map[string]string{"Restore": "not now", "List": "still running"}
	if _, err := w.m.Resume(w.ctx, sb.ID, 0); err == nil {
		t.Fatal("a refused resume counts as done")
	}
	if got := w.state(t, sb.ID); got.State != sandbox.StatePaused || !strings.Contains(got.Message, "Its checkpoint is kept") {
		t.Fatalf("%s %q", got.State, got.Message)
	}
	f.fault = nil
	_, err = w.m.Resume(w.ctx, sb.ID, 0)
	must(t, err)
	if got := w.read(t, sb.ID, "/notes.txt"); got != "kept" {
		t.Fatalf("%q", got)
	}
}

// The process ended and nobody could say whether it was saved (its machine's disk
// was full when it should have been noted down). No timeout deletes it for that.
func TestEndedWithoutAnAnswerIsKept(t *testing.T) {
	w, f := newFarm(t)
	sb := w.make(t, sandbox.SandboxCreate{Name: "a", Node: "berlin-1"})
	f.fault = map[string]string{"Checkpoint": "says no", "List": "exited"}
	for range 4 {
		w.now = w.now.Add(24 * time.Hour)
		if _, err := w.m.Pause(w.ctx, sb.ID); sandbox.Ended(err) || err == nil {
			t.Fatalf("%v", err)
		}
		w.m.Reap(w.ctx)
		if got := w.state(t, sb.ID); got.State != sandbox.StatePausing {
			t.Fatalf("%s %q", got.State, got.Message)
		}
	}
	must(t, w.m.Delete(w.ctx, sb.ID)) // its owner can still let go of it
}

// A project behind a gateway runs on a node with that node's own tunnel. While
// the gateway does not know the node, auto keeps to the server's machine, and
// so does a project behind a proxy.
func TestEgressPathOnNode(t *testing.T) {
	w, f := newFarm(t)
	known, proxy := false, false
	w.m = sandbox.New(sandbox.Options{Store: w.st, Config: w.cfg, Components: w.c, Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return w.now }, Nodes: f,
		FreeMemory: func() (uint64, bool) { return 0, true },
		Egress: func(ctx context.Context, _, _ string) (*networkv1.EgressPolicy, error) {
			node := deploy.NodeOf(ctx)
			switch {
			case proxy:
				return &networkv1.EgressPolicy{Path: &networkv1.EgressPath{Id: "proxy", RedirectTcpPort: 15100}}, nil
			case node != "" && !known:
				return nil, errors.New("node " + node + " is not on the gateway yet")
			}
			return &networkv1.EgressPolicy{Path: &networkv1.EgressPath{Id: "gw/" + node, Wireguard: &networkv1.WireGuardPath{
				PrivateKey: "key of " + node, PeerPublicKey: "vps", Endpoint: "203.0.113.9:51820", Address: "10.73.0.2/32"}}}, nil
		}})
	at := func(name, backend, path string) {
		t.Helper()
		sb := w.make(t, sandbox.SandboxCreate{Name: name})
		n, err := w.c.Network(w.c.inst[1].ID)
		must(t, err)
		l, err := n.ListAttachments(w.ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{}))
		must(t, err)
		i := slices.IndexFunc(l.Msg.Attachments, func(a *networkv1.Attachment) bool { return a.WorkloadId == sb.ID })
		if i < 0 || sb.Backend != backend || l.Msg.Attachments[i].GetEgress().GetPath().GetId() != path {
			t.Fatalf("%s: on %s with %v, want %s with %s", name, sb.Backend, l.Msg.Attachments, backend, path)
		}
	}
	named := func(want, text string) {
		t.Helper()
		if _, err := w.m.Create(w.ctx, w.env, "usr_test", sandbox.SandboxCreate{Node: "berlin-1"}, true); code(err) != want || !strings.Contains(err.Error(), text) {
			t.Fatalf("%v, want %s", err, want)
		}
	}
	at("the gateway knows only the server", w.cont, "gw/")
	named("egress", "not on the gateway yet")
	known = true
	at("it knows the node", onBerlin, "gw/"+nd)
	proxy = true
	at("a proxy", w.cont, "proxy")
	named("needs_server", "proxy")
}

// A host that a person allowed a limited sandbox: it is reachable at once, also
// after a pause, and only as far as the project's own list goes.
func TestGrant(t *testing.T) {
	w, f := newFarm(t)
	project := &networkv1.EgressPolicy{}
	w.m = sandbox.New(sandbox.Options{Store: w.st, Config: w.cfg, Components: w.c, Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return w.now }, Nodes: f,
		FreeMemory: func() (uint64, bool) { return 0, true },
		Egress:     func(context.Context, string, string) (*networkv1.EgressPolicy, error) { return project, nil }})
	sb := w.make(t, sandbox.SandboxCreate{Name: "limited", EgressAllow: []string{"github.com"}})
	has := func(want ...string) {
		t.Helper()
		n, err := w.c.Network(w.c.inst[1].ID)
		must(t, err)
		l, err := n.ListAttachments(w.ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{}))
		must(t, err)
		i := slices.IndexFunc(l.Msg.Attachments, func(a *networkv1.Attachment) bool { return a.WorkloadId == sb.ID })
		if i < 0 {
			t.Fatal("not attached")
		}
		if e := l.Msg.Attachments[i].GetEgress(); !e.GetAllowlist() || !slices.Equal(e.GrantDomains, want) || slices.ContainsFunc(want, func(h string) bool { return slices.Contains(e.AllowDomains, h) }) {
			t.Fatalf("%v, want the grants %v", e, want)
		}
	}
	const host = "repo.example.com"
	has()
	must(t, w.m.Grantable(w.ctx, sb.ID, host))
	has() // asking opens nothing
	must(t, w.m.SetGrants(w.ctx, sb.ID, []string{host}))
	must(t, w.m.SetGrants(w.ctx, sb.ID, []string{host}))
	has(host)
	_, err := w.m.Pause(w.ctx, sb.ID)
	must(t, err)
	must(t, w.m.SetGrants(w.ctx, sb.ID, []string{host, "cdn.example.com"})) // answered while it is paused
	_, err = w.m.Resume(w.ctx, sb.ID, 0)
	must(t, err)
	has(host, "cdn.example.com")

	refused := func(id, host, text string) {
		t.Helper()
		for _, err := range []error{w.m.Grantable(w.ctx, id, host), w.m.SetGrants(w.ctx, id, []string{host})} {
			if err == nil || !strings.Contains(err.Error(), text) {
				t.Errorf("%s: %v, want %q", host, err, text)
			}
		}
	}
	for _, bad := range []string{"*.example.com", "10.0.0.1", "10.0.0.0/8", "localhost", ""} {
		refused(sb.ID, bad, "not a name like")
	}
	project = &networkv1.EgressPolicy{Allowlist: true, AllowDomains: []string{"github.com", "*.example.com"}}
	refused(sb.ID, "other.example.org", "The project's own list does not cover other.example.org")
	project.AllowDomains = []string{"github.com", "cdn.example.com", "new.example.com"} // the project took one away
	must(t, w.m.SetGrants(w.ctx, sb.ID, []string{host, "cdn.example.com", "new.example.com"}))
	has("cdn.example.com", "new.example.com")
	gone, leaves := context.WithCancel(w.ctx) // whoever takes it back need not wait for it
	leaves()
	_ = w.m.SetGrants(gone, sb.ID, nil)
	must(t, w.m.SetGrants(w.ctx, sb.ID, nil))
	has()
	refused(w.make(t, sandbox.SandboxCreate{Name: "open"}).ID, host, "no list to add to")
	refused(w.make(t, sandbox.SandboxCreate{Name: "none", Network: sandbox.NetNone, EgressAllow: []string{"github.com"}}).ID, host, "no list to add to")
}

// With a network between nodes (D353) a sandbox on a node joins its environment's
// network, its image is asked for where the node can get it, and the router reaches
// its ports at the address the server knows. While the path is down it says why.
func TestNodeSharesNetwork(t *testing.T) {
	w, f := newFarm(t)
	var down, dead error
	where, asked := "10.89.9.10", ""
	w.m = sandbox.New(sandbox.Options{Store: w.st, Config: w.cfg, Components: w.c, Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return w.now }, Nodes: f,
		FreeMemory: func() (uint64, bool) { return 0, true },
		Path:       func(string) error { return down },
		Dead:       func(string) error { return dead },
		Where:      func(node, id string) string { asked = node + "/" + id; return where },
		Image:      func(node, ref string) (string, error) { return "10.89.255.1:5100/" + ref, nil }})
	w.routing(&routes{})
	private := sandbox.SandboxCreate{Network: sandbox.NetPrivate}

	down = &nodes.Problem{Status: 503, Code: "node_no_path", Title: "The server cannot reach berlin-1"}
	if sb := w.make(t, private); sb.Backend != w.cont {
		t.Fatalf("without a path, auto put it on %s", sb.Backend)
	}
	private.Node = "berlin-1"
	if _, err := w.m.Create(w.ctx, w.env, "usr_test", private, true); code(err) != "node_no_path" {
		t.Fatalf("named, without a path: %v", err)
	}
	down = nil
	sb := w.make(t, private)
	if sb.Backend != onBerlin || f.spec.GetImage().GetRef() != "10.89.255.1:5100/"+sb.Image || strings.HasPrefix(sb.Image, "10.") {
		t.Fatalf("on %s with image %q, recorded as %q", sb.Backend, f.spec.GetImage().GetRef(), sb.Image)
	}

	_, _, err := w.m.Expose(w.ctx, sb.ID, "usr_test", sandbox.PortExpose{Port: 3000})
	must(t, err)
	if rt := table(w.m, w.ctx); len(rt) != 1 || len(rt[0].Endpoints) != 1 || rt[0].Endpoints[0].Address != where+":3000" {
		t.Fatalf("route: %+v", rt)
	}
	if asked != nd+"/"+sb.ID { // no other node may say where it is
		t.Fatalf("its address was asked of %s", asked)
	}
	// port says what the owner is told about it, wherever they look.
	port := func(state, text string) {
		t.Helper()
		got, err := w.m.Get(w.ctx, sb.ID)
		must(t, err)
		l, err := w.m.Ports(w.ctx, sb.ID)
		must(t, err)
		all, err := w.m.List(w.ctx, w.env.ID)
		must(t, err)
		i := slices.IndexFunc(all, func(x *sandbox.Sandbox) bool { return x.ID == sb.ID })
		for _, p := range []sandbox.SandboxPort{got.Ports[0], l.Items[0], all[i].Ports[0]} {
			if p.State != state || !strings.Contains(p.Message, text) || state == sandbox.PortReady && p.Message != "" {
				t.Fatalf("%s %q, want %s %q", p.State, p.Message, state, text)
			}
		}
	}
	closed := func() { // the page, and still only for who may open the port
		t.Helper()
		if rt := table(w.m, w.ctx); len(rt) != 1 || len(rt[0].Endpoints) != 0 || !strings.Contains(rt[0].GetPages().GetDeployingHtml(), "out of reach") || rt[0].RulesJson == "" {
			t.Fatalf("no way there: %+v", rt)
		}
	}
	port(sandbox.PortReady, "")
	down = &nodes.Problem{Status: 503, Code: "node_no_path", Title: "The server cannot reach berlin-1", Detail: "The path is still being set up"}
	if rt := table(w.m, w.ctx); len(rt) != 1 || len(rt[0].Endpoints) != 1 { // a restarted server knows nothing yet, and what is open goes on
		t.Fatalf("nobody can tell, and its route is gone: %+v", rt)
	}
	port(sandbox.PortReady, "")
	dead = &nodes.Problem{Status: 503, Code: "node_no_path", Title: "The server cannot reach berlin-1", Detail: "Open UDP port 51871"}
	closed()
	port(sandbox.PortError, "Open UDP port 51871")
	down, dead = nil, nil
	if rt := table(w.m, w.ctx); len(rt) != 1 || len(rt[0].Endpoints) != 1 || rt[0].Pages != nil {
		t.Fatalf("the path is back: %+v", rt)
	}
	port(sandbox.PortReady, "")
	f.away = true // its agent is away for a moment: what the router reaches does not go through it
	if rt := table(w.m, w.ctx); len(rt) != 1 {
		t.Fatalf("the node is away for a moment, and its routes are gone: %+v", rt)
	}
	f.away, where = false, "" // started before there was a network between them
	closed()
	port(sandbox.PortError, "kild devbox <name> rebuild")
	if _, _, err := w.m.Expose(w.ctx, sb.ID, "usr_test", sandbox.PortExpose{Port: 3001}); code(err) != "no_path" || !strings.Contains(err.Error(), "create a new sandbox") {
		t.Fatalf("no address to send to: %v", err)
	}
	down = &nodes.Problem{Status: 503, Code: "node_no_path", Title: "The server cannot reach berlin-1"}
	if _, _, err := w.m.Expose(w.ctx, sb.ID, "usr_test", sandbox.PortExpose{Port: 3001}); code(err) != "node_no_path" {
		t.Fatalf("exposed without a path: %v", err)
	}
}

// Each machine has its own: a short node pauses none of the server's, nor another node's.
func TestLongestIdleOnANode(t *testing.T) {
	w, _ := newFarm(t)
	w.make(t, sandbox.SandboxCreate{Name: "here", Node: "server"})
	w.make(t, sandbox.SandboxCreate{Name: "there", Node: nd})
	w.now = w.now.Add(time.Hour)
	for node, want := range map[string]string{"": "here", nd: "there", "nd_other": ""} {
		if name, pause := w.m.LongestIdle(w.ctx, node, time.Minute); name != want || (pause != nil) != (want != "") {
			t.Errorf("on %q: %q, want %q", node, name, want)
		}
	}
}
