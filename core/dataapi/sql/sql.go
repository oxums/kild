// Package sqlapi is SQL over HTTP for functions (D358): a function that is
// connected to a Postgres, MySQL or MariaDB database on the canvas runs
// statements in it through the data API, because a WebAssembly function has no
// sockets of its own. Off until an admin turns dataapi.sql.enabled on.
//
//	POST /v1/data/sql/{database}        {"query": "select $1::int4 as n", "params": [1]}
//	  200 {"columns":[{"name":"n","type":"int4"}],"rows":[[1]],"rowCount":1,"command":"SELECT"}
//	POST /v1/data/sql/{database}/batch  {"queries": [{"query": "...", "params": []}, ...]}
//	  200 {"results":[{"columns":[],"rows":[],"rowCount":1,"command":"UPDATE"}, ...]}
//
// Parameters are $1, $2 in Postgres and ? in MySQL and MariaDB. Rows are
// arrays, so two columns of one name both arrive. Every request is one
// transaction, also one with a single statement: all of it is kept, or nothing
// is. "readOnly": true makes it a read-only one. An error is a problem document
// (RFC 9457) with a code; in a batch "statement" is the number of the one that
// failed, from 1, and "reason" the code it would have had alone.
//
// With "Accept: application/x-ndjson" a single query is streamed, one JSON
// value a line: {"columns":[...]}, then one array per row, then
// {"done":true,...}, or {"error":{...},"truncated":true} when it broke off. The
// status is 200 by then, so an answer without the "done" line is incomplete.
//
// # Types
//
//	                                               the answer
//	bool, int2, int4, float4, float8               a JSON value; NaN and Infinity are strings
//	tinyint to int, float, double, year            a JSON number
//	int8, bigint (unsigned too), numeric, decimal  a string: a JSON number would lose digits
//	bytea, binary, varbinary, blob, bit, geometry  base64; the column's type tells it from text
//	 (MySQL's), vector (MySQL's)
//	timestamptz                                    2026-01-02T03:04:05.678+00:00
//	timestamp, datetime                            2026-01-02T03:04:05.678, in the database's time zone;
//	                                               MySQL's zero dates stay 0000-00-00T00:00:00
//	date, time                                     as the database writes them
//	json, jsonb                                    the JSON itself (MariaDB's json is a text type: a string)
//	NULL                                           null; an empty string stays ""
//	everything else (uuid, inet, arrays, enums)    a string, as the database writes it
//
// A type pgx has no name for is oid:<number>, its row in pg_type: one the
// database itself defines, and a few of Postgres's own (money, void, timetz).
//
// A parameter is null, true, a number (sent with the digits as written), a
// string, {"base64": "..."} for bytes, or another object or array, which is
// sent as JSON text.
//
// # Safety
//
// Three walls, the first being the one that counts.
//
// The database's own rights: every function has a login role of its own in
// each database it is connected to, which may read and change the tables of
// dataapi.sql.schemas and nothing else (postgres.go, mysql.go). Kild logs in as
// that role. It does not switch to it from another one, because a statement can
// undo SET ROLE. Neon's proxy does the same with the user's own login
// (https://github.com/neondatabase/neon/blob/main/proxy/src/serverless/sql_over_http.rs).
//
// The protocol: values are bound and never written into the text
// (https://cheatsheetseries.owasp.org/cheatsheets/SQL_Injection_Prevention_Cheat_Sheet.html),
// and the server itself refuses a second statement in the extended protocol
// (https://www.postgresql.org/docs/18/protocol-flow.html#PROTOCOL-FLOW-EXT-QUERY)
// and in a prepared statement.
//
// The first word: only statements that read or change rows are passed on
// (scan.go), so a transaction cannot be ended from inside, and COPY, which
// runs programs for those who may (https://www.postgresql.org/docs/18/sql-copy.html),
// never gets there.
//
// A batch is a list in one request and not a session that a client keeps open,
// like D1's (https://developers.cloudflare.com/d1/worker-api/d1-database/), so
// no transaction outlives dataapi.sql.timeout. Kild's clock ends it, in the
// database too: a statement may switch off a time limit the database has.
//
// What is not stopped: a role sees the catalog (names of tables and roles,
// the text of functions) of its database, runs every function that PUBLIC may
// (which includes what an extension brings: with dblink installed, a statement
// can open connections from the database's own place in the network), and
// takes the locks and the processor time its statements need.
package sqlapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
)

var (
	group  = config.GroupOf("Data API")
	scoped = config.In(config.ScopeInstance, config.ScopeProject)
	ms     = config.UnitOf("ms")
)

// Settings.
var (
	SetEnabled = config.NewBool("dataapi.sql.enabled", false, group, config.In(config.ScopeInstance), config.IsDangerous(),
		config.Desc("SQL over HTTP for functions", "Lets a function run SQL in every Postgres, MySQL and MariaDB database it has a line to on the canvas, over HTTP (POST /v1/data/sql/{database}). "+
			"It does so as a database role of its own, which may read and change all tables of the schemas in dataapi.sql.schemas (in MySQL and MariaDB: of its database) and nothing else, whatever the variable that draws the line holds. Off: no function can. What it opens, what was attacked and what stays open: docs/34-function-services-security.md."))
	SetMaxRows = config.NewInt("dataapi.sql.max_rows", 10_000, group, scoped, config.Range(1, 10_000_000),
		config.Desc("SQL over HTTP: most rows", "Rows one request may get, all statements of a batch together. Past it the statement is stopped, nothing it changed is kept, and the answer is 413 with the rows so far."))
	SetMaxBytes = config.NewInt("dataapi.sql.max_bytes", 10<<20, group, scoped, config.UnitOf("bytes"), config.Range(1024, 1<<30),
		config.Desc("SQL over HTTP: largest answer", "Bytes of rows one request may get, which is also about the memory it takes in Kild. Past it the answer is 413 with the rows so far."))
	SetTimeout = config.NewDuration("dataapi.sql.timeout", 10*time.Second, group, scoped, ms, config.Range(100, 3_600_000),
		config.Desc("SQL over HTTP: time limit", "How long one request may take, all statements of a batch together and the wait for a free connection included. Then the statement is ended in the database and nothing it changed is kept, so it is also the longest a function can hold a lock. Waking a sleeping database does not count."))
	SetMaxStatements = config.NewInt("dataapi.sql.max_statements", 50, group, scoped, config.Range(1, 10_000),
		config.Desc("SQL over HTTP: statements in a batch", "Statements one batch may have. A longer one gets 400 before anything runs."))
	SetSchemas = config.NewString("dataapi.sql.schemas", "public", group, scoped, config.CheckedBy(checkSchemas),
		config.Desc("SQL over HTTP: Postgres schemas", "The schemas whose tables functions may read and change, separated by commas, also where a table name without a schema is looked for, in this order. Keep a table from functions by putting it in another schema. MySQL and MariaDB have no schemas: there it is the whole database of the connection."))
	SetConnections = config.NewInt("dataapi.sql.connections", 5, group, scoped, config.Range(1, 1000),
		config.Desc("SQL over HTTP: connections", "Most connections one function has to one database at once, which is also how many of its requests are read, run and answered at the same time, so it bounds the memory they take in Kild. More wait for their turn within the time limit, then get 429. All functions together have to stay below the database's own max_connections."))
	SetIdle = config.NewDuration("dataapi.sql.idle", time.Minute, group, scoped, ms, config.Range(1000, 3_600_000),
		config.Desc("SQL over HTTP: idle connections", "How long an unused Postgres connection is kept for the function's next request. MySQL and MariaDB connections are closed after every request."))
	SetGrace = config.NewDuration("dataapi.sql.cancel_grace", 2*time.Second, group, scoped, ms, config.Range(100, 60_000), config.IsAdvanced(),
		config.Desc("SQL over HTTP: wait for a stopped statement", "How long Kild waits for the database to confirm that a statement was stopped before it ends the connection as the database's administrator."))
	SetRegrant = config.NewDuration("dataapi.sql.grant_interval", time.Minute, group, scoped, ms, config.Range(1000, 86_400_000), config.IsAdvanced(),
		config.Desc("SQL over HTTP: look at the role again", "How often Kild puts a function's role in a database right: a connection older than this is not used again, and before the next one the role gets its own rights back and loses what somebody added in Postgres. A table made meanwhile is granted when a statement is refused for missing rights, at most this often."))
)

var schemaName = regexp.MustCompile(`^[^\s,"\x00](?:[^,"\x00]{0,61}[^\s,"\x00])?$`)

func checkSchemas(v string) error {
	for _, n := range schemaList(v) {
		if !schemaName.MatchString(n) {
			return fmt.Errorf("%q is not a schema name: write names as they are, without quotes, separated by commas (public, app)", n)
		}
		if strings.HasPrefix(n, "pg_") || strings.EqualFold(n, "information_schema") {
			return fmt.Errorf("%s is Postgres's own schema, which every role can read as far as Postgres allows: leave it out", n)
		}
	}
	return nil
}

func schemaList(v string) []string {
	parts := strings.Split(v, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

// Database is how to reach one database as its administrator.
type Database struct {
	Engine         string // "postgres" or "mysql" (MariaDB too)
	Host           string // an address on the private network
	Port           int
	User, Password string // the administrator, which has to be a superuser in Postgres
	Name           string // the database
}

// Options wire the server to the core.
type Options struct {
	Config *config.Resolver
	Log    *slog.Logger
	// Open returns a running database, waking a sleeping one first (up to ctx).
	// A *dataapi.Refusal is answered as it is.
	Open func(ctx context.Context, res dataapi.Resource) (Database, error)
	// Secret is what a role's password is derived from (one secret per environment).
	Secret func(env string) ([]byte, error)
}

// Server runs functions' statements.
type Server struct {
	o       Options
	engines map[string]engine

	mu     sync.Mutex
	closed bool
	pools  map[[2]string]*pool         // database and function
	gates  map[[2]string]chan struct{} // the same: its requests that are inside
	locks  map[string]chan struct{}    // database: one change of its roles at a time
	noted  map[string]bool             // databases whose note was logged

	work sync.WaitGroup // requests, and connections being put away
}

// New makes a Server; Register adds it to the data API.
func New(o Options) *Server {
	if o.Config == nil {
		o.Config = config.NewResolver(nil, nil)
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &Server{o: o, engines: map[string]engine{"postgres": postgres, "mysql": mysqlFamily},
		pools: map[[2]string]*pool{}, gates: map[[2]string]chan struct{}{}, locks: map[string]chan struct{}{}, noted: map[string]bool{}}
}

// Register adds the two routes. They change data, so they need the verb write.
func (s *Server) Register(d *dataapi.Server) {
	for path, batch := range map[string]bool{"": false, "batch": true} {
		d.Handle("sql", http.MethodPost, path, dataapi.VerbWrite, func(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
			s.handle(w, r, res, batch)
		})
	}
}

// Close ends every statement and closes every connection.
func (s *Server) Close() {
	s.mu.Lock()
	s.closed = true
	for _, p := range s.pools {
		p.cancel()
		s.work.Go(p.retire)
	}
	clear(s.pools)
	s.mu.Unlock()
	s.work.Wait()
}

// Revoke takes a function's role out of a database: called when an edge is
// gone for good. Its statements are ended first. No role is no error. A role
// that owns something in Postgres is only locked out, and the error says so.
func (s *Server) Revoke(ctx context.Context, res dataapi.Resource, functionID string) error {
	s.mu.Lock()
	key := [2]string{res.ID, functionID}
	p := s.pools[key]
	delete(s.pools, key)
	lock := s.lock(res.ID)
	s.mu.Unlock()
	if p != nil {
		p.cancel()
		p.retire()
	}
	db, err := s.o.Open(ctx, res)
	if err != nil {
		return fmt.Errorf("opening %s to remove the function's role: %w", res.Name, err)
	}
	e, ok := s.engines[db.Engine]
	if !ok {
		return nil
	}
	select {
	case lock <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-lock }()
	return e.revoke(ctx, target{Database: db, role: roleName(functionID, res.ID)})
}

// lock is the database's own; s.mu is held.
func (s *Server) lock(database string) chan struct{} {
	l := s.locks[database]
	if l == nil {
		l = make(chan struct{}, 1)
		s.locks[database] = l
	}
	return l
}

// roleName is 32 characters, the most MySQL takes.
func roleName(function, database string) string {
	h := sha256.Sum256([]byte(function + "\x00" + database))
	return "kild_fn_" + hex.EncodeToString(h[:12])
}

// rolePassword is derived, so nothing is stored. The start is for servers that
// ask for capitals and punctuation (MySQL's validate_password).
func rolePassword(secret []byte, role string) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("kild.sql/" + role))
	return "Kf1-" + hex.EncodeToString(m.Sum(nil))
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request, res dataapi.Resource, batch bool) {
	start := time.Now()
	a := newAnswer(batch)
	chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: res.Project}}
	fn, leave, no := s.do(w, r, res, a, chain)
	defer leave()
	// A client that does not read must keep neither the answer in memory nor its place.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(SetTimeout.Get(s.o.Config, chain) + SetGrace.Get(s.o.Config, chain)))
	level, code := slog.LevelDebug, "ok"
	if no == nil {
		a.finish(w)
	} else {
		level, code = slog.LevelInfo, no.Code
		a.fail(w, no)
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{}) // the connection serves other requests after this one
	// Neither the statement nor its values, which can be secrets.
	log := s.o.Log.With("function", fn.ID, "database", res.ID, "code", code, "took", time.Since(start).Round(time.Millisecond))
	if no != nil && no.cause != nil {
		log.Warn("sql over http: the database could not be used", "err", no.cause)
		return
	}
	log.Log(r.Context(), level, "sql over http")
}

// enter waits until fewer than most requests of a function are inside for a
// database. It comes before the body is read and lasts until the answer is
// written: what waits outside has cost no memory, and what is inside is bounded.
// leave has to be called.
func (s *Server) enter(ctx context.Context, res dataapi.Resource, function string, most int, wait time.Duration) (leave func(), ok bool) {
	s.mu.Lock()
	key := [2]string{res.ID, function}
	g := s.gates[key]
	if cap(g) != most { // the first request, or the setting changed: those inside leave the old one
		g = make(chan struct{}, most)
		s.gates[key] = g
	}
	s.mu.Unlock()
	late := time.NewTimer(wait)
	defer late.Stop()
	select {
	case g <- struct{}{}:
		return func() { <-g }, true
	case <-ctx.Done():
	case <-late.C:
	}
	return func() {}, false
}

func (s *Server) do(w http.ResponseWriter, r *http.Request, res dataapi.Resource, a *answer, chain config.Chain) (fn dataapi.Resource, leave func(), no *problem) {
	leave = func() {}
	fn, ok := dataapi.Caller(r.Context())
	if !ok {
		return fn, leave, &problem{Status: http.StatusForbidden, Code: "only_functions", Title: "Only for functions",
			Detail: "SQL over HTTP takes a function's own token (KILD_TOKEN, or kild.token in wasi:config) and answers only while the function runs. Everything else connects to the database directly, with its URL variable."}
	}
	if !SetEnabled.Get(s.o.Config, config.Instance) {
		return fn, leave, &problem{Status: http.StatusForbidden, Code: "sql_off", Title: "SQL over HTTP is turned off",
			Detail: "The setting dataapi.sql.enabled is off on this server, so functions cannot run SQL. An admin turns it on under Settings › Data API, or with: kild config set dataapi.sql.enabled true."}
	}
	db, err := s.o.Open(r.Context(), res)
	if err != nil {
		return fn, leave, verdict(r.Context(), r.Context(), target{}, unavailable(r.Context(), err))
	}
	e, ok := s.engines[db.Engine]
	if !ok {
		return fn, leave, &problem{Status: http.StatusNotFound, Code: "not_a_database", Title: res.Name + " does not speak SQL over HTTP",
			Detail: "Only Postgres, MySQL and MariaDB databases do. Connect the function to one of those, or use the address of this service (its URL variable)."}
	}
	secret, err := s.o.Secret(res.Env)
	if err != nil {
		return fn, leave, verdict(r.Context(), r.Context(), target{}, unavailable(r.Context(), err))
	}
	role := roleName(fn.ID, res.ID)
	t := target{Database: db, role: role, password: rolePassword(secret, role), schemas: SetSchemas.Get(s.o.Config, chain),
		connections: SetConnections.Get(s.o.Config, chain), timeout: SetTimeout.Get(s.o.Config, chain), idle: SetIdle.Get(s.o.Config, chain),
		grace: SetGrace.Get(s.o.Config, chain), regrant: SetRegrant.Get(s.o.Config, chain)}
	since := time.Now()
	if leave, ok = s.enter(r.Context(), res, fn.ID, t.connections, t.timeout); !ok {
		return fn, leave, verdict(r.Context(), r.Context(), t, busy(t))
	}
	waited := time.Since(since)
	q, no := readRequest(r.Body, a.batch, SetMaxStatements.Get(s.o.Config, chain))
	if no != nil {
		return fn, leave, no
	}
	for i := range q.Queries {
		if q.Queries[i].verb, no = check(db.Engine == "mysql", q.Queries[i].Query); no != nil {
			return fn, leave, a.at(i+1, no)
		}
	}
	p := s.pool(res, fn.ID, e, t)
	if p == nil {
		return fn, leave, closing()
	}
	defer s.work.Done()

	ctx, cancel := context.WithTimeout(r.Context(), t.timeout-waited)
	defer cancel()
	defer context.AfterFunc(p.ctx, cancel)()
	a.maxRows, a.maxBytes = SetMaxRows.Get(s.o.Config, chain), SetMaxBytes.Get(s.o.Config, chain)
	if !a.batch && strings.Contains(r.Header.Get("Accept"), "application/x-ndjson") {
		a.stream = w
		// A client that does not read must not hold the request open.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(t.timeout + t.grace))
	}
	n, err := p.run(ctx, q, a)
	if err == nil {
		return fn, leave, nil
	}
	if p.ctx.Err() != nil && r.Context().Err() == nil {
		return fn, leave, closing()
	}
	return fn, leave, a.at(n, verdict(r.Context(), ctx, t, err))
}

func busy(t target) *problem {
	return &problem{Status: http.StatusTooManyRequests, Code: "sql_busy", Title: "All connections are in use", retry: 1,
		Detail: fmt.Sprintf("The function already had %d requests at work in this database (dataapi.sql.connections), and none was done within dataapi.sql.timeout (%s). One is done when its answer has been read. Nothing was run. Retry in a moment, put statements that belong together in one batch, or raise dataapi.sql.connections for the project.", t.connections, t.timeout)}
}

func closing() *problem {
	return &problem{Status: http.StatusServiceUnavailable, Code: "sql_unavailable", Title: "The request was stopped", retry: 1,
		Detail: "Kild is stopping, or the function's connection to this database was just removed. Nothing of this request was kept. Send it again; when it stays like this, look at the line between the function and the database on the canvas."}
}

// verdict is what a function is told about err. r is the request, run what
// also ends at the time limit.
func verdict(r, run context.Context, t target, err error) *problem {
	if no := dataapi.Refused(r); no != nil {
		return &problem{Status: no.Status, Code: no.Code, Title: no.Title, Detail: no.Detail}
	}
	if r.Err() != nil {
		return &problem{Code: codeLeft}
	}
	var known *problem
	if errors.As(err, &known) {
		c := *known
		return &c
	}
	if run.Err() != nil {
		return &problem{Status: http.StatusGatewayTimeout, Code: "sql_timeout", Title: "The statement took too long",
			Detail: fmt.Sprintf("It was not done after dataapi.sql.timeout (%s), so it was ended in the database and nothing of this request was kept. Look at it with EXPLAIN (is an index missing, does it wait for another transaction's lock?), split it into smaller ones, or raise the setting for the project.", t.timeout)}
	}
	return fromDatabase(err, t)
}
