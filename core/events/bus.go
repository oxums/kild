// Package events delivers outbox events to in-process subscribers.
//
// Logged events are rows written by the store in the same transaction as the
// change (the outbox pattern); the Bus hears about them from the store's
// AfterCommit hook, so nothing is announced before it is durable. Ephemeral
// events (metrics, wire traffic) skip the database entirely.
//
// A Subscription can start from a seq: the Bus replays stored events after it,
// then switches to live delivery without gaps or duplicates. Subscribers never
// block publishers: each has a bounded buffer, and one that falls behind is
// closed with a Resync, so it refetches state and resubscribes (live.proto's
// Resync). Typical loop:
//
//	sub, _ := bus.Subscribe(ctx, []string{domain.TopicEnv(id)}, fromSeq)
//	defer sub.Close()
//	for ev := range sub.C {
//		send(ev)
//	}
//	if r := sub.Resync(); r != nil {
//		sendResync(r) // the client refetches r.Topics and resubscribes from r.HeadSeq
//	}
package events

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

var (
	setBuffer = config.NewInt("events.subscriber.buffer", 1024,
		config.Desc("Subscriber buffer", "Events a live subscriber may fall behind by before it is told to resync."),
		config.Range(16, 1_000_000), config.UnitOf("events"), config.IsAdvanced())
	setMaxPending = config.NewInt("events.replay.max_pending", 10_000,
		config.Desc("Live events held during replay", "Live events kept for a subscriber while it replays history. Past this it is told to resync."),
		config.Range(100, 10_000_000), config.UnitOf("events"), config.IsAdvanced())
	setReplayPage = config.NewInt("events.replay.page_size", 500,
		config.Desc("Replay page size", "Events read from the database per query when a subscriber resumes from a seq."),
		config.Range(10, 100_000), config.UnitOf("events"), config.IsAdvanced())
	setRetentionAge = config.NewDuration("events.retention.age", 7*24*time.Hour,
		config.Desc("Event retention", "How long logged events are kept. Clients that were away longer refetch instead of resuming."),
		config.Range(60_000, 3650*24*3_600_000), config.UnitOf("ms"))
	setRetentionKeep = config.NewInt("events.retention.keep", 100_000,
		config.Desc("Events always kept", "The newest events kept regardless of age."),
		config.Range(0, 1_000_000_000), config.UnitOf("events"), config.IsAdvanced())
	setCompactEvery = config.NewDuration("events.compaction.interval", 10*time.Minute,
		config.Desc("Event compaction interval", "How often events past retention are deleted."),
		config.Range(10_000, 7*24*3_600_000), config.UnitOf("ms"), config.IsAdvanced())
)

// Resync reasons.
const (
	ReasonSlowConsumer = "slow_consumer" // the subscriber's buffer filled up
	ReasonGap          = "gap"           // fromSeq is older than the events still kept
	ReasonAhead        = "ahead"         // fromSeq is newer than the head (e.g. the database was restored)
	ReasonShutdown     = "shutdown"
)

// Resync tells a subscriber to refetch its topics' state over REST and
// subscribe again from HeadSeq.
type Resync struct {
	Topics  []string
	HeadSeq uint64
	Reason  string
}

// Bus is the in-process pub/sub. Make one per store with New.
type Bus struct {
	st  store.Store
	cfg *config.Resolver

	mu     sync.Mutex
	subs   map[*Subscription]struct{}
	head   uint64
	closed bool
}

// New creates a Bus fed by st's commits. cfg may be nil (defaults).
func New(ctx context.Context, st store.Store, cfg *config.Resolver) (*Bus, error) {
	if cfg == nil {
		cfg = config.NewResolver(nil, nil)
	}
	head, err := st.HeadSeq(ctx)
	if err != nil {
		return nil, err
	}
	b := &Bus{st: st, cfg: cfg, subs: map[*Subscription]struct{}{}, head: head}
	st.AfterCommit(func(c store.Commit) {
		if len(c.Events) > 0 {
			b.deliver(c.Events)
		}
	})
	return b, nil
}

// Publish stores events in their own transaction; subscribers get them after
// commit. Inside a store transaction use tx.Emit instead, so the events
// commit together with the change.
func (b *Bus) Publish(ctx context.Context, events ...domain.Event) error {
	return b.st.Tx(ctx, func(tx store.Tx) error { return tx.Emit(events...) })
}

// PublishEphemeral delivers e to current live subscribers of e.Topic without
// storing it (seq 0). A subscriber whose buffer is full misses it; that is
// fine for samples replaced every second, so it is not told to resync.
func (b *Bus) PublishEphemeral(e domain.Event) {
	e.Seq = 0
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for s := range b.subs {
		if !s.replaying && s.topics[e.Topic] {
			select {
			case s.ch <- e:
			default:
			}
		}
	}
}

// HeadSeq is the newest logged seq the Bus has seen (live.proto's Hello.head_seq).
func (b *Bus) HeadSeq() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.head
}

// deliver runs in the store's AfterCommit hook: it never blocks.
func (b *Bus) deliver(events []domain.Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.head = max(b.head, events[len(events)-1].Seq)
	maxPending := setMaxPending.Get(b.cfg, config.Instance)
	for s := range b.subs {
		for _, e := range events {
			if !s.topics[e.Topic] {
				continue
			}
			if s.replaying {
				if len(s.pending) >= maxPending {
					s.dead = ReasonSlowConsumer // the replay goroutine closes it
					break
				}
				s.pending = append(s.pending, e)
				continue
			}
			if e.Seq <= s.last {
				continue
			}
			select {
			case s.ch <- e:
				s.last = e.Seq
			default:
				b.endLocked(s, ReasonSlowConsumer)
			}
			if s.closed {
				break
			}
		}
	}
}

// endLocked closes s with a Resync. Caller holds b.mu.
func (b *Bus) endLocked(s *Subscription, reason string) {
	if s.closed {
		return
	}
	if s.replaying {
		s.dead = reason // the replay goroutine owns the channel and finishes up
	} else {
		s.resync = &Resync{Topics: s.topicList(), HeadSeq: b.head, Reason: reason}
	}
	b.closeLocked(s)
}

func (b *Bus) closeLocked(s *Subscription) {
	delete(b.subs, s)
	if s.closed {
		return
	}
	s.closed = true
	close(s.done)
	if !s.replaying { // while replaying, the replay goroutine closes the channel
		close(s.ch)
	}
}

// Subscribe delivers events of topics on the returned Subscription's C.
// fromSeq 0 means only new events; otherwise stored events with seq > fromSeq
// are replayed first. If those are no longer kept, C closes at once and
// Resync reports ReasonGap.
func (b *Bus) Subscribe(ctx context.Context, topics []string, fromSeq uint64) (*Subscription, error) {
	if len(topics) == 0 {
		return nil, errors.New("events: subscribe to at least one topic")
	}
	s := &Subscription{
		bus:    b,
		ch:     make(chan domain.Event, setBuffer.Get(b.cfg, config.Instance)),
		topics: map[string]bool{},
		done:   make(chan struct{}),
	}
	s.C = s.ch
	for _, t := range topics {
		s.topics[t] = true
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, errors.New("events: bus closed")
	}
	head := b.head
	s.last = head
	if fromSeq > 0 {
		s.replaying, s.last = true, fromSeq
	}
	b.subs[s] = struct{}{} // registered before replay reads, so nothing falls between the two
	b.mu.Unlock()
	if fromSeq == 0 {
		return s, nil
	}
	oldest, err := b.st.OldestSeq(ctx)
	if err != nil {
		s.Close()
		return nil, err
	}
	reason := ""
	switch {
	case fromSeq > head:
		reason = ReasonAhead
	case fromSeq < head && (oldest == 0 || fromSeq+1 < oldest):
		reason = ReasonGap
	}
	go s.replay(reason)
	return s, nil
}

// Close ends every subscription with a shutdown Resync.
func (b *Bus) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	for s := range b.subs {
		b.endLocked(s, ReasonShutdown)
	}
}

// Run deletes events past retention every events.compaction.interval until ctx ends.
func (b *Bus) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(setCompactEvery.Get(b.cfg, config.Instance)):
			_, _ = b.Compact(ctx)
		}
	}
}

// Compact deletes events older than events.retention.age, keeping at least
// events.retention.keep of the newest. Returns how many were deleted.
func (b *Bus) Compact(ctx context.Context) (int, error) {
	before := time.Now().Add(-setRetentionAge.Get(b.cfg, config.Instance))
	return b.st.PruneEvents(ctx, before, setRetentionKeep.Get(b.cfg, config.Instance))
}

// Subscription receives events on C until it closes: by Close, by Remove of
// its last topic, because it fell behind, or by Bus.Close. After C closes,
// Resync says whether the subscriber must refetch.
type Subscription struct {
	C <-chan domain.Event

	bus *Bus
	ch  chan domain.Event

	// guarded by bus.mu
	topics    map[string]bool
	replaying bool
	pending   []domain.Event
	last      uint64 // newest logged seq delivered, or the resume point
	dead      string // set while replaying: the reason to end with
	resync    *Resync
	closed    bool
	done      chan struct{}
}

// Close unsubscribes. C closes shortly after; draining it is optional.
func (s *Subscription) Close() {
	s.bus.mu.Lock()
	s.bus.closeLocked(s)
	s.bus.mu.Unlock()
}

// Resync returns why the Bus ended the subscription, or nil if it is still
// open or was closed by Close/Remove. Read it after C is closed.
func (s *Subscription) Resync() *Resync {
	s.bus.mu.Lock()
	defer s.bus.mu.Unlock()
	return s.resync
}

// Remove unsubscribes from some topics; removing the last one closes the subscription.
func (s *Subscription) Remove(topics ...string) {
	s.bus.mu.Lock()
	defer s.bus.mu.Unlock()
	for _, t := range topics {
		delete(s.topics, t)
	}
	if len(s.topics) == 0 {
		s.bus.closeLocked(s)
	}
}

// Topics returns the subscribed topics, sorted.
func (s *Subscription) Topics() []string {
	s.bus.mu.Lock()
	defer s.bus.mu.Unlock()
	return s.topicList()
}

func (s *Subscription) topicList() []string {
	out := make([]string, 0, len(s.topics))
	for t := range s.topics {
		out = append(out, t)
	}
	slices.Sort(out)
	return out
}

// replay runs in its own goroutine and owns s.ch until it switches to live.
func (s *Subscription) replay(reason string) {
	b := s.bus
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-s.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	send := func(e domain.Event) bool {
		select {
		case s.ch <- e:
			return true
		case <-s.done:
			return false
		}
	}
	finish := func(reason string) {
		b.mu.Lock()
		if reason == "" {
			reason = s.dead
		}
		if reason != "" && s.resync == nil {
			s.resync = &Resync{Topics: s.topicList(), HeadSeq: b.head, Reason: reason}
		}
		b.closeLocked(s) // replaying is still true, so the channel is left to us
		b.mu.Unlock()
		close(s.ch)
	}
	if reason != "" {
		finish(reason)
		return
	}
	pageSize := setReplayPage.Get(b.cfg, config.Instance)
	topics := s.Topics()
	last := s.last
	for {
		evs, err := b.st.EventsAfter(ctx, last, topics, pageSize)
		if err != nil {
			finish(ReasonGap) // history unreadable: the client refetches
			return
		}
		for _, e := range evs {
			if !send(e) {
				finish("")
				return
			}
			last = e.Seq
		}
		if len(evs) < pageSize {
			break
		}
	}
	// Drain live events that arrived meanwhile, then go live under the lock.
	for {
		b.mu.Lock()
		if s.closed || s.dead != "" {
			b.mu.Unlock()
			finish("")
			return
		}
		batch := s.pending
		s.pending = nil
		if len(batch) == 0 {
			s.replaying, s.last = false, last
			b.mu.Unlock()
			return
		}
		b.mu.Unlock()
		for _, e := range batch {
			if e.Seq <= last {
				continue // the replay query read it too
			}
			if !send(e) {
				finish("")
				return
			}
			last = e.Seq
		}
	}
}
