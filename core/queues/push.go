package queues

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/domain"
	queuev1 "github.com/lu2000luk/kild/gen/kild/queue/v1"
)

// Push delivery (D253). One dispatcher per queue and target: it waits until
// the queue has a due message (Stats.due, so an idle queue never wakes a
// sleeping target), opens the target (Options.Target wakes a sleeping
// service; that wait is not an attempt, since nothing was pulled yet), then
// pulls at most as many messages as it has free slots (concurrency) and
// rate tokens, posts each, acks on 2xx and nacks otherwise (the queue's
// backoff). A deleted target pauses the dispatcher and says so on the
// queue until the config changes.

// Delivery is one message pushed to a target.
type Delivery struct {
	Queue   *Queue
	Message *queuev1.Message
}

// Sender posts one message to a target; a 2xx status acks it.
type Sender func(ctx context.Context, d Delivery) (status int, err error)

// ErrTargetGone: the push target was deleted or cannot receive pushes (a
// database, a bucket). Delivery to it pauses until the queue's config changes.
var ErrTargetGone = errors.New("push target gone")

// PushState is one push target's state, for the Consumers tab.
type PushState struct {
	Target    string    `json:"target"`
	State     string    `json:"state" enum:"running,waiting,paused"`
	Message   string    `json:"message,omitempty" doc:"Why it is waiting or paused, and what to do."`
	Delivered uint64    `json:"delivered"`
	Failed    uint64    `json:"failed"`
	LastError string    `json:"lastError,omitempty"`
	At        time.Time `json:"at"`
}

type pusher struct {
	sig    string
	cancel context.CancelFunc
	done   chan struct{}
}

// syncPush starts the dispatchers a queue's config asks for and stops the others.
func (s *Service) syncPush(_ context.Context, q *Queue, doc *domain.Document) {
	s.mu.Lock()
	base := s.base
	s.mu.Unlock()
	if base == nil || s.o.Target == nil {
		return
	}
	want := map[string]Push{}
	for _, p := range q.Config.Push {
		if p.Target != "" {
			want[q.ID+"/"+p.Target] = p
		}
	}
	settings, _ := json.Marshal(q.Settings)
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, ps := range s.pushers {
		if !hasPrefix(k, q.ID+"/") {
			continue
		}
		p, ok := want[k]
		if !ok || ps.sig != sigOf(p, q, settings) {
			ps.cancel()
			delete(s.pushers, k)
			if !ok {
				delete(s.pushView[q.ID], k[len(q.ID)+1:])
			}
		}
	}
	for k, p := range want {
		if t := doc.Resources[p.Target]; t == nil || (t.Kind != domain.KindService && t.Kind != domain.KindFunction) {
			if ps := s.pushers[k]; ps != nil { // the target was deleted under a running dispatcher
				ps.cancel()
				delete(s.pushers, k)
			}
			what := "was deleted"
			if t != nil {
				what = fmt.Sprintf("is a %s, which cannot receive messages", t.Kind)
			}
			s.setPushLocked(q.ID, p.Target, "paused", fmt.Sprintf("The push target %s. Pick a service or function in the queue's Settings → Push, or remove this target. Messages wait in the queue meanwhile.", what), "")
			continue
		}
		if s.pushers[k] != nil {
			continue
		}
		ctx, cancel := context.WithCancel(base)
		ps := &pusher{sig: sigOf(p, q, settings), cancel: cancel, done: make(chan struct{})}
		s.pushers[k] = ps
		qc := *q
		go func() { defer close(ps.done); s.push(ctx, &qc, p) }()
	}
}

func hasPrefix(s, p string) bool { return len(s) >= len(p) && s[:len(p)] == p }

func sigOf(p Push, q *Queue, settings []byte) string {
	b, _ := json.Marshal(p)
	return string(b) + "|" + q.Instance + "|" + q.Name + "|" + string(settings)
}

func (s *Service) stopPush(queueID string) {
	s.mu.Lock()
	var stop []*pusher
	for k, ps := range s.pushers {
		if hasPrefix(k, queueID+"/") {
			ps.cancel()
			stop = append(stop, ps)
			delete(s.pushers, k)
		}
	}
	delete(s.pushView, queueID)
	s.mu.Unlock()
	for _, ps := range stop {
		<-ps.done
	}
}

func (s *Service) stopAllPush() {
	s.mu.Lock()
	all := s.pushers
	s.pushers = map[string]*pusher{}
	s.mu.Unlock()
	for _, ps := range all {
		ps.cancel()
	}
	for _, ps := range all {
		<-ps.done
	}
}

func (s *Service) setPushLocked(queueID, target, state, msg, lastErr string) {
	m := s.pushView[queueID]
	if m == nil {
		m = map[string]PushState{}
		s.pushView[queueID] = m
	}
	cur := m[target]
	cur.Target, cur.State, cur.Message, cur.At = target, state, msg, s.now()
	if lastErr != "" {
		cur.LastError = lastErr
	}
	m[target] = cur
}

func (s *Service) setPush(queueID, target, state, msg string) {
	s.mu.Lock()
	s.setPushLocked(queueID, target, state, msg, "")
	s.mu.Unlock()
}

func (s *Service) countPush(queueID, target string, ok bool, lastErr string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.pushView[queueID]
	if m == nil {
		return
	}
	cur := m[target]
	if ok {
		cur.Delivered++
	} else {
		cur.Failed++
		cur.LastError = lastErr
	}
	m[target] = cur
}

// PushStates are a queue's push targets' states.
func (s *Service) PushStates(queueID string) []PushState {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]PushState, 0, len(s.pushView[queueID]))
	for _, v := range s.pushView[queueID] {
		out = append(out, v)
	}
	return out
}

// limiter is a token bucket of rate messages a second (0: unlimited).
type limiter struct {
	rate   float64
	tokens float64
	last   time.Time
}

// take returns how many of want may go now (at least 0) and spends them.
func (l *limiter) take(now time.Time, want int) int {
	if l.rate <= 0 {
		return want
	}
	burst := max(l.rate, 1)
	if l.last.IsZero() {
		l.tokens = burst
	} else {
		l.tokens = min(burst, l.tokens+now.Sub(l.last).Seconds()*l.rate)
	}
	l.last = now
	n := min(want, int(l.tokens))
	l.tokens -= float64(n)
	return n
}

// push runs one queue's delivery to one target until ctx ends.
func (s *Service) push(ctx context.Context, q *Queue, p Push) {
	conc := max(p.Concurrency, 1)
	slots := make(chan struct{}, conc)
	lim := &limiter{rate: p.Rate}
	var wg sync.WaitGroup
	defer wg.Wait()
	idle := func(d time.Duration, wake <-chan struct{}) bool {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
		case <-wake:
		}
		return true
	}
	s.setPush(q.ID, p.Target, "running", "")
	for ctx.Err() == nil {
		var wake <-chan struct{}
		if s.eng != nil && q.Backend == Backend(s.eng) {
			wake = s.eng.Wait(q.StoreName())
		}
		st, err := q.Backend.Stats(ctx, connect.NewRequest(&queuev1.StatsRequest{Queue: q.StoreName()}))
		if err != nil {
			if ctx.Err() == nil {
				s.setPush(q.ID, p.Target, "waiting", "The queue's store did not answer: "+Message(err)+". Delivery resumes once it does.")
			}
			if !idle(SetPushIdle.Get(s.cfg, nil), nil) {
				return
			}
			continue
		}
		if st.Msg.Due == 0 {
			if !idle(pollEvery(s), wake) {
				return
			}
			continue
		}
		send, err := s.o.Target(ctx, q.Env, p.Target, p) // wakes a sleeping service: not an attempt
		if errors.Is(err, ErrTargetGone) {
			s.setPush(q.ID, p.Target, "paused", "The push target was deleted or cannot receive messages. Pick another target in the queue's Settings → Push. Messages wait in the queue meanwhile.")
			<-ctx.Done()
			return
		}
		if err != nil {
			if ctx.Err() == nil {
				s.setPush(q.ID, p.Target, "waiting", fmt.Sprintf("Waiting for %s: %s. Messages wait in the queue; no attempt is used.", p.Target, lower(err.Error())))
			}
			if !idle(SetPushIdle.Get(s.cfg, nil), nil) {
				return
			}
			continue
		}
		if ctx.Err() != nil { // stopped meanwhile: keep the state the stopper set
			return
		}
		s.setPush(q.ID, p.Target, "running", "")
		select { // one free slot at least
		case slots <- struct{}{}:
			<-slots
		case <-ctx.Done():
			return
		}
		n := lim.take(s.now(), conc-len(slots))
		if n == 0 {
			if !idle(time.Duration(float64(time.Second)/max(p.Rate, 0.001)), nil) {
				return
			}
			continue
		}
		res, err := q.Backend.Pull(ctx, connect.NewRequest(&queuev1.PullRequest{Queue: q.StoreName(), Max: u32(int64(n))}))
		if err != nil {
			if ctx.Err() == nil {
				s.setPush(q.ID, p.Target, "waiting", "Pulling from the queue failed: "+Message(err))
			}
			if !idle(SetPushIdle.Get(s.cfg, nil), nil) {
				return
			}
			continue
		}
		for _, m := range res.Msg.Messages {
			slots <- struct{}{}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-slots }()
				s.deliver(ctx, q, p, send, m)
			}()
		}
	}
}

func pollEvery(s *Service) time.Duration { return SetPushPoll.Get(s.cfg, nil) }

// deliver posts one message and settles it. A cancelled delivery (shutdown,
// config change) is left to its lease, so it comes back after the visibility timeout.
func (s *Service) deliver(ctx context.Context, q *Queue, p Push, send Sender, m *queuev1.Message) {
	vis := time.Duration(q.Settings.VisibilityMs) * time.Millisecond
	dctx, cancel := context.WithTimeout(ctx, vis)
	status, err := send(dctx, Delivery{Queue: q, Message: m})
	cancel()
	if ctx.Err() != nil {
		return
	}
	bg := context.WithoutCancel(ctx)
	if err == nil && status >= 200 && status < 300 {
		if _, err := q.Backend.Ack(bg, connect.NewRequest(&queuev1.AckRequest{Queue: q.StoreName(), Receipts: []string{m.Receipt}})); err != nil {
			s.log.Warn("queue push ack", "queue", q.Name, "message", m.Id, "err", err)
		}
		s.countPush(q.ID, p.Target, true, "")
		return
	}
	why := ""
	if err != nil {
		why = err.Error()
	} else {
		why = fmt.Sprintf("the target answered %d", status)
	}
	if _, err := q.Backend.Nack(bg, connect.NewRequest(&queuev1.NackRequest{Queue: q.StoreName(), Receipt: m.Receipt, DelayMs: -1, Error: why})); err != nil && connect.CodeOf(err) != connect.CodeFailedPrecondition {
		s.log.Warn("queue push nack", "queue", q.Name, "message", m.Id, "err", err)
	}
	s.countPush(q.ID, p.Target, false, why)
}
