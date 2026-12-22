package functions

// Long batches and full runners (W2 of f/wasm, D355). What is pinned:
//
//	a batch that runs for many visibility times ........ TestLongBatchVisibility
//	the runner, or Kild, is gone in the middle ......... TestBatchRunnerCrash
//	a full runner: a schedule, a batch, an HTTP call ... TestPoolFullSchedule, TestPoolFullBatch, TestPoolFullHTTP
//	a trusted .cwasm, one that is not, a typo .......... TestTrustedPrecompiled
//	fuel on a runner that does not count it ............ TestFuelNeedsARunnerThatCounts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/queue"
	"github.com/lu2000luk/kild/core/store"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

type called struct {
	at       time.Time
	body     string
	attempts []int
	ids      []string
	timeout  time.Duration
}

// calls answers with how, one after the other (the last one again), and
// records what came.
type calls struct {
	mu  sync.Mutex
	all []called
	how []func(context.Context) (*functionv1.InvokeResponse, error)
}

func (c *calls) invoke(ctx context.Context, req *functionv1.InvokeRequest) (*functionv1.InvokeResponse, error) {
	var in struct {
		Messages []struct {
			ID       string
			Attempts int
		}
	}
	_ = json.Unmarshal(req.Request.Body, &in)
	x := called{at: time.Now(), body: string(req.Request.Body), timeout: time.Duration(req.TimeoutMs) * time.Millisecond}
	for _, m := range in.Messages {
		x.ids, x.attempts = append(x.ids, m.ID), append(x.attempts, m.Attempts)
	}
	c.mu.Lock()
	c.all = append(c.all, x)
	how := c.how[min(len(c.all), len(c.how))-1]
	c.mu.Unlock()
	return how(ctx)
}

func (c *calls) seen() []called {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]called(nil), c.all...)
}

func after(d time.Duration, res *functionv1.InvokeResponse) func(context.Context) (*functionv1.InvokeResponse, error) {
	return func(ctx context.Context) (*functionv1.InvokeResponse, error) {
		select {
		case <-time.After(d):
			return res, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func full(context.Context) (*functionv1.InvokeResponse, error) {
	return &functionv1.InvokeResponse{Status: 503, Error: "all slots of the runner are taken (poolSlots)", RetryAfterMs: 1000}, nil
}

var done = &functionv1.InvokeResponse{Status: 200, Body: []byte(`{"retry":[]}`)}

// serve deploys the function with sp and answers its calls with how.
func (w *world) serve(sp *Spec, how ...func(context.Context) (*functionv1.InvokeResponse, error)) *calls {
	w.Helper()
	r := function(sp)
	raw, _ := json.Marshal(deploy.Snapshot{Resource: r, ProjectID: w.proj.ID})
	if err := w.st.CreateDeployment(w.ctx, &domain.Deployment{EnvironmentID: w.env.ID, ResourceID: fnID, Revision: 1, State: domain.DeployActive, Snapshot: raw}); err != nil {
		w.Fatal(err)
	}
	c := &calls{how: how}
	w.r.invoke = c.invoke
	return c
}

// consumer runs the function's queue trigger until stop.
func (w *world) consumer(vis time.Duration, bodies ...string) (q string, stop func()) {
	w.Helper()
	mustSet(w.T, w.cfg, queue.SetPoll.Key, 20)
	mustSet(w.T, w.cfg, queue.SetRetryBase.Key, 100)
	w.s.Queue = &queue.Table{Store: w.st, Config: w.cfg}
	q = queue.Scoped(w.env.ID, "mail")
	if _, err := w.s.Queue.Send(w.ctx, q, bodies, 3, 0); err != nil {
		w.Fatal(err)
	}
	ctx, cancel := context.WithCancel(w.ctx)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		w.s.consume(ctx, consumerSpec{Env: w.env.ID, Res: fnID, Project: w.proj.ID, Consumer: Consumer{Queue: "mail", BatchSize: 2, VisibilityTimeout: int(vis.Milliseconds())}})
	}()
	stop = func() { cancel(); <-ended }
	w.Cleanup(stop)
	return q, stop
}

func (w *world) eventually(what string, ok func() bool) {
	w.Helper()
	for end := time.Now().Add(15 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			w.Fatalf("never happened: %s", what)
		}
	}
}

func (w *world) left(q string) int {
	l, err := w.st.ListQueueMessages(w.ctx, q, "", store.Page{Limit: 10})
	if err != nil {
		w.Fatal(err)
	}
	return len(l.Items)
}

// Scaled down: a batch that takes six times its messages' visibility, as 20
// minutes are to a timeout of three and a bit.
func TestLongBatchVisibility(t *testing.T) {
	w := newWorld(t)
	const vis = 300 * time.Millisecond
	c := w.serve(&Spec{Limits: Limits{TimeoutMs: 60_000}}, after(6*vis, done), after(0, done))
	q, stop := w.consumer(vis, `{"n":1}`, `{"n":2}`)
	w.eventually("the batch is called", func() bool { return len(c.seen()) == 1 })
	// Another server asks for messages all the time.
	other := &queue.Table{Store: w.st, Config: w.cfg}
	for end := time.Now().Add(5 * vis); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if got, err := other.Receive(w.ctx, q, 10, time.Minute); err != nil || len(got) > 0 {
			t.Fatalf("delivered while the function works on it: %v, %v", got, err)
		}
	}
	w.eventually("both are done", func() bool { return w.left(q) == 0 })
	stop()
	all := c.seen()
	if len(all) != 1 || len(all[0].ids) != 2 {
		t.Fatalf("calls %+v, want one with both messages", all)
	}
	if all[0].timeout != time.Minute {
		t.Errorf("the batch may run %s, want the function's own minute", all[0].timeout)
	}
}

func TestBatchRunnerCrash(t *testing.T) {
	w := newWorld(t)
	const vis = 400 * time.Millisecond
	died := func(ctx context.Context) (*functionv1.InvokeResponse, error) {
		_, _ = after(2*vis, nil)(ctx) // long enough that the batch was kept hidden
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("the runner process stopped while the function ran"))
	}
	c := w.serve(&Spec{}, died, after(0, done))
	q, stop := w.consumer(vis, `{"n":1}`)
	w.eventually("the message is done", func() bool { return w.left(q) == 0 })
	stop()
	all := c.seen()
	if len(all) != 2 || all[0].ids[0] != all[1].ids[0] || all[0].attempts[0] != 1 || all[1].attempts[0] != 2 {
		t.Fatalf("calls %+v, want the same message a second time", all)
	}
	if gap := all[1].at.Sub(all[0].at); gap > 2*vis+vis+2*time.Second {
		t.Errorf("it came back after %s", gap)
	}

	// Kild itself is gone in the middle: nobody gives the messages back, and
	// nobody hides them for longer than one visibility time.
	if _, err := w.s.Queue.Send(w.ctx, q, []string{`{"n":2}`}, 3, 0); err != nil {
		t.Fatal(err)
	}
	msgs, err := w.s.Queue.Receive(w.ctx, q, 10, vis)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("%v, %v", msgs, err)
	}
	ctx, gone := context.WithTimeout(w.ctx, 2*vis)
	defer gone()
	w.s.keepHidden(ctx, func() { t.Error("it took its own messages for somebody else's") }, q, msgs, vis)
	if again, _ := w.s.Queue.Receive(w.ctx, q, 10, vis); len(again) != 0 {
		t.Fatal("it came back at once: it was not kept hidden to the end")
	}
	left := time.Now()
	w.eventually("the message comes back", func() bool {
		again, err := w.s.Queue.Receive(w.ctx, q, 10, vis)
		return err == nil && len(again) == 1 && again[0].Attempts == 2
	})
	if took := time.Since(left); took > 2*vis+time.Second {
		t.Errorf("it came back after %s", took)
	}

	// When somebody else has them, the first run is stopped.
	stopped := false
	ctx, end := context.WithTimeout(w.ctx, 5*vis)
	defer end()
	w.s.keepHidden(ctx, func() { stopped = true }, q, msgs, vis)
	if !stopped {
		t.Error("a run whose messages were delivered again goes on")
	}
}

func TestPoolFullSchedule(t *testing.T) {
	w := newWorld(t)
	c := w.serve(&Spec{Schedules: []Schedule{{Cron: "0 0 1 1 *"}}}, full, full, after(0, &functionv1.InvokeResponse{Status: 204}))
	due := time.Now().Truncate(time.Second)
	args := schedArgs{Env: w.env.ID, Res: fnID, Project: w.proj.ID, Cron: "0 0 1 1 *", At: due}
	waiting := func() []schedArgs {
		l, err := w.st.ListJobs(w.ctx, store.JobFilter{}, store.Page{Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		var out []schedArgs
		for _, j := range l.Items {
			var a schedArgs
			_ = json.Unmarshal(j.Args, &a)
			if a.Busy > 0 {
				if !j.RunAt.After(time.Now()) {
					t.Errorf("it comes again at once: %v", j.RunAt)
				}
				out = append(out, a)
			}
		}
		return out
	}
	fire := func(a schedArgs) {
		raw, _ := json.Marshal(a)
		if err := w.s.scheduleJob(w.ctx, &domain.Job{ID: domain.NewID("job"), Args: raw}); err != nil {
			t.Fatalf("a full runner is no failed attempt: %v", err)
		}
	}
	fire(args)
	fire(args) // the job itself ran twice (at least once is what jobs promise)
	if len(c.seen()) != 2 {
		t.Fatalf("%d calls", len(c.seen()))
	}
	next := waiting()
	if len(next) != 1 || next[0].Busy != 1 || !next[0].At.Equal(due) {
		t.Fatalf("waiting %+v, want the same firing once", next)
	}
	fire(next[0])
	if all := c.seen(); len(all) != 3 || !strings.Contains(all[2].body, `"scheduledTime":`+jsonNumber(due.UnixMilli())) {
		t.Fatalf("calls %+v, want the firing's own time", all)
	}
	if got := waiting(); len(got) != 1 {
		t.Errorf("after it ran %+v waits as well", got)
	}
	// The schedule's own rule ends it: too late is missed.
	next[0].At = time.Now().Add(-SetMissedGrace.Get(w.cfg, config.Instance) - time.Minute)
	fire(next[0])
	if len(c.seen()) != 3 {
		t.Error("a missed firing ran")
	}
}

func jsonNumber(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestPoolFullBatch(t *testing.T) {
	w := newWorld(t)
	c := w.serve(&Spec{}, full, full, after(0, done))
	q, stop := w.consumer(500*time.Millisecond, `1`, `2`, `3`)
	w.eventually("the batch is refused once", func() bool { return len(c.seen()) == 1 })
	// It waits for longer than a visibility time, and nobody else may get it.
	other := &queue.Table{Store: w.st, Config: w.cfg}
	third, err := other.Receive(w.ctx, q, 10, time.Minute)
	if err != nil || len(third) != 1 || third[0].Body != "3" {
		t.Fatalf("free for others: %+v, %v, want the message that was not fetched", third, err)
	}
	for len(c.seen()) < 3 {
		if got, err := other.Receive(w.ctx, q, 10, time.Minute); err != nil || len(got) > 0 {
			t.Fatalf("delivered while it waits for a place: %+v, %v", got, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	w.eventually("both are done", func() bool { return w.left(q) == 1 })
	stop()
	all := c.seen()
	if len(all) != 3 {
		t.Fatalf("%d calls, want the batch three times", len(all))
	}
	for i, x := range all {
		if strings.Join(x.ids, " ") != strings.Join(all[0].ids, " ") || x.attempts[0] != 1 {
			t.Errorf("call %d has %v with attempts %v: another batch was fetched, or an attempt was spent", i, x.ids, x.attempts)
		}
	}
	if gap := all[1].at.Sub(all[0].at); gap < 900*time.Millisecond {
		t.Errorf("it came again after %s, the runner said 1 s", gap)
	}
}

func TestPoolFullHTTP(t *testing.T) {
	w := newWorld(t)
	w.serve(&Spec{}, full)
	res, err := w.s.Invoke(w.ctx, w.env.ID, fnID, Request{Trigger: TriggerHTTP, Method: http.MethodGet, Path: "/"})
	if err != nil || res.RetryAfter != time.Second || res.Header.Get("Retry-After") != "1" {
		t.Errorf("%+v, %v", res, err)
	}
}

func TestTrustedPrecompiled(t *testing.T) {
	w := newWorld(t)
	native := append([]byte("\x7fELF\x02\x01\x01"), "a component somebody compiled"...)
	sum := sha256.Sum256(native)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	upload := func(b []byte) (*Artifact, error) {
		return w.s.Upload(w.ctx, w.r.caps, fnID, bytes.NewReader(b), "app.cwasm")
	}
	if _, err := upload(native); !errors.Is(err, store.ErrInvalid) || !strings.Contains(err.Error(), "outside the sandbox") || !strings.Contains(err.Error(), SetPrecompiled.Key) {
		t.Errorf("with nothing trusted: %v", err)
	}
	for _, bad := range []string{"true", "sha256:12", strings.TrimPrefix(digest, "sha256:"), strings.ToUpper(digest), digest + "00"} {
		if err := w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, SetPrecompiled.Key, bad, "test"); err == nil {
			t.Errorf("%q is taken for a digest", bad)
		}
	}
	mustSet(t, w.cfg, SetPrecompiled.Key, "sha256:"+strings.Repeat("0", 64)+",\n "+digest)
	if _, err := upload(append(native, '!')); err == nil || !strings.Contains(err.Error(), "no admin trusts") {
		t.Errorf("another .cwasm: %v", err)
	}
	a, err := upload(native)
	if err != nil {
		t.Fatal(err)
	}
	w.put(w.deployment(function(&Spec{Artifact: a}), domain.DeployDeploying))
	if m := w.r.has(fnID); !m.GetArtifact().GetNative() {
		t.Errorf("the runner is not told that %s is trusted: %v", digest, m.GetArtifact())
	}
	// Taken off the list, it stops at once, also with nothing deployed...
	d := w.deployment(function(&Spec{Artifact: a}), domain.DeployActive)
	w.put(d)
	if err := w.s.Reconcile(w.ctx); err != nil || !w.r.has(fnID).GetArtifact().GetNative() {
		t.Fatalf("a trusted one stopped: %v", err)
	}
	mustSet(t, w.cfg, SetPrecompiled.Key, "")
	*w.r.order = nil
	if err := w.s.Reconcile(w.ctx); err != nil || !slices.Contains(*w.r.order, "remove "+fnID) {
		t.Errorf("it still runs: %v, %v", *w.r.order, err)
	}
	// ... and the next deployment says so to the runner, which refuses.
	w.put(w.deployment(function(&Spec{Artifact: a}), domain.DeployDeploying))
	if m := w.r.has(fnID); m.GetArtifact().GetNative() {
		t.Error("it is still called trusted")
	}
}

func TestFuelNeedsARunnerThatCounts(t *testing.T) {
	sp := &Spec{Artifact: &Artifact{}, Limits: Limits{Fuel: 5}}
	caps := &functionv1.Capabilities{Artifacts: true}
	if err := checkRunner(caps, sp); err == nil || !strings.Contains(err.Error(), "limits.fuel") {
		t.Errorf("%v", err)
	}
	caps.Fuel = true
	if err := checkRunner(caps, sp); err != nil {
		t.Error(err)
	}
	if err := (&Spec{Limits: Limits{Fuel: -1}}).Check(1 << 20); err == nil {
		t.Error("negative fuel is taken")
	}
}
