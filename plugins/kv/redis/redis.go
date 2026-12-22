// Package redis is kv/redis (D207, D271): key-value stores in a Redis or
// Valkey server the admin runs. A key is a hash (value, content type,
// version, expiry) with Redis's own expiry set to the same moment, so an
// expired key is gone from every read without a sweeper. Writes are Lua
// scripts that bump the store's version counter and check compare-and-set
// conditions in one atomic step (Redis runs a script without interleaving
// other commands); an increment is an optimistic WATCH/MULTI transaction so
// its arithmetic and overflow check run in Go, exactly as kv/builtin does.
//
// It declares no ordered list (List walks SCAN: no order, and a key may come
// twice; a key there the whole time is never missed [redis-scan]), no watch
// and no snapshot export.
//
// Keys, all under one hash tag so a cluster keeps a store on one slot:
// <prefix>:{<store>}:s settings, :v the version counter,
// :k:<namespace length>:<namespace><key> an entry.
package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	goredis "github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/encoding/protojson"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	kvv1 "github.com/lu2000luk/kild/gen/kild/kv/v1"
	"github.com/lu2000luk/kild/gen/kild/kv/v1/kvv1connect"
	"github.com/lu2000luk/kild/plugins/kv/builtin"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "kv/redis"

// Config is the instance config.
type Config struct {
	URL       string `json:"url"`
	Prefix    string `json:"prefix"`
	TimeoutMs int    `json:"timeoutMs"`
	ScanCount int    `json:"scanCount"`
}

var schema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Redis key-value",
  "properties": {
    "url": {"type": "string", "title": "Connection URL", "format": "uri",
      "description": "redis://user:password@host:6379/0, or rediss:// for TLS. Valkey works too.", "writeOnly": true, "x-secret": true, "x-ui": {"order": 1}},
    "prefix": {"type": "string", "default": "kkv", "title": "Key prefix", "pattern": "^[A-Za-z0-9:_-]{1,32}$",
      "description": "Every key Kild writes starts with it, so the server can be shared.", "x-ui": {"order": 2}},
    "timeoutMs": {"type": "integer", "default": 5000, "minimum": 100, "maximum": 60000, "title": "Command timeout",
      "x-ui": {"order": 3, "unit": "ms", "advanced": true}},
    "scanCount": {"type": "integer", "default": 200, "minimum": 10, "maximum": 100000, "title": "Scan batch",
      "description": "How many keys one SCAN step looks at when listing, exporting or clearing (a hint to Redis).", "x-ui": {"order": 4, "advanced": true}}
  }
}`)

func init() { sdk.Register(ID, New) }

// Store serves kild.kv.v1 over one Redis server.
type Store struct {
	kvv1connect.UnimplementedKVServiceHandler
	mu  sync.RWMutex
	rdb *goredis.Client
	cfg Config
}

var _ kvv1connect.KVServiceHandler = (*Store)(nil)

// New is the kv/redis factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	st := &Store{}
	return &sdk.Plugin{
		Info: sdk.Info{ID: ID, Kind: "kv", Version: "0.1.0", DisplayName: "Redis key-value", Icon: "key-round",
			Description: "Key-value stores in a Redis or Valkey server you run: versions and compare-and-set, expiry, lists by prefix (unordered, no watch).",
			Contracts:   map[string][]string{"kv": {"1.0"}}, InstanceSchema: schema, ConfigVersion: 1, LiveReload: true},
		Configure: func(_ context.Context, raw json.RawMessage) error {
			c, err := sdk.Decode[Config](raw)
			if err != nil {
				return err
			}
			return st.Configure(c)
		},
		Mount: func(mux *http.ServeMux, o ...connect.HandlerOption) {
			mux.Handle(kvv1connect.NewKVServiceHandler(st, o...))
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
		c.Prefix = "kkv"
	}
	if c.TimeoutMs <= 0 {
		c.TimeoutMs = 5000
	}
	if c.ScanCount <= 0 {
		c.ScanCount = 200
	}
	u := c.URL
	if u == "" {
		return errors.New("no Redis URL is set: put one in this kv/redis instance's config (url), for example redis://localhost:6379/0")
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
		return nil, s.cfg, connect.NewError(connect.CodeUnavailable, errors.New("kv/redis is not configured yet: set its connection URL in Settings › Components"))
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

func (s *Store) ping(ctx context.Context) error {
	c, _, err := s.client()
	if err != nil {
		return err
	}
	return s.mapErr(c.Ping(ctx).Err())
}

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
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("redis at %s is out of memory (%s): delete keys, give them an expiry, or raise its maxmemory", s.addr(), m))
	case strings.HasPrefix(m, "NOAUTH"), strings.HasPrefix(m, "WRONGPASS"):
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("redis at %s refused the credentials (%s): fix the user and password in kv/redis's connection URL", s.addr(), m))
	case strings.HasPrefix(m, "ERR"), strings.HasPrefix(m, "WRONGTYPE"):
		return connect.NewError(connect.CodeInternal, fmt.Errorf("redis at %s: %s", s.addr(), m))
	}
	return connect.NewError(connect.CodeUnavailable, fmt.Errorf("redis at %s cannot be reached (%v): check that it runs and that Kild can reach it (redis-cli -u <url> ping)", s.addr(), err))
}

func base(cfg Config, store string) string { return cfg.Prefix + ":{" + store + "}:" }

func entryKey(cfg Config, store, ns, key string) string {
	return base(cfg, store) + "k:" + strconv.Itoa(len(ns)) + ":" + ns + key
}

// glob escapes a literal for SCAN MATCH.
func glob(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(`\*?[]`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// settings reads a store's settings; a missing store is NotFound.
func (s *Store) settings(ctx context.Context, store string) (*goredis.Client, Config, *kvv1.Settings, error) {
	c, cfg, err := s.client()
	if err != nil {
		return nil, cfg, nil, err
	}
	raw, err := c.Get(ctx, base(cfg, store)+"s").Bytes()
	if errors.Is(err, goredis.Nil) {
		return nil, cfg, nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("key-value store %s does not exist in Redis at %s: apply the change that adds it, or check that the server was not flushed", store, s.addr()))
	}
	if err != nil {
		return nil, cfg, nil, s.mapErr(err)
	}
	st := &kvv1.Settings{}
	if err := protojson.Unmarshal(raw, st); err != nil {
		return nil, cfg, nil, connect.NewError(connect.CodeInternal, fmt.Errorf("the settings of store %s in Redis are damaged (%v): apply the resource again", store, err))
	}
	if st.ValueMaxBytes == 0 {
		st.ValueMaxBytes = builtin.Defaults.ValueMaxBytes
	}
	if st.KeyMaxBytes == 0 {
		st.KeyMaxBytes = builtin.Defaults.KeyMaxBytes
	}
	return c, cfg, st, nil
}

func checkKey(ns, key string, st *kvv1.Settings) error {
	if why := builtin.ValidNamespace(ns); why != "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New(why))
	}
	if why := builtin.StoreKey(key, int(st.KeyMaxBytes)); why != "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New(why))
	}
	return nil
}

func (s *Store) GetCapabilities(context.Context, *connect.Request[kvv1.GetCapabilitiesRequest]) (*connect.Response[kvv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&kvv1.GetCapabilitiesResponse{Capabilities: &kvv1.Capabilities{Store: "redis", Cas: true}}), nil
}

func (s *Store) Ensure(ctx context.Context, req *connect.Request[kvv1.EnsureRequest]) (*connect.Response[kvv1.EnsureResponse], error) {
	c, cfg, err := s.client()
	if err != nil {
		return nil, err
	}
	if !strings.Contains(req.Msg.Store, "/") {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("store name %q: use <project id>/<resource id>", req.Msg.Store))
	}
	st := req.Msg.Settings
	if st == nil {
		st = &kvv1.Settings{}
	}
	raw, _ := protojson.Marshal(st)
	if err := c.Set(ctx, base(cfg, req.Msg.Store)+"s", raw, 0).Err(); err != nil {
		return nil, s.mapErr(err)
	}
	return connect.NewResponse(&kvv1.EnsureResponse{}), nil
}

// scanAll calls fn with each batch of keys matching pattern.
func (s *Store) scanAll(ctx context.Context, c *goredis.Client, cfg Config, pattern string, fn func(keys []string) error) error {
	var cur uint64
	for {
		keys, next, err := c.Scan(ctx, cur, pattern, int64(cfg.ScanCount)).Result()
		if err != nil {
			return s.mapErr(err)
		}
		if len(keys) > 0 {
			if err := fn(keys); err != nil {
				return err
			}
		}
		if next == 0 {
			return nil
		}
		cur = next
	}
}

func (s *Store) Drop(ctx context.Context, req *connect.Request[kvv1.DropRequest]) (*connect.Response[kvv1.DropResponse], error) {
	c, cfg, err := s.client()
	if err != nil {
		return nil, err
	}
	b := base(cfg, req.Msg.Store)
	if err := s.scanAll(ctx, c, cfg, glob(b)+"k:*", func(keys []string) error { return s.mapErr(c.Unlink(ctx, keys...).Err()) }); err != nil {
		return nil, err
	}
	if err := c.Unlink(ctx, b+"s", b+"v").Err(); err != nil {
		return nil, s.mapErr(err)
	}
	return connect.NewResponse(&kvv1.DropResponse{}), nil
}

func (s *Store) Stats(ctx context.Context, req *connect.Request[kvv1.StatsRequest]) (*connect.Response[kvv1.StatsResponse], error) {
	c, cfg, _, err := s.settings(ctx, req.Msg.Store)
	if err != nil {
		return nil, err
	}
	v, err := c.Get(ctx, base(cfg, req.Msg.Store)+"v").Uint64()
	if err != nil && !errors.Is(err, goredis.Nil) {
		return nil, s.mapErr(err)
	}
	return connect.NewResponse(&kvv1.StatsResponse{Version: v}), nil
}

// read loads entries by their Redis keys (nil for a missing one).
func (s *Store) read(ctx context.Context, c *goredis.Client, keys []string, values bool) ([]*kvv1.Entry, error) {
	pipe := c.Pipeline()
	cmds := make([]*goredis.SliceCmd, len(keys))
	lens := make([]*goredis.IntCmd, len(keys))
	for i, k := range keys {
		f := []string{"t", "r", "e"}
		if values {
			f = append(f, "v")
		}
		cmds[i] = pipe.HMGet(ctx, k, f...)
		lens[i] = pipe.HStrLen(ctx, k, "v")
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, goredis.Nil) {
		return nil, s.mapErr(err)
	}
	out := make([]*kvv1.Entry, len(keys))
	now := time.Now().UnixMilli()
	for i := range keys {
		vals, err := cmds[i].Result()
		if err != nil || len(vals) < 3 || vals[1] == nil {
			continue
		}
		str := func(x any) string { v, _ := x.(string); return v }
		en := &kvv1.Entry{ContentType: str(vals[0])}
		en.Version, _ = strconv.ParseUint(str(vals[1]), 10, 64)
		en.ExpiresAtMs, _ = strconv.ParseInt(str(vals[2]), 10, 64)
		if en.ExpiresAtMs > 0 && en.ExpiresAtMs <= now {
			continue // expired: Redis removes it on its own clock
		}
		en.Size = uint64(max(lens[i].Val(), 0))
		if values {
			en.Value = []byte(str(vals[3]))
		}
		out[i] = en
	}
	return out, nil
}

func (s *Store) Get(ctx context.Context, req *connect.Request[kvv1.GetRequest]) (*connect.Response[kvv1.GetResponse], error) {
	c, cfg, _, err := s.settings(ctx, req.Msg.Store)
	if err != nil {
		return nil, err
	}
	l, err := s.read(ctx, c, []string{entryKey(cfg, req.Msg.Store, req.Msg.Ns, req.Msg.Key)}, true)
	if err != nil {
		return nil, err
	}
	if l[0] == nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no key %q", req.Msg.Key))
	}
	l[0].Ns, l[0].Key = req.Msg.Ns, req.Msg.Key
	return connect.NewResponse(&kvv1.GetResponse{Entry: l[0]}), nil
}

func (s *Store) BatchGet(ctx context.Context, req *connect.Request[kvv1.BatchGetRequest]) (*connect.Response[kvv1.BatchGetResponse], error) {
	c, cfg, _, err := s.settings(ctx, req.Msg.Store)
	if err != nil {
		return nil, err
	}
	keys := make([]string, len(req.Msg.Keys))
	for i, k := range req.Msg.Keys {
		keys[i] = entryKey(cfg, req.Msg.Store, req.Msg.Ns, k)
	}
	l, err := s.read(ctx, c, keys, true)
	if err != nil {
		return nil, err
	}
	for i, en := range l {
		if en == nil {
			en = &kvv1.Entry{}
			l[i] = en
		}
		en.Ns, en.Key = req.Msg.Ns, req.Msg.Keys[i]
	}
	return connect.NewResponse(&kvv1.BatchGetResponse{Entries: l}), nil
}

// bulkScript checks every condition, then applies every op, bumping the
// version counter once per op. KEYS[1] is the counter, KEYS[i+1] op i's
// entry; ARGV holds 7 fields per op: kind (p or d), if_version, if_absent,
// value, content type, expires_at ms, keep_ttl. It answers
// {1, v1, deleted1, exp1, v2, ...} or {0, failed index, current version}.
var bulkScript = goredis.NewScript(`
local n = #KEYS - 1
for i = 1, n do
  local b = (i - 1) * 7
  local cur = tonumber(redis.call('HGET', KEYS[i + 1], 'r') or '0')
  local ifv = tonumber(ARGV[b + 2])
  if (ifv > 0 and cur ~= ifv) or (ARGV[b + 3] == '1' and cur ~= 0) then
    return {0, i - 1, cur}
  end
end
local out = {1}
for i = 1, n do
  local b = (i - 1) * 7
  local k = KEYS[i + 1]
  if ARGV[b + 1] == 'p' then
    local exp = tonumber(ARGV[b + 6])
    if ARGV[b + 7] == '1' then exp = tonumber(redis.call('HGET', k, 'e') or '0') end
    local v = redis.call('INCR', KEYS[1])
    redis.call('HSET', k, 'v', ARGV[b + 4], 't', ARGV[b + 5], 'r', v, 'e', exp)
    if exp > 0 then redis.call('PEXPIREAT', k, exp) else redis.call('PERSIST', k) end
    table.insert(out, v); table.insert(out, 0); table.insert(out, exp)
  else
    if redis.call('EXISTS', k) == 1 then
      local v = redis.call('INCR', KEYS[1])
      redis.call('DEL', k)
      table.insert(out, v); table.insert(out, 1); table.insert(out, 0)
    else
      table.insert(out, tonumber(redis.call('GET', KEYS[1]) or '0')); table.insert(out, 0); table.insert(out, 0)
    end
  end
end
return out`)

type bulkResult struct {
	applied   bool
	failed    int
	current   uint64
	versions  []uint64
	deleted   []bool
	expiresAt []int64
}

func (s *Store) bulk(ctx context.Context, store string, ops []*kvv1.Op) (*bulkResult, error) {
	c, cfg, st, err := s.settings(ctx, store)
	if err != nil {
		return nil, err
	}
	keys := []string{base(cfg, store) + "v"}
	args := make([]any, 0, len(ops)*7)
	for i, op := range ops {
		switch o := op.GetOp().(type) {
		case *kvv1.Op_Put:
			p := o.Put
			if err := checkKey(p.Ns, p.Key, st); err != nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("op %d: %s", i, message(err)))
			}
			if uint64(len(p.Value)) > st.ValueMaxBytes {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("op %d: the value is %d bytes, over the store's limit of %d (valueMaxBytes, or kv.value.max_bytes)", i, len(p.Value), st.ValueMaxBytes))
			}
			if p.IfAbsent && p.IfVersion > 0 {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("op %d: set if_version or if_absent, not both", i))
			}
			keys = append(keys, entryKey(cfg, store, p.Ns, p.Key))
			args = append(args, "p", p.IfVersion, flag(p.IfAbsent), p.Value, p.ContentType, p.ExpiresAtMs, flag(p.KeepTtl))
		case *kvv1.Op_Delete:
			d := o.Delete
			if err := checkKey(d.Ns, d.Key, st); err != nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("op %d: %s", i, message(err)))
			}
			keys = append(keys, entryKey(cfg, store, d.Ns, d.Key))
			args = append(args, "d", d.IfVersion, "0", "", "", 0, "0")
		default:
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("op %d is neither a put nor a delete", i))
		}
	}
	res, err := bulkScript.Run(ctx, c, keys, args...).Int64Slice()
	if err != nil {
		return nil, s.mapErr(err)
	}
	out := &bulkResult{failed: -1}
	if len(res) == 0 {
		return nil, connect.NewError(connect.CodeInternal, errors.New("redis answered the write script with nothing"))
	}
	if res[0] == 0 {
		out.failed, out.current = int(res[1]), uint64(max(res[2], 0))
		return out, nil
	}
	out.applied = true
	for i := 1; i+2 < len(res); i += 3 {
		out.versions = append(out.versions, uint64(max(res[i], 0)))
		out.deleted = append(out.deleted, res[i+1] == 1)
		out.expiresAt = append(out.expiresAt, res[i+2])
	}
	return out, nil
}

func flag(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func message(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

func (s *Store) Put(ctx context.Context, req *connect.Request[kvv1.PutRequest]) (*connect.Response[kvv1.PutResponse], error) {
	r, err := s.bulk(ctx, req.Msg.Store, []*kvv1.Op{{Op: &kvv1.Op_Put{Put: req.Msg}}})
	if err != nil {
		return nil, err
	}
	if !r.applied {
		return connect.NewResponse(&kvv1.PutResponse{Version: r.current}), nil
	}
	return connect.NewResponse(&kvv1.PutResponse{Applied: true, Version: r.versions[0], ExpiresAtMs: r.expiresAt[0]}), nil
}

func (s *Store) Delete(ctx context.Context, req *connect.Request[kvv1.DeleteRequest]) (*connect.Response[kvv1.DeleteResponse], error) {
	r, err := s.bulk(ctx, req.Msg.Store, []*kvv1.Op{{Op: &kvv1.Op_Delete{Delete: req.Msg}}})
	if err != nil {
		return nil, err
	}
	if !r.applied {
		return connect.NewResponse(&kvv1.DeleteResponse{Version: r.current}), nil
	}
	return connect.NewResponse(&kvv1.DeleteResponse{Applied: true, Deleted: r.deleted[0], Version: r.versions[0]}), nil
}

func (s *Store) Bulk(ctx context.Context, req *connect.Request[kvv1.BulkRequest]) (*connect.Response[kvv1.BulkResponse], error) {
	if len(req.Msg.Ops) == 0 {
		return connect.NewResponse(&kvv1.BulkResponse{Applied: true, FailedIndex: -1}), nil
	}
	r, err := s.bulk(ctx, req.Msg.Store, req.Msg.Ops)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&kvv1.BulkResponse{Applied: r.applied, FailedIndex: int32(r.failed), CurrentVersion: r.current, Versions: r.versions}), nil //nolint:gosec // bounded by the bulk limit
}

// incrScript writes an increment's result only when the key is still at the
// version it was read at (a compare-and-set; the arithmetic is Go's).
var incrScript = goredis.NewScript(`
if (redis.call('HGET', KEYS[2], 'r') or '0') ~= ARGV[1] then return {0, 0} end
local v = redis.call('INCR', KEYS[1])
local exp = tonumber(ARGV[4])
redis.call('HSET', KEYS[2], 'v', ARGV[2], 't', ARGV[3], 'r', v, 'e', exp)
if exp > 0 then redis.call('PEXPIREAT', KEYS[2], exp) else redis.call('PERSIST', KEYS[2]) end
return {1, v}`)

func (s *Store) Incr(ctx context.Context, req *connect.Request[kvv1.IncrRequest]) (*connect.Response[kvv1.IncrResponse], error) {
	c, cfg, st, err := s.settings(ctx, req.Msg.Store)
	if err != nil {
		return nil, err
	}
	m := req.Msg
	if err := checkKey(m.Ns, m.Key, st); err != nil {
		return nil, err
	}
	k, vk := entryKey(cfg, m.Store, m.Ns, m.Key), base(cfg, m.Store)+"v"
	for range 100 { // another writer of this key between the read and the script: read again
		vals, err := c.HMGet(ctx, k, "v", "t", "e", "r").Result()
		if err != nil {
			return nil, s.mapErr(err)
		}
		var n int64
		ctype, exp, ver := "application/json", m.ExpiresAtMs, "0"
		if vals[3] != nil {
			raw, _ := vals[0].(string)
			if n, err = strconv.ParseInt(raw, 10, 64); err != nil {
				return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("key %q holds %q, not a whole number, so it cannot be incremented: put a number there first, or use another key", m.Key, preview(raw)))
			}
			ctype, _ = vals[1].(string)
			es, _ := vals[2].(string)
			exp, _ = strconv.ParseInt(es, 10, 64)
			ver, _ = vals[3].(string)
		}
		if (m.Delta > 0 && n > math.MaxInt64-m.Delta) || (m.Delta < 0 && n < math.MinInt64-m.Delta) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("key %q holds %d; adding %d would pass the 64-bit integer range, so nothing changed: reset it or use a second counter", m.Key, n, m.Delta))
		}
		n += m.Delta
		res, err := incrScript.Run(ctx, c, []string{vk, k}, ver, strconv.FormatInt(n, 10), ctype, exp).Int64Slice()
		if err != nil {
			return nil, s.mapErr(err)
		}
		if res[0] == 1 {
			return connect.NewResponse(&kvv1.IncrResponse{Value: n, Version: uint64(max(res[1], 0))}), nil
		}
	}
	return nil, connect.NewError(connect.CodeAborted, fmt.Errorf("key %q changed under 100 increments in a row: retry, or spread the counter over several keys", m.Key))
}

func preview(s string) string {
	if len(s) > 40 {
		s = s[:40]
	}
	return strings.ToValidUTF8(s, "?")
}

var expireScript = goredis.NewScript(`
local cur = redis.call('HGET', KEYS[2], 'r')
if not cur then return {-1, 0} end
cur = tonumber(cur)
local ifv = tonumber(ARGV[2])
if ifv > 0 and cur ~= ifv then return {0, cur} end
local v = redis.call('INCR', KEYS[1])
local exp = tonumber(ARGV[1])
redis.call('HSET', KEYS[2], 'r', v, 'e', exp)
if exp > 0 then redis.call('PEXPIREAT', KEYS[2], exp) else redis.call('PERSIST', KEYS[2]) end
return {1, v}`)

func (s *Store) Expire(ctx context.Context, req *connect.Request[kvv1.ExpireRequest]) (*connect.Response[kvv1.ExpireResponse], error) {
	c, cfg, st, err := s.settings(ctx, req.Msg.Store)
	if err != nil {
		return nil, err
	}
	m := req.Msg
	if err := checkKey(m.Ns, m.Key, st); err != nil {
		return nil, err
	}
	if m.ExpiresAtMs < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the expiry is negative: use 0 for never"))
	}
	res, err := expireScript.Run(ctx, c, []string{base(cfg, m.Store) + "v", entryKey(cfg, m.Store, m.Ns, m.Key)}, m.ExpiresAtMs, m.IfVersion).Int64Slice()
	if err != nil {
		return nil, s.mapErr(err)
	}
	switch res[0] {
	case -1:
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no key %q", m.Key))
	case 0:
		return connect.NewResponse(&kvv1.ExpireResponse{Version: uint64(max(res[1], 0))}), nil
	}
	return connect.NewResponse(&kvv1.ExpireResponse{Applied: true, Version: uint64(max(res[1], 0)), ExpiresAtMs: m.ExpiresAtMs}), nil
}

func (s *Store) List(ctx context.Context, req *connect.Request[kvv1.ListRequest]) (*connect.Response[kvv1.ListResponse], error) {
	c, cfg, _, err := s.settings(ctx, req.Msg.Store)
	if err != nil {
		return nil, err
	}
	m := req.Msg
	var cur uint64
	if m.Cursor != "" {
		if cur, err = strconv.ParseUint(m.Cursor, 10, 64); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the cursor is not from this store's list: start again without one"))
		}
	}
	prefix := entryKey(cfg, m.Store, m.Ns, "")
	want := int(max(m.Limit, 1))
	out := &kvv1.ListResponse{}
	// SCAN may return nothing for a while (MATCH filters after fetching): keep going until a page fills or the scan ends.
	for {
		keys, next, err := c.Scan(ctx, cur, glob(prefix+m.Prefix)+"*", int64(max(cfg.ScanCount, want))).Result()
		if err != nil {
			return nil, s.mapErr(err)
		}
		if len(keys) > 0 {
			l, err := s.read(ctx, c, keys, m.Values)
			if err != nil {
				return nil, err
			}
			for i, en := range l {
				if en == nil {
					continue
				}
				en.Ns, en.Key = m.Ns, strings.TrimPrefix(keys[i], prefix)
				out.Entries = append(out.Entries, en)
			}
		}
		cur = next
		if cur == 0 || len(out.Entries) >= want {
			break
		}
	}
	if cur != 0 {
		out.Cursor = strconv.FormatUint(cur, 10)
	}
	return connect.NewResponse(out), nil
}

func (s *Store) Clear(ctx context.Context, req *connect.Request[kvv1.ClearRequest]) (*connect.Response[kvv1.ClearResponse], error) {
	c, cfg, _, err := s.settings(ctx, req.Msg.Store)
	if err != nil {
		return nil, err
	}
	var n uint64
	err = s.scanAll(ctx, c, cfg, glob(entryKey(cfg, req.Msg.Store, req.Msg.Ns, ""))+"*", func(keys []string) error {
		d, err := c.Unlink(ctx, keys...).Result()
		n += uint64(max(d, 0))
		return s.mapErr(err)
	})
	if err != nil {
		return nil, err
	}
	if err := c.Incr(ctx, base(cfg, req.Msg.Store)+"v").Err(); err != nil {
		return nil, s.mapErr(err)
	}
	return connect.NewResponse(&kvv1.ClearResponse{Deleted: n}), nil
}

func (s *Store) Export(ctx context.Context, req *connect.Request[kvv1.ExportRequest], stream *connect.ServerStream[kvv1.ExportResponse]) error {
	c, cfg, _, err := s.settings(ctx, req.Msg.Store)
	if err != nil {
		return err
	}
	pattern := glob(entryKey(cfg, req.Msg.Store, req.Msg.Ns, "")) + "*"
	if req.Msg.AllNamespaces {
		pattern = glob(base(cfg, req.Msg.Store)) + "k:*"
	}
	return s.scanAll(ctx, c, cfg, pattern, func(keys []string) error {
		l, err := s.read(ctx, c, keys, true)
		if err != nil {
			return err
		}
		page := &kvv1.ExportResponse{}
		for i, en := range l {
			if en == nil {
				continue
			}
			en.Ns, en.Key = splitEntryKey(strings.TrimPrefix(keys[i], base(cfg, req.Msg.Store)+"k:"))
			page.Entries = append(page.Entries, en)
		}
		if len(page.Entries) == 0 {
			return nil
		}
		return stream.Send(page)
	})
}

// splitEntryKey reads "<ns length>:<ns><key>".
func splitEntryKey(s string) (ns, key string) {
	l, rest, ok := strings.Cut(s, ":")
	n, err := strconv.Atoi(l)
	if !ok || err != nil || n < 0 || n > len(rest) {
		return "", s
	}
	return rest[:n], rest[n:]
}
