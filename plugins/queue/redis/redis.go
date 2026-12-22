// Package redis is q/redis (D207, D251): queues in a Redis or Valkey server
// the admin runs. The layout is RSMQ's (github.com/smrchy/rsmq): a sorted set
// of live messages scored by the time each becomes visible, a hash per
// message, and Lua scripts so a pull, ack or nack is one atomic step. A pull
// takes the members due now and scores them now plus the visibility timeout,
// with a receipt drawn per delivery; a lease that runs out is simply due
// again, and one that runs out on its last attempt moves to the dead set.
// Delays and retries are scores in the future, so no second structure is
// needed (Redis streams were the plan's first idea [redis-streams]; their
// pending list ties a redelivery to idle time per consumer group, which
// fits SQS-style leases less well than a scored set).
//
// It keeps no ordering keys (Capabilities.ordering_key false: a message with
// one is refused) and long polls by re-checking every pollMs.
//
// Keys, all under one hash tag so a cluster keeps a queue on one slot:
// <prefix>:{<queue>}:s settings, :z live (score visible_at ms), :all every
// message (score seq), :d dead (score seq), :m:<seq> a message, :c counters,
// :seq the last seq, :dd:<id> a deduplication id (with an expiry).
package redis

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	goredis "github.com/redis/go-redis/v9"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	queuev1 "github.com/lu2000luk/kild/gen/kild/queue/v1"
	"github.com/lu2000luk/kild/gen/kild/queue/v1/queuev1connect"
	"github.com/lu2000luk/kild/plugins/queue/builtin"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "q/redis"

// Config is the instance config.
type Config struct {
	URL       string `json:"url"`
	Prefix    string `json:"prefix"`
	PollMs    int    `json:"pollMs"`
	TimeoutMs int    `json:"timeoutMs"`
}

var schema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Redis queues",
  "properties": {
    "url": {"type": "string", "title": "Connection URL", "format": "uri",
      "description": "redis://user:password@host:6379/0, or rediss:// for TLS. Valkey works too.", "writeOnly": true, "x-secret": true, "x-ui": {"order": 1}},
    "prefix": {"type": "string", "default": "kq", "title": "Key prefix", "pattern": "^[A-Za-z0-9:_-]{1,32}$",
      "description": "Every key Kild writes starts with it, so the server can be shared.", "x-ui": {"order": 2}},
    "pollMs": {"type": "integer", "default": 250, "minimum": 10, "maximum": 10000, "title": "Long poll recheck",
      "description": "How often a waiting pull looks again.", "x-ui": {"order": 3, "unit": "ms", "advanced": true}},
    "timeoutMs": {"type": "integer", "default": 5000, "minimum": 100, "maximum": 60000, "title": "Command timeout",
      "x-ui": {"order": 4, "unit": "ms", "advanced": true}}
  }
}`)

func init() { sdk.Register(ID, New) }

// Store serves kild.queue.v1 over one Redis server.
type Store struct {
	queuev1connect.UnimplementedQueueServiceHandler
	mu  sync.RWMutex
	rdb *goredis.Client
	cfg Config
	now func() time.Time
}

var _ queuev1connect.QueueServiceHandler = (*Store)(nil)

// New is the q/redis factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	st := &Store{}
	return &sdk.Plugin{
		Info: sdk.Info{ID: ID, Kind: "queue", Version: "0.1.0", DisplayName: "Redis queues", Icon: "inbox",
			Description: "Queues in a Redis or Valkey server you run: at-least-once delivery, retries, dead letters and deduplication (no ordering keys).",
			Contracts:   map[string][]string{"queue": {"1.0"}}, InstanceSchema: schema, ConfigVersion: 1, LiveReload: true},
		Configure: func(_ context.Context, raw json.RawMessage) error {
			c, err := sdk.Decode[Config](raw)
			if err != nil {
				return err
			}
			return st.Configure(c)
		},
		Mount: func(mux *http.ServeMux, o ...connect.HandlerOption) {
			mux.Handle(queuev1connect.NewQueueServiceHandler(st, o...))
		},
		CheckOnConfigure: true, // an unreachable Redis is an error at start
		Test: func(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
			c, err := sdk.Decode[Config](raw)
			if err != nil {
				return &componentv1.TestConfigResponse{Message: err.Error()}
			}
			t := &Store{}
			if err := t.Configure(c); err != nil {
				return &componentv1.TestConfigResponse{Message: err.Error()}
			}
			defer t.Close()
			if err := t.ping(ctx); err != nil {
				return &componentv1.TestConfigResponse{Message: err.Error()}
			}
			return &componentv1.TestConfigResponse{Ok: true, Message: "Connected to " + t.addr() + "."}
		},
		Health: st.ping,
		Close:  st.Close,
	}, nil
}

// Configure connects to the server named in c.
func (s *Store) Configure(c Config) error {
	if c.Prefix == "" {
		c.Prefix = "kq"
	}
	if c.PollMs <= 0 {
		c.PollMs = 250
	}
	if c.TimeoutMs <= 0 {
		c.TimeoutMs = 5000
	}
	u := c.URL
	if u == "" {
		return errors.New("no Redis URL is set: put one in this q/redis instance's config (url), for example redis://localhost:6379/0")
	}
	if strings.HasPrefix(u, "valkey") {
		u = "redis" + strings.TrimPrefix(u, "valkey")
	}
	opts, err := goredis.ParseURL(u)
	if err != nil {
		return fmt.Errorf("the Redis URL is invalid (%v): write it as redis://user:password@host:6379/0", err)
	}
	opts.ReadTimeout = time.Duration(c.TimeoutMs) * time.Millisecond
	opts.WriteTimeout = opts.ReadTimeout
	opts.MaxRetries = -1 // never resend a write
	opts.ContextTimeoutEnabled = true
	opts.DisableIdentity = true
	s.mu.Lock()
	old := s.rdb
	s.rdb, s.cfg = goredis.NewClient(opts), c
	s.mu.Unlock()
	if old != nil {
		_ = old.Close() // replaced
	}
	return nil
}

// Close closes the connection pool.
func (s *Store) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rdb != nil {
		_ = s.rdb.Close() // closing: nothing to report to
		s.rdb = nil
	}
}

func (s *Store) client() (*goredis.Client, Config, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.rdb == nil {
		return nil, s.cfg, connect.NewError(connect.CodeUnavailable, errors.New("q/redis is not configured yet: set its connection URL in Settings › Components"))
	}
	return s.rdb, s.cfg, nil
}

func (s *Store) addr() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.rdb == nil {
		return ""
	}
	return s.rdb.Options().Addr
}

func (s *Store) ms() int64 {
	if s.now != nil {
		return s.now().UnixMilli()
	}
	return time.Now().UnixMilli()
}

func (s *Store) ping(ctx context.Context) error {
	c, _, err := s.client()
	if err != nil {
		return err
	}
	return s.mapErr(c.Ping(ctx).Err())
}

// mapErr turns a Redis failure into a connect error that says what to do.
func (s *Store) mapErr(err error) error {
	var ce *connect.Error
	switch {
	case err == nil, errors.As(err, &ce):
		return err
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeCanceled, err)
	}
	m := err.Error()
	switch {
	case strings.HasPrefix(m, "OOM"):
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("redis at %s is out of memory (%s): drain or purge queues, or raise its maxmemory", s.addr(), m))
	case strings.HasPrefix(m, "NOAUTH"), strings.HasPrefix(m, "WRONGPASS"):
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("redis at %s refused the credentials (%s): fix the user and password in q/redis's connection URL", s.addr(), m))
	case strings.HasPrefix(m, "ERR"), strings.HasPrefix(m, "WRONGTYPE"):
		return connect.NewError(connect.CodeInternal, fmt.Errorf("redis at %s: %s", s.addr(), m))
	}
	return connect.NewError(connect.CodeUnavailable, fmt.Errorf("redis at %s cannot be reached (%v): check that it runs and that Kild can reach it (redis-cli -u <url> ping)", s.addr(), err))
}

func (s *Store) key(cfg Config, q, part string) string {
	return cfg.Prefix + ":{" + q + "}:" + part
}

// settings reads a queue's settings; a missing queue is NotFound.
func (s *Store) settings(ctx context.Context, c *goredis.Client, cfg Config, q string) (*queuev1.Settings, error) {
	raw, err := c.Get(ctx, s.key(cfg, q, "s")).Bytes()
	if errors.Is(err, goredis.Nil) {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("queue %s does not exist in Redis at %s: apply the change that adds it, or check that the server was not flushed", q, s.addr()))
	}
	if err != nil {
		return nil, s.mapErr(err)
	}
	var st queuev1.Settings
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("queue %s: unreadable settings in Redis: %w", q, err))
	}
	return &st, nil
}

// prep is what every call on an existing queue starts with.
func (s *Store) prep(ctx context.Context, q string) (*goredis.Client, Config, *queuev1.Settings, error) {
	c, cfg, err := s.client()
	if err != nil {
		return nil, cfg, nil, err
	}
	st, err := s.settings(ctx, c, cfg, q)
	return c, cfg, st, err
}

func receipts(n int) []any {
	out := make([]any, n)
	for i := range out {
		var b [12]byte
		_, _ = rand.Read(b[:])
		out[i] = hex.EncodeToString(b[:])
	}
	return out
}

func seqOf(receipt string) (string, bool) {
	seq, _, ok := strings.Cut(receipt, ".")
	if !ok {
		return "", false
	}
	_, err := strconv.ParseUint(seq, 10, 64)
	return seq, err == nil
}

func msgID(seq string) string { return "m" + seq }

func seqFromID(id string) (string, bool) {
	if !strings.HasPrefix(id, "m") {
		return "", false
	}
	_, err := strconv.ParseUint(id[1:], 10, 64)
	return id[1:], err == nil
}

// ---- RPCs ----

func (s *Store) GetCapabilities(context.Context, *connect.Request[queuev1.GetCapabilitiesRequest]) (*connect.Response[queuev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&queuev1.GetCapabilitiesResponse{Capabilities: &queuev1.Capabilities{Store: "redis", Attributes: true, Dedup: true, LongPoll: true,
		Peek: true, PerMessageVisibility: true}}), nil
}

func (s *Store) Ensure(ctx context.Context, req *connect.Request[queuev1.EnsureRequest]) (*connect.Response[queuev1.EnsureResponse], error) {
	c, cfg, err := s.client()
	if err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(fillDefaults(req.Msg.Settings))
	if err := c.Set(ctx, s.key(cfg, req.Msg.Queue, "s"), raw, 0).Err(); err != nil {
		return nil, s.mapErr(err)
	}
	return connect.NewResponse(&queuev1.EnsureResponse{}), nil
}

func fillDefaults(in *queuev1.Settings) *queuev1.Settings {
	d := builtin.Defaults
	out := &queuev1.Settings{VisibilityMs: in.GetVisibilityMs(), MaxAttempts: in.GetMaxAttempts(), RetryBaseMs: in.GetRetryBaseMs(), RetryMaxMs: in.GetRetryMaxMs(),
		DelayMs: in.GetDelayMs(), DedupWindowMs: in.GetDedupWindowMs(), MaxBodyBytes: in.GetMaxBodyBytes(), MaxQueueBytes: in.GetMaxQueueBytes()}
	if out.VisibilityMs == 0 {
		out.VisibilityMs = d.VisibilityMs
	}
	if out.MaxAttempts == 0 {
		out.MaxAttempts = d.MaxAttempts
	}
	if out.RetryBaseMs == 0 {
		out.RetryBaseMs = d.RetryBaseMs
	}
	if out.RetryMaxMs == 0 {
		out.RetryMaxMs = d.RetryMaxMs
	}
	if out.DedupWindowMs == 0 {
		out.DedupWindowMs = d.DedupWindowMs
	}
	if out.MaxBodyBytes == 0 {
		out.MaxBodyBytes = d.MaxBodyBytes
	}
	return out
}

func (s *Store) Delete(ctx context.Context, req *connect.Request[queuev1.DeleteRequest]) (*connect.Response[queuev1.DeleteResponse], error) {
	c, cfg, err := s.client()
	if err != nil {
		return nil, err
	}
	q := req.Msg.Queue
	for {
		seqs, err := c.ZRange(ctx, s.key(cfg, q, "all"), 0, 999).Result()
		if err != nil {
			return nil, s.mapErr(err)
		}
		if len(seqs) == 0 {
			break
		}
		keys := make([]string, len(seqs))
		members := make([]any, len(seqs))
		for i, sq := range seqs {
			keys[i], members[i] = s.key(cfg, q, "m:"+sq), sq
		}
		if _, err := c.TxPipelined(ctx, func(p goredis.Pipeliner) error {
			p.Del(ctx, keys...)
			p.ZRem(ctx, s.key(cfg, q, "all"), members...)
			return nil
		}); err != nil {
			return nil, s.mapErr(err)
		}
	}
	// Deduplication ids expire on their own.
	if err := c.Del(ctx, s.key(cfg, q, "s"), s.key(cfg, q, "z"), s.key(cfg, q, "d"), s.key(cfg, q, "c"), s.key(cfg, q, "seq")).Err(); err != nil {
		return nil, s.mapErr(err)
	}
	return connect.NewResponse(&queuev1.DeleteResponse{}), nil
}

func (s *Store) Stats(ctx context.Context, req *connect.Request[queuev1.StatsRequest]) (*connect.Response[queuev1.StatsResponse], error) {
	c, cfg, _, err := s.prep(ctx, req.Msg.Queue)
	if err != nil {
		return nil, err
	}
	q := req.Msg.Queue
	var counts *goredis.MapStringStringCmd
	var first *goredis.ZSliceCmd
	var due *goredis.IntCmd
	if _, err := c.Pipelined(ctx, func(p goredis.Pipeliner) error {
		counts = p.HGetAll(ctx, s.key(cfg, q, "c"))
		first = p.ZRangeWithScores(ctx, s.key(cfg, q, "z"), 0, 0)
		due = p.ZCount(ctx, s.key(cfg, q, "z"), "-inf", strconv.FormatInt(s.ms(), 10))
		return nil
	}); err != nil {
		return nil, s.mapErr(err)
	}
	n := func(k string) uint64 {
		v, _ := strconv.ParseInt(counts.Val()[k], 10, 64)
		return uint64(max(v, 0))
	}
	out := &queuev1.StatsResponse{Ready: n("ready"), Inflight: n("inflight"), Dead: n("dead"), Published: n("published"), Acked: n("acked"),
		Nacked: n("nacked"), DeadLettered: n("dead_lettered"), Due: uint64(max(due.Val(), 0))}
	if f := first.Val(); len(f) > 0 {
		if m, ok := f[0].Member.(string); ok {
			created, _ := c.HGet(ctx, s.key(cfg, q, "m:"+m), "cr").Int64()
			out.OldestReadyMs = created
		}
	}
	return connect.NewResponse(out), nil
}

var publishScript = goredis.NewScript(`
local p = KEYS[1]
local now, window, count = tonumber(ARGV[1]), tonumber(ARGV[2]), tonumber(ARGV[3])
local out = {}
local added = 0
for i = 0, count - 1 do
  local b = 4 + i * 6
  local body, ct, dd, delay, maxa, at = ARGV[b], ARGV[b+1], ARGV[b+2], tonumber(ARGV[b+3]), ARGV[b+4], ARGV[b+5]
  local first = false
  if dd ~= '' then first = redis.call('GET', p .. 'dd:' .. dd) end
  if first then
    table.insert(out, '=' .. first)
  else
    local seq = redis.call('INCR', p .. 'seq')
    redis.call('HSET', p .. 'm:' .. seq, 'b', body, 'ct', ct, 'dd', dd, 'att', 0, 'max', maxa, 'st', 'r', 'rc', '', 'err', '', 'cr', now)
    if at ~= '' then redis.call('HSET', p .. 'm:' .. seq, 'at', at) end
    redis.call('ZADD', p .. 'z', now + delay, seq)
    redis.call('ZADD', p .. 'all', seq, seq)
    if dd ~= '' then redis.call('SET', p .. 'dd:' .. dd, 'm' .. seq, 'PX', window) end
    table.insert(out, 'm' .. seq)
    added = added + 1
  end
end
redis.call('HINCRBY', p .. 'c', 'ready', added)
redis.call('HINCRBY', p .. 'c', 'published', added)
return out`)

func (s *Store) Publish(ctx context.Context, req *connect.Request[queuev1.PublishRequest]) (*connect.Response[queuev1.PublishResponse], error) {
	c, cfg, st, err := s.prep(ctx, req.Msg.Queue)
	if err != nil {
		return nil, err
	}
	if len(req.Msg.Messages) == 0 {
		return connect.NewResponse(&queuev1.PublishResponse{}), nil
	}
	args := []any{s.ms(), int64(st.DedupWindowMs), len(req.Msg.Messages)}
	if req.Msg.DedupWindowMs > 0 {
		args[1] = int64(req.Msg.DedupWindowMs)
	}
	for i, m := range req.Msg.Messages {
		switch {
		case uint64(builtin.Size(m)) > st.MaxBodyBytes:
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("message %d is %d bytes, over the queue's limit of %d (maxBytes): nothing in this batch was published. Put large payloads in a bucket and send their key, or raise the queue's maxBytes", i, builtin.Size(m), st.MaxBodyBytes))
		case m.Group != "":
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("message %d has an ordering key, which q/redis does not keep: nothing in this batch was published. Bind the queue to q/builtin for ordered groups, or leave the key out", i))
		case m.DelayMs < -1:
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("message %d: delay %d ms is negative: use 0 for the queue's default or -1 for none", i, m.DelayMs))
		}
		delay := m.DelayMs
		if delay == 0 {
			delay = int64(st.DelayMs)
		}
		attempts := m.MaxAttempts
		if attempts == 0 {
			attempts = st.MaxAttempts
		}
		args = append(args, m.Body, m.ContentType, m.DedupId, max(delay, 0), attempts, builtin.EncodeAttrs(m.Attributes))
	}
	res, err := publishScript.Run(ctx, c, []string{s.key(cfg, req.Msg.Queue, "")}, args...).StringSlice()
	if err != nil {
		return nil, s.mapErr(err)
	}
	out := &queuev1.PublishResponse{Ids: make([]string, len(res)), Duplicate: make([]bool, len(res))}
	for i, r := range res {
		out.Ids[i], out.Duplicate[i] = strings.TrimPrefix(r, "="), strings.HasPrefix(r, "=")
	}
	return connect.NewResponse(out), nil
}

var pullScript = goredis.NewScript(`
local p = KEYS[1]
local now, n, vis = tonumber(ARGV[1]), tonumber(ARGV[2]), tonumber(ARGV[3])
local due = redis.call('ZRANGEBYSCORE', p .. 'z', '-inf', now, 'LIMIT', 0, n * 2 + 16)
local out = {}
for _, seq in ipairs(due) do
  if #out >= n then break end
  local mk = p .. 'm:' .. seq
  local st = redis.call('HGET', mk, 'st')
  local att = tonumber(redis.call('HGET', mk, 'att'))
  local maxa = tonumber(redis.call('HGET', mk, 'max'))
  if st == 'f' and att >= maxa then
    redis.call('ZREM', p .. 'z', seq)
    redis.call('ZADD', p .. 'd', seq, seq)
    redis.call('HSET', mk, 'st', 'd', 'rc', '')
    if redis.call('HGET', mk, 'err') == '' then redis.call('HSET', mk, 'err', 'the visibility timeout ran out on the last attempt') end
    redis.call('HINCRBY', p .. 'c', 'inflight', -1)
    redis.call('HINCRBY', p .. 'c', 'dead', 1)
    redis.call('HINCRBY', p .. 'c', 'dead_lettered', 1)
  elseif st == 'r' or st == 'f' then
    local rc = seq .. '.' .. ARGV[4 + #out]
    redis.call('ZADD', p .. 'z', now + vis, seq)
    redis.call('HSET', mk, 'st', 'f', 'rc', rc, 'att', att + 1)
    redis.call('HSETNX', mk, 'fr', now)
    if st == 'r' then
      redis.call('HINCRBY', p .. 'c', 'ready', -1)
      redis.call('HINCRBY', p .. 'c', 'inflight', 1)
    end
    table.insert(out, seq)
  end
end
return out`)

func (s *Store) Pull(ctx context.Context, req *connect.Request[queuev1.PullRequest]) (*connect.Response[queuev1.PullResponse], error) {
	c, cfg, st, err := s.prep(ctx, req.Msg.Queue)
	if err != nil {
		return nil, err
	}
	n := int(max(req.Msg.Max, 1))
	vis := int64(req.Msg.VisibilityMs)
	if vis <= 0 {
		vis = int64(st.VisibilityMs)
	}
	q := req.Msg.Queue
	deadline := time.Now().Add(time.Duration(req.Msg.WaitMs) * time.Millisecond)
	for {
		seqs, err := pullScript.Run(ctx, c, []string{s.key(cfg, q, "")}, append([]any{s.ms(), n, vis}, receipts(n)...)...).StringSlice()
		if err != nil {
			return nil, s.mapErr(err)
		}
		if len(seqs) > 0 {
			msgs, err := s.load(ctx, c, cfg, q, seqs)
			if err != nil {
				return nil, err
			}
			return connect.NewResponse(&queuev1.PullResponse{Messages: msgs}), nil
		}
		left := time.Until(deadline)
		if left <= 0 {
			return connect.NewResponse(&queuev1.PullResponse{}), nil
		}
		select {
		case <-ctx.Done():
			return nil, s.mapErr(ctx.Err())
		case <-time.After(min(left, time.Duration(cfg.PollMs)*time.Millisecond)):
		}
	}
}

// load reads messages by seq, in order (missing ones are skipped).
func (s *Store) load(ctx context.Context, c *goredis.Client, cfg Config, q string, seqs []string) ([]*queuev1.Message, error) {
	cmds := make([]*goredis.MapStringStringCmd, len(seqs))
	if _, err := c.Pipelined(ctx, func(p goredis.Pipeliner) error {
		for i, sq := range seqs {
			cmds[i] = p.HGetAll(ctx, s.key(cfg, q, "m:"+sq))
		}
		return nil
	}); err != nil {
		return nil, s.mapErr(err)
	}
	vis := make([]*goredis.FloatCmd, len(seqs))
	if _, err := c.Pipelined(ctx, func(p goredis.Pipeliner) error {
		for i, sq := range seqs {
			vis[i] = p.ZScore(ctx, s.key(cfg, q, "z"), sq)
		}
		return nil
	}); err != nil && !errors.Is(err, goredis.Nil) {
		return nil, s.mapErr(err)
	}
	out := make([]*queuev1.Message, 0, len(seqs))
	for i, sq := range seqs {
		h := cmds[i].Val()
		if len(h) == 0 {
			continue
		}
		num := func(k string) int64 { v, _ := strconv.ParseInt(h[k], 10, 64); return v }
		seq, _ := strconv.ParseUint(sq, 10, 64)
		m := &queuev1.Message{Id: msgID(sq), Body: []byte(h["b"]), ContentType: h["ct"], DedupId: h["dd"], Attempts: uint32(max(num("att"), 0)), //nolint:gosec // small
			MaxAttempts: uint32(max(num("max"), 0)), Receipt: h["rc"], CreatedAtMs: num("cr"), LastError: h["err"], Seq: seq, FirstReceivedAtMs: num("fr")} //nolint:gosec // small
		var err error
		if m.Attributes, err = builtin.DecodeAttrs([]byte(h["at"])); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("message %s in Redis: %w", m.Id, err))
		}
		switch h["st"] {
		case "r":
			m.State = queuev1.State_STATE_READY
		case "f":
			m.State = queuev1.State_STATE_INFLIGHT
		default:
			m.State = queuev1.State_STATE_DEAD
		}
		if v, err := vis[i].Result(); err == nil {
			m.VisibleAtMs = int64(v)
		}
		out = append(out, m)
	}
	return out, nil
}

var ackScript = goredis.NewScript(`
local p, seq, rc = KEYS[1], ARGV[1], ARGV[2]
local mk = p .. 'm:' .. seq
if redis.call('EXISTS', mk) == 0 then return 2 end
if redis.call('HGET', mk, 'st') ~= 'f' or redis.call('HGET', mk, 'rc') ~= rc then return 3 end
redis.call('DEL', mk)
redis.call('ZREM', p .. 'z', seq)
redis.call('ZREM', p .. 'all', seq)
redis.call('HINCRBY', p .. 'c', 'inflight', -1)
redis.call('HINCRBY', p .. 'c', 'acked', 1)
return 1`)

func (s *Store) Ack(ctx context.Context, req *connect.Request[queuev1.AckRequest]) (*connect.Response[queuev1.AckResponse], error) {
	c, cfg, _, err := s.prep(ctx, req.Msg.Queue)
	if err != nil {
		return nil, err
	}
	out := make([]queuev1.AckStatus, len(req.Msg.Receipts))
	for i, r := range req.Msg.Receipts {
		seq, ok := seqOf(r)
		if !ok {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%q is not a receipt: pass the receipt a pull returned with the message", r))
		}
		st, err := ackScript.Run(ctx, c, []string{s.key(cfg, req.Msg.Queue, "")}, seq, r).Int()
		if err != nil {
			return nil, s.mapErr(err)
		}
		out[i] = queuev1.AckStatus(st) //nolint:gosec // 1..3
	}
	return connect.NewResponse(&queuev1.AckResponse{Statuses: out}), nil
}

var nackScript = goredis.NewScript(`
local p, seq, rc, now, delay, base, cap, reason = KEYS[1], ARGV[1], ARGV[2], tonumber(ARGV[3]), tonumber(ARGV[4]), tonumber(ARGV[5]), tonumber(ARGV[6]), ARGV[7]
local mk = p .. 'm:' .. seq
if redis.call('EXISTS', mk) == 0 then return 2 end
if redis.call('HGET', mk, 'st') ~= 'f' or redis.call('HGET', mk, 'rc') ~= rc then return 3 end
local att, maxa = tonumber(redis.call('HGET', mk, 'att')), tonumber(redis.call('HGET', mk, 'max'))
redis.call('HINCRBY', p .. 'c', 'nacked', 1)
redis.call('HINCRBY', p .. 'c', 'inflight', -1)
if att >= maxa then
  if reason == '' then reason = 'the consumer gave up on the last attempt' end
  redis.call('ZREM', p .. 'z', seq)
  redis.call('ZADD', p .. 'd', seq, seq)
  redis.call('HSET', mk, 'st', 'd', 'rc', '', 'err', reason)
  redis.call('HINCRBY', p .. 'c', 'dead', 1)
  redis.call('HINCRBY', p .. 'c', 'dead_lettered', 1)
  return 4
end
if delay < 0 then
  delay = base * (2 ^ math.min(att - 1, 40))
  if delay > cap then delay = cap end
end
redis.call('ZADD', p .. 'z', now + delay, seq)
redis.call('HSET', mk, 'st', 'r', 'rc', '', 'err', reason)
redis.call('HINCRBY', p .. 'c', 'ready', 1)
return 1`)

func stale() error {
	return connect.NewError(connect.CodeFailedPrecondition, errors.New("stale receipt: the message was delivered again after this receipt (its visibility timeout ran out), so another consumer holds it now. Extend the visibility while you work, or make the work idempotent"))
}

func (s *Store) Nack(ctx context.Context, req *connect.Request[queuev1.NackRequest]) (*connect.Response[queuev1.NackResponse], error) {
	c, cfg, st, err := s.prep(ctx, req.Msg.Queue)
	if err != nil {
		return nil, err
	}
	seq, ok := seqOf(req.Msg.Receipt)
	if !ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%q is not a receipt: pass the receipt a pull returned with the message", req.Msg.Receipt))
	}
	reason := req.Msg.Error
	if r := []rune(reason); len(r) > 2000 {
		reason = string(r[:1999]) + "…"
	}
	res, err := nackScript.Run(ctx, c, []string{s.key(cfg, req.Msg.Queue, "")}, seq, req.Msg.Receipt, s.ms(), req.Msg.DelayMs, st.RetryBaseMs, st.RetryMaxMs, reason).Int()
	if err != nil {
		return nil, s.mapErr(err)
	}
	switch res {
	case 2:
		return connect.NewResponse(&queuev1.NackResponse{Gone: true}), nil
	case 3:
		return nil, stale()
	case 4:
		return connect.NewResponse(&queuev1.NackResponse{Dead: true}), nil
	}
	return connect.NewResponse(&queuev1.NackResponse{}), nil
}

var extendScript = goredis.NewScript(`
local p, seq, rc, now, vis = KEYS[1], ARGV[1], ARGV[2], tonumber(ARGV[3]), tonumber(ARGV[4])
local mk = p .. 'm:' .. seq
if redis.call('EXISTS', mk) == 0 then return -2 end
if redis.call('HGET', mk, 'st') ~= 'f' or redis.call('HGET', mk, 'rc') ~= rc then return -3 end
local score = tonumber(redis.call('ZSCORE', p .. 'z', seq))
if score == nil or score <= now then return -4 end
redis.call('ZADD', p .. 'z', now + vis, seq)
return now + vis`)

func (s *Store) Extend(ctx context.Context, req *connect.Request[queuev1.ExtendRequest]) (*connect.Response[queuev1.ExtendResponse], error) {
	c, cfg, _, err := s.prep(ctx, req.Msg.Queue)
	if err != nil {
		return nil, err
	}
	seq, ok := seqOf(req.Msg.Receipt)
	if !ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%q is not a receipt", req.Msg.Receipt))
	}
	at, err := extendScript.Run(ctx, c, []string{s.key(cfg, req.Msg.Queue, "")}, seq, req.Msg.Receipt, s.ms(), max(req.Msg.VisibilityMs, 1)).Int64()
	if err != nil {
		return nil, s.mapErr(err)
	}
	switch at {
	case -2:
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the message is gone (acked or purged): there is nothing to extend"))
	case -3:
		return nil, stale()
	case -4:
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("stale receipt: the visibility timeout already ran out, so the message may be delivered again at any moment. Extend before it runs out"))
	}
	return connect.NewResponse(&queuev1.ExtendResponse{VisibleAtMs: at}), nil
}

func (s *Store) Peek(ctx context.Context, req *connect.Request[queuev1.PeekRequest]) (*connect.Response[queuev1.PeekResponse], error) {
	c, cfg, _, err := s.prep(ctx, req.Msg.Queue)
	if err != nil {
		return nil, err
	}
	q := req.Msg.Queue
	if req.Msg.Id != "" {
		seq, ok := seqFromID(req.Msg.Id)
		if !ok {
			return connect.NewResponse(&queuev1.PeekResponse{}), nil
		}
		msgs, err := s.load(ctx, c, cfg, q, []string{seq})
		if err != nil {
			return nil, err
		}
		for _, m := range msgs {
			m.Receipt = ""
		}
		return connect.NewResponse(&queuev1.PeekResponse{Messages: msgs}), nil
	}
	limit := int64(req.Msg.Limit)
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 1000)
	set := "all"
	if req.Msg.State == queuev1.State_STATE_DEAD {
		set = "d"
	}
	out := &queuev1.PeekResponse{}
	after := req.Msg.AfterSeq
	// shortcut: a ready or in-flight filter pages through every message and keeps the matching ones; fine for the dashboard, slow over millions of dead ones.
	for int64(len(out.Messages)) < limit {
		seqs, err := c.ZRangeArgs(ctx, goredis.ZRangeArgs{Key: s.key(cfg, q, set), ByScore: true, Start: "(" + strconv.FormatUint(after, 10), Stop: "+inf", Count: limit + 1}).Result()
		if err != nil {
			return nil, s.mapErr(err)
		}
		if len(seqs) == 0 {
			break
		}
		msgs, err := s.load(ctx, c, cfg, q, seqs)
		if err != nil {
			return nil, err
		}
		for _, m := range msgs {
			after = m.Seq
			if req.Msg.State != queuev1.State_STATE_UNSPECIFIED && m.State != req.Msg.State {
				continue
			}
			m.Receipt = ""
			if int64(len(out.Messages)) == limit {
				out.NextSeq = out.Messages[limit-1].Seq
				return connect.NewResponse(out), nil
			}
			out.Messages = append(out.Messages, m)
		}
		if int64(len(seqs)) <= limit {
			break
		}
	}
	return connect.NewResponse(out), nil
}

var dropScript = goredis.NewScript(`
local p, want = KEYS[1], ARGV[1]
local n = 0
for i = 2, #ARGV do
  local seq = ARGV[i]
  local mk = p .. 'm:' .. seq
  local st = redis.call('HGET', mk, 'st')
  if st and (want == '' or st == want) then
    redis.call('DEL', mk)
    redis.call('ZREM', p .. 'z', seq)
    redis.call('ZREM', p .. 'd', seq)
    redis.call('ZREM', p .. 'all', seq)
    local k = 'ready'
    if st == 'f' then k = 'inflight' elseif st == 'd' then k = 'dead' end
    redis.call('HINCRBY', p .. 'c', k, -1)
    n = n + 1
  end
end
return n`)

func stateCode(st queuev1.State) string {
	switch st {
	case queuev1.State_STATE_READY:
		return "r"
	case queuev1.State_STATE_INFLIGHT:
		return "f"
	case queuev1.State_STATE_DEAD:
		return "d"
	}
	return ""
}

func (s *Store) Purge(ctx context.Context, req *connect.Request[queuev1.PurgeRequest]) (*connect.Response[queuev1.PurgeResponse], error) {
	c, cfg, _, err := s.prep(ctx, req.Msg.Queue)
	if err != nil {
		return nil, err
	}
	q, want := req.Msg.Queue, stateCode(req.Msg.State)
	set := "all"
	if want == "d" {
		set = "d"
	}
	var total uint64
	after := "-inf"
	for {
		seqs, err := c.ZRangeArgs(ctx, goredis.ZRangeArgs{Key: s.key(cfg, q, set), ByScore: true, Start: after, Stop: "+inf", Count: 1000}).Result()
		if err != nil {
			return nil, s.mapErr(err)
		}
		if len(seqs) == 0 {
			break
		}
		args := []any{want}
		for _, sq := range seqs {
			args = append(args, sq)
		}
		n, err := dropScript.Run(ctx, c, []string{s.key(cfg, q, "")}, args...).Int64()
		if err != nil {
			return nil, s.mapErr(err)
		}
		total += uint64(max(n, 0))
		after = "(" + seqs[len(seqs)-1]
	}
	return connect.NewResponse(&queuev1.PurgeResponse{Deleted: total}), nil
}

var moveScript = goredis.NewScript(`
local p, to, now, reason = KEYS[1], ARGV[1], tonumber(ARGV[2]), ARGV[3]
local n = 0
for i = 4, #ARGV do
  local seq = ARGV[i]
  local mk = p .. 'm:' .. seq
  local st = redis.call('HGET', mk, 'st')
  if to == 'r' and st == 'd' then
    redis.call('ZREM', p .. 'd', seq)
    redis.call('ZADD', p .. 'z', now, seq)
    redis.call('HSET', mk, 'st', 'r', 'att', 0, 'rc', '')
    redis.call('HINCRBY', p .. 'c', 'dead', -1)
    redis.call('HINCRBY', p .. 'c', 'ready', 1)
    n = n + 1
  elseif to == 'd' and (st == 'r' or st == 'f') then
    redis.call('ZREM', p .. 'z', seq)
    redis.call('ZADD', p .. 'd', seq, seq)
    redis.call('HSET', mk, 'st', 'd', 'rc', '', 'err', reason)
    if st == 'r' then redis.call('HINCRBY', p .. 'c', 'ready', -1) else redis.call('HINCRBY', p .. 'c', 'inflight', -1) end
    redis.call('HINCRBY', p .. 'c', 'dead', 1)
    redis.call('HINCRBY', p .. 'c', 'dead_lettered', 1)
    n = n + 1
  end
end
return n`)

func (s *Store) move(ctx context.Context, q, to string, ids []string, reason string) (uint64, error) {
	c, cfg, _, err := s.prep(ctx, q)
	if err != nil {
		return 0, err
	}
	var total uint64
	run := func(seqs []string) error {
		args := []any{to, s.ms(), reason}
		for _, sq := range seqs {
			args = append(args, sq)
		}
		n, err := moveScript.Run(ctx, c, []string{s.key(cfg, q, "")}, args...).Int64()
		total += uint64(max(n, 0))
		return s.mapErr(err)
	}
	if len(ids) > 0 {
		seqs := make([]string, 0, len(ids))
		for _, id := range ids {
			if sq, ok := seqFromID(id); ok {
				seqs = append(seqs, sq)
			}
		}
		return total, run(seqs)
	}
	for { // every dead message, a page at a time (each page leaves the dead set)
		seqs, err := c.ZRange(ctx, s.key(cfg, q, "d"), 0, 999).Result()
		if err != nil {
			return total, s.mapErr(err)
		}
		if len(seqs) == 0 {
			return total, nil
		}
		if err := run(seqs); err != nil {
			return total, err
		}
	}
}

func (s *Store) Requeue(ctx context.Context, req *connect.Request[queuev1.RequeueRequest]) (*connect.Response[queuev1.RequeueResponse], error) {
	n, err := s.move(ctx, req.Msg.Queue, "r", req.Msg.Ids, "")
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&queuev1.RequeueResponse{Requeued: n}), nil
}

func (s *Store) Kill(ctx context.Context, req *connect.Request[queuev1.KillRequest]) (*connect.Response[queuev1.KillResponse], error) {
	if len(req.Msg.Ids) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name the message ids to move to the dead letters"))
	}
	reason := req.Msg.Reason
	if reason == "" {
		reason = "moved to the dead letters by hand"
	}
	n, err := s.move(ctx, req.Msg.Queue, "d", req.Msg.Ids, reason)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&queuev1.KillResponse{Killed: n}), nil
}
