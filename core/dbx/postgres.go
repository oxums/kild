package dbx

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type pgClient struct {
	t    *target
	conn *pgx.Conn
}

var (
	_ Client     = (*pgClient)(nil)
	_ Extensions = (*pgClient)(nil)
)

func openPostgres(ctx context.Context, t *target, rawURL string, o Options) (Client, error) {
	cfg, err := pgx.ParseConfig(rawURL)
	if err != nil {
		return nil, t.unsupported("The Postgres connection URL is invalid", t.redact(err.Error()),
			"Fix the database's URL variable so it reads postgresql://user:password@host:5432/name.")
	}
	cfg.ConnectTimeout = o.ConnectTimeout
	if o.Dial != nil {
		cfg.DialFunc = o.Dial
	}
	// Extended protocol with an unnamed statement: one round trip, and the
	// server itself refuses a second statement in the text.
	cfg.DefaultQueryExecMode = pgx.QueryExecModeExec
	cfg.RuntimeParams["application_name"] = "kild-explorer"
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, pgError(t, err, true)
	}
	if err := conn.Ping(ctx); err != nil {
		_ = conn.Close(context.Background())
		return nil, pgError(t, err, true)
	}
	return &pgClient{t: t, conn: conn}, nil
}

// pgError maps a pgx error to an *Error.
func pgError(t *target, err error, connecting bool) *Error {
	if err == nil {
		return nil
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		m := pe.Message
		if pe.Detail != "" {
			m += " (" + pe.Detail + ")"
		}
		if pe.Hint != "" {
			m += " Hint: " + pe.Hint
		}
		switch pe.Code {
		case "28P01", "28000":
			return t.authFailed(err)
		case "3D000":
			return t.notFound(fmt.Sprintf("The database %q doesn't exist on %s", t.database, t.host), m,
				"Fix the database name at the end of the connection URL, or create it (CREATE DATABASE <name>).", err)
		case "57014":
			return t.timeout(err)
		case "25006":
			return t.readOnly("The database refused it inside the read-only transaction: "+m, err)
		case "42601":
			if strings.Contains(m, "multiple commands") {
				return t.multiple(err)
			}
			if pe.Position > 0 {
				m += fmt.Sprintf(" (at character %d)", pe.Position)
			}
			return t.syntax(errors.New(m))
		case "42P01", "3F000":
			return t.notFound("The table, view or schema doesn't exist", m,
				"Check the spelling and the schema (write it schema-qualified, e.g. public.users), or refresh the object list.", err)
		case "42883":
			return t.failed(err, "Check the function name and argument types. If it comes from an extension, turn the extension on in the Extensions panel.")
		case "42501":
			return t.permission(err)
		case "53300":
			return t.failed(err, "The database has no free connections. Close idle clients, turn on pooling for this database, or raise max_connections.")
		case "2BP01":
			return t.failed(err, "Other objects depend on it. Turn it off with cascade to drop them too (this deletes them), or drop them first.")
		}
		if connecting {
			return t.unreachable(err)
		}
		return t.failed(errors.New(m), "")
	}
	if pgconn.Timeout(err) {
		if connecting {
			return t.connectTimeout(err)
		}
		return t.timeout(err)
	}
	if e, ok := t.generic(err, connecting); ok {
		return e
	}
	if connecting {
		return t.unreachable(err)
	}
	return t.failed(err, "")
}

func (c *pgClient) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), c.t.o.ConnectTimeout)
	defer cancel()
	return c.conn.Close(ctx)
}

// inTx runs fn in a transaction with SET LOCAL statement_timeout. Read-only
// transactions are always rolled back.
func (c *pgClient) inTx(ctx context.Context, readOnly bool, fn func(context.Context, pgx.Tx) error) error {
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	opts := pgx.TxOptions{}
	if readOnly {
		opts.AccessMode = pgx.ReadOnly
	}
	tx, err := c.conn.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL statement_timeout = %d", c.t.o.StatementTimeout.Milliseconds())); err != nil {
		return err
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	if readOnly {
		return tx.Rollback(ctx)
	}
	return tx.Commit(ctx)
}

type pgQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// collect reads up to max rows; more reports that rows were left over.
func (c *pgClient) collect(ctx context.Context, q pgQuerier, sql string, max int) (res *Result, more bool, err error) {
	rows, err := q.Query(ctx, sql)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	cv := conv{max: c.t.o.MaxCellBytes}
	res = &Result{Rows: [][]any{}}
	for rows.Next() {
		if len(res.Rows) >= max {
			more = true
			break
		}
		vals, err := rows.Values()
		if err != nil {
			return nil, false, err
		}
		row := make([]any, len(vals))
		for i, v := range vals {
			row[i] = cv.value(v)
		}
		res.Rows = append(res.Rows, row)
	}
	for _, fd := range rows.FieldDescriptions() {
		col := Column{Name: fd.Name}
		if typ, ok := c.conn.TypeMap().TypeForOID(fd.DataTypeOID); ok {
			col.Type = typ.Name
		}
		res.Columns = append(res.Columns, col)
	}
	if res.Columns == nil {
		res.Columns = []Column{}
	}
	rows.Close() // shortcut: drains rows past max until statement_timeout; a server-side cursor would stop sooner but only works for SELECT
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	tag := rows.CommandTag()
	res.Command = tag.String()
	if !tag.Select() {
		res.Affected = tag.RowsAffected()
	}
	res.Truncated = cv.truncated
	return res, more, nil
}

func (c *pgClient) Query(ctx context.Context, text string, write bool) (*Result, error) {
	if err := checkSQL(c.t, text, false, write); err != nil {
		return nil, err
	}
	start := time.Now()
	var res *Result
	var more bool
	err := c.inTx(ctx, !write, func(ctx context.Context, tx pgx.Tx) (err error) {
		res, more, err = c.collect(ctx, tx, text, c.t.o.MaxRows)
		return err
	})
	var pe *pgconn.PgError
	if write && errors.As(err, &pe) && pe.Code == "25001" {
		// VACUUM, CREATE DATABASE, … can't run inside a transaction block.
		res, more, err = c.autocommit(ctx, text)
	}
	if err != nil {
		return nil, pgError(c.t, err, false)
	}
	res.Truncated = res.Truncated || more
	res.ElapsedMs = elapsed(start)
	return res, nil
}

func (c *pgClient) autocommit(ctx context.Context, text string) (*Result, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	if _, err := c.conn.Exec(ctx, fmt.Sprintf("SET statement_timeout = %d", c.t.o.StatementTimeout.Milliseconds())); err != nil {
		return nil, false, err
	}
	defer func() { _, _ = c.conn.Exec(context.WithoutCancel(ctx), "RESET statement_timeout") }()
	return c.collect(ctx, c.conn, text, c.t.o.MaxRows)
}

// checkSQL refuses empty text, more than one statement, and writes in
// read-only mode before anything reaches the server.
func checkSQL(t *target, text string, mysql, write bool) error {
	switch n := statementCount(text, mysql); {
	case n == 0:
		return t.syntax(errors.New("there is no statement to run (only blanks or comments)"))
	case n > 1:
		return t.multiple(fmt.Errorf("found %d statements", n))
	}
	if !write {
		if cl := classifySQL(text, mysql); cl.Write {
			return t.readOnly(cl.Reason, nil)
		}
	}
	return nil
}

const pgObjectsSQL = `
SELECT n.nspname, c.relname,
       CASE WHEN c.relkind IN ('v','m') THEN 'view' ELSE 'table' END,
       CASE WHEN c.relkind IN ('r','p') AND c.reltuples >= 0 THEN c.reltuples::bigint ELSE -1 END
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r','p','v','m','f') AND NOT c.relispartition
  AND n.nspname NOT IN ('pg_catalog','information_schema')
  AND n.nspname NOT LIKE 'pg\_toast%' AND n.nspname NOT LIKE 'pg\_temp\_%'
ORDER BY 1, 2`

func (c *pgClient) Objects(ctx context.Context) ([]Object, error) {
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	rows, err := c.conn.Query(ctx, pgObjectsSQL)
	if err != nil {
		return nil, pgError(c.t, err, false)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Object, error) {
		var o Object
		return o, r.Scan(&o.Schema, &o.Name, &o.Kind, &o.Rows)
	})
	if err != nil {
		return nil, pgError(c.t, err, false)
	}
	if out == nil {
		out = []Object{}
	}
	return out, nil
}

// pgPrimaryKeySQL finds the relation and its primary key columns in order.
const pgPrimaryKeySQL = `
SELECT coalesce((SELECT array_agg(a.attname::text ORDER BY array_position(i.indkey::int2[], a.attnum))
                 FROM pg_index i JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
                 WHERE i.indrelid = c.oid AND i.indisprimary), '{}')
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind IN ('r','p','v','m','f')`

func (c *pgClient) Browse(ctx context.Context, r BrowseRequest) (*Result, error) {
	schema := r.Schema
	if schema == "" {
		schema = "public"
	}
	if r.Name == "" {
		return nil, c.t.unsupported("No table was chosen", "Browse needs a table or view name.", "Pick a table or view in the object list.")
	}
	off, err := offsetCursor(c.t, r.Cursor)
	if err != nil {
		return nil, err
	}
	limit := c.t.o.limit(r.Limit)
	start := time.Now()
	var pk []string
	var res *Result
	var more bool
	err = c.inTx(ctx, true, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, pgPrimaryKeySQL, schema, r.Name).Scan(&pk); err != nil {
			return err
		}
		sql := "SELECT * FROM " + pgx.Identifier{schema, r.Name}.Sanitize()
		if len(pk) > 0 {
			cols := make([]string, len(pk))
			for i, k := range pk {
				cols[i] = pgx.Identifier{k}.Sanitize()
			}
			sql += " ORDER BY " + strings.Join(cols, ", ")
		}
		sql += fmt.Sprintf(" LIMIT %d OFFSET %d", limit+1, off)
		var err error
		res, more, err = c.collect(ctx, tx, sql, limit)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, c.t.notFound(fmt.Sprintf("There is no table or view %s.%s", schema, r.Name), "It may have been dropped or renamed since the list was loaded.",
			"Refresh the object list and pick it again.", err)
	}
	if err != nil {
		return nil, pgError(c.t, err, false)
	}
	if more {
		res.Next = fmt.Sprint(off + int64(limit))
	}
	res.ElapsedMs = elapsed(start)
	return res, nil
}

func (c *pgClient) Extensions(ctx context.Context) ([]Extension, error) {
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	rows, err := c.conn.Query(ctx, `SELECT name, coalesce(default_version,''), coalesce(installed_version,''), coalesce(comment,'')
		FROM pg_available_extensions ORDER BY name`)
	if err != nil {
		return nil, pgError(c.t, err, false)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Extension, error) {
		var e Extension
		return e, r.Scan(&e.Name, &e.DefaultVersion, &e.InstalledVersion, &e.Comment)
	})
	if err != nil {
		return nil, pgError(c.t, err, false)
	}
	if out == nil {
		out = []Extension{}
	}
	return out, nil
}

func (c *pgClient) SetExtension(ctx context.Context, name string, on, cascade bool) error {
	err := c.inTx(ctx, false, func(ctx context.Context, tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_available_extensions WHERE name = $1)`, name).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return c.t.notFound(fmt.Sprintf("Postgres has no extension named %q", name), "It isn't in pg_available_extensions, so the database image doesn't ship it.",
				"Pick one from the Extensions list. If the one you need is missing, switch the database to an image variant that includes it (for example pgvector/pgvector or postgis/postgis).", nil)
		}
		sql := "CREATE EXTENSION IF NOT EXISTS " + pgx.Identifier{name}.Sanitize()
		if !on {
			sql = "DROP EXTENSION IF EXISTS " + pgx.Identifier{name}.Sanitize()
		}
		if cascade {
			sql += " CASCADE"
		}
		_, err := tx.Exec(ctx, sql)
		return err
	})
	if err == nil {
		return nil
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) && on && !cascade && strings.Contains(pe.Message, "required extension") {
		return c.t.failed(err, "Turn it on with cascade so Postgres installs the extensions it needs too.")
	}
	if errors.As(err, &pe) && pe.Code == "42501" {
		return c.t.wrap(CodeQueryFailed, fmt.Sprintf("User %q can't change extension %q", c.t.user, name), pe.Message,
			"Only superusers (or the database owner, for trusted extensions) can do this. Connect as the superuser from POSTGRES_USER.", err)
	}
	return pgError(c.t, err, false)
}
