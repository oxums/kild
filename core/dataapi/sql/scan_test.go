package sqlapi

import (
	"strings"
	"testing"
)

const both, onlyPostgres, onlyMySQL = "both", "postgres", "mysql"

func engines(which string) []bool {
	return map[string][]bool{both: {false, true}, onlyPostgres: {false}, onlyMySQL: {true}}[which]
}

// TestCheckAllows: what a function needs passes, whatever is in its texts,
// names and comments, and the word that says what it does is found.
func TestCheckAllows(t *testing.T) {
	for _, c := range []struct{ on, q, verb string }{
		{both, "select 1", "SELECT"},
		{both, "  \n\t SELECT 1 ;  ", "SELECT"},
		{both, "select 1;;", "SELECT"},
		{both, "select 1; -- the end", "SELECT"},
		{both, "/* a */ -- b\n select 1", "SELECT"},
		{both, "((select 1) union (select 2))", "SELECT"},
		{both, "insert into t (a) values ('; drop table t; --')", "INSERT"},
		{both, "insert /* why */ into t values (1)", "INSERT"},
		{both, "update t set a = 'it''s; ok'", "UPDATE"},
		{both, "delete from t where a = 1", "DELETE"},
		{both, "with x as (select 1) select * from x", "SELECT"},
		{both, "with x as (select 1) update t set a = 1", "UPDATE"},
		{both, "values (1)", "VALUES"},
		{both, "table t", "TABLE"},
		{both, "explain select 1", "EXPLAIN"},
		{both, `select "a;b" from t`, "SELECT"},
		{onlyPostgres, "with x as (delete from t returning *) insert into u select * from x", "INSERT"},
		{onlyPostgres, "merge into t using u on true when matched then delete", "MERGE"},
		{onlyPostgres, "explain (verbose, costs off) select 1", "EXPLAIN"},
		{onlyPostgres, `explain (costs off) select "a" from t`, "EXPLAIN"},
		{onlyPostgres, "explain verbose with x as (select 1) select * from x", "EXPLAIN"},
		{onlyPostgres, `explain (select "a" from t)`, "EXPLAIN"},
		{onlyPostgres, "select $$ ; drop table t; $$", "SELECT"},
		{onlyPostgres, "select $a$ $b$ ; $$ ; ' $a$", "SELECT"},
		{onlyPostgres, "select $1::int4, $2", "SELECT"},
		{onlyPostgres, `select E'a\'; drop table t; --'`, "SELECT"},
		{onlyPostgres, "select E'a'\n -- on another line\n 'b\\'; drop table t'", "SELECT"},
		{onlyPostgres, `select 'C:\', 1`, "SELECT"},
		{onlyPostgres, "select /* a /* b */ ; */ 1", "SELECT"},
		{onlyPostgres, "select a$b$c from t", "SELECT"},
		{onlyPostgres, "select -- a\r 1", "SELECT"},
		{onlyPostgres, `select 1 as "into"`, "SELECT"},
		{onlyPostgres, "select 1.5e+3, .5", "SELECT"},
		{onlyMySQL, "replace into t values (1)", "REPLACE"},
		{onlyMySQL, "show tables", "SHOW"},
		{onlyMySQL, "describe t", "DESCRIBE"},
		{onlyMySQL, "desc t", "DESC"},
		{onlyMySQL, "select `a;b``;` from t # ; drop table t", "SELECT"},
		{onlyMySQL, `select 'a\'; drop table t; -- '`, "SELECT"},
		{onlyMySQL, `select "a\"; drop table t; -- "`, "SELECT"},
		{onlyMySQL, "select /*+ MAX_EXECUTION_TIME(1000) */ 1", "SELECT"},
		{onlyMySQL, "select 5--1", "SELECT"},
		{onlyMySQL, "select $a from t", "SELECT"},
		{onlyMySQL, "select a into @x from t", "SELECT"},
	} {
		for _, my := range engines(c.on) {
			if verb, no := check(my, c.q); no != nil || verb != c.verb {
				t.Errorf("mysql=%v %q: %q %v, want %s", my, c.q, verb, no, c.verb)
			}
		}
	}
}

// TestCheckRefuses: a second statement, and every statement that is not about
// rows, however it is hidden. The word is named, with what to do instead.
func TestCheckRefuses(t *testing.T) {
	for _, c := range []struct{ on, q, code, says string }{
		{both, "select 1; drop table t", "sql_one_statement", "batch"},
		{both, "select 1;select 2", "sql_one_statement", ""},
		{both, "select ';'; commit", "sql_one_statement", ""},
		{both, "select 1; /* x */ commit -- y", "sql_one_statement", ""},
		{both, "", "invalid", ""},
		{both, " -- nothing", "invalid", ""},
		{both, ";", "invalid", ""},
		{both, "select 'a", "sql_unreadable", "'"},
		{both, "select 1 /* a", "sql_unreadable", "*/"},
		{both, "select 1\x00; drop table t", "sql_unreadable", "zero byte"},
		{both, "/* \x00 */ select 1", "sql_unreadable", "zero byte"},
		{both, "begin", "sql_not_allowed", "batch"},
		{both, "commit", "sql_not_allowed", "batch"},
		{both, "/* select */ CoMmIt", "sql_not_allowed", "COMMIT"},
		{both, "-- select\ncommit", "sql_not_allowed", "COMMIT"},
		{both, "(commit)", "sql_not_allowed", "COMMIT"},
		{both, "rollback", "sql_not_allowed", "batch"},
		{both, "savepoint a", "sql_not_allowed", "batch"},
		{both, "start transaction", "sql_not_allowed", "batch"},
		{both, "set role postgres", "sql_not_allowed", "clean session"},
		{both, "do 1", "sql_not_allowed", "SELECT"},
		{both, "call p()", "sql_not_allowed", "SELECT"},
		{both, "create table x (a int)", "sql_not_allowed", "owner"},
		{both, "alter role current_user password 'x'", "sql_not_allowed", "owner"},
		{both, "drop table t", "sql_not_allowed", "owner"},
		{both, "truncate t", "sql_not_allowed", "owner"},
		{both, "grant all on t to public", "sql_not_allowed", "owner"},
		{both, "prepare x as select 1", "sql_not_allowed", "params"},
		{both, "execute x", "sql_not_allowed", "params"},
		{both, "lock tables t write", "sql_not_allowed", "FOR UPDATE"},
		{both, "'select' 1", "sql_not_allowed", "starts with '"},
		{both, "frobnicate", "sql_not_allowed", "FROBNICATE"},
		{both, "explain analyze select 1", "sql_not_allowed", "ANALYZE"},
		{onlyPostgres, "explain (analyze, buffers) delete from t", "sql_not_allowed", "ANALYZE"},
		{onlyPostgres, `explain ("analyze") delete from t`, "sql_not_allowed", "quoted option"},
		{onlyPostgres, `explain ("anal" || 'x', costs) select 1`, "sql_not_allowed", "quoted option"},
		{onlyPostgres, "explain create table x as select 1", "sql_not_allowed", "owner"},
		{onlyPostgres, "explain execute p", "sql_not_allowed", "params"},
		{onlyPostgres, "explain (costs off) declare c cursor for select 1", "sql_not_allowed", "params"},
		{onlyPostgres, "copy t to program 'id'", "sql_not_allowed", "INSERT"},
		{onlyPostgres, "copy t to '/tmp/x'", "sql_not_allowed", "COPY"},
		{onlyPostgres, "set session authorization postgres", "sql_not_allowed", "SET"},
		{onlyPostgres, "reset role", "sql_not_allowed", "RESET"},
		{onlyPostgres, "discard all", "sql_not_allowed", "DISCARD"},
		{onlyPostgres, "listen x", "sql_not_allowed", "queue"},
		{onlyPostgres, "show all", "sql_not_allowed", "current_setting"},
		{onlyPostgres, "vacuum", "sql_not_allowed", "VACUUM"},
		{onlyPostgres, "select 1 into temp x", "sql_not_allowed", "INTO"},
		{onlyPostgres, "with a as (select 1) select * into x from a", "sql_not_allowed", "INTO"},
		{onlyPostgres, "select $a$ $b$", "sql_unreadable", "$a$"},
		{onlyPostgres, "select $$ a", "sql_unreadable", "$$"},
		{onlyPostgres, "select 1$$ ' $$; drop table t; -- '", "sql_unreadable", "$"},
		{onlyPostgres, "select 1 -- a\r; drop table t", "sql_one_statement", ""}, // to Postgres \r ends the comment
		{onlyPostgres, "select /* /* */ 1", "sql_unreadable", ""},
		{onlyPostgres, `select '\'; drop table t; --'`, "sql_one_statement", ""}, // \ is no escape there
		{onlyMySQL, "select 1 --1; drop table t", "sql_one_statement", ""},       // -- without a space is no comment
		{onlyMySQL, "select 1 /* /* */; drop table t; -- */", "sql_one_statement", ""},
		{onlyMySQL, "/*! drop table t */", "sql_not_allowed", "comment"},
		{onlyMySQL, "select 1 /*!50000 into outfile '/x' */", "sql_not_allowed", "comment"},
		{onlyMySQL, "/*M! drop table t */ select 1", "sql_not_allowed", "comment"},
		{onlyMySQL, `select '\' /*! into outfile "/x" */ -- '`, "sql_not_allowed", "comment"}, // with NO_BACKSLASH_ESCAPES the text ends early
		{onlyMySQL, "select 1 into outfile '/tmp/x'", "sql_not_allowed", "OUTFILE"},
		{onlyMySQL, "select 1 INTO/**/DUMPFILE '/tmp/x'", "sql_not_allowed", "DUMPFILE"},
		{onlyMySQL, "table t into outfile '/tmp/x'", "sql_not_allowed", "OUTFILE"},
		{onlyMySQL, "load data infile '/etc/passwd' into table t", "sql_not_allowed", "LOAD"},
		{onlyMySQL, "load data local infile 'x' into table t", "sql_not_allowed", "LOAD"},
		{onlyMySQL, "handler t open", "sql_not_allowed", "HANDLER"},
		{onlyMySQL, "flush privileges", "sql_not_allowed", "FLUSH"},
		{onlyMySQL, "use mysql", "sql_not_allowed", "USE"},
		{onlyMySQL, "xa start 'a'", "sql_not_allowed", "batch"},
		{onlyMySQL, "desc analyze select 1", "sql_not_allowed", "ANALYZE"},
		{onlyMySQL, "merge into t", "sql_not_allowed", "MERGE"},
	} {
		for _, my := range engines(c.on) {
			_, no := check(my, c.q)
			if no == nil || no.Code != c.code || !strings.Contains(no.Title+no.Detail, c.says) {
				t.Errorf("mysql=%v %q: %+v, want %s with %q in it", my, c.q, no, c.code, c.says)
			}
		}
	}
}

// FuzzCheck: it always ends, and never lets another first word through.
func FuzzCheck(f *testing.F) {
	for _, q := range []string{"select 1", "E'\\", "$a$", "/*/", "--", "'", "1$", "((", "#", "`", "select e'a' 'b"} {
		f.Add(q, true)
		f.Add(q, false)
	}
	f.Fuzz(func(t *testing.T, q string, my bool) {
		if verb, no := check(my, q); no == nil && !strings.Contains(strings.ToUpper(q), verb) {
			t.Errorf("%q passed as %q", q, verb)
		}
	})
}
