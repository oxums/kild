package jobs_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

var ctx = context.Background()

// fast settings so the tests run in milliseconds.
var fast = map[string]any{
	"jobs.poll.interval":    20,
	"jobs.lease.duration":   300,
	"jobs.lease.heartbeat":  50,
	"jobs.retry.base":       10,
	"jobs.retry.jitter":     0,
	"jobs.shutdown.timeout": 100,
}

func setup(t *testing.T) (store.Store, *config.Resolver) {
	t.Helper()
	cfg := config.NewResolver(nil, fast)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "kild.db"), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, cfg
}

func waitState(t *testing.T, st store.Store, id string, want domain.JobState) *domain.Job {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		j, err := st.GetJob(ctx, id)
		if err == nil && j.State == want {
			return j
		}
		time.Sleep(10 * time.Millisecond)
	}
	j, _ := st.GetJob(ctx, id)
	t.Fatalf("job never reached %s: %+v", want, j)
	return nil
}

func TestRunsRetriesAndFails(t *testing.T) {
	st, cfg := setup(t)
	r := jobs.New(st, cfg)
	var flaky, bad atomic.Int32
	r.Handle("flaky", func(ctx context.Context, j *domain.Job) error {
		if flaky.Add(1) < 3 {
			return errors.New("not yet")
		}
		return nil
	})
	r.Handle("bad", func(ctx context.Context, j *domain.Job) error {
		bad.Add(1)
		return jobs.Permanent(errors.New("nope"))
	})
	r.Handle("panics", func(ctx context.Context, j *domain.Job) error { panic("boom") })
	r.Start(ctx)
	defer func() { _ = r.Stop(ctx) }()

	var f, b, p *domain.Job
	err := st.Tx(ctx, func(tx store.Tx) error {
		var err error
		if f, err = jobs.Enqueue(ctx, tx, cfg, "flaky", map[string]string{"x": "y"}); err != nil {
			return err
		}
		if b, err = jobs.Enqueue(ctx, tx, cfg, "bad", nil); err != nil {
			return err
		}
		p, err = jobs.Enqueue(ctx, tx, cfg, "panics", nil, jobs.MaxAttempts(2))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitState(t, st, f.ID, domain.JobSucceeded); got.Attempt != 3 {
		t.Fatalf("flaky took %d attempts", got.Attempt)
	}
	if got := waitState(t, st, b.ID, domain.JobFailed); got.Attempt != 1 || bad.Load() != 1 {
		t.Fatalf("permanent failure retried: %+v", got)
	}
	if got := waitState(t, st, p.ID, domain.JobFailed); got.Attempt != 2 || got.LastError == "" {
		t.Fatalf("panicking job: %+v", got)
	}
}

// A job that only waits takes no place from the others, and one that works does.
func TestAside(t *testing.T) {
	st, _ := setup(t)
	set := map[string]any{"jobs.workers": 1}
	for k, v := range fast {
		set[k] = v
	}
	r := jobs.New(st, config.NewResolver(nil, set))
	waits, end := make(chan struct{}), make(chan struct{})
	var works atomic.Bool
	r.Handle("waits", func(ctx context.Context, _ *domain.Job) error {
		err := jobs.Aside(ctx, func() error { close(waits); <-end; return nil })
		works.Store(true)
		time.Sleep(200 * time.Millisecond)
		works.Store(false)
		return err
	})
	r.Handle("short", func(context.Context, *domain.Job) error {
		if works.Load() {
			t.Error("two jobs work at the same time, and one may")
		}
		return nil
	})
	r.Start(ctx)
	defer func() { _ = r.Stop(ctx) }()
	add := func(kind string) string {
		t.Helper()
		j, err := jobs.Enqueue(ctx, st, nil, kind, nil)
		if err != nil {
			t.Fatal(err)
		}
		return j.ID
	}
	first := add("waits")
	<-waits
	waitState(t, st, add("short"), domain.JobSucceeded)
	close(end)
	for !works.Load() {
		time.Sleep(time.Millisecond)
	}
	second := add("short")
	waitState(t, st, first, domain.JobSucceeded)
	waitState(t, st, second, domain.JobSucceeded)
	if err := jobs.Aside(ctx, func() error { return errors.New("x") }); err == nil {
		t.Error("outside a job the error is lost")
	}
}

// A server whose heartbeats come too late does not start its own running job a second time.
func TestLateHeartbeatRunsOnce(t *testing.T) {
	st, _ := setup(t)
	cfg := config.NewResolver(nil, map[string]any{"jobs.poll.interval": 10, "jobs.lease.duration": 100, "jobs.lease.heartbeat": 3_600_000, "jobs.retry.base": 0, "jobs.retry.jitter": 0})
	r := jobs.New(st, cfg)
	var now, most, runs atomic.Int32
	r.Handle("slow", func(context.Context, *domain.Job) error {
		if n := now.Add(1); n > most.Load() {
			most.Store(n)
		}
		defer now.Add(-1)
		time.Sleep(500 * time.Millisecond)
		if runs.Add(1) == 1 {
			return errors.New("again") // the next attempt is claimed as usual
		}
		return nil
	})
	r.Start(ctx)
	defer func() { _ = r.Stop(ctx) }()
	j, err := jobs.Enqueue(ctx, st, cfg, "slow", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, st, j.ID, domain.JobSucceeded)
	if most.Load() != 1 || runs.Load() != 2 {
		t.Fatalf("%d ran at once and %d in all, want 1 and 2", most.Load(), runs.Load())
	}
}

func TestScheduledJobWaits(t *testing.T) {
	st, cfg := setup(t)
	r := jobs.New(st, cfg)
	ran := make(chan time.Time, 1)
	r.Handle("later", func(ctx context.Context, j *domain.Job) error { ran <- time.Now(); return nil })
	r.Start(ctx)
	defer func() { _ = r.Stop(ctx) }()
	start := time.Now()
	if _, err := jobs.Enqueue(ctx, st, cfg, "later", nil, jobs.After(200*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	select {
	case at := <-ran:
		if at.Sub(start) < 190*time.Millisecond {
			t.Fatalf("ran early after %v", at.Sub(start))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("never ran")
	}
}

// A runner that died mid-job leaves a lease; once it expires a live runner
// takes the job over and finishes it.
func TestCrashRecovery(t *testing.T) {
	st, cfg := setup(t)
	j, err := jobs.Enqueue(ctx, st, cfg, "work", nil)
	if err != nil {
		t.Fatal(err)
	}
	// The "crashed" runner claims and never reports back.
	if c, _ := st.ClaimJobs(ctx, "crashed-runner", nil, 1, time.Now(), 300*time.Millisecond); len(c) != 1 {
		t.Fatal("setup claim failed")
	}
	r := jobs.New(st, cfg)
	var owner atomic.Value
	r.Handle("work", func(ctx context.Context, j *domain.Job) error { owner.Store(j.LeaseOwner); return nil })
	start := time.Now()
	r.Start(ctx)
	defer func() { _ = r.Stop(ctx) }()
	got := waitState(t, st, j.ID, domain.JobSucceeded)
	if time.Since(start) < 200*time.Millisecond {
		t.Fatal("took over before the lease expired")
	}
	if got.Attempt != 2 || owner.Load() != r.Owner() {
		t.Fatalf("recovered job: %+v owner %v", got, owner.Load())
	}
}

// A long job keeps its lease alive with heartbeats and sees a cancel request.
func TestHeartbeatAndCancel(t *testing.T) {
	st, cfg := setup(t)
	r := jobs.New(st, cfg)
	started := make(chan struct{})
	r.Handle("long", func(ctx context.Context, j *domain.Job) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	r.Start(ctx)
	defer func() { _ = r.Stop(ctx) }()
	j, _ := jobs.Enqueue(ctx, st, cfg, "long", nil)
	<-started
	time.Sleep(500 * time.Millisecond) // longer than the 300 ms lease: only heartbeats keep it
	if c, _ := st.ClaimJobs(ctx, "thief", nil, 1, time.Now(), time.Second); len(c) != 0 {
		t.Fatal("lease expired while the job was running")
	}
	if _, err := st.CancelJob(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if got := waitState(t, st, j.ID, domain.JobCancelled); got.Attempt != 1 {
		t.Fatalf("cancel: %+v", got)
	}
}

// Stop waits for the grace period, then cancels running jobs and puts them back.
func TestGracefulShutdownRequeues(t *testing.T) {
	st, cfg := setup(t)
	r := jobs.New(st, cfg)
	started := make(chan struct{})
	r.Handle("stubborn", func(ctx context.Context, j *domain.Job) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	r.Start(ctx)
	j, _ := jobs.Enqueue(ctx, st, cfg, "stubborn", nil)
	<-started
	t0 := time.Now()
	if err := r.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(t0); d < 90*time.Millisecond || d > 3*time.Second {
		t.Fatalf("stop took %v", d)
	}
	got, _ := st.GetJob(ctx, j.ID)
	if got.State != domain.JobPending || got.LastError == "" {
		t.Fatalf("after shutdown: %+v", got)
	}
}

func TestBackoffGrowsAndCaps(t *testing.T) {
	cfg := config.NewResolver(nil, map[string]any{"jobs.retry.jitter": 0, "jobs.retry.base": 1000, "jobs.retry.max": 5000})
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	for i, w := range want {
		if got := jobs.Backoff(cfg, i+1); got != w {
			t.Fatalf("attempt %d: %v, want %v", i+1, got, w)
		}
	}
}
