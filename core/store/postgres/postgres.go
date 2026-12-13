// Package postgres runs Kild's store on Postgres (13+). It is not a second
// implementation: core/store/sqlite's code runs unchanged through a Dialect
// that rewrites its SQL (rewrite.go), migrates this package's schema twins
// (migrations/, same version numbers as SQLite's) and maps Postgres errors.
//
// Writers are serialised with a transaction-scoped advisory lock, exactly like
// SQLite's single writer, so commit order equals outbox seq order and every
// compare-and-swap stays correct. Readers use REPEATABLE READ sessions so
// Store.Read sees one snapshot.
package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/store/sqlite/sqlrw"
)

// Settings, read when the store opens (instance.yaml or KILD_* only).
var (
	setWriters = config.NewInt("store.postgres.writers", 4,
		config.Desc("Postgres writer connections", "Connections for write transactions. Writers take turns on an advisory lock, so more only helps them queue."),
		config.Range(1, 256), config.NeedsRestart(), config.IsAdvanced())
	setReaders = config.NewInt("store.postgres.readers", 0,
		config.Desc("Postgres reader connections", "Size of the read pool. 0 picks the number of CPUs, at least 4."),
		config.Range(0, 1024), config.NeedsRestart(), config.IsAdvanced())
	setConnectTimeout = config.NewDuration("store.postgres.connect_timeout", 10*time.Second,
		config.Desc("Postgres connect timeout", "How long opening a connection may take before Kild reports the server unreachable."),
		config.Range(100, 600_000), config.UnitOf("ms"), config.NeedsRestart(), config.IsAdvanced())
	setLockTimeout = config.NewDuration("store.postgres.lock_timeout", 60*time.Second,
		config.Desc("Postgres lock timeout", "How long a write waits for the writer lock (held by another write, e.g. the CLI) before failing. 0 waits forever."),
		config.Range(0, 3_600_000), config.UnitOf("ms"), config.NeedsRestart(), config.IsAdvanced())
	setStatementTimeout = config.NewDuration("store.postgres.statement_timeout", 0,
		config.Desc("Postgres statement timeout", "Cancels a single statement running longer than this. 0 = no limit."),
		config.Range(0, 3_600_000), config.UnitOf("ms"), config.NeedsRestart(), config.IsAdvanced())
	setRewriteCache = config.NewInt("store.postgres.rewrite_cache", 4096,
		config.Desc("Postgres statement cache", "Rewritten statements kept in memory."),
		config.Range(16, 1_000_000), config.NeedsRestart(), config.IsAdvanced())
)

// minVersion is the oldest Postgres the schema and rewriter are tested against.
const minVersion = 130000

// lockKey is the advisory lock writers take (scoped to the database by Postgres).
const lockKey = 0x6b696c64 // "kild"

//go:embed migrations/*.sql
var migrations embed.FS

// Options configures Open.
type Options struct {
	URL     string           // postgres://user:pass@host:5432/db (or a key=value DSN)
	Config  *config.Resolver // bootstrap settings; nil = defaults plus KILD_*
	Secrets secrets.Sealer
}

// Open connects, checks the server, migrates and opens the store.
func Open(ctx context.Context, o Options) (*sqlite.Store, error) {
	cfg := o.Config
	if cfg == nil {
		cfg = config.NewResolver(nil, nil)
	}
	w, r, err := pools(ctx, o.URL, cfg)
	if err != nil {
		return nil, err
	}
	return sqlite.OpenEngine(ctx, sqlite.EngineOptions{DB: w, ReadDB: r, Dialect: New(setRewriteCache.Get(cfg, config.Instance)), Config: cfg, Secrets: o.Secrets})
}

func pools(ctx context.Context, url string, cfg *config.Resolver) (w, r *sql.DB, err error) {
	if url == "" {
		return nil, nil, errors.New("store.engine is postgres but no database URL is set: set KILD_STORE_URL=postgres://kild:PASSWORD@HOST:5432/kild (or store.url in instance.yaml)")
	}
	pc, err := pgx.ParseConfig(url)
	if err != nil {
		return nil, nil, fmt.Errorf("the Postgres URL in store.url / KILD_STORE_URL does not parse (%v): use postgres://USER:PASSWORD@HOST:5432/DATABASE, percent-encoding special characters in the password", err)
	}
	c := config.Instance
	pc.ConnectTimeout = setConnectTimeout.Get(cfg, c)
	// The store's SQL leans on SQLite's loose typing ("? IS NULL", INSERT … SELECT ?):
	// sending arguments as literals lets Postgres type them in context.
	pc.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	pc.RuntimeParams["application_name"] = "kild"
	pc.RuntimeParams["lock_timeout"] = strconv.FormatInt(setLockTimeout.Get(cfg, c).Milliseconds(), 10)
	pc.RuntimeParams["statement_timeout"] = strconv.FormatInt(setStatementTimeout.Get(cfg, c).Milliseconds(), 10)
	rc := pc.Copy()
	rc.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	rc.RuntimeParams["default_transaction_read_only"] = "on"

	w = stdlib.OpenDB(*pc)
	if err := check(ctx, w, pc); err != nil {
		_ = w.Close() // the check error is the one to report
		return nil, nil, err
	}
	n := setWriters.Get(cfg, c)
	w.SetMaxOpenConns(n)
	w.SetMaxIdleConns(n)
	readers := setReaders.Get(cfg, c)
	if readers == 0 {
		readers = max(4, runtime.NumCPU())
	}
	r = stdlib.OpenDB(*rc)
	r.SetMaxOpenConns(readers)
	r.SetMaxIdleConns(readers)
	return w, r, nil
}

// check pings the server and explains every way that commonly fails.
func check(ctx context.Context, db *sql.DB, pc *pgx.ConnConfig) error {
	where := fmt.Sprintf("%s:%d", pc.Host, pc.Port)
	if err := db.PingContext(ctx); err != nil {
		var pe *pgconn.PgError
		var ne net.Error
		var oe *net.OpError
		switch {
		case errors.As(err, &pe) && (pe.Code == "28P01" || pe.Code == "28000"):
			return fmt.Errorf("the Postgres server at %s refused user %q (%s): check the user and password in KILD_STORE_URL; to create the role run: CREATE ROLE %s LOGIN PASSWORD '...';", where, pc.User, pe.Message, pc.User)
		case errors.As(err, &pe) && pe.Code == "3D000":
			return fmt.Errorf("the Postgres server at %s has no database %q: create it with: CREATE DATABASE %s OWNER %s ENCODING 'UTF8' TEMPLATE template0;", where, pc.Database, pc.Database, pc.User)
		case errors.As(err, &pe):
			return fmt.Errorf("the Postgres server at %s: %s (code %s)", where, pe.Message, pe.Code)
		case errors.As(err, &ne) && ne.Timeout():
			return fmt.Errorf("the Postgres server at %s did not answer within store.postgres.connect_timeout (%s): check the host in KILD_STORE_URL, that the server runs, and that a firewall allows port %d", where, pc.ConnectTimeout, pc.Port)
		case errors.As(err, &oe):
			return fmt.Errorf("cannot reach Postgres at %s (%v): start the server, or fix the host and port in KILD_STORE_URL", where, oe.Err)
		}
		return fmt.Errorf("cannot connect to Postgres at %s: %v: check KILD_STORE_URL", where, err)
	}
	var num int
	var enc string
	if err := db.QueryRowContext(ctx, `SELECT current_setting('server_version_num')::int, current_setting('server_encoding')`).Scan(&num, &enc); err != nil {
		return fmt.Errorf("the Postgres server at %s: read the server version: %w", where, err)
	}
	if num < minVersion {
		return fmt.Errorf("the Postgres server at %s is version %d.%d; Kild needs %d or newer: upgrade the server or use another one", where, num/10000, num%10000, minVersion/10000)
	}
	if enc != "UTF8" {
		return fmt.Errorf("the Postgres database %q uses encoding %s; Kild needs UTF8: create a new one with CREATE DATABASE %s ENCODING 'UTF8' TEMPLATE template0; and move the data with kild db copy", pc.Database, enc, pc.Database)
	}
	return nil
}

// ---- the dialect ----

// Dialect is the Postgres sqlite.Dialect.
type Dialect struct{ cache *sqlrw.Cache[string] }

// New returns the dialect with a rewrite cache of n statements.
func New(n int) *Dialect { return &Dialect{cache: &sqlrw.Cache[string]{Max: n}} }

func (*Dialect) Name() string { return "postgres" }

func (*Dialect) Migrate(ctx context.Context, db *sql.DB) error {
	sub, _ := fs.Sub(migrations, "migrations")
	return sqlite.RunMigrations(ctx, db, goose.DialectPostgres, sub, "Postgres")
}

func (*Dialect) BeginWrite(ctx context.Context, tx *sql.Tx) error {
	// shortcut: one writer at a time, like SQLite; claim jobs with SKIP LOCKED if write contention ever matters.
	_, err := tx.ExecContext(ctx, fmt.Sprintf(`SELECT pg_advisory_xact_lock(%d)`, lockKey))
	return err
}

func (*Dialect) MapErr(err error) error {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return nil
	}
	switch pe.Code {
	case "23505": // unique_violation
		return fmt.Errorf("%w: %v", store.ErrConflict, err)
	case "23503": // foreign_key_violation
		return fmt.Errorf("%w: refers to a missing row: %v", store.ErrInvalid, err)
	case "23502", "23514", "22001", "22003": // not null, check, value too long, out of range
		return fmt.Errorf("%w: %v", store.ErrInvalid, err)
	case "55P03": // lock_not_available
		return fmt.Errorf("postgres: waited store.postgres.lock_timeout for the writer lock (another write holds it: a long import or the CLI?): %w", err)
	}
	return nil
}

func (d *Dialect) Wrap(q sqlite.Querier) sqlite.Querier { return querier{q, d} }

type querier struct {
	q sqlite.Querier
	d *Dialect
}

func (w querier) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return w.q.ExecContext(ctx, w.d.cache.Get(query, Rewrite), normArgs(args)...)
}

func (w querier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return w.q.QueryContext(ctx, w.d.cache.Get(query, Rewrite), normArgs(args)...)
}

func (w querier) QueryRowContext(ctx context.Context, query string, args ...any) sqlite.Row {
	return w.q.QueryRowContext(ctx, w.d.cache.Get(query, Rewrite), normArgs(args)...)
}

// normArgs turns named types into driver values and bools into 0/1 (the schema stores booleans as integers).
func normArgs(args []any) []any {
	out := make([]any, len(args))
	for i, a := range args {
		v, err := driver.DefaultParameterConverter.ConvertValue(a)
		if err != nil {
			out[i] = a // let the driver report it
			continue
		}
		if b, ok := v.(bool); ok {
			v = int64(0)
			if b {
				v = int64(1)
			}
		}
		out[i] = v
	}
	return out
}

// ---- dump support ----

func (*Dialect) Catalog(ctx context.Context, q sqlite.Querier) ([]sqlite.Table, error) {
	return sqlite.BuildCatalog(ctx, q,
		`SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'`,
		`SELECT table_name, column_name, data_type, CASE WHEN column_default LIKE 'nextval(%' THEN 1 ELSE 0 END
			FROM information_schema.columns WHERE table_schema = current_schema() AND is_generated = 'NEVER'
			ORDER BY table_name, ordinal_position`,
		`SELECT k.table_name, k.column_name FROM information_schema.table_constraints c
			JOIN information_schema.key_column_usage k ON k.constraint_schema = c.constraint_schema AND k.constraint_name = c.constraint_name AND k.table_name = c.table_name
			WHERE c.constraint_type = 'PRIMARY KEY' AND c.table_schema = current_schema() ORDER BY k.table_name, k.ordinal_position`,
		`SELECT DISTINCT c.table_name, u.table_name FROM information_schema.table_constraints c
			JOIN information_schema.constraint_column_usage u ON u.constraint_schema = c.constraint_schema AND u.constraint_name = c.constraint_name
			WHERE c.constraint_type = 'FOREIGN KEY' AND c.table_schema = current_schema()`)
}

func (*Dialect) ResetSequences(ctx context.Context, q sqlite.Querier, tables []sqlite.Table) error {
	for _, t := range tables {
		if t.Serial == "" {
			continue
		}
		// is_called = true at the max, so HeadSeq reads it back; an empty table restarts at 1.
		col, tbl := `"`+t.Serial+`"`, `"`+t.Name+`"`
		if _, err := q.ExecContext(ctx, `SELECT setval(pg_get_serial_sequence('`+strings.ReplaceAll(tbl, `'`, `''`)+`', '`+t.Serial+`'), GREATEST(MAX(`+col+`), 1), MAX(`+col+`) IS NOT NULL) FROM `+tbl); err != nil {
			return err
		}
	}
	return nil
}
