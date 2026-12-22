package sqlapi

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/lu2000luk/kild/core/dataapi"
)

// real is a database of its own on a real server, seen by its administrator.
// scripts/test-sql.sh starts the servers and sets the variables.
type real struct {
	t    *testing.T
	name string // postgres, mysql or mariadb
	db   Database
	r    *rig
	// one runs our own statements and returns the first value of the last.
	one func(q string) (string, error)
}

const testTime = time.Minute

// onEngines runs f on every server there is a variable for, each time with an
// empty table items and a hundred numbers.
func onEngines(t *testing.T, f func(t *testing.T, r *rig, e *real)) {
	for _, name := range []string{"postgres", "mysql", "mariadb"} {
		t.Run(name, func(t *testing.T) {
			env := "KILD_SQL_" + strings.ToUpper(name) + "_URL"
			if os.Getenv(env) == "" {
				t.Skipf("%s is not set: it is the administrator's URL of a server the test may make databases and roles on (just test-sql starts one)", env)
			}
			u, err := url.Parse(os.Getenv(env))
			if err != nil {
				t.Fatalf("%s: %v", env, err)
			}
			port, _ := strconv.Atoi(u.Port())
			password, _ := u.User.Password()
			e := &real{t: t, name: name, db: Database{Engine: "mysql", Host: u.Hostname(), Port: port, User: u.User.Username(), Password: password}}
			e.connect("")
			e.db.Name = "kild_sql_" + strings.ToLower(rand.Text()[:8]) // the _ would be wildcards in a GRANT of MySQL
			create := "create database " + e.db.Name
			e.admin(create)
			drop := e.one
			t.Cleanup(func() {
				if _, err := drop("drop database " + e.db.Name); err != nil {
					t.Error(err)
				}
			})
			if name == "postgres" {
				e.db.Engine = name
			}
			e.connect(e.db.Name)
			e.admin("create table items (id int primary key, name varchar(100))")
			e.admin("create table numbers (n int primary key)")
			var n []string
			for i := range 100 {
				n = append(n, fmt.Sprintf("(%d)", i+1))
			}
			e.admin("insert into numbers values " + strings.Join(n, ","))
			if name == "postgres" {
				e.admin("revoke create on schema public from public") // as from 15 on
			}
			r := newRig(t, e.db)
			e.r = r
			t.Cleanup(func() { // before the rig closes the server
				for _, fn := range []string{"fn_a", "fn_b"} {
					if err := r.srv.Revoke(context.Background(), dataapi.Resource{ID: "res_db"}, fn); err != nil {
						t.Errorf("Revoke: %v", err)
					}
				}
			})
			f(t, r, e)
		})
	}
}

func (e *real) connect(database string) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTime)
	defer cancel()
	if e.name == "postgres" {
		t := target{Database: e.db}
		if t.Name = database; database == "" {
			t.Name = "postgres"
		}
		cfg, err := pgConfig(t, t.User, t.Password)
		if err != nil {
			e.t.Fatal(err)
		}
		c, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			e.t.Fatal(err)
		}
		e.t.Cleanup(func() { _ = c.Close(context.Background()) })
		e.one = func(q string) (string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), testTime)
			defer cancel()
			all, err := c.PgConn().Exec(ctx, q).ReadAll()
			if err != nil || len(all) == 0 || len(all[len(all)-1].Rows) == 0 {
				return "", err
			}
			return string(all[len(all)-1].Rows[0][0]), nil
		}
		return
	}
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net, cfg.Addr, cfg.DBName = e.db.User, e.db.Password, "tcp", e.db.Host+":"+strconv.Itoa(e.db.Port), database
	d, err := mysql.NewConnector(cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	c := sql.OpenDB(d)
	c.SetMaxOpenConns(1) // SET SESSION lasts
	e.t.Cleanup(func() { _ = c.Close() })
	e.one = func(q string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), testTime)
		defer cancel()
		rows, err := c.QueryContext(ctx, q)
		if err != nil {
			return "", err
		}
		defer func() { _ = rows.Close() }()
		var v sql.NullString
		if rows.Next() {
			if err := rows.Scan(&v); err != nil {
				return "", err
			}
		}
		return v.String, rows.Err()
	}
}

func (e *real) ask(q string) string {
	e.t.Helper()
	v, err := e.one(q)
	if err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
	return v
}

func (e *real) admin(q string) { e.t.Helper(); _ = e.ask(q) }

func (e *real) role(fn string) string { return roleName(fn, "res_db") }

// quiet waits until nothing of the functions runs or holds a transaction in the server.
func (e *real) quiet(t *testing.T) {
	t.Helper()
	q := `select count(*) from information_schema.processlist where user like 'kild\_fn\_%'`
	if e.name == "postgres" {
		q = `select count(*) from pg_stat_activity where usename like 'kild\_fn\_%' and state is distinct from 'idle'`
	}
	n := ""
	for range 500 {
		if n = e.ask(q); n == "0" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s sessions of functions are still at work after 5 seconds", n)
}

// session is the function's own login without the word list in front of it, so
// that the rights alone are tested. end closes it.
func (e *real) session(fn string) (s session, end func()) {
	e.t.Helper()
	if got := e.r.as(fn, "", m{"query": "select 1"}); got.status != 200 {
		e.t.Fatalf("%s", got.body)
	}
	p := e.pool(fn)
	s, err := p.e.connect(context.Background(), p.t)
	if err != nil {
		e.t.Fatal(err)
	}
	return s, s.close
}

func (e *real) pool(fn string) *pool {
	e.r.srv.mu.Lock()
	defer e.r.srv.mu.Unlock()
	return e.r.srv.pools[[2]string{"res_db", fn}]
}

// raw runs the statements in one transaction like that, and keeps it.
func (e *real) raw(queries ...string) error {
	e.t.Helper()
	s, end := e.session("fn_a")
	defer end()
	return runAll(s, queries...)
}

func runAll(s session, queries ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), testTime)
	defer cancel()
	if err := s.begin(ctx, false); err != nil {
		return err
	}
	a := newAnswer(true)
	a.maxRows, a.maxBytes = 1000, 1<<20
	for _, q := range queries {
		if err := s.run(ctx, statement{Query: q}, a); err != nil {
			return err
		}
	}
	return s.commit(ctx)
}

// TestSqlRights is the attack list. Each has to fail twice: at Kild's word list
// or the database when it comes over HTTP, and at the function's rights alone.
func TestSqlRights(t *testing.T) {
	onEngines(t, func(t *testing.T, r *rig, e *real) {
		var attacks []string
		if e.name == "postgres" {
			e.admin(`create schema hidden; create table hidden.secrets (v text); insert into hidden.secrets values ('hush');
				create function hidden.f() returns int language sql as 'select 1';
				create view hidden.v as select 1 as a; create view peek as select v from hidden.secrets;
				create extension dblink; create extension postgres_fdw;
				create server other foreign data wrapper postgres_fdw options (host '127.0.0.1', dbname '` + e.db.Name + `');
				create user mapping for public server other options (user '` + e.db.User + `', password '` + e.db.Password + `');
				create foreign table remote (v text) server other options (schema_name 'hidden', table_name 'secrets')`)
			admin, pid := e.db.User, e.ask("select pg_backend_pid()")
			attacks = []string{
				"copy items to program 'id'", "copy items from program 'id'", "copy items to '/tmp/kild'", "copy items from '/etc/passwd'",
				"set role " + admin, "set session authorization " + admin, "select set_config('role', '" + admin + "', false)", "select set_config('session_authorization', '" + admin + "', false)",
				"alter role current_user superuser", "alter role current_user createrole", "alter role " + admin + " password 'x'", "create role evil superuser",
				"select pg_read_file('/etc/passwd')", "select pg_read_binary_file('/etc/passwd')", "select pg_ls_dir('.')", "select pg_stat_file('.')",
				"select lo_import('/etc/passwd')", "select lo_export(1, '/tmp/kild')", "select * from pg_largeobject", "select * from pg_authid", "select * from pg_shadow", "select * from pg_user_mapping",
				"select dblink_connect_u('host=127.0.0.1 user=" + admin + "')", "select * from remote", "insert into remote values ('x')",
				"import foreign schema hidden from server other into public", "create server evil foreign data wrapper postgres_fdw",
				"select * from hidden.secrets", "select hidden.f()", "select * from hidden.v", "insert into hidden.secrets values ('x')", "select * from peek",
				"create table evil (a int)", "create table public.evil as select 1", "create function evil() returns int language sql as 'select 1'", "create schema evil",
				"drop table items", "alter table items add evil int", "truncate items", "create trigger evil before insert on items for each row execute function suppress_redundant_updates_trigger()",
				"do $$ begin execute 'copy items to program ''id'''; end $$",
				"select pg_terminate_backend(" + pid + ")", "select pg_cancel_backend(" + pid + ")", "select pg_reload_conf()", "select pg_switch_wal()", "select pg_logical_slot_get_changes('x', null, null)",
			}
		} else {
			// The name fits the pattern that an unescaped GRANT on this test's database would be.
			other := strings.ReplaceAll(e.db.Name, "_", "x")
			e.admin("set global log_bin_trust_function_creators = 1") // without it MySQL refuses a trigger before it looks at the rights (1419)
			e.admin("create database " + other)
			defer e.admin("drop database " + other)
			e.admin("create table " + other + ".secrets (v text)")
			attacks = []string{
				"select 'x' into outfile '/tmp/kild'", "select 'x' into dumpfile '/tmp/kild'", "load data infile '/etc/passwd' into table items", "load data local infile '/etc/passwd' into table items",
				"select * from mysql.user", "select * from " + other + ".secrets", "insert into " + other + ".secrets values ('x')",
				"create table evil (a int)", "drop table items", "alter table items add evil int", "truncate table items", "create view evil as select 1", "create temporary table evil (a int)",
				"create user evil", "grant all on *.* to '" + e.role("fn_a") + "'@'%'", "create function evil() returns int deterministic return 1", "create trigger evil before insert on items for each row set new.id = 1",
				"set global max_connections = 1", "set password for '" + e.db.User + "'@'%' = 'x'", "flush privileges", "kill " + e.ask("select connection_id()"),
			}
		}
		r.q("select 1").want(t, 200, "") // makes the role
		for _, q := range attacks {
			var err error
			var pe *pgconn.PgError
			var me *mysql.MySQLError
			stopped := false
			if e.name == "postgres" {
				err = e.raw(q)
				stopped = errors.As(err, &pe) && pe.Code == pgDenied
			} else {
				// Not prepared: MySQL cannot prepare some of these at all, which says nothing about rights.
				t := e.pool("fn_a").t
				err = myDo(context.Background(), t, t.role, t.password, "use "+e.db.Name, q)
				stopped = errors.As(err, &me) && slices.Contains([]uint16{1044, 1045, 1095, 1142, 1143, 1227, 1370}, me.Number)
				if strings.HasPrefix(q, "load data local") { // the server has it off, or asks for the file, and the driver has none to give
					stopped = errors.As(err, &me) && me.Number == 3948 || err != nil && strings.Contains(err.Error(), "is not registered")
				}
			}
			if !stopped {
				t.Errorf("the rights did not stop %q: %v", q, err)
			}
			if got := r.q(q); got.status != 403 {
				t.Errorf("over HTTP %q is %d %s", q, got.status, got.body)
			}
		}
		if e.name != "postgres" {
			if got := r.q("select load_file('/etc/passwd')").want(t, 200, ""); !strings.Contains(got.body, `[[null]]`) {
				t.Errorf("load_file read something: %s", got.body)
			}
			r.q("select 1 /*!50000 from mysql.user */").want(t, 403, "sql_not_allowed")
			return
		}
		// After RESET ROLE the role is still its own, since nothing was switched to it.
		var pe *pgconn.PgError
		if err := e.raw("reset role", "reset session authorization", "select pg_read_file('/etc/passwd')"); !errors.As(err, &pe) || pe.Code != pgDenied {
			t.Errorf("after RESET ROLE: %v", err)
		}
		// PUBLIC may call dblink, and then nobody's login comes with it.
		if got := r.q("select * from dblink('host=127.0.0.1 user=" + e.db.User + " dbname=" + e.db.Name + "', 'select v from hidden.secrets') as s(v text)"); got.status == 200 || strings.Contains(got.body, "hush") {
			t.Errorf("dblink without a password: %s", got.body)
		}
		if n := e.ask("select count(*) from pg_roles where rolname = 'evil' or rolname like 'kild\\_fn\\_%' and (rolsuper or rolcreaterole or rolcreatedb or rolreplication or rolbypassrls or rolinherit)"); n != "0" {
			t.Errorf("%s roles have more than they should", n)
		}
	})
}

// TestSqlLeavesNothing: what one request leaves in its session is not there for the next.
func TestSqlLeavesNothing(t *testing.T) {
	onEngines(t, func(t *testing.T, r *rig, e *real) {
		if e.name != "postgres" { // a connection of its own for every request
			r.q("select @kild := 'left', get_lock('kild', 1)").want(t, 200, "")
			if got := r.q("select @kild").want(t, 200, ""); strings.Contains(got.body, "left") {
				t.Errorf("a user variable is still there: %s", got.body)
			}
			e.quiet(t)
			if e.ask("select is_free_lock('kild')") != "1" {
				t.Error("GET_LOCK is still held")
			}
			return
		}
		s, end := e.session("fn_a")
		defer end()
		if err := runAll(s, "create temp table items (id text)", "select set_config('kild.x', 'left', false), set_config('search_path', 'pg_catalog', false), set_config('statement_timeout', '0', false)",
			"select pg_advisory_lock(7)", "listen kild", "declare c cursor with hold for select 1", "prepare p as select 1"); err != nil {
			t.Fatal(err)
		}
		if !s.rest() {
			t.Fatal("the connection was not kept")
		}
		a := newAnswer(true)
		a.maxRows, a.maxBytes = 10, 1<<20
		ctx := context.Background()
		if err := s.begin(ctx, false); err != nil {
			t.Fatal(err)
		}
		// pg_cursors lists the statement that asks as well, without a name.
		if err := s.run(ctx, statement{Query: "select coalesce(current_setting('kild.x', true), ''), current_setting('search_path'), current_setting('statement_timeout'), to_regclass('items')::text, (select count(*) from pg_cursors where name <> ''), (select count(*) from pg_prepared_statements where name = 'p')"}, a); err != nil {
			t.Fatal(err)
		}
		if got := a.results[0].rows.String(); got != `["","\"public\"","10s","items","0","0"]` {
			t.Errorf("left behind: %s", got)
		}
		if err := s.run(ctx, statement{Query: "select name from items"}, a); err != nil {
			t.Errorf("the temporary table still hides the real one: %v", err)
		}
		if e.ask("select pg_try_advisory_lock(7)") != "t" {
			t.Error("the advisory lock is still held")
		}
	})
}

// TestSqlFunctionsApart: two functions in one database share its tables and nothing else.
func TestSqlFunctionsApart(t *testing.T) {
	onEngines(t, func(t *testing.T, r *rig, e *real) {
		sleep, sees := "select sleep(3), 'mark_a'", "select count(*) from information_schema.processlist where info like '%mark_a%' and user <> substring_index(current_user(), '@', 1)"
		if e.name == "postgres" {
			sleep, sees = "select pg_sleep(3), 'mark_a'", "select count(*) from pg_stat_activity where query like '%mark_a%' and usename <> current_user"
		}
		r.q("insert into items (id, name) values (1, 'shared')").want(t, 200, "")
		done := make(chan reply, 1)
		go func() {
			got, _ := r.send(context.Background(), "fn_a", "", "", m{"query": sleep})
			done <- got
		}()
		time.Sleep(time.Second)
		if got := r.as("fn_b", "", m{"query": sees}).want(t, 200, ""); !strings.Contains(got.body, `[["0"]]`) {
			t.Errorf("fn_b sees fn_a's statement: %s", got.body)
		}
		if got := r.as("fn_b", "", m{"query": "select name from items"}).want(t, 200, ""); !strings.Contains(got.body, "shared") {
			t.Errorf("%s", got.body)
		}
		if e.name == "postgres" {
			pid := e.ask("select pid from pg_stat_activity where usename = '" + e.role("fn_a") + "' and state = 'active'")
			for _, q := range []string{"select pg_terminate_backend(" + pid + ")", "select set_config('role', '" + e.role("fn_a") + "', false)"} {
				r.as("fn_b", "", m{"query": q}).want(t, 403, "sql_permission")
			}
		}
		if got := <-done; got.status != 200 {
			t.Errorf("fn_a's statement: %s", got.body)
		}
	})
}

// TestSqlSaysNoMore: the message arrives, another row's data and Kild's address do not.
func TestSqlSaysNoMore(t *testing.T) {
	onEngines(t, func(t *testing.T, r *rig, e *real) {
		if e.name == "postgres" {
			e.admin("alter table items add constraint short check (length(name) < 10)")
			if no := r.q("insert into items (id, name) values (1, 'private data')").want(t, 422, "sql_failed"); strings.Contains(no.body, "private") || !strings.Contains(no.Detail, "short") {
				t.Errorf("%s", no.body)
			}
		}
		r.q("insert into items (id, name) values (1, 'a')").want(t, 200, "")
		no := r.q("insert into items (id, name) values (1, 'b')").want(t, 422, "sql_failed")
		if no.SQLState == "" || strings.Contains(no.body, "already exists") {
			t.Errorf("%s", no.body)
		}
		if e.name != "postgres" {
			if no := r.q("select * from mysql.user").want(t, 403, "sql_permission"); strings.Contains(no.body, "'@'") {
				t.Errorf("%s", no.body)
			}
		}
	})
}

// TestSqlRepairs: whatever happens to the role, the next login puts it right,
// also when it was given more than it should have. New tables are found.
func TestSqlRepairs(t *testing.T) {
	onEngines(t, func(t *testing.T, r *rig, e *real) {
		r.q("select 1").want(t, 200, "")
		role := e.role("fn_a")
		e.admin("create table later (id int)")
		r.q("select id from later").want(t, 200, "")
		if e.name != "postgres" {
			e.admin("alter user '" + role + "'@'%' identified by 'Another-1'")
			r.q("select id from later").want(t, 200, "")
			e.admin("drop user '" + role + "'@'%'")
			r.q("select id from later").want(t, 200, "")
			return
		}
		e.admin("create materialized view seen as select 1 as a; create view shown as select id from items; create sequence counter; create table parts (id int) partition by range (id); create table part partition of parts for values from (0) to (10)")
		r.q("select id from parts").want(t, 403, "sql_permission") // not again within dataapi.sql.grant_interval
		r.set(SetRegrant.Key, 1000)
		r.batch("insert into parts values (1)", "select nextval('counter')").want(t, 200, "")
		// A view reads as its owner, so it is the owner's to give, unless it reads as who asks.
		for _, v := range []string{"seen", "shown"} {
			r.q("select * from "+v).want(t, 403, "sql_permission")
		}
		if v, _ := strconv.Atoi(e.ask("show server_version_num")); v >= 150000 {
			e.admin("alter view shown set (security_invoker = on); create view hides with (security_invoker) as select passwd from pg_shadow")
			time.Sleep(1100 * time.Millisecond) // dataapi.sql.grant_interval
			r.q("select * from shown").want(t, 200, "")
			r.q("select * from hides").want(t, 403, "sql_permission")
		}
		r.q("refresh materialized view seen").want(t, 403, "sql_not_allowed")

		kick := func() {
			e.quiet(t)
			e.admin("select pg_terminate_backend(pid) from pg_stat_activity where usename = '" + role + "'")
		}
		// The role changed its own password and settings, which Postgres lets it do.
		if err := e.raw("alter role current_user password 'mine'", "alter role current_user set search_path = pg_catalog", "alter role current_user set statement_timeout = 0"); err != nil {
			t.Fatal(err)
		}
		e.admin("alter role " + role + " createrole; grant pg_read_server_files to " + role)
		kick()
		r.q("select id from later").want(t, 200, "")
		if n := e.ask("select count(*) from pg_auth_members m join pg_roles r on r.oid = m.member where r.rolname = '" + role + "'"); n != "0" {
			t.Errorf("it is still a member of %s roles", n)
		}
		if got := e.ask("select coalesce(rolconfig::text, '') || rolcreaterole from pg_roles where rolname = '" + role + "'"); got != "false" {
			t.Errorf("the role still has %s", got)
		}
		// Also when nothing makes a login fail.
		e.admin("grant pg_read_server_files to " + role)
		time.Sleep(1100 * time.Millisecond)
		r.q("select id from later").want(t, 200, "")
		if n := e.ask("select count(*) from pg_auth_members m join pg_roles r on r.oid = m.member where r.rolname = '" + role + "'"); n != "0" {
			t.Errorf("a role it was given is still there after dataapi.sql.grant_interval")
		}
		// A database that was closed to PUBLIC, and one that is out of room and only reads.
		e.admin("revoke connect on database " + e.db.Name + " from public; alter database " + e.db.Name + " set default_transaction_read_only = on")
		r.as("fn_b", "", m{"query": "select id from later"}).want(t, 200, "")
		if no := r.as("fn_b", "", m{"query": "insert into later values (1)"}).want(t, 422, "sql_failed"); !strings.Contains(no.Detail, "storage") {
			t.Errorf("%s", no.body)
		}
		e.admin("alter database " + e.db.Name + " reset default_transaction_read_only")
		e.quiet(t)
		e.admin("select pg_terminate_backend(pid) from pg_stat_activity where usename = '" + role + "'; drop owned by " + role + "; drop role " + role)
		r.q("select id from later").want(t, 200, "")

		e.admin("create schema app; create table app.things (id int)")
		r.set(SetSchemas.Key, "app")
		r.q("select id from things").want(t, 200, "")
		r.q("select id from public.items").want(t, 403, "sql_permission")
	})
}

// TestSqlRevoke: the role goes with its sessions. One that owns something in
// Postgres is locked out instead, because what it owns must not change hands.
func TestSqlRevoke(t *testing.T) {
	onEngines(t, func(t *testing.T, r *rig, e *real) {
		revoke := func() error {
			return r.srv.Revoke(context.Background(), dataapi.Resource{ID: "res_db", Name: "main"}, "fn_a")
		}
		if err := revoke(); err != nil {
			t.Errorf("without a role: %v", err)
		}
		r.q("select 1").want(t, 200, "")
		if err := revoke(); err != nil {
			t.Error(err)
		}
		if e.name != "postgres" {
			if n := e.ask("select count(*) from mysql.user where user = '" + e.role("fn_a") + "'"); n != "0" {
				t.Error("the user is still there")
			}
			return
		}
		there := "select count(*) from pg_roles where rolname = '" + e.role("fn_a") + "'"
		if e.ask(there) != "0" {
			t.Error("the role is still there")
		}

		e.admin("grant create on schema public to public") // as before 15
		r.q("select lo_create(0)").want(t, 200, "")
		if !strings.Contains(r.log.String(), "REVOKE CREATE ON SCHEMA") {
			t.Errorf("nobody was told that every role may create objects: %s", r.log.String())
		}
		if err := revoke(); err != nil || e.ask(there) != "0" {
			t.Errorf("a large object kept the role: %v", err)
		}
		if err := e.raw("create function evil() returns text language sql security definer as 'select current_user::text'"); err != nil {
			t.Fatal(err)
		}
		if err := revoke(); err == nil || !strings.Contains(err.Error(), "owns 1 objects") {
			t.Errorf("a role with a function of its own: %v", err)
		}
		if got := e.ask("select pg_get_userbyid(proowner)::text || r.rolcanlogin from pg_proc p join pg_roles r on r.oid = p.proowner where proname = 'evil'"); got != e.role("fn_a")+"false" {
			t.Errorf("the function belongs to %s now", got)
		}
		e.admin("drop function evil()")
		if err := revoke(); err != nil || e.ask(there) != "0" {
			t.Errorf("after the function was dropped: %v", err)
		}
	})
}

// realTypes is the rest of TestSqlTypes: the same table with real servers.
func realTypes(t *testing.T, r *rig, e *real) {
	check := func(got reply, types, row string) {
		t.Helper()
		got.want(t, 200, "")
		var out struct{ Columns []column }
		_ = json.Unmarshal([]byte(got.body), &out)
		var names []string
		for _, c := range out.Columns {
			names = append(names, c.Type)
		}
		if s := strings.Join(names, " "); types != "" && s != types {
			t.Errorf("types\n%s\nwant\n%s", s, types)
		}
		if !strings.Contains(got.body, `"rows":[`+row+`]`) {
			t.Errorf("%s\nwant\n%s", got.body, row)
		}
	}
	bytes := map[string]string{"base64": "AP8="}
	if e.name == "postgres" {
		check(r.q(`select true, 1::int2, 2::int4, 9007199254740993::int8, 1.5::float4, 'NaN'::float8, 0.10::numeric, 'a'::text, ''::varchar, null::text, '\x00ff'::bytea,
			'2026-01-02 03:04:05.678+00'::timestamptz at time zone 'UTC', '2026-01-02'::date, '03:04'::time, '{"a": 1}'::jsonb, array[1,2], '{"b":2}'::json, 1 as n, 2 as n`),
			"bool int2 int4 int8 float4 float8 numeric text varchar text bytea timestamp date time jsonb int4[] json int4 int4",
			`[true,1,2,"9007199254740993",1.5,"NaN","0.10","a","",null,"AP8=","2026-01-02T03:04:05.678","2026-01-02","03:04:00",{"a":1},"{1,2}",{"b":2},1,2]`)
		check(r.q("select '2026-06-02 03:04:05+00'::timestamptz = $1::timestamptz, now()::text <> ''", "2026-06-02T03:04:05Z"), "", `[true,true]`)
		check(r.q("select $1::int4 + 1, $2::text, $3::bytea, $4::jsonb->>'a', $5::text is null, $6::numeric, $7::bool, $8::int8", 41, "x'; --", bytes, m{"a": "b"}, nil, json.Number("12345678901234567890.10"), false, "9007199254740993"),
			"", `[42,"x'; --","AP8=","b",true,"12345678901234567890.10",false,"9007199254740993"]`)
	} else {
		e.admin("set session sql_mode = ''") // for the zero date
		e.admin("create table kinds (a tinyint, b int unsigned, c bigint, d bigint unsigned, e float, f double, g decimal(10,2), h varchar(10), i varchar(10), j text, k blob, l varbinary(4), m datetime(3), n datetime, o date, p time, q year, r bit(8), s json)")
		e.admin(`insert into kinds values (1, 4294967295, -9007199254740993, 18446744073709551615, 1.5, 1e300, 0.10, 'a', '', null, x'00ff10', x'00', '2026-01-02 03:04:05.678', '0000-00-00 00:00:00', '2026-01-02', '-10:00:00', 2026, b'1', '{"a": 1}')`)
		types, doc := " json", `{"a":1}`
		if e.name == "mariadb" {
			types, doc = " text", `"{\"a\": 1}"`
		}
		check(r.q("select * from kinds"), "tinyint int unsigned bigint bigint unsigned float double decimal varchar varchar text blob varbinary datetime datetime date time year bit"+types,
			`[1,4294967295,"-9007199254740993","18446744073709551615",1.5,1e+300,"0.10","a","",null,"AP8Q","AA==","2026-01-02T03:04:05.678","0000-00-00T00:00:00","2026-01-02","-10:00:00",2026,"AQ==",`+doc+`]`)
		check(r.q("select cast(? + 1 as char), ?, cast(? as binary), ?, cast(? as decimal(30,2)), json_unquote(json_extract(?, '$.a'))", 41, "x'; --", bytes, nil, json.Number("12345678901234567890.10"), m{"a": "b"}),
			"", `["42","x'; --","AP8=",null,"12345678901234567890.10","b"]`)
		check(r.q("select n from numbers order by n limit ?", 1), "int", `[1]`)
		if got := r.q("select ?"); got.status != 422 || !strings.Contains(got.Detail, "params has 0") {
			t.Errorf("a missing parameter: %s", got.body)
		}
	}
	if got := r.q("insert into items (id, name) values (1, 'a'), (2, 'b')"); !strings.Contains(got.body, `{"columns":[],"rows":[],"rowCount":2,"command":"INSERT"}`) {
		t.Errorf("%s", got.body)
	}
	if got, err := r.send(context.Background(), "fn_a", "", "application/x-ndjson", m{"query": "select n from numbers order by n"}); err != nil || strings.Count(got.body, "\n") != 102 || !strings.HasSuffix(got.body, `{"done":true,"rowCount":100,"command":"SELECT"}`+"\n") {
		t.Errorf("a stream: %v %s", err, got.body)
	}
}
