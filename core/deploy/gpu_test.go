package deploy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/gpu"
	"github.com/oxums/kild/core/jobs"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/store"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	"github.com/oxums/kild/gen/kild/container/v1/containerv1connect"
)

// GPUs of services. The cards are made up, and given out as on a real machine:
// each to one container from its start until it ended, and a start that finds
// none fails. So what Kild counts wrong shows as a service that does not run.

const (
	big    = "nvidia/GeForce RTX 4090/24"
	small  = "nvidia/GeForce RTX 3090/24"
	broken = big + "/the driver did not answer"
)

// gpuCluster is a server with these cards, and nodes without any. Every project may use them.
func gpuCluster(t *testing.T, cards []string, nodes ...string) *cluster {
	t.Helper()
	c := newCluster(t, nodes...)
	c.one = len(nodes) == 0
	c.world.set("gpu.allowed", true)
	c.cards(placement.Server, cards...)
	return c
}

// cards changes what a machine has. What runs there goes on.
func (c *cluster) cards(name string, list ...string) {
	c.t.Helper()
	raw, err := json.Marshal(map[string]any{"gpus": append([]string{}, list...), "pullSeconds": 0.01, "startSeconds": 0.05, "stopSeconds": 0.02, "healthSeconds": 0.1, "logLinesPerMinute": 0, "tickMillis": 20})
	must(c.t, err)
	m := c.of(name)
	_, err = m.host.Update(c.ctx, "container", component.UpdateRequest{Config: raw})
	must(c.t, err)
	m.serves(c.t)
}

// oneGPU is a service's config with a GPU for each replica, and more.
func oneGPU(more map[string]any) map[string]any {
	out := map[string]any{"gpu": map[string]any{"count": 1}}
	for k, v := range more {
		out[k] = v
	}
	return out
}

// another adds a service to the environment.
func (c *cluster) another(name string, cfg map[string]any) (id string) {
	c.t.Helper()
	raw, err := json.Marshal(map[string]any{"source": map[string]any{"image": "ai:1"}, "config": cfg})
	must(c.t, err)
	id = domain.NewID("res")
	c.doc.Resources[id] = &domain.Resource{Kind: domain.KindService, Name: name, Hostname: name, Icon: domain.Icon{Kind: domain.IconLucide, Value: "server"}, Spec: raw}
	return id
}

func (c *cluster) start(resID string) (d *domain.Deployment) {
	c.t.Helper()
	must(c.t, c.st.Tx(c.ctx, func(tx store.Tx) (err error) {
		d, err = c.engine().Create(c.ctx, tx, deploy.Request{Project: c.proj, Env: c.env, Doc: c.doc, Revision: 1, Resource: resID, Title: "start"})
		return err
	}))
	return d
}

func (c *cluster) state(id string) domain.DeploymentState {
	d, err := c.st.GetDeployment(c.ctx, id)
	must(c.t, err)
	return d.State
}

// held are the starts of containers that take long, as with a large image: Kild
// has decided where they run, and their machine does not know of them yet.
type held struct {
	of      func(request string) bool
	reached atomic.Bool
	done    chan struct{}
}

func (c *cluster) hold(of func(request string) bool) (h *held, release func()) {
	h = &held{of: of, done: make(chan struct{})}
	c.mmu.Lock()
	c.late = h
	c.mmu.Unlock()
	release = sync.OnceFunc(func() { close(h.done) })
	c.t.Cleanup(release)
	return h, release
}

func (c *cluster) pulls(r *http.Request) {
	c.mmu.Lock()
	h := c.late
	c.mmu.Unlock()
	if h == nil || !strings.HasSuffix(r.URL.Path, "ContainerService/Apply") {
		return
	}
	raw, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(raw))
	if h.of(string(raw)) {
		h.reached.Store(true)
		select {
		case <-h.done:
		case <-r.Context().Done():
		}
	}
}

// hang has the driver of a machine's GPUs hang: its backend answers, and says that it does not know them yet.
func (c *cluster) hang(name string) {
	c.change(name, func(m *machine) { c.hung, c.looks = m, 0 })
}

func (c *cluster) asksHung(node string, r *http.Request) bool {
	m := c.of(node)
	c.mmu.Lock()
	defer c.mmu.Unlock()
	return m != nil && m == c.hung && strings.HasSuffix(r.URL.Path, "ContainerService/GetCapabilities")
}

// plain asks for an answer that hangs can read.
func (c *cluster) plain(node string, r *http.Request) *http.Request {
	if c.asksHung(node, r) {
		r.Header.Set("Accept-Encoding", "identity")
	}
	return r
}

func (c *cluster) hangs(node string, r *http.Request, res *http.Response) *http.Response {
	if res == nil || res.StatusCode != http.StatusOK || !c.asksHung(node, r) {
		return res
	}
	raw, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	var msg containerv1.GetCapabilitiesResponse
	if err == nil {
		err = proto.Unmarshal(raw, &msg)
	}
	why := "the GPUs of this machine have not answered yet. With several cards of NVIDIA that can take some seconds"
	if err != nil || !gpu.Pending(why) {
		c.t.Errorf("cannot have the GPUs hang: %v", err)
		return res
	}
	msg.Capabilities.GpuSupport = &containerv1.GpuSupport{Reason: why}
	raw, _ = proto.Marshal(&msg)
	res.Body, res.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
	res.Header.Del("Content-Length")
	c.mmu.Lock()
	c.looks++
	c.mmu.Unlock()
	return res
}

// kills deletes the containers of a deployment on the server's machine, without Kild's doing.
func (c *cluster) kills(depID string) {
	c.t.Helper()
	conn, err := c.of(placement.Server).host.Conn("container")
	must(c.t, err)
	cl := containerv1connect.NewContainerServiceClient(conn.HTTPClient, conn.BaseURL)
	res, err := cl.List(c.ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{deploy.LabelDeployment: depID}}))
	must(c.t, err)
	for _, w := range res.Msg.Workloads {
		_, err := cl.Delete(c.ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.Handle}))
		must(c.t, err)
	}
}

// Two services are deployed at the same moment and there is one GPU: one gets it,
// the other waits without an error, and has it as soon as the first one rests.
func TestLastGPUOnce(t *testing.T) {
	t.Parallel()
	c := gpuCluster(t, []string{big})
	c.service(oneGPU(nil), false)
	other := c.another("ai", oneGPU(nil))
	c.boot(nil)
	first, second := c.start(c.resID), c.start(other)
	c.until("one of them runs", 15*time.Second, func() bool {
		if c.state(second.ID) == domain.DeployActive {
			first, second = second, first
		}
		return c.state(first.ID) == domain.DeployActive
	})
	c.until("the other one waits", 10*time.Second, func() bool { return c.on(second.ID) == "-" })
	if s := c.state(second.ID); s.Terminal() || len(c.runs(placement.Server)) != 1 {
		t.Fatalf("the second is %s, and there run %v", s, c.runs(placement.Server))
	}
	_, err := c.engine().PauseResource(c.ctx, c.env.ID, first.ResourceID, "Ada", nil)
	must(t, err)
	c.waitState(second.ID, domain.DeployActive, 15*time.Second)
	if got := c.runs(placement.Server); len(got) != 1 || !strings.HasPrefix(got[0], second.ID) {
		t.Fatalf("there run %v, want only %s", got, second.ID)
	}
}

// A card that was promised to a service whose image is still pulled is not given
// to one that would have taken any, and started sooner.
func TestPromisedGPUStays(t *testing.T) {
	t.Parallel()
	c := gpuCluster(t, []string{big, small})
	c.service(map[string]any{"gpu": map[string]any{"count": 1, "model": "GeForce RTX 4090"}}, false)
	other := c.another("ai", oneGPU(nil))
	c.boot(nil)
	slow, release := c.hold(func(r string) bool { return strings.Contains(r, "GeForce RTX 4090") })
	a := c.start(c.resID)
	c.until("the first one is being started", 15*time.Second, slow.reached.Load)
	b := c.start(other)
	c.waitState(b.ID, domain.DeployActive, 15*time.Second)
	release()
	c.waitState(a.ID, domain.DeployActive, 15*time.Second)
}

// With one GPU the old version has to stop before the new one starts. Kild is
// killed in between: the new one runs in the end, alone.
func TestGPUCrashAtEveryStep(t *testing.T) {
	t.Parallel()
	for _, at := range []string{"draining", "draining.unrouted", "deploying.applied", "deploying.healthy"} {
		t.Run(at, func(t *testing.T) {
			t.Parallel()
			c := gpuCluster(t, []string{big})
			c.service(oneGPU(nil), false)
			var armed, hit atomic.Bool
			killed := make(chan struct{})
			c.boot(func(_ context.Context, s, _ string) error {
				switch {
				case !armed.Load():
					return nil
				case hit.Load():
					return errKilled
				case s == at && hit.CompareAndSwap(false, true):
					close(killed)
					return errKilled
				}
				return nil
			})
			v1 := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
			armed.Store(true)
			v2 := c.deploy("v2")
			select {
			case <-killed:
			case <-time.After(15 * time.Second):
				t.Fatalf("%s never came", at)
			}
			c.kill()
			c.boot(nil)
			c.waitState(v2.ID, domain.DeployActive, 20*time.Second)
			c.waitState(v1.ID, domain.DeployRemoved, 15*time.Second)
			if got := c.runs(placement.Server); len(got) != 1 || !strings.HasPrefix(got[0], v2.ID) {
				t.Fatalf("there run %v, want only %s", got, v2.ID)
			}
		})
	}
}

// Kild was restarted while a service started, and its backend is not ready to say
// what its GPUs are yet, as after every restart of the machine's agent. The
// container runs all the while: it is not taken for one that lost its card.
func TestRestartBeforeGPUsAreKnown(t *testing.T) {
	t.Parallel()
	c := gpuCluster(t, []string{big})
	c.service(oneGPU(nil), false)
	var hit atomic.Bool
	killed := make(chan struct{})
	c.boot(func(_ context.Context, s, _ string) error {
		if s == "deploying.applied" && hit.CompareAndSwap(false, true) {
			close(killed)
		}
		if hit.Load() {
			return errKilled
		}
		return nil
	})
	d := c.deploy("v1")
	select {
	case <-killed:
	case <-time.After(15 * time.Second):
		t.Fatal("it never started")
	}
	c.kill()
	c.cards(placement.Server, broken)
	c.boot(nil)
	time.Sleep(1500 * time.Millisecond) // longer than until Kild looks again (placement.recheck)
	c.cards(placement.Server, big)
	c.waitState(d.ID, domain.DeployActive, 15*time.Second)
	if got, on := c.runs(placement.Server), c.on(d.ID); len(got) != 1 || on != placement.Server {
		t.Fatalf("there run %v, and the book says %q", got, on)
	}
}

// The old version only stops for one that can start. One that fails after that
// leaves its card for the next.
func TestStopFirstForGPU(t *testing.T) {
	t.Parallel()
	c := gpuCluster(t, []string{big})
	c.service(oneGPU(nil), false)
	c.boot(nil)
	v1 := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)

	c.service(map[string]any{"gpu": map[string]any{"count": 1, "model": "GeForce RTX 3090"}}, false) // there is none
	v2 := c.deploy("v2")
	c.until("it waits", 10*time.Second, func() bool { return c.on(v2.ID) == "-" })
	time.Sleep(1200 * time.Millisecond) // it looks again meanwhile
	if s, got := c.state(v1.ID), c.runs(placement.Server); s != domain.DeployActive || len(got) != 1 || !strings.HasPrefix(got[0], v1.ID) {
		t.Fatalf("the version that serves is %s, and there run %v", s, got)
	}

	c.service(oneGPU(map[string]any{"simulateCrash": true}), false)
	v3 := c.deploy("v3")
	c.until("it fails", 20*time.Second, func() bool { return c.state(v3.ID).Terminal() })
	c.service(oneGPU(nil), false)
	v4 := c.waitState(c.deploy("v4").ID, domain.DeployActive, 15*time.Second)
	if got := c.runs(placement.Server); len(got) != 1 || !strings.HasPrefix(got[0], v4.ID) {
		t.Fatalf("there run %v, want only %s", got, v4.ID)
	}
}

// A new version is about to start when a visitor wakes the old one, which sleeps.
// The card was promised to the new one.
func TestOldVersionWakesMeanwhile(t *testing.T) {
	t.Parallel()
	c := gpuCluster(t, []string{big})
	c.service(oneGPU(nil), false)
	c.boot(nil)
	v1 := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	_, err := c.engine().SleepResource(c.ctx, c.env.ID, c.resID)
	must(t, err)
	c.until("nothing runs", 10*time.Second, func() bool { return len(c.runs(placement.Server)) == 0 })

	slow, release := c.hold(func(r string) bool { return !strings.Contains(r, v1.ID) })
	v2 := c.deploy("v2")
	c.until("the new version is being started", 15*time.Second, slow.reached.Load)
	visit, cancel := context.WithTimeout(c.ctx, 3*time.Second)
	defer cancel()
	_, err = c.engine().WakeResource(visit, c.env.ID, c.resID)
	t.Logf("the visitor got: %v", err)
	release()
	c.waitState(v2.ID, domain.DeployActive, 15*time.Second)
}

// An admin takes the right to use GPUs away. What runs goes on, also after a
// crash, and nothing of the project starts anew with a GPU until it is back.
func TestGrantTakenAway(t *testing.T) {
	t.Parallel()
	c := gpuCluster(t, []string{big, small})
	c.world.set("deploy.sleep.machine_wait", 1000)
	c.service(oneGPU(nil), false)
	c.boot(nil)
	v1 := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	runs := func() bool {
		got := c.runs(placement.Server)
		return len(got) == 1 && strings.HasPrefix(got[0], v1.ID)
	}

	c.world.set("gpu.allowed", false)
	c.kills(v1.ID)
	c.until("it runs again after a crash", 10*time.Second, runs)
	v2 := c.deploy("v2")
	time.Sleep(1500 * time.Millisecond)
	if s := c.state(v2.ID); s == domain.DeployActive || !runs() {
		t.Fatalf("the new version is %s, and there run %v", s, c.runs(placement.Server))
	}
	c.world.set("gpu.allowed", true)
	c.waitState(v2.ID, domain.DeployActive, 15*time.Second)
	c.waitState(v1.ID, domain.DeployRemoved, 15*time.Second)

	_, err := c.engine().SleepResource(c.ctx, c.env.ID, c.resID)
	must(t, err)
	c.until("nothing runs", 10*time.Second, func() bool { return len(c.runs(placement.Server)) == 0 })
	c.world.set("gpu.allowed", false)
	if _, err := c.engine().WakeNow(c.ctx, c.env.ID, c.resID); err == nil || len(c.runs(placement.Server)) != 0 {
		t.Fatalf("it woke up (%v), and there run %v", err, c.runs(placement.Server))
	}
	c.world.set("gpu.allowed", true)
	_, err = c.engine().WakeNow(c.ctx, c.env.ID, c.resID)
	must(t, err)
}

// Three replicas and one GPU: the service runs with one, and the others start by
// themselves where GPUs appear.
func TestMoreReplicasThanGPUs(t *testing.T) {
	t.Parallel()
	c := gpuCluster(t, []string{big}, "fra")
	c.service(oneGPU(map[string]any{"replicas": 3}), false)
	c.boot(nil)
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	if on := c.on(d.ID); on != "server - -" {
		t.Fatalf("on %q", on)
	}
	c.cards("fra", big, small)
	c.until("all serve", 20*time.Second, func() bool { return slices.Equal(c.live(), []string{"fra", "fra", "server"}) })
	if on := c.on(d.ID); on != "server fra fra" {
		t.Fatalf("on %q", on)
	}
}

// The GPU is on one machine and the service's volume on another: it waits, and
// its data stays where it is, with the version that serves.
func TestGPUAndVolumeApart(t *testing.T) {
	t.Parallel()
	c := gpuCluster(t, nil, "fra")
	c.cards("fra", big)
	_, key := c.onServer(nil)
	c.boot(nil)
	v1 := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	if on := c.on(v1.ID); on != placement.Server {
		t.Fatalf("on %q", on)
	}
	c.write(placement.Server, key, "precious", "rows")
	raw, err := json.Marshal(map[string]any{"source": map[string]any{"image": "web:1"}, "config": oneGPU(nil)})
	must(t, err)
	c.doc.Resources[c.resID].Spec = raw
	v2 := c.deploy("v2")
	c.until("it waits", 10*time.Second, func() bool { return c.on(v2.ID) == "-" })
	time.Sleep(1200 * time.Millisecond) // it looks again meanwhile
	if s := c.state(v1.ID); s != domain.DeployActive || len(c.runs(placement.Server)) != 1 || len(c.runs("fra")) != 0 {
		t.Fatalf("the version that serves is %s; the server runs %v, fra %v", s, c.runs(placement.Server), c.runs("fra"))
	}
	c.cards(placement.Server, small)
	c.waitState(v2.ID, domain.DeployActive, 15*time.Second)
	if on, text := c.on(v2.ID), c.read(placement.Server, key, "precious"); on != placement.Server || text != "rows" {
		t.Fatalf("on %q, and its data is %q", on, text)
	}
}

// A blue-green release needs all its replicas before it can take the traffic:
// with cards for only some of them it waits.
func TestBlueGreenWaitsForGPUs(t *testing.T) {
	t.Parallel()
	c := gpuCluster(t, []string{big, big, big})
	c.service(oneGPU(map[string]any{"replicas": 2, "release": map[string]any{"strategy": "blue-green"}}), false)
	c.boot(nil)
	v1 := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	v2 := c.deploy("v2")
	c.until("its places are decided", 10*time.Second, func() bool { return c.on(v2.ID) != "" })
	ready := func() bool {
		r, err := c.engine().GetRollout(c.ctx, v2.ID)
		return err == nil && r.State == deploy.RolloutWaiting
	}
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ready() {
			t.Fatalf("it can be switched to with its replicas on %q, and the old version has %q", c.on(v2.ID), c.on(v1.ID))
		}
	}
	c.cards(placement.Server, big, big, big, big)
	c.until("it can be switched to", 15*time.Second, ready)
}

// A sleeping service that keeps its GPU keeps it from dev boxes too, and wakes with it.
func TestDevBoxAndPromisedGPU(t *testing.T) {
	t.Parallel()
	c := gpuCluster(t, []string{big})
	c.world.set("gpu.sleep.keep", true)
	c.service(oneGPU(nil), false)
	c.boot(nil)
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	_, err := c.engine().SleepResource(c.ctx, c.env.ID, c.resID)
	must(t, err)
	c.until("nothing runs", 10*time.Second, func() bool { return len(c.runs(placement.Server)) == 0 })
	spare := func() error {
		_, err := c.engine().SpareGPU(c.ctx, placement.Server, "agent:container", gpu.Request{Count: 1}, "")
		return err
	}
	if spare() == nil {
		t.Error("a dev box can have the GPU that a sleeping service keeps")
	}
	_, err = c.engine().WakeNow(c.ctx, c.env.ID, c.resID)
	must(t, err)
	if spare() == nil {
		t.Error("a dev box can have the GPU of a service that runs")
	}
	c.world.set("gpu.sleep.keep", false)
	_, err = c.engine().SleepResource(c.ctx, c.env.ID, c.resID)
	must(t, err)
	if err := spare(); err != nil {
		t.Errorf("the service gave its GPU back, and a dev box cannot have it: %v", err)
	}
}

// A volume is moved to a machine with a GPU, and another service takes that one
// while the data is copied. The service goes back to where it was, with its data and
// its GPU: nobody was given that, though nothing ran with it meanwhile.
func TestMoveLosesItsGPU(t *testing.T) {
	t.Parallel()
	c := gpuCluster(t, []string{big}, "fra")
	vol, key := c.onServer(oneGPU(nil))
	stopped, goOn := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(goOn) })
	defer release()
	c.boot(step("move."+deploy.MoveFinishing, func() { close(stopped); <-goOn }))
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.write(placement.Server, key, "rows", "precious")
	c.cards("fra", big)
	id := c.move(vol, "fra", "").ID
	select {
	case <-stopped:
	case <-time.After(20 * time.Second):
		t.Fatal("the service was never stopped for the move")
	}
	quick := c.waitState(c.start(c.another("ai", oneGPU(nil))).ID, domain.DeployActive, 15*time.Second)
	late := c.start(c.another("late", oneGPU(nil)))
	c.until("there is none for a third", 10*time.Second, func() bool { return c.on(late.ID) == "-" })
	if on := c.on(quick.ID); on != "fra" {
		t.Fatalf("the quicker one is on %q", on)
	}
	release()
	if m := c.moved(id); m.State != deploy.MoveFailed {
		t.Fatalf("%+v", m)
	}
	c.until("it runs where it was", 10*time.Second, func() bool {
		return slices.Equal(c.runs(placement.Server), []string{d.ID + "-0"}) && slices.Equal(c.runs("fra"), []string{quick.ID + "-0"})
	})
	if on, text := c.on(d.ID), c.read(placement.Server, key, "rows"); on != placement.Server || text != "precious" || !slices.Equal(c.writers(key), []string{placement.Server}) {
		t.Fatalf("on %q with %q, and %v take writes", on, text, c.writers(key))
	}
	_, err := c.engine().PauseResource(c.ctx, c.env.ID, quick.ResourceID, "Ada", nil)
	must(t, err)
	c.waitState(late.ID, domain.DeployActive, 15*time.Second)
}

// A move is cancelled while its service starts on the other machine, so the GPU it
// had is anybody's. On its way back it is promised that GPU before it starts. When
// somebody was quicker it waits, and runs as soon as the GPU is free again.
func TestCancelMoveWithGPU(t *testing.T) {
	t.Parallel()
	for name, taken := range map[string]bool{"free": false, "taken": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := gpuCluster(t, []string{big}, "fra")
			vol, key := c.onServer(oneGPU(nil))
			back, goOn := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(goOn) })
			defer release()
			c.boot(step("move."+deploy.MoveUndoing, func() { close(back); <-goOn }))
			d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
			c.write(placement.Server, key, "rows", "precious")
			fra := c.of("fra")
			_, err := fra.host.Update(c.ctx, "container", component.UpdateRequest{Config: json.RawMessage(`{"gpus":["` + big + `"],"pullSeconds":0.01,"startSeconds":600,"stopSeconds":0.02,"tickMillis":20}`)})
			must(t, err)
			fra.serves(t)
			id := c.move(vol, "fra", "").ID
			c.until("it starts on fra", 20*time.Second, func() bool { return len(c.runs("fra")) == 1 })
			_, err = c.engine().CancelMove(c.ctx, c.env.ID, vol)
			must(t, err)
			select {
			case <-back:
			case <-time.After(20 * time.Second):
				t.Fatal("it never went back")
			}
			other := c.another("ai", oneGPU(c.only(placement.Server)))
			if taken {
				quick := c.waitState(c.start(other).ID, domain.DeployActive, 15*time.Second)
				release()
				c.moved(id)
				time.Sleep(1500 * time.Millisecond) // it looks for a GPU meanwhile, more than once
				cur, err := c.st.GetDeployment(c.ctx, d.ID)
				must(t, err)
				if got := c.runs(placement.Server); cur.State != domain.DeployActive || !slices.Equal(got, []string{quick.ID + "-0"}) {
					t.Fatalf("it does not wait: %s, %q, and there run %v", cur.State, cur.Message, got)
				}
				_, err = c.engine().PauseResource(c.ctx, c.env.ID, other, "Ada", nil)
				must(t, err)
			} else {
				slow, start := c.hold(func(r string) bool { return strings.Contains(r, d.ID) })
				release()
				c.until("it is being started on the server", 15*time.Second, slow.reached.Load)
				second := c.start(other)
				c.until("there is none for a second", 10*time.Second, func() bool { return c.on(second.ID) == "-" })
				start()
			}
			c.until("it runs where it was", 15*time.Second, func() bool {
				return slices.Equal(c.runs(placement.Server), []string{d.ID + "-0"}) && len(c.runs("fra")) == 0
			})
			if m, on, text := c.moved(id), c.on(d.ID), c.read(placement.Server, key, "rows"); m.State != deploy.MoveFailed || on != placement.Server || text != "precious" {
				t.Fatalf("on %q with %q: %+v", on, text, m)
			}
		})
	}
}

// An admin takes the right to use GPUs away, and then a volume is moved: its
// service does not start anew with a GPU of another machine.
func TestMoveWithoutGrant(t *testing.T) {
	t.Parallel()
	c := gpuCluster(t, []string{big}, "fra")
	vol, key := c.onServer(oneGPU(nil))
	c.boot(nil)
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.write(placement.Server, key, "rows", "precious")
	c.cards("fra", big)
	c.world.set("gpu.allowed", false)
	m, err := c.engine().MoveVolume(c.ctx, deploy.MoveRequest{EnvironmentID: c.env.ID, VolumeID: vol, To: "fra"})
	if err == nil {
		m = c.moved(m.ID)
		t.Logf("the move: %s, %s", m.State, m.Message)
	}
	if got := c.runs("fra"); len(got) != 0 {
		t.Fatalf("it got a GPU of fra, where %v run", got)
	}
	c.until("it runs on where it was", 10*time.Second, func() bool { return slices.Equal(c.runs(placement.Server), []string{d.ID + "-0"}) })
	if text := c.read(placement.Server, key, "rows"); text != "precious" {
		t.Fatalf("its data is %q", text)
	}
}

// The driver of one machine's GPUs hangs while a replica waits for a GPU. What runs
// there keeps its card, and a service without a GPU, on another machine, is started
// again as fast as ever.
func TestDriverHangs(t *testing.T) {
	t.Parallel()
	c := gpuCluster(t, []string{big}, "fra")
	c.cards("fra", big)
	c.world.set("placement.ask_timeout", 5000) // what it is when nobody changes it
	c.service(c.only(placement.Server), false)
	ai := c.another("ai", oneGPU(map[string]any{"replicas": 3}))
	c.boot(nil)
	web := c.waitState(c.deploy("web").ID, domain.DeployActive, 15*time.Second)
	d := c.waitState(c.start(ai).ID, domain.DeployActive, 15*time.Second)
	on := c.on(d.ID)
	c.hang("fra")
	c.until("it is looked for a GPU there", 15*time.Second, func() bool {
		c.mmu.Lock()
		defer c.mmu.Unlock()
		return c.looks > 2
	})
	from := time.Now()
	c.kills(web.ID)
	c.until("the service without a GPU runs again", 30*time.Second, func() bool { return len(c.runs(placement.Server)) == 2 })
	if took := time.Since(from); took > 3*time.Second {
		t.Errorf("the service without a GPU was away for %s", took.Round(100*time.Millisecond))
	}
	if now := c.on(d.ID); now != on || len(c.runs("fra")) != 1 {
		t.Errorf("the one with GPUs was on %q and is on %q; fra runs %v", on, now, c.runs("fra"))
	}
}

// Kild stops at the time of a scheduled run and is back when it is too late to
// begin one (deploy.cron.starting_deadline). One that had begun is seen to its end,
// one that had not is missed, and the GPU is free for the next one either way.
func TestCronWithGPUOverRestart(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{"begun": "succeeded", "not begun": "missed"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := gpuCluster(t, []string{big})
			c.world.set("deploy.cron.starting_deadline", 5000)
			c.world.set("deploy.fake.task_runtime", 7000)
			c.service(oneGPU(map[string]any{"cronSchedule": "0 0 1 1 *", "healthcheckPath": "", "domains": []any{}}), false)
			c.boot(nil)
			d := c.waitState(c.deploy("cron").ID, domain.DeployActive, 15*time.Second)
			run := func(trigger string) (last deploy.CronRun) {
				h, err := c.engine().CronHistory(c.ctx, c.proj.ID, c.env.ID, c.resID)
				must(t, err)
				if i := slices.IndexFunc(h, func(r deploy.CronRun) bool { return r.Trigger == trigger }); i >= 0 {
					last = h[i]
				}
				return last
			}
			slow, let := c.hold(func(r string) bool { return name == "not begun" && strings.Contains(r, d.ID) })
			at := time.Now()
			must(t, c.st.Tx(c.ctx, func(tx store.Tx) error {
				_, err := jobs.Enqueue(c.ctx, tx, c.cfg, deploy.JobCron, map[string]any{"deploymentId": d.ID, "at": at.Unix()})
				return err
			}))
			c.until("it is time for the run", 15*time.Second, func() bool {
				return slow.reached.Load() || run("schedule").Status == "running" && len(c.runs(placement.Server)) == 1
			})
			c.kill()
			let()
			if got := c.runs(placement.Server); len(got) == 1 != (name == "begun") {
				t.Fatalf("there run %v", got)
			}
			time.Sleep(time.Until(at.Add(5500 * time.Millisecond)))
			c.boot(nil)
			c.until("the run has ended", 20*time.Second, func() bool { r := run("schedule"); return r.Status != "" && r.Status != "running" })
			if r := run("schedule"); r.Status != want {
				t.Errorf("the run: %s, %q", r.Status, r.Message)
			}
			c.world.set("deploy.fake.task_runtime", 50)
			must(t, c.st.Tx(c.ctx, func(tx store.Tx) error {
				_, err := c.engine().RunCronNow(c.ctx, tx, c.env.ID, c.resID)
				return err
			}))
			c.until("the next run ends well", 15*time.Second, func() bool { return run("manual").Status == "succeeded" })
			c.until("no GPU is kept", 5*time.Second, func() bool { return c.on(d.ID) == "" })
		})
	}
}
