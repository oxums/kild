package sqlapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/lu2000luk/kild/core/dbx"
)

var postgres = engine{ensure: pgEnsure, connect: pgConnect, revoke: pgRevoke}

// slack is what a message may have above the bytes the answer may still take:
// errors, and the names of the columns.
const slack = 1 << 20

func pgConfig(t target, user, password string) (*pgx.ConnConfig, error) {
	// Another container can get the address of a database that just went. It may not ask for the password in clear.
	u := url.URL{Scheme: "postgresql", Host: net.JoinHostPort(t.Host, strconv.Itoa(t.Port)), RawQuery: "sslmode=prefer&require_auth=!password"}
	cfg, err := pgx.ParseConfig(u.String())
	if err != nil {
		return nil, err
	}
	cfg.User, cfg.Password, cfg.Database = user, password, t.Name // not in the URL, which errors quote
	cfg.DefaultQueryExecMode = pgx.QueryExecModeExec
	cfg.RuntimeParams = map[string]string{"application_name": "kild-functions", "client_encoding": "UTF8"}
	cfg.BuildFrontend = func(r io.Reader, w io.Writer) *pgproto3.Frontend {
		f := pgproto3.NewFrontend(r, w)
		f.SetMaxBodyLen(slack) // what only calls itself Postgres may announce a message of 1 GB, and pgx makes room first
		return f
	}
	return cfg, nil
}

// pgAdmin runs f as the administrator, who makes roles and ends sessions and
// never sees a statement of a function.
func pgAdmin(ctx context.Context, t target, f func(*pgx.Conn) error) error {
	cfg, err := pgConfig(t, t.User, t.Password)
	if err != nil {
		return err
	}
	// Where every role may create objects in public, one could have put a function
	// or an operator there that ours would call as a superuser (CVE-2018-1058).
	cfg.RuntimeParams["search_path"] = "pg_catalog"
	cfg.RuntimeParams["default_transaction_read_only"] = "off" // db.quota.read_only turns it on for the database, and a role is no data
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close(context.WithoutCancel(ctx)) }()
	return f(c)
}

func pgName(n ...string) string { return pgx.Identifier(n).Sanitize() }

// The tables of the wanted schemas that the role cannot use yet. Foreign tables
// are left out: with a user mapping for PUBLIC they lead to another server. So
// are an extension's own objects, whose rights its script has set. For the
// first reason there is no ALTER DEFAULT PRIVILEGES either: its TABLES include
// foreign ones. New tables are found when a statement is refused (pool.run).
// A view reads with the rights of its owner, mostly the superuser here, so one
// left behind would show a table that was moved to another schema to keep it
// from functions. Only those that use the caller's rights are granted.
const pgMissing = `
SELECT n.nspname, c.relname, c.relkind::text
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = ANY($1) AND (c.relkind IN ('r', 'p', 'S')
    OR c.relkind = 'v' AND EXISTS (SELECT 1 FROM pg_options_to_table(c.reloptions) o WHERE o.option_name = 'security_invoker' AND o.option_value::bool))
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')
  AND NOT CASE c.relkind
    WHEN 'S' THEN has_sequence_privilege($2::name, c.oid, 'USAGE') AND has_sequence_privilege($2::name, c.oid, 'SELECT')
    ELSE has_table_privilege($2::name, c.oid, 'SELECT') AND has_table_privilege($2::name, c.oid, 'INSERT')
     AND has_table_privilege($2::name, c.oid, 'UPDATE') AND has_table_privilege($2::name, c.oid, 'DELETE') END`

// pgEnsure makes the role what it has to be, whatever happened to it.
func pgEnsure(ctx context.Context, t target) (note string, err error) {
	verifier, err := dbx.ScramVerifier(t.password) // not the password, which log_statement would write down
	if err != nil {
		return "", err
	}
	role := pgName(t.role)
	err = pgAdmin(ctx, t, func(c *pgx.Conn) error {
		var there bool
		if err := c.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, t.role).Scan(&there); err != nil {
			return err
		}
		if !there {
			if _, err := c.Exec(ctx, "CREATE ROLE "+role); err != nil && !pgIs(err, "42710") {
				return err
			}
		}
		tx, err := c.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		for _, q := range []string{
			fmt.Sprintf("ALTER ROLE %s WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS NOINHERIT CONNECTION LIMIT %d PASSWORD '%s' VALID UNTIL 'infinity'",
				role, t.serverLimit(), verifier),
			"ALTER ROLE " + role + " RESET ALL",
			"ALTER ROLE " + role + " IN DATABASE " + pgName(t.Name) + " RESET ALL",
		} {
			if _, err := tx.Exec(ctx, q); err != nil {
				return err
			}
		}
		if err := pgLeaveRoles(ctx, tx, t); err != nil {
			return err
		}
		note, err = pgGrant(ctx, tx, t)
		if err != nil {
			return err
		}
		return tx.Commit(ctx)
	})
	return note, err
}

// pgLeaveRoles takes the role out of every other one, since a statement can
// become what its role is a member of: SELECT set_config('role', ...). That is
// how CloudNativePG's metrics user became a superuser (GHSA-423p-g724-fr39).
func pgLeaveRoles(ctx context.Context, tx pgx.Tx, t target) error {
	const q = `SELECT g.rolname, coalesce(b.rolname, '') FROM pg_auth_members m JOIN pg_roles g ON g.oid = m.roleid
		JOIN pg_roles r ON r.oid = m.member LEFT JOIN pg_roles b ON b.oid = m.grantor WHERE r.rolname = $1`
	type membership struct{ Of, By string }
	in := func() ([]membership, error) {
		rows, err := tx.Query(ctx, q, t.role)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, pgx.RowToStructByPos[membership])
	}
	all, err := in()
	if err != nil || len(all) == 0 {
		return err
	}
	for _, m := range all {
		revoke := "REVOKE " + pgName(m.Of) + " FROM " + pgName(t.role)
		if m.By != "" {
			revoke += " GRANTED BY " + pgName(m.By) // from 16 on, one who did not grant it revokes nothing, with a warning only
		}
		if _, err := tx.Exec(ctx, revoke); err != nil {
			return err
		}
	}
	if all, err = in(); err == nil && len(all) > 0 {
		err = fmt.Errorf("%s is a member of %s, which could not be taken back: run REVOKE %s FROM %s as a superuser", t.role, all[0].Of, pgName(all[0].Of), pgName(t.role))
	}
	return err
}

// pgGrant gives the role its rights on the wanted schemas, and takes back what
// an earlier value of dataapi.sql.schemas gave it on others.
func pgGrant(ctx context.Context, tx pgx.Tx, t target) (note string, err error) {
	role, want := pgName(t.role), schemaList(t.schemas)
	rows, err := tx.Query(ctx, `SELECT DISTINCT n.nspname FROM pg_namespace n, aclexplode(n.nspacl) a JOIN pg_roles r ON r.oid = a.grantee
		WHERE r.rolname = $1 AND n.nspname <> ALL($2)`, t.role, want)
	if err != nil {
		return "", err
	}
	old, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", err
	}
	var do []string
	for _, n := range old {
		n = pgName(n)
		do = append(do, "REVOKE ALL ON ALL TABLES IN SCHEMA "+n+" FROM "+role, "REVOKE ALL ON ALL SEQUENCES IN SCHEMA "+n+" FROM "+role, "REVOKE ALL ON SCHEMA "+n+" FROM "+role)
	}
	rows, err = tx.Query(ctx, `SELECT nspname, has_schema_privilege($2::name, oid, 'CREATE') FROM pg_namespace WHERE nspname = ANY($1)`, want, t.role)
	if err != nil {
		return "", err
	}
	var (
		schema string
		create bool
		open   []string
	)
	if _, err = pgx.ForEachRow(rows, []any{&schema, &create}, func() error {
		do = append(do, "GRANT USAGE ON SCHEMA "+pgName(schema)+" TO "+role)
		if create {
			open = append(open, pgName(schema))
		}
		return nil
	}); err != nil {
		return "", err
	}
	var enter bool // taken from PUBLIC where a database was hardened
	if err := tx.QueryRow(ctx, `SELECT has_database_privilege($1::name, current_database(), 'CONNECT')`, t.role).Scan(&enter); err != nil {
		return "", err
	}
	if !enter {
		do = append(do, "GRANT CONNECT ON DATABASE "+pgName(t.Name)+" TO "+role)
	}
	if len(open) > 0 {
		note = "every role of this database may create objects in " + strings.Join(open, ", ") +
			" (the default before Postgres 15), so a function's role may too. Kild does not change that. To stop it, run as the owner: REVOKE CREATE ON SCHEMA " + strings.Join(open, ", ") + " FROM PUBLIC"
	}
	rows, err = tx.Query(ctx, pgMissing, want, t.role)
	if err != nil {
		return "", err
	}
	var name, kind string
	of := map[string][]string{}
	if _, err = pgx.ForEachRow(rows, []any{&schema, &name, &kind}, func() error {
		if kind != "S" {
			kind = "r"
		}
		of[kind] = append(of[kind], pgName(schema, name))
		return nil
	}); err != nil {
		return "", err
	}
	for kind, grant := range map[string]string{"r": "GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE ", "S": "GRANT USAGE, SELECT ON SEQUENCE "} {
		if len(of[kind]) > 0 {
			do = append(do, grant+strings.Join(of[kind], ", ")+" TO "+role)
		}
	}
	for _, q := range do {
		if _, err := tx.Exec(ctx, q); err != nil {
			return "", err
		}
	}
	return note, nil
}

// pgRevoke drops the role. What it owns is not handed to the administrator, as
// REASSIGN OWNED would: a SECURITY DEFINER function it managed to make would
// then run as a superuser. Large objects cannot run, and any role may make
// them, so those are handed over; anything else keeps the role, locked out.
func pgRevoke(ctx context.Context, t target) error {
	role := pgName(t.role)
	return pgAdmin(ctx, t, func(c *pgx.Conn) error {
		if _, err := c.Exec(ctx, "ALTER ROLE "+role+" NOLOGIN"); err != nil {
			if pgIs(err, "42704") {
				return nil // it is gone
			}
			return err
		}
		if _, err := c.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1`, t.role); err != nil {
			return err
		}
		rows, err := c.Query(ctx, `SELECT 'ALTER LARGE OBJECT ' || l.oid || ' OWNER TO CURRENT_USER' FROM pg_largeobject_metadata l JOIN pg_roles r ON r.oid = l.lomowner WHERE r.rolname = $1`, t.role)
		if err != nil {
			return err
		}
		hand, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, q := range hand {
			if _, err := c.Exec(ctx, q); err != nil {
				return err
			}
		}
		var owns int
		if err := c.QueryRow(ctx, `SELECT count(*) FROM pg_shdepend d JOIN pg_roles r ON r.oid = d.refobjid
			WHERE d.refclassid = 'pg_authid'::regclass AND d.deptype = 'o' AND r.rolname = $1`, t.role).Scan(&owns); err != nil {
			return err
		}
		if owns > 0 {
			return fmt.Errorf("the role %s owns %d objects in the database, so it was locked out and not dropped: look at what they are (\\d and \\df in psql), keep one with ALTER ... OWNER TO, then run DROP OWNED BY %s; DROP ROLE %s", t.role, owns, role, role)
		}
		for _, q := range []string{"DROP OWNED BY " + role, "DROP ROLE " + role} { // the first takes its rights away
			if _, err := c.Exec(ctx, q); err != nil && !pgIs(err, "42704") {
				return err
			}
		}
		return nil
	})
}

func pgIs(err error, code string) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == code
}

type pgSession struct {
	c    *pgconn.PgConn
	t    target
	dead bool // it must not serve another request
}

func pgConnect(ctx context.Context, t target) (session, error) {
	cfg, err := pgConfig(t, t.role, t.password)
	if err != nil {
		return nil, err
	}
	var path []string
	for _, n := range schemaList(t.schemas) {
		path = append(path, pgName(n))
	}
	limit := strconv.FormatInt(t.timeout.Milliseconds(), 10)
	// What DISCARD ALL goes back to. The formats are the ones answer.postgres
	// reads. The two time limits are for the day Kild itself is gone: a statement
	// can change them, so Kild's clock is the one that counts.
	for k, v := range map[string]string{"search_path": strings.Join(path, ", "), "DateStyle": "ISO", "IntervalStyle": "postgres", "bytea_output": "hex",
		"extra_float_digits": "3", "statement_timeout": limit, "idle_in_transaction_session_timeout": limit} {
		cfg.RuntimeParams[k] = v
	}
	// By default pgconn closes the socket when a context ends, and the statement works on.
	cfg.BuildContextWatcherHandler = func(c *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.CancelRequestContextWatcherHandler{Conn: c, DeadlineDelay: t.grace}
	}
	c, err := pgconn.ConnectConfig(ctx, &cfg.Config)
	if err != nil {
		return nil, err
	}
	return &pgSession{c: c, t: t}, nil
}

func (p *pgSession) exec(ctx context.Context, q string) error {
	return p.note(ctx, p.c.Exec(ctx, q).Close())
}

// note remembers an error after which the connection is not to be trusted.
func (p *pgSession) note(ctx context.Context, err error) error {
	var pe *pgconn.PgError
	if err != nil && (ctx.Err() != nil || !errors.As(err, &pe) || pe.Severity != "ERROR") {
		p.dead = true
	}
	return err
}

func (p *pgSession) begin(ctx context.Context, readOnly bool) error {
	if readOnly {
		return p.exec(ctx, "BEGIN READ ONLY")
	}
	return p.exec(ctx, "BEGIN")
}

func (p *pgSession) commit(ctx context.Context) error { return p.exec(ctx, "COMMIT") }

func (p *pgSession) run(ctx context.Context, st statement, a *answer) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	p.c.Frontend().SetMaxBodyLen(a.left() + slack) // a larger value never enters memory
	values, formats := make([][]byte, len(st.Params)), make([]int16, len(st.Params))
	for i, v := range st.Params {
		values[i], formats[i] = v.postgres()
	}
	r := p.c.ExecParams(ctx, st.Query, values, nil, formats, nil)
	var (
		mine error // what stopped us, and not the database
		cols []column
		oids []uint32
	)
	if f := r.FieldDescriptions(); f != nil {
		for _, d := range f {
			cols, oids = append(cols, column{d.Name, postgresType(d.DataTypeOID)}), append(oids, d.DataTypeOID)
		}
		mine = a.columns(cols)
	}
	for mine == nil && r.NextRow() {
		row, size := r.Values(), 0
		for _, v := range row {
			size += len(v)
		}
		mine = a.row(size, len(row), func(i int) { a.postgres(oids[i], row[i]) })
	}
	if mine != nil {
		stop() // ends the statement in the database, so that Close has little left to read
	}
	tag, err := r.Close()
	if mine != nil {
		p.dead = true
		return mine
	}
	var big *pgproto3.ExceededMaxBodyLenErr
	if errors.As(err, &big) {
		p.dead = true
		return a.tooLarge()
	}
	if err != nil {
		return p.note(ctx, err)
	}
	if p.c.TxStatus() != 'T' { // no statement that is let through can do this
		p.dead = true
		return &problem{Status: http.StatusConflict, Code: "sql_transaction_ended", Title: "The statement ended the transaction",
			Detail: "Kild runs every request in one transaction, and after this statement it was over, so what ran before it may have been kept. Nothing after it was run. Leave transaction control out of functions called here."}
	}
	command, _, _ := strings.Cut(tag.String(), " ")
	return a.done(command, tag.RowsAffected())
}

func (p *pgSession) rest() bool {
	if !p.dead && !p.c.IsClosed() {
		ctx, cancel := context.WithTimeout(context.Background(), p.t.grace)
		defer cancel()
		if (p.c.TxStatus() == 'I' || p.exec(ctx, "ROLLBACK") == nil) && p.exec(ctx, "DISCARD ALL") == nil && p.c.TxStatus() == 'I' {
			return true
		}
	}
	p.close()
	return false
}

// close ends the session. When pgconn has given the connection up already,
// nobody has said that the statement stopped, so the administrator ends it.
func (p *pgSession) close() {
	ctx, cancel := context.WithTimeout(context.Background(), p.t.grace)
	defer cancel()
	if !p.c.IsClosed() {
		_ = p.c.Close(ctx)
		return
	}
	_ = pgAdmin(ctx, p.t, func(c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid = $1 AND usename = $2`, int32(p.c.PID()), p.t.role)
		return err
	})
}
