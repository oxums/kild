// Package live serves live data: one WebSocket (GET /v1/live) carrying binary
// protobuf frames (proto/kild/live/v1/live.proto) with publish/subscribe, and
// the same data as HTTP streams (GET /v1/live/stream) in length-prefixed
// protobuf or Server-Sent Events.
//
// # WebSocket
//
// The server sends Hello first. The client sends ClientFrame messages:
// Subscribe{topics, from_seq}, Unsubscribe{topics}, Ping{client_time_ms}; any
// frame with ref != 0 is answered by an Ack with the same ref (denied topics in
// Ack.denied, ok=false only for malformed frames). Events arrive in Batch
// frames, one per live.flush.interval at most. The client pings every
// Hello.heartbeat_ms; after live.heartbeat.missed silent intervals the server
// closes. Resync{topics, head_seq, reason} means: refetch those topics over
// REST and subscribe again from head_seq; reason "forbidden" means access was
// revoked (rechecked every live.auth.recheck), so the resubscribe is denied.
// Goodbye{reason, retry_after_ms} ("shutdown", "auth_expired", "slow_consumer")
// precedes a server-side close.
//
// # HTTP streams
//
//	GET /v1/live/stream?topic=env.<id>&topic=user&fromSeq=<seq>
//	GET /v1/live/stream?topic=env.<id>,env.<id>.metrics&format=sse
//
// Accept: application/x-protobuf (or ?format=protobuf) streams ServerFrame
// messages, each prefixed by its length as a 4-byte big-endian integer: Hello,
// an Ack listing denied topics (only if any), Batch frames, Resync and Goodbye
// as on the WebSocket, and an empty Batch as keepalive when idle.
//
// Otherwise (text/event-stream, ?format=sse, or anything else) it is SSE: each
// event is `id: <seq>` (logged events only), `event: <kind>`, `data: <Event as
// protojson>`, except that a JSON payload is embedded as the object "payload"
// (a merge patch as "patch") instead of base64 bytes; control frames are events named hello, ack, resync and goodbye;
// `: ping` comments keep the stream open. A reconnecting EventSource sends
// Last-Event-ID, which resumes the stream.
//
// Errors before streaming starts are RFC 9457 problem JSON: 401 without a
// valid session or token, 400 for a malformed request, 403 if every topic is
// denied, 503 while the server shuts down.
//
// # Topics
//
// instance, audit (instance admins), workspace.<id>, project.<id>, env.<id>, env.<id>.metrics,
// env.<id>.wires, resource.<id>.logs, component.<id>, config.<scope>[.<id>],
// user (the caller's own; never another user's). Metrics and wires samples are
// produced only while someone is subscribed to that exact topic.
package live

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/events"
)

// Caller is the authenticated subject of a connection (auth.Principal implements it).
type Caller interface {
	UserID() string
	ExpiresAt() time.Time // zero = no expiry; at expiry the hub sends Goodbye{reason:"auth_expired"} and closes
}

// Producer makes ephemeral samples (metrics, wires) for topics it matches.
// The hub runs one goroutine per topic only while that exact topic has a
// subscriber: it samples at once, then every Interval(), and publishes each
// result with Bus.PublishEphemeral. The goroutine stops when the last
// subscriber leaves. Sample errors are logged (rate-limited) and panics are
// recovered; the loop goes on.
type Producer interface {
	Match(topic string) bool
	Interval() time.Duration
	Sample(ctx context.Context, topic string) (*domain.Event, error) // nil event = nothing this tick; empty Topic = the sampled topic
}

// Options configure a Hub. Bus and Authenticate are required.
type Options struct {
	Bus     *events.Bus
	Config  *config.Resolver // nil = defaults
	Version string           // Hello.server_version
	Logger  *slog.Logger     // nil = slog.Default()
	// Authenticate resolves the caller from the request (session cookie or Bearer token). Error → 401 problem JSON.
	Authenticate func(r *http.Request) (Caller, error)
	// Revalidate is called every live.auth.recheck; an error (session revoked,
	// user disabled) ends the connection with Goodbye{reason:"auth_expired"}. nil = never.
	// On the same tick every subscribed topic is authorized again (Resync{reason:"forbidden"}).
	Revalidate func(ctx context.Context, c Caller) error
	// Authorize decides read access to one topic, already mapped ("user" arrives
	// as "user.<id>"): at subscribe and again every live.auth.recheck. nil = only
	// the caller's own user topic.
	Authorize func(ctx context.Context, c Caller, topic string) bool
	// Visible filters single events of an authorized topic (admin-only kinds
	// on a shared topic). Called per delivered event, so it must be cheap. nil = all.
	Visible func(ctx context.Context, c Caller, ev *domain.Event) bool
	// OriginPatterns for cross-origin WebSockets (dev: Vite on another port). The request host is always allowed.
	OriginPatterns func() []string
	Producers      []Producer
	// Backfill returns events to send right after a successful subscribe, for
	// topics the event log does not keep (logs: "resource.<id>.logs"). fromSeq
	// is Subscribe.from_seq. nil = none.
	Backfill func(ctx context.Context, c Caller, topic string, fromSeq uint64) []domain.Event
}

// Goodbye reasons.
const (
	ReasonShutdown     = "shutdown"
	ReasonAuthExpired  = "auth_expired"
	ReasonSlowConsumer = "slow_consumer"
	ReasonMaxDuration  = "max_duration" // HTTP streams only (live.stream.max_duration)
)

// ReasonForbidden is the Resync reason for topics the caller may no longer
// read; they are dropped at the next live.auth.recheck.
const ReasonForbidden = "forbidden"

// Hub serves live connections. Make one with New.
type Hub struct {
	o   Options
	bus *events.Bus
	cfg *config.Resolver
	log *slog.Logger

	ctx    context.Context // cancelled when Shutdown gives up waiting: forces every connection closed
	cancel context.CancelFunc

	mu       sync.Mutex
	sessions map[*session]struct{}
	refs     map[string]int                // subscribers per internal topic, across connections and streams
	prods    map[string]context.CancelFunc // running producer per topic
	closing  bool

	wg   sync.WaitGroup // sessions
	pwg  sync.WaitGroup // producer goroutines
	slow atomic.Uint64
}

// New creates a Hub. It panics without a Bus or Authenticate (programming errors).
func New(o Options) *Hub {
	if o.Bus == nil || o.Authenticate == nil {
		panic("live: Options.Bus and Options.Authenticate are required")
	}
	if o.Config == nil {
		o.Config = config.NewResolver(nil, nil)
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Hub{
		o: o, bus: o.Bus, cfg: o.Config, log: o.Logger.With("component", "live"),
		ctx: ctx, cancel: cancel,
		sessions: map[*session]struct{}{}, refs: map[string]int{}, prods: map[string]context.CancelFunc{},
	}
}

// HubStats is a snapshot for the admin page.
type HubStats struct {
	Connections   int            `json:"connections"`   // open WebSockets
	Streams       int            `json:"streams"`       // open HTTP streams
	Topics        map[string]int `json:"topics"`        // subscribers per topic ("user.<id>" for user topics)
	Producers     []string       `json:"producers"`     // topics with a running sampler, sorted
	SlowConsumers uint64         `json:"slowConsumers"` // clients disconnected for falling behind, since start
}

// Stats returns current counts.
func (h *Hub) Stats() HubStats {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := HubStats{Topics: make(map[string]int, len(h.refs)), Producers: make([]string, 0, len(h.prods)), SlowConsumers: h.slow.Load()}
	for s := range h.sessions {
		if s.stream {
			st.Streams++
		} else {
			st.Connections++
		}
	}
	for t, n := range h.refs {
		st.Topics[t] = n
	}
	for t := range h.prods {
		st.Producers = append(st.Producers, t)
	}
	slices.Sort(st.Producers)
	return st
}

// Recheck has every connection do now what it does every live.auth.recheck: some sessions were just ended.
func (h *Hub) Recheck() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.sessions {
		select {
		case s.now <- struct{}{}:
		default:
		}
	}
}

// Shutdown sends Goodbye{reason:"shutdown"} to every connection and stream and
// closes them. It waits until all are gone or ctx ends; then it force-closes
// what is left and returns ctx.Err(). New connections get 503 from now on.
func (h *Hub) Shutdown(ctx context.Context) error {
	h.mu.Lock()
	h.closing = true
	list := make([]*session, 0, len(h.sessions))
	for s := range h.sessions {
		list = append(list, s)
	}
	h.mu.Unlock()
	gb := h.goodbye(ReasonShutdown, setShutdownRetry)
	for _, s := range list {
		s.end(gb, ReasonShutdown)
	}
	done := make(chan struct{})
	go func() {
		h.wg.Wait()
		h.pwg.Wait()
		close(done)
	}()
	select {
	case <-done:
		h.cancel()
		return nil
	case <-ctx.Done():
		h.cancel()
		return ctx.Err()
	}
}

func (h *Hub) register(s *session) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closing {
		return false
	}
	h.sessions[s] = struct{}{}
	h.wg.Add(1)
	return true
}

func (h *Hub) unregister(s *session) {
	h.mu.Lock()
	delete(h.sessions, s)
	h.mu.Unlock()
	h.wg.Done()
}

func (h *Hub) isClosing() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closing
}

// ---- topics ----

var configScopes = []string{
	string(config.ScopeInstance), string(config.ScopeWorkspace), string(config.ScopeProject),
	string(config.ScopeEnvironment), string(config.ScopeUser),
}

// validTopic checks t against the shapes in live.proto.
func validTopic(t string, maxLen int) bool {
	if t == "" || len(t) > maxLen {
		return false
	}
	p := strings.Split(t, ".")
	switch p[0] {
	case domain.TopicInstance, domain.TopicAudit, domain.TopicNodes, "user":
		return len(p) == 1
	case "workspace", "component":
		return len(p) == 2 && validID(p[1])
	case "project":
		return len(p) == 2 && validID(p[1]) || len(p) == 3 && validID(p[1]) && (p[2] == "automations" || p[2] == "issues" || p[2] == "workflows")
	case "env":
		return len(p) == 2 && validID(p[1]) || len(p) == 3 && validID(p[1]) && (p[2] == "metrics" || p[2] == "wires")
	case "resource":
		return len(p) == 3 && validID(p[1]) && p[2] == "logs"
	case "config":
		return (len(p) == 2 || len(p) == 3 && validID(p[2])) && slices.Contains(configScopes, p[1])
	}
	return false
}

func validID(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'; !ok {
			return false
		}
	}
	return true
}

// ref and unref count subscribers per topic and start or stop its producer.
func (h *Hub) ref(topics []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, t := range topics {
		h.refs[t]++
		if h.refs[t] == 1 && !h.closing {
			h.startProducerLocked(t)
		}
	}
}

func (h *Hub) unref(topics []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, t := range topics {
		if h.refs[t]--; h.refs[t] > 0 {
			continue
		}
		delete(h.refs, t)
		if stop := h.prods[t]; stop != nil {
			stop()
			delete(h.prods, t)
		}
	}
}

// ---- producers ----

func (h *Hub) startProducerLocked(topic string) {
	for _, p := range h.o.Producers {
		if !safeMatch(p, topic) {
			continue
		}
		ctx, cancel := context.WithCancel(h.ctx)
		h.prods[topic] = cancel
		h.pwg.Add(1)
		go h.runProducer(ctx, p, topic)
		return
	}
}

func safeMatch(p Producer, topic string) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	return p.Match(topic)
}

func (h *Hub) runProducer(ctx context.Context, p Producer, topic string) {
	defer h.pwg.Done()
	every := p.Interval()
	if every <= 0 {
		every = setProducerInterval.Get(h.cfg, config.Instance)
	}
	logEvery := setProducerErrLog.Get(h.cfg, config.Instance)
	var lastLog time.Time
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := h.sample(ctx, p, topic); err != nil && ctx.Err() == nil && time.Since(lastLog) >= logEvery {
			lastLog = time.Now()
			h.log.Warn("live sampler failed", "topic", topic, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (h *Hub) sample(ctx context.Context, p Producer, topic string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	ev, err := p.Sample(ctx, topic)
	if err != nil || ev == nil || ctx.Err() != nil {
		return err
	}
	e := *ev
	if e.Topic == "" {
		e.Topic = topic
	}
	h.bus.PublishEphemeral(e)
	return nil
}

// ---- HTTP helpers ----

func (h *Hub) authenticate(w http.ResponseWriter, r *http.Request) (Caller, bool) {
	if h.isClosing() {
		w.Header().Set("Retry-After", fmt.Sprint(max(1, setShutdownRetry.Get(h.cfg, config.Instance).Milliseconds()/1000)))
		writeProblem(w, http.StatusServiceUnavailable, "The server is shutting down; reconnect shortly.", nil)
		return nil, false
	}
	c, err := h.o.Authenticate(r)
	if err != nil || c == nil {
		detail := "Sign in or send an API token (Authorization: Bearer …)."
		if err != nil {
			detail = err.Error()
		}
		writeProblem(w, http.StatusUnauthorized, detail, nil)
		return nil, false
	}
	return c, true
}

// writeProblem writes an RFC 9457 problem document.
func writeProblem(w http.ResponseWriter, status int, detail string, extra map[string]any) {
	body := map[string]any{"type": "about:blank", "title": http.StatusText(status), "status": status, "detail": detail}
	for k, v := range extra {
		body[k] = v
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
