package coding

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/sandbox"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

// nodes gives the world a node "berlin", and says which volume components were used.
func (w *devWorld) nodes(down *error) (volumes func() []string) {
	var used []string
	w.d.NodeFor = func(_ sandbox.Env, want string) (string, string, error) {
		if want == "" || want == sandbox.NodeServer {
			return "", "", nil
		}
		if want != "berlin" {
			return "", "", problem(422, "unknown_node", "No such node", want)
		}
		return "nd_1", "berlin", nil
	}
	w.d.NodeUse = func(id string, _ bool) error {
		if id != "nd_1" {
			w.t.Errorf("asked about node %q", id)
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		return *down
	}
	w.d.Volumes = func(id string) (volumev1connect.VolumeServiceClient, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		used = append(used, id)
		return w.vol, nil
	}
	return func() []string {
		w.mu.Lock()
		defer w.mu.Unlock()
		return used
	}
}

// TestDevboxOnNode: a dev box and its files are on the node that was named, for
// life; without one it is on the server, whatever sandbox.node says later.
func TestDevboxOnNode(t *testing.T) {
	w := newDevWorld(t)
	var down error
	volumes := w.nodes(&down)

	here := w.create("usr_a", DevboxCreate{})
	here = w.wait(here.ID, DevRunning)
	if here.Node != "" || w.boxes.creates[0].Node != sandbox.NodeServer {
		t.Fatalf("without a node: %+v, sandbox on %q", here, w.boxes.creates[0].Node)
	}
	for _, v := range volumes() {
		if v != "v/test" {
			t.Fatalf("the server's dev box used %q", v)
		}
	}
	if _, err := w.d.Create(w.ctx, w.env, "usr_a", DevboxCreate{Repository: "acme/web", Node: "paris"}); problemCode(err) != "unknown_node" {
		t.Fatalf("an unknown node: %v", err)
	}

	n, v := len(w.boxes.creates), len(volumes())
	b := w.create("usr_a", DevboxCreate{Node: "berlin"})
	b = w.wait(b.ID, DevRunning)
	if b.Node != "nd_1" || b.NodeName != "berlin" || w.boxes.creates[n].Node != "nd_1" {
		t.Fatalf("on a node: %+v, sandbox on %q", b, w.boxes.creates[n].Node)
	}
	for _, id := range volumes()[v:] {
		if id != deploy.NodeInstance("nd_1", deploy.KindVolume) {
			t.Fatalf("its files went to %q", id)
		}
	}
	if len(volumes()) == v {
		t.Fatal("it has no volume")
	}
	// Its editor runs and has an address, as on the server (D371).
	if len(b.Ports) != 1 || !b.Ports[0].Editor || b.Ports[0].URL == "" || len(here.Ports) != 1 || b.Ports[0].Port != here.Ports[0].Port {
		t.Fatalf("ports on a node: %+v, on the server: %+v", b.Ports, here.Ports)
	}
	if on, err := w.d.OnNodes(w.ctx); err != nil || len(on) != 1 || on[0].ID != b.ID {
		t.Fatalf("OnNodes: %+v %v", on, err)
	}

	// Its node goes away: starting says so, and it stays stopped with everything it has.
	if _, err := w.d.Stop(w.ctx, w.env, b.ID); err != nil {
		t.Fatal(err)
	}
	w.wait(b.ID, DevStopped)
	w.mu.Lock()
	down = problem(409, "node_unreachable", "berlin is not connected", "Start it.")
	w.mu.Unlock()
	deleted := len(w.boxes.deleted)
	for what, do := range map[string]func(context.Context, DevEnv, string) (*Devbox, error){"start": w.d.Start, "rebuild": w.d.Rebuild} {
		if _, err := do(w.ctx, w.env, b.ID); problemCode(err) != "node_unreachable" {
			t.Fatalf("%s: %v", what, err)
		}
	}
	if got := w.wait(b.ID, DevStopped); got.SandboxID != b.SandboxID || len(w.boxes.deleted) != deleted {
		t.Fatalf("a refused start changed it: %+v", got)
	}

	// The node is removed without clearing it: the dev box is kept, and Rebuild makes a new one on the server.
	if err := w.d.LoseNode(w.ctx, "nd_1"); err != nil {
		t.Fatal(err)
	}
	lost := w.wait(b.ID, DevSetupFailed)
	if lost.Node != "" || lost.SandboxID != "" || !strings.Contains(lost.Message, "Its node berlin was removed from Kild without stopping it") || !strings.Contains(lost.Message, "Rebuild") || !strings.Contains(lost.Message, "not pushed") {
		t.Fatalf("lost: %+v", lost)
	}
	if got := w.wait(here.ID, DevRunning); got.SandboxID != here.SandboxID {
		t.Fatalf("the server's dev box changed: %+v", got)
	}
	n = len(w.boxes.creates)
	if _, err := w.d.Rebuild(w.ctx, w.env, b.ID); err != nil {
		t.Fatal(err)
	}
	if got := w.wait(b.ID, DevRunning); got.Node != "" || w.boxes.creates[n].Node != sandbox.NodeServer {
		t.Fatalf("rebuilt: %+v on %q", got, w.boxes.creates[n].Node)
	}
}

// A Dockerfile is built for the node that runs it, and what is built starts
// there. When the node could not get the image the setup fails with that reason
// and keeps the sandbox it has.
func TestDevboxDockerfileOnNode(t *testing.T) {
	w := newDevWorld(t)
	var down error
	w.nodes(&down)
	w.config("web", `{"build": {"dockerfile": "Dockerfile"}}`)
	var asked []string
	var refuse error
	w.d.Build = func(_ context.Context, b DevBuild) (string, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		asked = append(asked, b.Node)
		return "registry/x@sha256:1", refuse
	}
	b := w.wait(w.create("usr_a", DevboxCreate{Node: "berlin"}).ID, DevSetupFailed, DevRunning)
	last := w.boxes.creates[len(w.boxes.creates)-1]
	if b.State != DevRunning || fmt.Sprint(asked) != "[nd_1]" || last.Image != "registry/x@sha256:1" || last.Node != "nd_1" {
		t.Fatalf("asked for %v, started %q on %q: %+v", asked, last.Image, last.Node, b)
	}
	if here := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning); here.Node != "" || asked[1] != "" {
		t.Fatalf("on the server it asked for %q", asked[1])
	}

	w.mu.Lock()
	refuse = errors.New("the server cannot reach berlin. Test it with: kild nodes mesh test server berlin")
	w.mu.Unlock()
	n := len(w.boxes.creates)
	_, err := w.d.Rebuild(w.ctx, w.env, b.ID)
	must(t, err)
	b = w.wait(b.ID, DevSetupFailed, DevRunning)
	if b.State != DevSetupFailed || !strings.Contains(b.Message, "kild nodes mesh test server berlin") || len(w.boxes.creates) > n+1 {
		t.Fatalf("without a way to the node: %+v", b)
	}

	// It runs an image of the server's registry. While the node cannot pull that,
	// a rebuild is refused with nothing changed; when the way goes between the two
	// looks, the setup fails and the sandbox stays.
	w.mu.Lock()
	refuse = nil
	w.mu.Unlock()
	_, err = w.d.Rebuild(w.ctx, w.env, b.ID)
	must(t, err)
	b = w.wait(b.ID, DevSetupFailed, DevRunning)
	if b.State != DevRunning {
		t.Fatalf("the way is back: %+v", b)
	}
	var looks, passes int
	w.d.NodeImage = func(node, image string) (string, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if node != "nd_1" || image != "registry/x@sha256:1" {
			t.Errorf("asked for %q on %q", image, node)
		}
		if looks++; looks <= passes {
			return image, nil
		}
		return "", errors.New("the node cannot pull it. Test it with: kild nodes mesh test server berlin")
	}
	creates, deleted := len(w.boxes.creates), len(w.boxes.deleted)
	for passes = range 2 {
		looks = 0
		_, err = w.d.Rebuild(w.ctx, w.env, b.ID)
		got := w.wait(b.ID, DevSetupFailed, DevRunning)
		if (err != nil) != (passes == 0) || (got.State == DevRunning) != (passes == 0) || passes == 1 && !strings.Contains(got.Message, "kild nodes mesh test server berlin") {
			t.Fatalf("the node cannot pull its image, after %d looks: %v, %+v", passes, err, got)
		}
		if got.SandboxID != b.SandboxID || len(w.boxes.creates) != creates || len(w.boxes.deleted) != deleted {
			t.Fatalf("its sandbox went, and no other could start: %+v", got)
		}
	}
}

// Ports that cannot be forwarded cost nothing but the ports: the dev box runs,
// says why, and they get their addresses at the next look once the way is back,
// or with the next Start.
func TestPortsComeBackByThemselves(t *testing.T) {
	w := newDevWorld(t)
	var down error
	w.nodes(&down)
	l := w.lossy()
	w.config("web", `{"image": "img", "forwardPorts": [3000]}`)
	cut := problem(503, "node_no_path", "The server cannot reach berlin over the network between nodes", "Test it with: kild nodes mesh test server berlin")
	l.now(func() { l.expose = cut })
	b := w.wait(w.create("usr_a", DevboxCreate{Node: "berlin"}).ID, DevRunning)
	closed := func(b *Devbox) {
		t.Helper()
		if len(b.Ports) != 2 {
			t.Fatalf("ports: %+v", b.Ports)
		}
		for _, p := range b.Ports {
			if p.URL != "" || p.State != sandbox.PortError || !strings.Contains(p.Message, "kild nodes mesh test server berlin") {
				t.Fatalf("a port without a way there: %+v", p)
			}
		}
	}
	open := func() {
		t.Helper()
		got, _, err := w.d.Get(w.ctx, b.ID)
		must(t, err)
		for _, p := range got.Ports {
			if p.URL == "" || p.State == sandbox.PortError || p.Message != "" && p.State != PortNotListening {
				t.Fatalf("the way is back, and port %d is %+v", p.Port, p)
			}
		}
	}
	closed(b)
	if _, log, _ := w.d.Get(w.ctx, b.ID); !strings.Contains(strings.Join(log, "\n"), "port 3000 is not forwarded yet") {
		t.Fatalf("log: %s", log)
	}
	r, err := w.d.load(w.ctx, w.st, b.ID)
	must(t, err)
	w.d.Probe(w.ctx) // still cut: nothing to say that was not said
	w.d.wg.Wait()
	again, err := w.d.load(w.ctx, w.st, b.ID)
	must(t, err)
	if closed(&again.Devbox); !again.UpdatedAt.Equal(r.UpdatedAt) {
		t.Fatal("the same failure was saved again")
	}
	l.now(func() { l.expose = nil })
	w.d.Probe(w.ctx)
	w.d.wg.Wait()
	open()

	// The same with a stop and a start.
	l.now(func() { l.expose = cut })
	b = w.wait(w.create("usr_a", DevboxCreate{Node: "berlin", Name: "two"}).ID, DevRunning)
	closed(b)
	_, err = w.d.Stop(w.ctx, w.env, b.ID)
	must(t, err)
	l.now(func() { l.expose = nil })
	_, err = w.d.Start(w.ctx, w.env, b.ID)
	must(t, err)
	b = w.wait(b.ID, DevRunning)
	open()
}

func (f *fakeBoxes) Forget(ctx context.Context, id string) (string, error) {
	return "", f.Delete(ctx, id)
}

func (f *fakeBoxes) NodeGone(string) bool { return false }

// lossy is a sandbox manager and a volume driver whose calls fail or lose their
// answers: each func says what becomes of the sandbox and what the caller hears.
type lossy struct {
	*fakeBoxes
	pause, resume func(sb *sandbox.Sandbox) error
	get, del, vol error
	expose        error
	gone          string // a removed node
}

func (w *devWorld) lossy() *lossy {
	l := &lossy{fakeBoxes: w.boxes}
	w.d.Boxes = l
	w.d.Volumes = func(string) (volumev1connect.VolumeServiceClient, error) { return lossyVol{w.vol, l}, nil }
	return l
}

// now changes what fails; background work reads it too.
func (l *lossy) now(f func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f()
}

func (l *lossy) Get(ctx context.Context, id string) (*sandbox.Sandbox, error) {
	l.mu.Lock()
	err := l.get
	l.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return l.fakeBoxes.Get(ctx, id)
}

func (l *lossy) Expose(ctx context.Context, id, actor string, req sandbox.PortExpose) (*sandbox.SandboxPort, *sandbox.SandboxPortList, error) {
	l.mu.Lock()
	err := l.expose
	l.mu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	return l.fakeBoxes.Expose(ctx, id, actor, req)
}

func (l *lossy) Pause(ctx context.Context, id string) (*sandbox.Sandbox, error) {
	l.mu.Lock()
	if f := l.pause; f != nil {
		defer l.mu.Unlock()
		return nil, f(l.boxes[id])
	}
	l.mu.Unlock()
	return l.fakeBoxes.Pause(ctx, id)
}

func (l *lossy) Resume(ctx context.Context, id string, timeout int) (*sandbox.Sandbox, error) {
	l.mu.Lock()
	if f := l.resume; f != nil {
		defer l.mu.Unlock()
		return nil, f(l.boxes[id])
	}
	l.mu.Unlock()
	return l.fakeBoxes.Resume(ctx, id, timeout)
}

func (l *lossy) Delete(ctx context.Context, id string) error {
	l.mu.Lock()
	err := l.del
	l.mu.Unlock()
	if err != nil {
		return err
	}
	return l.fakeBoxes.Delete(ctx, id)
}

func (l *lossy) Forget(ctx context.Context, id string) (string, error) {
	l.mu.Lock()
	err := l.del
	l.mu.Unlock()
	if err := l.fakeBoxes.Delete(ctx, id); err != nil {
		return "", err
	}
	if err != nil {
		return err.Error(), nil
	}
	return "", nil
}

func (l *lossy) NodeGone(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return id == l.gone
}

type lossyVol struct {
	*fakeVol
	l *lossy
}

func (v lossyVol) Delete(ctx context.Context, r *connect.Request[volumev1.DeleteRequest]) (*connect.Response[volumev1.DeleteResponse], error) {
	v.l.mu.Lock()
	err := v.l.vol
	v.l.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return v.fakeVol.Delete(ctx, r)
}

// fails answers a pause or a resume with err and leaves the sandbox in state.
func fails(state string, err error) func(*sandbox.Sandbox) error {
	return func(sb *sandbox.Sandbox) error { sb.State = state; return err }
}

var (
	errNo      = problem(409, "conflict", "Cannot do it now", "busy.")
	errUnclear = problem(502, "outcome_unknown", "Not known yet", "no clear answer.")
	errAway    = problem(503, "node_unreachable", "Node not reachable", "berlin is off.")
	errEnded   = problem(409, "sandbox_ended", "Nothing left to pause", "exit 1.")
	errCannot  = problem(409, "unsupported", "This backend cannot pause sandboxes", "no checkpoints.")
	errDelete  = problem(502, "delete_failed", "The sandbox backend failed to delete the sandbox", "disk error.")
)

// TestStopLosesNothing: a stop deletes the sandbox only when there is nothing in
// it to save, says when it did not work, and finishes later when that is not known.
func TestStopLosesNothing(t *testing.T) {
	for name, c := range map[string]struct {
		pause   func(*sandbox.Sandbox) error
		get     error
		cannot  bool // its backend says it cannot checkpoint
		state   string
		deleted bool
	}{
		"clear no":                    {pause: fails(sandbox.StateRunning, errNo), state: DevRunning},
		"lost answer":                 {pause: fails(sandbox.StatePausing, errUnclear), state: DevStopping},
		"node away":                   {pause: fails(sandbox.StateRunning, errAway), state: DevStopping},
		"store error":                 {get: errors.New("database is locked"), state: DevStopping},
		"it had ended":                {pause: fails(sandbox.StateStopped, errEnded), state: DevStopped, deleted: true},
		"cannot checkpoint":           {pause: fails(sandbox.StateRunning, errCannot), cannot: true, state: DevStopped, deleted: true},
		"could checkpoint, said no":   {pause: fails(sandbox.StateRunning, errCannot), state: DevRunning},
		"not on the backend, it says": {pause: fails(sandbox.StateRunning, problem(404, "not_found", "Not on the backend", "gone.")), state: DevRunning},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDevWorld(t)
			l := w.lossy()
			b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
			had := len(w.boxes.deleted)
			w.boxes.set(b.SandboxID, func(sb *sandbox.Sandbox) { sb.CanCheckpoint = !c.cannot })
			l.now(func() { l.pause, l.get = c.pause, c.get })
			got, err := w.d.Stop(w.ctx, w.env, b.ID)
			if (err == nil) != (c.state == DevStopped) || err == nil && got.State != DevStopped {
				t.Fatalf("stop: %+v %v", got, err)
			}
			r, lerr := w.d.load(w.ctx, w.st, b.ID)
			must(t, lerr)
			if r.State != c.state || (r.SandboxID == "") != c.deleted || (len(w.boxes.deleted) > had) != c.deleted || !w.vol.has(volID(b.ID, "")) {
				t.Fatalf("%s, sandbox %q, deleted %d: %s", r.State, r.SandboxID, len(w.boxes.deleted)-had, r.Message)
			}
			if err != nil && !strings.Contains(r.Message, err.Error()) {
				t.Fatalf("the message does not say why: %q", r.Message)
			}
			if c.state != DevStopping {
				return
			}
			w.d.Probe(w.ctx) // still no answer
			w.d.wg.Wait()
			if r, _ := w.d.load(w.ctx, w.st, b.ID); r.State != DevStopping || len(w.boxes.deleted) != had {
				t.Fatalf("asked again: %+v", r.Devbox)
			}
			l.now(func() { l.pause, l.get = nil, nil })
			w.settle(b.ID)
			sb, err := w.boxes.Get(w.ctx, b.SandboxID)
			must(t, err)
			if w.stored(b.ID) != DevStopped || sb.State != sandbox.StatePaused {
				t.Fatalf("settled: %s, sandbox %s", w.stored(b.ID), sb.State)
			}
		})
	}
}

// settle looks at a dev box until it has stopped.
func (w *devWorld) settle(id string) {
	w.t.Helper()
	for end := time.Now().Add(10 * time.Second); w.stored(id) == DevStopping; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			w.t.Fatal("it never stopped")
		}
		w.d.Probe(w.ctx)
	}
}

func (w *devWorld) stored(id string) string {
	w.t.Helper()
	r, err := w.d.load(w.ctx, w.st, id)
	must(w.t, err)
	return r.State
}

// TestStartLosesNothing: only a clear no costs the saved memory. Otherwise it stays stopped, and Start works again.
func TestStartLosesNothing(t *testing.T) {
	for name, c := range map[string]struct {
		pausing       bool // the answer to its pause was lost
		pause, resume func(*sandbox.Sandbox) error
		get           error
		cold          bool
	}{
		"lost answer":         {resume: fails(sandbox.StateResuming, errUnclear)},
		"node away":           {resume: fails(sandbox.StatePaused, errAway)},
		"store error":         {get: errors.New("database is locked")},
		"still pausing":       {pausing: true, pause: fails(sandbox.StatePausing, errUnclear)},
		"removed node's":      {resume: fails(sandbox.StateLost, errUnclear)},
		"clear no":            {resume: fails(sandbox.StatePaused, errNo), cold: true},
		"ended while pausing": {pausing: true, pause: fails(sandbox.StateStopped, errEnded), cold: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDevWorld(t)
			l := w.lossy()
			b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
			_, err := w.d.Stop(w.ctx, w.env, b.ID)
			must(t, err)
			creates, deleted := len(w.boxes.creates), len(w.boxes.deleted)
			if c.pausing {
				w.boxes.set(b.SandboxID, func(sb *sandbox.Sandbox) { sb.State = sandbox.StatePausing })
			}
			l.now(func() { l.pause, l.resume, l.get = c.pause, c.resume, c.get })
			_, err = w.d.Start(w.ctx, w.env, b.ID)
			must(t, err)
			if c.cold {
				got := w.wait(b.ID, DevRunning)
				last := w.boxes.creates[len(w.boxes.creates)-1]
				if got.SandboxID == b.SandboxID || !strings.Contains(got.Notice, "started fresh") || last.Mounts[0].VolumeID != volID(b.ID, "") {
					t.Fatalf("a cold start on its volume: %+v", got)
				}
				return
			}
			got := w.wait(b.ID, DevStopped)
			if got.SandboxID != b.SandboxID || len(w.boxes.creates) != creates || len(w.boxes.deleted) != deleted || !strings.Contains(got.Message, "nothing of it was deleted") {
				t.Fatalf("not kept: %+v", got)
			}
			if name == "removed node's" {
				return
			}
			l.now(func() { l.pause, l.resume, l.get = nil, nil, nil })
			_, err = w.d.Start(w.ctx, w.env, b.ID)
			must(t, err)
			if got = w.wait(b.ID, DevRunning); got.SandboxID != b.SandboxID || got.Notice != "" {
				t.Fatalf("started again: %+v", got)
			}
		})
	}
}

// TestDevboxShowsHalfway: what a sandbox half-way through a pause or a resume looks like.
func TestDevboxShowsHalfway(t *testing.T) {
	w := newDevWorld(t)
	l := w.lossy()
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	for state, want := range map[string]string{sandbox.StatePausing: DevStopping, sandbox.StateResuming: DevStarting, sandbox.StateLost: DevStopped, sandbox.StatePaused: DevStopped, sandbox.StateRunning: DevRunning} {
		w.boxes.set(b.SandboxID, func(sb *sandbox.Sandbox) { sb.State = state })
		if got, _, err := w.d.Get(w.ctx, b.ID); err != nil || got.State != want {
			t.Errorf("sandbox %s: shown as %s, want %s (%v)", state, got.State, want, err)
		}
	}
	l.now(func() { l.get = errors.New("database is locked") })
	if got, _, err := w.d.Get(w.ctx, b.ID); err != nil || got.State != DevRunning {
		t.Errorf("an error that says nothing about it: %+v %v", got, err)
	}
}

// TestDeleteKeepsWhatStays: the record goes only once the sandbox and the volumes did, or by force.
func TestDeleteKeepsWhatStays(t *testing.T) {
	w := newDevWorld(t)
	l := w.lossy()
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	l.now(func() { l.del = errDelete })
	if err := w.d.Delete(w.ctx, b.ID); problemCode(err) != "delete_failed" {
		t.Fatalf("its sandbox stays: %v", err)
	}
	if got := w.wait(b.ID, DevRunning); got.SandboxID != b.SandboxID || !w.vol.has(volID(b.ID, "")) || !strings.Contains(got.Message, "could not be deleted") {
		t.Fatalf("kept: %+v", got)
	}
	l.now(func() { l.del, l.vol = nil, connect.NewError(connect.CodeUnavailable, errors.New("the disk is busy")) })
	err := w.d.Delete(w.ctx, b.ID)
	if problemCode(err) != "delete_failed" || !strings.Contains(err.Error(), "the disk is busy") || !strings.Contains(err.Error(), "?force=true") {
		t.Fatalf("its volume stays: %v", err)
	}
	if got := w.wait(b.ID, DevStopped); got.SandboxID != "" || !strings.Contains(got.Message, volID(b.ID, "")) {
		t.Fatalf("kept without its sandbox: %+v", got)
	}
	l.now(func() { l.vol = nil })
	must(t, w.d.Delete(w.ctx, b.ID))
	if _, _, err := w.d.Get(w.ctx, b.ID); !isNotFound(err) || w.vol.has(volID(b.ID, "")) {
		t.Fatalf("deleted: %v", err)
	}

	b = w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	l.now(func() { l.del, l.vol = errDelete, errors.New("the disk is busy") })
	left, err := w.d.Forget(w.ctx, b.ID)
	if err != nil || !strings.Contains(left, "disk error") || !strings.Contains(left, volID(b.ID, "")) || strings.Contains(left, "force") {
		t.Fatalf("left %q, %v", left, err)
	}
	if _, _, err := w.d.Get(w.ctx, b.ID); !isNotFound(err) {
		t.Fatalf("forgotten: %v", err)
	}
	// A delete_failed that carries a 404 is a failure too, not "already deleted".
	if isNotFound(problem(404, "delete_failed", "", "")) {
		t.Fatal("delete_failed counts as deleted")
	}
}

// TestVolumesOfRemovedNode: nobody is left to ask, so its dev box can go. A
// driver on the server that is only off is another matter.
func TestVolumesOfRemovedNode(t *testing.T) {
	w := newDevWorld(t)
	var down error
	w.nodes(&down)
	for node, ok := range map[string]bool{"berlin": true, "": false} {
		b := w.create("usr_a", DevboxCreate{Node: node})
		w.wait(b.ID, DevRunning)
		volumes := w.d.Volumes
		w.d.Volumes = func(id string) (volumev1connect.VolumeServiceClient, error) {
			return nil, fmt.Errorf("component instance %s: %w", id, component.ErrNotFound)
		}
		if err := w.d.Delete(w.ctx, b.ID); (err == nil) != ok {
			t.Errorf("node %q: %v", node, err)
		}
		w.d.Volumes = volumes
	}
}

// TestRemovedMemberIsStopped: until it really stopped it does not say so, and a
// delete that fails is tried again.
func TestRemovedMemberIsStopped(t *testing.T) {
	w := newDevWorld(t)
	l := w.lossy()
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	w.mu.Lock()
	w.allowed["usr_a"] = false
	w.mu.Unlock()
	l.now(func() { l.pause = fails(sandbox.StatePausing, errUnclear) })
	w.d.Probe(w.ctx)
	w.d.wg.Wait()
	r, err := w.d.load(w.ctx, w.st, b.ID)
	must(t, err)
	if r.State != DevStopping || r.RemovedAt == nil || r.SandboxID != b.SandboxID {
		t.Fatalf("it still runs: %+v", r.Devbox)
	}
	l.now(func() { l.pause = nil })
	w.settle(b.ID)
	if got := w.wait(b.ID, DevStopped); got.RemovedAt == nil || !strings.Contains(got.Message, "no longer has access") {
		t.Fatalf("stopped: %+v", got)
	}
	w.set(SetDevMemberGrace.Key, 0)
	l.now(func() { l.del = errDelete })
	w.d.Probe(w.ctx)
	if got := w.wait(b.ID, DevStopped); got.SandboxID != b.SandboxID {
		t.Fatalf("kept while its sandbox stays: %+v", got)
	}
	l.now(func() { l.del = nil })
	w.d.Probe(w.ctx)
	if _, _, err := w.d.Get(w.ctx, b.ID); !isNotFound(err) {
		t.Fatalf("deleted at the next check: %v", err)
	}
}

// TestNodeRemovedUnnoticed: the server stopped between removing a node and
// telling its dev boxes. They show it at once, and the next check settles it.
func TestNodeRemovedUnnoticed(t *testing.T) {
	w := newDevWorld(t)
	var down error
	w.nodes(&down)
	b := w.create("usr_a", DevboxCreate{Node: "berlin"})
	w.wait(b.ID, DevRunning)
	here := w.create("usr_a", DevboxCreate{})
	w.wait(here.ID, DevRunning)
	l := w.lossy()
	l.now(func() { l.gone = "nd_1" })
	if got, _, err := w.d.Get(w.ctx, b.ID); err != nil || got.State != DevSetupFailed || !strings.Contains(got.Message, "berlin was removed") {
		t.Fatalf("shown: %+v %v", got, err)
	}
	w.d.Probe(w.ctx)
	r, err := w.d.load(w.ctx, w.st, b.ID)
	must(t, err)
	if r.State != DevSetupFailed || r.Node != "" || r.SandboxID != "" || r.VolumeDriver != "" || !strings.Contains(r.Message, "without stopping it") {
		t.Fatalf("stored: %+v", r.Devbox)
	}
	if w.stored(here.ID) != DevRunning {
		t.Fatal("the server's own dev box changed")
	}
	_, err = w.d.Rebuild(w.ctx, w.env, b.ID)
	must(t, err)
	if got := w.wait(b.ID, DevRunning); got.Node != "" {
		t.Fatalf("rebuilt: %+v", got)
	}
}

// A backend that keeps refusing to save must not keep a removed member's shell
// alive: the sandbox goes, and the files stay on their volume.
func TestRemovedMemberIsStoppedWhateverItTakes(t *testing.T) {
	w := newDevWorld(t)
	l := w.lossy()
	b := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	w.mu.Lock()
	w.allowed["usr_a"] = false
	w.mu.Unlock()
	l.now(func() { l.pause = fails(sandbox.StateRunning, errNo) })
	w.d.Probe(w.ctx)
	if got := w.wait(b.ID, DevStopped); got.SandboxID != "" || got.RemovedAt == nil {
		t.Fatalf("it still runs: %+v", got)
	}
	if _, err := w.boxes.Get(w.ctx, b.SandboxID); !isNotFound(err) || !w.vol.has(volID(b.ID, "")) {
		t.Fatalf("its sandbox: %v, its volume is kept: %v", err, w.vol.has(volID(b.ID, "")))
	}
}
