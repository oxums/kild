package postgres

import (
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/core/store/sqlite/sqlrw"
)

// sequenceTable stands in for SQLite's sqlite_sequence (the outbox's HeadSeq):
// the last value handed out by each AUTOINCREMENT twin's sequence.
const sequenceTable = `SELECT 'events' AS name, CASE WHEN is_called THEN last_value ELSE 0 END AS seq FROM events_seq_seq
	UNION ALL SELECT 'audit_log', CASE WHEN is_called THEN last_value ELSE 0 END FROM audit_log_seq_seq`

// Rewrite turns the store's SQLite-dialect SQL into Postgres SQL:
//   - ? placeholders become $1, $2, … (never inside literals);
//   - scalar MAX(a, b) / MIN(a, b) become GREATEST / LEAST;
//   - a derived table without an alias gets one;
//   - sqlite_sequence reads the sequences instead;
//   - INSERT OR IGNORE / OR REPLACE become ON CONFLICT DO NOTHING / DO UPDATE
//     on the primary key (Postgres names it <table>_pkey);
//   - LIKE becomes ILIKE (SQLite's LIKE ignores ASCII case);
//   - bare columns on the right of ON CONFLICT … DO UPDATE SET (and in its
//     WHERE) are qualified with the table, as SQLite reads them (Postgres
//     calls them ambiguous with excluded).
//
// ON CONFLICT, RETURNING and partial indexes are native.
func Rewrite(q string) string {
	verb, ts := sqlrw.InsertOr(sqlrw.Lex(q))
	switch verb {
	case "IGNORE":
		ts = sqlrw.Tail(ts, "ON CONFLICT DO NOTHING")
	case "REPLACE":
		table, cols := sqlrw.InsertTarget(ts)
		set := make([]string, len(cols))
		for i, c := range cols {
			set[i] = c + " = excluded." + c
		}
		ts = sqlrw.Tail(ts, `ON CONFLICT ON CONSTRAINT "`+table+`_pkey" DO UPDATE SET `+strings.Join(set, ", "))
	}
	for i := range ts {
		if ts[i].Is("like") {
			ts[i].Text = "ILIKE"
		}
	}
	ts = qualifyUpsert(ts)
	ts = sqlrw.ScalarMinMax(ts)
	ts = sqlrw.AliasDerived(ts)
	ts = sqlrw.ReplaceTable(ts, "sqlite_sequence", sequenceTable)
	n := 0
	for i := range ts {
		if ts[i].Kind == sqlrw.Param {
			n++
			ts[i].Text = "$" + strconv.Itoa(n)
		}
	}
	return sqlrw.Join(ts)
}

// qualifyUpsert prefixes the existing row's columns in DO UPDATE expressions with the table name.
func qualifyUpsert(ts []sqlrw.Token) []sqlrw.Token {
	set := -1
	for i := range ts {
		if ts[i].Is("set") {
			if d := sqlrw.Prev(ts, i); d >= 0 && ts[d].Is("update") {
				if do := sqlrw.Prev(ts, d); do >= 0 && ts[do].Is("do") {
					set = i
					break
				}
			}
		}
	}
	if set < 0 {
		return ts
	}
	table, cols := sqlrw.InsertTarget(ts)
	isCol := map[string]bool{}
	for _, c := range cols {
		isCol[c] = true
	}
	end := len(ts)
	if r := sqlrw.Find(ts, set, len(ts), "returning"); r >= 0 {
		end = r
	}
	where := sqlrw.Find(ts, set, end, "where")
	var out []sqlrw.Token
	out = append(out, ts[:set+1]...)
	rhs := false // inside an assignment's expression (or the WHERE)
	depth := 0
	for i := set + 1; i < len(ts); i++ {
		t := ts[i]
		switch {
		case i >= end:
		case i == where:
			rhs = true
		case t.P("("):
			depth++
		case t.P(")"):
			depth--
		case depth == 0 && t.P(",") && (where < 0 || i < where):
			rhs = false
		case depth == 0 && t.P("=") && !rhs:
			rhs = true
			out = append(out, t)
			continue
		case rhs && t.Kind == sqlrw.Word && isCol[t.Text]:
			p, n := sqlrw.Prev(ts, i), sqlrw.Next(ts, i+1)
			if (p < 0 || !ts[p].P(".")) && (n >= len(ts) || !ts[n].P("(")) {
				out = append(out, sqlrw.Token{Kind: sqlrw.Word, Text: table + "." + t.Text})
				continue
			}
		}
		out = append(out, t)
	}
	return out
}
