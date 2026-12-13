package dbx

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

type myClient struct {
	t       *target
	db      *sql.DB
	conn    *sql.Conn
	mariadb bool
}

type nopLogger struct{}

func (nopLogger) Print(...any) {}

func openMySQL(ctx context.Context, t *target, o Options) (Client, error) {
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net, cfg.Addr, cfg.DBName = t.user, t.password, "tcp", t.host, t.database
	cfg.Timeout = o.ConnectTimeout
	cfg.MultiStatements = false // one statement per run
	cfg.Logger = nopLogger{}    // errors are returned, not printed
	if v := t.u.Query().Get("tls"); v != "" {
		cfg.TLSConfig = v
	}
	conn, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, t.unsupported("The MySQL connection URL is invalid", t.redact(err.Error()),
			"Fix the database's URL variable so it reads mysql://user:password@host:3306/name.")
	}
	db := sql.OpenDB(conn)
	db.SetMaxOpenConns(1)
	c := &myClient{t: t, db: db}
	c.conn, err = db.Conn(ctx)
	if err == nil {
		err = c.conn.PingContext(ctx)
	}
	var version string
	if err == nil {
		err = c.conn.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version)
	}
	if err == nil {
		c.mariadb = strings.Contains(strings.ToLower(version), "mariadb")
		// Server-side limit: MariaDB's covers every statement; MySQL's only SELECT.
		set := fmt.Sprintf("SET SESSION max_execution_time = %d", o.StatementTimeout.Milliseconds())
		if c.mariadb {
			set = fmt.Sprintf("SET SESSION max_statement_time = %.3f", o.StatementTimeout.Seconds())
		}
		_, err = c.conn.ExecContext(ctx, set)
	}
	if err != nil {
		_ = c.Close()
		return nil, myError(t, err, true)
	}
	return c, nil
}

func myError(t *target, err error, connecting bool) *Error {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		switch me.Number {
		case 1045, 1698:
			return t.authFailed(err)
		case 1049:
			return t.notFound(fmt.Sprintf("The database %q doesn't exist on %s", t.database, t.host), me.Message,
				"Fix the database name at the end of the connection URL, or create it (CREATE DATABASE <name>).", err)
		case 1064:
			return t.syntax(err)
		case 1146, 1051:
			return t.notFound("The table doesn't exist", me.Message, "Check the spelling and the database name (write it as db.table), or refresh the object list.", err)
		case 1792:
			return t.readOnly("The database refused it inside the read-only transaction: "+me.Message, err)
		case 3024, 1969, 1317:
			return t.timeout(err)
		case 1044, 1142, 1143, 1227:
			return t.permission(err)
		case 1040:
			return t.failed(err, "The database has no free connections. Close idle clients or raise max_connections.")
		}
		if connecting {
			return t.unreachable(err)
		}
		return t.failed(err, "")
	}
	if e, ok := t.generic(err, connecting); ok {
		return e
	}
	if connecting || errors.Is(err, mysql.ErrInvalidConn) || errors.Is(err, sql.ErrConnDone) {
		return t.unreachable(err)
	}
	return t.failed(err, "")
}

func (c *myClient) Close() error {
	if c.conn != nil {
		_ = c.conn.Close()
	}
	return c.db.Close()
}

// run executes text with the statement timeout, inside START TRANSACTION
// READ ONLY … ROLLBACK unless write.
func (c *myClient) run(ctx context.Context, text string, write bool, max int) (res *Result, more bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	if !write {
		if _, err := c.conn.ExecContext(ctx, "START TRANSACTION READ ONLY"); err != nil {
			return nil, false, err
		}
		defer func() { _, _ = c.conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK") }()
	}
	if !sqlReturnsRows(text) {
		r, err := c.conn.ExecContext(ctx, text)
		if err != nil {
			return nil, false, err
		}
		n, _ := r.RowsAffected()
		return &Result{Columns: []Column{}, Rows: [][]any{}, Affected: n,
			Command: fmt.Sprintf("%s %d", firstWord(splitSQL(text, true)[0]), n)}, false, nil
	}
	rows, err := c.conn.QueryContext(ctx, text)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, false, err
	}
	res = &Result{Columns: make([]Column, len(types)), Rows: [][]any{}}
	for i, ct := range types {
		res.Columns[i] = Column{Name: ct.Name(), Type: strings.ToLower(ct.DatabaseTypeName())}
	}
	cv := conv{max: c.t.o.MaxCellBytes}
	raw := make([]sql.RawBytes, len(types))
	dest := make([]any, len(types))
	for i := range raw {
		dest[i] = &raw[i]
	}
	for rows.Next() {
		if len(res.Rows) >= max {
			more = true
			break
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, false, err
		}
		row := make([]any, len(raw))
		for i, b := range raw {
			row[i] = myValue(&cv, types[i].DatabaseTypeName(), b)
		}
		res.Rows = append(res.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	res.Command = fmt.Sprintf("%s %d", firstWord(splitSQL(text, true)[0]), len(res.Rows))
	res.Truncated = cv.truncated
	return res, more, nil
}

// myValue converts a text-protocol MySQL value by its column type.
func myValue(cv *conv, typ string, b sql.RawBytes) any {
	if b == nil {
		return nil
	}
	s := string(b)
	t := strings.TrimPrefix(typ, "UNSIGNED ")
	switch t {
	case "TINYINT", "SMALLINT", "MEDIUMINT", "INT", "INTEGER", "BIGINT", "YEAR":
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
		if u, err := strconv.ParseUint(s, 10, 64); err == nil {
			return cv.uint(u)
		}
	case "FLOAT", "DOUBLE", "REAL":
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return cv.float(f)
		}
	case "JSON":
		var v any
		if len(b) <= cv.max && json.Unmarshal(b, &v) == nil {
			return cv.value(v)
		}
	case "BLOB", "TINYBLOB", "MEDIUMBLOB", "LONGBLOB", "BINARY", "VARBINARY", "BIT", "GEOMETRY":
		return cv.bytes(b)
	case "DATETIME", "TIMESTAMP":
		if tm, err := time.ParseInLocation("2006-01-02 15:04:05.999999", s, time.UTC); err == nil {
			return tm.Format(time.RFC3339Nano)
		}
	}
	return cv.str(s)
}

func (c *myClient) Query(ctx context.Context, text string, write bool) (*Result, error) {
	if err := checkSQL(c.t, text, true, write); err != nil {
		return nil, err
	}
	start := time.Now()
	res, more, err := c.run(ctx, text, write, c.t.o.MaxRows)
	if err != nil {
		return nil, myError(c.t, err, false)
	}
	res.Truncated = res.Truncated || more
	res.ElapsedMs = elapsed(start)
	return res, nil
}

var mySystemSchemas = []string{"mysql", "sys", "performance_schema", "information_schema"}

func (c *myClient) Objects(ctx context.Context) ([]Object, error) {
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	rows, err := c.conn.QueryContext(ctx, `SELECT TABLE_SCHEMA, TABLE_NAME, TABLE_TYPE, TABLE_ROWS FROM information_schema.TABLES
		WHERE TABLE_SCHEMA NOT IN (?, ?, ?, ?) AND TABLE_TYPE IN ('BASE TABLE', 'VIEW') ORDER BY 1, 2`,
		mySystemSchemas[0], mySystemSchemas[1], mySystemSchemas[2], mySystemSchemas[3])
	if err != nil {
		return nil, myError(c.t, err, false)
	}
	defer func() { _ = rows.Close() }()
	out := []Object{}
	for rows.Next() {
		var o Object
		var typ string
		var n sql.NullInt64
		if err := rows.Scan(&o.Schema, &o.Name, &typ, &n); err != nil {
			return nil, myError(c.t, err, false)
		}
		o.Kind, o.Rows = "table", -1
		if typ == "VIEW" {
			o.Kind = "view"
		} else if n.Valid {
			o.Rows = n.Int64
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, myError(c.t, err, false)
	}
	return out, nil
}

// quoteMySQL quotes an identifier with backticks.
func quoteMySQL(id string) string { return "`" + strings.ReplaceAll(id, "`", "``") + "`" }

func (c *myClient) Browse(ctx context.Context, r BrowseRequest) (*Result, error) {
	schema := r.Schema
	if schema == "" {
		schema = c.t.database
	}
	if r.Name == "" || schema == "" {
		return nil, c.t.unsupported("No table was chosen", "Browse needs a database and a table or view name.", "Pick a table or view in the object list.")
	}
	off, err := offsetCursor(c.t, r.Cursor)
	if err != nil {
		return nil, err
	}
	limit := c.t.o.limit(r.Limit)
	start := time.Now()
	pk, found, err := c.primaryKey(ctx, schema, r.Name)
	if err != nil {
		return nil, myError(c.t, err, false)
	}
	if !found {
		return nil, c.t.notFound(fmt.Sprintf("There is no table or view %s.%s", schema, r.Name), "It may have been dropped or renamed since the list was loaded.",
			"Refresh the object list and pick it again.", nil)
	}
	q := "SELECT * FROM " + quoteMySQL(schema) + "." + quoteMySQL(r.Name)
	if len(pk) > 0 {
		for i, k := range pk {
			pk[i] = quoteMySQL(k)
		}
		q += " ORDER BY " + strings.Join(pk, ", ")
	}
	q += fmt.Sprintf(" LIMIT %d OFFSET %d", limit+1, off)
	res, more, err := c.run(ctx, q, false, limit)
	if err != nil {
		return nil, myError(c.t, err, false)
	}
	if more {
		res.Next = fmt.Sprint(off + int64(limit))
	}
	res.ElapsedMs = elapsed(start)
	return res, nil
}

func (c *myClient) primaryKey(ctx context.Context, schema, name string) (pk []string, found bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	rows, err := c.conn.QueryContext(ctx, `SELECT k.COLUMN_NAME FROM information_schema.TABLES t
		LEFT JOIN information_schema.KEY_COLUMN_USAGE k ON k.TABLE_SCHEMA = t.TABLE_SCHEMA AND k.TABLE_NAME = t.TABLE_NAME AND k.CONSTRAINT_NAME = 'PRIMARY'
		WHERE t.TABLE_SCHEMA = ? AND t.TABLE_NAME = ? ORDER BY k.ORDINAL_POSITION`, schema, name)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		found = true
		var col sql.NullString
		if err := rows.Scan(&col); err != nil {
			return nil, false, err
		}
		if col.Valid {
			pk = append(pk, col.String)
		}
	}
	return pk, found, rows.Err()
}
