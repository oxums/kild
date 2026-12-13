package dbx

// Integration tests against real servers. Each runs only when its URL is set:
//
//	KILD_DBX_POSTGRES_URL=postgresql://postgres:pgpass@127.0.0.1:19210/app
//	KILD_DBX_MYSQL_URL=mysql://root:rootpass@127.0.0.1:19211/app
//	KILD_DBX_MARIADB_URL=mysql://root:rootpass@127.0.0.1:19212/app
//	KILD_DBX_REDIS_URL=redis://:redispass@127.0.0.1:19213/0
//	KILD_DBX_MONGO_URL=mongodb://root:mongopass@127.0.0.1:19214/app?authSource=admin

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func envURL(t *testing.T, name string) string {
	t.Helper()
	u := os.Getenv(name)
	if u == "" {
		t.Skipf("%s is not set", name)
	}
	return u
}

var testOpts = Options{ConnectTimeout: 5 * time.Second, StatementTimeout: 10 * time.Second, MaxRows: 100, MaxCellBytes: 4096}

func openT(t *testing.T, e Engine, u string, o Options) Client {
	t.Helper()
	c, err := Open(context.Background(), e, u, o)
	if err != nil {
		t.Fatalf("Open %s: %v", e, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func q(t *testing.T, c Client, text string, write bool) *Result {
	t.Helper()
	r, err := c.Query(context.Background(), text, write)
	if err != nil {
		t.Fatalf("Query %q: %v", text, err)
	}
	return r
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("want error code %s, got %v", code, err)
	}
	if e.Title == "" || e.Fix == "" {
		t.Fatalf("error without title or fix: %+v", e)
	}
}

// withPort/withPassword rewrite a URL to make unreachable and bad-auth variants.
func withPort(u, port string) string {
	p, _ := url.Parse(u)
	p.Host = p.Hostname() + ":" + port
	return p.String()
}

func withPassword(u, pw string) string {
	p, _ := url.Parse(u)
	p.User = url.UserPassword(p.User.Username(), pw)
	return p.String()
}

func checkConnectErrors(t *testing.T, e Engine, u string) {
	t.Helper()
	o := testOpts
	o.ConnectTimeout = 3 * time.Second
	_, err := Open(context.Background(), e, withPort(u, "19219"), o)
	wantCode(t, err, CodeUnreachable)
	_, err = Open(context.Background(), e, withPassword(u, "wrong-password"), o)
	wantCode(t, err, CodeAuthFailed)
	if strings.Contains(err.Error(), "wrong-password") {
		t.Errorf("error leaks the password: %v", err)
	}
}

func findObject(objs []Object, schema, name string) *Object {
	for i := range objs {
		if objs[i].Schema == schema && objs[i].Name == name {
			return &objs[i]
		}
	}
	return nil
}

// pageAll browses every page and returns the first column of each row.
func pageAll(t *testing.T, c Client, r BrowseRequest) []any {
	t.Helper()
	var out []any
	for i := 0; ; i++ {
		res, err := c.Browse(context.Background(), r)
		if err != nil {
			t.Fatalf("Browse %+v: %v", r, err)
		}
		// Redis SCAN's COUNT is a hint, so a key page may run a little over the limit.
		if len(res.Rows) > testOpts.MaxRows || (r.Pattern == "" && len(res.Rows) > r.Limit) {
			t.Fatalf("page has %d rows, limit %d", len(res.Rows), r.Limit)
		}
		for _, row := range res.Rows {
			out = append(out, row[0])
		}
		if res.Next == "" {
			return out
		}
		if i > 100 {
			t.Fatal("paging never ends")
		}
		r.Cursor = res.Next
	}
}

func TestPostgresIntegration(t *testing.T) {
	u := envURL(t, "KILD_DBX_POSTGRES_URL")
	checkConnectErrors(t, Postgres, u)
	c := openT(t, Postgres, u, testOpts)
	ctx := context.Background()

	q(t, c, "DROP TABLE IF EXISTS items CASCADE", true)
	q(t, c, `CREATE TABLE items (id int PRIMARY KEY, name text, data jsonb, raw bytea, uid uuid DEFAULT gen_random_uuid(), price numeric, created timestamptz DEFAULT now())`, true)
	ins := q(t, c, `INSERT INTO items (id, name, data, raw, price) SELECT g, 'item' || g, jsonb_build_object('n', g), '\xdead'::bytea, g * 1.5 FROM generate_series(25, 1, -1) g`, true)
	if ins.Affected != 25 || ins.Command != "INSERT 0 25" {
		t.Fatalf("insert = %+v", ins)
	}
	q(t, c, "CREATE VIEW items_view AS SELECT id, name FROM items", true)
	q(t, c, "ANALYZE items", true)
	checkReadOnly(t, c, Postgres, u, "INSERT INTO items (id) VALUES (999)", "DELETE FROM items WHERE id = 999")

	checkSize(t, c)
	objs, err := c.Objects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if o := findObject(objs, "public", "items"); o == nil || o.Kind != "table" || o.Rows != 25 {
		t.Fatalf("items object = %+v", o)
	}
	if o := findObject(objs, "public", "items_view"); o == nil || o.Kind != "view" || o.Rows != -1 {
		t.Fatalf("view object = %+v", o)
	}
	for _, o := range objs {
		if o.Schema == "pg_catalog" || o.Schema == "information_schema" {
			t.Fatalf("system object listed: %+v", o)
		}
	}

	ids := pageAll(t, c, BrowseRequest{Name: "items", Limit: 10})
	if len(ids) != 25 || ids[0] != int64(1) || ids[24] != int64(25) {
		t.Fatalf("paged ids = %v", ids)
	}
	page, err := c.Browse(ctx, BrowseRequest{Schema: "public", Name: "items", Limit: 10, Cursor: "20"})
	if err != nil || len(page.Rows) != 5 || page.Next != "" {
		t.Fatalf("last page = %+v %v", page, err)
	}
	row := page.Rows[0]
	if row[2].(map[string]any)["n"] != float64(21) || row[3] != `\xdead` || row[5] != "31.5" {
		t.Fatalf("values = %#v", row)
	}
	if s, _ := row[4].(string); len(s) != 36 {
		t.Fatalf("uuid = %#v", row[4])
	}
	if s, _ := row[6].(string); !strings.Contains(s, "T") {
		t.Fatalf("timestamptz = %#v", row[6])
	}
	if page.Columns[2].Type != "jsonb" {
		t.Fatalf("columns = %+v", page.Columns)
	}
	_, err = c.Browse(ctx, BrowseRequest{Name: "nope"})
	wantCode(t, err, CodeNotFound)

	// Read-only: refused before it runs, and by the server for writes Classify can't see.
	_, err = c.Query(ctx, "INSERT INTO items (id) VALUES (100)", false)
	wantCode(t, err, CodeReadOnly)
	q(t, c, "CREATE OR REPLACE FUNCTION sneaky() RETURNS int LANGUAGE sql AS $$ INSERT INTO items (id) VALUES (999) RETURNING 1 $$", true)
	_, err = c.Query(ctx, "SELECT sneaky()", false)
	wantCode(t, err, CodeReadOnly)
	if r := q(t, c, "SELECT count(*) FROM items WHERE id = 999", false); r.Rows[0][0] != int64(0) {
		t.Fatal("read-only transaction leaked a write")
	}
	r := q(t, c, "SELECT id, name FROM items WHERE id <= 3 ORDER BY id", false)
	if len(r.Rows) != 3 || r.Command != "SELECT 3" || r.Columns[1].Name != "name" {
		t.Fatalf("select = %+v", r)
	}

	// Write mode.
	if r := q(t, c, "UPDATE items SET name = 'changed' WHERE id = 1", true); r.Affected != 1 || r.Command != "UPDATE 1" {
		t.Fatalf("update = %+v", r)
	}
	q(t, c, "VACUUM items", true) // can't run in a transaction block: falls back to autocommit

	// One statement only: refused up front, and by the server through the extended protocol.
	_, err = c.Query(ctx, "SELECT 1; SELECT 2", false)
	wantCode(t, err, CodeMultipleStatements)
	pc := c.(*pgClient)
	err = pc.inTx(ctx, true, func(ctx context.Context, tx pgx.Tx) error {
		_, _, err := pc.collect(ctx, tx, "SELECT 1; SELECT 2", 10)
		return err
	})
	wantCode(t, pgError(pc.t, err, false), CodeMultipleStatements)

	// Truncation by MaxRows and MaxCellBytes.
	small := testOpts
	small.MaxRows, small.MaxCellBytes = 5, 8
	sc := openT(t, Postgres, u, small)
	if r := q(t, sc, "SELECT repeat('x', 50) FROM generate_series(1, 20)", false); len(r.Rows) != 5 || !r.Truncated || r.Rows[0][0] != "xxxxxxxx…" {
		t.Fatalf("truncated = %+v", r)
	}

	// Statement timeout.
	fast := testOpts
	fast.StatementTimeout = 500 * time.Millisecond
	fc := openT(t, Postgres, u, fast)
	start := time.Now()
	_, err = fc.Query(ctx, "SELECT pg_sleep(5)", false)
	wantCode(t, err, CodeTimeout)
	if time.Since(start) > 3*time.Second {
		t.Fatalf("timeout took %s", time.Since(start))
	}

	// Extensions.
	ext := c.(Extensions)
	list, err := ext.Extensions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	installed := func(name string) (string, bool) {
		list, err := ext.Extensions(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range list {
			if e.Name == name {
				return e.InstalledVersion, true
			}
		}
		return "", false
	}
	if _, ok := installed("pgcrypto"); !ok || len(list) < 10 {
		t.Fatalf("extensions = %d, pgcrypto missing", len(list))
	}
	if err := ext.SetExtension(ctx, "pgcrypto", true, false); err != nil {
		t.Fatal(err)
	}
	if v, _ := installed("pgcrypto"); v == "" {
		t.Fatal("pgcrypto not installed")
	}
	if err := ext.SetExtension(ctx, "pgcrypto", false, true); err != nil {
		t.Fatal(err)
	}
	if v, _ := installed("pgcrypto"); v != "" {
		t.Fatal("pgcrypto still installed")
	}
	wantCode(t, ext.SetExtension(ctx, `nope"; DROP TABLE items; --`, true, false), CodeNotFound)

	q(t, c, "DROP TABLE items CASCADE", true)
	q(t, c, "DROP FUNCTION sneaky()", true)
}

func TestMySQLIntegration(t *testing.T)   { mysqlIntegration(t, envURL(t, "KILD_DBX_MYSQL_URL")) }
func TestMariaDBIntegration(t *testing.T) { mysqlIntegration(t, envURL(t, "KILD_DBX_MARIADB_URL")) }

func mysqlIntegration(t *testing.T, u string) {
	checkConnectErrors(t, MySQL, u)
	c := openT(t, MySQL, u, testOpts)
	ctx := context.Background()

	q(t, c, "DROP TABLE IF EXISTS items", true)
	q(t, c, "CREATE TABLE items (id INT PRIMARY KEY, name VARCHAR(50), data JSON, raw BLOB, created DATETIME, price DECIMAL(10,2))", true)
	var vals []string
	for i := 25; i >= 1; i-- {
		vals = append(vals, fmt.Sprintf(`(%d, 'item%d', '{"n": %d}', X'DEAD', '2026-01-02 03:04:05', %d.50)`, i, i, i, i))
	}
	if r := q(t, c, "INSERT INTO items VALUES "+strings.Join(vals, ", "), true); r.Affected != 25 {
		t.Fatalf("insert = %+v", r)
	}
	q(t, c, "CREATE OR REPLACE VIEW items_view AS SELECT id, name FROM items", true)
	checkReadOnly(t, c, MySQL, u, "INSERT INTO items (id) VALUES (999)", "DELETE FROM items WHERE id = 999")

	checkSize(t, c)
	objs, err := c.Objects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if o := findObject(objs, "app", "items"); o == nil || o.Kind != "table" {
		t.Fatalf("items object = %+v (%+v)", o, objs)
	}
	if o := findObject(objs, "app", "items_view"); o == nil || o.Kind != "view" {
		t.Fatalf("view object = %+v", o)
	}
	for _, o := range objs {
		if contains(mySystemSchemas, o.Schema) {
			t.Fatalf("system object listed: %+v", o)
		}
	}

	ids := pageAll(t, c, BrowseRequest{Name: "items", Limit: 10})
	if len(ids) != 25 || ids[0] != int64(1) || ids[24] != int64(25) {
		t.Fatalf("paged ids = %v", ids)
	}
	page, err := c.Browse(ctx, BrowseRequest{Schema: "app", Name: "items", Limit: 10, Cursor: "20"})
	if err != nil || len(page.Rows) != 5 || page.Next != "" {
		t.Fatalf("last page = %+v %v", page, err)
	}
	row := page.Rows[0]
	jsonOK := false
	switch v := row[2].(type) {
	case map[string]any:
		jsonOK = v["n"] == float64(21)
	case string: // MariaDB's JSON is an alias of LONGTEXT
		jsonOK = strings.Contains(v, "21")
	}
	if !jsonOK || row[3] != `\xdead` || row[4] != "2026-01-02T03:04:05Z" || row[5] != "21.50" {
		t.Fatalf("values = %#v (%+v)", row, page.Columns)
	}
	_, err = c.Browse(ctx, BrowseRequest{Name: "nope"})
	wantCode(t, err, CodeNotFound)

	_, err = c.Query(ctx, "INSERT INTO items (id) VALUES (100)", false)
	wantCode(t, err, CodeReadOnly)
	mc := c.(*myClient)
	_, _, err = mc.run(ctx, "INSERT INTO items (id) VALUES (100)", false, 10) // past Classify: the server refuses
	wantCode(t, myError(mc.t, err, false), CodeReadOnly)
	if r := q(t, c, "SELECT COUNT(*) FROM items WHERE id = 100", false); r.Rows[0][0] != int64(0) {
		t.Fatal("read-only transaction leaked a write")
	}
	if r := q(t, c, "SELECT id, name FROM items WHERE id <= 3 ORDER BY id", false); len(r.Rows) != 3 || r.Command != "SELECT 3" {
		t.Fatalf("select = %+v", r)
	}
	if r := q(t, c, "UPDATE items SET name = 'changed' WHERE id = 1", true); r.Affected != 1 || r.Command != "UPDATE 1" {
		t.Fatalf("update = %+v", r)
	}

	_, err = c.Query(ctx, "SELECT 1; SELECT 2", false)
	wantCode(t, err, CodeMultipleStatements)
	if _, _, err := mc.run(ctx, "SELECT 1; SELECT 2", false, 10); err == nil {
		t.Fatal("server accepted two statements: multiStatements must be off")
	}

	fast := testOpts
	fast.StatementTimeout = 500 * time.Millisecond
	fc := openT(t, MySQL, u, fast)
	start := time.Now()
	_, err = fc.Query(ctx, "SELECT COUNT(*) FROM information_schema.columns a, information_schema.columns b, information_schema.columns c", false)
	wantCode(t, err, CodeTimeout)
	if time.Since(start) > 5*time.Second {
		t.Fatalf("timeout took %s", time.Since(start))
	}

	q(t, c, "DROP VIEW items_view", true)
	q(t, c, "DROP TABLE items", true)
}

func TestRedisIntegration(t *testing.T) {
	u := envURL(t, "KILD_DBX_REDIS_URL")
	checkConnectErrors(t, Redis, u)
	c := openT(t, Redis, u, testOpts)
	ctx := context.Background()

	for i := 1; i <= 25; i++ {
		q(t, c, fmt.Sprintf("SET dbxtest:s:%02d v%d", i, i), true)
	}
	q(t, c, "EXPIRE dbxtest:s:01 1000", true)
	q(t, c, `HSET dbxtest:h f1 "hello world" f2 v2`, true)
	q(t, c, "DEL dbxtest:l dbxtest:x", true)
	q(t, c, "RPUSH dbxtest:l a b c", true)
	q(t, c, "SADD dbxtest:set x y", true)
	q(t, c, "ZADD dbxtest:z 1 a 2.5 b", true)
	for i := 0; i < 3; i++ {
		q(t, c, fmt.Sprintf("XADD dbxtest:x * f %d", i), true)
	}

	checkSize(t, c)
	objs, err := c.Objects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if o := findObject(objs, "", "db0"); o == nil || o.Rows < 30 || o.Kind != "keyspace" {
		t.Fatalf("db0 = %+v", objs)
	}

	keys := pageAll(t, c, BrowseRequest{Name: "db0", Pattern: "dbxtest:s:*", Limit: 10})
	seen := map[any]bool{}
	for _, k := range keys {
		seen[k] = true
	}
	if len(seen) != 25 {
		t.Fatalf("scanned %d unique keys: %v", len(seen), keys)
	}
	page, err := c.Browse(ctx, BrowseRequest{Pattern: "dbxtest:s:01"})
	if err != nil {
		t.Fatal(err)
	}
	for page.Next != "" && len(page.Rows) == 0 { // SCAN may return empty batches
		page, err = c.Browse(ctx, BrowseRequest{Pattern: "dbxtest:s:01", Cursor: page.Next})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(page.Rows) != 1 || page.Rows[0][1] != "string" || page.Rows[0][3] != int64(2) {
		t.Fatalf("key row = %+v", page.Rows)
	}
	if ttl, _ := page.Rows[0][2].(int64); ttl <= 0 || ttl > 1000 {
		t.Fatalf("ttl = %v", page.Rows[0][2])
	}

	browse := func(r BrowseRequest) *Result {
		t.Helper()
		res, err := c.Browse(ctx, r)
		if err != nil {
			t.Fatalf("Browse %+v: %v", r, err)
		}
		return res
	}
	if r := browse(BrowseRequest{Key: "dbxtest:s:05"}); r.Rows[0][0] != "v5" {
		t.Fatalf("string = %+v", r)
	}
	if r := browse(BrowseRequest{Key: "dbxtest:h"}); len(r.Rows) != 2 || r.Columns[0].Name != "field" {
		t.Fatalf("hash = %+v", r)
	}
	if r := browse(BrowseRequest{Key: "dbxtest:l", Limit: 2}); len(r.Rows) != 2 || r.Next != "2" || r.Rows[1][1] != "b" {
		t.Fatalf("list = %+v", r)
	}
	if r := browse(BrowseRequest{Key: "dbxtest:l", Limit: 2, Cursor: "2"}); len(r.Rows) != 1 || r.Next != "" || r.Rows[0][0] != int64(2) {
		t.Fatalf("list page 2 = %+v", r)
	}
	if r := browse(BrowseRequest{Key: "dbxtest:set"}); len(r.Rows) != 2 {
		t.Fatalf("set = %+v", r)
	}
	if r := browse(BrowseRequest{Key: "dbxtest:z"}); len(r.Rows) != 2 || r.Rows[1][0] != "b" || r.Rows[1][1] != 2.5 {
		t.Fatalf("zset = %+v", r)
	}
	r1 := browse(BrowseRequest{Key: "dbxtest:x", Limit: 2})
	if len(r1.Rows) != 2 || r1.Next == "" {
		t.Fatalf("stream = %+v", r1)
	}
	if r2 := browse(BrowseRequest{Key: "dbxtest:x", Limit: 2, Cursor: r1.Next}); len(r2.Rows) != 1 || r2.Rows[0][1].(map[string]any)["f"] != "2" {
		t.Fatalf("stream page 2 = %+v", r2)
	}
	_, err = c.Browse(ctx, BrowseRequest{Key: "dbxtest:missing"})
	wantCode(t, err, CodeNotFound)
	_, err = c.Browse(ctx, BrowseRequest{Name: "users"})
	wantCode(t, err, CodeNotFound)

	// Read-only mode trusts COMMAND INFO.
	if r := q(t, c, "GET dbxtest:s:03", false); r.Rows[0][0] != "v3" {
		t.Fatalf("get = %+v", r)
	}
	if r := q(t, c, "HGETALL dbxtest:h", false); len(r.Rows) != 2 {
		t.Fatalf("hgetall = %+v", r)
	}
	q(t, c, "CONFIG GET maxmemory", false)
	q(t, c, "OBJECT ENCODING dbxtest:h", false)
	_, err = c.Query(ctx, "SET dbxtest:s:03 changed", false)
	wantCode(t, err, CodeReadOnly)
	_, err = c.Query(ctx, "EVAL \"return redis.call('set','dbxtest:s:03','x')\" 0", false)
	wantCode(t, err, CodeReadOnly)
	_, err = c.Query(ctx, "SUBSCRIBE news", true)
	wantCode(t, err, CodeUnsupported)
	_, err = c.Query(ctx, "NOSUCHCOMMAND", true)
	wantCode(t, err, CodeSyntax)
	if r := q(t, c, "DEL dbxtest:s:03", true); r.Rows[0][0] != int64(1) {
		t.Fatalf("del = %+v", r)
	}

	// A blocking command past the statement timeout.
	fast := testOpts
	fast.StatementTimeout = 500 * time.Millisecond
	fc := openT(t, Redis, u, fast)
	start := time.Now()
	_, err = fc.Query(ctx, "BLPOP dbxtest:never 5", true)
	wantCode(t, err, CodeTimeout)
	if time.Since(start) > 3*time.Second {
		t.Fatalf("timeout took %s", time.Since(start))
	}

	var all []string
	for i := 1; i <= 25; i++ {
		all = append(all, fmt.Sprintf("dbxtest:s:%02d", i))
	}
	q(t, c, "DEL dbxtest:h dbxtest:l dbxtest:set dbxtest:z dbxtest:x "+strings.Join(all, " "), true)
}

func TestMongoIntegration(t *testing.T) {
	u := envURL(t, "KILD_DBX_MONGO_URL")
	checkConnectErrors(t, Mongo, u)
	c := openT(t, Mongo, u, testOpts)
	ctx := context.Background()

	_, _ = c.Query(ctx, `{"drop":"items"}`, true)
	var docs []string
	for i := 25; i >= 1; i-- {
		docs = append(docs, fmt.Sprintf(`{"_id": %d, "name": "item%d", "n": %d, "when": {"$date": "2026-01-02T03:04:05Z"}}`, i, i, i))
	}
	if r := q(t, c, `{"insert":"items","documents":[`+strings.Join(docs, ",")+`]}`, true); r.Rows[0][0] != int64(25) {
		t.Fatalf("insert = %+v", r)
	}

	checkSize(t, c)
	objs, err := c.Objects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if o := findObject(objs, "app", "items"); o == nil || o.Kind != "collection" || o.Rows != 25 {
		t.Fatalf("items = %+v (%+v)", o, objs)
	}
	for _, o := range objs {
		if mongoSystemDBs[o.Schema] {
			t.Fatalf("system database listed: %+v", o)
		}
	}

	ids := pageAll(t, c, BrowseRequest{Name: "items", Limit: 10})
	if len(ids) != 25 || ids[0] != int64(1) || ids[24] != int64(25) {
		t.Fatalf("paged ids = %v", ids)
	}
	page, err := c.Browse(ctx, BrowseRequest{Schema: "app", Name: "items", Limit: 10, Cursor: "20"})
	if err != nil || len(page.Rows) != 5 || page.Next != "" {
		t.Fatalf("last page = %+v %v", page, err)
	}
	if page.Columns[3].Name != "when" || page.Rows[0][3].(map[string]any)["$date"] != "2026-01-02T03:04:05Z" {
		t.Fatalf("date = %+v", page)
	}
	_, err = c.Browse(ctx, BrowseRequest{Name: "nope"})
	wantCode(t, err, CodeNotFound)

	if r := q(t, c, `{"find":"items","filter":{"n":{"$gt":22}},"sort":{"_id":1}}`, false); len(r.Rows) != 3 || r.Rows[0][0] != int64(23) {
		t.Fatalf("find = %+v", r)
	}
	if r := q(t, c, `{"countDocuments":"items","filter":{"n":{"$lte":10}}}`, false); r.Rows[0][0] != int64(10) {
		t.Fatalf("countDocuments = %+v", r)
	}
	if r := q(t, c, `{"aggregate":"items","pipeline":[{"$group":{"_id":null,"total":{"$sum":"$n"}}}]}`, false); r.Rows[0][1] != int64(325) {
		t.Fatalf("aggregate = %+v", r)
	}
	if r := q(t, c, `{"listCollections":1,"$db":"app"}`, false); len(r.Rows) == 0 {
		t.Fatalf("listCollections = %+v", r)
	}
	if r := q(t, c, `{"find":"items","maxTimeMS":5000}`, false); len(r.Rows) != 25 {
		t.Fatalf("find with maxTimeMS = %+v", r)
	}
	q(t, c, `{"ping":1}`, false)
	q(t, c, `{"dbStats":1}`, false)
	_, err = c.Query(ctx, `{"aggregate":"items","pipeline":[{"$out":"copy"}]}`, false)
	wantCode(t, err, CodeReadOnly)
	_, err = c.Query(ctx, `{"insert":"items","documents":[{"_id":100}]}`, false)
	wantCode(t, err, CodeReadOnly)
	_, err = c.Query(ctx, `{"find": `, false)
	wantCode(t, err, CodeSyntax)
	_, err = c.Query(ctx, `{"fnd":"items"}`, true)
	wantCode(t, err, CodeSyntax)
	if r := q(t, c, `{"update":"items","updates":[{"q":{"_id":1},"u":{"$set":{"name":"changed"}}}]}`, true); r.Rows[0][0] != int64(1) {
		t.Fatalf("update = %+v", r)
	}

	fast := testOpts
	fast.StatementTimeout = 500 * time.Millisecond
	fc := openT(t, Mongo, u, fast)
	start := time.Now()
	_, err = fc.Query(ctx, `{"find":"items","filter":{"$where":"sleep(200) || true"}}`, false)
	wantCode(t, err, CodeTimeout)
	if time.Since(start) > 3*time.Second {
		t.Fatalf("timeout took %s", time.Since(start))
	}

	q(t, c, `{"drop":"items"}`, true)
}

// checkSize: every engine reports a positive size for a database with data in it.
func checkSize(t *testing.T, c Client) {
	t.Helper()
	n, err := c.(Sizer).Size(context.Background())
	if err != nil || n <= 0 {
		t.Fatalf("Size = %d, %v", n, err)
	}
}

// checkReadOnly turns read-only on, sees a new session's write refused, and turns it off again.
func checkReadOnly(t *testing.T, c Client, e Engine, u, write, undo string) {
	t.Helper()
	ro := c.(ReadOnly)
	ctx := context.Background()
	if err := ro.SetReadOnly(ctx, true); err != nil {
		t.Fatalf("SetReadOnly(true): %v", err)
	}
	t.Cleanup(func() { _ = ro.SetReadOnly(ctx, false) })
	fresh := openT(t, e, u, testOpts)
	if _, err := fresh.Query(ctx, write, true); err == nil {
		t.Fatalf("write in a read-only database succeeded")
	}
	// Kild switches it back from a session opened while read-only.
	if err := fresh.(ReadOnly).SetReadOnly(ctx, false); err != nil {
		t.Fatalf("SetReadOnly(false) from a read-only session: %v", err)
	}
	after := openT(t, e, u, testOpts)
	q(t, after, write, true)
	q(t, after, undo, true)
}
