package live

import (
	"context"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/events"
	livev1 "github.com/lu2000luk/kild/gen/kild/live/v1"
)

// A session is one WebSocket connection or HTTP stream. Its goroutines:
//
//	fan-in (one per bus Subscription) ─┐
//	reader (WebSocket frames)          ├─► in ─► batcher ─► out (bounded) ─► writer ─► transport
//	backfill / acks / pongs           ─┘
//
// The batcher never blocks on out: when out is full the client is too slow,
// so it gets Goodbye{slow_consumer} and is closed. Bus publishers therefore
// never wait on a client, and memory per client is bounded.
type session struct {
	h         *Hub
	id        string
	caller    Caller
	stream    bool
	userTopic string // "user.<id>", shown to the client as "user"
	userCfg   string // "config.user.<id>", shown to the client as "config.user"
	t         transport

	ctx    context.Context // cancelled once the writer is done, or when the hub forces shutdown
	cancel context.CancelFunc
	in     chan item
	out    chan *livev1.ServerFrame
	loops  sync.WaitGroup // batcher and writer
	wg     sync.WaitGroup // fan-ins and revalidation

	quit     chan struct{} // closed by end
	endOnce  sync.Once
	goodbye  *livev1.Goodbye // written before closing, if set; set before quit closes
	reason   string          // close reason
	lastRead atomic.Int64    // unix nanos of the last client frame (WebSocket)
	checking atomic.Bool     // a Revalidate call is running
	now      chan struct{}   // Hub.Recheck

	// settings, read once at start
	heartbeat, flushEvery, writeTimeout, recheck, maxDuration time.Duration
	missed, maxEvents, maxBytes, maxTopics, maxTopicLen       int

	mu     sync.Mutex
	topics map[string]*events.Subscription // internal topic → the bus subscription holding it
	ended  bool
}

type item struct {
	ev     *domain.Event
	frame  *livev1.ServerFrame
	resync *events.Resync
	sub    *events.Subscription
}

// transport writes frames to one client. Only the writer goroutine calls it.
type transport interface {
	write(ctx context.Context, f *livev1.ServerFrame) error
	keepalive(ctx context.Context) error
	close(reason string, clean bool) // clean=false: drop without a close handshake
}

func newSession(h *Hub, c Caller, stream bool, t transport) *session {
	cfg, in := h.cfg, config.Instance
	ctx, cancel := context.WithCancel(h.ctx)
	s := &session{
		h: h, id: domain.NewID("lc"), caller: c, stream: stream, userTopic: domain.TopicUser(c.UserID()), userCfg: domain.TopicConfig("user", c.UserID()), t: t,
		ctx: ctx, cancel: cancel, quit: make(chan struct{}), now: make(chan struct{}, 1), topics: map[string]*events.Subscription{},
		heartbeat:    setHeartbeat.Get(cfg, in),
		flushEvery:   setFlushInterval.Get(cfg, in),
		writeTimeout: setWriteTimeout.Get(cfg, in),
		missed:       setHeartbeatMissed.Get(cfg, in),
		maxEvents:    setFlushMaxEvents.Get(cfg, in),
		maxBytes:     setFlushMaxBytes.Get(cfg, in),
		maxTopics:    setMaxTopics.Get(cfg, in),
		maxTopicLen:  setTopicMaxLen.Get(cfg, in),
	}
	if h.o.Revalidate != nil || h.o.Authorize != nil {
		s.recheck = SetAuthRecheck.Get(cfg, in)
	}
	if stream {
		s.maxDuration = setStreamMaxDuration.Get(cfg, in)
	}
	s.in = make(chan item, s.maxEvents)
	s.out = make(chan *livev1.ServerFrame, setQueue.Get(cfg, in))
	s.lastRead.Store(time.Now().UnixNano())
	return s
}

func (h *Hub) goodbye(reason string, retry config.DurationSetting) *livev1.Goodbye {
	return &livev1.Goodbye{Reason: reason, RetryAfterMs: uint32(retry.Get(h.cfg, config.Instance).Milliseconds())}
}

func (s *session) hello() *livev1.ServerFrame {
	return &livev1.ServerFrame{Msg: &livev1.ServerFrame_Hello{Hello: &livev1.Hello{
		ServerVersion: s.h.o.Version, ConnectionId: s.id, HeadSeq: s.h.bus.HeadSeq(),
		HeartbeatMs: uint32(s.heartbeat.Milliseconds()),
	}}}
}

// end starts closing: the writer sends gb (if any) and closes the transport.
func (s *session) end(gb *livev1.Goodbye, reason string) {
	s.endOnce.Do(func() {
		s.goodbye, s.reason = gb, reason
		close(s.quit)
	})
}

// start launches the batcher and writer.
func (s *session) start() {
	s.loops.Add(2)
	go s.batcher()
	go s.writer()
}

// finish waits for the writer to close the transport, then releases everything.
func (s *session) finish() {
	s.loops.Wait()
	s.cancel()
	s.mu.Lock()
	s.ended = true
	topics := make([]string, 0, len(s.topics))
	subs := map[*events.Subscription]bool{}
	for t, sub := range s.topics {
		topics = append(topics, t)
		subs[sub] = true
	}
	s.topics = nil
	s.mu.Unlock()
	for sub := range subs {
		sub.Close()
	}
	s.h.unref(topics)
	s.wg.Wait()
	s.h.unregister(s)
}

// post hands an item to the batcher; false once the session is ending.
func (s *session) post(it item) bool {
	select {
	case s.in <- it:
		return true
	case <-s.quit:
		return false
	case <-s.ctx.Done():
		return false
	}
}

func (s *session) postFrame(f *livev1.ServerFrame) { s.post(item{frame: f}) }

func ackFrame(a *livev1.Ack) *livev1.ServerFrame {
	return &livev1.ServerFrame{Msg: &livev1.ServerFrame_Ack{Ack: a}}
}

// ---- topics ----

// internal maps a client topic to the hub's: "user" → "user.<id>" and
// "config.user" → "config.user.<id>", so a client needs no user id. "" = malformed.
func (s *session) internal(t string) string {
	if !validTopic(t, s.maxTopicLen) {
		return ""
	}
	switch t {
	case "user":
		return s.userTopic
	case "config.user":
		return s.userCfg
	}
	return t
}

func (s *session) external(t string) string {
	switch t {
	case s.userTopic:
		return "user"
	case s.userCfg:
		return "config.user"
	}
	return t
}

// authorize splits client topics into allowed (internal names) and denied
// (client names). Topics already subscribed are dropped silently.
func (s *session) authorize(topics []string) (allowed, denied []string) {
	s.mu.Lock()
	room := s.maxTopics - len(s.topics)
	have := make(map[string]bool, len(s.topics))
	for t := range s.topics {
		have[t] = true
	}
	s.mu.Unlock()
	for _, t := range topics {
		it := s.internal(t)
		switch {
		case it != "" && have[it]:
			continue
		case it == "" || room <= 0 || !s.can(it):
			denied = append(denied, t)
		default:
			have[it] = true
			allowed = append(allowed, it)
			room--
		}
	}
	return allowed, denied
}

func (s *session) can(topic string) bool {
	if s.h.o.Authorize == nil {
		return topic == s.userTopic || topic == s.userCfg
	}
	return s.h.o.Authorize(s.ctx, s.caller, topic)
}

// subscribe opens one bus Subscription for allowed and wires it in. The Ack
// (if ref != 0, or if reportDenied and something was denied) goes out first,
// then backfill, then live events. first goes out before all of them, once nothing new can be missed.
func (s *session) subscribe(ref uint32, allowed, denied []string, fromSeq uint64, reportDenied bool, first ...*livev1.ServerFrame) {
	ack := &livev1.Ack{Ref: ref, Ok: true, Denied: denied}
	var sub *events.Subscription
	if len(allowed) > 0 {
		var err error
		if fromSeq == 0 {
			ack.HeadSeq = s.h.bus.HeadSeq() // read before subscribing: live delivery starts at or after it
		}
		if sub, err = s.h.bus.Subscribe(s.ctx, allowed, fromSeq); err != nil {
			ack.Ok, ack.Error = false, "subscribe failed: "+err.Error()
		} else {
			s.mu.Lock()
			if s.ended {
				s.mu.Unlock()
				sub.Close()
				return
			}
			for _, t := range allowed {
				s.topics[t] = sub
			}
			s.mu.Unlock()
			s.h.ref(allowed)
		}
	}
	for _, f := range first {
		s.postFrame(f)
	}
	if ref != 0 || reportDenied && len(denied) > 0 || !ack.Ok {
		s.postFrame(ackFrame(ack))
	}
	if sub == nil {
		return
	}
	if bf := s.h.o.Backfill; bf != nil {
		for _, t := range allowed {
			for _, ev := range bf(s.ctx, s.caller, t, fromSeq) {
				if !s.post(item{ev: &ev}) {
					return
				}
			}
		}
	}
	s.wg.Add(1)
	go s.fanIn(sub)
}

func (s *session) fanIn(sub *events.Subscription) {
	defer s.wg.Done()
	visible := s.h.o.Visible
	for ev := range sub.C {
		if visible != nil && !visible(s.ctx, s.caller, &ev) {
			continue
		}
		if !s.post(item{ev: &ev}) {
			return
		}
	}
	if r := sub.Resync(); r != nil {
		s.post(item{resync: r, sub: sub})
	}
}

func (s *session) unsubscribe(topics []string) {
	var removed []string
	for _, t := range topics {
		it := s.internal(t)
		s.mu.Lock()
		sub := s.topics[it]
		delete(s.topics, it)
		s.mu.Unlock()
		if sub != nil {
			sub.Remove(it) // closes the subscription with its last topic; its fan-in then exits
			removed = append(removed, it)
		}
	}
	s.h.unref(removed)
}

// subscribed reports whether events of topic should still go out (an
// Unsubscribe may have raced with events already in flight).
func (s *session) subscribed(topic string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.topics[topic] != nil
}

// dropResynced forgets the topics a bus Subscription held when it ended, and
// returns them in client names.
func (s *session) dropResynced(sub *events.Subscription, topics []string) []string {
	var out, internal []string
	s.mu.Lock()
	for _, t := range topics {
		if s.topics[t] == sub {
			delete(s.topics, t)
			internal = append(internal, t)
			out = append(out, s.external(t))
		}
	}
	s.mu.Unlock()
	s.h.unref(internal)
	return out
}

// ---- loops ----

func (s *session) batcher() {
	defer s.loops.Done()
	var batch []*livev1.Event
	size := 0
	flushT := time.NewTimer(time.Hour)
	flushT.Stop()
	flush := func() bool {
		if len(batch) == 0 {
			return true
		}
		f := &livev1.ServerFrame{Msg: &livev1.ServerFrame_Batch{Batch: &livev1.Batch{Events: batch}}}
		batch, size = nil, 0
		flushT.Stop()
		return s.enqueue(f)
	}
	var hb, expiry, recheck, maxDur <-chan time.Time
	if !s.stream {
		t := time.NewTicker(s.heartbeat)
		defer t.Stop()
		hb = t.C
	}
	if exp := s.caller.ExpiresAt(); !exp.IsZero() {
		t := time.NewTimer(time.Until(exp))
		defer t.Stop()
		expiry = t.C
	}
	if s.recheck > 0 {
		t := time.NewTicker(s.recheck)
		defer t.Stop()
		recheck = t.C
	}
	if s.maxDuration > 0 {
		t := time.NewTimer(s.maxDuration)
		defer t.Stop()
		maxDur = t.C
	}
	for {
		select {
		case it := <-s.in:
			switch {
			case it.ev != nil:
				if !s.subscribed(it.ev.Topic) {
					continue
				}
				e := Encode(*it.ev)
				e.Topic = s.external(e.Topic)
				n := proto.Size(e)
				if len(batch) > 0 && size+n > s.maxBytes && !flush() {
					return
				}
				if len(batch) == 0 {
					flushT.Reset(s.flushEvery)
				}
				batch = append(batch, e)
				size += n
				if (len(batch) >= s.maxEvents || size >= s.maxBytes) && !flush() {
					return
				}
			case it.frame != nil:
				if !flush() || !s.enqueue(it.frame) {
					return
				}
			case it.resync != nil:
				if !flush() {
					return
				}
				if it.resync.Reason == events.ReasonShutdown {
					s.end(s.h.goodbye(ReasonShutdown, setShutdownRetry), ReasonShutdown)
					return
				}
				if topics := s.dropResynced(it.sub, it.resync.Topics); len(topics) > 0 &&
					!s.enqueue(&livev1.ServerFrame{Msg: &livev1.ServerFrame_Resync{Resync: &livev1.Resync{
						Topics: topics, HeadSeq: it.resync.HeadSeq, Reason: it.resync.Reason,
					}}}) {
					return
				}
			}
		case <-flushT.C:
			if !flush() {
				return
			}
		case <-hb:
			if time.Since(time.Unix(0, s.lastRead.Load())) > s.heartbeat*time.Duration(s.missed) {
				s.end(nil, "heartbeat timeout")
				return
			}
		case <-expiry:
			s.end(&livev1.Goodbye{Reason: ReasonAuthExpired}, ReasonAuthExpired)
			return
		case <-recheck:
			s.check()
		case <-s.now:
			s.check()
		case <-maxDur:
			flush()
			s.end(&livev1.Goodbye{Reason: ReasonMaxDuration}, ReasonMaxDuration)
			return
		case <-s.quit:
			return
		case <-s.ctx.Done():
			return
		}
	}
}

// check looks in the background whether the caller may still be here. Only the batcher calls it.
func (s *session) check() {
	if s.checking.CompareAndSwap(false, true) {
		s.wg.Add(1)
		go s.revalidate()
	}
}

func (s *session) revalidate() {
	defer s.wg.Done()
	defer s.checking.Store(false)
	if rv := s.h.o.Revalidate; rv != nil {
		if err := rv(s.ctx, s.caller); err != nil {
			if s.ctx.Err() == nil {
				s.end(&livev1.Goodbye{Reason: ReasonAuthExpired}, ReasonAuthExpired)
			}
			return
		}
	}
	s.reauthorize()
}

// reauthorize drops the topics the caller may no longer read (removed from
// the project, environment deleted) and sends them in a Resync: the client's
// refetch then answers 404 and its resubscribe is denied. Access is otherwise
// checked only at subscribe, so without this a revoked member kept receiving
// the environment's events until they reconnected.
func (s *session) reauthorize() {
	s.mu.Lock()
	held := maps.Clone(s.topics)
	s.mu.Unlock()
	var lost, ext []string
	for t, sub := range held {
		if s.ctx.Err() != nil {
			return
		}
		if s.can(t) {
			continue
		}
		s.mu.Lock()
		mine := s.topics[t] == sub // not unsubscribed or resynced meanwhile
		if mine {
			delete(s.topics, t)
		}
		s.mu.Unlock()
		if mine {
			sub.Remove(t)
			lost = append(lost, t)
			ext = append(ext, s.external(t))
		}
	}
	if len(lost) == 0 {
		return
	}
	s.h.unref(lost)
	slices.Sort(ext)
	s.postFrame(&livev1.ServerFrame{Msg: &livev1.ServerFrame_Resync{Resync: &livev1.Resync{
		Topics: ext, HeadSeq: s.h.bus.HeadSeq(), Reason: ReasonForbidden,
	}}})
}

// enqueue never blocks: a full queue means the client cannot keep up.
func (s *session) enqueue(f *livev1.ServerFrame) bool {
	select {
	case s.out <- f:
		return true
	default:
		s.h.slow.Add(1)
		s.end(s.h.goodbye(ReasonSlowConsumer, setSlowRetry), ReasonSlowConsumer)
		return false
	}
}

func (s *session) writer() {
	defer s.loops.Done()
	var ka <-chan time.Time
	if s.stream {
		t := time.NewTicker(max(s.heartbeat/2, time.Millisecond))
		defer t.Stop()
		ka = t.C
	}
	last := time.Now()
	for {
		select { // a pending goodbye beats queued frames
		case <-s.quit:
			s.bye()
			return
		default:
		}
		var err error
		select {
		case f := <-s.out:
			err = s.write(func(ctx context.Context) error { return s.t.write(ctx, f) })
			last = time.Now()
		case <-ka:
			if time.Since(last) >= s.heartbeat/2 {
				err = s.write(s.t.keepalive)
				last = time.Now()
			}
		case <-s.quit:
			s.bye()
			return
		case <-s.ctx.Done():
			s.t.close("", false)
			return
		}
		if err != nil {
			s.end(nil, "write failed")
			s.t.close("write failed", false)
			return
		}
	}
}

func (s *session) write(fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(s.ctx, s.writeTimeout)
	defer cancel()
	return fn(ctx)
}

func (s *session) bye() {
	clean := true
	if gb := s.goodbye; gb != nil {
		clean = s.write(func(ctx context.Context) error {
			return s.t.write(ctx, &livev1.ServerFrame{Msg: &livev1.ServerFrame_Goodbye{Goodbye: gb}})
		}) == nil
	}
	s.t.close(s.reason, clean)
}
