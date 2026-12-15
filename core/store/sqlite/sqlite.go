// Package sqlite is the SQLite engine of core/store, on the pure-Go
// modernc.org/sqlite driver (no cgo, builds on Windows).
//
// Connections: one writer (database/sql pool capped at 1, transactions begin
// IMMEDIATE so they take the write lock up front and never fail with
// SQLITE_BUSY mid-transaction) and a pool of query-only readers. WAL mode lets
// readers run while the writer commits. Because there is one writer, commit
// order equals event seq order, so the outbox has no gaps to wait for.
package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/pressly/goose/v3"
	sqlite "modernc.org/sqlite"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

// Settings. They are read when the store opens: set them in instance.yaml or
// KILD_* variables (the stored overrides live in this very database).
var (
	setBusyTimeout = config.NewDuration("store.sqlite.busy_timeout", 5*time.Second,
		config.Desc("SQLite busy timeout", "How long a connection waits for a lock held by another process (a backup, the CLI) before failing."),
		config.Range(0, 600_000), config.UnitOf("ms"), config.NeedsRestart(), config.IsAdvanced())
	setReaders = config.NewInt("store.sqlite.readers", 0,
		config.Desc("SQLite reader connections", "Size of the read-only connection pool. 0 picks the number of CPUs, at least 4."),
		config.Range(0, 256), config.NeedsRestart(), config.IsAdvanced())
	setSynchronous = config.NewEnum("store.sqlite.synchronous", "NORMAL", []string{"NORMAL", "FULL"},
		config.Desc("SQLite synchronous mode", "NORMAL is durable against crashes of Kild and safe in WAL mode; FULL also survives power loss of the last commit at the cost of an fsync per commit."),
		config.NeedsRestart(), config.IsAdvanced())
	setCacheSize = config.NewInt("store.sqlite.cache_size", 16384,
		config.Desc("SQLite page cache per connection", "Page cache size for each connection, in KiB."),
		config.Range(512, 4_194_304), config.UnitOf("KiB"), config.NeedsRestart(), config.IsAdvanced())
	setMmapSize = config.NewInt("store.sqlite.mmap_size", 134_217_728,
		config.Desc("SQLite memory-mapped I/O", "Bytes of the database file to memory-map for faster reads. 0 turns it off."),
		config.Range(0, 1<<40), config.UnitOf("bytes"), config.NeedsRestart(), config.IsAdvanced())
	setJournalLimit = config.NewInt("store.sqlite.journal_size_limit", 67_108_864,
		config.Desc("SQLite WAL size limit", "Size the write-ahead log is truncated back to after a checkpoint."),
		config.Range(0, 1<<40), config.UnitOf("bytes"), config.NeedsRestart(), config.IsAdvanced())
	setAutocheckpoint = config.NewInt("store.sqlite.wal_autocheckpoint", 1000,
		config.Desc("SQLite WAL auto-checkpoint", "Pages in the WAL that trigger an automatic checkpoint."),
		config.Range(0, 1_000_000), config.UnitOf("pages"), config.NeedsRestart(), config.IsAdvanced())
	setOptimizeInterval = config.NewDuration("store.sqlite.optimize_interval", 6*time.Hour,
		config.Desc("SQLite optimize interval", "How often PRAGMA optimize refreshes query planner statistics. 0 turns it off."),
		config.Range(0, 7*24*3_600_000), config.UnitOf("ms"), config.IsAdvanced())
)

// Options configures Open.
type Options struct {
	// Path is the database file. Created if missing, with its WAL files beside it.
	Path string
	// Config resolves settings. nil = defaults plus KILD_* variables.
	Config *config.Resolver
	// Secrets seals secret settings at rest. nil = a throwaway in-memory
	// master key (tests only: sealed values do not survive a restart).
	Secrets secrets.Sealer
}

// Store is the SQLite store. It is safe for concurrent use.
type Store struct {
	*conn // reader-side Ops
	w     *sql.DB
	r     *sql.DB
	cfg   *config.Resolver
	sec   secrets.Sealer
	// dialect is nil for SQLite; Postgres and MariaDB reuse this code through it (engine.go).
	dialect Dialect

	hookMu sync.RWMutex
	hooks  []func(store.Commit)
	// commitMu makes commit and its hooks one step, so hooks see commits in seq order.
	// Without it a second writer could commit and announce seq n+1 before the first
	// announced n, and the event bus (which skips seqs at or below the last it sent)
	// would drop n for every live subscriber.
	commitMu sync.Mutex
	stop     chan struct{}
	done     sync.WaitGroup
}

var _ store.Store = (*Store)(nil)

//go:embed migrations/*.sql
var migrations embed.FS

// Open opens (and migrates) the database at opts.Path.
func Open(ctx context.Context, opts Options) (*Store, error) {
	if opts.Path == "" {
		return nil, errors.New("sqlite: Options.Path is required")
	}
	cfg := opts.Config
	if cfg == nil {
		cfg = config.NewResolver(nil, nil)
	}
	c := config.Instance
	pragmas := []string{
		fmt.Sprintf("busy_timeout(%d)", setBusyTimeout.Get(cfg, c).Milliseconds()),
		"journal_mode(WAL)",
		"foreign_keys(1)",
		"synchronous(" + setSynchronous.Get(cfg, c) + ")",
		fmt.Sprintf("cache_size(-%d)", setCacheSize.Get(cfg, c)),
		fmt.Sprintf("mmap_size(%d)", setMmapSize.Get(cfg, c)),
		fmt.Sprintf("journal_size_limit(%d)", setJournalLimit.Get(cfg, c)),
		fmt.Sprintf("wal_autocheckpoint(%d)", setAutocheckpoint.Get(cfg, c)),
		"temp_store(MEMORY)",
	}
	dsn := func(extra ...string) string {
		q := url.Values{}
		for _, p := range append(pragmas, extra...) {
			q.Add("_pragma", p)
		}
		return opts.Path + "?" + q.Encode()
	}
	w, err := sql.Open("sqlite", dsn()+"&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	w.SetConnMaxLifetime(0)
	w.SetConnMaxIdleTime(0)
	if err := w.PingContext(ctx); err != nil {
		_ = w.Close() // the open error is the one to report
		return nil, fmt.Errorf("sqlite: open %s: %w", opts.Path, err)
	}
	if err := migrate(ctx, w); err != nil {
		_ = w.Close() // the open error is the one to report
		return nil, err
	}
	readers := setReaders.Get(cfg, c)
	if readers == 0 {
		readers = max(4, runtime.NumCPU())
	}
	r, err := sql.Open("sqlite", dsn("query_only(1)"))
	if err != nil {
		_ = w.Close() // the open error is the one to report
		return nil, err
	}
	r.SetMaxOpenConns(readers)
	r.SetMaxIdleConns(readers)
	r.SetConnMaxIdleTime(0)

	s := &Store{w: w, r: r, cfg: cfg, sec: opts.Secrets, stop: make(chan struct{})}
	if s.sec == nil {
		s.sec = secrets.NewEphemeral()
	}
	s.conn = &conn{s: s, db: s.wrap(r)}
	if err := s.ensureInstance(ctx); err != nil {
		_ = s.Close() // the ensureInstance error is the one to report
		return nil, err
	}
	s.done.Add(1)
	go s.optimizeLoop()
	return s, nil
}

func migrate(ctx context.Context, db *sql.DB) error {
	sub, _ := fs.Sub(migrations, "migrations")
	p, err := goose.NewProvider(goose.DialectSQLite3, db, sub, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		return fmt.Errorf("sqlite: migrations: %w", err)
	}
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("sqlite: migrate: %w", err)
	}
	return nil
}

func (s *Store) ensureInstance(ctx context.Context) error {
	return s.Tx(ctx, func(t store.Tx) error {
		c := t.(*conn)
		var n int
		if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM instance`).Scan(&n); err != nil || n > 0 {
			return err
		}
		now := ms(now())
		_, err := c.db.ExecContext(ctx, `INSERT INTO instance (id, name, registration_open, created_at, updated_at) VALUES (?, 'Kild', 0, ?, ?)`,
			domain.NewID(domain.PrefixInstance), now, now)
		return err
	})
}

func (s *Store) optimizeLoop() {
	defer s.done.Done()
	for {
		every := setOptimizeInterval.Get(s.cfg, config.Instance)
		if every <= 0 {
			every = time.Hour // re-check the setting hourly while disabled
		}
		select {
		case <-s.stop:
			return
		case <-time.After(every):
			if setOptimizeInterval.Get(s.cfg, config.Instance) > 0 {
				_, _ = s.w.Exec(`PRAGMA optimize`)
			}
		}
	}
}

// Close runs PRAGMA optimize and closes every connection.
func (s *Store) Close() error {
	select {
	case <-s.stop:
		return nil
	default:
		close(s.stop)
	}
	s.done.Wait()
	if s.dialect == nil {
		_, _ = s.w.Exec(`PRAGMA optimize`)
	}
	if s.r == s.w {
		return s.w.Close()
	}
	return errors.Join(s.r.Close(), s.w.Close())
}

// AfterCommit registers a hook that runs after every committed write transaction.
func (s *Store) AfterCommit(f func(store.Commit)) {
	s.hookMu.Lock()
	s.hooks = append(s.hooks, f)
	s.hookMu.Unlock()
}

// Tx runs fn in one IMMEDIATE write transaction.
//
// Inside fn use only the Tx it receives: calling a Store method that writes
// would wait for the single writer connection that fn already holds.
func (s *Store) Tx(ctx context.Context, fn func(store.Tx) error) (err error) {
	sqlTx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin: %w", err)
	}
	if s.dialect != nil {
		if err := s.dialect.BeginWrite(ctx, sqlTx); err != nil {
			_ = sqlTx.Rollback()
			return mapErr(err)
		}
	}
	c := &conn{s: s, db: s.wrap(sqlTx), tx: &txState{}}
	defer func() {
		if p := recover(); p != nil {
			_ = sqlTx.Rollback()
			panic(p)
		}
	}()
	if err = fn(c); err != nil {
		_ = sqlTx.Rollback()
		return err
	}
	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	if err = sqlTx.Commit(); err != nil {
		return fmt.Errorf("sqlite: commit: %w", err)
	}
	if len(c.tx.events) > 0 || c.tx.jobs {
		commit := store.Commit{Events: c.tx.events, JobsChanged: c.tx.jobs}
		s.hookMu.RLock()
		hooks := s.hooks
		s.hookMu.RUnlock()
		for _, h := range hooks {
			h(commit)
		}
	}
	return nil
}

// Read runs fn on one read snapshot.
func (s *Store) Read(ctx context.Context, fn func(store.Ops) error) error {
	sqlTx, err := s.r.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin read: %w", err)
	}
	defer func() { _ = sqlTx.Rollback() }() // ends the read-only snapshot; nothing to undo
	return fn(&conn{s: s, db: s.wrap(sqlTx), readOnly: true})
}

// ConfigStore adapts the store to config.Store.
func (s *Store) ConfigStore() config.Store { return configStore{s} }

type configStore struct{ s *Store }

func (c configStore) ListOverrides(refs []config.Ref) ([]config.Override, error) {
	return c.s.ListOverrides(context.Background(), refs)
}
func (c configStore) SetOverride(o config.Override) error {
	return c.s.SetOverride(context.Background(), o)
}
func (c configStore) DeleteOverride(ref config.Ref, key string) error {
	return c.s.DeleteOverride(context.Background(), ref, key)
}

// ---- conn: one implementation of store.Ops over a pool or a transaction ----

// Querier is the SQL surface the store code runs on: a pool or a transaction,
// possibly wrapped by a Dialect that rewrites the SQLite-dialect SQL.
type Querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) Row
}

// Row is one result row: *sql.Row, or a dialect's emulation of it.
type Row interface {
	Scan(dest ...any) error
	Err() error
}

type querier = Querier

// stdDB is what *sql.DB and *sql.Tx have in common.
type stdDB interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// sqlQuerier adapts *sql.DB and *sql.Tx to Querier.
type sqlQuerier struct{ db stdDB }

func (q sqlQuerier) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return q.db.ExecContext(ctx, query, args...)
}
func (q sqlQuerier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return q.db.QueryContext(ctx, query, args...)
}
func (q sqlQuerier) QueryRowContext(ctx context.Context, query string, args ...any) Row {
	return q.db.QueryRowContext(ctx, query, args...)
}

// wrap adapts a pool or transaction, through the dialect when there is one.
func (s *Store) wrap(db stdDB) Querier {
	if s.dialect != nil {
		return s.dialect.Wrap(sqlQuerier{db})
	}
	return sqlQuerier{db}
}

type conn struct {
	s        *Store
	db       querier
	tx       *txState // non-nil inside a write transaction
	readOnly bool     // inside Read
}

type txState struct {
	events []domain.Event
	jobs   bool
}

// write runs fn in the current transaction, or in a new one.
func (c *conn) write(ctx context.Context, fn func(*conn) error) error {
	if c.tx != nil {
		return fn(c)
	}
	if c.readOnly {
		return errors.New("sqlite: write inside Store.Read")
	}
	return c.s.Tx(ctx, func(t store.Tx) error { return fn(t.(*conn)) })
}

// Emit implements store.Tx.
func (c *conn) Emit(events ...domain.Event) error {
	if c.tx == nil {
		return errors.New("sqlite: Emit outside a transaction")
	}
	ctx := context.Background()
	for _, e := range events {
		if e.Time.IsZero() {
			e.Time = now()
		}
		e.Time = e.Time.UTC().Truncate(time.Millisecond)
		var payload any
		if len(e.Payload) > 0 {
			payload = string(e.Payload)
		}
		if err := c.db.QueryRowContext(ctx,
			`INSERT INTO events (topic, kind, subject_id, actor_id, time, payload) VALUES (?, ?, ?, ?, ?, ?) RETURNING seq`,
			e.Topic, e.Kind, e.SubjectID, e.ActorID, ms(e.Time), payload).Scan(&e.Seq); err != nil {
			return fmt.Errorf("sqlite: emit: %w", err)
		}
		e.Data = nil // ephemeral payloads are never part of a logged event
		c.tx.events = append(c.tx.events, e)
	}
	return nil
}

func (c *conn) emit(ctx context.Context, topic, kind, subject string, v any) error {
	return c.Emit(store.NewEvent(ctx, topic, kind, subject, v))
}

// ---- helpers ----

func now() time.Time           { return time.Now().UTC().Truncate(time.Millisecond) }
func ms(t time.Time) int64     { return t.UnixMilli() }
func fromMS(v int64) time.Time { return time.UnixMilli(v).UTC() }
func nullMS(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}
func ptrMS(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := fromMS(v.Int64)
	return &t
}

func toJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only domain types reach here; they always marshal
	}
	return string(b)
}

func fromJSON(s string, v any) error {
	if s == "" {
		return nil
	}
	return json.Unmarshal([]byte(s), v)
}

func rawOrNil(r json.RawMessage) any {
	if len(r) == 0 {
		return nil
	}
	return string(r)
}

func rawFrom(s sql.NullString) json.RawMessage {
	if !s.Valid || s.String == "" {
		return nil
	}
	return json.RawMessage(s.String)
}

// placeholders returns "?, ?, ?" for n values.
func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

func anys[T any](xs []T) []any {
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// mapErr turns driver errors into store errors.
func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return store.ErrNotFound
	}
	if mapped := mapDialectErr(err); mapped != nil {
		return mapped
	}
	var se *sqlite.Error
	if errors.As(err, &se) {
		switch se.Code() {
		case 2067, 1555: // SQLITE_CONSTRAINT_UNIQUE, SQLITE_CONSTRAINT_PRIMARYKEY
			return fmt.Errorf("%w: %v", store.ErrConflict, err)
		case 787: // SQLITE_CONSTRAINT_FOREIGNKEY
			return fmt.Errorf("%w: refers to a missing row: %v", store.ErrInvalid, err)
		case 275, 1299: // SQLITE_CONSTRAINT_CHECK, SQLITE_CONSTRAINT_NOTNULL
			return fmt.Errorf("%w: %v", store.ErrInvalid, err)
		}
	}
	return err
}

// mustAffect returns ErrNotFound when an UPDATE or DELETE matched nothing.
func mustAffect(res sql.Result, err error) error {
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{store.ErrInvalid}, a...)...)
}

// limit applies the page settings.
func (c *conn) limit(p store.Page) int {
	return store.Limit(c.s.cfg, p)
}

// page trims one extra row fetched to detect a next page.
func page[T any](items []T, limit int, cursor func(T) string) store.List[T] {
	if items == nil {
		items = []T{}
	}
	if len(items) > limit {
		items = items[:limit]
		return store.List[T]{Items: items, Next: cursor(items[limit-1])}
	}
	return store.List[T]{Items: items}
}

type scanner interface{ Scan(dest ...any) error }

// queryAll runs a query and scans every row with scan.
func queryAll[T any](ctx context.Context, db querier, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer func() { _ = rows.Close() }() // iteration errors surface through rows.Err()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, mapErr(rows.Err())
}

func queryOne[T any](ctx context.Context, db querier, scan func(scanner) (T, error), query string, args ...any) (T, error) {
	v, err := scan(db.QueryRowContext(ctx, query, args...))
	return v, mapErr(err)
}
