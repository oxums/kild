// Package mysql runs Kild's store on MariaDB (10.5+). Like core/store/postgres
// it is a Dialect over core/store/sqlite's code, not a second implementation:
// rewrite.go translates the SQL (emulating UPDATE … RETURNING, which MariaDB
// only gains in 13.0), migrations/ holds the schema twins, and errors map to
// store errors.
//
// Sessions run with sql_mode ANSI_QUOTES, PIPES_AS_CONCAT, STRICT_ALL_TABLES,
// NO_BACKSLASH_ESCAPES and SIMULTANEOUS_ASSIGNMENT (UPDATE … SET reads the old
// row, as in SQLite), utf8mb4, client-side argument interpolation and
// "found rows" (affected = matched rows, as in SQLite). Writers take a row lock
// on kild_store_lock, so they run one at a time like SQLite's single writer.
// MySQL is not supported: it has no RETURNING at all.
package mysql

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/pressly/goose/v3"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/store/sqlite/sqlrw"
)

// Settings, read when the store opens (instance.yaml or KILD_* only).
var (
	setWriters = config.NewInt("store.mariadb.writers", 4,
		config.Desc("MariaDB writer connections", "Connections for write transactions. Writers take turns on a row lock, so more only helps them queue."),
		config.Range(1, 256), config.NeedsRestart(), config.IsAdvanced())
	setReaders = config.NewInt("store.mariadb.readers", 0,
		config.Desc("MariaDB reader connections", "Size of the read pool. 0 picks the number of CPUs, at least 4."),
		config.Range(0, 1024), config.NeedsRestart(), config.IsAdvanced())
	setConnectTimeout = config.NewDuration("store.mariadb.connect_timeout", 10*time.Second,
		config.Desc("MariaDB connect timeout", "How long opening a connection may take before Kild reports the server unreachable."),
		config.Range(100, 600_000), config.UnitOf("ms"), config.NeedsRestart(), config.IsAdvanced())
	setLockTimeout = config.NewDuration("store.mariadb.lock_timeout", 60*time.Second,
		config.Desc("MariaDB lock timeout", "How long a write waits for the writer lock (innodb_lock_wait_timeout), in whole seconds."),
		config.Range(1000, 3_600_000), config.UnitOf("ms"), config.NeedsRestart(), config.IsAdvanced())
	setStatementTimeout = config.NewDuration("store.mariadb.statement_timeout", 0,
		config.Desc("MariaDB statement timeout", "Cancels a single statement running longer than this (max_statement_time). 0 = no limit."),
		config.Range(0, 3_600_000), config.UnitOf("ms"), config.NeedsRestart(), config.IsAdvanced())
	setRewriteCache = config.NewInt("store.mariadb.rewrite_cache", 4096,
		config.Desc("MariaDB statement cache", "Rewritten statements kept in memory."),
		config.Range(16, 1_000_000), config.NeedsRestart(), config.IsAdvanced())
)

// MariaDB 10.5 brought INSERT … RETURNING; SIMULTANEOUS_ASSIGNMENT is 10.3.5.
const minMajor, minMinor = 10, 5

// Collation of every table: byte order without trailing-space padding, like SQLite's BINARY.
const Collation = "utf8mb4_nopad_bin"

const sqlMode = "'ANSI_QUOTES,PIPES_AS_CONCAT,STRICT_ALL_TABLES,NO_BACKSLASH_ESCAPES,SIMULTANEOUS_ASSIGNMENT,NO_ENGINE_SUBSTITUTION,ERROR_FOR_DIVISION_BY_ZERO,NO_ZERO_DATE,NO_ZERO_IN_DATE'"

//go:embed migrations/*.sql
var migrations embed.FS

// Options configures Open.
type Options struct {
	// URL is a go-sql-driver DSN (user:pass@tcp(host:3306)/kild) or a URL
	// (mariadb://user:pass@host:3306/kild; mysql:// works too).
	URL     string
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

// ParseURL accepts a DSN or a mariadb:// / mysql:// URL.
func ParseURL(s string) (*gomysql.Config, error) {
	if u, err := url.Parse(s); err == nil && (u.Scheme == "mariadb" || u.Scheme == "mysql") {
		c := gomysql.NewConfig()
		c.User = u.User.Username()
		c.Passwd, _ = u.User.Password()
		c.Net, c.Addr = "tcp", u.Host
		if u.Port() == "" {
			c.Addr = net.JoinHostPort(u.Hostname(), "3306")
		}
		c.DBName = strings.TrimPrefix(u.Path, "/")
		return c, nil
	}
	return gomysql.ParseDSN(s)
}

func pools(ctx context.Context, dsn string, cfg *config.Resolver) (w, r *sql.DB, err error) {
	if dsn == "" {
		return nil, nil, errors.New("store.engine is mariadb but no database URL is set: set KILD_STORE_URL=mariadb://kild:PASSWORD@HOST:3306/kild (or store.url in instance.yaml)")
	}
	mc, err := ParseURL(dsn)
	if err != nil {
		return nil, nil, fmt.Errorf("the MariaDB URL in store.url / KILD_STORE_URL does not parse (%v): use mariadb://USER:PASSWORD@HOST:3306/DATABASE", err)
	}
	if mc.DBName == "" {
		return nil, nil, errors.New("the MariaDB URL in store.url / KILD_STORE_URL names no database: add it, e.g. mariadb://kild:PASSWORD@HOST:3306/kild")
	}
	c := config.Instance
	mc.ParseTime = false
	mc.InterpolateParams = true
	mc.ClientFoundRows = true
	mc.MultiStatements = false
	mc.Timeout = setConnectTimeout.Get(cfg, c)
	mc.Collation = "utf8mb4_bin"
	if mc.Params == nil {
		mc.Params = map[string]string{}
	}
	mc.Params["sql_mode"] = sqlMode
	mc.Params["time_zone"] = "'+00:00'"
	mc.Params["innodb_lock_wait_timeout"] = strconv.Itoa(max(1, int(setLockTimeout.Get(cfg, c).Seconds())))
	mc.Params["max_statement_time"] = strconv.FormatFloat(setStatementTimeout.Get(cfg, c).Seconds(), 'f', 3, 64)

	ver, err := check(ctx, mc)
	if err != nil {
		return nil, nil, err
	}
	// Writers read committed rows after taking the lock; readers keep one snapshot per transaction.
	isoVar := "tx_isolation"
	if ver >= 11_001 {
		isoVar = "transaction_isolation"
	}
	wc, rc := mc.Clone(), mc.Clone()
	wc.Params[isoVar] = "'READ-COMMITTED'"
	rc.Params[isoVar] = "'REPEATABLE-READ'"
	wConn, err := gomysql.NewConnector(wc)
	if err != nil {
		return nil, nil, err
	}
	rConn, err := gomysql.NewConnector(rc)
	if err != nil {
		return nil, nil, err
	}
	w, r = sql.OpenDB(wConn), sql.OpenDB(rConn)
	n := setWriters.Get(cfg, c)
	w.SetMaxOpenConns(n)
	w.SetMaxIdleConns(n)
	readers := setReaders.Get(cfg, c)
	if readers == 0 {
		readers = max(4, runtime.NumCPU())
	}
	r.SetMaxOpenConns(readers)
	r.SetMaxIdleConns(readers)
	return w, r, nil
}

var versionRe = regexp.MustCompile(`^(\d+)\.(\d+)`)

// check connects once and explains every way that commonly fails. It returns major*1000+minor.
func check(ctx context.Context, mc *gomysql.Config) (int, error) {
	conn, err := gomysql.NewConnector(mc)
	if err != nil {
		return 0, err
	}
	db := sql.OpenDB(conn)
	defer func() { _ = db.Close() }() // a probe; nothing to flush
	where := mc.Addr
	if err := db.PingContext(ctx); err != nil {
		var me *gomysql.MySQLError
		var ne net.Error
		var oe *net.OpError
		switch {
		case errors.As(err, &me) && me.Number == 1045:
			return 0, fmt.Errorf("the MariaDB server at %s refused user %q (%s): check the user and password in KILD_STORE_URL; to create the user run: CREATE USER '%s'@'%%' IDENTIFIED BY '...'; GRANT ALL ON %s.* TO '%s'@'%%';", where, mc.User, me.Message, mc.User, mc.DBName, mc.User)
		case errors.As(err, &me) && me.Number == 1049:
			return 0, fmt.Errorf("the MariaDB server at %s has no database %q: create it with: CREATE DATABASE %s CHARACTER SET utf8mb4 COLLATE %s; GRANT ALL ON %s.* TO '%s'@'%%';", where, mc.DBName, mc.DBName, Collation, mc.DBName, mc.User)
		case errors.As(err, &me) && me.Number == 1044:
			return 0, fmt.Errorf("the MariaDB user %q may not use database %q: run GRANT ALL ON %s.* TO '%s'@'%%';", mc.User, mc.DBName, mc.DBName, mc.User)
		case errors.As(err, &me) && (me.Number == 1193 || me.Number == 1231):
			return 0, fmt.Errorf("the MariaDB server at %s is too old or is MySQL (%s): Kild needs MariaDB %d.%d or newer (MySQL lacks RETURNING)", where, me.Message, minMajor, minMinor)
		case errors.As(err, &me):
			return 0, fmt.Errorf("the MariaDB server at %s: %s (error %d)", where, me.Message, me.Number)
		case errors.As(err, &ne) && ne.Timeout():
			return 0, fmt.Errorf("the MariaDB server at %s did not answer within store.mariadb.connect_timeout (%s): check the host in KILD_STORE_URL, that the server runs, and that a firewall allows the port", where, mc.Timeout)
		case errors.As(err, &oe):
			return 0, fmt.Errorf("cannot reach MariaDB at %s (%v): start the server, or fix the host and port in KILD_STORE_URL", where, oe.Err)
		}
		return 0, fmt.Errorf("cannot connect to MariaDB at %s: %v: check KILD_STORE_URL", where, err)
	}
	var version string
	if err := db.QueryRowContext(ctx, `SELECT VERSION()`).Scan(&version); err != nil {
		return 0, fmt.Errorf("the MariaDB server at %s: read the server version: %w", where, err)
	}
	m := versionRe.FindStringSubmatch(version)
	if !strings.Contains(version, "MariaDB") || m == nil {
		return 0, fmt.Errorf("the server at %s is %s, not MariaDB: Kild needs MariaDB %d.%d or newer (MySQL lacks RETURNING); use MariaDB or Postgres", where, version, minMajor, minMinor)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major*1000+minor < minMajor*1000+minMinor {
		return 0, fmt.Errorf("the MariaDB server at %s is version %s; Kild needs %d.%d or newer (INSERT … RETURNING): upgrade the server", where, version, minMajor, minMinor)
	}
	return major*1000 + minor, nil
}

// ---- the dialect ----

// Dialect is the MariaDB sqlite.Dialect.
type Dialect struct{ cache *sqlrw.Cache[*plan] }

// New returns the dialect with a rewrite cache of n statements.
func New(n int) *Dialect { return &Dialect{cache: &sqlrw.Cache[*plan]{Max: n}} }

func (*Dialect) Name() string { return "mariadb" }

func (*Dialect) Migrate(ctx context.Context, db *sql.DB) error {
	sub, _ := fs.Sub(migrations, "migrations")
	return sqlite.RunMigrations(ctx, db, goose.DialectMySQL, sub, "MariaDB")
}

func (*Dialect) BeginWrite(ctx context.Context, tx *sql.Tx) error {
	// shortcut: one writer at a time, like SQLite; claim jobs with SKIP LOCKED if write contention ever matters.
	_, err := tx.ExecContext(ctx, `SELECT id FROM kild_store_lock WHERE id = 1 FOR UPDATE`)
	return err
}

func (*Dialect) MapErr(err error) error {
	var me *gomysql.MySQLError
	if !errors.As(err, &me) {
		return nil
	}
	switch me.Number {
	case 1062: // ER_DUP_ENTRY
		return fmt.Errorf("%w: %v", store.ErrConflict, err)
	case 1451, 1452: // a row is referenced / refers to a missing row
		return fmt.Errorf("%w: refers to a missing row: %v", store.ErrInvalid, err)
	case 1048, 1364, 1406, 1264, 4025, 3819: // NULL, no default, too long, out of range, CHECK
		return fmt.Errorf("%w: %v", store.ErrInvalid, err)
	case 1205: // ER_LOCK_WAIT_TIMEOUT
		return fmt.Errorf("mariadb: waited store.mariadb.lock_timeout for the writer lock (another write holds it: a long import or the CLI?): %w", err)
	}
	return nil
}

func (d *Dialect) Wrap(q sqlite.Querier) sqlite.Querier { return querier{q, d} }

// ---- dump support ----

func (*Dialect) Catalog(ctx context.Context, q sqlite.Querier) ([]sqlite.Table, error) {
	return sqlite.BuildCatalog(ctx, q,
		`SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_TYPE = 'BASE TABLE'`,
		`SELECT TABLE_NAME, COLUMN_NAME, DATA_TYPE, CASE WHEN EXTRA LIKE '%auto_increment%' THEN 1 ELSE 0 END
			FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND IS_GENERATED = 'NEVER'
			ORDER BY TABLE_NAME, ORDINAL_POSITION`,
		`SELECT TABLE_NAME, COLUMN_NAME FROM information_schema.KEY_COLUMN_USAGE
			WHERE TABLE_SCHEMA = DATABASE() AND CONSTRAINT_NAME = 'PRIMARY' ORDER BY TABLE_NAME, ORDINAL_POSITION`,
		`SELECT DISTINCT TABLE_NAME, REFERENCED_TABLE_NAME FROM information_schema.REFERENTIAL_CONSTRAINTS
			WHERE CONSTRAINT_SCHEMA = DATABASE()`)
}

// ResetSequences has nothing to do: inserting explicit ids moves AUTO_INCREMENT past them.
func (*Dialect) ResetSequences(context.Context, sqlite.Querier, []sqlite.Table) error { return nil }
