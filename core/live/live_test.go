package live

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/events"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	livev1 "github.com/lu2000luk/kild/gen/kild/live/v1"
)

var bg = context.Background()

const wait = 5 * time.Second

type fakeCaller struct {
	id  string
	exp time.Time
}

func (c fakeCaller) UserID() string       { return c.id }
func (c fakeCaller) ExpiresAt() time.Time { return c.exp }

type env struct {
	t   *testing.T
	st  store.Store
	bus *events.Bus
	hub *Hub
	srv *httptest.Server
}

// setup builds a store, bus, hub and server. Callers authenticate with the
// X-User header (X-Exp-Ms sets an expiry); topics containing "secret" are denied.
func setup(t *testing.T, settings map[string]any, mod func(*Options)) *env {
	t.Helper()
	file := map[string]any{"live.flush.interval": 5}
	for k, v := range settings {
		file[k] = v
	}
	cfg := config.NewResolver(config.NewMemStore(), file)
	st, err := sqlite.Open(bg, sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db"), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	bus, err := events.New(bg, st, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bus.Close)
	o := Options{
		Bus: bus, Config: cfg, Version: "test-1",
		Authenticate: func(r *http.Request) (Caller, error) {
			u := r.Header.Get("X-User")
			if u == "" {
				return nil, errors.New("no session")
			}
			c := fakeCaller{id: u}
			if ms, _ := strconv.ParseInt(r.Header.Get("X-Exp-Ms"), 10, 64); ms > 0 {
				c.exp = time.UnixMilli(ms)
			}
			return c, nil
		},
		Authorize: func(_ context.Context, _ Caller, topic string) bool { return !strings.Contains(topic, "secret") },
	}
	if mod != nil {
		mod(&o)
	}
	h := New(o)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/live", h.ServeWS)
	mux.HandleFunc("GET /v1/live/stream", h.ServeStream)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(bg, wait)
		defer cancel()
		if err := h.Shutdown(ctx); err != nil {
			t.Errorf("shutdown: %v", err)
		}
		if s := h.Stats(); s.Connections+s.Streams != 0 || len(s.Topics) != 0 || len(s.Producers) != 0 {
			t.Errorf("hub not empty after shutdown: %+v", s)
		}
	})
	return &env{t: t, st: st, bus: bus, hub: h, srv: srv}
}

// publish stores one logged event and returns its seq.
func (e *env) publish(topic string, v any) uint64 {
	e.t.Helper()
	if err := e.bus.Publish(bg, store.NewEvent(bg, topic, "test.n", "subj", v)); err != nil {
		e.t.Fatal(err)
	}
	return e.bus.HeadSeq()
}

type wsc struct {
	t *testing.T
	c *websocket.Conn
}

func (e *env) dial(user string, hdr ...string) *wsc {
	e.t.Helper()
	h := http.Header{"X-User": {user}}
	for i := 0; i+1 < len(hdr); i += 2 {
		h.Set(hdr[i], hdr[i+1])
	}
	ctx, cancel := context.WithTimeout(bg, wait)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(e.srv.URL, "http")+"/v1/live", &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		e.t.Fatal(err)
	}
	c.SetReadLimit(-1)
	e.t.Cleanup(func() { _ = c.CloseNow() })
	w := &wsc{t: e.t, c: c}
	if w.next().GetHello() == nil {
		e.t.Fatal("first frame is not Hello")
	}
	return w
}

func (w *wsc) read() (*livev1.ServerFrame, error) {
	ctx, cancel := context.WithTimeout(bg, wait)
	defer cancel()
	_, b, err := w.c.Read(ctx)
	if err != nil {
		return nil, err
	}
	var f livev1.ServerFrame
	return &f, proto.Unmarshal(b, &f)
}

func (w *wsc) next() *livev1.ServerFrame {
	w.t.Helper()
	f, err := w.read()
	if err != nil {
		w.t.Fatal(err)
	}
	return f
}

// until skips frames until ok matches one.
func (w *wsc) until(ok func(*livev1.ServerFrame) bool) *livev1.ServerFrame {
	w.t.Helper()
	for {
		if f := w.next(); ok(f) {
			return f
		}
	}
}

func (w *wsc) send(f *livev1.ClientFrame) {
	w.t.Helper()
	b, _ := proto.Marshal(f)
	if err := w.c.Write(bg, websocket.MessageBinary, b); err != nil {
		w.t.Fatal(err)
	}
}

func (w *wsc) sub(ref uint32, fromSeq uint64, topics ...string) *livev1.Ack {
	w.t.Helper()
	w.send(&livev1.ClientFrame{Ref: ref, Msg: &livev1.ClientFrame_Subscribe{Subscribe: &livev1.Subscribe{Topics: topics, FromSeq: fromSeq}}})
	return w.ack(ref)
}

func (w *wsc) ack(ref uint32) *livev1.Ack {
	w.t.Helper()
	return w.until(func(f *livev1.ServerFrame) bool { return f.GetAck() != nil && f.GetAck().Ref == ref }).GetAck()
}

// events collects n events from Batch frames.
func (w *wsc) events(n int) []*livev1.Event {
	w.t.Helper()
	var out []*livev1.Event
	for len(out) < n {
		if b := w.next().GetBatch(); b != nil {
			out = append(out, b.Events...)
		}
	}
	return out
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// closeStatus reads until the connection closes and returns the close frame.
func (w *wsc) closeErr() (websocket.CloseError, []*livev1.ServerFrame) {
	w.t.Helper()
	var frames []*livev1.ServerFrame
	for {
		f, err := w.read()
		if err != nil {
			var ce websocket.CloseError
			if !errors.As(err, &ce) {
				w.t.Fatalf("not a close: %v", err)
			}
			return ce, frames
		}
		frames = append(frames, f)
	}
}

func goodbyeOf(frames []*livev1.ServerFrame) *livev1.Goodbye {
	for _, f := range frames {
		if g := f.GetGoodbye(); g != nil {
			return g
		}
	}
	return nil
}

// ---- WebSocket ----

func TestHello(t *testing.T) {
	e := setup(t, map[string]any{"live.heartbeat.interval": 7000}, nil)
	seq := e.publish("env.a", 1)
	ctx, cancel := context.WithTimeout(bg, wait)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(e.srv.URL, "http")+"/v1/live", &websocket.DialOptions{HTTPHeader: http.Header{"X-User": {"u1"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	f := (&wsc{t: t, c: c}).next().GetHello()
	if f.GetServerVersion() != "test-1" || !strings.HasPrefix(f.GetConnectionId(), "lc_") || f.GetHeadSeq() != seq || f.GetHeartbeatMs() != 7000 {
		t.Fatalf("hello %+v", f)
	}
	// Unauthenticated: 401 problem JSON before the upgrade.
	_, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(e.srv.URL, "http")+"/v1/live", nil)
	if err == nil || resp == nil || resp.StatusCode != 401 || resp.Header.Get("Content-Type") != "application/problem+json" {
		t.Fatalf("want 401 problem, got %v %v", resp, err)
	}
}

func TestSubscribeDeliversBatches(t *testing.T) {
	e := setup(t, nil, nil)
	w := e.dial("u1")
	if a := w.sub(1, 0, "env.a"); !a.Ok || len(a.Denied) != 0 {
		t.Fatalf("ack %+v", a)
	}
	e.publish("env.other", 0)
	seq := e.publish("env.a", map[string]int{"n": 42})
	ev := w.events(1)[0]
	if ev.Seq != seq || ev.Topic != "env.a" || ev.Kind != "test.n" || ev.Id != "subj" || string(ev.GetJson()) != `{"n":42}` || ev.TimeMs == 0 {
		t.Fatalf("event %+v", ev)
	}
	if got := e.hub.Stats(); got.Connections != 1 || got.Topics["env.a"] != 1 {
		t.Fatalf("stats %+v", got)
	}
}

func TestDeniedAndMalformed(t *testing.T) {
	e := setup(t, map[string]any{"live.connection.max_topics": 2}, nil)
	w := e.dial("u1")
	a := w.sub(1, 0, "env.secret", "bogus", "env.a", "env.a", "user.u2", "project", "project.p.other", "project.p", "workspace.w")
	if !a.Ok || !slices.Equal(a.Denied, []string{"env.secret", "bogus", "user.u2", "project", "project.p.other", "workspace.w"}) {
		t.Fatalf("ack %+v", a) // workspace.w is past max_topics (env.a, project.p)
	}
	w.send(&livev1.ClientFrame{Ref: 2, Msg: &livev1.ClientFrame_Subscribe{Subscribe: &livev1.Subscribe{}}})
	if a := w.ack(2); a.Ok || a.Error == "" {
		t.Fatalf("empty subscribe: %+v", a)
	}
	w.send(&livev1.ClientFrame{Ref: 3})
	if a := w.ack(3); a.Ok {
		t.Fatalf("empty frame: %+v", a)
	}
	if err := w.c.Write(bg, websocket.MessageBinary, []byte{0xff, 0xff}); err != nil {
		t.Fatal(err)
	}
	if a := w.ack(0); a.Ok || !strings.Contains(a.Error, "malformed") {
		t.Fatalf("garbage: %+v", a)
	}
}

func TestUserTopicIsMapped(t *testing.T) {
	e := setup(t, nil, nil)
	w := e.dial("u1")
	if a := w.sub(1, 0, "user"); !a.Ok || len(a.Denied) != 0 {
		t.Fatalf("ack %+v", a)
	}
	e.publish(domain.TopicUser("u2"), "not mine")
	e.publish(domain.TopicUser("u1"), "mine")
	ev := w.events(1)[0]
	if ev.Topic != "user" || string(ev.GetJson()) != `"mine"` {
		t.Fatalf("event %+v", ev)
	}
	if e.hub.Stats().Topics["user.u1"] != 1 {
		t.Fatalf("stats %+v", e.hub.Stats())
	}
}

func TestUserConfigTopicIsMapped(t *testing.T) {
	e := setup(t, nil, nil)
	w := e.dial("u1")
	if a := w.sub(1, 0, "config.user"); !a.Ok || len(a.Denied) != 0 {
		t.Fatalf("ack %+v", a)
	}
	e.publish(domain.TopicConfig("user", "u2"), "not mine")
	e.publish(domain.TopicConfig("user", "u1"), "mine")
	ev := w.events(1)[0]
	if ev.Topic != "config.user" || string(ev.GetJson()) != `"mine"` {
		t.Fatalf("event %+v", ev)
	}
}

func TestUnsubscribeStopsDelivery(t *testing.T) {
	e := setup(t, nil, nil)
	w := e.dial("u1")
	w.sub(1, 0, "env.a", "env.b")
	w.send(&livev1.ClientFrame{Ref: 2, Msg: &livev1.ClientFrame_Unsubscribe{Unsubscribe: &livev1.Unsubscribe{Topics: []string{"env.a"}}}})
	if a := w.ack(2); !a.Ok {
		t.Fatalf("ack %+v", a)
	}
	e.publish("env.a", 1)
	seq := e.publish("env.b", 2)
	if ev := w.events(1); len(ev) != 1 || ev[0].Seq != seq {
		t.Fatalf("events %+v", ev)
	}
	if _, ok := e.hub.Stats().Topics["env.a"]; ok {
		t.Fatal("env.a still counted")
	}
}

func TestResumeFromSeq(t *testing.T) {
	e := setup(t, nil, nil)
	first := e.publish("env.a", 1)
	e.publish("env.b", 2)
	e.publish("env.a", 3)
	last := e.publish("env.a", 4)
	w := e.dial("u1")
	w.sub(1, first, "env.a")
	ev := w.events(2)
	if ev[0].Seq != first+2 || ev[1].Seq != last {
		t.Fatalf("replayed %d,%d want %d,%d", ev[0].Seq, ev[1].Seq, first+2, last)
	}
	live := e.publish("env.a", 5) // and it is live afterwards
	if ev := w.events(1); ev[0].Seq != live {
		t.Fatalf("live %+v", ev)
	}
	// A live subscribe's Ack names its resume point: it hears every event after it.
	if a := w.sub(2, 0, "env.b"); a.HeadSeq != live {
		t.Fatalf("ack head_seq %d, want %d", a.HeadSeq, live)
	}
}

func TestResyncOnGap(t *testing.T) {
	e := setup(t, nil, nil)
	for i := range 5 {
		e.publish("env.a", i)
	}
	if _, err := e.st.PruneEvents(bg, time.Now().Add(time.Hour), 2); err != nil {
		t.Fatal(err)
	}
	w := e.dial("u1")
	w.sub(1, 1, "env.a")
	r := w.until(func(f *livev1.ServerFrame) bool { return f.GetResync() != nil }).GetResync()
	if r.Reason != events.ReasonGap || !slices.Equal(r.Topics, []string{"env.a"}) || r.HeadSeq != e.bus.HeadSeq() {
		t.Fatalf("resync %+v", r)
	}
	eventually(t, "topic released", func() bool { return e.hub.Stats().Topics["env.a"] == 0 })
	// The client resubscribes from head_seq and is live again.
	if a := w.sub(2, r.HeadSeq, "env.a"); !a.Ok || len(a.Denied) != 0 {
		t.Fatalf("resubscribe %+v", a)
	}
	seq := e.publish("env.a", 9)
	if ev := w.events(1); ev[0].Seq != seq {
		t.Fatalf("after resync %+v", ev)
	}
}

func TestResyncOnBusSlowConsumer(t *testing.T) {
	release := make(chan struct{})
	e := setup(t, map[string]any{"events.subscriber.buffer": 16}, func(o *Options) {
		// Backfill runs before the connection starts draining its bus
		// subscription, so holding it here lets the bus buffer overflow.
		o.Backfill = func(_ context.Context, _ Caller, topic string, _ uint64) []domain.Event {
			if topic == "env.slow" {
				<-release
			}
			return nil
		}
	})
	w := e.dial("u1")
	w.send(&livev1.ClientFrame{Ref: 1, Msg: &livev1.ClientFrame_Subscribe{Subscribe: &livev1.Subscribe{Topics: []string{"env.slow"}}}})
	w.ack(1)
	evs := make([]domain.Event, 20)
	for i := range evs {
		evs[i] = store.NewEvent(bg, "env.slow", "test.n", fmt.Sprint(i), i)
	}
	if err := e.bus.Publish(bg, evs...); err != nil {
		t.Fatal(err)
	}
	close(release)
	n := 0
	r := w.until(func(f *livev1.ServerFrame) bool {
		n += len(f.GetBatch().GetEvents())
		return f.GetResync() != nil
	}).GetResync()
	if r.Reason != events.ReasonSlowConsumer || r.Topics[0] != "env.slow" || n != 16 {
		t.Fatalf("resync %+v after %d events", r, n)
	}
}

// bigProducer floods a topic with 1 MiB samples.
type bigProducer struct{ sample *livev1.LogLines }

func (bigProducer) Match(t string) bool     { return t == "env.big.metrics" }
func (bigProducer) Interval() time.Duration { return time.Millisecond }
func (p bigProducer) Sample(context.Context, string) (*domain.Event, error) {
	return &domain.Event{Kind: "logs", Data: p.sample}, nil
}

func TestSlowClientGetsGoodbye(t *testing.T) {
	p := bigProducer{&livev1.LogLines{Lines: []*livev1.LogLine{{Text: strings.Repeat("x", 1<<20)}}}}
	e := setup(t, map[string]any{"live.connection.queue": 4, "live.goodbye.slow_retry_after": 1234},
		func(o *Options) { o.Producers = []Producer{p} })
	w := e.dial("u1")
	w.sub(1, 0, "env.big.metrics")
	// Stop reading: the server's writer blocks, its queue fills, and the hub drops the client.
	eventually(t, "slow consumer", func() bool { return e.hub.Stats().SlowConsumers >= 1 })
	ce, frames := w.closeErr()
	g := goodbyeOf(frames)
	if g == nil || g.Reason != ReasonSlowConsumer || g.RetryAfterMs != 1234 || ce.Code != websocket.StatusNormalClosure || ce.Reason != ReasonSlowConsumer {
		t.Fatalf("goodbye %+v close %+v", g, ce)
	}
	eventually(t, "producer stopped", func() bool { return len(e.hub.Stats().Producers) == 0 })
}

func TestHeartbeatTimeoutAndPing(t *testing.T) {
	e := setup(t, map[string]any{"live.heartbeat.interval": 500, "live.heartbeat.missed": 1}, nil)
	w := e.dial("u1")
	before := time.Now().UnixMilli()
	w.send(&livev1.ClientFrame{Ref: 7, Msg: &livev1.ClientFrame_Ping{Ping: &livev1.Ping{ClientTimeMs: 123}}})
	p := w.until(func(f *livev1.ServerFrame) bool { return f.GetPong() != nil }).GetPong()
	if p.ClientTimeMs != 123 || p.ServerTimeMs < before {
		t.Fatalf("pong %+v", p)
	}
	if a := w.ack(7); !a.Ok {
		t.Fatalf("ack %+v", a)
	}
	start := time.Now()
	ce, _ := w.closeErr() // silent from here on
	if ce.Reason != "heartbeat timeout" || time.Since(start) < 400*time.Millisecond {
		t.Fatalf("close %+v after %v", ce, time.Since(start))
	}
}

// countingProducer samples metrics; its first call panics and its second fails.
type countingProducer struct{ calls atomic.Int64 }

func (*countingProducer) Match(t string) bool     { return strings.HasSuffix(t, ".metrics") }
func (*countingProducer) Interval() time.Duration { return 2 * time.Millisecond }
func (p *countingProducer) Sample(_ context.Context, topic string) (*domain.Event, error) {
	switch p.calls.Add(1) {
	case 1:
		panic("boom")
	case 2:
		return nil, errors.New("sampler down")
	}
	return &domain.Event{Kind: "metrics", SubjectID: topic, Data: &livev1.MetricsSample{Resources: []*livev1.ResourceMetrics{{ResourceId: "r1", Cpu: 0.5}}}}, nil
}

func TestProducerRunsOnlyWhileWatched(t *testing.T) {
	p := &countingProducer{}
	e := setup(t, nil, func(o *Options) { o.Producers = []Producer{p} })
	a, b := e.dial("u1"), e.dial("u2")
	time.Sleep(20 * time.Millisecond)
	if p.calls.Load() != 0 || len(e.hub.Stats().Producers) != 0 {
		t.Fatal("producer ran with nobody watching")
	}
	a.sub(1, 0, "env.p.metrics")
	b.sub(1, 0, "env.p.metrics")
	ev := a.events(1)[0] // survives the panic and the error
	if ev.Seq != 0 || ev.Topic != "env.p.metrics" || ev.GetMetrics().GetResources()[0].GetResourceId() != "r1" {
		t.Fatalf("sample %+v", ev)
	}
	if s := e.hub.Stats(); !slices.Equal(s.Producers, []string{"env.p.metrics"}) || s.Topics["env.p.metrics"] != 2 {
		t.Fatalf("stats %+v", s)
	}
	a.send(&livev1.ClientFrame{Ref: 2, Msg: &livev1.ClientFrame_Unsubscribe{Unsubscribe: &livev1.Unsubscribe{Topics: []string{"env.p.metrics"}}}})
	a.ack(2)
	if len(e.hub.Stats().Producers) != 1 {
		t.Fatal("producer stopped while b still watches")
	}
	_ = b.c.Close(websocket.StatusNormalClosure, "")
	eventually(t, "producer stopped", func() bool { return len(e.hub.Stats().Producers) == 0 })
	time.Sleep(10 * time.Millisecond)
	n := p.calls.Load()
	time.Sleep(30 * time.Millisecond)
	if p.calls.Load() != n {
		t.Fatal("producer still sampling")
	}
}

func TestAuthExpiry(t *testing.T) {
	var revoked atomic.Bool
	e := setup(t, map[string]any{"live.auth.recheck": 20}, func(o *Options) {
		o.Revalidate = func(_ context.Context, c Caller) error {
			if revoked.Load() && c.UserID() == "u2" {
				return errors.New("session revoked")
			}
			return nil
		}
	})
	exp := e.dial("u1", "X-Exp-Ms", fmt.Sprint(time.Now().Add(200*time.Millisecond).UnixMilli()))
	ce, frames := exp.closeErr()
	if g := goodbyeOf(frames); g == nil || g.Reason != ReasonAuthExpired || ce.Reason != ReasonAuthExpired {
		t.Fatalf("expiry: goodbye %+v close %+v", g, ce)
	}
	rev := e.dial("u2")
	time.Sleep(50 * time.Millisecond) // a few rechecks pass
	revoked.Store(true)
	ce, frames = rev.closeErr()
	if g := goodbyeOf(frames); g == nil || g.Reason != ReasonAuthExpired || ce.Reason != ReasonAuthExpired {
		t.Fatalf("revoked: goodbye %+v close %+v", g, ce)
	}
}

// Access is checked again on every recheck: a revoked topic is dropped with a
// Resync{forbidden} and its events stop, while the others keep flowing.
func TestRevokedTopicsAreDropped(t *testing.T) {
	var revoked atomic.Bool
	e := setup(t, map[string]any{"live.auth.recheck": 20}, func(o *Options) {
		o.Authorize = func(_ context.Context, _ Caller, topic string) bool { return topic != "env.a" || !revoked.Load() }
	})
	w := e.dial("u1")
	w.sub(1, 0, "env.a", "env.b")
	revoked.Store(true)
	r := w.until(func(f *livev1.ServerFrame) bool { return f.GetResync() != nil }).GetResync()
	if !slices.Equal(r.Topics, []string{"env.a"}) || r.Reason != ReasonForbidden {
		t.Fatalf("resync %+v", r)
	}
	if _, ok := e.hub.Stats().Topics["env.a"]; ok {
		t.Fatal("env.a still counted")
	}
	e.publish("env.a", 1)
	b := e.publish("env.b", 2)
	if got := w.events(1); got[0].Topic != "env.b" || got[0].Seq != b {
		t.Fatalf("after revoke got %+v", got)
	}
}

func TestShutdownSaysGoodbye(t *testing.T) {
	e := setup(t, map[string]any{"live.goodbye.shutdown_retry_after": 777}, nil)
	w := e.dial("u1")
	w.sub(1, 0, "env.a")
	resp, r := e.openStream(t, "topic=env.a", "")
	defer func() { _ = resp.Body.Close() }()
	if ev := r.next(); ev.name != "hello" {
		t.Fatalf("stream starts with %+v", ev)
	}
	eventually(t, "both registered", func() bool { s := e.hub.Stats(); return s.Connections == 1 && s.Streams == 1 })
	type closed struct {
		ce     websocket.CloseError
		frames []*livev1.ServerFrame
	}
	wsDone := make(chan closed, 1)
	go func() { // clients keep reading, so the close handshake completes
		ce, frames := w.closeErr()
		wsDone <- closed{ce, frames}
	}()
	ctx, cancel := context.WithTimeout(bg, wait)
	defer cancel()
	if err := e.hub.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	c := <-wsDone
	if g := goodbyeOf(c.frames); g == nil || g.Reason != ReasonShutdown || g.RetryAfterMs != 777 || c.ce.Reason != ReasonShutdown {
		t.Fatalf("goodbye %+v close %+v", g, c.ce)
	}
	if ev := r.next(); ev.name != "goodbye" || !strings.Contains(ev.data, `"shutdown"`) {
		t.Fatalf("stream goodbye %+v", ev)
	}
	// New connections are refused.
	req, _ := http.NewRequest("GET", e.srv.URL+"/v1/live/stream?topic=env.a", nil)
	req.Header.Set("X-User", "u1")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 503 {
		t.Fatalf("after shutdown: %d", res.StatusCode)
	}
}

func TestBusCloseIsShutdownGoodbye(t *testing.T) {
	e := setup(t, nil, nil)
	w := e.dial("u1")
	w.sub(1, 0, "env.a")
	e.bus.Close()
	ce, frames := w.closeErr()
	if g := goodbyeOf(frames); g == nil || g.Reason != ReasonShutdown || ce.Reason != ReasonShutdown {
		t.Fatalf("goodbye %+v close %+v", g, ce)
	}
}

// Options.Visible drops single events of an allowed topic.
func TestVisibleFiltersEvents(t *testing.T) {
	e := setup(t, nil, func(o *Options) {
		o.Visible = func(_ context.Context, c Caller, ev *domain.Event) bool {
			return c.UserID() == "admin" || ev.SubjectID != "hidden"
		}
	})
	resp, r := e.openStream(t, "topic=instance", "")
	defer func() { _ = resp.Body.Close() }()
	aresp, ar := e.openStream(t, "topic=instance", "", "X-User", "admin")
	defer func() { _ = aresp.Body.Close() }()
	r.next()
	ar.next() // hello
	if err := e.bus.Publish(bg, store.NewEvent(bg, "instance", "component.state", "hidden", 1)); err != nil {
		t.Fatal(err)
	}
	shown := e.publish("instance", 2)
	if ev := r.next(); ev.id != strconv.FormatUint(shown, 10) {
		t.Fatalf("user got %+v, want only seq %d", ev, shown)
	}
	if ev := ar.next(); ev.name != "component.state" {
		t.Fatalf("admin got %+v", ev)
	}
}
