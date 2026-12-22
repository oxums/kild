// Package dbx is the server-side database explorer engine. The Kild server
// opens one short-lived connection to a user's database on the private network
// and browses or queries it for the dashboard; the browser never connects to a
// database (docs/08-data-and-storage.md › Explorer).
//
// Designs it follows:
//   - Read-only by default with an explicit Write mode, like TablePlus "Safe
//     mode" and DBeaver's read-only connections: every console statement runs in
//     a read-only transaction (Postgres BEGIN READ ONLY, MySQL START TRANSACTION
//     READ ONLY, see the Postgres SET TRANSACTION docs and MySQL 8.4 "START
//     TRANSACTION") and is rolled back afterwards.
//   - Server-side time limits: Postgres SET LOCAL statement_timeout, MySQL
//     max_execution_time (SELECT only, MySQL 5.7.8+), MariaDB
//     max_statement_time, MongoDB maxTimeMS, plus a context deadline everywhere.
//   - One statement per run, like the Supabase SQL editor's "run selected":
//     Postgres goes through the extended query protocol, which refuses a second
//     statement on its own; MySQL runs with multiStatements off.
//   - Redis read-only mode trusts the server's own COMMAND INFO flags
//     ("readonly"), the same flags Redis ACL categories (@read/@write) use.
//   - Classify warns before destructive statements (DROP, TRUNCATE, DELETE or
//     UPDATE without WHERE, FLUSHALL…), like DataGrip's and TablePlus's
//     confirmation for unsafe queries.
package dbx

import (
	"context"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Engine names a database family.
type Engine string

const (
	Postgres Engine = "postgres"
	MySQL    Engine = "mysql" // MySQL and MariaDB
	Redis    Engine = "redis" // Redis, Valkey and Dragonfly
	Mongo    Engine = "mongo"
	CouchDB  Engine = "couchdb"
	Qdrant   Engine = "qdrant"
)

// Options bound every connection and query. The API fills them from config
// entries; zero fields fall back to the defaults below.
type Options struct {
	ConnectTimeout   time.Duration // dial + auth
	StatementTimeout time.Duration // per statement/command, server-side where supported and by context
	MaxRows          int           // rows/documents/keys returned per result; more sets Result.Truncated
	MaxCellBytes     int           // longer cell values are cut and end with "…"; sets Result.Truncated
	// Dial replaces the TCP connection (Postgres only): a restored copy is only
	// reachable from inside its container.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// Defaults used for zero Options fields.
const (
	DefaultConnectTimeout   = 10 * time.Second
	DefaultStatementTimeout = 30 * time.Second
	DefaultMaxRows          = 1000
	DefaultMaxCellBytes     = 64 << 10
)

func (o Options) withDefaults() Options {
	if o.ConnectTimeout <= 0 {
		o.ConnectTimeout = DefaultConnectTimeout
	}
	if o.StatementTimeout <= 0 {
		o.StatementTimeout = DefaultStatementTimeout
	}
	if o.MaxRows <= 0 {
		o.MaxRows = DefaultMaxRows
	}
	if o.MaxCellBytes <= 0 {
		o.MaxCellBytes = DefaultMaxCellBytes
	}
	return o
}

// limit is the page size for a request: 0 or anything above MaxRows means MaxRows.
func (o Options) limit(n int) int {
	if n <= 0 || n > o.MaxRows {
		return o.MaxRows
	}
	return n
}

// Client is one open connection. It is meant for a single API request.
type Client interface {
	Objects(ctx context.Context) ([]Object, error)
	Browse(ctx context.Context, r BrowseRequest) (*Result, error)
	Query(ctx context.Context, text string, write bool) (*Result, error)
	Close() error
}

// Object is something that can be browsed.
type Object struct {
	Schema string `json:"schema,omitempty"` // SQL schema, Mongo database
	Name   string `json:"name"`
	Kind   string `json:"kind"` // table, view, collection, keyspace
	Rows   int64  `json:"rows"` // estimate; -1 unknown
}

// BrowseRequest selects one page of one object.
type BrowseRequest struct {
	Schema  string `json:"schema,omitempty"`
	Name    string `json:"name,omitempty"`    // table, collection, or Redis "dbN"
	Key     string `json:"key,omitempty"`     // Redis: show this key's value
	Pattern string `json:"pattern,omitempty"` // Redis SCAN MATCH
	Cursor  string `json:"cursor,omitempty"`
	Limit   int    `json:"limit,omitempty"` // 0: Options.MaxRows; capped at Options.MaxRows
}

// Column describes one result column.
type Column struct {
	Name string `json:"name"`
	Type string `json:"type,omitempty"`
}

// Result is a table of JSON-safe values.
type Result struct {
	Columns   []Column `json:"columns"`
	Rows      [][]any  `json:"rows"`
	Affected  int64    `json:"affected,omitempty"`
	Command   string   `json:"command,omitempty"`
	Truncated bool     `json:"truncated,omitempty"`
	Next      string   `json:"next,omitempty"`
	ElapsedMs int64    `json:"elapsedMs"`
}

// Classification is a static read of a statement before it runs.
type Classification struct {
	Write     bool   `json:"write"`
	Dangerous bool   `json:"dangerous"`
	Reason    string `json:"reason,omitempty"`
}

// Classify ignores comments and string literals; unknown statements are Write.
func Classify(engine Engine, text string) Classification {
	switch engine {
	case Postgres:
		return classifySQL(text, false)
	case MySQL:
		return classifySQL(text, true)
	case Redis:
		return classifyRedis(text)
	case Mongo:
		return classifyMongo(text)
	case CouchDB:
		return classifyHTTP(text, couchRules)
	case Qdrant:
		return classifyHTTP(text, qdrantRules)
	}
	return Classification{Write: true, Reason: fmt.Sprintf("Kild doesn't know the engine %q, so it treats the statement as a write.", engine)}
}

// Extension is a Postgres extension.
type Extension struct {
	Name             string `json:"name"`
	DefaultVersion   string `json:"defaultVersion,omitempty"`
	InstalledVersion string `json:"installedVersion,omitempty"` // empty: not installed
	Comment          string `json:"comment,omitempty"`
}

// Extensions is implemented by the Postgres client.
type Extensions interface {
	Extensions(ctx context.Context) ([]Extension, error)
	SetExtension(ctx context.Context, name string, on, cascade bool) error
}

// Open connects to the database at url and checks it with a ping.
func Open(ctx context.Context, engine Engine, rawURL string, o Options) (Client, error) {
	o = o.withDefaults()
	m, err := parseTarget(engine, rawURL)
	if err != nil {
		return nil, err
	}
	m.o = o
	ctx, cancel := context.WithTimeout(ctx, o.ConnectTimeout)
	defer cancel()
	var c Client
	switch engine {
	case Postgres:
		c, err = openPostgres(ctx, m, rawURL, o)
	case MySQL:
		c, err = openMySQL(ctx, m, o)
	case Redis:
		c, err = openRedis(ctx, m, rawURL, o)
	case Mongo:
		c, err = openMongo(ctx, m, rawURL, o)
	case CouchDB:
		c, err = openCouchDB(ctx, m)
	case Qdrant:
		c, err = openQdrant(ctx, m)
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

// target is what error messages need to know about the connection.
type target struct {
	engine   Engine
	host     string // host:port
	user     string
	password string
	database string
	u        *url.URL
	o        Options
}

var schemes = map[Engine][]string{
	Postgres: {"postgres", "postgresql"},
	MySQL:    {"mysql", "mariadb"},
	Redis:    {"redis", "rediss", "valkey", "valkeys"},
	Mongo:    {"mongodb"},
	CouchDB:  {"http", "https"},
	Qdrant:   {"http", "https"},
}

var defaultPorts = map[Engine]string{Postgres: "5432", MySQL: "3306", Redis: "6379", Mongo: "27017", CouchDB: "5984", Qdrant: "6333"}

// DefaultPort is the engine's usual TCP port ("" when unknown).
func DefaultPort(e Engine) string { return defaultPorts[e] }

func parseTarget(engine Engine, rawURL string) (*target, error) {
	want, ok := schemes[engine]
	if !ok {
		return nil, &Error{Code: CodeUnsupported, Title: fmt.Sprintf("Kild has no explorer for the engine %q", engine),
			Detail: "The explorer supports postgres, mysql (also MariaDB), redis (also Valkey and Dragonfly), mongo, couchdb and qdrant.",
			Fix:    "Open this database with its own client, or add a sidecar explorer template such as pgweb or CloudBeaver."}
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		// The parse error echoes the URL, password included, so it is not shown.
		return nil, &Error{Code: CodeUnsupported, Title: "The database connection URL is malformed",
			Detail: "Kild couldn't read the host from the connection URL of this database.",
			Fix:    fmt.Sprintf("Check the database's URL variable has the form %s://user:password@host:%s/name and that special characters in the password are percent-encoded.", want[0], defaultPorts[engine])}
	}
	if !contains(want, u.Scheme) {
		return nil, &Error{Code: CodeUnsupported, Title: fmt.Sprintf("The connection URL starts with %q, not %s://", u.Scheme+"://", want[0]),
			Detail: fmt.Sprintf("The %s explorer only opens %s URLs.", engine, strings.Join(want, ":// or ")+"://"),
			Fix:    "Check the database's engine in its template matches the URL, or fix the URL's scheme."}
	}
	t := &target{engine: engine, u: u, host: u.Host, user: u.User.Username()}
	t.password, _ = u.User.Password()
	if u.Port() == "" && engine != Mongo {
		t.host = u.Host + ":" + defaultPorts[engine]
	}
	t.database = strings.TrimPrefix(u.Path, "/")
	return t, nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// offsetCursor parses an offset cursor ("" is 0).
func offsetCursor(t *target, cursor string) (int64, error) {
	if cursor == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil || n < 0 {
		return 0, &Error{Code: CodeSyntax, Title: "The page cursor is invalid",
			Detail: fmt.Sprintf("%q is not a page offset.", cursor),
			Fix:    "Reload the object from its first page.", Err: err}
	}
	return n, nil
}

func elapsed(start time.Time) int64 { return time.Since(start).Milliseconds() }

// conv turns driver values into JSON-safe values, cutting long strings.
type conv struct {
	max       int
	truncated bool
}

func (c *conv) str(s string) string {
	if c.max <= 0 || len(s) <= c.max {
		return s
	}
	c.truncated = true
	i := c.max
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i] + "…"
}

func (c *conv) bytes(b []byte) string {
	if c.max > 0 && 2+2*len(b) > c.max {
		n := max((c.max-2)/2, 0)
		c.truncated = true
		return `\x` + hex.EncodeToString(b[:n]) + "…"
	}
	return `\x` + hex.EncodeToString(b)
}

func (c *conv) float(f float64) any {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return strconv.FormatFloat(f, 'g', -1, 64) // JSON has no NaN or Infinity
	}
	return f
}

func (c *conv) value(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		return c.str(x)
	case bool:
		return x
	case int:
		return int64(x)
	case int8:
		return int64(x)
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case int64:
		return x
	case uint8:
		return int64(x)
	case uint16:
		return int64(x)
	case uint32:
		return int64(x)
	case uint:
		return c.uint(uint64(x))
	case uint64:
		return c.uint(x)
	case float32:
		return c.float(float64(x))
	case float64:
		return c.float(x)
	case *big.Int:
		return c.str(x.String())
	case json.Number: // JSON over HTTP (CouchDB, Qdrant), decoded with UseNumber
		if n, err := x.Int64(); err == nil {
			return n
		}
		if _, err := strconv.ParseUint(string(x), 10, 64); err == nil {
			return c.str(string(x)) // beyond int64: exact, as text
		}
		if f, err := x.Float64(); err == nil {
			return c.float(f)
		}
		return c.str(string(x))
	case []byte:
		return c.bytes(x)
	case [16]byte: // Postgres uuid
		h := hex.EncodeToString(x[:])
		return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
	case time.Time:
		return x.Format(time.RFC3339Nano)
	case time.Duration:
		return x.String()
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = c.value(e)
		}
		return out
	case map[any]any: // Redis RESP3 maps
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[fmt.Sprint(k)] = c.value(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = c.value(e)
		}
		return out
	case []string:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = c.str(e)
		}
		return out
	case error:
		return c.str(x.Error())
	case driver.Valuer: // pgtype.Numeric, Interval, Time…
		if dv, err := x.Value(); err == nil {
			if _, same := dv.(driver.Valuer); !same {
				return c.value(dv)
			}
		}
	}
	if s, ok := v.(fmt.Stringer); ok {
		return c.str(s.String())
	}
	if b, err := json.Marshal(v); err == nil {
		var out any
		if json.Unmarshal(b, &out) == nil {
			if _, isMap := out.(map[string]any); isMap {
				return c.value(out)
			}
		}
	}
	return c.str(fmt.Sprint(v))
}

func (c *conv) uint(u uint64) any {
	if u > math.MaxInt64 {
		return strconv.FormatUint(u, 10)
	}
	return int64(u)
}

// sortedKeys returns a map's keys in order, for stable output.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// isCtxTimeout reports a context deadline (the statement timeout).
func isCtxTimeout(err error) bool { return errors.Is(err, context.DeadlineExceeded) }
