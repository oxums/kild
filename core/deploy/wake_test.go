package deploy_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/activator"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// asleep deploys a service of two replicas, puts it to sleep and returns the
// address of its activator.
func (w *world) asleep() (*domain.Deployment, string) {
	w.t.Helper()
	w.set("deploy.sleep.page_after", 30)
	w.setSpec(`{"source":{"image":"grafana/grafana"},
		"config":{"healthcheckPath":"/health","replicas":2,"sleepWhenIdle":true,"domains":[{"host":"` + host + `","port":8080}]}}`)
	d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	_, err := w.engine().SleepResource(w.ctx, w.env.ID, w.resID)
	must(w.t, err)
	w.spy.mu.Lock()
	w.spy.applied = nil
	w.spy.mu.Unlock()
	return d, w.activatorAddr()
}

func (w *world) activatorAddr() string {
	w.t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		for _, e := range w.spy.endpoints() {
			if e.State == ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR {
				return e.Address
			}
		}
	}
	w.t.Fatal("no activator endpoint")
	return ""
}

func (w *world) starts() (n int) {
	w.spy.mu.Lock()
	defer w.spy.mu.Unlock()
	return len(w.spy.applied)
}

func (w *world) reports(f func([]*containerv1.Workload)) {
	w.spy.mu.Lock()
	defer w.spy.mu.Unlock()
	w.spy.onList = f
}

const chrome = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0 Safari/537.36"

func openPage(t *testing.T, addr string) (int, http.Header, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/d/home?x=1", nil)
	req.Header.Set("User-Agent", chrome)
	req.Header.Set("Accept", "text/html,*/*;q=0.8")
	res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	must(t, err)
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res.StatusCode, res.Header, string(b)
}

// Two tabs open a sleeping service whose image is gone: both get the page, which
// says each time it loads how far the one wake is, until the service is up.
func TestWakePageSaysTheStep(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	d, addr := w.asleep()
	began := time.Now()
	var here atomic.Bool // the image; the test says when, so a busy machine misses no step
	w.reports(func(list []*containerv1.Workload) {
		for _, x := range list {
			if !here.Load() {
				x.State, x.Health = containerv1.WorkloadState_WORKLOAD_STATE_CREATING, containerv1.Health_HEALTH_UNSPECIFIED
				x.Pull = &containerv1.ImagePull{Phase: "downloading", StartedAtMs: began.UnixMilli(), Layers: []*containerv1.PullLayer{{Id: "a", Status: "downloading", Current: 400, Total: 1000}}}
			}
		}
	})
	code, h, body := openPage(t, addr)
	if code != 503 || h.Get("Cache-Control") != "no-store" || h.Get("Retry-After") == "" || h.Get("X-Kild-Wake") != "waking" || !strings.Contains(body, "Starting") {
		t.Fatalf("page: %d %v", code, h)
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Fatalf("the page took %s", took)
	}
	pulled := w.waitMessage(d.ID, "Waking up: pulling its image")
	if pulled.State != domain.DeploySleeping {
		t.Fatalf("while pulling: %s", pulled.State)
	}
	for range 2 {
		if _, _, body = openPage(t, addr); !strings.Contains(body, "Pulling the image of ") || !strings.Contains(body, " of 1.0 kB.") {
			t.Fatal("no pull with progress on the page")
		}
	}
	here.Store(true)
	w.waitState(d.ID, domain.DeployActive, 5*time.Second)
	w.spy.mu.Lock()
	defer w.spy.mu.Unlock()
	if len(w.spy.applied) != 2 {
		t.Fatalf("%d starts for two replicas", len(w.spy.applied))
	}
	for _, a := range w.spy.applied {
		if !a.PreferLocalImage || a.ImageAuth == nil {
			t.Fatal("a wake may ask the registry, or for its login, although the image is there")
		}
	}
}

// The image of a private service is gone from the machine: the same wake asks
// again with the login, which it did not look up while the image could be there.
func TestWakeAsksAgainWithTheLogin(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	d, _ := w.asleep()
	w.reports(func(list []*containerv1.Workload) {
		w.spy.mu.Lock()
		defer w.spy.mu.Unlock()
		for _, a := range w.spy.applied {
			if a.ImageAuth == nil {
				return
			}
		}
		for _, x := range list {
			x.State, x.Health, x.Message = containerv1.WorkloadState_WORKLOAD_STATE_FAILED, containerv1.Health_HEALTH_UNSPECIFIED, "the registry refused access to x: denied"
			x.Pull = &containerv1.ImagePull{Phase: "failed", Error: x.Message}
		}
	})
	if _, err := w.engine().WakeNow(w.ctx, w.env.ID, w.resID); err != nil {
		t.Fatal(err)
	}
	w.waitState(d.ID, domain.DeployActive, 5*time.Second)
	w.spy.mu.Lock()
	defer w.spy.mu.Unlock()
	if a := w.spy.applied; len(a) != 4 || a[1].ImageAuth == nil || a[2].ImageAuth != nil || a[2].PreferLocalImage {
		t.Fatalf("%d starts: %v", len(a), a)
	}
}

func (w *world) waitMessage(id, prefix string) *domain.Deployment {
	w.t.Helper()
	var d *domain.Deployment
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		var err error
		if d, err = w.st.GetDeployment(w.ctx, id); err == nil && strings.HasPrefix(d.Message, prefix) {
			return d
		}
	}
	w.t.Fatalf("message %q, want %q", d.Message, prefix)
	return nil
}

// A pull that cannot work is told at once and in the visitor's words, starts
// no wake for every request, and leaves the service asleep to be tried again.
func TestWakeSaysWhyItFailed(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	d, addr := w.asleep()
	for _, c := range []struct{ err, reason, visitor string }{
		{"the registry refused access to x. Add a login for its host: 401 Unauthorized", "pull", "could not be downloaded"},
		{"x was not found in its registry. Check the name and tag", "pull", "could not be downloaded"},
		{"pull x: the download stalled: nothing arrived for 2m0s", "pull", "could not be downloaded"},
		{"the disk filled up while pulling x: no space left on device", "disk", "no room left"},
	} {
		w.reports(func(list []*containerv1.Workload) {
			for _, x := range list {
				x.State, x.Health, x.Message = containerv1.WorkloadState_WORKLOAD_STATE_FAILED, containerv1.Health_HEALTH_UNSPECIFIED, c.err
				x.Pull = &containerv1.ImagePull{Phase: "failed", Error: c.err}
			}
		})
		began := time.Now()
		_, err := w.engine().WakeNow(w.ctx, w.env.ID, w.resID)
		var f *activator.Failure
		if !errors.As(err, &f) || f.Reason != c.reason || !strings.Contains(f.Visitor, c.visitor) || !strings.Contains(err.Error(), c.err[:20]) {
			t.Fatalf("%s: %v (%+v)", c.err, err, f)
		}
		if took := time.Since(began); took > 5*time.Second {
			t.Fatalf("%s: told after %s", c.reason, took)
		}
		if got := w.waitMessage(d.ID, "Could not wake up: "); got.State != domain.DeploySleeping {
			t.Fatalf("%s: %s", c.reason, got.State)
		}
	}
	w.set("deploy.sleep.page_after", 10_000) // the answer is known, and a busy machine takes its time to give it
	n := w.starts()
	code, h, body := openPage(t, addr)
	if code != 503 || h.Get("X-Kild-Wake") != "failed" || !strings.Contains(body, "no room left") || !strings.Contains(body, "Still asleep") || strings.Contains(body, "no space left on device") || strings.Contains(body, "deploy.sleep") {
		t.Fatalf("failed page: %d %v", code, h)
	}
	if w.starts() != n {
		t.Fatal("a request right after the failure started another wake")
	}
	w.reports(nil)
	if _, err := w.engine().WakeNow(w.ctx, w.env.ID, w.resID); err != nil {
		t.Fatalf("a person who asks again: %v", err)
	}
	w.waitState(d.ID, domain.DeployActive, 5*time.Second)
}

// A server that dies in the middle of a wake goes on with it when it is back,
// and whoever waited for it is told to come back too.
func TestWakeGoesOnAfterARestart(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	d, _ := w.asleep()
	hold := func(list []*containerv1.Workload) {
		for _, x := range list {
			x.State, x.Health = containerv1.WorkloadState_WORKLOAD_STATE_STARTING, containerv1.Health_HEALTH_UNSPECIFIED
		}
	}
	w.reports(hold)
	eng := w.engine()
	waits := make(chan error, 1)
	go func() { _, err := eng.WakeResource(w.ctx, w.env.ID, w.resID); waits <- err }()
	w.waitMessage(d.ID, "Waking up: ")
	w.kill()
	w.reports(nil)
	if err, f := <-waits, (*activator.Failure)(nil); !errors.As(err, &f) || f.Reason != "gone" {
		t.Fatalf("a page that waits would not load again: %v", err)
	}
	if got, err := w.st.GetDeployment(w.ctx, d.ID); err != nil || got.State != domain.DeploySleeping {
		t.Fatalf("after the crash: %+v %v", got, err)
	}
	w.boot(nil)
	w.waitState(d.ID, domain.DeployActive, 10*time.Second)
}

// Pausing (or replacing) a service ends its wake instead of waiting for it, and
// nothing of it runs afterwards.
func TestPauseEndsAWake(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	d, _ := w.asleep()
	w.reports(func(list []*containerv1.Workload) {
		for _, x := range list {
			x.State = containerv1.WorkloadState_WORKLOAD_STATE_CREATING
		}
	})
	got := make(chan error, 1)
	go func() { _, err := w.engine().WakeResource(w.ctx, w.env.ID, w.resID); got <- err }()
	w.waitMessage(d.ID, "Waking up: ")
	began := time.Now()
	_, err := w.engine().PauseResource(w.ctx, w.env.ID, w.resID, "me", nil)
	must(t, err)
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("pausing took %s", took)
	}
	if err := <-got; err == nil {
		t.Fatal("the wake says it worked")
	}
	w.reports(nil)
	if n := len(w.workloads(d.ID)); n != 0 {
		t.Fatalf("%d replicas of a paused service", n)
	}
	needs, err := w.engine().NeededImages(w.ctx)
	must(t, err)
	if len(needs) != 1 || needs[0].Image != "grafana/grafana" || needs[0].State != domain.DeployPaused || needs[0].Nodes[0] != "server" {
		t.Fatalf("a paused service's image may be pruned: %+v", needs)
	}
}

// A sleep schedule keeps it asleep: nothing starts, and the page says so.
func TestWakePageOfASchedule(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	_, addr := w.asleep()
	w.engine().SetWakeGuard(func(context.Context, string, string) error {
		return &activator.Failure{Reason: "schedule", Visitor: "It sleeps on a schedule.", Err: errors.New("asleep on its schedule")}
	})
	code, h, body := openPage(t, addr)
	for end := time.Now().Add(10 * time.Second); h.Get("X-Kild-Wake") == "waking" && time.Now().Before(end); time.Sleep(20 * time.Millisecond) { // a slow machine gets the page before the answer
		code, h, body = openPage(t, addr)
	}
	if code != 503 || h.Get("X-Kild-Wake") != "failed" || !strings.Contains(body, "It sleeps on a schedule.") || strings.Contains(body, "deploy logs") || w.starts() != 0 {
		t.Fatalf("%d %v, %d starts", code, h, w.starts())
	}
}

// What goes wrong inside Kild is for the owner's logs, not for whoever asked.
func TestWakeHidesInternals(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	_, addr := w.asleep()
	w.engine().SetWakeGuard(func(context.Context, string, string) error {
		return errors.New("dial unix /run/kild/agent.sock: connection refused")
	})
	res, err := (&http.Client{Timeout: 10 * time.Second}).Get("http://" + addr + "/api")
	must(t, err)
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != 503 || strings.Contains(string(b), "agent.sock") || !strings.Contains(string(b), "could not be started") {
		t.Fatalf("%d %s", res.StatusCode, b)
	}
}

// What a wake usually takes is learnt from wakes that found their image, and
// goes with the resource.
func TestUsualWakeTime(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	w.asleep()
	_, err := w.engine().WakeResource(w.ctx, w.env.ID, w.resID)
	must(t, err)
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if r, err := w.st.GetRecord(w.ctx, "deploy.wakes", w.resID); err == nil && strings.Contains(string(r.Data), "took") {
			break
		} else if time.Now().After(end) {
			t.Fatalf("not remembered: %v", err)
		}
	}
	_, err = w.engine().SleepResource(w.ctx, w.env.ID, w.resID)
	must(t, err)
	// The page says it (from a second on: this wake is quicker).
	must(t, w.st.PutRecord(w.ctx, &store.Record{Kind: "deploy.wakes", ID: w.resID, Scope: "environment", ScopeID: w.env.ID, Data: []byte(`{"took":[8100,300,8200]}`)}))
	w.reports(func(list []*containerv1.Workload) {
		for _, x := range list {
			x.State = containerv1.WorkloadState_WORKLOAD_STATE_STARTING
		}
	})
	defer w.reports(nil)
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) { // a page 30 ms after the first request can be too early
		if _, _, body := openPage(t, w.activatorAddr()); strings.Contains(body, "This usually takes about 8s.") {
			break
		} else if time.Now().After(end) {
			t.Fatalf("no usual time on the page: %s", body)
		}
	}
}

// A caller that waited long enough is told so, and the wake goes on.
func TestStillWaking(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	d, _ := w.asleep()
	w.set("deploy.sleep.wake_timeout", 1000)
	w.reports(func(list []*containerv1.Workload) {
		for _, x := range list {
			x.State, x.Health = containerv1.WorkloadState_WORKLOAD_STATE_STARTING, containerv1.Health_HEALTH_UNSPECIFIED
		}
	})
	if _, err := w.engine().WakeNow(w.ctx, w.env.ID, w.resID); !errors.Is(err, deploy.ErrStillWaking) {
		t.Fatalf("after the limit: %v", err)
	}
	w.reports(nil)
	w.waitState(d.ID, domain.DeployActive, 10*time.Second)
}

// A check that only has to pass once leaves the failures to the component; one
// that keeps running has what its form shows when nothing is set.
func TestHealthCheckDefaults(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	for extra, want := range map[string][2]uint32{``: {0, 2000}, `,"livenessChecks":true`: {3, 30_000}, `,"livenessChecks":true,"livenessThreshold":5,"livenessInterval":4`: {5, 4000}} {
		w.setSpec(`{"source":{"image":"x"},"config":{"healthcheckPath":"/health"` + extra + `}}`)
		d := w.waitState(w.deploy("v").ID, domain.DeployActive, 15*time.Second)
		if h := w.workloads(d.ID)[0].Spec.Health; h.Retries != want[0] || h.IntervalMs != want[1] {
			t.Errorf("%q: %d failures, every %d ms; want %v", extra, h.Retries, h.IntervalMs, want)
		}
	}
}

// A crashed service still needs its image, until the service is deleted.
func TestCrashedImageIsNeeded(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	d, _ := w.asleep()
	w.reports(func(list []*containerv1.Workload) {
		for _, x := range list {
			x.State, x.ExitCode = containerv1.WorkloadState_WORKLOAD_STATE_EXITED, 1
		}
	})
	if _, err := w.engine().WakeNow(w.ctx, w.env.ID, w.resID); err == nil {
		t.Fatal("it exited and counts as awake")
	}
	w.waitState(d.ID, domain.DeployCrashed, 5*time.Second)
	if needs, err := w.engine().NeededImages(w.ctx); err != nil || len(needs) != 1 {
		t.Fatalf("crashed: %+v %v", needs, err)
	}
	head, err := w.st.GetRevision(w.ctx, w.env.ID, 0)
	must(t, err)
	must(t, w.st.Tx(w.ctx, func(tx store.Tx) error {
		_, err := tx.AppendRevision(w.ctx, w.env.ID, head.Number, domain.NewDocument(), "delete")
		return err
	}))
	if needs, err := w.engine().NeededImages(w.ctx); err != nil || len(needs) != 0 {
		t.Fatalf("deleted: %+v %v", needs, err)
	}
}

// Every machine is taken: the wake ends with that reason, and the machine it
// slept on keeps its image.
func TestWakeWithoutAMachine(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	c.service(map[string]any{"sleepWhenIdle": true}, false)
	c.boot(nil)
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	slept := c.of(c.on(d.ID)).id
	_, err := c.engine().SleepResource(c.ctx, c.env.ID, c.resID)
	must(t, err)
	c.world.set("deploy.sleep.machine_wait", 1000)
	for _, name := range []string{"server", "fra"} {
		c.change(name, func(m *machine) { m.out = "it is full" })
	}
	_, err = c.engine().WakeNow(c.ctx, c.env.ID, c.resID)
	var f *activator.Failure
	if !errors.As(err, &f) || f.Reason != "machine" || !strings.Contains(err.Error(), "within 1s") {
		t.Fatalf("no machine: %v", err)
	}
	needs, err := c.engine().NeededImages(c.ctx)
	must(t, err)
	if len(needs) != 1 || !needs[0].On(slept) || len(needs[0].Nodes) != 1 {
		t.Fatalf("where its image is: %+v, it slept on %s", needs, slept)
	}
}

// TestSleepFails: a service that does not stop is not shown as asleep. It runs on, takes requests, and
// is asked again: by hand at once, and for being idle once it was that for its whole time again. The
// replica that did stop has not crashed, and one whose asker leaves in the middle sleeps all the same.
func TestSleepFails(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set("deploy.sleep.check_interval", 600_000)
	w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":2,"sleepWhenIdle":true,"sleepAfter":1,"domains":[{"host":"` + host + `","port":8080}]}}`)
	w.bootWith(supervised{w.spy, w.inst["c"]}, nil)
	d := w.up("v1")
	tries := atomic.Int64{}
	w.spy.mu.Lock()
	w.spy.noStop = func(id string) error {
		if tries.Add(1); strings.HasSuffix(id, "-1") {
			return errors.New("the backend does not answer")
		}
		return nil
	}
	w.spy.mu.Unlock()
	runs := func(how string) {
		t.Helper()
		if d := w.state(); d.State != domain.DeployActive || !strings.Contains(d.Message, "did not stop it: the backend does not answer") {
			t.Fatalf("%s: %s %q", how, d.State, d.Message)
		}
		w.eventually("both replicas run, and the router sends to them", func() bool {
			ws, es := w.workloads(d.ID), w.spy.endpoints()
			return len(ws) == 2 && !slices.ContainsFunc(ws, func(x *containerv1.Workload) bool { return x.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING }) &&
				len(es) == 2 && !slices.ContainsFunc(es, func(x *ingressv1.Endpoint) bool { return x.State == ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR })
		})
	}
	if _, err := w.engine().SleepResource(w.ctx, w.env.ID, w.resID); err == nil {
		t.Fatal("Sleep now says that it worked")
	}
	runs("by hand")

	must(t, w.engine().CheckIdle(w.ctx)) // first sight
	time.Sleep(1100 * time.Millisecond)
	tries.Store(0)
	must(t, w.engine().CheckIdle(w.ctx))
	if tries.Load() == 0 {
		t.Fatal("it was idle, and nobody put it to sleep")
	}
	tries.Store(0)
	must(t, w.engine().CheckIdle(w.ctx))
	if tries.Load() != 0 {
		t.Error("it is asked again at every look")
	}
	runs("idle")

	// One replica stopped, the other one did not, and the first cannot be cleaned up or nobody can be asked about it.
	// Active, the first would count as crashed.
	for _, no := range []*error{&w.spy.noClean, &w.spy.noList} {
		w.spy.mu.Lock()
		refuse := w.spy.noStop
		w.spy.noStop = func(id string) error {
			err := refuse(id)
			if err != nil {
				w.spy.mu.Lock()
				defer w.spy.mu.Unlock()
				*no = errors.New("the backend is away")
			}
			return err
		}
		w.spy.mu.Unlock()
		_, _ = w.engine().SleepResource(w.ctx, w.env.ID, w.resID)
		w.spy.mu.Lock()
		*no, w.spy.noStop = nil, refuse
		w.spy.mu.Unlock()
		if d := w.state(); d.State != domain.DeploySleeping || len(w.workloads(d.ID)) != 2 {
			t.Fatalf("half of it: %s %q", d.State, d.Message)
		}
		if d, err := w.engine().WakeResource(w.ctx, w.env.ID, w.resID); err != nil || d.State != domain.DeployActive {
			t.Fatalf("half of it wakes up: %+v %v", d, err)
		}
	}

	ctx, cancel := context.WithCancel(w.ctx)
	w.spy.mu.Lock()
	w.spy.noStop = func(string) error { cancel(); return nil }
	w.spy.mu.Unlock()
	_, _ = w.engine().SleepResource(ctx, w.env.ID, w.resID)
	if d := w.state(); ctx.Err() == nil || d.State != domain.DeploySleeping || !strings.Contains(d.Message, "by hand") || len(w.workloads(d.ID)) != 0 {
		t.Errorf("whoever asked left in the middle: %s %q, %d replicas", d.State, d.Message, len(w.workloads(d.ID)))
	}
}
