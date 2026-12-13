package mysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/store/sqlite/sqlrw"
)

// reserved are lowercase identifiers the store uses as columns that MariaDB
// reserves; they are quoted (sql_mode ANSI_QUOTES makes "x" an identifier).
var reserved = map[string]bool{"key": true}

// sequenceTable stands in for SQLite's sqlite_sequence: each table's last
// AUTO_INCREMENT value (persisted by InnoDB since MariaDB 10.2.4, never reused).
const sequenceTable = `SELECT TABLE_NAME AS name, AUTO_INCREMENT - 1 AS seq FROM information_schema.TABLES
	WHERE TABLE_SCHEMA = DATABASE() AND AUTO_INCREMENT IS NOT NULL`

// plan is a rewritten statement. Most are plain text rewrites; UPDATE …
// RETURNING and conditional or returning upserts (MariaDB has neither) are
// emulated inside the write transaction and end in a real SELECT.
type plan struct {
	ts     []sqlrw.Token // plain statement (RETURNING stripped for updates run with Exec)
	update *updateReturning
	upsert *upsert
	err    error
}

// Rewrite returns the MariaDB SQL for a plain statement (tests and docs); an
// emulated statement returns the SQL of its first step.
func Rewrite(q string) (string, error) {
	p := newPlan(q)
	switch {
	case p.err != nil:
		return "", p.err
	case p.update != nil:
		return sqlrw.Join(p.update.lock), nil
	case p.upsert != nil:
		return sqlrw.Join(p.upsert.update), nil
	}
	return sqlrw.Join(p.ts), nil
}

// newPlan applies the rules:
//   - reserved lowercase identifiers (key) are quoted;
//   - INSERT OR REPLACE → REPLACE; INSERT OR IGNORE → a no-op ON DUPLICATE KEY UPDATE
//     (not INSERT IGNORE, which also hides foreign-key and NOT NULL errors);
//   - scalar MAX/MIN(a, b) → GREATEST/LEAST; derived tables get an alias;
//   - IN (SELECT … LIMIT n) → IN (SELECT * FROM (SELECT … LIMIT n) AS _l);
//   - SELECT … WHERE without FROM gets FROM DUAL;
//   - sqlite_sequence reads information_schema's AUTO_INCREMENT;
//   - ON CONFLICT (…) DO UPDATE SET x = excluded.x → ON DUPLICATE KEY UPDATE x = VALUES(x),
//     DO NOTHING → ON DUPLICATE KEY UPDATE c = c; with a WHERE or RETURNING it is emulated;
//   - UPDATE … RETURNING is emulated.
func newPlan(q string) *plan {
	verb, ts := sqlrw.InsertOr(sqlrw.Lex(q))
	for i, t := range ts {
		if t.Kind == sqlrw.Word && reserved[t.Text] {
			ts[i] = sqlrw.Token{Kind: sqlrw.Quoted, Text: `"` + t.Text + `"`}
		}
	}
	switch verb {
	case "REPLACE":
		ts[sqlrw.Next(ts, 0)].Text = "REPLACE"
	case "IGNORE":
		_, cols := sqlrw.InsertTarget(ts)
		if len(cols) == 0 {
			return &plan{err: errors.New("mariadb: INSERT OR IGNORE needs a column list")}
		}
		ts = sqlrw.Tail(ts, "ON DUPLICATE KEY UPDATE "+cols[0]+" = "+cols[0])
	}
	ts = sqlrw.ScalarMinMax(ts)
	ts = sqlrw.AliasDerived(ts)
	ts = sqlrw.ReplaceTable(ts, "sqlite_sequence", sequenceTable)
	ts = wrapLimitedIn(ts)
	ts = fromDual(ts)
	p := &plan{ts: ts}
	if on := onConflict(ts); on >= 0 {
		p.ts, p.upsert, p.err = conflict(ts, on)
		return p
	}
	if first := sqlrw.Next(ts, 0); first < len(ts) && ts[first].Is("update") {
		if ret := sqlrw.Find(ts, 0, len(ts), "returning"); ret >= 0 {
			p.ts = ts[:ret]
			p.update, p.err = newUpdateReturning(ts, first, ret)
		}
	}
	return p
}

func lex(s string) []sqlrw.Token { return sqlrw.Lex(s) }

func cat(parts ...[]sqlrw.Token) []sqlrw.Token {
	var out []sqlrw.Token
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// wrapLimitedIn moves a LIMIT inside IN (…) into a derived table ("This version
// of MariaDB doesn't yet support 'LIMIT & IN/ALL/ANY/SOME subquery'").
func wrapLimitedIn(ts []sqlrw.Token) []sqlrw.Token {
	n := 0
	for i := 0; i < len(ts); i++ {
		if !ts[i].P("(") {
			continue
		}
		p := sqlrw.Prev(ts, i)
		if p < 0 || !ts[p].Is("in") {
			continue
		}
		end := sqlrw.Close(ts, i)
		if s := sqlrw.Next(ts, i+1); s >= end || !ts[s].Is("select") || sqlrw.Find(ts, i+1, end, "limit") < 0 {
			continue
		}
		n++
		inner := ts[i+1 : end]
		ts = cat(ts[:i+1], lex("SELECT * FROM ("), inner, lex(fmt.Sprintf(") AS _l%d", n)), ts[end:])
	}
	return ts
}

// fromDual adds FROM DUAL to a SELECT that has a WHERE but no FROM.
func fromDual(ts []sqlrw.Token) []sqlrw.Token {
	for i := 0; i < len(ts); i++ {
		if !ts[i].Is("select") {
			continue
		}
		depth := 0
		for j := i + 1; j < len(ts); j++ {
			t := ts[j]
			if t.P("(") {
				depth++
			} else if t.P(")") {
				if depth == 0 {
					break
				}
				depth--
			}
			if depth > 0 {
				continue
			}
			if t.Is("from") || t.Is("union") || t.Is("on") {
				break
			}
			if t.Is("where") {
				ts = cat(ts[:j], lex("FROM DUAL "), ts[j:])
				break
			}
		}
	}
	return ts
}

func onConflict(ts []sqlrw.Token) int {
	for i := 0; i < len(ts); i++ {
		if j := sqlrw.Find(ts, i, len(ts), "on"); j >= 0 {
			if c := sqlrw.Next(ts, j+1); c < len(ts) && ts[c].Is("conflict") {
				return j
			}
			i = j
			continue
		}
		break
	}
	return -1
}

// excluded replaces excluded.col with with(col).
func excluded(ts []sqlrw.Token, with func(col string) ([]sqlrw.Token, error)) ([]sqlrw.Token, error) {
	var out []sqlrw.Token
	for i := 0; i < len(ts); i++ {
		if ts[i].Is("excluded") && i+2 < len(ts) && ts[i+1].P(".") {
			col := strings.Trim(ts[i+2].Text, `"`)
			repl, err := with(col)
			if err != nil {
				return nil, err
			}
			out = append(out, repl...)
			i += 2
			continue
		}
		out = append(out, ts[i])
	}
	return out, nil
}

// conflict rewrites ON CONFLICT at index on, or plans its emulation.
func conflict(ts []sqlrw.Token, on int) ([]sqlrw.Token, *upsert, error) {
	j := sqlrw.Next(ts, sqlrw.Next(ts, on+1)+1)
	var target []string
	if j < len(ts) && ts[j].P("(") {
		end := sqlrw.Close(ts, j)
		for _, c := range sqlrw.Split(ts[j+1 : end]) {
			target = append(target, sqlrw.Join(sqlrw.Trim(c)))
		}
		j = sqlrw.Next(ts, end+1)
	}
	if j >= len(ts) || !ts[j].Is("do") {
		return nil, nil, errors.New("mariadb: cannot translate ON CONFLICT without DO")
	}
	k := sqlrw.Next(ts, j+1)
	_, cols := sqlrw.InsertTarget(ts)
	if k < len(ts) && ts[k].Is("nothing") {
		if sqlrw.Find(ts, k, len(ts), "returning") >= 0 {
			return nil, nil, errors.New("mariadb: ON CONFLICT DO NOTHING RETURNING is not supported; select the row afterwards")
		}
		c := append(target, cols...)
		if len(c) == 0 {
			return nil, nil, errors.New("mariadb: ON CONFLICT DO NOTHING needs a column list")
		}
		return cat(ts[:on], lex("ON DUPLICATE KEY UPDATE "+c[0]+" = "+c[0]), ts[k+1:]), nil, nil
	}
	set := sqlrw.Next(ts, k+1)
	if k >= len(ts) || !ts[k].Is("update") || set >= len(ts) || !ts[set].Is("set") {
		return nil, nil, errors.New("mariadb: cannot translate this ON CONFLICT clause")
	}
	end := len(ts)
	where, ret := sqlrw.Find(ts, set, len(ts), "where"), sqlrw.Find(ts, set, len(ts), "returning")
	for _, x := range []int{where, ret} {
		if x >= 0 && x < end {
			end = x
		}
	}
	assigns := ts[set+1 : end]
	if where < 0 && ret < 0 {
		vals, err := excluded(assigns, func(col string) ([]sqlrw.Token, error) { return lex("VALUES(" + col + ")"), nil })
		return cat(ts[:on], lex("ON DUPLICATE KEY UPDATE"), vals), nil, err
	}
	u, err := newUpsert(ts, on, target, cols, assigns, where, ret)
	return nil, u, err
}

// ---- UPDATE … RETURNING ----

type updateReturning struct {
	table      string
	set, ret   []sqlrw.Token
	lock, none []sqlrw.Token
}

func newUpdateReturning(ts []sqlrw.Token, first, ret int) (*updateReturning, error) {
	tbl := sqlrw.Next(ts, first+1)
	set := sqlrw.Find(ts, tbl, ret, "set")
	where := sqlrw.Find(ts, tbl, ret, "where")
	if tbl >= ret || set < 0 || where < 0 {
		return nil, errors.New("mariadb: UPDATE … RETURNING needs SET and WHERE")
	}
	table := ts[tbl].Text
	u := &updateReturning{table: table, set: sqlrw.Trim(ts[set+1 : where]), ret: sqlrw.Trim(ts[ret+1:])}
	u.lock = cat(lex("SELECT id FROM "+table+" WHERE "), sqlrw.Trim(ts[where+1:ret]), lex(" FOR UPDATE"))
	u.none = cat(lex("SELECT "), u.ret, lex(" FROM "+table+" WHERE 1 = 0"))
	return u, nil
}

// run locks the matching rows, updates them by id and returns the SELECT that reads them back.
func (u *updateReturning) run(ctx context.Context, q sqlite.Querier, args []any) (string, []any, error) {
	rows, err := q.QueryContext(ctx, sqlrw.Join(u.lock), sqlrw.Args(u.lock, args)...)
	if err != nil {
		return "", nil, err
	}
	var ids []any
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close() // the scan error is the one to report
			return "", nil, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return "", nil, err
	}
	if len(ids) == 0 {
		return sqlrw.Join(u.none), nil, nil
	}
	in := " WHERE id IN (" + strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ") + ")"
	if _, err := q.ExecContext(ctx, "UPDATE "+u.table+" SET "+sqlrw.Join(u.set)+in, append(sqlrw.Args(u.set, args), ids...)...); err != nil {
		return "", nil, err
	}
	return "SELECT " + sqlrw.Join(u.ret) + " FROM " + u.table + in, ids, nil
}

// ---- conditional / returning upserts ----

// upsert emulates INSERT … ON CONFLICT (keys) DO UPDATE SET … [WHERE …] [RETURNING …]
// as UPDATE-then-INSERT; the writer lock makes the pair atomic.
type upsert struct {
	update, insert []sqlrw.Token
	sel, none      []sqlrw.Token // nil without RETURNING
	conditional    bool          // a WHERE: a live row that fails it is left alone
}

func newUpsert(ts []sqlrw.Token, on int, target, cols []string, assigns []sqlrw.Token, where, ret int) (*upsert, error) {
	table, _ := sqlrw.InsertTarget(ts)
	vi := sqlrw.Find(ts, 0, on, "values")
	open := sqlrw.Next(ts, vi+1)
	if vi < 0 || len(target) == 0 || open >= on || !ts[open].P("(") {
		return nil, errors.New("mariadb: a conditional or returning upsert needs ON CONFLICT (columns) and a single VALUES row")
	}
	items := sqlrw.Split(ts[open+1 : sqlrw.Close(ts, open)])
	if len(items) != len(cols) {
		return nil, errors.New("mariadb: upsert VALUES and column list differ in length")
	}
	item := func(col string) ([]sqlrw.Token, error) {
		for i, c := range cols {
			if strings.Trim(c, `"`) == col {
				return cat(lex("("), sqlrw.Trim(items[i]), lex(")")), nil
			}
		}
		return nil, fmt.Errorf("mariadb: upsert refers to excluded.%s, which is not inserted", col)
	}
	var key []sqlrw.Token
	for i, k := range target {
		v, err := item(strings.Trim(k, `"`))
		if err != nil {
			return nil, err
		}
		if i > 0 {
			key = append(key, lex(" AND ")...)
		}
		key = cat(key, lex(k+" = "), v)
	}
	set, err := excluded(sqlrw.Trim(assigns), item)
	if err != nil {
		return nil, err
	}
	u := &upsert{insert: ts[:on], conditional: where >= 0}
	u.update = cat(lex("UPDATE "+table+" SET "), set, lex(" WHERE "), key)
	if where >= 0 {
		end := len(ts)
		if ret > where {
			end = ret
		}
		cond, err := excluded(sqlrw.Trim(ts[where+1:end]), item)
		if err != nil {
			return nil, err
		}
		u.update = cat(u.update, lex(" AND ("), cond, lex(")"))
	}
	if ret >= 0 {
		r := sqlrw.Trim(ts[ret+1:])
		u.sel = cat(lex("SELECT "), r, lex(" FROM "+table+" WHERE "), key)
		u.none = cat(lex("SELECT "), r, lex(" FROM "+table+" WHERE 1 = 0"))
	}
	return u, nil
}

// run applies the upsert; it returns the final SELECT (when RETURNING) and the rows changed.
func (u *upsert) run(ctx context.Context, q sqlite.Querier, args []any) (final []sqlrw.Token, n int64, err error) {
	res, err := q.ExecContext(ctx, sqlrw.Join(u.update), sqlrw.Args(u.update, args)...)
	if err != nil {
		return nil, 0, err
	}
	if n, _ = res.RowsAffected(); n > 0 { // clientFoundRows: matched rows
		return u.sel, n, nil
	}
	_, err = q.ExecContext(ctx, sqlrw.Join(u.insert), sqlrw.Args(u.insert, args)...)
	var me *gomysql.MySQLError
	if u.conditional && errors.As(err, &me) && me.Number == 1062 {
		return u.none, 0, nil // a live row the condition protects
	}
	if err != nil {
		return nil, 0, err
	}
	return u.sel, 1, nil
}

// ---- the Querier ----

type querier struct {
	q sqlite.Querier
	d *Dialect
}

func (w querier) plan(q string) *plan { return w.d.cache.Get(q, newPlan) }

// prepare runs an emulated statement's writes and returns the final query.
func (w querier) prepare(ctx context.Context, p *plan, args []any) (string, []any, error) {
	switch {
	case p.err != nil:
		return "", nil, p.err
	case p.update != nil:
		return p.update.run(ctx, w.q, args)
	case p.upsert != nil:
		final, _, err := p.upsert.run(ctx, w.q, args)
		if err == nil && final == nil {
			err = errors.New("mariadb: this upsert has no RETURNING; run it with Exec")
		}
		return sqlrw.Join(final), sqlrw.Args(final, args), err
	}
	return sqlrw.Join(p.ts), sqlrw.Args(p.ts, args), nil
}

func (w querier) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	p := w.plan(query)
	args = normArgs(args)
	switch {
	case p.err != nil:
		return nil, p.err
	case p.upsert != nil:
		_, n, err := p.upsert.run(ctx, w.q, args)
		return driver.RowsAffected(n), err
	}
	return w.q.ExecContext(ctx, sqlrw.Join(p.ts), sqlrw.Args(p.ts, args)...)
}

func (w querier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	q, a, err := w.prepare(ctx, w.plan(query), normArgs(args))
	if err != nil {
		return nil, err
	}
	return w.q.QueryContext(ctx, q, a...)
}

func (w querier) QueryRowContext(ctx context.Context, query string, args ...any) sqlite.Row {
	q, a, err := w.prepare(ctx, w.plan(query), normArgs(args))
	if err != nil {
		return sqlite.ErrRow(err)
	}
	return w.q.QueryRowContext(ctx, q, a...)
}

// normArgs turns named types into driver values (the schema stores booleans as integers, MariaDB takes true as 1).
func normArgs(args []any) []any {
	out := make([]any, len(args))
	for i, a := range args {
		if v, err := driver.DefaultParameterConverter.ConvertValue(a); err == nil {
			out[i] = v
		} else {
			out[i] = a // let the driver report it
		}
	}
	return out
}
