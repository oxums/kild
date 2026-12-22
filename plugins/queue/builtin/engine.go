// Package builtin is q/builtin (D207, D251): queues kept in per-project
// SQLite files (core/projdb, D202), one file per queue, never in the system
// database. The core runs one Engine over its own projdb.Manager for every
// queue resource bound to the built-in store; the q/builtin component runs the
// same Engine over its state directory, which is what the conformance suite
// drives.
//
// Delivery is at least once. A pull leases messages in one write transaction
// on the file's single writer: messages in flight whose lease ran out on their
// last attempt move to the dead letters, then the due heads are claimed with a
// receipt drawn per delivery and visible_at pushed out by the visibility
// timeout (Amazon SQS's model [sqs-vt]). An ack deletes the message only with
// the receipt of its current delivery; an earlier one is stale. A nack makes
// it visible again after a delay (exponential backoff when the consumer gives
// none) or moves it to the dead letters on its last attempt.
//
// Ordering key: every message carries head = 1 when it is the oldest live
// (ready or in flight) message of its group, or has no group. Pulls claim
// heads only, so one message per group is in flight and a group goes in
// publish order; a dead or acked head hands head to the next one (Amazon SQS
// FIFO's message groups [sqs-fifo], one in flight per group rather than a
// batch per group). Deduplication ids are kept for the queue's window and
// answer the first message's id.
//
// Counters (ready, in flight, dead and running totals) change in the same
// transactions as the messages, so Stats never scans. Publishes that arrive
// while one is being written are written together in the next transaction
// (a group commit), with synchronous FULL when queue.builtin.sync says so.
package builtin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/projdb"
	queuev1 "github.com/lu2000luk/kild/gen/kild/queue/v1"
	"github.com/lu2000luk/kild/gen/kild/queue/v1/queuev1connect"
)

// File is the projdb schema family: a queue lives in "queue_<suffix>.db".
const File = "queue"

var group = config.GroupOf("Queues")

// Settings of the built-in store.
var (
	SetSync = config.NewEnum("queue.builtin.sync", "full", []string{"full", "normal"}, group, config.In(config.ScopeInstance),
		config.Desc("Built-in queue durability", "full: a publish is synced to disk before it is acknowledged, so it survives a power cut. normal: synced at checkpoints only, faster, and a power cut may lose the last publishes (never corrupts the file)."))
	SetFileMax = config.NewInt("queue.file.max_bytes", 2<<30, config.UnitOf("bytes"), config.Range(1<<20, 1<<40), group, config.In(config.ScopeInstance),
		config.Desc("Built-in queue size limit", "Largest one built-in queue's file may grow. Past it, publishes are refused (507) while pulls, acks and purges still work: drain or purge the queue, or raise this."))
	SetFileReserve = config.NewInt("queue.file.reserve_percent", 5, config.UnitOf("%"), config.Range(1, 50), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Room kept for leases", "Share of queue.file.max_bytes that publishes may not use, so pulls and acks on a full queue still have room to write."))
	SetPollEvery = config.NewDuration("queue.builtin.poll", time.Second, config.UnitOf("ms"), config.Range(10, 60_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Long poll recheck", "How often a waiting pull looks again for messages whose delay or lease ended. A publish wakes waiting pulls at once."))
	SetPurgeBatch = config.NewInt("queue.builtin.purge_batch", 10_000, config.Range(100, 1_000_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Purge batch", "Messages a purge or requeue changes per transaction, so a large purge never holds the queue's writer for long."))
	SetFieldMax = config.NewInt("queue.message.key_max_bytes", 128, config.UnitOf("bytes"), config.Range(1, 1024), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Longest ordering key or deduplication id", "Longer ordering keys and deduplication ids are refused."))
)

// Message states (queue.v1 State).
const (
	ready    = int32(queuev1.State_STATE_READY)
	inflight = int32(queuev1.State_STATE_INFLIGHT)
	dead     = int32(queuev1.State_STATE_DEAD)
)

func init() {
	projdb.Register(projdb.Schema{Name: File, Family: true,
		Options: func(cfg *config.Resolver) projdb.FileOptions {
			return projdb.FileOptions{MaxBytes: int64(SetFileMax.Get(cfg, config.Instance)), MaxBytesSetting: SetFileMax.Key,
				Synchronous: strings.ToUpper(SetSync.Get(cfg, config.Instance))}
		},
		Migrations: []string{
			// 1: messages, deduplication ids, counters, settings. Never edit: add a step.
			`CREATE TABLE messages (
				seq          INTEGER PRIMARY KEY AUTOINCREMENT, -- never reused, so an old receipt never matches a new message
				id           TEXT    NOT NULL UNIQUE,
				state        INTEGER NOT NULL,                  -- 1 ready, 2 in flight, 3 dead
				head         INTEGER NOT NULL DEFAULT 1,        -- the oldest live message of its group, or no group
				body         BLOB    NOT NULL,
				content_type TEXT    NOT NULL DEFAULT '',
				grp          TEXT    NOT NULL DEFAULT '',
				dedup        TEXT    NOT NULL DEFAULT '',
				attempts     INTEGER NOT NULL DEFAULT 0,
				max_attempts INTEGER NOT NULL,
				receipt      TEXT    NOT NULL DEFAULT '',
				visible_at   INTEGER NOT NULL,                  -- unix ms
				created_at   INTEGER NOT NULL,
				last_error   TEXT    NOT NULL DEFAULT ''
			);
			CREATE INDEX messages_due ON messages (head, state, visible_at, seq);
			CREATE INDEX messages_state ON messages (state, seq);
			CREATE INDEX messages_group ON messages (grp, state, seq) WHERE grp <> '';
			CREATE TABLE dedup (id TEXT PRIMARY KEY, msg TEXT NOT NULL, expires_at INTEGER NOT NULL) WITHOUT ROWID;
			CREATE INDEX dedup_expiry ON dedup (expires_at);
			CREATE TABLE counters (k TEXT PRIMARY KEY, v INTEGER NOT NULL) WITHOUT ROWID;
			INSERT INTO counters (k, v) VALUES ('ready', 0), ('inflight', 0), ('dead', 0), ('published', 0), ('acked', 0), ('nacked', 0), ('dead_lettered', 0);
			CREATE TABLE meta (k TEXT PRIMARY KEY, v BLOB NOT NULL) WITHOUT ROWID;`,
			// 2: message attributes (EncodeAttrs) and the first delivery (D315).
			`ALTER TABLE messages ADD COLUMN attrs BLOB;
			ALTER TABLE messages ADD COLUMN first_received_at INTEGER NOT NULL DEFAULT 0;`,
		}})
}

// Defaults are the settings a queue gets for what Ensure leaves at zero.
var Defaults = &queuev1.Settings{VisibilityMs: 30_000, MaxAttempts: 5, RetryBaseMs: 1000, RetryMaxMs: 300_000, DedupWindowMs: 300_000, MaxBodyBytes: 256 << 10}

// Engine serves kild.queue.v1 over projdb files.
type Engine struct {
	queuev1connect.UnimplementedQueueServiceHandler
	db    *projdb.Manager
	cfg   *config.Resolver
	Now   func() time.Time // tests move the clock; nil: time.Now
	store string

	mu sync.Mutex
	qs map[string]*queue
}

// NewEngine makes an Engine over db. store names it in Capabilities ("builtin", "fake").
func NewEngine(db *projdb.Manager, cfg *config.Resolver, store string) *Engine {
	if cfg == nil {
		cfg = config.NewResolver(nil, nil)
	}
	if store == "" {
		store = "builtin"
	}
	return &Engine{db: db, cfg: cfg, store: store, qs: map[string]*queue{}}
}

var _ queuev1connect.QueueServiceHandler = (*Engine)(nil)

type queue struct {
	project, file string
	settings      *queuev1.Settings

	wmu  sync.Mutex
	wake chan struct{} // closed when messages may have become visible

	pmu     sync.Mutex
	pending []*pubReq
	leading bool
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *Engine) ms() int64 { return e.now().UnixMilli() }

var (
	projectRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	suffixRe  = regexp.MustCompile(`^[a-z0-9]{1,26}$`)
)

// FileName is the projdb file of a queue resource: "queue_" and the id's
// lowercase ULID part, or a hash of the id when it has none.
func FileName(id string) string {
	tail := id
	if i := strings.LastIndexByte(id, '_'); i >= 0 {
		tail = id[i+1:]
	}
	if !suffixRe.MatchString(tail) {
		h := sha256.Sum256([]byte(id))
		tail = hex.EncodeToString(h[:13])
	}
	return File + "_" + tail
}

func split(name string) (project, file string, err error) {
	project, id, ok := strings.Cut(name, "/")
	if !ok || !projectRe.MatchString(project) || id == "" {
		return "", "", connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("queue name %q: use <project id>/<queue id>", name))
	}
	return project, FileName(id), nil
}

// q finds a queue; create makes its file (Ensure), else a missing one is NotFound.
func (e *Engine) q(name string, create bool) (*queue, error) {
	e.mu.Lock()
	q := e.qs[name]
	e.mu.Unlock()
	if q != nil {
		return q, nil
	}
	project, file, err := split(name)
	if err != nil {
		return nil, err
	}
	if !create && !e.db.Exists(project, file) {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("queue %s does not exist: apply the change that adds it, or check the queue id", name))
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if q = e.qs[name]; q == nil {
		q = &queue{project: project, file: file, wake: make(chan struct{})}
		e.qs[name] = q
	}
	return q, nil
}

func (e *Engine) write(ctx context.Context, q *queue, fn func(tx *sql.Tx) error) error {
	return mapErr(e.db.Write(ctx, q.project, q.file, fn))
}

func (e *Engine) read(ctx context.Context, q *queue, fn func(r projdb.Querier) error) error {
	return mapErr(e.db.Read(ctx, q.project, q.file, fn))
}

// errStale is a receipt from an earlier delivery.
var errStale = errors.New("stale receipt")

func mapErr(err error) error {
	var ce *connect.Error
	switch {
	case err == nil, errors.As(err, &ce):
		return err
	case errors.Is(err, projdb.ErrFull):
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("the queue is full: %w. Pulls, acks and purges still work: drain or purge it to make room", err))
	case errors.Is(err, projdb.ErrCorrupt), errors.Is(err, projdb.ErrClosed):
		return connect.NewError(connect.CodeUnavailable, err)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeCanceled, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}

// settings are the queue's stored settings (cached), defaults filled in.
func (e *Engine) settings(ctx context.Context, q *queue) (*queuev1.Settings, error) {
	q.wmu.Lock()
	s := q.settings
	q.wmu.Unlock()
	if s != nil {
		return s, nil
	}
	var raw []byte
	err := e.read(ctx, q, func(r projdb.Querier) error {
		err := r.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = 'settings'`).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	s = &queuev1.Settings{}
	if len(raw) > 0 {
		if err := protojson.Unmarshal(raw, s); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("read the queue's settings: %w", err))
		}
	}
	s = withDefaults(s)
	q.wmu.Lock()
	q.settings = s
	q.wmu.Unlock()
	return s, nil
}

func withDefaults(s *queuev1.Settings) *queuev1.Settings {
	out := &queuev1.Settings{VisibilityMs: s.GetVisibilityMs(), MaxAttempts: s.GetMaxAttempts(), RetryBaseMs: s.GetRetryBaseMs(), RetryMaxMs: s.GetRetryMaxMs(),
		DelayMs: s.GetDelayMs(), DedupWindowMs: s.GetDedupWindowMs(), MaxBodyBytes: s.GetMaxBodyBytes(), MaxQueueBytes: s.GetMaxQueueBytes()}
	if out.VisibilityMs == 0 {
		out.VisibilityMs = Defaults.VisibilityMs
	}
	if out.MaxAttempts == 0 {
		out.MaxAttempts = Defaults.MaxAttempts
	}
	if out.RetryBaseMs == 0 {
		out.RetryBaseMs = Defaults.RetryBaseMs
	}
	if out.RetryMaxMs == 0 {
		out.RetryMaxMs = Defaults.RetryMaxMs
	}
	if out.DedupWindowMs == 0 {
		out.DedupWindowMs = Defaults.DedupWindowMs
	}
	if out.MaxBodyBytes == 0 {
		out.MaxBodyBytes = Defaults.MaxBodyBytes
	}
	return out
}

// Backoff is the delay before the next delivery after attempts deliveries:
// base * 2^(attempts-1), capped at maxDelay.
func Backoff(base, maxDelay time.Duration, attempts int) time.Duration {
	d := float64(base) * math.Pow(2, float64(min(max(attempts, 1)-1, 40)))
	if d > float64(maxDelay) {
		return maxDelay
	}
	return time.Duration(d)
}

func (e *Engine) notify(q *queue) {
	q.wmu.Lock()
	close(q.wake)
	q.wake = make(chan struct{})
	q.wmu.Unlock()
}

func (e *Engine) waitCh(q *queue) <-chan struct{} {
	q.wmu.Lock()
	defer q.wmu.Unlock()
	return q.wake
}

// Wait returns a channel closed when queue name gets a message or a lease
// ends early (ack, nack, requeue), or nil when it does not exist: in-process
// consumers (the core's function triggers) sleep on it between pulls.
func (e *Engine) Wait(name string) <-chan struct{} {
	q, err := e.q(name, false)
	if err != nil {
		return nil
	}
	return e.waitCh(q)
}

func counter(ctx context.Context, tx *sql.Tx, deltas map[string]int64) error {
	for k, d := range deltas {
		if d == 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE counters SET v = v + ? WHERE k = ?`, d, k); err != nil {
			return err
		}
	}
	return nil
}

// fixHead makes the oldest live message of a group its head, and no other.
func fixHead(ctx context.Context, tx *sql.Tx, grp string) error {
	if grp == "" {
		return nil
	}
	var first sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MIN(s) FROM (
			SELECT MIN(seq) AS s FROM messages WHERE grp = ? AND state = 1
			UNION ALL SELECT MIN(seq) FROM messages WHERE grp = ? AND state = 2)`, grp, grp).Scan(&first); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET head = 0 WHERE grp = ? AND state IN (1, 2) AND head = 1 AND seq <> ?`, grp, first.Int64); err != nil {
		return err
	}
	if first.Valid {
		_, err := tx.ExecContext(ctx, `UPDATE messages SET head = 1 WHERE seq = ? AND head = 0`, first.Int64)
		return err
	}
	return nil
}

func newReceipt(seq int64) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return strconv.FormatInt(seq, 36) + "." + hex.EncodeToString(b[:])
}

func receiptSeq(r string) (int64, bool) {
	s, _, ok := strings.Cut(r, ".")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 36, 64)
	return n, err == nil && n > 0
}

const msgCols = `seq, id, state, body, content_type, grp, dedup, attempts, max_attempts, receipt, visible_at, created_at, last_error, attrs, first_received_at`

type scanner interface{ Scan(...any) error }

func scanMsg(r scanner) (*queuev1.Message, error) {
	var m queuev1.Message
	var state int32
	var seq int64
	var attrs []byte
	err := r.Scan(&seq, &m.Id, &state, &m.Body, &m.ContentType, &m.Group, &m.DedupId, &m.Attempts, &m.MaxAttempts, &m.Receipt, &m.VisibleAtMs, &m.CreatedAtMs, &m.LastError,
		&attrs, &m.FirstReceivedAtMs)
	if err == nil {
		m.Attributes, err = DecodeAttrs(attrs)
	}
	m.State, m.Seq = queuev1.State(state), uint64(seq) //nolint:gosec // seq is positive
	if m.Body == nil {
		m.Body = []byte{}
	}
	return &m, err
}

// Size is what a message counts towards max_body_bytes: its body and its
// attributes' names, types and values, as SQS counts them.
func Size(m *queuev1.OutMessage) int {
	n := len(m.Body)
	for name, a := range m.Attributes {
		n += len(name) + len(a.GetType()) + len(a.GetValue())
	}
	return n
}

// EncodeAttrs is how stores keep a message's attributes (nil for none).
func EncodeAttrs(attrs map[string]*queuev1.Attribute) []byte {
	if len(attrs) == 0 {
		return nil
	}
	b, _ := proto.Marshal(&queuev1.OutMessage{Attributes: attrs}) // cannot fail: names are UTF-8 already
	return b
}

// DecodeAttrs reads what EncodeAttrs wrote.
func DecodeAttrs(b []byte) (map[string]*queuev1.Attribute, error) {
	if len(b) == 0 {
		return nil, nil
	}
	var m queuev1.OutMessage
	if err := proto.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("damaged message attributes: %w", err)
	}
	return m.Attributes, nil
}

// ---- RPCs ----

func (e *Engine) GetCapabilities(context.Context, *connect.Request[queuev1.GetCapabilitiesRequest]) (*connect.Response[queuev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&queuev1.GetCapabilitiesResponse{Capabilities: &queuev1.Capabilities{Store: e.store, Attributes: true, OrderingKey: true, Dedup: true, LongPoll: true,
		Peek: true, PerMessageVisibility: true}}), nil
}

func (e *Engine) Ensure(ctx context.Context, req *connect.Request[queuev1.EnsureRequest]) (*connect.Response[queuev1.EnsureResponse], error) {
	q, err := e.q(req.Msg.Queue, true)
	if err != nil {
		return nil, err
	}
	s := withDefaults(req.Msg.Settings)
	raw, _ := protojson.Marshal(s)
	if err := e.write(ctx, q, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO meta (k, v) VALUES ('settings', ?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`, raw)
		return err
	}); err != nil {
		return nil, err
	}
	q.wmu.Lock()
	q.settings = s
	q.wmu.Unlock()
	return connect.NewResponse(&queuev1.EnsureResponse{}), nil
}

func (e *Engine) Delete(ctx context.Context, req *connect.Request[queuev1.DeleteRequest]) (*connect.Response[queuev1.DeleteResponse], error) {
	project, file, err := split(req.Msg.Queue)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	q := e.qs[req.Msg.Queue]
	delete(e.qs, req.Msg.Queue)
	e.mu.Unlock()
	if err := e.db.Delete(ctx, project, file); err != nil {
		return nil, mapErr(err)
	}
	if q != nil {
		e.notify(q) // waiting pulls look again and find no queue
	}
	return connect.NewResponse(&queuev1.DeleteResponse{}), nil
}

func (e *Engine) Stats(ctx context.Context, req *connect.Request[queuev1.StatsRequest]) (*connect.Response[queuev1.StatsResponse], error) {
	q, err := e.q(req.Msg.Queue, false)
	if err != nil {
		return nil, err
	}
	out := &queuev1.StatsResponse{}
	err = e.read(ctx, q, func(r projdb.Querier) error {
		rows, err := r.QueryContext(ctx, `SELECT k, v FROM counters`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var k string
			var v int64
			if err := rows.Scan(&k, &v); err != nil {
				return err
			}
			u := uint64(max(v, 0))
			switch k {
			case "ready":
				out.Ready = u
			case "inflight":
				out.Inflight = u
			case "dead":
				out.Dead = u
			case "published":
				out.Published = u
			case "acked":
				out.Acked = u
			case "nacked":
				out.Nacked = u
			case "dead_lettered":
				out.DeadLettered = u
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		var oldest sql.NullInt64
		if err := r.QueryRowContext(ctx, `SELECT created_at FROM messages WHERE state = 1 ORDER BY seq LIMIT 1`).Scan(&oldest); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		out.OldestReadyMs = oldest.Int64
		now := e.ms()
		// Both counts walk messages_due (head, state, visible_at, seq): a range per state, no table scan.
		if err := r.QueryRowContext(ctx, `SELECT
			(SELECT COUNT(*) FROM messages WHERE head = 1 AND state = 1 AND visible_at <= ?) +
			(SELECT COUNT(*) FROM messages WHERE head = 1 AND state = 2 AND visible_at <= ?),
			(SELECT COUNT(*) FROM messages WHERE head IN (0, 1) AND state = 1 AND visible_at > ?)`, now, now, now).Scan(&out.Due, &out.Delayed); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if n, err := e.db.Size(q.project, q.file); err == nil {
		out.SizeBytes = uint64(max(n, 0))
	}
	return connect.NewResponse(out), nil
}

// ---- publish (group commit) ----

type pubReq struct {
	ctx    context.Context
	msgs   []*queuev1.OutMessage
	s      *queuev1.Settings
	window int64
	ids    []string
	dup    []bool
	err    error
	done   chan struct{}
}

func (e *Engine) Publish(ctx context.Context, req *connect.Request[queuev1.PublishRequest]) (*connect.Response[queuev1.PublishResponse], error) {
	q, err := e.q(req.Msg.Queue, false)
	if err != nil {
		return nil, err
	}
	s, err := e.settings(ctx, q)
	if err != nil {
		return nil, err
	}
	if len(req.Msg.Messages) == 0 {
		return connect.NewResponse(&queuev1.PublishResponse{}), nil
	}
	fieldMax := SetFieldMax.Get(e.cfg, config.Instance)
	// The whole batch is checked first: one bad message refuses all of them.
	for i, m := range req.Msg.Messages {
		if uint64(Size(m)) > s.MaxBodyBytes {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("message %d is %d bytes, over the queue's limit of %d (maxBytes): nothing in this batch was published. Put large payloads in a bucket and send their key, or raise the queue's maxBytes", i, Size(m), s.MaxBodyBytes))
		}
		if len(m.Group) > fieldMax || len(m.DedupId) > fieldMax {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("message %d: the ordering key or deduplication id is longer than %d bytes (queue.message.key_max_bytes): nothing in this batch was published", i, fieldMax))
		}
		if m.DelayMs < -1 {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("message %d: delay %d ms is negative: use 0 for the queue's default or -1 for none", i, m.DelayMs))
		}
	}
	window := int64(s.DedupWindowMs)
	if req.Msg.DedupWindowMs > 0 {
		window = int64(req.Msg.DedupWindowMs)
	}
	pr := &pubReq{ctx: ctx, msgs: req.Msg.Messages, s: s, window: window, done: make(chan struct{})}
	q.pmu.Lock()
	q.pending = append(q.pending, pr)
	lead := !q.leading
	q.leading = true
	q.pmu.Unlock()
	if lead {
		e.lead(q)
	}
	select {
	case <-pr.done:
	case <-ctx.Done():
		// The batch may still be written; the caller retries with its deduplication ids.
		return nil, mapErr(ctx.Err())
	}
	if pr.err != nil {
		return nil, pr.err
	}
	return connect.NewResponse(&queuev1.PublishResponse{Ids: pr.ids, Duplicate: pr.dup}), nil
}

// lead writes every publish waiting now in one transaction; publishes that
// arrive meanwhile are written by the next leader.
func (e *Engine) lead(q *queue) {
	q.pmu.Lock()
	batch := q.pending
	q.pending = nil
	q.pmu.Unlock()
	var live []*pubReq
	for _, p := range batch {
		if p.ctx.Err() != nil {
			p.err = mapErr(p.ctx.Err())
			close(p.done)
			continue
		}
		live = append(live, p)
	}
	if len(live) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		err := e.write(ctx, q, func(tx *sql.Tx) error { return e.insert(ctx, tx, live) })
		cancel()
		visible := false
		for _, p := range live {
			if err != nil {
				p.err, p.ids, p.dup = err, nil, nil
			}
			for i, m := range p.msgs {
				if err == nil && !p.dup[i] && delayOf(m, p.s) <= 0 {
					visible = true
				}
			}
			close(p.done)
		}
		if visible {
			e.notify(q)
		}
	}
	q.pmu.Lock()
	if len(q.pending) > 0 {
		q.pmu.Unlock()
		go e.lead(q)
		return
	}
	q.leading = false
	q.pmu.Unlock()
}

// room refuses a publish that would eat into the share of the file kept for
// leases: a lease rewrites its row, so a file filled to SQLite's page limit
// could not hand out or settle what it holds.
func (e *Engine) room(ctx context.Context, tx *sql.Tx, reqs []*pubReq) error {
	var pages, free, size int64
	for _, q := range []struct {
		pragma string
		v      *int64
	}{{"page_count", &pages}, {"freelist_count", &free}, {"page_size", &size}} {
		if err := tx.QueryRowContext(ctx, "PRAGMA "+q.pragma).Scan(q.v); err != nil {
			return err
		}
	}
	var incoming int64
	for _, p := range reqs {
		for _, m := range p.msgs {
			incoming += int64(Size(m))
		}
	}
	limit := int64(SetFileMax.Get(e.cfg, config.Instance))
	pct := int64(SetFileReserve.Get(e.cfg, config.Instance))
	if used := (pages - free) * size; used+incoming > limit-limit*pct/100 {
		return fmt.Errorf("%w: it holds %d of the %d bytes queue.file.max_bytes allows, and %d%% is kept free for leases and acks (queue.file.reserve_percent)", projdb.ErrFull, used, limit, pct)
	}
	return nil
}

func delayOf(m *queuev1.OutMessage, s *queuev1.Settings) int64 {
	switch {
	case m.DelayMs < 0:
		return 0
	case m.DelayMs == 0:
		return int64(s.DelayMs)
	}
	return m.DelayMs
}

func (e *Engine) insert(ctx context.Context, tx *sql.Tx, reqs []*pubReq) error {
	now := e.ms()
	if err := e.room(ctx, tx, reqs); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM dedup WHERE id IN (SELECT id FROM dedup WHERE expires_at <= ? LIMIT 1000)`, now); err != nil {
		return err
	}
	var added int64
	for _, p := range reqs {
		p.ids, p.dup = make([]string, len(p.msgs)), make([]bool, len(p.msgs))
		for i, m := range p.msgs {
			if m.DedupId != "" {
				var first string
				err := tx.QueryRowContext(ctx, `SELECT msg FROM dedup WHERE id = ? AND expires_at > ?`, m.DedupId, now).Scan(&first)
				if err == nil {
					p.ids[i], p.dup[i] = first, true
					continue
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			id := domain.NewID("msg")
			attempts := m.MaxAttempts
			if attempts == 0 {
				attempts = p.s.MaxAttempts
			}
			head := 1
			if m.Group != "" {
				var busy int
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM messages WHERE grp = ? AND state IN (1, 2))`, m.Group).Scan(&busy); err != nil {
					return err
				}
				head = 1 - busy
			}
			body := m.Body
			if body == nil {
				body = []byte{}
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO messages (id, state, head, body, content_type, grp, dedup, attempts, max_attempts, visible_at, created_at, attrs)
				VALUES (?, 1, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?)`, id, head, body, m.ContentType, m.Group, m.DedupId, attempts, now+delayOf(m, p.s), now, EncodeAttrs(m.Attributes)); err != nil {
				return err
			}
			if m.DedupId != "" {
				if _, err := tx.ExecContext(ctx, `INSERT INTO dedup (id, msg, expires_at) VALUES (?, ?, ?) ON CONFLICT (id) DO UPDATE SET msg = excluded.msg, expires_at = excluded.expires_at`,
					m.DedupId, id, now+p.window); err != nil {
					return err
				}
			}
			p.ids[i] = id
			added++
		}
	}
	return counter(ctx, tx, map[string]int64{"ready": added, "published": added})
}

// ---- pull ----

func (e *Engine) Pull(ctx context.Context, req *connect.Request[queuev1.PullRequest]) (*connect.Response[queuev1.PullResponse], error) {
	q, err := e.q(req.Msg.Queue, false)
	if err != nil {
		return nil, err
	}
	s, err := e.settings(ctx, q)
	if err != nil {
		return nil, err
	}
	n := int(max(req.Msg.Max, 1))
	vis := int64(req.Msg.VisibilityMs)
	if vis <= 0 {
		vis = int64(s.VisibilityMs)
	}
	deadline := e.now().Add(time.Duration(req.Msg.WaitMs) * time.Millisecond)
	for {
		wake := e.waitCh(q)
		var out []*queuev1.Message
		if err := e.write(ctx, q, func(tx *sql.Tx) error {
			var err error
			out, err = e.claim(ctx, tx, n, vis)
			return err
		}); err != nil {
			return nil, err
		}
		left := time.Until(deadline)
		if e.Now != nil {
			left = deadline.Sub(e.now())
		}
		if len(out) > 0 || left <= 0 {
			return connect.NewResponse(&queuev1.PullResponse{Messages: out}), nil
		}
		t := time.NewTimer(min(left, SetPollEvery.Get(e.cfg, config.Instance)))
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, mapErr(ctx.Err()) // the client left: nothing was leased
		case <-wake:
		case <-t.C:
		}
		t.Stop()
		if _, err := e.q(req.Msg.Queue, false); err != nil {
			return nil, err // deleted while waiting
		}
	}
}

// claim dead-letters leases that ran out on their last attempt, then leases
// up to n due heads, oldest due first.
func (e *Engine) claim(ctx context.Context, tx *sql.Tx, n int, vis int64) ([]*queuev1.Message, error) {
	now := e.ms()
	rows, err := tx.QueryContext(ctx, `UPDATE messages SET state = 3, receipt = '',
			last_error = CASE WHEN last_error = '' THEN 'the visibility timeout ran out on the last attempt' ELSE last_error END
		WHERE head = 1 AND state = 2 AND visible_at <= ? AND attempts >= max_attempts RETURNING grp`, now)
	if err != nil {
		return nil, err
	}
	var groups []string
	var expired int64
	for rows.Next() {
		var g string
		if err := rows.Scan(&g); err != nil {
			_ = rows.Close()
			return nil, err
		}
		expired++
		groups = append(groups, g)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, g := range groups {
		if err := fixHead(ctx, tx, g); err != nil {
			return nil, err
		}
	}
	if err := counter(ctx, tx, map[string]int64{"inflight": -expired, "dead": expired, "dead_lettered": expired}); err != nil {
		return nil, err
	}
	type cand struct {
		seq, at int64
		state   int32
	}
	var cands []cand
	for _, st := range []int32{ready, inflight} {
		rows, err := tx.QueryContext(ctx, `SELECT seq, visible_at FROM messages WHERE head = 1 AND state = ? AND visible_at <= ? ORDER BY visible_at, seq LIMIT ?`, st, now, n)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			c := cand{state: st}
			if err := rows.Scan(&c.seq, &c.at); err != nil {
				_ = rows.Close()
				return nil, err
			}
			cands = append(cands, c)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	// Oldest due first across both states (an expired lease is due since its visible_at).
	for i := 1; i < len(cands); i++ {
		for j := i; j > 0 && (cands[j].at < cands[j-1].at || cands[j].at == cands[j-1].at && cands[j].seq < cands[j-1].seq); j-- {
			cands[j], cands[j-1] = cands[j-1], cands[j]
		}
	}
	if len(cands) > n {
		cands = cands[:n]
	}
	out := make([]*queuev1.Message, 0, len(cands))
	var fromReady int64
	for _, c := range cands {
		m, err := scanMsg(tx.QueryRowContext(ctx, `UPDATE messages SET state = 2, receipt = ?, visible_at = ?, attempts = attempts + 1,
			first_received_at = CASE WHEN first_received_at = 0 THEN ? ELSE first_received_at END WHERE seq = ? RETURNING `+msgCols,
			newReceipt(c.seq), now+vis, now, c.seq))
		if err != nil {
			return nil, err
		}
		if c.state == ready { // an expired lease is redelivered in place: it stays in flight
			fromReady++
		}
		out = append(out, m)
	}
	return out, counter(ctx, tx, map[string]int64{"ready": -fromReady, "inflight": fromReady})
}
