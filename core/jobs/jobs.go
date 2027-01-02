// Package jobs is Kild's durable job runner, on the job table in the system
// database (no external queue). Jobs are enqueued inside the transaction that
// creates them, so a job exists if and only if its change committed.
//
// A Runner leases jobs with an owner and a deadline and renews the lease with
// heartbeats while the handler runs. If the process dies, the lease expires
// and any runner claims the job again (the attempt counts). Failures retry
// with exponential backoff and jitter until MaxAttempts; Permanent errors and
// panics that exhaust attempts fail the job. Cancellation of a running job is
// seen at the next heartbeat and cancels the handler's context.
//
//	r := jobs.New(st, cfg)
//	r.Handle("webhook.deliver", func(ctx context.Context, j *domain.Job) error { … })
//	r.Start(ctx)
//	defer r.Stop(context.Background())
//
//	st.Tx(ctx, func(tx store.Tx) error {
//		… change something …
//		_, err := jobs.Enqueue(ctx, tx, "webhook.deliver", args, jobs.UniqueKey("hook:"+id))
//		return err
//	})
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"os"
	"runtime/debug"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

var (
	setWorkers = config.NewInt("jobs.workers", 8,
		config.Desc("Job workers", "Jobs this server runs at the same time."),
		config.Range(1, 1024), config.NeedsRestart())
	setPoll = config.NewDuration("jobs.poll.interval", time.Second,
		config.Desc("Job poll interval", "Longest the runner sleeps between looks at the job table. New jobs from this server wake it at once."),
		config.Range(10, 3_600_000), config.UnitOf("ms"), config.IsAdvanced())
	setLease = config.NewDuration("jobs.lease.duration", time.Minute,
		config.Desc("Job lease", "How long a claimed job stays reserved without a heartbeat. After a crash, jobs restart after at most this long."),
		config.Range(100, 24*3_600_000), config.UnitOf("ms"), config.IsAdvanced())
	setHeartbeat = config.NewDuration("jobs.lease.heartbeat", 20*time.Second,
		config.Desc("Job heartbeat", "How often a running job renews its lease and checks for cancellation. Keep it well under the lease."),
		config.Range(10, 3_600_000), config.UnitOf("ms"), config.IsAdvanced())
	setMaxAttempts = config.NewInt("jobs.retry.max_attempts", 25,
		config.Desc("Job attempts", "Default attempts before a job fails for good. With the default backoff, 25 attempts span about a day."),
		config.Range(1, 1000))
	setRetryBase = config.NewDuration("jobs.retry.base", time.Second,
		config.Desc("Retry base delay", "Delay before the first retry; it doubles with each attempt."),
		config.Range(0, 3_600_000), config.UnitOf("ms"), config.IsAdvanced())
	setRetryMax = config.NewDuration("jobs.retry.max", time.Hour,
		config.Desc("Retry delay cap", "The longest wait between two attempts."),
		config.Range(0, 7*24*3_600_000), config.UnitOf("ms"), config.IsAdvanced())
	setRetryJitter = config.NewFloat("jobs.retry.jitter", 0.2,
		config.Desc("Retry jitter", "Random spread applied to each retry delay (0.2 = ±20%) so failed jobs do not retry in lockstep."),
		config.Range(0, 1), config.StepOf(0.05), config.IsAdvanced())
	setShutdown = config.NewDuration("jobs.shutdown.timeout", 30*time.Second,
		config.Desc("Job shutdown grace", "How long a stopping server waits for running jobs before cancelling them. Cancelled jobs run again later."),
		config.Range(0, 3_600_000), config.UnitOf("ms"), config.IsAdvanced())
	setRetention = config.NewDuration("jobs.retention.finished", 7*24*time.Hour,
		config.Desc("Finished job retention", "How long succeeded, failed and cancelled jobs are kept for the jobs page."),
		config.Range(60_000, 3650*24*3_600_000), config.UnitOf("ms"))
	setPruneEvery = config.NewDuration("jobs.prune.interval", time.Hour,
		config.Desc("Job prune interval", "How often finished jobs past retention are deleted."),
		config.Range(10_000, 7*24*3_600_000), config.UnitOf("ms"), config.IsAdvanced())
)

// Handler runs one attempt of a job. Return nil on success, an error to
// retry, or Permanent(err) to fail without retrying. ctx is cancelled when
// the job is cancelled, its lease is lost, or the server stops.
type Handler func(ctx context.Context, job *domain.Job) error

type permanent struct{ error }

func (p permanent) Unwrap() error { return p.error }

// Permanent marks err as not worth retrying.
func Permanent(err error) error { return permanent{err} }

var (
	errCancelled = errors.New("job cancelled")
	errLeaseLost = errors.New("job lease lost")
	errShutdown  = errors.New("interrupted by shutdown")
)

// ---- enqueueing ----

// Option adjusts a job before it is enqueued.
type Option func(*domain.Job)

func At(t time.Time) Option        { return func(j *domain.Job) { j.RunAt = t } }
func After(d time.Duration) Option { return func(j *domain.Job) { j.RunAt = time.Now().Add(d) } }
func UniqueKey(k string) Option    { return func(j *domain.Job) { j.UniqueKey = k } }
func Priority(p int) Option        { return func(j *domain.Job) { j.Priority = p } }
func MaxAttempts(n int) Option     { return func(j *domain.Job) { j.MaxAttempts = n } }

// Enqueue adds a job through ops: pass a store.Tx to commit it with a change,
// or the Store to enqueue on its own. args is marshalled to JSON. cfg may be
// nil (defaults). With a UniqueKey already held by an unfinished job, the
// existing job is returned.
func Enqueue(ctx context.Context, ops store.Ops, cfg *config.Resolver, kind string, args any, opts ...Option) (*domain.Job, error) {
	if cfg == nil {
		cfg = config.NewResolver(nil, nil)
	}
	j := &domain.Job{Kind: kind, MaxAttempts: setMaxAttempts.Get(cfg, config.Instance)}
	if args != nil {
		raw, err := json.Marshal(args)
		if err != nil {
			return nil, fmt.Errorf("jobs: args for %s: %w", kind, err)
		}
		j.Args = raw
	}
	for _, o := range opts {
		o(j)
	}
	out, _, err := ops.EnqueueJob(ctx, j)
	return out, err
}

// Backoff is the delay before retrying after attempt (1-based) failed.
func Backoff(cfg *config.Resolver, attempt int) time.Duration {
	base := float64(setRetryBase.Get(cfg, config.Instance))
	ceiling := float64(setRetryMax.Get(cfg, config.Instance))
	d := math.Min(base*math.Pow(2, float64(max(attempt-1, 0))), ceiling)
	jitter := setRetryJitter.Get(cfg, config.Instance)
	d *= 1 + jitter*(rand.Float64()*2-1)
	return time.Duration(d)
}

// ---- runner ----

// Runner claims and runs jobs for its registered kinds.
type Runner struct {
	st    store.Store
	cfg   *config.Resolver
	owner string
	log   *slog.Logger

	mu       sync.Mutex
	handlers map[string]Handler
	kinds    []string
	started  bool
	active   map[string]bool // jobs whose handler runs here

	wake    chan struct{}
	stop    chan struct{} // closed by Stop: claim no more
	hard    context.CancelFunc
	running sync.WaitGroup
	loop    sync.WaitGroup
	workers int
	busy    atomic.Int32
}

// New makes a runner. cfg may be nil (defaults).
func New(st store.Store, cfg *config.Resolver) *Runner {
	if cfg == nil {
		cfg = config.NewResolver(nil, nil)
	}
	host, _ := os.Hostname()
	r := &Runner{
		st: st, cfg: cfg, log: slog.Default().With("component", "jobs"),
		owner:    host + "/" + domain.NewID("run"),
		handlers: map[string]Handler{},
		active:   map[string]bool{},
		wake:     make(chan struct{}, 1),
		stop:     make(chan struct{}),
	}
	st.AfterCommit(func(c store.Commit) {
		if c.JobsChanged {
			r.poke()
		}
	})
	return r
}

// Owner is the lease owner name this runner uses.
func (r *Runner) Owner() string { return r.owner }

// Handle registers the handler for kind. Call before Start.
func (r *Runner) Handle(kind string, h Handler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started {
		panic("jobs: Handle after Start")
	}
	if _, dup := r.handlers[kind]; dup {
		panic("jobs: duplicate handler for " + kind)
	}
	r.handlers[kind] = h
	r.kinds = append(r.kinds, kind)
	sort.Strings(r.kinds)
}

func (r *Runner) poke() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Start begins claiming jobs in the background.
func (r *Runner) Start(ctx context.Context) {
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return
	}
	r.started = true
	r.mu.Unlock()
	base, cancel := context.WithCancel(context.WithoutCancel(ctx))
	r.hard = cancel
	r.workers = setWorkers.Get(r.cfg, config.Instance)
	r.loop.Add(2)
	go r.claimLoop(base)
	go r.pruneLoop()
}

// Stop stops claiming, waits for running jobs up to jobs.shutdown.timeout (or
// ctx), then cancels the rest; they are put back to run again later.
func (r *Runner) Stop(ctx context.Context) error {
	r.mu.Lock()
	started := r.started
	r.mu.Unlock()
	select {
	case <-r.stop:
		return nil
	default:
		close(r.stop)
	}
	if !started {
		return nil
	}
	r.loop.Wait()
	idle := make(chan struct{})
	go func() { r.running.Wait(); close(idle) }()
	grace := time.NewTimer(setShutdown.Get(r.cfg, config.Instance))
	defer grace.Stop()
	select {
	case <-idle:
	case <-grace.C:
	case <-ctx.Done():
	}
	r.hard()
	<-idle
	return nil
}

func (r *Runner) claimLoop(base context.Context) {
	defer r.loop.Done()
	for {
		select {
		case <-r.stop:
			return
		default:
		}
		free := r.workers - int(r.busy.Load())
		claimed := 0
		if free > 0 {
			jobs, err := r.st.ClaimJobs(base, r.owner, r.kinds, free, time.Now(), setLease.Get(r.cfg, config.Instance))
			if err != nil {
				r.log.Error("claim failed", "err", err)
			}
			for _, j := range jobs {
				// Its heartbeats came too late (a disk that hung), but it still runs here, under
				// the same owner: a second one beside it would go unnoticed. The claim renewed its lease.
				r.mu.Lock()
				runs := r.active[j.ID]
				r.active[j.ID] = true
				r.mu.Unlock()
				if runs {
					r.log.Warn("a running job's lease had run out and is renewed", "job", j.ID, "kind", j.Kind)
					continue
				}
				r.busy.Add(1)
				r.running.Add(1)
				go r.run(base, j)
			}
			claimed = len(jobs)
		}
		if free > 0 && claimed == free {
			continue // there may be more waiting
		}
		wait := setPoll.Get(r.cfg, config.Instance)
		if free > 0 {
			if next, err := r.st.NextJobRunAt(base, r.kinds); err == nil && next != nil {
				wait = min(wait, max(time.Until(*next), 0))
			}
		}
		t := time.NewTimer(wait)
		select {
		case <-r.stop:
			t.Stop()
			return
		case <-r.wake:
		case <-t.C:
		}
		t.Stop()
	}
}

func (r *Runner) pruneLoop() {
	defer r.loop.Done()
	for {
		select {
		case <-r.stop:
			return
		case <-time.After(setPruneEvery.Get(r.cfg, config.Instance)):
			if _, err := r.st.PruneJobs(context.Background(), time.Now().Add(-setRetention.Get(r.cfg, config.Instance))); err != nil {
				r.log.Error("prune failed", "err", err)
			}
		}
	}
}

func (r *Runner) run(base context.Context, j *domain.Job) {
	defer func() {
		r.busy.Add(-1)
		r.running.Done()
		r.poke() // a place is free
	}()
	r.mu.Lock()
	h := r.handlers[j.Kind]
	r.mu.Unlock()

	ctx, cancel := context.WithCancelCause(context.WithValue(base, runnerKey{}, r))
	defer cancel(nil)
	hbDone := make(chan struct{})
	go r.heartbeat(ctx, j, cancel, hbDone)

	err := call(ctx, h, j)
	cancel(nil)
	<-hbDone
	r.mu.Lock()
	delete(r.active, j.ID) // before the result is recorded: from then on it may be claimed for its next attempt
	r.mu.Unlock()

	cause := context.Cause(ctx)
	state, retryAt, msg := domain.JobSucceeded, time.Time{}, ""
	var perm permanent
	switch {
	case errors.Is(cause, errLeaseLost):
		r.log.Warn("lease lost; another runner owns the job now", "job", j.ID, "kind", j.Kind)
		return
	case err == nil:
	case errors.Is(cause, errCancelled):
		state, msg = domain.JobCancelled, "cancelled"
	case base.Err() != nil:
		state, retryAt, msg = domain.JobPending, j.RunAt, errShutdown.Error() // it keeps its place: after the restart they come in the same order
	case errors.As(err, &perm) || j.Attempt >= j.MaxAttempts:
		state, msg = domain.JobFailed, err.Error()
	default:
		state, retryAt, msg = domain.JobPending, time.Now().Add(Backoff(r.cfg, j.Attempt)), err.Error()
	}
	fctx, fcancel := context.WithTimeout(context.Background(), setLease.Get(r.cfg, config.Instance))
	defer fcancel()
	if ferr := r.st.FinishJob(fctx, j.ID, r.owner, state, retryAt, msg); ferr != nil {
		r.log.Error("could not record job result", "job", j.ID, "state", state, "err", ferr)
	} else if err != nil && state != domain.JobCancelled {
		r.log.Warn("job attempt failed", "job", j.ID, "kind", j.Kind, "attempt", j.Attempt, "next", state, "err", err)
	}
}

type runnerKey struct{}

// Aside runs fn, in which a job only waits for others, without a place among
// jobs.workers: jobs that have something to do run meanwhile. When fn returns
// while all places are taken, there is one more for a moment. Outside a job it
// just runs fn.
func Aside(ctx context.Context, fn func() error) error {
	if r, _ := ctx.Value(runnerKey{}).(*Runner); r != nil {
		r.busy.Add(-1)
		defer r.busy.Add(1)
		r.poke()
	}
	return fn()
}

func (r *Runner) heartbeat(ctx context.Context, j *domain.Job, cancel context.CancelCauseFunc, done chan<- struct{}) {
	defer close(done)
	t := time.NewTicker(setHeartbeat.Get(r.cfg, config.Instance))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			stop, err := r.st.ExtendJobLease(context.WithoutCancel(ctx), j.ID, r.owner, time.Now().Add(setLease.Get(r.cfg, config.Instance)))
			switch {
			case errors.Is(err, store.ErrConflict):
				cancel(errLeaseLost)
				return
			case err != nil:
				r.log.Error("heartbeat failed", "job", j.ID, "err", err) // keep trying until the lease runs out
			case stop:
				cancel(errCancelled)
				return
			}
		}
	}
}

// call runs h and turns a panic into an error, so one bad job cannot take the server down.
func call(ctx context.Context, h Handler, j *domain.Job) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v\n%s", p, debug.Stack())
		}
	}()
	return h(ctx, j)
}
