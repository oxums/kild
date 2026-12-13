package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"sync"

	"github.com/pressly/goose/v3"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/secrets"
)

// One SQL engine, three dialects: the Go code in this package is the single
// source of truth for every store operation. Postgres (core/store/postgres) and
// MariaDB (core/store/mysql) run it through a Dialect that rewrites the
// SQLite-dialect SQL, migrates their own schema twins and maps their errors.

// Bootstrap settings that choose the engine. Like every store setting they come
// from instance.yaml or KILD_* only (KILD_STORE_ENGINE, KILD_STORE_URL).
var (
	SetEngine = config.NewEnum("store.engine", "sqlite", []string{"sqlite", "postgres", "mariadb"},
		config.Desc("System database engine", "Where Kild keeps its own data. SQLite needs nothing; Postgres (13+) and MariaDB (10.5+) need store.url. Moving an existing instance between engines: stop the server, then `kild db copy --to <engine> --url <dsn>`."),
		config.NeedsRestart(), config.IsAdvanced())
	SetURL = config.NewString("store.url", "",
		config.Desc("System database URL", "Connection string for Postgres (postgres://user:pass@host:5432/kild) or MariaDB (user:pass@tcp(host:3306)/kild). Usually set with KILD_STORE_URL. Ignored for SQLite."),
		config.IsSecret(), config.NeedsRestart(), config.IsAdvanced())
)

// Dialect adapts this package's SQL to another engine.
type Dialect interface {
	// Name is the engine name: "postgres" or "mariadb".
	Name() string
	// Migrate brings the schema up to date (the dialect's goose twins).
	Migrate(ctx context.Context, db *sql.DB) error
	// Wrap returns a Querier that rewrites SQLite-dialect SQL before running it on q.
	Wrap(q Querier) Querier
	// MapErr turns the engine's error into a store error, or returns nil when err is not its own.
	MapErr(err error) error
	// BeginWrite runs first in every write transaction. It serialises writers
	// like SQLite's single writer, so commit order equals outbox seq order.
	BeginWrite(ctx context.Context, tx *sql.Tx) error
	// Catalog lists the data tables (goose's and the dialect's own bookkeeping
	// tables excluded) with their columns, primary key and foreign-key parents.
	Catalog(ctx context.Context, q Querier) ([]Table, error)
	// ResetSequences moves identity sequences past the loaded rows (after LoadTables).
	ResetSequences(ctx context.Context, q Querier, tables []Table) error
}

// EngineOptions configures OpenEngine.
type EngineOptions struct {
	DB      *sql.DB // writer pool; also the reader pool when ReadDB is nil
	ReadDB  *sql.DB // optional reader pool (e.g. sessions defaulting to REPEATABLE READ)
	Dialect Dialect
	Config  *config.Resolver // nil = defaults plus KILD_* variables
	Secrets secrets.Sealer   // nil = a throwaway in-memory key (tests only)
}

// OpenEngine migrates and opens a store on another engine. It owns the pools
// from here on: Close (or a failed open) closes them.
func OpenEngine(ctx context.Context, o EngineOptions) (*Store, error) {
	if o.DB == nil || o.Dialect == nil {
		return nil, errors.New("sqlite: OpenEngine needs DB and Dialect")
	}
	r := o.ReadDB
	if r == nil {
		r = o.DB
	}
	closeAll := func() {
		if r != o.DB {
			_ = r.Close() // the open error is the one to report
		}
		_ = o.DB.Close() // the open error is the one to report
	}
	if err := o.Dialect.Migrate(ctx, o.DB); err != nil {
		closeAll()
		return nil, err
	}
	errMappers.Store(o.Dialect.Name(), o.Dialect.MapErr)
	cfg := o.Config
	if cfg == nil {
		cfg = config.NewResolver(nil, nil)
	}
	s := &Store{w: o.DB, r: r, cfg: cfg, sec: o.Secrets, dialect: o.Dialect, stop: make(chan struct{})}
	if s.sec == nil {
		s.sec = secrets.NewEphemeral()
	}
	s.conn = &conn{s: s, db: s.wrap(r)}
	if err := s.ensureInstance(ctx); err != nil {
		_ = s.Close() // the ensureInstance error is the one to report
		return nil, err
	}
	return s, nil
}

// Engine names the engine behind the store: "sqlite", "postgres" or "mariadb".
func (s *Store) Engine() string {
	if s.dialect == nil {
		return "sqlite"
	}
	return s.dialect.Name()
}

// errMappers holds the MapErr of every dialect opened in this process, so the
// package-level mapErr also understands their errors.
var errMappers sync.Map // name → func(error) error

func mapDialectErr(err error) error {
	var out error
	errMappers.Range(func(_, f any) bool {
		out = f.(func(error) error)(err)
		return out == nil
	})
	return out
}

// ErrRow is a Row that fails with err.
func ErrRow(err error) Row { return errRow{err} }

type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }
func (r errRow) Err() error        { return r.err }

// RunMigrations applies an engine's goose migrations, refusing a database
// that a newer Kild already migrated past what this binary knows.
func RunMigrations(ctx context.Context, db *sql.DB, dialect goose.Dialect, fsys fs.FS, engine string) error {
	p, err := goose.NewProvider(dialect, db, fsys, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		return fmt.Errorf("%s: migrations: %w", engine, err)
	}
	cur, err := p.GetDBVersion(ctx)
	if err != nil {
		return fmt.Errorf("%s: read the schema version (does the user own the database and may it create tables?): %w", engine, err)
	}
	srcs := p.ListSources()
	if latest := srcs[len(srcs)-1].Version; cur > latest {
		return fmt.Errorf("the %s database is at schema version %d, newer than this kild knows (%d): a newer Kild migrated it; run that version or newer (kild update), never an older binary against it", engine, cur, latest)
	}
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("%s: migrate: %w", engine, err)
	}
	return nil
}
