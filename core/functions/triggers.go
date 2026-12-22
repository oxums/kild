package functions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/queue"
	"github.com/lu2000luk/kild/core/store"
)

// JobSchedule is the job of one schedule firing (core/jobs).
const JobSchedule = "function.schedule"

type schedArgs struct {
	Env      string    `json:"env"`
	Res      string    `json:"res"`
	Project  string    `json:"project"`
	Cron     string    `json:"cron"`
	Timezone string    `json:"timezone,omitempty"`
	At       time.Time `json:"at"`
	Busy     int       `json:"busy,omitempty"` // how often its runner had no place for it
}

func location(tz, def string) (*time.Location, error) {
	if tz == "" {
		tz = def
	}
	if tz == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("%w: time zone %q is unknown (%v): use an IANA name such as Europe/Rome or UTC", store.ErrInvalid, tz, err)
	}
	return loc, nil
}

func schedID(sc Schedule) string {
	h := sha256.Sum256([]byte(strings.TrimSpace(sc.Cron) + "\x00" + sc.Timezone))
	return hex.EncodeToString(h[:6])
}

// NextFiring is when a schedule next fires after from.
func (s *Service) NextFiring(projectID, envID string, sc Schedule, from time.Time) (time.Time, error) {
	cs, err := ParseCron(sc.Cron)
	if err != nil {
		return time.Time{}, err
	}
	loc, err := location(sc.Timezone, SetTimezone.Get(s.Config, s.chain(projectID, envID)))
	if err != nil {
		return time.Time{}, err
	}
	return cs.Next(from.In(loc)).UTC(), nil
}

// book enqueues a schedule's next firing after from. The unique key holds
// the firing time, so every server booking the same firing books one job.
func (s *Service) book(ctx context.Context, projectID, envID, resID string, sc Schedule, from time.Time) error {
	next, err := s.NextFiring(projectID, envID, sc, from)
	if err != nil {
		return err
	}
	key := "fn-sched:" + envID + ":" + resID + ":" + schedID(sc) + ":" + strconv.FormatInt(next.Unix(), 10)
	s.mu.Lock()
	done := s.booked[key]
	s.mu.Unlock()
	if done {
		return nil
	}
	_, err = jobs.Enqueue(ctx, s.Store, s.Config, JobSchedule, schedArgs{Env: envID, Res: resID, Project: projectID, Cron: sc.Cron, Timezone: sc.Timezone, At: next},
		jobs.At(next), jobs.UniqueKey(key), jobs.MaxAttempts(3))
	if err == nil {
		s.mu.Lock()
		if len(s.booked) > 100_000 {
			clear(s.booked)
		}
		s.booked[key] = true
		s.mu.Unlock()
	}
	return err
}

// scheduleJob fires one schedule: it books the next firing first, so a
// crash or a slow run never loses the cadence, then invokes the function.
// A firing whose previous one still runs here is skipped, as is a missed
// one (later than functions.schedule.missed_grace) unless the schedule says once.
func (s *Service) scheduleJob(ctx context.Context, j *domain.Job) error {
	var a schedArgs
	if err := json.Unmarshal(j.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	_, snap, err := s.Serving(ctx, a.Env, a.Res)
	if err != nil {
		return nil // deleted or not deployed: the reconcile books it again once it runs
	}
	var sc *Schedule
	for _, x := range Of(snap.Resource).Schedules {
		if x.Cron == a.Cron && x.Timezone == a.Timezone {
			sc = &x
			break
		}
	}
	if sc == nil {
		return nil // the schedule was changed or removed since it was booked
	}
	now := time.Now()
	if err := s.book(ctx, a.Project, a.Env, a.Res, *sc, maxTime(now, a.At)); err != nil {
		s.Log.Warn("book the next firing", "function", a.Res, "err", err)
	}
	if late := now.Sub(a.At); late > SetMissedGrace.Get(s.Config, config.Instance) && sc.Missed != "once" {
		s.Logs(a.Res, "", "system", fmt.Sprintf("Skipped the %s firing of %q: it was missed by %s (Kild was down or busy). Set the schedule's missed policy to once to run missed firings",
			a.At.Format(time.RFC3339), sc.Cron, late.Round(time.Second)))
		return nil
	}
	guard := a.Env + "/" + a.Res + "/" + schedID(*sc)
	s.mu.Lock()
	if s.fires[guard] {
		s.mu.Unlock()
		s.Logs(a.Res, "", "system", fmt.Sprintf("Skipped the %s firing of %q: the previous one is still running", a.At.Format(time.RFC3339), sc.Cron))
		return nil
	}
	s.fires[guard] = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.fires, guard); s.mu.Unlock() }()
	// shortcut: the overlap guard is per server; with several servers two firings of a slow function may overlap.
	h := http.Header{}
	cloudEvent(h, "dev.kild.function.schedule", "/environments/"+a.Env+"/functions/"+a.Res, j.ID, a.At)
	body, _ := json.Marshal(map[string]any{"cron": sc.Cron, "scheduledTime": a.At.UnixMilli()})
	res, err := s.Invoke(ctx, a.Env, a.Res, Request{Trigger: TriggerSchedule, Method: http.MethodPost, Path: "/", Header: h, Body: body, Detail: sc.Cron})
	if err != nil || res.RetryAfter == 0 {
		return err
	}
	// The runner was full and the function did not run: this firing comes again
	// until it finds a place or counts as missed (above). It is a job of its
	// own, so that it does not use up the attempts for real failures.
	a.Busy++
	wait := max(res.RetryAfter, jobs.Backoff(s.Config, a.Busy))
	_, err = jobs.Enqueue(ctx, s.Store, s.Config, JobSchedule, a, jobs.After(wait), jobs.MaxAttempts(3),
		jobs.UniqueKey(fmt.Sprintf("fn-sched-busy:%s:%d:%d", guard, a.At.Unix(), a.Busy)))
	return err
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// consumer is one running queue consumer.
type consumer struct {
	sig    string
	cancel context.CancelFunc
	done   chan struct{}
}

type consumerSpec struct {
	Env, Res, Project string
	Consumer
}

func (c consumerSpec) key() string { return c.Env + "/" + c.Res + "/" + c.Queue }

func (c consumerSpec) sig() string {
	return fmt.Sprintf("%d/%d", c.BatchSize, c.VisibilityTimeout)
}

// syncConsumers starts the wanted consumers and stops the others.
func (s *Service) syncConsumers(ctx context.Context, want map[string]consumerSpec) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, c := range s.cons {
		if w, ok := want[k]; !ok || w.sig() != c.sig {
			c.cancel()
			delete(s.cons, k)
		}
	}
	for k, w := range want {
		if s.cons[k] != nil {
			continue
		}
		cctx, cancel := context.WithCancel(ctx)
		c := &consumer{sig: w.sig(), cancel: cancel, done: make(chan struct{})}
		s.cons[k] = c
		go func() { defer close(c.done); s.consume(cctx, w) }()
	}
}

// stopConsumers stops every consumer and waits for their batches to settle.
func (s *Service) stopConsumers() {
	s.mu.Lock()
	all := s.cons
	s.cons = map[string]*consumer{}
	s.mu.Unlock()
	for _, c := range all {
		c.cancel()
	}
	for _, c := range all {
		<-c.done
	}
}

// consume delivers a queue's messages to the function in batches until ctx
// ends: what the function acks (or does not ask to retry) is deleted, the
// rest comes back after a backoff and is dead-lettered when out of attempts.
func (s *Service) consume(ctx context.Context, c consumerSpec) {
	q := queue.Scoped(c.Env, c.Queue)
	chain := s.chain(c.Project, c.Env)
	for ctx.Err() == nil {
		batch := c.BatchSize
		if batch <= 0 {
			batch = SetBatchSize.Get(s.Config, chain)
		}
		vis := time.Duration(c.VisibilityTimeout) * time.Millisecond
		if vis <= 0 {
			vis = queue.SetVisibility.Get(s.Config, chain)
		}
		wait := s.Queue.Wait(q)
		msgs, err := s.Queue.Receive(ctx, q, batch, vis)
		if err != nil {
			if ctx.Err() == nil {
				s.Log.Warn("queue receive", "queue", q, "err", err)
			}
			msgs = nil
		}
		if len(msgs) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-wait:
			case <-time.After(queue.SetPoll.Get(s.Config, config.Instance)):
			}
			continue
		}
		s.deliver(ctx, c, q, msgs, vis, chain)
	}
}

type wireMessage struct {
	ID        string          `json:"id"`
	Body      json.RawMessage `json:"body"`
	Attempts  int             `json:"attempts"`
	Timestamp int64           `json:"timestamp"`
}

func (s *Service) deliver(ctx context.Context, c consumerSpec, q string, msgs []queue.Message, vis time.Duration, chain config.Chain) {
	wire := make([]wireMessage, len(msgs))
	for i, m := range msgs {
		body := json.RawMessage(m.Body)
		if !json.Valid(body) {
			body, _ = json.Marshal(m.Body)
		}
		wire[i] = wireMessage{ID: m.ID, Body: body, Attempts: m.Attempts, Timestamp: m.CreatedAt.UnixMilli()}
	}
	payload, _ := json.Marshal(map[string]any{"queue": c.Queue, "messages": wire})
	h := http.Header{}
	cloudEvent(h, "dev.kild.queue.batch", "/environments/"+c.Env+"/queues/"+c.Queue, msgs[0].ID, time.Now())
	timeout := vis
	if _, snap, err := s.Serving(ctx, c.Env, c.Res); err == nil { // else Invoke says why
		timeout = max(vis, s.callTimeout(Request{}, Of(snap.Resource), chain))
	}
	run, stop := context.WithCancel(ctx)
	hidden := make(chan struct{})
	go func() { defer close(hidden); s.keepHidden(run, stop, q, msgs, vis) }()
	var res *Response
	var err error
	for try := 1; ; try++ {
		res, err = s.Invoke(run, c.Env, c.Res, Request{Trigger: TriggerQueue, Method: http.MethodPost, Path: "/", Header: h, Body: payload, Timeout: timeout,
			Detail: fmt.Sprintf("%s: %d message(s)", c.Queue, len(msgs))})
		if err != nil || res.RetryAfter == 0 {
			break
		}
		// The runner is full and the function did not run: the batch waits here,
		// still hidden and with its attempts unspent, and no other one is fetched.
		select {
		case <-run.Done():
		case <-time.After(queue.Backoff(res.RetryAfter, max(vis, res.RetryAfter), try)):
		}
		if run.Err() != nil {
			break // shortcut: stopping now costs the messages this one attempt; give the queue a release of its own if that matters
		}
	}
	stop()
	<-hidden // or it could hide a message again that is given back below
	retry, reason := map[string]bool{}, ""
	switch {
	case err != nil:
		reason = err.Error()
	case res.Error != "" || res.Status != http.StatusOK:
		reason = res.Error
		if reason == "" {
			reason = fmt.Sprintf("the function answered %d", res.Status)
		}
	default:
		var out struct {
			Retry []string `json:"retry"`
		}
		_ = json.Unmarshal(res.Body, &out)
		for _, id := range out.Retry {
			retry[id] = true
		}
	}
	base, maxDelay := queue.SetRetryBase.Get(s.Config, chain), queue.SetRetryMax.Get(s.Config, chain)
	for _, m := range msgs {
		var err error
		if reason != "" || retry[m.ID] {
			why := reason
			if why == "" {
				why = "the function asked to retry it"
			}
			err = s.Queue.Nack(context.WithoutCancel(ctx), q, m, queue.Backoff(base, maxDelay, m.Attempts), why)
		} else {
			err = s.Queue.Ack(context.WithoutCancel(ctx), q, m)
		}
		if err != nil && !queue.IsLost(err) {
			s.Log.Warn("queue settle", "queue", q, "message", m.ID, "err", err)
		}
	}
}

// keepHidden renews the batch's visibility every third of it while the
// function works, until ctx ends. When every message was delivered to somebody
// else (this server slept, or the database was away for too long), it stops
// the call: its work is being done again.
func (s *Service) keepHidden(ctx context.Context, stop context.CancelFunc, q string, msgs []queue.Message, vis time.Duration) {
	t := time.NewTicker(max(vis/3, time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		held, err := s.Queue.Extend(ctx, q, msgs, vis)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			s.Log.Warn("keep a running queue batch hidden; trying again before it shows up", "queue", q, "err", err)
		case held == 0:
			s.Log.Warn("a queue batch was delivered again while the function still worked on it: stopping this run", "queue", q)
			stop()
			return
		}
	}
}
