package dbx

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func TestClassifySQL(t *testing.T) {
	cases := []struct {
		engine           Engine
		sql              string
		write, dangerous bool
	}{
		{Postgres, "SELECT * FROM users", false, false},
		{Postgres, "  -- DROP TABLE x\n SELECT 1", false, false},
		{Postgres, "/* DELETE FROM t */ SELECT 1", false, false},
		{Postgres, "/* outer /* nested DROP */ still comment */ SELECT 1", false, false},
		{Postgres, "SELECT 'DROP TABLE x; DELETE FROM y'", false, false},
		{Postgres, "SELECT E'it\\'s; DROP TABLE x'", false, false},
		{Postgres, "SELECT $$ DELETE FROM t; $$", false, false},
		{Postgres, "SELECT $fn$ DROP TABLE t $fn$", false, false},
		{Postgres, `SELECT "delete" FROM t`, false, false},
		{Postgres, "WITH x AS (SELECT 1) SELECT * FROM x", false, false},
		{Postgres, "WITH x AS (DELETE FROM t RETURNING *) SELECT * FROM x", true, true},
		{Postgres, "WITH x AS (DELETE FROM t WHERE id = 1 RETURNING *) SELECT * FROM x", true, false},
		{Postgres, "WITH x AS (UPDATE t SET a = 1 WHERE id = 2 RETURNING *) SELECT * FROM x WHERE true", true, false},
		{Postgres, "WITH x AS (SELECT id FROM t WHERE a) DELETE FROM t", true, true},
		{Postgres, "WITH x AS (INSERT INTO t VALUES (1) RETURNING *) SELECT 1", true, false},
		{Postgres, "SELECT * FROM t FOR UPDATE", true, false},
		{Postgres, "SELECT * FROM t FOR NO KEY UPDATE", true, false},
		{Postgres, "SELECT * FROM t FOR SHARE", true, false},
		{Postgres, "SELECT * INTO newt FROM t", true, false},
		{Postgres, "SELECT pg_terminate_backend(123)", true, false},
		{Postgres, "SELECT setval('s', 1)", true, false},
		{Postgres, "EXPLAIN DELETE FROM t", false, false},
		{Postgres, "EXPLAIN ANALYZE DELETE FROM t", true, true},
		{Postgres, "EXPLAIN (ANALYZE, BUFFERS) DELETE FROM t WHERE id = 1", true, false},
		{Postgres, "EXPLAIN ANALYZE SELECT 1", false, false},
		{Postgres, "DELETE FROM t", true, true},
		{Postgres, "DELETE FROM t WHERE id = 1", true, false},
		{Postgres, "UPDATE t SET a = 1", true, true},
		{Postgres, "UPDATE t SET a = (SELECT b FROM u WHERE u.id = 1)", true, true},
		{Postgres, "UPDATE t SET a = 1 WHERE id = 1", true, false},
		{Postgres, "INSERT INTO t VALUES (1)", true, false},
		{Postgres, "DROP TABLE t", true, true},
		{Postgres, "drop schema s cascade", true, true},
		{Postgres, "TRUNCATE t", true, true},
		{Postgres, "ALTER TABLE t ADD COLUMN c int", true, false},
		{Postgres, "ALTER TABLE t DROP COLUMN c", true, true},
		{Postgres, "GRANT SELECT ON t TO bob", true, true},
		{Postgres, "REVOKE ALL ON t FROM bob", true, true},
		{Postgres, "CREATE TABLE t (id int REFERENCES u ON DELETE CASCADE)", true, false},
		{Postgres, "VACUUM", true, false},
		{Postgres, "SET search_path = x", true, false},
		{Postgres, "FOO BAR", true, false},
		{Postgres, "SELECT 1; DROP TABLE t", true, true},
		{Postgres, "SHOW server_version", false, false},
		{Postgres, "TABLE t", false, false},
		{Postgres, "VALUES (1), (2)", false, false},
		{Postgres, "(SELECT 1) UNION (SELECT 2)", false, false},
		{MySQL, "SELECT * FROM t # DROP TABLE t", false, false},
		{MySQL, "SELECT 'it\\'s; DROP TABLE x'", false, false},
		{MySQL, `SELECT "a;DELETE FROM t"`, false, false},
		{MySQL, "SELECT `delete` FROM t", false, false},
		{MySQL, "SELECT REPLACE(name, 'a', 'b'), INSERT(name, 1, 2, 'x') FROM t", false, false},
		{MySQL, "SELECT 1 --DROP\n", false, false}, // "--" without a space is not a MySQL comment, just minus minus
		{MySQL, "/*!50000 DROP TABLE t */", true, true},
		{MySQL, "SELECT * FROM t LOCK IN SHARE MODE", true, false},
		{MySQL, "SELECT * FROM t INTO OUTFILE '/tmp/x'", true, false},
		{MySQL, "DELETE FROM t LIMIT 10", true, true},
		{MySQL, "INSERT INTO t VALUES (1) ON DUPLICATE KEY UPDATE a = 1", true, false},
		{MySQL, "REPLACE INTO t VALUES (1)", true, false},
		{MySQL, "DESCRIBE t", false, false},
		{MySQL, "EXPLAIN ANALYZE SELECT * FROM t", false, false},
		{MySQL, "DROP DATABASE app", true, true},
	}
	for _, c := range cases {
		got := Classify(c.engine, c.sql)
		if got.Write != c.write || got.Dangerous != c.dangerous {
			t.Errorf("%s %q: got write=%v dangerous=%v (%s), want write=%v dangerous=%v", c.engine, c.sql, got.Write, got.Dangerous, got.Reason, c.write, c.dangerous)
		}
		if got.Dangerous && got.Reason == "" {
			t.Errorf("%q: dangerous without a reason", c.sql)
		}
	}
	if r := Classify(Postgres, "DROP TABLE t").Reason; r != "DROP TABLE removes the table and all its rows." {
		t.Errorf("reason = %q", r)
	}
	if c := Classify("oracle", "SELECT 1"); !c.Write {
		t.Error("unknown engine must classify as write")
	}
}

func TestStatementCount(t *testing.T) {
	cases := []struct {
		sql   string
		mysql bool
		n     int
	}{
		{"", false, 0},
		{"-- only a comment", false, 0},
		{"SELECT 1;", false, 1},
		{"SELECT 1;;  ;", false, 1},
		{"SELECT 1; SELECT 2", false, 2},
		{"SELECT ';'", false, 1},
		{"SELECT $$;$$", false, 1},
		{"CREATE FUNCTION f() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1; SELECT CASE WHEN true THEN 1 END; END;", false, 1},
		{"CREATE FUNCTION f() RETURNS int BEGIN ATOMIC SELECT 1; END; SELECT 2", false, 2},
		{"BEGIN; SELECT 1", false, 2},
		{"CREATE PROCEDURE p() BEGIN DECLARE x INT; IF x THEN SELECT 1; END IF; WHILE x DO SET x = 0; END WHILE; END", true, 1},
		{"CREATE TRIGGER tr BEFORE INSERT ON t FOR EACH ROW BEGIN SET NEW.a = 1; END; SELECT 1", true, 2},
		{"SELECT 1 # ; SELECT 2", true, 1},
	}
	for _, c := range cases {
		if got := statementCount(c.sql, c.mysql); got != c.n {
			t.Errorf("statementCount(%q) = %d, want %d", c.sql, got, c.n)
		}
	}
}

func TestSQLReturnsRows(t *testing.T) {
	for sql, want := range map[string]bool{"SELECT 1": true, "show tables": true, "UPDATE t SET a=1": false, "CREATE TABLE t (a int)": false, "": true} {
		if got := sqlReturnsRows(sql); got != want {
			t.Errorf("sqlReturnsRows(%q) = %v", sql, got)
		}
	}
}

func TestParseCommandLine(t *testing.T) {
	cases := []struct {
		in   string
		want []string
		err  bool
	}{
		{"GET foo", []string{"GET", "foo"}, false},
		{"  SET   a   b  ", []string{"SET", "a", "b"}, false},
		{`SET k "hello world"`, []string{"SET", "k", "hello world"}, false},
		{`SET k "a\"b\\c\n\x41"`, []string{"SET", "k", "a\"b\\c\nA"}, false},
		{`SET k 'it\'s "x"'`, []string{"SET", "k", `it's "x"`}, false},
		{`SET k 'a\nb'`, []string{"SET", "k", `a\nb`}, false},
		{`SET k ""`, []string{"SET", "k", ""}, false},
		{`SET k "unclosed`, nil, true},
		{`SET k "a"b`, nil, true},
		{"", nil, false},
	}
	for _, c := range cases {
		got, err := parseCommandLine(c.in)
		if (err != nil) != c.err {
			t.Errorf("%q: err = %v", c.in, err)
			continue
		}
		if !c.err && !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: got %q, want %q", c.in, got, c.want)
		}
	}
}

func TestClassifyRedis(t *testing.T) {
	cases := []struct {
		cmd              string
		write, dangerous bool
	}{
		{"GET a", false, false},
		{"hgetall h", false, false},
		{"SCAN 0 MATCH user:*", false, false},
		{"CONFIG GET maxmemory", false, false},
		{"CONFIG SET maxmemory 1mb", true, false},
		{"SET a b", true, false},
		{"DEL a b", true, false},
		{"DEL user:*", true, true},
		{"UNLINK a?", true, true},
		{"FLUSHALL", true, true},
		{"flushdb async", true, true},
		{"SCRIPT FLUSH", true, true},
		{"CLIENT KILL ID 3", true, true},
		{"EVAL \"return 1\" 0", true, false},
		{`GET "unclosed`, true, false},
		{"", true, false},
	}
	for _, c := range cases {
		got := Classify(Redis, c.cmd)
		if got.Write != c.write || got.Dangerous != c.dangerous {
			t.Errorf("%q: got %+v", c.cmd, got)
		}
	}
}

func TestClassifyMongo(t *testing.T) {
	cases := []struct {
		doc              string
		write, dangerous bool
	}{
		{`{"find":"users","filter":{"age":{"$gt":3}},"limit":20}`, false, false},
		{`{"find":"users","$db":"other"}`, false, false},
		{`{"aggregate":"u","pipeline":[{"$match":{}}],"cursor":{}}`, false, false},
		{`{"aggregate":"u","pipeline":[{"$match":{}},{"$out":"x"}],"cursor":{}}`, true, false},
		{`{"aggregate":"u","pipeline":[{"$merge":{"into":"x"}}]}`, true, false},
		{`{"countDocuments":"u","filter":{}}`, false, false},
		{`{"dbStats":1}`, false, false},
		{`{"collStats":"u"}`, false, false},
		{`{"explain":{"delete":"u","deletes":[{"q":{},"limit":0}]}}`, false, false},
		{`{"insert":"u","documents":[{"a":1}]}`, true, false},
		{`{"delete":"u","deletes":[{"q":{},"limit":0}]}`, true, true},
		{`{"delete":"u","deletes":[{"q":{},"limit":1}]}`, true, false},
		{`{"delete":"u","deletes":[{"q":{"a":1},"limit":0}]}`, true, false},
		{`{"deleteMany":"u","filter":{}}`, true, true},
		{`{"update":"u","updates":[{"q":{},"u":{"$set":{"a":1}},"multi":true}]}`, true, true},
		{`{"update":"u","updates":[{"q":{},"u":{"$set":{"a":1}}}]}`, true, false},
		{`{"drop":"u"}`, true, true},
		{`{"dropDatabase":1}`, true, true},
		{`{"renameCollection":"a.b","to":"a.c","dropTarget":true}`, true, true},
		{`not json`, true, false},
		{`{}`, true, false},
		{`{"$db":"x"}`, true, false},
	}
	for _, c := range cases {
		got := Classify(Mongo, c.doc)
		if got.Write != c.write || got.Dangerous != c.dangerous {
			t.Errorf("%s: got %+v", c.doc, got)
		}
	}
}

func TestCountDocumentsPipeline(t *testing.T) {
	d, err := parseMongo(`{"countDocuments":"u","filter":{"a":1},"limit":5}`)
	if err != nil {
		t.Fatal(err)
	}
	p := countDocumentsPipeline(d)
	if p[0].Key != "aggregate" || p[0].Value != "u" {
		t.Fatalf("got %v", p)
	}
	if hasStage(p) {
		t.Error("count pipeline must not look like a write")
	}
	if got := len(p[1].Value.(bson.A)); got != 4 { // $match, $limit, $group, $project
		t.Errorf("stages = %d", got)
	}
}

func TestConvValues(t *testing.T) {
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var num pgtype.Numeric
	if err := num.Scan("12.50"); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		in   any
		want any
	}{
		{nil, nil},
		{"x", "x"},
		{true, true},
		{int32(7), int64(7)},
		{uint64(math.MaxUint64), "18446744073709551615"},
		{uint32(5), int64(5)},
		{float32(1.5), 1.5},
		{math.NaN(), "NaN"},
		{math.Inf(1), "+Inf"},
		{[]byte{0xde, 0xad}, `\xdead`},
		{[16]byte{0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc, 0xde, 0xf0, 1, 2, 3, 4, 5, 6, 7, 8}, "12345678-9abc-def0-0102-030405060708"},
		{ts, "2026-01-02T03:04:05Z"},
		{num, "12.50"},
		{netip.MustParsePrefix("10.0.0.0/8"), "10.0.0.0/8"},
		{map[string]any{"a": int16(1), "b": []any{"x", nil}}, map[string]any{"a": int64(1), "b": []any{"x", nil}}},
		{map[any]any{"k": "v"}, map[string]any{"k": "v"}},
		{struct{ A int }{3}, map[string]any{"A": float64(3)}},
	}
	for _, c := range cases {
		cv := conv{max: 100}
		if got := cv.value(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("value(%#v) = %#v, want %#v", c.in, got, c.want)
		}
	}
}

func TestConvTruncates(t *testing.T) {
	cv := conv{max: 5}
	if got := cv.str("héllo wörld"); got != "héll…" || !cv.truncated {
		t.Errorf("str = %q truncated=%v", got, cv.truncated)
	}
	cv = conv{max: 6}
	if got := cv.str("ab€"); got != "ab€" || cv.truncated { // exactly 5 bytes fits
		t.Errorf("str = %q", got)
	}
	cv = conv{max: 3}
	if got := cv.str("ab€"); got != "ab…" { // never splits the € rune
		t.Errorf("rune cut = %q", got)
	}
	cv = conv{max: 6}
	if got := cv.bytes([]byte{1, 2, 3, 4}); got != `\x0102…` || !cv.truncated {
		t.Errorf("bytes = %q", got)
	}
	cv = conv{max: 4}
	if got := cv.value(map[string]any{"a": "long string"}); !reflect.DeepEqual(got, map[string]any{"a": "long…"}) {
		t.Errorf("nested = %#v", got)
	}
}

func TestMySQLValue(t *testing.T) {
	cv := conv{max: 100}
	cases := []struct {
		typ  string
		in   []byte
		want any
	}{
		{"INT", []byte("42"), int64(42)},
		{"UNSIGNED BIGINT", []byte("18446744073709551615"), "18446744073709551615"},
		{"DOUBLE", []byte("1.25"), 1.25},
		{"DECIMAL", []byte("10.50"), "10.50"},
		{"JSON", []byte(`{"a":[1,"x"]}`), map[string]any{"a": []any{float64(1), "x"}}},
		{"BLOB", []byte{0xff}, `\xff`},
		{"DATETIME", []byte("2026-01-02 03:04:05"), "2026-01-02T03:04:05Z"},
		{"DATETIME", []byte("0000-00-00 00:00:00"), "0000-00-00 00:00:00"},
		{"VARCHAR", []byte("hi"), "hi"},
		{"VARCHAR", nil, nil},
	}
	for _, c := range cases {
		if got := myValue(&cv, c.typ, c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %q = %#v, want %#v", c.typ, c.in, got, c.want)
		}
	}
}

func TestMongoValue(t *testing.T) {
	oid := bson.NewObjectID()
	dec, err := bson.ParseDecimal128("15")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := bson.Marshal(bson.D{
		{Key: "_id", Value: oid}, {Key: "n", Value: int32(3)}, {Key: "big", Value: int64(1 << 60)},
		{Key: "when", Value: bson.DateTime(0)}, {Key: "tags", Value: bson.A{"a", 1.5}},
		{Key: "sub", Value: bson.D{{Key: "x", Value: true}}}, {Key: "nil", Value: nil},
		{Key: "dec", Value: dec},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw2, _ := bson.Marshal(bson.D{{Key: "other", Value: "y"}})
	res := docsResult([]bson.Raw{raw, raw2}, 100, false)
	var names []string
	for _, c := range res.Columns {
		names = append(names, c.Name)
	}
	if strings.Join(names, ",") != "_id,n,big,when,tags,sub,nil,dec,other" {
		t.Fatalf("columns = %v", names)
	}
	want := []any{map[string]any{"$oid": oid.Hex()}, int64(3), int64(1 << 60), map[string]any{"$date": "1970-01-01T00:00:00Z"},
		[]any{"a", 1.5}, map[string]any{"x": true}, nil, map[string]any{"$numberDecimal": "15"}, nil}
	if !reflect.DeepEqual(res.Rows[0], want) {
		t.Errorf("row 0 = %#v", res.Rows[0])
	}
	if res.Rows[1][8] != "y" || res.Rows[1][0] != nil {
		t.Errorf("row 1 = %#v", res.Rows[1])
	}
}

func TestQuoting(t *testing.T) {
	if got := quoteMySQL("we`ird"); got != "`we``ird`" {
		t.Errorf("quoteMySQL = %s", got)
	}
	if got := (pgx.Identifier{"my schema", `ta"ble`}).Sanitize(); got != `"my schema"."ta""ble"` {
		t.Errorf("pg = %s", got)
	}
}

func TestParseTarget(t *testing.T) {
	tg, err := parseTarget(Postgres, "postgresql://app:s3cret@10.88.0.5/app")
	if err != nil {
		t.Fatal(err)
	}
	if tg.host != "10.88.0.5:5432" || tg.user != "app" || tg.password != "s3cret" || tg.database != "app" {
		t.Errorf("target = %+v", tg)
	}
	for _, c := range []struct {
		e Engine
		u string
	}{{Postgres, "mysql://a@b/c"}, {"oracle", "x://y"}, {Postgres, "::not a url s3cret"}, {Redis, "redis://"}} {
		_, err := parseTarget(c.e, c.u)
		var e *Error
		if !errors.As(err, &e) || e.Code != CodeUnsupported || e.Fix == "" {
			t.Errorf("%s %q: err = %v", c.e, c.u, err)
		}
		if err != nil && strings.Contains(err.Error(), "s3cret") {
			t.Errorf("error leaks the password: %v", err)
		}
	}
}

func testTarget(e Engine) *target {
	return &target{engine: e, host: "10.88.0.5:5432", user: "app", password: "hunter22", database: "app",
		o: Options{}.withDefaults()}
}

func TestErrorMapping(t *testing.T) {
	pg := testTarget(Postgres)
	my := testTarget(MySQL)
	rd := testTarget(Redis)
	mg := testTarget(Mongo)
	dialErr := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	cases := []struct {
		name string
		err  *Error
		code string
	}{
		{"pg auth", pgError(pg, &pgconn.PgError{Code: "28P01", Message: "password authentication failed"}, true), CodeAuthFailed},
		{"pg db missing", pgError(pg, &pgconn.PgError{Code: "3D000", Message: "no db"}, true), CodeNotFound},
		{"pg timeout", pgError(pg, &pgconn.PgError{Code: "57014", Message: "canceling statement due to statement timeout"}, false), CodeTimeout},
		{"pg read only", pgError(pg, &pgconn.PgError{Code: "25006", Message: "cannot execute INSERT in a read-only transaction"}, false), CodeReadOnly},
		{"pg multi", pgError(pg, &pgconn.PgError{Code: "42601", Message: "cannot insert multiple commands into a prepared statement"}, false), CodeMultipleStatements},
		{"pg syntax", pgError(pg, &pgconn.PgError{Code: "42601", Message: "syntax error at or near \"SELEC\"", Position: 1}, false), CodeSyntax},
		{"pg no table", pgError(pg, &pgconn.PgError{Code: "42P01", Message: "relation does not exist"}, false), CodeNotFound},
		{"pg other", pgError(pg, &pgconn.PgError{Code: "22012", Message: "division by zero"}, false), CodeQueryFailed},
		{"pg other while connecting", pgError(pg, &pgconn.PgError{Code: "XX000", Message: "boom"}, true), CodeUnreachable},
		{"pg dial", pgError(pg, dialErr, true), CodeUnreachable},
		{"pg ctx", pgError(pg, context.DeadlineExceeded, false), CodeTimeout},
		{"pg cancel", pgError(pg, context.Canceled, false), CodeQueryFailed},
		{"pg wrapped dbx", pgError(pg, fmt.Errorf("x: %w", &Error{Code: CodeNotFound, Title: "t", Fix: "f"}), false), CodeNotFound},
		{"my auth", myError(my, &mysql.MySQLError{Number: 1045, Message: "Access denied"}, true), CodeAuthFailed},
		{"my syntax", myError(my, &mysql.MySQLError{Number: 1064, Message: "You have an error"}, false), CodeSyntax},
		{"my read only", myError(my, &mysql.MySQLError{Number: 1792, Message: "READ ONLY"}, false), CodeReadOnly},
		{"my timeout", myError(my, &mysql.MySQLError{Number: 3024, Message: "maximum statement execution time exceeded"}, false), CodeTimeout},
		{"mariadb timeout", myError(my, &mysql.MySQLError{Number: 1969, Message: "max_statement_time exceeded"}, false), CodeTimeout},
		{"my no table", myError(my, &mysql.MySQLError{Number: 1146, Message: "doesn't exist"}, false), CodeNotFound},
		{"my dial", myError(my, dialErr, true), CodeUnreachable},
		{"my bad conn", myError(my, mysql.ErrInvalidConn, false), CodeUnreachable},
		{"redis auth", redisError(rd, errors.New("WRONGPASS invalid username-password pair"), true), CodeAuthFailed},
		{"redis noauth", redisError(rd, errors.New("NOAUTH Authentication required."), true), CodeAuthFailed},
		{"redis unknown", redisError(rd, errors.New("ERR unknown command 'FOO'"), false), CodeSyntax},
		{"redis wrongtype", redisError(rd, errors.New("WRONGTYPE Operation against a key"), false), CodeQueryFailed},
		{"redis dial", redisError(rd, dialErr, true), CodeUnreachable},
		{"mongo auth", mongoError(mg, mongo.CommandError{Code: 18, Message: "Authentication failed."}, true), CodeAuthFailed},
		{"mongo timeout", mongoError(mg, mongo.CommandError{Code: 50, Message: "operation exceeded time limit"}, false), CodeTimeout},
		{"mongo no cmd", mongoError(mg, mongo.CommandError{Code: 59, Message: "no such command: 'fnd'"}, false), CodeSyntax},
		{"mongo unauthorized", mongoError(mg, mongo.CommandError{Code: 13, Message: "not authorized"}, false), CodeQueryFailed},
		{"mongo selection", mongoError(mg, errors.New("server selection error: context deadline exceeded"), true), CodeUnreachable},
		{"mongo flattened deadline", mongoError(mg, errors.New("connection(x) incomplete read of message header: context deadline exceeded"), false), CodeTimeout},
		{"mongo wrapped deadline", mongoError(mg, mongo.CommandError{Code: 0, Message: "incomplete read of message header: context deadline exceeded", Labels: []string{"NetworkError"}}, false), CodeTimeout},
		{"mongo auth text", mongoError(mg, errors.New("connection() error: auth error: sasl conversation error"), true), CodeAuthFailed},
	}
	for _, c := range cases {
		if c.err == nil || c.err.Code != c.code {
			t.Errorf("%s: got %+v, want code %s", c.name, c.err, c.code)
			continue
		}
		if c.err.Title == "" || c.err.Fix == "" {
			t.Errorf("%s: missing title or fix: %+v", c.name, c.err)
		}
	}
	auth := pgError(pg, &pgconn.PgError{Code: "28P01", Message: "password authentication failed"}, true)
	if !strings.Contains(auth.Fix, "POSTGRES_PASSWORD") {
		t.Errorf("auth fix = %q", auth.Fix)
	}
	if to := pg.timeout(context.DeadlineExceeded); !strings.Contains(to.Fix, "db.explorer.statement_timeout") {
		t.Errorf("timeout fix = %q", to.Fix)
	}
	if un := pg.unreachable(dialErr); !strings.Contains(un.Title, "10.88.0.5:5432") {
		t.Errorf("unreachable title = %q", un.Title)
	}
	leak := pg.failed(errors.New("bad password hunter22"), "")
	if strings.Contains(leak.Detail, "hunter22") {
		t.Errorf("detail leaks password: %q", leak.Detail)
	}
	var e *Error
	if !errors.As(fmt.Errorf("wrap: %w", leak), &e) || !errors.Is(leak, leak.Err) {
		t.Error("Error must unwrap")
	}
}

func TestCheckSQL(t *testing.T) {
	tg := testTarget(Postgres)
	codeOf := func(err error) string {
		var e *Error
		if errors.As(err, &e) {
			return e.Code
		}
		return ""
	}
	if c := codeOf(checkSQL(tg, "SELECT 1; SELECT 2", false, true)); c != CodeMultipleStatements {
		t.Errorf("multi = %s", c)
	}
	if c := codeOf(checkSQL(tg, "-- nothing", false, false)); c != CodeSyntax {
		t.Errorf("empty = %s", c)
	}
	if c := codeOf(checkSQL(tg, "DELETE FROM t", false, false)); c != CodeReadOnly {
		t.Errorf("read only = %s", c)
	}
	if err := checkSQL(tg, "DELETE FROM t", false, true); err != nil {
		t.Errorf("write mode = %v", err)
	}
	if err := checkSQL(tg, "SELECT 1;", false, false); err != nil {
		t.Errorf("select = %v", err)
	}
}

func TestOptionsAndCursors(t *testing.T) {
	o := Options{MaxRows: 50}.withDefaults()
	if o.limit(0) != 50 || o.limit(10) != 10 || o.limit(500) != 50 || o.StatementTimeout != DefaultStatementTimeout {
		t.Errorf("options = %+v", o)
	}
	tg := testTarget(Postgres)
	if n, err := offsetCursor(tg, "40"); n != 40 || err != nil {
		t.Errorf("cursor = %d %v", n, err)
	}
	for _, bad := range []string{"-1", "x"} {
		if _, err := offsetCursor(tg, bad); err == nil {
			t.Errorf("cursor %q accepted", bad)
		}
	}
	if _, err := scanCursor(tg, "abc"); err == nil {
		t.Error("scan cursor accepted")
	}
	if n, err := redisDBIndex("db12"); n != 12 || err != nil {
		t.Errorf("db index = %d %v", n, err)
	}
	if _, err := redisDBIndex("users"); err == nil {
		t.Error("bad db name accepted")
	}
}

func TestParseKeyspace(t *testing.T) {
	got := parseKeyspace("# Keyspace\r\ndb0:keys=3,expires=1,avg_ttl=0\r\ndb5:keys=10,expires=0,avg_ttl=0\r\n")
	want := []Object{{Name: "db0", Kind: "keyspace", Rows: 3}, {Name: "db5", Kind: "keyspace", Rows: 10}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
}

func TestCommandFlags(t *testing.T) {
	flags, ok := commandFlags([]any{[]any{"get", int64(2), []any{"readonly", "fast"}}})
	if !ok || !flags["readonly"] || flags["write"] {
		t.Errorf("flags = %v %v", flags, ok)
	}
	flags, ok = commandFlags([]any{[]any{"set", int64(-3), map[any]any{"write": struct{}{}, "denyoom": struct{}{}}}})
	if !ok || !flags["write"] {
		t.Errorf("resp3 flags = %v", flags)
	}
	if _, ok := commandFlags([]any{nil}); ok {
		t.Error("nil entry must be unknown")
	}
}

func TestRedisResult(t *testing.T) {
	o := Options{MaxRows: 2, MaxCellBytes: 10}
	r := redisResult([]any{"a", "b", "c"}, o, "LRANGE")
	if len(r.Rows) != 2 || !r.Truncated || r.Command != "LRANGE 3" {
		t.Errorf("array = %+v", r)
	}
	r = redisResult(map[any]any{"b": "2", "a": "1"}, o, "HGETALL")
	if !reflect.DeepEqual(r.Rows, [][]any{{"a", "1"}, {"b", "2"}}) {
		t.Errorf("map = %+v", r.Rows)
	}
	r = redisResult(nil, o, "GET")
	if len(r.Rows) != 1 || r.Rows[0][0] != nil {
		t.Errorf("nil = %+v", r)
	}
}

func TestParseUsedMemory(t *testing.T) {
	n, err := parseUsedMemory("# Memory\r\nused_memory:1048576\r\nused_memory_human:1.00M\r\n")
	if err != nil || n != 1048576 {
		t.Fatalf("got %d, %v", n, err)
	}
	if _, err := parseUsedMemory("# Memory\r\n"); err == nil {
		t.Fatal("no used_memory line should fail")
	}
	if bsonNumber(int32(3))+bsonNumber(int64(4))+bsonNumber(5.0)+bsonNumber("x") != 12 {
		t.Fatal("bsonNumber")
	}
}
