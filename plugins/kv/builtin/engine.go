// Package builtin is kv/builtin (D207, D271): key-value stores kept in
// per-project SQLite files (core/projdb, D202), one file per store, never in
// the system database. The core runs one Engine over its own projdb.Manager
// for every kv resource bound to the built-in store; the kv/builtin component
// runs the same Engine over its state directory, which is what the
// conformance suite drives.
//
// A store is a table keyed by namespace and key holding the value, its
// content type, a version and an expiry. Every write runs on the file's
// single writer (projdb) in one transaction that bumps the store's version
// counter, so reads see earlier writes and versions are a total order: a
// key's version is the store version of its last write, and compare-and-set
// compares it (etcd's mod_revision and Txn compare [etcd-txn]).
//
// Expiry is lazy on read plus a sweeper: an expired key is hidden from every
// read the moment its expiry passes (expires_at <= now), and Sweep deletes
// expired rows in batches, each one an "expire" change. A list is a range scan
// over the (ns, key) index from the cursor, never a LIKE, so a prefix holding
// % or _ is literal and keys written during a listing never make it skip or
// repeat one that was there the whole time.
//
// Changes (put, delete, expire, clear) are also written, in the same
// transaction, to a change log of the last kv.watch.buffer versions. Watch
// reads that log from a version: a restart loses nothing still in it, a
// reader that falls behind its tail gets a resync signal, and the writer
// never waits for a reader (it only wakes them).
package builtin

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/projdb"
	kvv1 "github.com/lu2000luk/kild/gen/kild/kv/v1"
	"github.com/lu2000luk/kild/gen/kild/kv/v1/kvv1connect"
)

// File is the projdb schema family: a store lives in "kv_<suffix>.db".
const File = "kv"

var group = config.GroupOf("Key-value")

// Settings of the built-in store and the limits every store gets.
var (
	SetSync = config.NewEnum("kv.builtin.sync", "full", []string{"full", "normal"}, group, config.In(config.ScopeInstance),
		config.Desc("Built-in key-value durability", "full: a write is synced to disk before it is acknowledged, so it survives a power cut. normal: synced at checkpoints only, faster, and a power cut may lose the last writes (never corrupts the file)."))
	SetFileMax = config.NewInt("kv.file.max_bytes", 2<<30, config.UnitOf("bytes"), config.Range(1<<20, 1<<40), group, config.In(config.ScopeInstance),
		config.Desc("Built-in key-value size limit", "Largest one built-in store's file may grow. Past it, puts are refused (507) while reads and deletes still work: delete keys, give them an expiry, or raise this."))
	SetFileReserve = config.NewInt("kv.file.reserve_percent", 5, config.UnitOf("%"), config.Range(1, 50), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Room kept for deletes", "Share of kv.file.max_bytes that puts may not use, so deletes, expiries and the sweeper on a full store still have room to write."))
	SetKeyMax = config.NewInt("kv.key.max_bytes", 2048, config.UnitOf("bytes"), config.Range(16, 8192), group, config.In(config.ScopeInstance),
		config.Desc("Longest key", "Longest key in bytes (UTF-8). Longer keys are refused (400); keys that are stored already stay. The data API carries keys in the address, so a proxy in front of Kild has to take addresses that long."))
	SetValueMax = config.NewInt("kv.value.max_bytes", 1<<20, config.UnitOf("bytes"), config.Range(1, 64<<20), group, config.In(config.ScopeInstance, config.ScopeProject, config.ScopeEnvironment),
		config.Desc("Largest value", "Largest value a store accepts, unless the resource sets its own valueMaxBytes. Larger values are refused (413): put big files in a bucket and keep their key here. A value also has to fit in dataapi.body.max_bytes."))
	SetWatchBuffer = config.NewInt("kv.watch.buffer", 1024, config.Range(16, 10_000_000), group, config.In(config.ScopeInstance),
		config.Desc("Changes kept for watchers", "How many recent changes each store keeps for watchers that resume (since). A watcher further behind gets 410 and lists again; one that falls this far behind while connected gets a resync event."))
	SetSweepBatch = config.NewInt("kv.sweep.batch", 1000, config.Range(10, 1_000_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Expiry sweep batch", "Expired keys the sweeper deletes per transaction, so a large sweep never holds a store's writer for long."))
	SetClearBatch = config.NewInt("kv.clear.batch", 10_000, config.Range(100, 1_000_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Namespace clear batch", "Keys clearing a namespace deletes per transaction. An interrupted clear resumes where it stopped when run again."))
	SetWatchPoll = config.NewDuration("kv.watch.poll", time.Second, config.UnitOf("ms"), config.Range(10, 60_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Watch recheck", "How often a watcher looks for changes when nothing woke it. A write wakes watchers of its store at once."))
)

// Defaults are the settings a store gets for what Ensure leaves at zero.
var Defaults = &kvv1.Settings{ValueMaxBytes: 1 << 20, KeyMaxBytes: 2048}

func init() {
	projdb.Register(projdb.Schema{Name: File, Family: true,
		Options: func(cfg *config.Resolver) projdb.FileOptions {
			return projdb.FileOptions{MaxBytes: int64(SetFileMax.Get(cfg, config.Instance)), MaxBytesSetting: SetFileMax.Key,
				Synchronous: strings.ToUpper(SetSync.Get(cfg, config.Instance))}
		},
		Migrations: []string{
			// 1: entries, the change log, namespace counters, settings. Never edit: add a step.
			// A rowid table with a unique index, not WITHOUT ROWID: values reach a MiB.
			`CREATE TABLE entries (
				id           INTEGER PRIMARY KEY,
				ns           TEXT    NOT NULL,
				key          TEXT    NOT NULL,
				value        BLOB    NOT NULL,
				content_type TEXT    NOT NULL DEFAULT '',
				version      INTEGER NOT NULL,
				expires_at   INTEGER NOT NULL DEFAULT 0 -- unix ms; 0: never
			);
			CREATE UNIQUE INDEX entries_key ON entries (ns, key);
			CREATE INDEX entries_expiry ON entries (expires_at) WHERE expires_at > 0;
			CREATE TABLE changes (
				version    INTEGER PRIMARY KEY,
				type       INTEGER NOT NULL, -- kv.v1 EventType
				ns         TEXT    NOT NULL,
				key        TEXT    NOT NULL,
				expires_at INTEGER NOT NULL DEFAULT 0
			);
			CREATE TABLE namespaces (ns TEXT PRIMARY KEY, keys INTEGER NOT NULL) WITHOUT ROWID;
			CREATE TABLE meta (k TEXT PRIMARY KEY, v BLOB NOT NULL) WITHOUT ROWID;
			INSERT INTO meta (k, v) VALUES ('version', 0);`,
			// 2: what kind of write a change was (kv.v1 ChangeCause, D314).
			`ALTER TABLE changes ADD COLUMN cause INTEGER NOT NULL DEFAULT 0;`,
		}})
}

// Engine serves kild.kv.v1 over projdb files.
type Engine struct {
	kvv1connect.UnimplementedKVServiceHandler
	db    *projdb.Manager
	cfg   *config.Resolver
	Now   func() time.Time // tests move the clock; nil: time.Now
	store string

	mu sync.Mutex
	ss map[string]*kvstore

	onClearBatch func() // tests: runs after each committed batch of Clear
}

// NewEngine makes an Engine over db. store names it in Capabilities ("builtin", "fake").
func NewEngine(db *projdb.Manager, cfg *config.Resolver, store string) *Engine {
	if cfg == nil {
		cfg = config.NewResolver(nil, nil)
	}
	if store == "" {
		store = "builtin"
	}
	return &Engine{db: db, cfg: cfg, store: store, ss: map[string]*kvstore{}}
}

var _ kvv1connect.KVServiceHandler = (*Engine)(nil)

type kvstore struct {
	project, file string

	mu       sync.Mutex
	settings *kvv1.Settings
	wake     chan struct{} // closed after every committed change
	retired  bool          // another store took its place: its watchers list again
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

// FileName is the projdb file of a kv resource: "kv_" and the id's lowercase
// ULID part, or a hash of the id when it has none.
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
		return "", "", connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("store name %q: use <project id>/<resource id>", name))
	}
	return project, FileName(id), nil
}

// s finds a store; create makes its file (Ensure), else a missing one is NotFound.
func (e *Engine) s(name string, create bool) (*kvstore, error) {
	e.mu.Lock()
	s := e.ss[name]
	e.mu.Unlock()
	if s != nil {
		return s, nil
	}
	project, file, err := split(name)
	if err != nil {
		return nil, err
	}
	if !create && !e.db.Exists(project, file) {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("key-value store %s does not exist: apply the change that adds it, or check the resource id", name))
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if s = e.ss[name]; s == nil {
		s = &kvstore{project: project, file: file, wake: make(chan struct{})}
		e.ss[name] = s
	}
	return s, nil
}

func (e *Engine) write(ctx context.Context, s *kvstore, fn func(tx *sql.Tx) error) error {
	return mapErr(e.db.Write(ctx, s.project, s.file, fn))
}

func (e *Engine) read(ctx context.Context, s *kvstore, fn func(r projdb.Querier) error) error {
	return mapErr(e.db.Read(ctx, s.project, s.file, fn))
}

func (e *Engine) snapshot(ctx context.Context, s *kvstore, fn func(r projdb.Querier) error) error {
	return mapErr(e.db.Snapshot(ctx, s.project, s.file, fn))
}

func mapErr(err error) error {
	var ce *connect.Error
	switch {
	case err == nil, errors.As(err, &ce):
		return err
	case errors.Is(err, projdb.ErrFull):
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("the key-value store is full: %w. Reads, deletes and expiries still work: delete keys or give them an expiry to make room", err))
	case errors.Is(err, projdb.ErrCorrupt), errors.Is(err, projdb.ErrClosed):
		return connect.NewError(connect.CodeUnavailable, err)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeCanceled, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}

func (e *Engine) notify(s *kvstore) {
	s.mu.Lock()
	close(s.wake)
	s.wake = make(chan struct{})
	s.mu.Unlock()
}

func (s *kvstore) waitCh() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wake
}

// settingsOf are the store's stored settings (cached), defaults filled in.
func (e *Engine) settingsOf(ctx context.Context, s *kvstore) (*kvv1.Settings, error) {
	s.mu.Lock()
	cur := s.settings
	s.mu.Unlock()
	if cur != nil {
		return cur, nil
	}
	var raw []byte
	err := e.read(ctx, s, func(r projdb.Querier) error {
		err := r.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = 'settings'`).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	cur = &kvv1.Settings{}
	if len(raw) > 0 {
		if err := protojson.Unmarshal(raw, cur); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("read the store's settings: %w", err))
		}
	}
	cur = withDefaults(cur)
	s.mu.Lock()
	s.settings = cur
	s.mu.Unlock()
	return cur, nil
}

func withDefaults(s *kvv1.Settings) *kvv1.Settings {
	out := &kvv1.Settings{ValueMaxBytes: s.GetValueMaxBytes(), KeyMaxBytes: s.GetKeyMaxBytes(), MaxStoreBytes: s.GetMaxStoreBytes()}
	if out.ValueMaxBytes == 0 {
		out.ValueMaxBytes = Defaults.ValueMaxBytes
	}
	if out.KeyMaxBytes == 0 {
		out.KeyMaxBytes = Defaults.KeyMaxBytes
	}
	return out
}

// ---- validation (shared with core/kvs, which checks before calling a store) ----

// StoreKey says why a store cannot keep a key ("" when it can): any
// non-empty UTF-8 up to the limit, which is what Redis clients write
// (cache:http://host/, D314).
func StoreKey(key string, maxBytes int) string {
	switch {
	case key == "":
		return "the key is empty: use 1 or more characters"
	case len(key) > maxBytes:
		return fmt.Sprintf("the key is %d bytes, over the limit of %d (kv.key.max_bytes): use a shorter key, or a hash of the long one", len(key), maxBytes)
	case !utf8.ValidString(key):
		return "the key is not valid UTF-8: encode binary keys as hex or base64 first"
	}
	return ""
}

// ValidKey says why a key cannot be used in a URL path ("" when it can).
// StoreKey is the rule everywhere else. Keys of the data API travel in URL
// paths (/v1/data/kv/{id}/keys/{key}), where "." and ".." segments and empty
// segments are rewritten, so those are refused; Cloudflare KV refuses "." and
// ".." for the same reason [cf-kv].
func ValidKey(key string, maxBytes int) string {
	if why := StoreKey(key, maxBytes); why != "" {
		return why
	}
	switch {
	case strings.HasPrefix(key, "/"):
		return "the key starts with \"/\": keys travel in URL paths, where a leading slash is lost. Drop it"
	case strings.Contains(key, "//"):
		return "the key holds \"//\": keys travel in URL paths, where empty segments are merged. Use one slash"
	}
	for _, r := range key {
		if r < 0x20 || r == 0x7f {
			return fmt.Sprintf("the key holds the control character U+%04X: use printable characters", r)
		}
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "." || seg == ".." {
			return "the key holds a \".\" or \"..\" segment: keys travel in URL paths, where those are resolved away. Rename that part"
		}
	}
	return ""
}

// ValidNamespace says why a namespace cannot be used ("" when it can; "" is the default namespace).
func ValidNamespace(ns string) string {
	switch {
	case len(ns) > 128:
		return fmt.Sprintf("the namespace is %d bytes, over 128: use a shorter one", len(ns))
	case !utf8.ValidString(ns):
		return "the namespace is not valid UTF-8"
	}
	for _, r := range ns {
		if r < 0x20 || r == 0x7f {
			return fmt.Sprintf("the namespace holds the control character U+%04X: use printable characters", r)
		}
	}
	return ""
}

func (e *Engine) checkKey(ns, key string, st *kvv1.Settings) error {
	if why := ValidNamespace(ns); why != "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New(why))
	}
	if why := StoreKey(key, int(min(st.KeyMaxBytes, uint32(SetKeyMax.Get(e.cfg, config.Instance))))); why != "" { //nolint:gosec // settings are small
		return connect.NewError(connect.CodeInvalidArgument, errors.New(why))
	}
	return nil
}

func checkValue(n int, st *kvv1.Settings) error {
	if uint64(n) > st.ValueMaxBytes { //nolint:gosec // a length
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("the value is %d bytes, over the store's limit of %d (valueMaxBytes, or kv.value.max_bytes): put large values in a bucket and keep their key here, or raise the limit", n, st.ValueMaxBytes))
	}
	return nil
}

// PrefixEnd is the first string after every string with prefix p in byte
// order, or "" when there is none (p is empty or all 0xff bytes).
func PrefixEnd(p string) string {
	b := []byte(p)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1])
		}
	}
	return ""
}

// ---- write helpers (inside a write transaction) ----

type cur struct {
	id      int64
	version uint64
	expires int64
	value   []byte
	ctype   string
	exists  bool // a row is there (it may be expired)
	live    bool // and not expired
}

func lookup(ctx context.Context, tx *sql.Tx, ns, key string, now int64, withValue bool) (cur, error) {
	var c cur
	q := `SELECT id, version, expires_at, content_type FROM entries WHERE ns = ? AND key = ?`
	args := []any{&c.id, &c.version, &c.expires, &c.ctype}
	if withValue {
		q = `SELECT id, version, expires_at, content_type, value FROM entries WHERE ns = ? AND key = ?`
		args = append(args, &c.value)
	}
	err := tx.QueryRowContext(ctx, q, ns, key).Scan(args...)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	c.exists = true
	c.live = c.expires == 0 || c.expires > now
	return c, nil
}

func (c cur) liveVersion() uint64 {
	if c.live {
		return c.version
	}
	return 0
}

func bump(ctx context.Context, tx *sql.Tx) (uint64, error) {
	var v uint64
	err := tx.QueryRowContext(ctx, `UPDATE meta SET v = v + 1 WHERE k = 'version' RETURNING v`).Scan(&v)
	return v, err
}

func (e *Engine) logChange(ctx context.Context, tx *sql.Tx, v uint64, t kvv1.EventType, ns, key string, exp int64, cause kvv1.ChangeCause) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO changes (version, type, ns, key, expires_at, cause) VALUES (?, ?, ?, ?, ?, ?)`, v, int32(t), ns, key, exp, int32(cause)); err != nil {
		return err
	}
	keep := uint64(max(SetWatchBuffer.Get(e.cfg, config.Instance), 1)) //nolint:gosec // positive
	if v > keep {
		// Bounded: the log only ever holds the last kv.watch.buffer versions.
		if _, err := tx.ExecContext(ctx, `DELETE FROM changes WHERE version <= ?`, v-keep); err != nil {
			return err
		}
	}
	return nil
}

func nsCount(ctx context.Context, tx *sql.Tx, ns string, d int64) error {
	if d == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO namespaces (ns, keys) VALUES (?, ?) ON CONFLICT (ns) DO UPDATE SET keys = keys + excluded.keys`, ns, d); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM namespaces WHERE ns = ? AND keys <= 0`, ns)
	return err
}

// room refuses a put that would eat into the share of the file kept for
// deletes: a file filled to SQLite's page limit could not even run them.
func (e *Engine) room(ctx context.Context, tx *sql.Tx, incoming int64, st *kvv1.Settings) error {
	var pages, free, size int64
	for _, q := range []struct {
		pragma string
		v      *int64
	}{{"page_count", &pages}, {"freelist_count", &free}, {"page_size", &size}} {
		if err := tx.QueryRowContext(ctx, "PRAGMA "+q.pragma).Scan(q.v); err != nil {
			return err
		}
	}
	limit, setting := int64(SetFileMax.Get(e.cfg, config.Instance)), SetFileMax.Key
	if st.MaxStoreBytes > 0 && int64(st.MaxStoreBytes) < limit { //nolint:gosec // bounded by the setting
		limit, setting = int64(st.MaxStoreBytes), "the store's size limit" //nolint:gosec // bounded
	}
	pct := int64(SetFileReserve.Get(e.cfg, config.Instance))
	if used := (pages - free) * size; used+incoming > limit-limit*pct/100 {
		return fmt.Errorf("%w: it holds %d of the %d bytes %s allows, and %d%% is kept free for deletes (kv.file.reserve_percent)", projdb.ErrFull, used, limit, setting, pct)
	}
	return nil
}

type putResult struct {
	applied bool
	version uint64
	expires int64
}

// put writes one key inside tx (the caller bumps nothing: put does).
func (e *Engine) put(ctx context.Context, tx *sql.Tx, p *kvv1.PutRequest, now int64, cause kvv1.ChangeCause) (putResult, error) {
	c, err := lookup(ctx, tx, p.Ns, p.Key, now, false)
	if err != nil {
		return putResult{}, err
	}
	if (p.IfVersion > 0 && c.liveVersion() != p.IfVersion) || (p.IfAbsent && c.live) {
		return putResult{version: c.liveVersion()}, nil
	}
	exp := p.ExpiresAtMs
	if p.KeepTtl {
		exp = 0
		if c.live {
			exp = c.expires
		}
	}
	v, err := bump(ctx, tx)
	if err != nil {
		return putResult{}, err
	}
	value := p.Value
	if value == nil {
		value = []byte{}
	}
	if c.exists {
		_, err = tx.ExecContext(ctx, `UPDATE entries SET value = ?, content_type = ?, version = ?, expires_at = ? WHERE id = ?`, value, p.ContentType, v, exp, c.id)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO entries (ns, key, value, content_type, version, expires_at) VALUES (?, ?, ?, ?, ?, ?)`, p.Ns, p.Key, value, p.ContentType, v, exp)
		if err == nil {
			err = nsCount(ctx, tx, p.Ns, 1)
		}
	}
	if err != nil {
		return putResult{}, err
	}
	return putResult{applied: true, version: v, expires: exp}, e.logChange(ctx, tx, v, kvv1.EventType_EVENT_TYPE_PUT, p.Ns, p.Key, exp, cause)
}

type delResult struct {
	applied, deleted bool
	version          uint64
}

func (e *Engine) del(ctx context.Context, tx *sql.Tx, d *kvv1.DeleteRequest, now int64) (delResult, error) {
	c, err := lookup(ctx, tx, d.Ns, d.Key, now, false)
	if err != nil {
		return delResult{}, err
	}
	if d.IfVersion > 0 && c.liveVersion() != d.IfVersion {
		return delResult{version: c.liveVersion()}, nil
	}
	if !c.exists {
		var v uint64
		err := tx.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = 'version'`).Scan(&v)
		return delResult{applied: true, version: v}, err
	}
	v, err := bump(ctx, tx)
	if err != nil {
		return delResult{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM entries WHERE id = ?`, c.id); err != nil {
		return delResult{}, err
	}
	if err := nsCount(ctx, tx, d.Ns, -1); err != nil {
		return delResult{}, err
	}
	t := kvv1.EventType_EVENT_TYPE_DELETE
	if !c.live { // it had expired: say so, as the sweeper would have
		t = kvv1.EventType_EVENT_TYPE_EXPIRE
	}
	return delResult{applied: true, deleted: c.live, version: v}, e.logChange(ctx, tx, v, t, d.Ns, d.Key, 0, 0)
}

func scanEntry(r interface{ Scan(...any) error }, withValue bool) (*kvv1.Entry, error) {
	var en kvv1.Entry
	var err error
	if withValue {
		err = r.Scan(&en.Ns, &en.Key, &en.ContentType, &en.Version, &en.ExpiresAtMs, &en.Size, &en.Value)
	} else {
		err = r.Scan(&en.Ns, &en.Key, &en.ContentType, &en.Version, &en.ExpiresAtMs, &en.Size)
	}
	if withValue && en.Value == nil {
		en.Value = []byte{}
	}
	return &en, err
}

// ---- RPCs ----

func (e *Engine) GetCapabilities(context.Context, *connect.Request[kvv1.GetCapabilitiesRequest]) (*connect.Response[kvv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&kvv1.GetCapabilitiesResponse{Capabilities: &kvv1.Capabilities{Store: e.store, OrderedList: true, Watch: true, Cas: true, SnapshotExport: true}}), nil
}

func (e *Engine) Ensure(ctx context.Context, req *connect.Request[kvv1.EnsureRequest]) (*connect.Response[kvv1.EnsureResponse], error) {
	s, err := e.s(req.Msg.Store, true)
	if err != nil {
		return nil, err
	}
	st := withDefaults(req.Msg.Settings)
	raw, _ := protojson.Marshal(st)
	if err := e.write(ctx, s, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO meta (k, v) VALUES ('settings', ?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`, raw)
		return err
	}); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.settings = st
	s.mu.Unlock()
	return connect.NewResponse(&kvv1.EnsureResponse{}), nil
}

func (e *Engine) Drop(ctx context.Context, req *connect.Request[kvv1.DropRequest]) (*connect.Response[kvv1.DropResponse], error) {
	project, file, err := split(req.Msg.Store)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	s := e.ss[req.Msg.Store]
	delete(e.ss, req.Msg.Store)
	e.mu.Unlock()
	if err := e.db.Delete(ctx, project, file); err != nil {
		return nil, mapErr(err)
	}
	if s != nil {
		e.notify(s) // watchers look again and find no store
	}
	return connect.NewResponse(&kvv1.DropResponse{}), nil
}

// ---- going back in time (core/timetravel) ----

// CopyStore makes a second store out of a consistent snapshot of one, whose writers go on.
func (e *Engine) CopyStore(ctx context.Context, from, to string) error {
	project, src, err := split(from)
	if err != nil {
		return err
	}
	other, dst, err := split(to)
	if err != nil {
		return err
	}
	if project != other {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s and %s are in two projects: a store stays in its own", from, to))
	}
	return e.fileErr(from, e.db.Copy(ctx, project, src, dst))
}

// CheckStore reads a whole store and reports damage, without changing it.
func (e *Engine) CheckStore(ctx context.Context, name string) error {
	project, file, err := split(name)
	if err != nil {
		return err
	}
	return e.fileErr(name, e.db.Check(ctx, project, file))
}

func (e *Engine) fileErr(name string, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("key-value store %s does not exist: %w", name, err))
	}
	return mapErr(err)
}

// rewindRoom is left between two stores' versions for writes that are on their way during the change.
const rewindRoom = 1 << 20

// Rewind readies a store to take the place of one at version above: its next
// write gets a version neither of them ever used, so an ETag of one never
// matches the other, and its change log starts empty, so watchers list again.
func (e *Engine) Rewind(ctx context.Context, name string, above uint64) error {
	s, err := e.s(name, false)
	if err != nil {
		return err
	}
	return e.write(ctx, s, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE meta SET v = MAX(v, ?) + ? WHERE k = 'version'`, above, rewindRoom); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM changes`)
		return err
	})
}

// Retire ends the open watch streams of a store whose place another one took.
func (e *Engine) Retire(name string) {
	e.mu.Lock()
	s := e.ss[name]
	delete(e.ss, name)
	e.mu.Unlock()
	if s == nil {
		return
	}
	s.mu.Lock()
	s.retired = true
	s.mu.Unlock()
	e.notify(s)
}

func (s *kvstore) isRetired() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.retired
}

func (e *Engine) Stats(ctx context.Context, req *connect.Request[kvv1.StatsRequest]) (*connect.Response[kvv1.StatsResponse], error) {
	s, err := e.s(req.Msg.Store, false)
	if err != nil {
		return nil, err
	}
	out := &kvv1.StatsResponse{KeysKnown: true}
	err = e.read(ctx, s, func(r projdb.Querier) error {
		if err := r.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = 'version'`).Scan(&out.Version); err != nil {
			return err
		}
		rows, err := r.QueryContext(ctx, `SELECT ns, keys FROM namespaces ORDER BY ns`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var n kvv1.NamespaceCount
			if err := rows.Scan(&n.Name, &n.Keys); err != nil {
				return err
			}
			out.Keys += n.Keys
			out.Namespaces = append(out.Namespaces, &n)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if n, err := e.db.Size(s.project, s.file); err == nil {
		out.SizeBytes = uint64(max(n, 0))
	}
	return connect.NewResponse(out), nil
}

const entryCols = `ns, key, content_type, version, expires_at, length(value)`

func (e *Engine) Get(ctx context.Context, req *connect.Request[kvv1.GetRequest]) (*connect.Response[kvv1.GetResponse], error) {
	s, err := e.s(req.Msg.Store, false)
	if err != nil {
		return nil, err
	}
	var en *kvv1.Entry
	err = e.read(ctx, s, func(r projdb.Querier) error {
		var err error
		en, err = scanEntry(r.QueryRowContext(ctx, `SELECT `+entryCols+`, value FROM entries WHERE ns = ? AND key = ? AND (expires_at = 0 OR expires_at > ?)`,
			req.Msg.Ns, req.Msg.Key, e.ms()), true)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no key %q", req.Msg.Key))
	}
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&kvv1.GetResponse{Entry: en}), nil
}

func (e *Engine) BatchGet(ctx context.Context, req *connect.Request[kvv1.BatchGetRequest]) (*connect.Response[kvv1.BatchGetResponse], error) {
	s, err := e.s(req.Msg.Store, false)
	if err != nil {
		return nil, err
	}
	out := make([]*kvv1.Entry, len(req.Msg.Keys))
	now := e.ms()
	err = e.snapshot(ctx, s, func(r projdb.Querier) error {
		for i, k := range req.Msg.Keys {
			en, err := scanEntry(r.QueryRowContext(ctx, `SELECT `+entryCols+`, value FROM entries WHERE ns = ? AND key = ? AND (expires_at = 0 OR expires_at > ?)`, req.Msg.Ns, k, now), true)
			if errors.Is(err, sql.ErrNoRows) {
				en, err = &kvv1.Entry{Ns: req.Msg.Ns, Key: k}, nil
			}
			if err != nil {
				return err
			}
			out[i] = en
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&kvv1.BatchGetResponse{Entries: out}), nil
}

func (e *Engine) Put(ctx context.Context, req *connect.Request[kvv1.PutRequest]) (*connect.Response[kvv1.PutResponse], error) {
	s, err := e.s(req.Msg.Store, false)
	if err != nil {
		return nil, err
	}
	res, err := e.Bulk(ctx, connect.NewRequest(&kvv1.BulkRequest{Store: req.Msg.Store, Ops: []*kvv1.Op{{Op: &kvv1.Op_Put{Put: req.Msg}}}}))
	if err != nil {
		return nil, err
	}
	if !res.Msg.Applied {
		return connect.NewResponse(&kvv1.PutResponse{Version: res.Msg.CurrentVersion}), nil
	}
	exp := req.Msg.ExpiresAtMs
	if req.Msg.KeepTtl { // the bulk knows the kept expiry: read it from the change it wrote
		exp = e.expiryAt(ctx, s, res.Msg.Versions[0])
	}
	return connect.NewResponse(&kvv1.PutResponse{Applied: true, Version: res.Msg.Versions[0], ExpiresAtMs: exp}), nil
}

// expiryAt reads the expiry a change recorded (0 when it is no longer in the log).
func (e *Engine) expiryAt(ctx context.Context, s *kvstore, v uint64) int64 {
	var exp int64
	_ = e.read(ctx, s, func(r projdb.Querier) error {
		return r.QueryRowContext(ctx, `SELECT expires_at FROM changes WHERE version = ?`, v).Scan(&exp)
	})
	return exp
}

func (e *Engine) Delete(ctx context.Context, req *connect.Request[kvv1.DeleteRequest]) (*connect.Response[kvv1.DeleteResponse], error) {
	s, err := e.s(req.Msg.Store, false)
	if err != nil {
		return nil, err
	}
	st, err := e.settingsOf(ctx, s)
	if err != nil {
		return nil, err
	}
	if err := e.checkKey(req.Msg.Ns, req.Msg.Key, st); err != nil {
		return nil, err
	}
	var d delResult
	if err := e.write(ctx, s, func(tx *sql.Tx) error {
		var err error
		d, err = e.del(ctx, tx, req.Msg, e.ms())
		return err
	}); err != nil {
		return nil, err
	}
	if d.applied {
		e.notify(s)
	}
	return connect.NewResponse(&kvv1.DeleteResponse{Applied: d.applied, Deleted: d.deleted, Version: d.version}), nil
}

func (e *Engine) Bulk(ctx context.Context, req *connect.Request[kvv1.BulkRequest]) (*connect.Response[kvv1.BulkResponse], error) {
	s, err := e.s(req.Msg.Store, false)
	if err != nil {
		return nil, err
	}
	st, err := e.settingsOf(ctx, s)
	if err != nil {
		return nil, err
	}
	// Every op is checked first: one bad op refuses all of them.
	var incoming int64
	puts := false
	for i, op := range req.Msg.Ops {
		var ns, key string
		switch o := op.GetOp().(type) {
		case *kvv1.Op_Put:
			ns, key = o.Put.Ns, o.Put.Key
			if err := checkValue(len(o.Put.Value), st); err != nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("op %d: %s", i, message(err)))
			}
			if o.Put.IfAbsent && o.Put.IfVersion > 0 {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("op %d: set if_version or if_absent, not both", i))
			}
			if o.Put.ExpiresAtMs < 0 {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("op %d: the expiry is negative", i))
			}
			incoming += int64(len(o.Put.Value) + len(o.Put.Key))
			puts = true
		case *kvv1.Op_Delete:
			ns, key = o.Delete.Ns, o.Delete.Key
		default:
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("op %d is neither a put nor a delete", i))
		}
		if err := e.checkKey(ns, key, st); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("op %d: %s", i, message(err)))
		}
	}
	out := &kvv1.BulkResponse{FailedIndex: -1}
	if len(req.Msg.Ops) == 0 {
		out.Applied = true
		return connect.NewResponse(out), nil
	}
	errCond := errors.New("condition failed")
	err = e.write(ctx, s, func(tx *sql.Tx) error {
		out.Versions = make([]uint64, 0, len(req.Msg.Ops))
		if puts {
			if err := e.room(ctx, tx, incoming, st); err != nil {
				return err
			}
		}
		now := e.ms()
		for i, op := range req.Msg.Ops {
			switch o := op.GetOp().(type) {
			case *kvv1.Op_Put:
				r, err := e.put(ctx, tx, o.Put, now, 0)
				if err != nil {
					return err
				}
				if !r.applied {
					out.FailedIndex, out.CurrentVersion = int32(i), r.version //nolint:gosec // bounded by the bulk limit
					return errCond
				}
				out.Versions = append(out.Versions, r.version)
			case *kvv1.Op_Delete:
				r, err := e.del(ctx, tx, o.Delete, now)
				if err != nil {
					return err
				}
				if !r.applied {
					out.FailedIndex, out.CurrentVersion = int32(i), r.version //nolint:gosec // bounded
					return errCond
				}
				out.Versions = append(out.Versions, r.version)
			}
		}
		return nil
	})
	if errors.Is(err, errCond) {
		out.Versions = nil
		return connect.NewResponse(out), nil
	}
	if err != nil {
		return nil, err
	}
	out.Applied = true
	e.notify(s)
	return connect.NewResponse(out), nil
}

func (e *Engine) Incr(ctx context.Context, req *connect.Request[kvv1.IncrRequest]) (*connect.Response[kvv1.IncrResponse], error) {
	s, err := e.s(req.Msg.Store, false)
	if err != nil {
		return nil, err
	}
	st, err := e.settingsOf(ctx, s)
	if err != nil {
		return nil, err
	}
	if err := e.checkKey(req.Msg.Ns, req.Msg.Key, st); err != nil {
		return nil, err
	}
	m := req.Msg
	out := &kvv1.IncrResponse{}
	err = e.write(ctx, s, func(tx *sql.Tx) error {
		now := e.ms()
		c, err := lookup(ctx, tx, m.Ns, m.Key, now, true)
		if err != nil {
			return err
		}
		var n int64
		exp, ctype := m.ExpiresAtMs, "application/json"
		if c.live {
			n, err = strconv.ParseInt(string(c.value), 10, 64)
			if err != nil {
				return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("key %q holds %q, not a whole number, so it cannot be incremented: put a number there first, or use another key", m.Key, preview(c.value)))
			}
			exp, ctype = c.expires, c.ctype
		} else if c.exists {
			if _, err := tx.ExecContext(ctx, `DELETE FROM entries WHERE id = ?`, c.id); err != nil {
				return err
			}
			if err := nsCount(ctx, tx, m.Ns, -1); err != nil {
				return err
			}
		}
		if (m.Delta > 0 && n > math.MaxInt64-m.Delta) || (m.Delta < 0 && n < math.MinInt64-m.Delta) {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("key %q holds %d; adding %d would pass the 64-bit integer range, so nothing changed: reset it or use a second counter", m.Key, n, m.Delta))
		}
		n += m.Delta
		r, err := e.put(ctx, tx, &kvv1.PutRequest{Ns: m.Ns, Key: m.Key, Value: []byte(strconv.FormatInt(n, 10)), ContentType: ctype, ExpiresAtMs: exp}, now, kvv1.ChangeCause_CHANGE_CAUSE_INCR)
		if err != nil {
			return err
		}
		out.Value, out.Version = n, r.version
		return nil
	})
	if err != nil {
		return nil, err
	}
	e.notify(s)
	return connect.NewResponse(out), nil
}

// message is a connect error's text without its code.
func message(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

func preview(b []byte) string {
	if len(b) > 40 {
		b = b[:40]
	}
	return strings.ToValidUTF8(string(b), "?")
}

func (e *Engine) Expire(ctx context.Context, req *connect.Request[kvv1.ExpireRequest]) (*connect.Response[kvv1.ExpireResponse], error) {
	s, err := e.s(req.Msg.Store, false)
	if err != nil {
		return nil, err
	}
	st, err := e.settingsOf(ctx, s)
	if err != nil {
		return nil, err
	}
	if err := e.checkKey(req.Msg.Ns, req.Msg.Key, st); err != nil {
		return nil, err
	}
	if req.Msg.ExpiresAtMs < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the expiry is negative: use 0 for never"))
	}
	m := req.Msg
	out := &kvv1.ExpireResponse{}
	err = e.write(ctx, s, func(tx *sql.Tx) error {
		c, err := lookup(ctx, tx, m.Ns, m.Key, e.ms(), false)
		if err != nil {
			return err
		}
		if !c.live {
			return connect.NewError(connect.CodeNotFound, fmt.Errorf("no key %q", m.Key))
		}
		if m.IfVersion > 0 && c.version != m.IfVersion {
			out.Version = c.version
			return nil
		}
		v, err := bump(ctx, tx)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE entries SET version = ?, expires_at = ? WHERE id = ?`, v, m.ExpiresAtMs, c.id); err != nil {
			return err
		}
		out.Applied, out.Version, out.ExpiresAtMs = true, v, m.ExpiresAtMs
		return e.logChange(ctx, tx, v, kvv1.EventType_EVENT_TYPE_PUT, m.Ns, m.Key, m.ExpiresAtMs, kvv1.ChangeCause_CHANGE_CAUSE_TTL)
	})
	if err != nil {
		return nil, err
	}
	if out.Applied {
		e.notify(s)
	}
	return connect.NewResponse(out), nil
}

func (e *Engine) List(ctx context.Context, req *connect.Request[kvv1.ListRequest]) (*connect.Response[kvv1.ListResponse], error) {
	s, err := e.s(req.Msg.Store, false)
	if err != nil {
		return nil, err
	}
	m := req.Msg
	limit := int(min(max(m.Limit, 1), 10_000))
	// The cursor is the last key returned: the next page starts after it, so a
	// key written meanwhile appears once if it sorts later, and none is skipped.
	from, op := m.Prefix, ">="
	if m.Cursor != "" {
		if m.Cursor < m.Prefix {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the cursor is not from a list of this prefix: start again without one"))
		}
		from, op = m.Cursor, ">"
	}
	q := `SELECT ` + entryCols
	if m.Values {
		q += `, value`
	}
	q += ` FROM entries WHERE ns = ? AND key ` + op + ` ? AND (expires_at = 0 OR expires_at > ?)`
	args := []any{m.Ns, from, e.ms()}
	if end := PrefixEnd(m.Prefix); end != "" {
		q += ` AND key < ?`
		args = append(args, end)
	}
	q += ` ORDER BY key LIMIT ?`
	args = append(args, limit+1)
	out := &kvv1.ListResponse{}
	err = e.snapshot(ctx, s, func(r projdb.Querier) error {
		if err := r.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = 'version'`).Scan(&out.Version); err != nil {
			return err
		}
		rows, err := r.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			en, err := scanEntry(rows, m.Values)
			if err != nil {
				return err
			}
			out.Entries = append(out.Entries, en)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if len(out.Entries) > limit {
		out.Entries = out.Entries[:limit]
		out.Cursor = out.Entries[limit-1].Key
	}
	return connect.NewResponse(out), nil
}

// Watch streams changes; see WatchTo.
func (e *Engine) Watch(ctx context.Context, req *connect.Request[kvv1.WatchRequest], stream *connect.ServerStream[kvv1.WatchResponse]) error {
	return e.WatchTo(ctx, req.Msg, stream.Send)
}

// ErrTooOld is wrapped in Watch's CodeOutOfRange error.
var ErrTooOld = errors.New("since is older than the changes this store keeps")

// WatchTo sends the changes after m.Since to send as they commit, until ctx
// ends or send fails. A since the log no longer covers is CodeOutOfRange
// before anything is sent; a reader that falls behind the log's tail later
// gets a RESYNC event and the stream ends.
func (e *Engine) WatchTo(ctx context.Context, m *kvv1.WatchRequest, send func(*kvv1.WatchResponse) error) error {
	s, err := e.s(m.Store, false)
	if err != nil {
		return err
	}
	pos := m.Since
	var tail, head uint64
	head, tail, err = e.logBounds(ctx, s)
	if err != nil {
		return err
	}
	switch {
	case m.Since == 0 && !m.FromSince:
		pos = head
	case m.Since > head:
		return connect.NewError(connect.CodeOutOfRange, fmt.Errorf("%w: since %d is ahead of the store (at %d), which happens after it was restored from a backup: list the keys again and watch from the list's version", ErrTooOld, m.Since, head))
	case m.Since+1 < tail:
		return connect.NewError(connect.CodeOutOfRange, fmt.Errorf("%w: since %d, the oldest kept is %d (kv.watch.buffer): list the keys again and watch from the list's version", ErrTooOld, m.Since, tail))
	}
	end := PrefixEnd(m.Prefix)
	beat := time.Duration(m.HeartbeatMs) * time.Millisecond
	last := time.Now()
	for {
		wake := s.waitCh()
		type ev struct {
			v   uint64
			t   int32
			ns  string
			key string
			exp int64
			c   int32
		}
		var evs []ev
		var lost bool
		err := e.read(ctx, s, func(r projdb.Querier) error {
			var oldest sql.NullInt64
			if err := r.QueryRowContext(ctx, `SELECT MIN(version) FROM changes`).Scan(&oldest); err != nil {
				return err
			}
			if oldest.Valid && pos+1 < uint64(oldest.Int64) { //nolint:gosec // versions are positive
				lost = true
				return nil
			}
			rows, err := r.QueryContext(ctx, `SELECT version, type, ns, key, expires_at, cause FROM changes WHERE version > ? ORDER BY version LIMIT 512`, pos)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var x ev
				if err := rows.Scan(&x.v, &x.t, &x.ns, &x.key, &x.exp, &x.c); err != nil {
					return err
				}
				evs = append(evs, x)
			}
			return rows.Err()
		})
		if err != nil {
			return err
		}
		if lost {
			return send(&kvv1.WatchResponse{Type: kvv1.EventType_EVENT_TYPE_RESYNC, Version: pos})
		}
		for _, x := range evs {
			pos = x.v
			if !m.AllNamespaces && x.ns != m.Ns {
				continue
			}
			if x.t != int32(kvv1.EventType_EVENT_TYPE_CLEAR) && (x.key < m.Prefix || (end != "" && x.key >= end)) {
				continue
			}
			if err := send(&kvv1.WatchResponse{Type: kvv1.EventType(x.t), Ns: x.ns, Key: x.key, Version: x.v, ExpiresAtMs: x.exp, Cause: kvv1.ChangeCause(x.c)}); err != nil {
				return err
			}
			last = time.Now()
		}
		if len(evs) == 512 {
			continue // more waiting
		}
		wait := SetWatchPoll.Get(e.cfg, config.Instance)
		if beat > 0 {
			if left := beat - time.Since(last); left <= 0 {
				if err := send(&kvv1.WatchResponse{Type: kvv1.EventType_EVENT_TYPE_PING, Version: pos}); err != nil {
					return err
				}
				last = time.Now()
			} else {
				wait = min(wait, left)
			}
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-wake:
		case <-t.C:
		}
		t.Stop()
		if _, err := e.s(m.Store, false); err != nil {
			return err // dropped while watching
		}
		if s.isRetired() {
			return connect.NewError(connect.CodeOutOfRange, fmt.Errorf("%w: the store went back to another moment: list the keys again and watch from the list's version", ErrTooOld))
		}
	}
}

// logBounds is the store's version and the oldest version its change log holds (0: empty).
func (e *Engine) logBounds(ctx context.Context, s *kvstore) (head, tail uint64, err error) {
	err = e.read(ctx, s, func(r projdb.Querier) error {
		var oldest sql.NullInt64
		if err := r.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = 'version'`).Scan(&head); err != nil {
			return err
		}
		if err := r.QueryRowContext(ctx, `SELECT MIN(version) FROM changes`).Scan(&oldest); err != nil {
			return err
		}
		tail = uint64(max(oldest.Int64, 0))
		if !oldest.Valid {
			tail = head + 1 // nothing kept: only "from now" works
		}
		return nil
	})
	return head, tail, err
}

func (e *Engine) Clear(ctx context.Context, req *connect.Request[kvv1.ClearRequest]) (*connect.Response[kvv1.ClearResponse], error) {
	s, err := e.s(req.Msg.Store, false)
	if err != nil {
		return nil, err
	}
	if why := ValidNamespace(req.Msg.Ns); why != "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(why))
	}
	ns := req.Msg.Ns
	// The clear covers what is there now: keys written after it starts stay.
	var at uint64
	if err := e.write(ctx, s, func(tx *sql.Tx) error {
		var err error
		if at, err = bump(ctx, tx); err != nil {
			return err
		}
		return e.logChange(ctx, tx, at, kvv1.EventType_EVENT_TYPE_CLEAR, ns, "", 0, 0)
	}); err != nil {
		return nil, err
	}
	e.notify(s)
	batch := SetClearBatch.Get(e.cfg, config.Instance)
	var total uint64
	for {
		var n int64
		if err := e.write(ctx, s, func(tx *sql.Tx) error {
			res, err := tx.ExecContext(ctx, `DELETE FROM entries WHERE id IN (SELECT id FROM entries WHERE ns = ? AND version < ? LIMIT ?)`, ns, at, batch)
			if err != nil {
				return err
			}
			if n, err = res.RowsAffected(); err != nil {
				return err
			}
			return nsCount(ctx, tx, ns, -n)
		}); err != nil {
			return nil, err // what was deleted stays deleted: run it again to go on
		}
		total += uint64(n) //nolint:gosec // a row count
		if n < int64(batch) {
			break
		}
		if e.onClearBatch != nil {
			e.onClearBatch()
		}
		if err := ctx.Err(); err != nil {
			return nil, mapErr(err) // what was deleted stays deleted: run it again to go on
		}
	}
	return connect.NewResponse(&kvv1.ClearResponse{Deleted: total}), nil
}

// Export streams entries; see ExportTo.
func (e *Engine) Export(ctx context.Context, req *connect.Request[kvv1.ExportRequest], stream *connect.ServerStream[kvv1.ExportResponse]) error {
	return e.ExportTo(ctx, req.Msg, stream.Send)
}

// ExportTo sends every live entry (of a namespace, or all) with its value,
// in pages of up to 256, read from one snapshot.
func (e *Engine) ExportTo(ctx context.Context, m *kvv1.ExportRequest, send func(*kvv1.ExportResponse) error) error {
	s, err := e.s(m.Store, false)
	if err != nil {
		return err
	}
	now := e.ms()
	return e.snapshot(ctx, s, func(r projdb.Querier) error {
		q := `SELECT ` + entryCols + `, value FROM entries WHERE (expires_at = 0 OR expires_at > ?)`
		args := []any{now}
		if !m.AllNamespaces {
			q += ` AND ns = ?`
			args = append(args, m.Ns)
		}
		rows, err := r.QueryContext(ctx, q+` ORDER BY ns, key`, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		page := &kvv1.ExportResponse{}
		for rows.Next() {
			en, err := scanEntry(rows, true)
			if err != nil {
				return err
			}
			page.Entries = append(page.Entries, en)
			if len(page.Entries) == 256 {
				if err := send(page); err != nil {
					return err
				}
				page = &kvv1.ExportResponse{}
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(page.Entries) > 0 {
			return send(page)
		}
		return nil
	})
}

// Sweep deletes expired keys of store name in batches (kv.sweep.batch), each
// with an EXPIRE change, and returns how many it deleted.
func (e *Engine) Sweep(ctx context.Context, name string) (int, error) {
	s, err := e.s(name, false)
	if err != nil {
		return 0, err
	}
	batch := SetSweepBatch.Get(e.cfg, config.Instance)
	total := 0
	for ctx.Err() == nil {
		n := 0
		err := e.write(ctx, s, func(tx *sql.Tx) error {
			now := e.ms()
			rows, err := tx.QueryContext(ctx, `SELECT id, ns, key FROM entries WHERE expires_at > 0 AND expires_at <= ? ORDER BY expires_at LIMIT ?`, now, batch)
			if err != nil {
				return err
			}
			type row struct {
				id      int64
				ns, key string
			}
			var gone []row
			for rows.Next() {
				var x row
				if err := rows.Scan(&x.id, &x.ns, &x.key); err != nil {
					_ = rows.Close()
					return err
				}
				gone = append(gone, x)
			}
			if err := rows.Close(); err != nil {
				return err
			}
			for _, x := range gone {
				v, err := bump(ctx, tx)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM entries WHERE id = ?`, x.id); err != nil {
					return err
				}
				if err := nsCount(ctx, tx, x.ns, -1); err != nil {
					return err
				}
				if err := e.logChange(ctx, tx, v, kvv1.EventType_EVENT_TYPE_EXPIRE, x.ns, x.key, 0, 0); err != nil {
					return err
				}
			}
			n = len(gone)
			return nil
		})
		if err != nil {
			return total, err
		}
		total += n
		if n > 0 {
			e.notify(s)
		}
		if n < batch {
			break
		}
	}
	return total, ctx.Err()
}

// SweepAll sweeps every store this engine has opened since it started (the
// kv/builtin component's own loop; the core sweeps every kv resource it knows).
// shortcut: a store nobody touched since a restart is not swept here; reads still hide its expired keys. Sweep files from a directory walk if component-mode stores grow big.
func (e *Engine) SweepAll(ctx context.Context) {
	e.mu.Lock()
	names := make([]string, 0, len(e.ss))
	for n := range e.ss {
		names = append(names, n)
	}
	e.mu.Unlock()
	for _, n := range names {
		if ctx.Err() != nil {
			return
		}
		_, _ = e.Sweep(ctx, n) // a failed sweep retries on the next pass; reads hide expired keys meanwhile
	}
}
