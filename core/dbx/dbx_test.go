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
