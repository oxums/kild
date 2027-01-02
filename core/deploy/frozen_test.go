package deploy_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/activator"
	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/hostmem"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/terminal"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	networkv1 "github.com/oxums/kild/gen/kild/network/v1"
)

// Pause when sleeping (D466, docs/36 sleeppause). In this file as in frozen.go:
// frozen is a service whose containers stand still while it sleeps, paused one
// that somebody stopped by hand.

// saved makes the world's document the newest revision: the setting is read from there.
func (w *world) saved() {
	w.t.Helper()
	head, err := w.st.GetRevision(w.ctx, w.env.ID, 0)
	must(w.t, err)
	must(w.t, w.st.Tx(w.ctx, func(tx store.Tx) error {
		_, err := tx.AppendRevision(w.ctx, w.env.ID, head.Number, w.doc, "")
		return err
	}))
}

// pauseable sets the world's service up with the setting on; nothing is looked at but by CheckFrozen.
func (w *world) pauseable(config string) {
	w.t.Helper()
	w.set("deploy.sleep.pause_check", 100)
	w.set("deploy.sleep.pause_quiet", 200)
	w.set("deploy.sleep.page_after", 5000)
	w.setSpec(`{"source":{"image":"grafana/grafana"},"config":{"healthcheckPath":"/health","replicas":2,"sleepWhenIdle":true,"pauseWhenSleeping":true` +
		config + `,"domains":[{"host":"` + host + `","port":8080}]}}`)
	w.saved()
}

// frozen deploys that service and puts it to sleep.
func (w *world) frozen() *domain.Deployment {
	w.t.Helper()
	w.pauseable("")
	return w.freeze(w.up("v1"))
}

func (w *world) freeze(d *domain.Deployment) *domain.Deployment {
	w.t.Helper()
	d, err := w.engine().SleepResource(w.ctx, w.env.ID, d.ResourceID)
	must(w.t, err)
	w.spy.mu.Lock()
	w.spy.applied = nil
	w.spy.mu.Unlock()
	if !deploy.Frozen(d) || len(w.held(d.ID)) != len(w.workloads(d.ID)) {
		w.t.Fatalf("it is not paused: %s %q %q, %v", d.State, d.Step, d.Message, w.workloads(d.ID))
	}
	return d
}

// held is what of a deployment stands still.
func (w *world) held(id string) []*containerv1.Workload {
	w.t.Helper()
	return slices.DeleteFunc(w.workloads(id), func(x *containerv1.Workload) bool { return x.PausedAtMs == 0 })
}

func (w *world) onPause(f func(handle string, on bool) error) {
	w.spy.mu.Lock()
	defer w.spy.mu.Unlock()
	w.spy.onPause = f
}

// settled waits until nothing of a frozen deployment is left; it sleeps on.
func (w *world) settled(id, why string) {
	w.t.Helper()
	w.eventually("it is stopped for real", func() bool {
		d, err := w.st.GetDeployment(w.ctx, id)
		must(w.t, err)
		return d.State == domain.DeploySleeping && d.Step == "" && len(w.workloads(id)) == 0 &&
			len(w.engine().FrozenServices()) == 0 && strings.Contains(w.logs.all(), "Stopped instead of paused: "+why) // both come after the step is saved
	})
	d, err := w.st.GetDeployment(w.ctx, id)
	must(w.t, err)
	if !strings.HasPrefix(d.Message, "Sleeping") {
		w.t.Errorf("it says %q", d.Message)
	}
	if n := strings.Count(w.logs.all(), "Stopped instead of paused: "+why); n != 1 {
		w.t.Errorf("%d lines that say why (%s):\n%s", n, why, w.logs.all())
	}
}

func refuse(code connect.Code, text string) error { return connect.NewError(code, errors.New(text)) }

// TestPauseWhenSleeping is the whole of it once: asleep like any other, its
// containers there, and awake for a request without a start and without a page.
func TestPauseWhenSleeping(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	d := w.frozen()
	if d.State != domain.DeploySleeping || d.Message != "Asleep, paused: put to sleep by hand. The next request wakes it" {
		t.Fatalf("%s %q", d.State, d.Message)
	}
	since := w.held(d.ID)[0].PausedAtMs
	fs := w.engine().FrozenServices()
	if len(fs) != 1 || fs[0].DeploymentID != d.ID || fs[0].ResourceID != w.resID || fs[0].ProjectID != w.proj.ID || fs[0].EnvironmentID != w.env.ID || time.Since(fs[0].Since) > time.Minute || fs[0].Since.UnixMilli() > since+1000 {
		t.Fatalf("%+v, paused since %d", fs, since)
	}
	time.Sleep(400 * time.Millisecond) // it is looked at, and left alone
	if n := len(w.held(d.ID)); n != 2 || w.held(d.ID)[0].PausedAtMs != since {
		t.Fatalf("%d replicas stand still", n)
	}

	for range 2 {
		ctx, cancel := context.WithCancel(w.ctx)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+w.activatorAddr()+"/", nil)
		req.Header.Set("User-Agent", chrome)
		req.Header.Set("Accept", "text/html")
		page := make(chan bool, 1)
		go func() {
			res, err := http.DefaultClient.Do(req) // held, then passed on: the fake backend has no network, so no answer comes
			if err == nil {
				_ = res.Body.Close()
			}
			page <- err == nil && res.Header.Get("X-Kild-Wake") == "waking"
		}()
		w.waitState(d.ID, domain.DeployActive, 5*time.Second)
		cancel()
		if <-page {
			t.Error("the Starting page, for a wake that takes milliseconds")
		}
		if len(w.held(d.ID)) != 0 || len(w.workloads(d.ID)) != 2 || w.starts() != 0 || len(w.engine().FrozenServices()) != 0 {
			t.Fatalf("awake: %v, %d starts, %+v", w.workloads(d.ID), w.starts(), w.engine().FrozenServices())
		}
		w.freeze(d)
	}
	if v := w.spy.violations(); len(v) != 0 {
		t.Error(v)
	}
	if _, err := w.st.GetRecord(w.ctx, "deploy.wakes", w.resID); err == nil {
		t.Error("milliseconds are kept as what a start usually takes")
	}
}

// TestPauseOff: without the setting, and where the backend cannot, it is stopped as ever and nothing says otherwise.
func TestPauseOff(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		off  func(w *world)
		says string
	}{
		"the setting is off": {func(w *world) {
			w.setSpec(`{"source":{"image":"x"},"config":{"healthcheckPath":"/health","replicas":2,"sleepWhenIdle":true}}`)
			w.saved()
		}, ""},
		"the backend cannot": {func(w *world) {
			_, err := w.spy.Host.Update(w.ctx, w.inst["c"], component.UpdateRequest{Config: json.RawMessage(`{"pullSeconds":0.01,"startSeconds":0.05,"stopSeconds":0.02,"healthSeconds":0.1,"logLinesPerMinute":0,"tickMillis":20,"pause":false}`)})
			must(w.t, err)
			w.pauseable("")
		}, "Stopped instead of paused: it is switched off in the settings of this fake backend"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.boot(nil)
			c.off(w)
			w.up("v1")
			d, err := w.engine().SleepResource(w.ctx, w.env.ID, w.resID)
			must(t, err)
			if d.Step != "" || d.Message != "Sleeping: put to sleep by hand. The next request wakes it" || len(w.workloads(d.ID)) != 0 || strings.Contains(w.logs.all(), "aused") != (c.says != "") || !strings.Contains(w.logs.all(), c.says) {
				t.Fatalf("%q %q %v\n%s", d.Step, d.Message, w.workloads(d.ID), w.logs.all())
			}
		})
	}
}

// TestPausedIsWaitedFor: somebody on the private network wakes it. Where it
// may not wake up, it is stopped, so that nobody waits for hours.
func TestPausedIsWaitedFor(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	d := w.frozen()
	wanted := func(list []*containerv1.Workload) {
		if len(list) > 0 && list[0].PausedAtMs != 0 {
			list[0].Wanted = true // one of the two is enough
		}
	}
	w.reports(wanted)
	w.waitState(d.ID, domain.DeployActive, 10*time.Second)
	if w.starts() != 0 || len(w.held(d.ID)) != 0 {
		t.Fatalf("%d starts, %d stand still", w.starts(), len(w.held(d.ID)))
	}
	w.reports(nil)
	d = w.freeze(d)
	w.engine().SetWakeGuard(func(context.Context, string, string) error {
		return &activator.Failure{Reason: "schedule", Visitor: "It sleeps on a schedule.", Err: errors.New("it sleeps until 08:00")}
	})
	w.reports(wanted)
	w.settled(d.ID, "somebody asks for it, but it may not wake up now: it sleeps until 08:00")
}

// TestPauseIsAllOrNone: a replica that cannot be paused has all of them
// stopped; one that is used a moment longer is waited for (deploy.sleep.pause_quiet).
func TestPauseIsAllOrNone(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		err  error
		most int32 // how often it is refused
		why  string
	}{
		"broken":         {refuse(connect.CodeInternal, "the cgroup is gone"), 1, "the cgroup is gone"},
		"used":           {refuse(connect.CodeFailedPrecondition, "a request has no answer yet"), 1, ""},
		"used all along": {refuse(connect.CodeFailedPrecondition, "a request has no answer yet"), 1 << 30, "a request has no answer yet"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.boot(nil)
			w.pauseable("")
			if c.why == "" {
				w.set("deploy.sleep.pause_quiet", 10_000)
			}
			w.up("v1")
			first, refused := atomic.Value{}, atomic.Int32{}
			w.onPause(func(handle string, on bool) error {
				first.CompareAndSwap(nil, handle)
				if on && handle != first.Load() && refused.Add(1) <= c.most {
					return c.err
				}
				return nil
			})
			d, err := w.engine().SleepResource(w.ctx, w.env.ID, w.resID)
			must(t, err)
			if c.why == "" {
				if !deploy.Frozen(d) || len(w.held(d.ID)) != 2 {
					t.Fatalf("%q, %d stand still", d.Message, len(w.held(d.ID)))
				}
				return
			}
			w.settled(d.ID, c.why)
			if d, err = w.engine().WakeNow(w.ctx, w.env.ID, w.resID); err != nil || w.starts() < 2 {
				t.Fatalf("it does not start again: %v, %d starts", err, w.starts())
			}
			w.converged(d)
		})
	}
}

// TestAskedForWhileItIsPaused: a request that comes while Kild still waits for its rest does not wait with it.
func TestAskedForWhileItIsPaused(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	w.pauseable("")
	d := w.up("v1")
	w.set("deploy.sleep.pause_check", 60_000)
	w.set("deploy.sleep.pause_quiet", 60_000)
	asked := make(chan struct{}, 9)
	w.onPause(func(_ string, on bool) error {
		if !on {
			return nil
		}
		asked <- struct{}{}
		return refuse(connect.CodeFailedPrecondition, "a request has no answer yet")
	})
	go func() { _, _ = w.engine().SleepResource(w.ctx, w.env.ID, w.resID) }()
	<-asked
	w.spy.mu.Lock()
	w.spy.applied = nil
	w.spy.mu.Unlock()
	began := time.Now()
	d, err := w.engine().WakeNow(w.ctx, w.env.ID, d.ResourceID)
	must(t, err)
	if took := time.Since(began); took > 10*time.Second || w.starts() != 0 || len(w.held(d.ID)) != 0 {
		t.Fatalf("awake after %s with %d starts, %d stand still", took, w.starts(), len(w.held(d.ID)))
	}
	w.converged(d)

	go func() { _, _ = w.engine().SleepResource(w.ctx, w.env.ID, w.resID) }() // nor does a stop
	<-asked
	began = time.Now()
	_, err = w.engine().PauseResource(w.ctx, w.env.ID, w.resID, "Ada", nil)
	must(t, err)
	w.waitState(d.ID, domain.DeployPaused, 15*time.Second)
	if took := time.Since(began); took > 20*time.Second || len(w.workloads(d.ID)) != 0 {
		t.Fatalf("stopped after %s, %d are left", took, len(w.workloads(d.ID)))
	}
}

// TestPausedWhileItsBackendIsAway: a wake waits for a backend that restarts, and
// one that fails leaves it known as paused, so that what it holds is still asked back.
func TestPausedWhileItsBackendIsAway(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set("deploy.sleep.check_interval", 600_000) // known at once, not when all of them are looked up again
	w.boot(nil)
	d := w.frozen()
	w.set("deploy.component.retry_interval", 100)
	w.set("deploy.component.retry_budget", 10_000)
	away := func(times int32) {
		var n atomic.Int32
		no := func() error {
			if n.Add(1) > times {
				return nil
			}
			return refuse(connect.CodeUnavailable, "the agent restarts")
		}
		w.onPause(func(string, bool) error { return no() })
		w.spy.mu.Lock()
		defer w.spy.mu.Unlock()
		w.spy.noStop, w.spy.onApply = func(string) error { return no() }, no
	}
	away(1)
	_, err := w.engine().WakeNow(w.ctx, w.env.ID, w.resID)
	if must(t, err); w.starts() != 0 {
		t.Fatalf("%d starts", w.starts())
	}

	d = w.freeze(d)
	w.set("deploy.component.retry_budget", 300)
	away(1 << 30)
	if _, err := w.engine().WakeNow(w.ctx, w.env.ID, w.resID); err == nil {
		t.Fatal("it woke up without its backend")
	}
	d, err = w.st.GetDeployment(w.ctx, d.ID)
	must(t, err)
	if !deploy.Frozen(d) || !strings.HasPrefix(d.Message, "Could not wake up: ") || len(w.held(d.ID)) != 2 {
		t.Fatalf("%s %q %q, %d stand still", d.State, d.Step, d.Message, len(w.held(d.ID)))
	}
	// The same when Kild restarts while it wakes up.
	w.set("deploy.component.retry_budget", 10_000)
	go func() { _, _ = w.engine().WakeNow(w.ctx, w.env.ID, w.resID) }()
	w.waitMessage(d.ID, "Waking up")
	w.kill()
	w.set("deploy.component.retry_budget", 300)
	w.boot(nil)
	w.eventually("it is known as paused again", func() bool {
		d, err := w.st.GetDeployment(w.ctx, d.ID)
		must(t, err)
		return deploy.Frozen(d) && strings.HasPrefix(d.Message, "Could not wake up: ")
	})
	away(0)
	w.set("deploy.sleep.pause_max", 1)
	w.eventually("it is stopped for real, and still says why it did not wake", func() bool {
		d, err := w.st.GetDeployment(w.ctx, d.ID)
		must(t, err)
		return d.Step == "" && strings.HasPrefix(d.Message, "Could not wake up: ") && len(w.workloads(d.ID)) == 0
	})
	d, err = w.engine().WakeNow(w.ctx, w.env.ID, w.resID)
	must(t, err)
	w.converged(d)
}

// TestBackupsInAPausedService: two at the same time wake it once, nothing puts it
// to sleep before both are over, and only then somebody is told that it can.
func TestBackupsInAPausedService(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	d := w.frozen()
	slow := make(chan struct{})
	w.onPause(func(_ string, on bool) error {
		if !on {
			<-slow
		}
		return nil
	})
	var over atomic.Int32
	backup := func(d *domain.Deployment) (end func(), woken chan *domain.Deployment) {
		ctx, end := context.WithCancel(w.ctx)
		woken = make(chan *domain.Deployment, 1)
		go func() {
			d, err := w.engine().ThawWhile(ctx, d, func(context.Context, *domain.Deployment) { over.Add(1) })
			if err != nil {
				t.Error(err)
			}
			woken <- d
		}()
		return end, woken
	}
	end1, first := backup(d)
	w.waitMessage(d.ID, "Waking up")
	d, err := w.st.GetDeployment(w.ctx, d.ID) // as the second one finds it
	must(t, err)
	end2, second := backup(d)
	time.Sleep(100 * time.Millisecond)
	close(slow)
	for _, c := range []chan *domain.Deployment{first, second} {
		if d := <-c; d == nil || d.State != domain.DeployActive {
			t.Fatalf("a backup got %+v", d)
		}
	}
	if w.onPause(nil); w.starts() != 0 || len(w.held(d.ID)) != 0 {
		t.Fatalf("%d starts, %d stand still", w.starts(), len(w.held(d.ID)))
	}
	end1()
	time.Sleep(100 * time.Millisecond)
	if !w.engine().IsBusy(d.ID) || over.Load() != 0 {
		t.Error("the first one that ended let it sleep, with the second one in it")
	}
	end2()
	w.eventually("it may sleep", func() bool { return over.Load() == 1 && !w.engine().IsBusy(d.ID) })

	d, err = w.st.GetDeployment(w.ctx, d.ID)
	must(t, err)
	end3, third := backup(d) // it was awake: whoever woke it wants it awake
	<-third
	end3()
	w.eventually("the third one is over", func() bool { return !w.engine().IsBusy(d.ID) })
	time.Sleep(50 * time.Millisecond)
	if over.Load() != 1 {
		t.Error("a backup that did not wake it puts it to sleep")
	}
}

// TestPausedDoesNotGoOn: whatever keeps it from going on ends in a normal start.
func TestPausedDoesNotGoOn(t *testing.T) {
	t.Parallel()
	for name, breaks := range map[string]func(w *world, d *domain.Deployment){
		"the backend cannot let it go on": func(w *world, _ *domain.Deployment) {
			w.onPause(func(_ string, on bool) error {
				if !on {
					return refuse(connect.CodeInternal, "the cgroup is gone")
				}
				return nil
			})
		},
		"a container is gone": func(w *world, d *domain.Deployment) { // before anybody looked
			c, err := w.spy.HostComponents.Container(w.inst["c"])
			must(w.t, err)
			_, err = c.Delete(w.ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.workloads(d.ID)[0].Handle}))
			must(w.t, err)
		},
		"it does not get ready": func(w *world, _ *domain.Deployment) {
			w.set("deploy.sleep.pause_ready", 300)
			w.reports(func(list []*containerv1.Workload) {
				if w.starts() == 0 {
					for _, x := range list {
						x.Health = containerv1.Health_HEALTH_STARTING
					}
				}
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.boot(nil)
			w.set("deploy.sleep.pause_check", 100)
			d := w.frozen()
			w.set("deploy.sleep.pause_check", 60_000)
			breaks(w, d)
			d, err := w.engine().WakeNow(w.ctx, w.env.ID, w.resID)
			must(t, err)
			if w.starts() != 2 {
				t.Fatalf("%d starts", w.starts())
			}
			w.converged(d)
		})
	}
}

// TestPausedLosesAContainer: found by the next look, and nothing of it stays behind.
func TestPausedLosesAContainer(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	d := w.frozen()
	c, err := w.spy.HostComponents.Container(w.inst["c"])
	must(t, err)
	_, err = c.Delete(w.ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.workloads(d.ID)[1].Handle}))
	must(t, err)
	w.settled(d.ID, "a replica of it is gone")
}

// TestPausedGoesOnByHand: somebody lets it go on beside Kild. It is paused
// again, or awake when it is used.
func TestPausedGoesOnByHand(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	d := w.frozen()
	var goesOn atomic.Bool
	w.reports(func(list []*containerv1.Workload) { // still one that is to stand still, for its backend
		if goesOn.Load() && len(list) > 0 {
			list[0].PausedAtMs = 0
		}
	})
	w.onPause(func(_ string, on bool) error { goesOn.Store(goesOn.Load() && !on); return nil })
	goesOn.Store(true)
	w.eventually("it is paused again", func() bool { return !goesOn.Load() })
	time.Sleep(300 * time.Millisecond)
	if len(w.held(d.ID)) != 2 || len(w.engine().FrozenServices()) != 1 {
		t.Fatalf("%d stand still\n%s", len(w.held(d.ID)), w.logs.all())
	}
	w.onPause(func(_ string, on bool) error {
		if on {
			return refuse(connect.CodeFailedPrecondition, "a request has no answer yet")
		}
		return nil
	})
	goesOn.Store(true)
	w.waitState(d.ID, domain.DeployActive, 10*time.Second)
	if w.starts() != 0 || len(w.workloads(d.ID)) != 2 || len(w.held(d.ID)) != 0 {
		t.Fatalf("%d starts, %v", w.starts(), w.workloads(d.ID))
	}
}

// TestPausedAcrossARestart: the server comes back and knows it; one that died
// in the middle of a pause, or of letting it go on, finishes the work.
func TestPausedAcrossARestart(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	d := w.frozen()
	since := w.engine().FrozenServices()[0].Since
	w.kill()
	w.boot(nil)
	if fs := w.engine().FrozenServices(); len(fs) != 1 || !fs[0].Since.Equal(since) {
		t.Fatalf("after a restart: %+v, paused since %s", fs, since)
	}
	w.eventually("the routes lead to the new activator", func() bool { return w.activatorAddr() != "" })
	if _, err := w.engine().WakeNow(w.ctx, w.env.ID, w.resID); err != nil || w.starts() != 0 {
		t.Fatalf("%v, %d starts", err, w.starts())
	}

	stuck := make(chan struct{}) // the server dies while it pauses
	ctx, die := context.WithCancel(w.ctx)
	w.onPause(func(string, bool) error { close(stuck); <-ctx.Done(); return ctx.Err() })
	eng, ended := w.engine(), make(chan error, 1)
	go func() { _, err := eng.SleepResource(ctx, w.env.ID, w.resID); ended <- err }()
	<-stuck
	w.kill() // first: with only the one who asked gone, the service is stopped instead
	die()
	if err := <-ended; err == nil {
		t.Error("it says that it sleeps")
	}
	w.onPause(nil)
	if n := len(w.workloads(d.ID)); n != 2 {
		t.Fatalf("the test means nothing: %d replicas", n)
	}
	w.boot(nil)
	w.settled(d.ID, "a replica of it is gone")
	_, err := w.engine().WakeNow(w.ctx, w.env.ID, w.resID)
	must(t, err)

	w.freeze(d)
	stuck = make(chan struct{}) // and while it lets it go on
	w.onPause(func(string, bool) error {
		close(stuck)
		time.Sleep(50 * time.Millisecond)
		return refuse(connect.CodeUnavailable, "gone")
	})
	eng = w.engine()
	go func() { _, _ = eng.WakeResource(w.ctx, w.env.ID, w.resID) }()
	<-stuck
	w.onPause(nil)
	w.kill()
	w.boot(nil)
	w.waitState(d.ID, domain.DeployActive, 15*time.Second)
	w.eventually("nothing stands still", func() bool { return len(w.workloads(d.ID)) == 2 && len(w.held(d.ID)) == 0 })
}

// TestPauseEnds: the longest pause, the setting switched off, and a host that is short of memory.
func TestPauseEnds(t *testing.T) {
	t.Parallel()
	for why, does := range map[string]func(w *world, d *domain.Deployment){
		"it was paused for ": func(w *world, _ *domain.Deployment) { w.set("deploy.sleep.pause_max", 200) },
		"Pause when sleeping is off": func(w *world, _ *domain.Deployment) {
			w.setSpec(strings.Replace(string(w.doc.Resources[w.resID].Spec), `"pauseWhenSleeping":true`, `"pauseWhenSleeping":false`, 1))
			w.saved()
		},
		"the host ran low on memory": func(w *world, _ *domain.Deployment) { w.host(0, 0, 0, 40) },
	} {
		t.Run(why, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.set("deploy.sleep.check_interval", 1000)
			w.boot(nil)
			d := w.frozen()
			does(w, d)
			w.settled(d.ID, why)
			if _, err := w.engine().WakeNow(w.ctx, w.env.ID, w.resID); err != nil || w.starts() != 2 {
				t.Fatalf("%v, %d starts", err, w.starts())
			}
		})
	}
}

// TestPausedMakesRoom: on a host without memory what is only paused stops first, and
// a service that runs sleeps only when that was not enough. One that does not stop holds up nobody.
func TestPausedMakesRoom(t *testing.T) {
	t.Parallel()
	for _, stops := range []bool{true, false} {
		w := newWorld(t)
		w.set("deploy.sleep.pause_quiet", 200)
		web, api := w.two()
		web = w.frozenNow(web)
		if !stops {
			w.spy.mu.Lock()
			w.spy.noStop = func(id string) error {
				if strings.HasPrefix(id, web.ID) {
					return errors.New("the backend does not answer")
				}
				return nil
			}
			w.spy.mu.Unlock()
		}
		if order, err := w.engine().PressureOrder(w.ctx, ""); err != nil || len(order) != 1 || order[0].DeploymentID != api.ID {
			t.Errorf("one that sleeps is not put to sleep: %+v %v", order, err)
		}
		s := w.host(0, 0, 0, 40)
		d, err := w.st.GetDeployment(w.ctx, web.ID)
		must(t, err)
		switch {
		case w.state().State != domain.DeployActive:
			t.Fatalf("stops %t: api is %s", stops, w.state().State)
		case stops && (len(s.Steps) != 1 || s.Steps[0].Kind != "stop" || s.Steps[0].ResourceID != web.ResourceID || s.Steps[0].FreedBytes/mib != 3686 || deploy.Frozen(d) || d.State != domain.DeploySleeping || len(w.workloads(web.ID)) != 0):
			t.Fatalf("web stops for real: %s %q %+v", d.State, d.Step, s.Steps)
		case !stops && (len(s.Steps) != 0 || !deploy.Frozen(d)):
			t.Fatalf("web stands still, so it may not be shown as running: %s %q %+v", d.State, d.Step, s.Steps)
		}
		s = w.host(10, 0, 0, 40)
		if len(s.Steps) == 0 || s.Steps[0].Kind != "sleep" || w.state().State != domain.DeploySleeping {
			t.Fatalf("stops %t: api is next: %+v", stops, s.Steps)
		}
		if strings.Contains(w.logs.all(), "Kild first stopped a sleeping service that was only paused, which was not enough.") != stops {
			t.Errorf("stops %t:\n%s", stops, w.logs.all())
		}
	}
}

// frozenNow turns the setting on for a service that runs, and puts it to sleep.
func (w *world) frozenNow(d *domain.Deployment) *domain.Deployment {
	w.t.Helper()
	r := w.doc.Resources[d.ResourceID]
	r.Spec = []byte(strings.Replace(string(r.Spec), `"config":{`, `"config":{"pauseWhenSleeping":true,`, 1))
	w.saved()
	return w.freeze(d)
}

// TestPausedMeanwhile: a service that was to sleep for its memory was paused in between,
// or is about to be. That frees nothing, so it stops for real, and nobody waits for its rest.
func TestPausedMeanwhile(t *testing.T) {
	t.Parallel()
	for _, rests := range []bool{true, false} {
		w := newWorld(t)
		w.pauseable("")
		w.uses(map[string]int{"grafana": 4096})
		if !rests {
			w.set("deploy.sleep.pause_quiet", 60_000)
			w.onPause(func(_ string, on bool) error {
				if on {
					return refuse(connect.CodeFailedPrecondition, "a request on port 8080 has no answer yet")
				}
				return nil
			})
		}
		w.boot(nil)
		d := w.up("v1")
		asleep := make(chan error, 1)
		w.stats(func(context.Context) error {
			if d, err := w.st.GetDeployment(w.ctx, d.ID); err != nil || d.State != domain.DeployActive {
				return err
			}
			go func() { _, err := w.engine().SleepResource(w.ctx, w.env.ID, w.resID); asleep <- err }()
			if rests {
				return <-asleep
			}
			w.waitState(d.ID, domain.DeploySleeping, 10*time.Second)
			return nil
		})
		began := time.Now()
		w.host(0, 0, 0, 40)
		d, err := w.st.GetDeployment(w.ctx, d.ID)
		must(t, err)
		if d.State != domain.DeploySleeping || deploy.Frozen(d) || len(w.workloads(d.ID)) != 0 || time.Since(began) > 30*time.Second {
			t.Errorf("rests %t: %s %q with %d containers after %s", rests, d.State, d.Step, len(w.workloads(d.ID)), time.Since(began))
		}
	}
}

// TestPausedSoonMakesRoom: a service that is about to be paused serves nobody and holds its memory, so
// it stops before one that runs has to sleep, and nobody waits for its rest.
func TestPausedSoonMakesRoom(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set("deploy.sleep.pause_quiet", 60_000)
	web, api := w.two()
	r := w.doc.Resources[web.ResourceID]
	r.Spec = []byte(strings.Replace(string(r.Spec), `"config":{`, `"config":{"pauseWhenSleeping":true,`, 1))
	w.saved()
	asks := make(chan struct{}, 1000)
	w.onPause(func(_ string, on bool) error {
		if on {
			asks <- struct{}{}
			return refuse(connect.CodeFailedPrecondition, "a request on port 8080 has no answer yet")
		}
		return nil
	})
	asleep := make(chan error, 1)
	go func() { _, err := w.engine().SleepResource(w.ctx, w.env.ID, web.ResourceID); asleep <- err }()
	<-asks
	s := w.host(0, 0, 0, 40)
	must(t, <-asleep)
	d, err := w.st.GetDeployment(w.ctx, web.ID)
	must(t, err)
	if len(s.Steps) != 1 || s.Steps[0].Kind != "stop" || d.State != domain.DeploySleeping || deploy.Frozen(d) || len(w.workloads(web.ID)) != 0 {
		t.Errorf("web: %s %q %+v", d.State, d.Step, s.Steps)
	}
	if d, err := w.st.GetDeployment(w.ctx, api.ID); err != nil || d.State != domain.DeployActive {
		t.Errorf("api: %+v %v", d, err)
	}
}

// TestPausedStopHangs: a paused service whose stop does not end holds up nobody who can make room.
func TestPausedStopHangs(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set("deploy.sleep.pause_quiet", 200)
	w.set("memory.pressure.step_interval", 1000)
	w.set("deploy.stop.grace", 60_000)
	web, api := w.two()
	web = w.frozenNow(web)
	hangs := make(chan struct{})
	w.spy.mu.Lock()
	w.spy.noStop = func(id string) error {
		if strings.HasPrefix(id, web.ID) {
			<-hangs
		}
		return nil
	}
	w.spy.mu.Unlock()
	defer close(hangs)
	w.engine().Look(w.ctx, w.reading(0, 0, 0, 40))
	w.engine().Look(w.ctx, w.reading(70, 0, 0, 40)) // it is still at it
	time.Sleep(1500 * time.Millisecond)
	w.engine().Look(w.ctx, w.reading(80, 0, 0, 40))
	w.waitState(api.ID, domain.DeploySleeping, 15*time.Second)
}

// TestPausedWhileSomebodyLooked: what was listed before a service stood still says nothing about it.
func TestPausedWhileSomebodyLooked(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.pauseable("")
	w.boot(nil)
	d := w.up("v1")
	asked, over := make(chan struct{}), make(chan struct{})
	var once sync.Once
	w.onPause(func(_ string, on bool) error {
		first := false
		once.Do(func() { first = true })
		if !on || !first {
			return nil
		}
		w.spy.mu.Lock()
		w.spy.onList = func(ws []*containerv1.Workload) {
			if len(ws) == 0 { // of the paused ones: there is none yet
				<-over
			}
		}
		w.spy.mu.Unlock()
		go func() { defer close(asked); w.engine().CheckFrozen(w.ctx) }()
		time.Sleep(200 * time.Millisecond)
		return refuse(connect.CodeFailedPrecondition, "a request on port 8080 has no answer yet")
	})
	d = w.freeze(d)
	close(over)
	<-asked
	time.Sleep(300 * time.Millisecond) // a few looks more
	if d, err := w.st.GetDeployment(w.ctx, d.ID); err != nil || !deploy.Frozen(d) || len(w.held(d.ID)) != 2 {
		t.Errorf("%s %q, %d stand still: %v", d.State, d.Step, len(w.held(d.ID)), err)
	}
}

// TestNeitherPausedNorStopped: a service that its backend can neither pause nor stop is not shown as asleep.
func TestNeitherPausedNorStopped(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.pauseable("")
	w.boot(nil)
	d := w.up("v1")
	no := errors.New("the backend does not answer")
	w.onPause(func(string, bool) error { return no })
	w.spy.mu.Lock()
	w.spy.noStop = func(string) error { return no }
	w.spy.mu.Unlock()
	if _, err := w.engine().SleepResource(w.ctx, w.env.ID, w.resID); err == nil {
		t.Error("Sleep now says that it worked")
	}
	if d := w.state(); d.State != domain.DeployActive || d.Step != "" || !strings.Contains(d.Message, "did not stop it") || len(w.engine().FrozenServices()) != 0 {
		t.Errorf("%s %q %q, noted: %v", d.State, d.Step, d.Message, w.engine().FrozenServices())
	}
	w.onPause(nil)
	w.spy.mu.Lock()
	w.spy.noStop = nil
	w.spy.mu.Unlock()
	w.freeze(d)
}

// TestPausedIsStoppedForReal goes through what takes a sleeping service for a
// stopped one (the list in docs/36): nothing of it may be left standing still.
func TestPausedIsStoppedForReal(t *testing.T) {
	t.Parallel()
	gone := func(w *world, d *domain.Deployment, state domain.DeploymentState) {
		w.t.Helper()
		w.waitState(d.ID, state, 15*time.Second)
		if n := len(w.workloads(d.ID)); n != 0 {
			w.t.Errorf("%d containers left", n)
		}
	}
	for name, does := range map[string]func(w *world, d *domain.Deployment){
		"a new version replaces it": func(w *world, d *domain.Deployment) {
			v2 := w.up("v2")
			w.converged(v2, d)
		},
		"its variables change": func(w *world, d *domain.Deployment) {
			w.doc.Resources[w.resID].Variables = map[string]domain.Variable{"A": {Value: "1"}}
			w.converged(w.up("v2"), d)
		},
		"stopped by hand, or before an upgrade": func(w *world, d *domain.Deployment) {
			_, err := w.engine().PauseResource(w.ctx, w.env.ID, w.resID, "Ada", nil)
			must(w.t, err)
			gone(w, d, domain.DeployPaused)
			d, err = w.engine().ResumeResource(w.ctx, w.env.ID, w.resID, nil)
			must(w.t, err)
			w.converged(d)
		},
		"stopped or deleted for good": func(w *world, d *domain.Deployment) {
			must(w.t, w.st.Tx(w.ctx, func(tx store.Tx) error { return w.engine().Teardown(w.ctx, tx, w.env.ID, w.resID) }))
			gone(w, d, domain.DeployRemoved)
		},
		"its files change": func(w *world, d *domain.Deployment) {
			args, _ := json.Marshal(map[string]any{"deploymentId": d.ID, "revision": 2})
			must(w.t, w.engine().LiveFilesJob(w.ctx, &domain.Job{Args: args}))
			w.settled(d.ID, "its files changed")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.boot(nil)
			d := w.frozen()
			does(w, d)
			w.eventually("it is not named any more", func() bool { return len(w.engine().FrozenServices()) == 0 })
			if v := w.spy.violations(); len(v) != 0 {
				t.Error(v)
			}
		})
	}

	t.Run("a stop while it goes on", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.boot(nil)
		d := w.frozen()
		w.reports(func(list []*containerv1.Workload) {
			for _, x := range list {
				x.Health = containerv1.Health_HEALTH_STARTING
			}
		})
		ended := make(chan error, 1)
		go func() { _, err := w.engine().WakeResource(w.ctx, w.env.ID, w.resID); ended <- err }()
		w.waitMessage(d.ID, "Waking up")
		_, err := w.engine().PauseResource(w.ctx, w.env.ID, w.resID, "Ada", nil)
		must(t, err)
		if err := <-ended; err == nil {
			t.Error("the wake says it worked")
		}
		gone(w, d, domain.DeployPaused)
	})

	t.Run("workflow runs still need the old version", func(t *testing.T) {
		t.Parallel()
		k := newKeeper(t)
		k.start(nil)
		k.pauseable(`,"workflows":true`)
		v1 := k.freeze(k.up("v1"))
		k.needs(v1.ID)
		k.up("v2")
		k.at(v1.ID, "held")
		if n := len(k.workloads(v1.ID)); n != 0 {
			t.Errorf("%d replicas of the old version stand still", n)
		}
		must(t, k.ask(v1.ID)) // a run wakes it with a start
		if n := len(k.workloads(v1.ID)); n == 0 || len(k.held(v1.ID)) != 0 {
			t.Errorf("%d replicas, %d stand still", n, len(k.held(v1.ID)))
		}
	})

	t.Run("another service gets its volume", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.boot(nil)
		vol, other := domain.NewID("res"), domain.NewID("res")
		mounts := []domain.VolumeAttachment{{Volume: vol, MountPath: "/data"}}
		w.doc.Resources[vol] = &domain.Resource{Kind: domain.KindVolume, Name: "data", Icon: domain.Icon{Kind: domain.IconLucide, Value: "database"}, Spec: json.RawMessage(`{"config":{}}`)}
		w.doc.Resources[w.resID].Volumes = mounts
		w.pauseable("")
		w.setSpec(strings.Replace(string(w.doc.Resources[w.resID].Spec), `"replicas":2`, `"replicas":1`, 1))
		d := w.freeze(w.up("v1"))
		w.doc.Resources[other] = &domain.Resource{Kind: domain.KindService, Name: "next", Hostname: "next", Icon: domain.Icon{Kind: domain.IconLucide, Value: "server"},
			Spec: json.RawMessage(`{"source":{"image":"web:1"},"config":{"healthcheckPath":"/health","replicas":1}}`), Volumes: mounts}
		w.doc.Resources[w.resID].Volumes = nil
		w.saved()
		w.resID = other
		late := 0 // still there as the other one starts
		w.spy.mu.Lock()
		w.spy.onApply = func() error { late += len(w.workloads(d.ID)); return nil }
		w.spy.mu.Unlock()
		w.up("next")
		w.settled(d.ID, "its volume goes to next")
		w.spy.mu.Lock()
		defer w.spy.mu.Unlock()
		if late != 0 {
			t.Error("the other one started beside it")
		}
	})
}

// TestPausedIsReachedInto: whoever opens something in it wakes it; whoever only shows what runs does not.
func TestPausedIsReachedInto(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	d := w.frozen()
	open := &terminal.Workloads{Store: w.st, Engine: w.engine()}
	res := w.doc.Resources[w.resID]
	var p *terminal.Problem
	if _, err := open.Look(w.ctx, w.env.ID, res, w.resID); !errors.As(err, &p) || p.Code != "sleeping" || len(w.held(d.ID)) != 2 {
		t.Fatalf("looking at it: %v, %d stand still", err, len(w.held(d.ID)))
	}
	wl, err := open.Find(w.ctx, w.env.ID, res, w.resID, 1)
	must(t, err)
	if wl.Replica.Index != 1 || len(wl.Replicas) != 2 || len(w.held(d.ID)) != 0 || w.starts() != 0 {
		t.Fatalf("%+v, %d stand still, %d starts", wl.Replicas, len(w.held(d.ID)), w.starts())
	}
	w.waitState(d.ID, domain.DeployActive, time.Second)
}

// TestPausedOnMachines: a machine that is emptied, a volume that moves, a
// machine that is lost and comes back.
func TestPausedOnMachines(t *testing.T) {
	t.Parallel()
	paused := func(t *testing.T, volume bool, nodes ...string) (*cluster, string, *domain.Deployment) {
		c := newCluster(t, nodes...)
		vol := c.service(map[string]any{"sleepWhenIdle": true, "pauseWhenSleeping": true}, volume)
		c.saved()
		c.world.set("deploy.sleep.pause_check", 100)
		c.world.set("deploy.sleep.pause_quiet", 200)
		if !volume {
			c.change(placement.Server, func(m *machine) { m.out = "it is full" })
		}
		c.boot(nil)
		c.inst["c"] = "agent:container" // where the helpers look: on every machine
		d := c.up("v1")
		if !volume {
			c.change(placement.Server, func(m *machine) { m.out = "" })
		}
		return c, vol, c.freeze(d)
	}
	wakes := func(c *cluster, d *domain.Deployment, on string) {
		c.t.Helper()
		_, err := c.engine().WakeNow(c.ctx, c.env.ID, c.resID)
		must(c.t, err)
		if got := c.on(d.ID); got != on {
			c.t.Errorf("awake on %s, want %s", got, on)
		}
		if n := len(c.held(d.ID)); n != 0 {
			c.t.Errorf("%d stand still", n)
		}
	}

	t.Run("it wakes where it is", func(t *testing.T) {
		t.Parallel()
		c, _, d := paused(t, false, "fra")
		if work, err := c.engine().WorkOnNodes(c.ctx); err != nil || len(work["nd_fra"]) != 1 {
			t.Errorf("what it holds does not count any more: %+v %v", work, err)
		}
		began := c.held(d.ID)[0].StartedAtMs
		wakes(c, d, "fra")
		if ws := c.workloads(d.ID); len(ws) != 1 || ws[0].StartedAtMs != began {
			t.Errorf("it was started again: %v", ws)
		}
	})
	t.Run("the machine is emptied", func(t *testing.T) {
		t.Parallel()
		c, _, d := paused(t, false, "fra")
		c.change("fra", func(m *machine) { m.out = "It takes no new work" })
		did, err := c.engine().ClearNode(c.ctx, "nd_fra", false)
		must(t, err)
		if want := "web is not kept paused there any more"; !slices.Equal(did, []string{want}) {
			t.Errorf("%q, want %q", did, want)
		}
		c.eventually("nothing of it is there", func() bool { return len(c.runs("fra")) == 0 })
		wakes(c, d, placement.Server)
	})
	t.Run("its volume moves", func(t *testing.T) {
		t.Parallel()
		c, vol, d := paused(t, true, "fra")
		key := deploy.VolumeKey(c.env.ID, vol)
		from, to := c.on(d.ID), "fra"
		if from == to {
			to = placement.Server
		}
		c.write(from, key, "rows", "precious")
		if m := c.moved(c.move(vol, to, "").ID); m.State != deploy.MoveDone {
			t.Fatalf("%+v", m)
		}
		if len(c.runs(from)) != 0 || c.read(to, key, "rows") != "precious" {
			t.Fatalf("still on %s: %v, there: %q", from, c.runs(from), c.read(to, key, "rows"))
		}
		wakes(c, d, to)
	})
	t.Run("the machine is lost", func(t *testing.T) {
		t.Parallel()
		c, _, d := paused(t, false, "fra")
		c.lose("fra", 24*time.Hour)
		time.Sleep(300 * time.Millisecond) // it is left alone: nobody asks for it, and nobody knows
		if got, err := c.st.GetDeployment(c.ctx, d.ID); err != nil || !deploy.Frozen(got) {
			t.Fatalf("%+v %v", got, err)
		}
		wakes(c, d, placement.Server)
		c.comeBack("fra")
		c.until("the old copy is stopped", 15*time.Second, func() bool { return len(c.runs("fra")) == 0 })
		if on := c.on(d.ID); on != placement.Server {
			t.Errorf("on %s", on)
		}
	})
}

// TestPausedMakesRoomWhereItIs: a machine that is short stops what is paused on it, and what is paused or
// runs elsewhere is left alone. A service with a replica on each of two machines is stopped once, also when
// both are short at the same moment, or when one is away: that one's copy is stopped when it is back.
func TestPausedMakesRoomWhereItIs(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "berlin", "tokyo")
	c.world.set("memory.pressure.min_gain", 0) // what the fakes hold is little
	c.world.set("deploy.sleep.pause_check", 100)
	c.world.set("deploy.sleep.pause_quiet", 200)
	c.world.set("deploy.stop.grace", 5000)
	c.world.set("memory.pressure.step_interval", 1000)
	for _, m := range c.ms { // a stop takes longer than a step, and long enough for the other machine to want the same one
		_, err := m.host.Update(c.ctx, "container", component.UpdateRequest{Config: json.RawMessage(`{"pullSeconds":0.01,"startSeconds":0.05,"stopSeconds":1.5,"healthSeconds":0.1,"logLinesPerMinute":0,"tickMillis":20}`)})
		must(t, err)
		m.serves(t)
	}
	c.boot(nil)
	c.inst["c"] = "agent:container" // where the helpers look: on every machine
	add := func(name string, nodes ...string) *domain.Deployment {
		t.Helper()
		id, r := domain.NewID("res"), *c.doc.Resources[c.resID]
		r.Name, r.Hostname = name, name
		c.doc.Resources[id], c.resID = &r, id
		c.service(map[string]any{"domains": nil, "replicas": len(nodes), "pauseWhenSleeping": true, "placement": map[string]any{"nodes": nodes}}, false)
		c.saved()
		return c.up(name)
	}
	short := func(node string, minute int) deploy.MemoryState {
		c.change(node, func(m *machine) {
			m.memory = hostmem.Answer{HostMemory: hostmem.HostMemory{At: c.from.Add(time.Duration(minute) * time.Minute), TotalBytes: 16 << 30, AvailableBytes: 1 << 20, PSI: true}}
		})
		return c.eng.MemoryOn(c.ctx, "nd_"+node)
	}
	did := func(s deploy.MemoryState) deploy.MemoryStep { // one: stops that follow each other are shown together
		t.Helper()
		if len(s.Steps) != 1 || s.Steps[0].Kind != "stop" {
			t.Fatalf("what is paused is enough: %+v", s)
		}
		return s.Steps[0]
	}
	now := func(d *domain.Deployment) *domain.Deployment {
		t.Helper()
		d, err := c.st.GetDeployment(c.ctx, d.ID)
		must(t, err)
		return d
	}
	stopped := func(d *domain.Deployment) bool {
		d = now(d)
		return d.State == domain.DeploySleeping && d.Step == ""
	}

	runs := add("runs", "nd_berlin", "nd_tokyo")
	there := c.freeze(add("there", "nd_tokyo")) // for longer, so it would be the first
	here := c.freeze(add("here", "nd_berlin"))
	berlin := did(short("berlin", 0))
	if !stopped(here) {
		t.Fatal("berlin is short, and what is paused there is not stopped")
	}
	if n := len(c.held(there.ID)); n != 1 || !deploy.Frozen(now(there)) {
		t.Fatalf("berlin is short, and of what is paused on tokyo %d stand still: %q", n, now(there).Message)
	}
	tokyo := did(short("tokyo", 0))
	if !stopped(there) { // tokyo waits for nothing that berlin did
		t.Fatal("tokyo is short, and what is paused there is not stopped")
	}

	both := c.freeze(add("both", "nd_berlin", "nd_tokyo"))
	done := make(chan deploy.MemoryState, 1)
	go func() { done <- short("berlin", 1) }()
	c.until("berlin stops it", 10*time.Second, func() bool {
		return slices.ContainsFunc(c.workloads(both.ID), func(w *containerv1.Workload) bool {
			return w.State == containerv1.WorkloadState_WORKLOAD_STATE_STOPPING
		})
	})
	if s := did(short("tokyo", 1)); s != tokyo {
		t.Errorf("berlin stopped it, and tokyo says that it did: %+v", s)
	}
	if !stopped(both) { // or one that runs would be next
		t.Error("tokyo does not wait for the stop that berlin is at")
	}
	if s := did(<-done); s == berlin || !stopped(both) || len(c.workloads(both.ID)) != 0 {
		t.Fatalf("both are short: %+v, and %v is left", s, c.workloads(both.ID))
	} else {
		berlin = s
	}

	_, err := c.eng.WakeNow(c.ctx, c.env.ID, both.ResourceID)
	must(t, err)
	both = c.freeze(both)
	c.lose("tokyo", 0)
	if s := did(short("tokyo", 2)); s != tokyo || !deploy.Frozen(now(both)) {
		t.Fatalf("something was decided for a machine that is away: %q", now(both).Message)
	}
	if s := did(short("berlin", 2)); s == berlin || !stopped(both) {
		t.Fatalf("berlin is short while tokyo is away: %q", now(both).Message)
	}
	left := func() bool {
		return slices.ContainsFunc(c.runs("tokyo"), func(id string) bool { return strings.HasPrefix(id, both.ID) })
	}
	if !left() {
		t.Fatal("nobody can have stopped the one on tokyo")
	}
	c.comeBack("tokyo")
	c.until("the one on tokyo is stopped too", 15*time.Second, func() bool { return !left() })
	if d := now(runs); d.State != domain.DeployActive {
		t.Errorf("one that runs was put to sleep: %q", d.Message)
	}
}

// TestPausedKeepsItsSwap: a paused service whose share gets smaller is told so once and stands still on.
// It may have more in swap than that, and cannot use it back, so nobody is warned until it is awake. What
// its stop frees includes it.
func TestPausedKeepsItsSwap(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set("deploy.sleep.pause_quiet", 200)
	w.set("memory.paused.after", 0) // else it may have any amount there (D467)
	w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":1,"memoryLimit":2147483648}}`)
	w.uses(map[string]int{"alpine": 1536})
	w.boot(nil)
	w.eng.SwapIs(nvme)
	d := w.up("v1")
	reading := func(sec, left, total int) deploy.HostMemory {
		h := w.reading(sec, left, total, 0)
		h.SwapTotalBytes = uint64(total) * mib //nolint:gosec // small
		return h
	}
	w.eng.Memory(w.ctx, reading(0, 9000, 8192))
	if got := w.swap(d.ID)[0]; got != 921 {
		t.Fatalf("it may have %d MiB", got)
	}
	c, err := w.spy.Container(w.inst["c"])
	must(t, err)
	for range 2 { // the fake gives a quarter at a time
		_, err = c.Reclaim(w.ctx, connect.NewRequest(&containerv1.ReclaimRequest{Handle: w.workloads(d.ID)[0].Handle, Bytes: 250 * mib}))
		must(t, err)
	}
	d = w.frozenNow(d)
	since := w.held(d.ID)[0].PausedAtMs
	w.spy.mu.Lock()
	w.spy.limited = 0
	w.spy.mu.Unlock()

	state := func(h deploy.HostMemory) deploy.SwapService {
		t.Helper()
		s, err := w.eng.SwapState(w.ctx, "", hostmem.Answer{HostMemory: h, Swap: &hostmem.Swap{Areas: []hostmem.SwapArea{nvme}}})
		if err != nil || len(s.Services) != 1 {
			t.Fatalf("%+v %v", s, err)
		}
		return s.Services[0]
	}
	for sec := 60; sec <= 180; sec += 60 {
		h := reading(sec, 9000, 4096)
		w.eng.Memory(w.ctx, h)
		x := state(h)
		if n := w.limited(); n != 1 || x.LimitBytes == nil || *x.LimitBytes != 460*mib || w.swap(d.ID)[0] != 460 {
			t.Fatalf("after %d s: told %d times, %+v", sec, n, x)
		}
		if !x.Paused || x.Over || x.Later != "" || x.UsedBytes == nil || *x.UsedBytes != 500*mib {
			t.Errorf("after %d s: %+v", sec, x)
		}
	}
	if held := w.held(d.ID); len(held) != 1 || held[0].PausedAtMs != since {
		t.Fatalf("it does not stand still on: %v", held)
	}

	_, err = w.eng.WakeNow(w.ctx, w.env.ID, w.resID)
	must(t, err)
	if x := state(reading(180, 9000, 4096)); x.Paused || !x.Over {
		t.Errorf("awake it has more in swap than it may: %+v", x)
	}
	w.freeze(d)
	s := w.eng.Memory(w.ctx, reading(240, 0, 0))
	if len(s.Steps) != 1 || s.Steps[0].Kind != "stop" || s.Steps[0].FreedBytes>>20 != (1536-500)*9/10+500 { // the fake's own memory is nine tenths of what it uses
		t.Errorf("its stop frees: %+v", s.Steps)
	}
}

// TestPausedKeepsNoOldRules: a changed policy stops it, since what it has open
// would go on under the old one. Not parallel: deploy.EgressPolicy is one for the process.
func TestPausedKeepsNoOldRules(t *testing.T) {
	w := newWorld(t)
	var allow atomic.Value
	allow.Store("203.0.113.0/24")
	old := deploy.EgressPolicy
	t.Cleanup(func() { w.kill(); deploy.EgressPolicy = old })
	deploy.EgressPolicy = func(context.Context, string, string, *domain.Resource) (*networkv1.EgressPolicy, error) {
		return &networkv1.EgressPolicy{Allowlist: true, AllowCidrs: []string{allow.Load().(string)}}, nil
	}
	must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "egress.apply.interval", 3_600_000, ""))
	w.boot(nil)
	d := w.frozen()
	w.engine().EgressChanged()
	time.Sleep(500 * time.Millisecond)
	if n := len(w.held(d.ID)); n != 2 {
		t.Fatalf("nothing changed, and %d stand still", n)
	}
	allow.Store("198.51.100.0/24")
	w.engine().EgressChanged()
	w.settled(d.ID, "its project's Internet access changed")
}
