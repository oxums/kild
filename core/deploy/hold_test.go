package deploy_test

// Holds (D434, hold.go): what becomes of a replaced deployment that workflow runs still need.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/activator"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// keeper is a world whose service has workflows, and the deployments that runs of them need.
type keeper struct {
	*world
	log logSink

	mu     sync.Mutex
	need   map[string]bool
	err    error // of the holder, instead of an answer
	asked  map[string]bool
	rested []string // came to rest after their steps

	digest func(ctx context.Context, project, ref string) (string, error) // which image a tag names
}

func newKeeper(t *testing.T) *keeper {
	t.Helper()
	k := &keeper{world: newWorld(t), need: map[string]bool{}, asked: map[string]bool{}}
	for key, v := range map[string]any{
		"deploy.hold.check_interval": 3_600_000, "deploy.sleep.check_interval": 3_600_000, // the tests look themselves
		"deploy.hold.resume_window": 0, "deploy.hold.idle_timeout": 1000,
	} {
		k.set(key, v)
	}
	k.version(`{"image":"web:1"}`)
	return k
}

// version is what the next deployment runs, with two replicas.
func (k *keeper) version(source string) {
	k.setSpec(`{"source":` + source + `,"config":{"workflows":true,"healthcheckPath":"/health","replicas":2,"domains":[{"host":"` + host + `","port":8080}]}}`)
}

// start is boot with a holder and logs.
func (k *keeper) start(hook func(ctx context.Context, step, depID string) error) {
	k.world.mu.Lock()
	defer k.world.mu.Unlock()
	k.runner = jobs.New(k.st, k.cfg)
	k.eng = deploy.New(deploy.Options{Store: k.st, Config: k.cfg, Jobs: k.runner, Components: k.spy, Version: "test", Logger: slog.New(slog.DiscardHandler), Logs: k.log.add, Hook: hook})
	k.eng.SetHolder(func(_ context.Context, project, env string, ds []*domain.Deployment) (map[string]bool, error) {
		k.mu.Lock()
		defer k.mu.Unlock()
		if project != k.proj.ID || env != k.env.ID {
			k.t.Errorf("asked about %s in %s", env, project)
		}
		out := map[string]bool{}
		for _, d := range ds {
			k.asked[d.ID] = true
			out[d.ID] = k.need[d.ID]
		}
		if k.err != nil {
			return nil, k.err
		}
		return out, nil
	}, func(d *domain.Deployment) {
		k.mu.Lock()
		defer k.mu.Unlock()
		k.rested = append(k.rested, d.ID)
	})
	k.eng.SetImageDigest(k.digest)
	k.runner.Start(k.ctx)
	k.eng.Start(k.ctx)
}

// needs says which deployments the runs need from now on.
func (k *keeper) needs(ids ...string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.need = map[string]bool{}
	for _, id := range ids {
		k.need[id] = true
	}
}

// at waits until a replaced deployment is at a step.
func (k *keeper) at(id, step string) *domain.Deployment {
	k.t.Helper()
	var d *domain.Deployment
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		var err error
		if d, err = k.st.GetDeployment(k.ctx, id); err == nil && d.State == domain.DeployDraining && d.Step == step {
			return d
		}
	}
	k.t.Fatalf("deployment %s is %s at %q (%s), want it draining at %q\n%s", id, d.State, d.Step, d.Message, step, k.log.all())
	return nil
}

// check is one pass over the kept versions. One that comes before the last drain job is written down as done leaves what it
// finds to the next pass, a minute later, and here is none.
func (k *keeper) check() {
	k.t.Helper()
	k.jobsEnd()
	must(k.t, k.engine().CheckKept(k.ctx))
}

// told are the versions that came to rest once their steps were done, as the engine of the runs heard it.
func (k *keeper) told(want ...string) {
	k.t.Helper()
	k.eventually("whoever waits hears that it rests", func() bool {
		k.mu.Lock()
		defer k.mu.Unlock()
		return slices.Equal(k.rested, want)
	})
}

// attached is what of a deployment is on the private network.
func (k *keeper) attached(id string) (out []*networkv1.Attachment) {
	k.t.Helper()
	n, err := k.spy.Network(k.inst["net"])
	must(k.t, err)
	res, err := n.ListAttachments(k.ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{}))
	must(k.t, err)
	for _, a := range res.Msg.Attachments {
		if strings.HasPrefix(a.WorkloadId, id+"-") {
			out = append(out, a)
		}
	}
	return out
}

// names are what a deployment is found under on the private network.
func (k *keeper) names(id string) (out []string) {
	k.t.Helper()
	for _, a := range k.attached(id) {
		out = append(out, a.Aliases...)
	}
	return out
}

// routed are the deployments that get new requests.
func (k *keeper) routed() (out []string) {
	k.t.Helper()
	if r := k.routeOf(); r != nil {
		for _, e := range r.Endpoints {
			if e.State != ingressv1.EndpointState_ENDPOINT_STATE_DRAINING && !slices.Contains(out, e.DeploymentId) {
				out = append(out, e.DeploymentId)
			}
		}
	}
	return out
}

// ask is what a workflow run does before it sends its request to a version.
func (k *keeper) ask(id string) error {
	addr, err := k.engine().AddressOf(k.ctx, id, 8080, "run_1")
	if err == nil && addr == "" {
		k.t.Error("no address")
	}
	return err
}

// jobsEnd waits until no job is left that stops a deployment.
func (k *keeper) jobsEnd() {
	k.t.Helper()
	k.eventually("the job ended", func() bool {
		list, err := k.st.ListJobs(k.ctx, store.JobFilter{}, store.Page{Limit: 100})
		must(k.t, err)
		return !slices.ContainsFunc(list.Items, func(j *domain.Job) bool {
			return j.Kind == deploy.JobDrain && (j.State == domain.JobPending || j.State == domain.JobRunning)
		})
	})
}

func why(err error) string {
	f := (*activator.Failure)(nil)
	if errors.As(err, &f) {
		return f.Reason
	}
	return fmt.Sprint(err)
}

// TestOldVersionIsKept is the life of a version that runs still need: it
// leaves the routes and the private network, sleeps, wakes for a run with one
// replica that nothing else finds, sleeps again, and ends when no run needs it.
func TestOldVersionIsKept(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	k.start(nil)
	v1 := k.up("v1")
	if n := k.names(v1.ID); !slices.Contains(n, "web") {
		t.Fatalf("while it serves its names are %v", n)
	}
	k.needs(v1.ID)
	k.version(`{"image":"web:2"}`)
	v2 := k.up("v2")
	d := k.at(v1.ID, "held")
	if d.Message != "Kept asleep for its workflow runs" || !deploy.Kept(d) || deploy.Awake(d) || deploy.Standing(d) != "asleep" {
		t.Errorf("%q stands as %s", d.Message, deploy.Standing(d))
	}
	k.told(v1.ID)
	k.converged(v2)
	if n := len(k.workloads(v1.ID)); n != 0 {
		t.Errorf("%d replicas of a version that sleeps", n)
	}
	if cur, err := k.engine().Current(k.ctx, k.env.ID, k.resID); err != nil || cur.ID != v2.ID {
		t.Errorf("new runs begin in %v, %v", cur, err)
	}
	k.check()
	k.at(v1.ID, "held")

	must(t, k.ask(v1.ID))
	d = k.at(v1.ID, "awake")
	ws := k.workloads(v1.ID)
	if len(ws) != 1 || ws[0].Spec.Image.GetRef() != "web:1" || !deploy.Awake(d) {
		t.Fatalf("awake with %d replicas, of %v", len(ws), ws)
	}
	if n := k.names(v1.ID); len(n) != 0 {
		t.Errorf("others find it as %v", n)
	}
	if r := k.routed(); !slices.Equal(r, []string{v2.ID}) {
		t.Errorf("the traffic goes to %v", r)
	}
	step := k.engine().Busy(v1.ID)
	time.Sleep(1100 * time.Millisecond)
	k.engine().RestIdle(k.ctx)
	k.at(v1.ID, "awake")
	step()
	k.engine().RestIdle(k.ctx) // the time begins when the step ends
	k.at(v1.ID, "awake")
	time.Sleep(1100 * time.Millisecond)
	k.engine().RestIdle(k.ctx)
	k.at(v1.ID, "held")
	if n := len(k.workloads(v1.ID)); n != 0 {
		t.Errorf("%d replicas after its rest", n)
	}
	k.told(v1.ID) // nothing waited for this one

	must(t, k.ask(v1.ID))
	k.needs()
	step = k.engine().Busy(v1.ID) // its runs went on elsewhere, and one step still runs here
	k.check()
	k.at(v1.ID, "awake")
	step()
	k.check()
	k.waitState(v1.ID, domain.DeployRemoved, 10*time.Second)
	k.converged(v2, v1)
}

// TestHeldImageKept: the image of a version that sleeps for its runs is in use
// for the registry and for the clean-up of images, and is not any more once it ended.
func TestHeldImageKept(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	k.start(nil)
	k.version(`{"repo":"github.com/acme/web","branch":"main"}`)
	v1 := k.up("v1")
	_, digest, _ := strings.Cut(v1.ImageDigest, "@")
	if digest == "" {
		t.Fatalf("it was built as %q", v1.ImageDigest)
	}
	k.needs(v1.ID)
	k.version(`{"image":"web:2"}`)
	k.up("v2")
	k.at(v1.ID, "held")
	used := func() (registry, machine bool) {
		t.Helper()
		protect, err := deploy.ProtectedImages(k.st)(k.ctx)
		must(t, err)
		need, err := k.engine().NeededImages(k.ctx)
		must(t, err)
		return protect("any", digest), slices.ContainsFunc(need, func(n deploy.ImageNeed) bool {
			return n.DeploymentID == v1.ID && n.Image == v1.ImageDigest && n.On("server")
		})
	}
	if a, b := used(); !a || !b {
		t.Errorf("while it sleeps its image is kept in the registry %v, on the server %v", a, b)
	}
	k.needs()
	k.check()
	k.waitState(v1.ID, domain.DeployRemoved, 10*time.Second)
	if a, b := used(); a || b {
		t.Errorf("after its end its image is kept in the registry %v, on the server %v", a, b)
	}
}

// TestTagThatMoves: a version keeps the image its tag named when it was
// deployed, also when the tag names another one by the time it starts again.
// Without an answer from the registry it starts by its tag, and says so.
func TestTagThatMoves(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	var asked atomic.Int32
	var fails atomic.Bool
	var now atomic.Value
	a, b := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	now.Store(a)
	k.digest = func(_ context.Context, project, ref string) (string, error) {
		if asked.Add(1); project != k.proj.ID || ref != "web:1" {
			t.Errorf("looked up %q for %s", ref, project)
		}
		if fails.Load() {
			return "", errors.New("the registry does not answer")
		}
		return now.Load().(string), nil
	}
	k.start(nil)
	v1 := k.up("v1")
	k.needs(v1.ID)
	now.Store(b)
	v2 := k.up("the same tag")
	k.at(v1.ID, "held")
	must(t, k.ask(v1.ID))
	for id, want := range map[string]string{v1.ID: a, v2.ID: b} {
		list := k.workloads(id)
		if len(list) == 0 {
			t.Errorf("nothing of %s runs", id)
		}
		for _, w := range list {
			if w.Spec.Image.Digest != want {
				t.Errorf("%s runs %v, want %s", id, w.Spec.Image, want)
			}
		}
	}
	v3 := k.up("and again")
	if deploy.SameCode(v1, v2) || !deploy.SameCode(v2, v3) {
		t.Errorf("%s, %s and %s: the first two are not the same code, the last two are", v1.ImageDigest, v2.ImageDigest, v3.ImageDigest)
	}

	fails.Store(true)
	if v4 := k.up("no answer"); v4.ImageDigest != "" || deploy.SameCode(v3, v4) || !strings.Contains(k.log.all(), "the registry does not answer") {
		t.Errorf("without an answer it runs %q\n%s", v4.ImageDigest, k.log.all())
	}
	n := asked.Load()
	k.setSpec(`{"source":{"image":"web:1"}}`)
	if v5 := k.up("no workflows"); v5.ImageDigest != "" || asked.Load() != n {
		t.Errorf("a service without workflows: %q, asked %d times", v5.ImageDigest, asked.Load()-n)
	}
}

// TestStepsEndBeforeTheStop: the steps that run in a version end before it is
// stopped, whether runs need it afterwards or not. It gets no other work
// meanwhile, and does not hold up one of the workers for jobs.
func TestStepsEndBeforeTheStop(t *testing.T) {
	t.Parallel()
	for _, needed := range []bool{true, false} {
		k := newKeeper(t)
		k.start(nil)
		v1 := k.up("v1")
		if needed {
			k.needs(v1.ID)
		}
		var ended, early atomic.Bool
		k.spy.mu.Lock()
		k.spy.onStop = func(workload string) {
			if strings.HasPrefix(workload, v1.ID) && !ended.Load() {
				early.Store(true)
			}
		}
		k.spy.mu.Unlock()
		if now, _ := k.engine().GoesOn(v1); !now {
			t.Error("its runs do not go on while it serves")
		}
		one, two := k.engine().Busy(v1.ID), k.engine().Busy(v1.ID)
		k.version(`{"image":"web:2"}`)
		v2 := k.up("v2")
		d := k.at(v1.ID, "finishing")
		k.eventually("it left the network", func() bool { return len(k.names(v1.ID)) == 0 })
		if r := k.routed(); !slices.Equal(r, []string{v2.ID}) {
			t.Errorf("the traffic goes to %v", r)
		}
		if now, soon := k.engine().GoesOn(d); now || !soon {
			t.Errorf("while it finishes another run of it goes on there now %v, soon %v", now, soon)
		}
		k.jobsEnd()
		one()
		time.Sleep(300 * time.Millisecond)
		if n := len(k.workloads(v1.ID)); n != 2 || early.Load() {
			t.Errorf("one step still runs, and it has %d replicas", n)
		}
		ended.Store(true)
		two()
		if needed {
			k.at(v1.ID, "held")
		} else {
			k.waitState(v1.ID, domain.DeployRemoved, 10*time.Second)
		}
		if n := len(k.workloads(v1.ID)); n != 0 || early.Load() {
			t.Errorf("needed %v: %d replicas, stopped too early %v", needed, n, early.Load())
		}
		k.kill()
	}
}

// TestStepThatTakesTooLong: a step cannot hold up the end of a version forever.
func TestStepThatTakesTooLong(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	k.set("deploy.hold.finish_timeout", 400)
	k.start(nil)
	v1 := k.up("v1")
	k.needs(v1.ID)
	defer k.engine().Busy(v1.ID)()
	k.up("v2")
	k.at(v1.ID, "held")
	if l := k.log.all(); !strings.Contains(l, "A step still ran after 400ms (deploy.hold.finish_timeout): it is cut off and runs again") {
		t.Errorf("the log says nothing of it:\n%s", l)
	}
}

// TestCrashWithKeptVersion kills the server at every point of a version's end
// and of its later life. It comes to rest, is still kept, and wakes; and once
// nobody needs it, it ends.
func TestCrashWithKeptVersion(t *testing.T) {
	for _, step := range []string{"draining", "draining.unrouted", "finishing", "resting", "waking", "awake", "ending", "stopping"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			k := newKeeper(t)
			var armed atomic.Value
			armed.Store("")
			var dead atomic.Bool
			died := make(chan struct{})
			k.start(func(_ context.Context, s, _ string) error {
				if dead.Load() {
					return errKilled
				}
				if s == armed.Load() && dead.CompareAndSwap(false, true) {
					close(died)
					return errKilled
				}
				return nil
			})
			dies := func() {
				t.Helper()
				select {
				case <-died:
				case <-time.After(15 * time.Second):
					t.Fatalf("it never came to %s\n%s", armed.Load(), k.log.all())
				}
				k.kill()
			}
			v1 := k.up("v1")
			k.needs(v1.ID)
			if step == "draining" || step == "draining.unrouted" || step == "resting" {
				armed.Store(step)
			}
			var done func()
			if step == "finishing" || step == "stopping" {
				done = k.engine().Busy(v1.ID)
			}
			k.version(`{"image":"web:2"}`)
			v2 := k.up("v2")
			switch step {
			case "draining", "draining.unrouted":
				dies()
			case "resting": // it is stopped, and that is written down nowhere: nobody waits for answers of it
				dies()
				k.set("deploy.hold.resume_window", 600_000)
				k.start(nil)
				k.told(v1.ID)
			case "finishing":
				d := k.at(v1.ID, "finishing")
				k.kill()
				done()
				k.set("deploy.hold.resume_window", 700)
				k.start(nil)
				if now, _ := k.engine().GoesOn(d); !now {
					t.Error("after the restart its containers are not asked for the answers they have")
				}
				if n := len(k.workloads(v1.ID)); n != 2 {
					t.Errorf("%d replicas right after the restart", n)
				}
			case "waking", "awake":
				k.at(v1.ID, "held")
				if step == "waking" {
					k.reports(func(list []*containerv1.Workload) {
						for _, x := range list {
							if strings.HasPrefix(x.WorkloadId, v1.ID) {
								x.State, x.Health = containerv1.WorkloadState_WORKLOAD_STATE_STARTING, containerv1.Health_HEALTH_UNSPECIFIED
							}
						}
					})
				}
				eng := k.engine()
				woke := make(chan error, 1)
				go func() { _, err := eng.AddressOf(k.ctx, v1.ID, 8080, "run_1"); woke <- err }()
				k.at(v1.ID, step)
				if step == "awake" {
					must(t, <-woke)
				}
				k.kill()
				k.reports(nil)
			case "ending":
				k.at(v1.ID, "held")
				armed.Store("draining")
				k.needs()
				k.check()
				dies()
			case "stopping": // nobody needs it when its last step ends, and no job is left that would stop it
				k.at(v1.ID, "finishing")
				k.jobsEnd()
				armed.Store("draining")
				k.needs()
				done()
				dies()
			}
			if k.engine() == nil {
				k.start(nil)
			}
			if step != "ending" && step != "stopping" {
				if step == "awake" {
					// Its idle time begins with the first pass after the restart, which a busy machine does late. Kild looks again and again, too.
					k.eventually("it rests again", func() bool {
						k.engine().RestIdle(k.ctx)
						d, err := k.st.GetDeployment(k.ctx, v1.ID)
						return err == nil && d.Step == "held"
					})
				}
				k.at(v1.ID, "held")
				if n := len(k.workloads(v1.ID)); n != 0 {
					t.Errorf("%d replicas at its rest", n)
				}
				must(t, k.ask(v1.ID))
				k.at(v1.ID, "awake")
				k.needs()
				k.check()
			}
			k.converged(v2, v1)
		})
	}
}

// TestOldVersionsTakeTurns: only so many old versions of a service are awake
// at once. Another one waits, and has its turn once one of them has a break.
func TestOldVersionsTakeTurns(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	k.set("deploy.hold.max_awake", 1)
	k.set("deploy.hold.idle_timeout", 600_000)
	k.start(nil)
	var l []*domain.Deployment
	var ids []string
	for i := range 3 {
		k.version(fmt.Sprintf(`{"image":"web:%d"}`, i))
		d := k.up(fmt.Sprint("v", i))
		l, ids = append(l, d), append(ids, d.ID)
		k.needs(ids...)
	}
	k.at(l[0].ID, "held")
	k.at(l[1].ID, "held")
	k.set("deploy.sleep.check_interval", 1000) // one that is refused may ask again after this, and the other one sleeps earlier
	must(t, k.ask(l[1].ID))
	must(t, k.ask(l[1].ID)) // its own turn goes on
	err := k.ask(l[0].ID)
	if why(err) != "turn" || !strings.Contains(err.Error(), "deploy.hold.max_awake") {
		t.Fatalf("a second one: %v", err)
	}
	k.at(l[0].ID, "held")
	step := k.engine().Busy(l[1].ID)
	time.Sleep(1100 * time.Millisecond)
	k.engine().RestIdle(k.ctx)
	if why(k.ask(l[0].ID)) != "turn" {
		t.Error("the one that is awake was stopped in the middle of a step")
	}
	step()
	time.Sleep(1100 * time.Millisecond)
	k.engine().RestIdle(k.ctx)
	k.at(l[1].ID, "held")
	must(t, k.ask(l[0].ID))
	k.at(l[0].ID, "awake")
	k.needs(l[1].ID)
	k.check()
	k.waitState(l[0].ID, domain.DeployRemoved, 10*time.Second)
	must(t, k.ask(l[1].ID)) // one that ended takes no turn
}

// TestOldVersionsThatNeverRest: one that always has something to do gives way when another one waits and its turn was
// long enough. No new step begins in it, those that run may end, and then it waits behind the other one.
func TestOldVersionsThatNeverRest(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	k.set("deploy.hold.max_awake", 1)
	k.set("deploy.hold.idle_timeout", 600_000)
	k.set("deploy.hold.max_turn", 1000)
	k.start(nil)
	a := k.up("a")
	k.needs(a.ID) // before b takes over: from then on the engine asks
	b := k.up("b")
	k.needs(a.ID, b.ID)
	k.up("c")
	k.at(a.ID, "held")
	k.at(b.ID, "held")
	must(t, k.ask(b.ID))
	step := k.engine().Busy(b.ID)
	time.Sleep(1100 * time.Millisecond)
	must(t, k.ask(b.ID)) // for as long as it likes, while nobody waits

	k.set("deploy.hold.max_turn", 600_000)
	k.set("deploy.sleep.check_interval", 1000) // a may ask again after this
	if err := k.ask(a.ID); why(err) != "turn" || !strings.Contains(err.Error(), "deploy.hold.max_turn") {
		t.Fatalf("the other one: %v", err)
	}
	k.set("deploy.sleep.check_interval", 3_600_000) // and it counts as one that waits, however slow this test is
	must(t, k.ask(b.ID))
	k.set("deploy.hold.max_turn", 1000)
	if err := k.ask(b.ID); why(err) != "turn" || !strings.Contains(err.Error(), "this one has been for more than 1s (deploy.hold.max_turn)") {
		t.Fatalf("its turn was long enough, and it gets a new step: %v", err)
	}
	k.engine().RestIdle(k.ctx)
	k.at(b.ID, "awake") // its step runs
	step()
	k.engine().RestIdle(k.ctx)
	k.at(b.ID, "held")
	if s := k.log.all(); !strings.Contains(s, "Asleep again: more older versions of the service have something to do") {
		t.Errorf("the log does not say why it sleeps:\n%s", s)
	}
	if err := k.ask(b.ID); why(err) != "turn" {
		t.Errorf("it is back before the one that waits: %v", err)
	}
	time.Sleep(1100 * time.Millisecond)
	must(t, k.ask(a.ID))
	k.at(a.ID, "awake")
}

// TestAwakeNotWrittenDown: an old version has started, and only writing that down failed. The next pass writes it down
// and does not stop it in the middle of a step. It counts as awake all that time. Without a step nobody knows whether it
// has started, so it sleeps.
func TestAwakeNotWrittenDown(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	k.set("deploy.hold.max_awake", 1)
	k.start(nil)
	v1 := k.up("v1")
	k.needs(v1.ID)
	v2 := k.up("v2")
	k.at(v1.ID, "held")
	k.needs(v1.ID, v2.ID)
	k.up("v3")
	k.at(v2.ID, "held")
	must(t, k.ask(v1.ID))
	starts := func() {
		d := k.at(v1.ID, "awake")
		d.Step = "waking"
		must(t, k.st.UpdateDeploymentProgress(k.ctx, d))
	}
	starts()
	step := k.engine().Busy(v1.ID)
	k.check()
	k.engine().RestIdle(k.ctx)
	if k.at(v1.ID, "waking"); len(k.workloads(v1.ID)) != 1 {
		t.Errorf("%d replicas in the middle of a step", len(k.workloads(v1.ID)))
	}
	if err := k.ask(v2.ID); err == nil {
		t.Error("two old versions are awake, and one may be")
	}
	must(t, k.ask(v1.ID)) // the next request finds it running
	k.at(v1.ID, "awake")
	step()
	starts()
	k.check()
	if k.at(v1.ID, "held"); len(k.workloads(v1.ID)) != 0 {
		t.Errorf("%d replicas of a version that sleeps", len(k.workloads(v1.ID)))
	}
}

// keepingCluster is a cluster whose service has workflows. Its old versions are needed until left: their runs went on elsewhere.
func keepingCluster(t *testing.T, nodes ...string) (c *cluster, left *atomic.Bool) {
	t.Helper()
	c, left = newCluster(t, nodes...), &atomic.Bool{}
	for key, v := range map[string]any{
		"deploy.hold.check_interval": 3_600_000, "deploy.sleep.check_interval": 3_600_000, "deploy.hold.resume_window": 0, "deploy.hold.idle_timeout": 600_000,
	} {
		c.world.set(key, v)
	}
	c.mu.Lock()
	c.runner = jobs.New(c.st, c.cfg)
	c.eng = deploy.New(c.options(c.spy, nil, c.runner))
	c.eng.SetHolder(func(_ context.Context, _, _ string, ds []*domain.Deployment) (map[string]bool, error) {
		need := map[string]bool{}
		for _, d := range ds {
			need[d.ID] = !left.Load()
		}
		return need, nil
	}, func(*domain.Deployment) {})
	c.runner.Start(c.ctx)
	c.eng.Start(c.ctx)
	c.mu.Unlock()
	return c, left
}

// next deploys a version that runs on these machines.
func (c *cluster) next(title string, nodes ...string) *domain.Deployment {
	c.t.Helper()
	c.service(map[string]any{"workflows": true, "placement": map[string]any{"nodes": nodes}}, false)
	return c.up(title)
}

// TestNameOnSilentMachine: the machine of an old version does not answer when the new one takes over. The others find only
// the new one at once, and the machine gives the name up when it is back, also while the last steps run there.
func TestNameOnSilentMachine(t *testing.T) {
	t.Parallel()
	c, _ := keepingCluster(t, "fra")
	old := c.next("v1", "fra")
	defer c.engine().Busy(old.ID)()
	names := func() (l []string) {
		for _, a := range c.attached("fra") {
			l = append(l, a.Aliases...)
		}
		return l
	}
	first := names()
	if len(first) != 2 {
		t.Fatalf("it is found under %v", first)
	}
	c.lose("fra", 0)
	c.next("v2", placement.Server)
	c.until("the others find only the new version", 5*time.Second, func() bool {
		c.mmu.Lock()
		defer c.mmu.Unlock()
		return slices.Equal(c.names[old.ID+"-0"], first[1:])
	})
	if d, err := c.st.GetDeployment(c.ctx, old.ID); err != nil || d.Step != "finishing" {
		t.Fatalf("version one is at %q, %v", d.Step, err)
	}
	c.comeBack("fra")
	c.until("the machine gives the names up", 5*time.Second, func() bool { return len(names()) == 0 })
}

// TestEmptiedMachine: an old version that is awake leaves a machine that is being emptied, as soon as no step runs in
// it, or at once with force. When a run needs it again it starts on another one.
func TestEmptiedMachine(t *testing.T) {
	t.Parallel()
	c, left := keepingCluster(t, "fra", "nyc")
	old := c.next("v1", "fra", "nyc")
	c.next("v2", placement.Server)
	at := func(step string) {
		t.Helper()
		c.until("version one is at "+step, 15*time.Second, func() bool {
			d, err := c.st.GetDeployment(c.ctx, old.ID)
			return err == nil && d.Step == step
		})
	}
	ask := func() error { _, err := c.engine().AddressOf(c.ctx, old.ID, 8080, "run_1"); return err }
	// empty has a machine take nothing new, the others take what comes, and clears it.
	empty := func(node string, force bool) string {
		t.Helper()
		for _, m := range []string{"fra", "nyc"} {
			c.change(m, func(x *machine) {
				if x.out = ""; m == node {
					x.out = "It takes no new work"
				}
			})
		}
		did, err := c.engine().ClearNode(c.ctx, c.of(node).id, force)
		must(t, err)
		return strings.Join(did, "\n")
	}
	const rests = "An old version of web stopped there, and starts elsewhere when one of its workflow runs goes on"

	at("held")
	must(t, ask())
	first := c.on(old.ID)
	step := c.engine().Busy(old.ID)
	if did := empty(first, false); did != "" {
		t.Errorf("in the middle of a step: %s", did)
	}
	at("awake")
	if err := ask(); why(err) != "turn" || !strings.Contains(err.Error(), "its machine is being emptied") {
		t.Errorf("a new step there: %v", err)
	}
	step()
	c.engine().RestIdle(c.ctx)
	at("held")
	if work, err := c.engine().WorkOnNodes(c.ctx); err != nil || len(work[c.of(first).id]) != 0 {
		t.Errorf("left on it: %+v, %v", work, err)
	}

	must(t, ask())
	second := c.on(old.ID)
	if second == first || second == "" {
		t.Fatalf("it started on %q again, which takes nothing new", second)
	}
	step = c.engine().Busy(old.ID)
	if did := empty(second, true); did != rests {
		t.Errorf("with force: %q", did)
	}
	at("held")
	step()
	must(t, ask())
	if on := c.on(old.ID); on != first {
		t.Errorf("then it started on %q, want %q", on, first)
	}
	if did := empty(first, false); did != rests {
		t.Errorf("without a step: %q", did)
	}
	at("held")

	// The last steps of a version run there when the next one comes.
	for _, want := range []string{rests, "An old version of web ended, no workflow run needs it any more"} {
		old = c.next("before "+want, "fra", "nyc")
		defer c.engine().Busy(old.ID)()
		c.next("after "+want, placement.Server)
		at("finishing")
		last := c.on(old.ID)
		if did := empty(last, false); did != "" {
			t.Errorf("while its last steps run: %q", did)
		}
		at("finishing")
		left.Store(want != rests)
		if did := empty(last, true); did != want {
			t.Errorf("while its last steps run, with force: %q, want %q", did, want)
		}
		if work, err := c.engine().WorkOnNodes(c.ctx); err != nil || len(work[c.of(last).id]) != 0 {
			t.Errorf("left on it: %+v, %v", work, err)
		}
	}
	at("")
}

// TestOldVersionDoesNotStart: that is told to whoever asked, stops nothing for
// good and is nobody's crash; it is tried again.
func TestOldVersionDoesNotStart(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	k.set("deploy.sleep.retry_after", 10_000)
	k.start(nil)
	v1 := k.up("v1")
	k.needs(v1.ID)
	v2 := k.up("v2")
	k.at(v1.ID, "held")
	k.reports(func(list []*containerv1.Workload) {
		for _, x := range list {
			if strings.HasPrefix(x.WorkloadId, v1.ID) {
				x.State, x.Health, x.Message = containerv1.WorkloadState_WORKLOAD_STATE_FAILED, containerv1.Health_HEALTH_UNSPECIFIED, "web:1 was not found in its registry"
				x.Pull = &containerv1.ImagePull{Phase: "failed", Error: x.Message}
			}
		}
	})
	if err := k.ask(v1.ID); why(err) != "pull" || !strings.Contains(err.Error(), "was not found") {
		t.Fatalf("asked: %v", err)
	}
	k.reports(nil)
	d := k.at(v1.ID, "held")
	if !strings.HasPrefix(d.Message, "Could not wake up: ") || deploy.Standing(d) != "asleep" || len(k.workloads(v1.ID)) != 0 {
		t.Errorf("%s: %q, %d replicas", deploy.Standing(d), d.Message, len(k.workloads(v1.ID)))
	}
	k.converged(v2)
	n := k.starts()
	if err := k.ask(v1.ID); why(err) != "pull" || k.starts() != n {
		t.Errorf("the next run started it again at once: %v", err)
	}
	k.kill()
	k.start(nil) // or after deploy.sleep.retry_after
	must(t, k.ask(v1.ID))
	k.at(v1.ID, "awake")
}

// TestOldVersionDies: one whose process ended rests, and starts again for the next run.
func TestOldVersionDies(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	k.set("deploy.hold.idle_timeout", 600_000)
	k.start(nil)
	v1 := k.up("v1")
	k.needs(v1.ID)
	k.up("v2")
	k.at(v1.ID, "held")
	must(t, k.ask(v1.ID))
	k.engine().RestIdle(k.ctx)
	k.at(v1.ID, "awake")
	k.reports(func(list []*containerv1.Workload) {
		for _, x := range list {
			if strings.HasPrefix(x.WorkloadId, v1.ID) {
				x.State, x.ExitCode = containerv1.WorkloadState_WORKLOAD_STATE_EXITED, 3
			}
		}
	})
	k.engine().RestIdle(k.ctx)
	k.reports(nil)
	k.at(v1.ID, "held")
	if l := k.log.all(); !strings.Contains(l, "It exited with code 3. It starts again when one of its workflow runs goes on") {
		t.Errorf("the log does not say why:\n%s", l)
	}
	must(t, k.ask(v1.ID))
	k.at(v1.ID, "awake")
}

// TestPauseStopsOldVersions: with the service its old versions stop too, and none starts until it is resumed.
func TestPauseStopsOldVersions(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	k.start(nil)
	v1 := k.up("v1")
	k.needs(v1.ID)
	v2 := k.up("v2")
	k.at(v1.ID, "held")
	must(t, k.ask(v1.ID))
	_, err := k.engine().PauseResource(k.ctx, k.env.ID, k.resID, "Ada", nil)
	must(t, err)
	k.at(v1.ID, "held")
	if n := len(k.workloads(v1.ID)); n != 0 {
		t.Errorf("%d replicas of an old version, and the service is paused", n)
	}
	if err := k.ask(v1.ID); why(err) != "paused" {
		t.Errorf("asked while it is paused: %v", err)
	}
	k.check()
	k.at(v1.ID, "held") // a pause is no reason to end it
	_, err = k.engine().ResumeResource(k.ctx, k.env.ID, k.resID, nil)
	must(t, err)

	// The pause comes in the middle of a start: before it has begun, and while the container starts.
	pause := func() {
		_, err := k.engine().PauseResource(k.ctx, k.env.ID, k.resID, "Ada", nil)
		must(t, err)
	}
	n := k.starts()
	k.engine().SetWakeGuard(func(context.Context, string, string) error { pause(); return nil })
	if err := k.ask(v1.ID); why(err) != "paused" || k.starts() != n {
		t.Errorf("paused after it was asked, and before it started: %v, %d starts", err, k.starts()-n)
	}
	k.engine().SetWakeGuard(func(context.Context, string, string) error { return nil })
	_, err = k.engine().ResumeResource(k.ctx, k.env.ID, k.resID, nil)
	must(t, err)
	paused := make(chan struct{})
	var once sync.Once
	k.spy.mu.Lock()
	k.spy.onApply = func() error {
		once.Do(func() {
			go func() { defer close(paused); pause() }()
			time.Sleep(300 * time.Millisecond)
		})
		return nil
	}
	k.spy.mu.Unlock()
	_ = k.ask(v1.ID) // it may even have started before the pause got to it
	<-paused
	k.at(v1.ID, "held")
	if n := len(k.workloads(v1.ID)); n != 0 {
		t.Errorf("%d replicas of an old version that was starting when the service was paused", n)
	}
	_, err = k.engine().ResumeResource(k.ctx, k.env.ID, k.resID, nil)
	must(t, err)
	must(t, k.ask(v1.ID))
	k.converged(k.waitState(v2.ID, domain.DeployActive, 10*time.Second))

	// Paused, and a new version comes: the one that was paused has runs too.
	_, err = k.engine().PauseResource(k.ctx, k.env.ID, k.resID, "Ada", nil)
	must(t, err)
	k.needs(v1.ID, v2.ID)
	k.waitState(k.deploy("v3").ID, domain.DeployPaused, 15*time.Second)
	k.at(v2.ID, "held")
}

// TestStopKeepsOldVersions: a service that is stopped, deleted, or removed by
// going back in time (D379) takes its old versions to rest at once, in the
// middle of a step too. None starts, none with runs ends, and their runs go on
// when the service is deployed again.
func TestStopKeepsOldVersions(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	k.start(nil)
	var l []*domain.Deployment
	var ids []string
	var broke []func()
	for i := range 5 {
		d := k.up(fmt.Sprint("v", i))
		if l = append(l, d); i != 3 { // nobody needs that one
			ids = append(ids, d.ID)
			k.needs(ids...)
		}
		switch i {
		case 1, 2:
			k.at(l[i-1].ID, "held")
		}
		if i == 2 || i == 3 {
			broke = append(broke, k.engine().Busy(d.ID)) // a step that does not end
		}
	}
	must(t, k.ask(l[1].ID))
	k.at(l[2].ID, "finishing")
	k.at(l[3].ID, "finishing")
	stop := func() {
		t.Helper()
		must(t, k.st.Tx(k.ctx, func(tx store.Tx) error { return k.engine().Teardown(k.ctx, tx, k.env.ID, k.resID) }))
	}
	stop()
	k.waitState(l[3].ID, domain.DeployRemoved, 15*time.Second)
	for _, i := range []int{0, 1, 2, 4} {
		k.at(l[i].ID, "held")
	}
	for i, d := range l {
		if n := len(k.workloads(d.ID)); n != 0 {
			t.Errorf("%d replicas of v%d, and the service is stopped", n, i)
		}
	}
	for _, f := range broke {
		f()
	}
	if s := k.log.all(); !strings.Contains(s, "A step still ran when the service was stopped: it is cut off and runs again") {
		t.Errorf("the log says nothing of the step:\n%s", s)
	}
	n := k.starts()
	for _, i := range []int{1, 4} { // also the version it was stopped in
		if err := k.ask(l[i].ID); why(err) != "paused" || !strings.Contains(err.Error(), "the service was stopped") || k.starts() != n {
			t.Errorf("a run asked v%d while the service is stopped: %v, %d starts", i, err, k.starts()-n)
		}
	}
	if s := deploy.StateOf(k.at(l[4].ID, "held")); s != domain.DeployRemoved {
		t.Errorf("a stopped service whose last version is kept counts as %s", s)
	}
	k.check()
	k.at(l[0].ID, "held")

	k.up("again")
	must(t, k.ask(l[4].ID))
	stop()
	k.at(l[4].ID, "held")
	k.needs()
	k.eventually("they end", func() bool { // the job of the stop may still be at it: then the next pass has them end
		k.check()
		return !slices.ContainsFunc(l, func(d *domain.Deployment) bool {
			d, err := k.st.GetDeployment(k.ctx, d.ID)
			return err != nil || d.State != domain.DeployRemoved
		})
	})
}

// TestStepCutOffInOldVersion: whoever stops a service, pauses it or goes back in time cuts off the step that an old
// version does just then. That is not the app's failure and uses up none of its tries. The version is at the same step
// until all of it has stopped.
func TestStepCutOffInOldVersion(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	var mu sync.Mutex
	var said []string // when each container was stopped, and when all were gone
	ended := func(id string) {
		why, err := k.engine().Ended(k.ctx, id)
		mu.Lock()
		defer mu.Unlock()
		said = append(said, fmt.Sprint(id, ": ", why, err))
	}
	k.start(func(_ context.Context, step, id string) error {
		if step == "resting" {
			ended(id)
		}
		return nil
	})
	v1 := k.up("v1")
	k.needs(v1.ID)
	k.up("v2")
	k.at(v1.ID, "held")
	k.spy.mu.Lock()
	k.spy.onStop = func(workload string) { ended(workload[:strings.LastIndexByte(workload, '-')]) }
	k.spy.mu.Unlock()
	during := func(what, want string, stop func()) {
		t.Helper()
		must(t, k.ask(v1.ID))
		if why, err := k.engine().Ended(k.ctx, v1.ID); why != "" || err != nil {
			t.Errorf("before %s nobody stops it, and the step broke off because %q, %v", what, why, err)
		}
		mu.Lock()
		said = nil
		mu.Unlock()
		done := k.engine().Busy(v1.ID)
		stop()
		k.at(v1.ID, "held")
		done()
		mu.Lock()
		defer mu.Unlock()
		of := slices.DeleteFunc(said, func(s string) bool { return !strings.HasPrefix(s, v1.ID) })
		if len(of) < 2 {
			t.Errorf("%s: it was asked %d times", what, len(of))
		}
		for _, s := range of {
			if s != v1.ID+": "+want+"<nil>" {
				t.Errorf("%s: %s, want %q", what, s, want)
			}
		}
	}

	during("a pause", "The service is paused. Its runs go on when somebody resumes it.", func() {
		_, err := k.engine().PauseResource(k.ctx, k.env.ID, k.resID, "Ada", nil)
		must(t, err)
	})
	_, err := k.engine().ResumeResource(k.ctx, k.env.ID, k.resID, nil)
	must(t, err)
	during("a stop", "The service was stopped. Its runs go on when it is deployed again.", func() {
		must(t, k.st.Tx(k.ctx, func(tx store.Tx) error { return k.engine().Teardown(k.ctx, tx, k.env.ID, k.resID) }))
	})
	v3 := k.up("v3")
	must(t, k.st.Tx(k.ctx, func(tx store.Tx) error {
		_, err := tx.TransitionDeployment(k.ctx, v3.ID, domain.DeployActive, domain.DeployCrashed, "", "It exited with code 1")
		return err
	}))
	during("the way back in time", "The version of the app that did the step was put to sleep.", func() { must(t, k.engine().StopPaused(k.ctx, v1)) })
}

// TestPolicyReachesOldVersions: a new rule for what a project may reach on the internet holds in its old versions too,
// while their steps end and while one is awake. It gives them no private name back. Not parallel: deploy.EgressPolicy
// is one for the process.
func TestPolicyReachesOldVersions(t *testing.T) {
	k := newKeeper(t)
	k.set("egress.apply.interval", 3_600_000) // only what is told, not what is found later
	k.set("deploy.supervise.interval", 100)
	was := deploy.EgressPolicy
	t.Cleanup(func() { k.kill(); deploy.EgressPolicy = was })
	var allow atomic.Value
	allow.Store("203.0.113.0/24")
	deploy.EgressPolicy = func(context.Context, string, string, *domain.Resource) (*networkv1.EgressPolicy, error) {
		return &networkv1.EgressPolicy{Allowlist: true, AllowCidrs: []string{allow.Load().(string)}}, nil
	}
	k.start(nil)
	v1 := k.up("v1")
	k.needs(v1.ID)
	done := k.engine().Busy(v1.ID)
	k.up("v2")
	k.at(v1.ID, "finishing")
	k.eventually("it left the network", func() bool { return len(k.names(v1.ID)) == 0 })
	change := func(when, to string, replicas int) {
		t.Helper()
		allow.Store(to)
		k.engine().EgressChanged()
		k.eventually(when+" it has the new rule", func() bool {
			l := k.attached(v1.ID)
			return len(l) == replicas && !slices.ContainsFunc(l, func(a *networkv1.Attachment) bool { return !slices.Equal(a.GetEgress().GetAllowCidrs(), []string{to}) })
		})
		if n := k.names(v1.ID); len(n) != 0 {
			t.Errorf("%s it is found under %v again", when, n)
		}
	}
	change("while its steps end", "198.51.100.0/24", 2)
	done()
	k.at(v1.ID, "held")
	must(t, k.ask(v1.ID))
	change("while it is awake", "192.0.2.0/24", 1)
}

// TestOldVersionLeavesTheRoutes: when the port, the domain or the public port changed, a router that still knew the old
// version would give it every visitor of the old one, while its steps end and again when it ends days later.
func TestOldVersionLeavesTheRoutes(t *testing.T) {
	t.Parallel()
	for name, next := range map[string]string{
		"port":        `[{"host":"` + host + `","port":9090}]`,
		"domain":      `[]`,
		"public port": `[{"host":"` + host + `","port":8080}]`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			k := newKeeper(t)
			var ending atomic.Bool
			free := make(chan struct{})
			k.start(func(_ context.Context, step, _ string) error {
				if step == "draining.unrouted" && ending.Load() {
					<-free
				}
				return nil
			})
			spec := func(image, domains string) {
				k.setSpec(`{"source":{"image":"` + image + `"},"config":{"workflows":true,"healthcheckPath":"/health","replicas":2,"domains":` + domains + `}}`)
			}
			spec("web:1", `[{"host":"`+host+`","port":8080},{"kind":"tcp","port":5432,"publicPort":15432}]`)
			v1 := k.up("v1")
			k.needs(v1.ID)
			done := k.engine().Busy(v1.ID)
			spec("web:2", next)
			k.up("v2")
			gone := func(when string) {
				t.Helper()
				tables, err := k.engine().RouteTables(k.ctx)
				must(t, err)
				for _, tb := range tables {
					if len(tb.L4Routes) > 0 {
						t.Errorf("%s: the public port is still open: %v", when, tb.L4Routes)
					}
					for _, r := range tb.HttpRoutes {
						if !strings.HasSuffix(r.Id, map[string]string{"port": ":9090", "domain": "no route"}[name]) || len(r.Endpoints) == 0 ||
							slices.ContainsFunc(r.Endpoints, func(e *ingressv1.Endpoint) bool { return e.DeploymentId == v1.ID }) {
							t.Errorf("%s: a route %s of %v to %v", when, r.Id, r.Hosts, r.Endpoints)
						}
					}
				}
			}
			k.at(v1.ID, "finishing")
			gone("while its steps end")
			done()
			k.at(v1.ID, "held")
			gone("asleep")
			ending.Store(true)
			k.needs()
			k.check()
			k.at(v1.ID, "ending")
			gone("while it ends")
			close(free)
			k.waitState(v1.ID, domain.DeployRemoved, 15*time.Second)
		})
	}
}

// TestFirstVolume: the version before the first volume is not in its way, so it serves until the new one does, and its
// steps may end. With a volume in both there is a gap, in which older versions go on.
func TestFirstVolume(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	starting, free := make(chan string), make(chan struct{})
	var hold atomic.Bool
	k.start(func(_ context.Context, step, id string) error {
		if step == "deploying.applied" && hold.Load() {
			starting <- id
			<-free
		}
		return nil
	})
	v1 := k.up("v1")
	k.needs(v1.ID)
	done := k.engine().Busy(v1.ID)

	vol := domain.NewID("res")
	k.doc.Resources[vol] = &domain.Resource{Kind: domain.KindVolume, Name: "data", Icon: domain.Icon{Kind: domain.IconLucide, Value: "database"}, Spec: json.RawMessage(`{"config":{}}`)}
	k.setSpec(`{"source":{"image":"web:2"},"config":{"workflows":true,"healthcheckPath":"/health","domains":[{"host":"` + host + `","port":8080}]}}`)
	k.doc.Resources[k.resID].Volumes = []domain.VolumeAttachment{{Volume: vol, MountPath: "/data"}}
	hold.Store(true)
	v2 := k.deploy("v2")
	<-starting
	if d, err := k.st.GetDeployment(k.ctx, v1.ID); err != nil || d.State != domain.DeployActive || !slices.Equal(k.routed(), []string{v1.ID}) {
		t.Errorf("while the first version with a volume starts, the one before it is %s (%v), and visitors go to %v", d.State, err, k.routed())
	}
	free <- struct{}{}
	k.waitState(v2.ID, domain.DeployActive, 15*time.Second)
	k.at(v1.ID, "finishing")
	if s := k.log.all(); strings.Contains(s, "cut off") || strings.Contains(s, "a short gap is expected") {
		t.Errorf("a gap, or a step cut off:\n%s", s)
	}
	done()
	k.at(v1.ID, "held")

	must(t, k.ask(v1.ID))
	done = k.engine().Busy(v1.ID)
	defer done()
	v3 := k.deploy("v3")
	<-starting
	k.waitState(v2.ID, domain.DeployRemoved, 15*time.Second)
	k.at(v1.ID, "awake")
	must(t, k.ask(v1.ID))
	if s := k.log.all(); strings.Contains(s, "cut off") || !strings.Contains(s, "a short gap is expected") {
		t.Errorf("no word about the gap, or a step cut off:\n%s", s)
	}
	free <- struct{}{}
	k.waitState(v3.ID, domain.DeployActive, 15*time.Second)
	k.at(v1.ID, "awake")
}

// TestCrashedServiceKeepsItsRunsGoing: a new version that crashed is no reason to stop the runs of the ones before it.
// Whoever stops the service then means those, for nothing else runs.
func TestCrashedServiceKeepsItsRunsGoing(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	k.start(nil)
	v1 := k.up("v1")
	k.needs(v1.ID)
	v2 := k.up("v2")
	k.at(v1.ID, "held")
	must(t, k.st.Tx(k.ctx, func(tx store.Tx) error {
		_, err := tx.TransitionDeployment(k.ctx, v2.ID, domain.DeployActive, domain.DeployCrashed, "", "It exited with code 1")
		return err
	}))
	must(t, k.ask(v1.ID))
	k.at(v1.ID, "awake")
	old := func(want bool) {
		t.Helper()
		if on, err := k.engine().OldRun(k.ctx, k.env.ID, k.resID); err != nil || on != want {
			t.Errorf("old versions go on: %v, %v", on, err)
		}
	}
	old(true)
	if _, err := k.engine().PauseResource(k.ctx, k.env.ID, k.resID, "Ada", nil); err == nil || !strings.Contains(err.Error(), "kild workflows pause --all --service "+k.resID) {
		t.Errorf("a pause: %v", err)
	}

	must(t, k.st.Tx(k.ctx, func(tx store.Tx) error { return k.engine().Teardown(k.ctx, tx, k.env.ID, k.resID) }))
	k.at(v1.ID, "held")
	if err := k.ask(v1.ID); why(err) != "paused" || !strings.Contains(err.Error(), "the service was stopped") {
		t.Errorf("a run asked for its version after the stop: %v", err)
	}
	old(false)
	v3 := k.up("v3")
	must(t, k.ask(v1.ID))
	old(true)
	must(t, k.st.Tx(k.ctx, func(tx store.Tx) error { // and the stop was not meant for the next one that crashes
		_, err := tx.TransitionDeployment(k.ctx, v3.ID, domain.DeployActive, domain.DeployCrashed, "", "It exited with code 1")
		return err
	}))
	old(true)
}

// TestStopAfterCrashedUpdate: a new version crashes while it starts, and the one before it goes on serving. When
// somebody stops the service then, that one comes to rest, and is not started again for its runs.
func TestStopAfterCrashedUpdate(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	k.start(nil)
	v1 := k.up("v1")
	k.needs(v1.ID)
	k.setSpec(`{"source":{"image":"web:2"},"config":{"workflows":true,"simulateCrash":true}}`)
	k.waitState(k.deploy("v2").ID, domain.DeployCrashed, 15*time.Second)
	k.waitState(v1.ID, domain.DeployActive, time.Second)
	must(t, k.st.Tx(k.ctx, func(tx store.Tx) error { return k.engine().Teardown(k.ctx, tx, k.env.ID, k.resID) }))
	k.at(v1.ID, "held")
	if err := k.ask(v1.ID); why(err) != "paused" || !strings.Contains(err.Error(), "the service was stopped") {
		t.Errorf("a run asked for its version after the stop: %v", err)
	}
	k.version(`{"image":"web:3"}`)
	k.up("v3")
	must(t, k.ask(v1.ID))
}

// TestStopWhileStepsEnd: the newest version crashes while the last steps of the one before it still run. The service
// can be stopped then too, and that cuts them off.
func TestStopWhileStepsEnd(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	k.start(nil)
	v1 := k.up("v1")
	k.needs(v1.ID)
	done := k.engine().Busy(v1.ID)
	defer done()
	v2 := k.up("v2")
	k.at(v1.ID, "finishing")
	must(t, k.st.Tx(k.ctx, func(tx store.Tx) error {
		_, err := tx.TransitionDeployment(k.ctx, v2.ID, domain.DeployActive, domain.DeployCrashed, "", "It exited with code 1")
		return err
	}))
	if on, err := k.engine().OldRun(k.ctx, k.env.ID, k.resID); err != nil || !on {
		t.Errorf("there is nothing to stop: %v, %v", on, err)
	}
	must(t, k.st.Tx(k.ctx, func(tx store.Tx) error { return k.engine().Teardown(k.ctx, tx, k.env.ID, k.resID) }))
	k.at(v1.ID, "held")
	if err := k.ask(v1.ID); why(err) != "paused" {
		t.Errorf("a run asked for its version after the stop: %v", err)
	}
}

// TestVisitorNeverWakesOldVersion: a router that still has the old routes sends
// a visitor to a version that sleeps for its runs. It stays asleep.
func TestVisitorNeverWakesOldVersion(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	k.start(nil)
	v1 := k.up("v1")
	k.needs(v1.ID)
	_, err := k.engine().SleepResource(k.ctx, k.env.ID, k.resID)
	must(t, err)
	addr := k.activatorAddr()
	n := k.starts()
	k.version(`{"image":"web:2"}`)
	v2 := k.up("v2")
	k.at(v1.ID, "held")
	for range 3 {
		if res, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + addr + "/"); err == nil {
			_, _ = io.Copy(io.Discard, res.Body)
			_ = res.Body.Close()
			if res.StatusCode < 500 {
				t.Errorf("a visitor got status %d", res.StatusCode)
			}
		}
	}
	k.at(v1.ID, "held")
	if got := k.starts() - n; got != 2 { // both of v2: the old one slept, and was not even started to finish
		t.Errorf("%d replicas were started", got)
	}
	k.converged(v2)
	must(t, k.ask(v1.ID)) // and a run does wake it
	k.at(v1.ID, "awake")
}

// TestNotKept: which deployments cannot be kept, and are not asked about.
func TestNotKept(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	k.start(nil)
	for what, config := range map[string]string{
		"without workflows": `"healthcheckPath":"/health"`,
		"on a schedule":     `"workflows":true,"cronSchedule":"0 0 1 1 *"`,
	} {
		k.setSpec(`{"source":{"image":"web:1"},"config":{` + config + `}}`)
		v1 := k.up(what)
		k.needs(v1.ID)
		k.up("v2")
		k.waitState(v1.ID, domain.DeployRemoved, 15*time.Second)
		k.mu.Lock()
		if k.asked[v1.ID] {
			t.Errorf("%s: asked whether runs need it", what)
		}
		k.mu.Unlock()
	}
}

// TestNeedNotKnown: while nobody can say which versions the runs need, none ends.
func TestNeedNotKnown(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	k.start(nil)
	v1 := k.up("v1")
	k.mu.Lock()
	k.err = errors.New("the disk does not answer")
	k.mu.Unlock()
	k.up("v2")
	k.at(v1.ID, "held")
	k.check()
	k.at(v1.ID, "held")
	k.mu.Lock()
	k.err = nil
	k.mu.Unlock()
	k.check()
	k.waitState(v1.ID, domain.DeployRemoved, 10*time.Second)
}

// TestRollbackToKeptVersion: going back to a version that is kept makes a new
// deployment of it that serves, while the kept one stays what it is.
func TestRollbackToKeptVersion(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	k.start(nil)
	v1 := k.up("v1")
	k.needs(v1.ID)
	k.version(`{"image":"web:2"}`)
	v2 := k.up("v2")
	k.needs(v1.ID, v2.ID)
	k.at(v1.ID, "held")
	var rb *domain.Deployment
	must(t, k.st.Tx(k.ctx, func(tx store.Tx) (err error) {
		rb, err = k.engine().Rollback(k.ctx, tx, v1, "Rollback to v1")
		return err
	}))
	rb = k.waitState(rb.ID, domain.DeployActive, 15*time.Second)
	k.at(v2.ID, "held")
	k.at(v1.ID, "held")
	k.converged(rb)
	k.needs(v2.ID) // the runs of the first one go on in the new one, which has the same code
	k.check()
	k.converged(rb, v1)
	k.at(v2.ID, "held")
}

// TestReleaseKeepsOldVersion: during a stepwise release the runs of the old
// version go on in it, and it is kept when the release is done.
func TestReleaseKeepsOldVersion(t *testing.T) {
	t.Parallel()
	k := newKeeper(t)
	k.start(nil)
	v1 := k.up("v1")
	k.needs(v1.ID)
	r := &relWorld{world: k.world}
	r.release(approvalSteps)
	v2 := k.deploy("v2")
	r.rollout(v2.ID, 15*time.Second, "waiting", state(deploy.RolloutWaiting))
	if now, _ := k.engine().GoesOn(k.waitState(v1.ID, domain.DeployActive, time.Second)); !now {
		t.Error("its runs do not go on while the release waits")
	}
	r.act(v2.ID, deploy.ActPromoteFull)
	r.rollout(v2.ID, 15*time.Second, "done", state(deploy.RolloutDone))
	k.at(v1.ID, "held")
	must(t, k.ask(v1.ID))
}

// TestOldFunctionVersions: an old version of a function without a container is
// at rest as soon as the runner has the new one, and gets back there for a run.
func TestOldFunctionVersions(t *testing.T) {
	iso, dep := deploy.IsolateFunction, deploy.DeployIsolate
	t.Cleanup(func() { deploy.IsolateFunction, deploy.DeployIsolate = iso, dep })
	deploy.IsolateFunction = func(*domain.Resource) bool { return true }
	k := newKeeper(t)
	var mu sync.Mutex
	var put []string // on the runner: deployment and whether it is an old version
	var refuse string
	deploy.DeployIsolate = func(_ context.Context, d *domain.Deployment, _ *domain.Resource, _ map[string]string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		put = append(put, fmt.Sprintf("%s %v", deploy.ReadSnapshot(d).Title, deploy.Kept(d)))
		return refuse, nil
	}
	version := func(code string) {
		k.doc.Resources[k.resID] = &domain.Resource{Kind: domain.KindFunction, Name: "web", Hostname: "web", Icon: domain.Icon{Kind: domain.IconLucide, Value: "server"},
			Spec: json.RawMessage(`{"function":{"tier":"isolate","entry":"i.ts","files":[{"path":"i.ts","content":"` + code + `"}]},"config":{"workflows":true}}`)}
	}
	version("a")
	k.start(nil)
	v1 := k.up("v1")
	k.needs(v1.ID)
	step := k.engine().Busy(v1.ID)
	version("b")
	k.up("v2")
	d := k.at(v1.ID, "finishing")
	if now, soon := k.engine().GoesOn(d); now || !soon {
		t.Errorf("its runs go on in the runner now %v, soon %v; and the runner has the new version", now, soon)
	}
	step()
	d = k.at(v1.ID, "held")
	must(t, k.engine().Rouse(k.ctx, d))
	k.at(v1.ID, "awake")
	must(t, k.engine().Rouse(k.ctx, d)) // it is there already
	time.Sleep(1100 * time.Millisecond)
	k.engine().RestIdle(k.ctx)
	k.at(v1.ID, "held")
	mu.Lock()
	if want := []string{"v1 false", "v2 false", "v1 true"}; !slices.Equal(put, want) {
		t.Errorf("put on the runner: %q, want %q", put, want)
	}
	refuse = "The runner has no room"
	mu.Unlock()
	if err := k.engine().Rouse(k.ctx, d); err == nil || !strings.Contains(err.Error(), "no room") {
		t.Errorf("it could not be put there: %v", err)
	}
	k.at(v1.ID, "held")
	k.needs()
	k.check()
	k.waitState(v1.ID, domain.DeployRemoved, 10*time.Second)
}
