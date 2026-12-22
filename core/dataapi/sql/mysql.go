package sqlapi

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/lu2000luk/kild/core/dbx"
)

var mysqlFamily = engine{ensure: myEnsure, connect: myConnect, revoke: myRevoke}

func myAccount(t target) string { return "'" + t.role + "'@'%'" }

// myEnsure makes the user what it has to be. Its rights are on the database, so
// they cover tables made later. FILE, which reads and writes the server's
// files, is a right on everything and never given.
func myEnsure(ctx context.Context, t target) (string, error) {
	who := myAccount(t)
	login := fmt.Sprintf("%s IDENTIFIED BY '%s' WITH MAX_USER_CONNECTIONS %d", who, t.password, t.serverLimit())
	// In the name of a database, _ and % are wildcards here: my_app would be myXapp too.
	name := strings.NewReplacer("`", "``", `\`, `\\`, "_", `\_`, "%", `\%`).Replace(t.Name)
	return "", myAdmin(ctx, t,
		"CREATE USER IF NOT EXISTS "+login,
		"ALTER USER "+login,
		"REVOKE ALL PRIVILEGES, GRANT OPTION FROM "+who,
		"GRANT SELECT, INSERT, UPDATE, DELETE ON `"+name+"`.* TO "+who)
}

func myRevoke(ctx context.Context, t target) error {
	return myAdmin(ctx, t, "DROP USER IF EXISTS "+myAccount(t))
}

// myAdmin runs our own statements as the administrator, who never sees one of a function.
func myAdmin(ctx context.Context, t target, stmts ...string) error {
	return myDo(ctx, t, t.User, t.Password, stmts...)
}

func myDo(ctx context.Context, t target, user, password string, stmts ...string) error {
	c, _, err := myDial(ctx, t, user, password, "")
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	for _, q := range stmts {
		if _, err := c.(driver.ExecerContext).ExecContext(ctx, q, nil); err != nil {
			return err
		}
	}
	return nil
}

// myDial opens a connection with the driver itself: database/sql would hide the
// socket, and has no use for one that serves a single request.
func myDial(ctx context.Context, t target, user, password, database string) (driver.Conn, *socket, error) {
	var sock *socket
	cfg := mysql.NewConfig() // no multiStatements, interpolateParams or allowAllFiles: they stay off
	cfg.User, cfg.Passwd, cfg.DBName = user, password, database
	cfg.Net, cfg.Addr = "tcp", net.JoinHostPort(t.Host, strconv.Itoa(t.Port))
	cfg.Logger = &mysql.NopLogger{}
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := new(net.Dialer).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		sock = &socket{Conn: c, left: slack}
		return sock, nil
	}
	dial, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, nil, err
	}
	c, err := dial.Connect(ctx)
	return c, sock, err
}

// socket reads no more than the answer may still take: the driver takes a whole
// row into memory before it hands it over.
type socket struct {
	net.Conn
	left int
	over bool
}

func (s *socket) Read(b []byte) (int, error) {
	if s.left <= 0 {
		s.over = true
		return 0, errors.New("the row is over the limit")
	}
	n, err := s.Conn.Read(b[:min(len(b), s.left)])
	s.left -= n
	return n, err
}

// mySession serves one request. The driver cannot send COM_RESET_CONNECTION,
// so nothing else would take back what a statement left in the session: user
// variables, GET_LOCK, temporary tables.
type mySession struct {
	c    driver.Conn
	sock *socket
	t    target
	id   string // the server's number for the connection
	open bool   // a transaction is
	dead bool
}

func myConnect(ctx context.Context, t target) (_ session, err error) {
	c, sock, err := myDial(ctx, t, t.role, t.password, t.Name)
	if err != nil {
		return nil, err
	}
	m := &mySession{c: c, sock: sock, t: t}
	defer func() {
		if err != nil {
			_ = c.Close()
		}
	}()
	who, err := m.ask(ctx, "SELECT CONNECTION_ID(), VERSION()", 2)
	if err != nil {
		return nil, err
	}
	m.id = who[0]
	// For the day Kild itself is gone; its clock is the one that counts. MySQL's covers only SELECT.
	limit := fmt.Sprintf("SET SESSION max_execution_time = %d", t.timeout.Milliseconds())
	if dbx.IsMariaDB(who[1]) {
		limit = fmt.Sprintf("SET SESSION max_statement_time = %.3f", t.timeout.Seconds())
	}
	return m, m.exec(ctx, limit)
}

// ask reads the one row of a query of our own.
func (m *mySession) ask(ctx context.Context, q string, columns int) ([]string, error) {
	rows, err := m.c.(driver.QueryerContext).QueryContext(ctx, q, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	row, out := make([]driver.Value, columns), make([]string, columns)
	if err := rows.Next(row); err != nil {
		return nil, err
	}
	for i, v := range row {
		if b, ok := v.([]byte); ok {
			v = string(b)
		}
		out[i] = fmt.Sprint(v)
	}
	return out, nil
}

func (m *mySession) exec(ctx context.Context, q string) error {
	_, err := m.c.(driver.ExecerContext).ExecContext(ctx, q, nil)
	return err
}

func (m *mySession) begin(ctx context.Context, readOnly bool) error {
	q := "START TRANSACTION"
	if readOnly {
		q += " READ ONLY"
	}
	m.open = true
	return m.exec(ctx, q)
}

func (m *mySession) commit(ctx context.Context) error {
	err := m.exec(ctx, "COMMIT")
	m.open = err != nil
	return err
}

func (m *mySession) run(ctx context.Context, st statement, a *answer) error {
	// The driver only closes the socket when a context ends, and the server works
	// on. So it gets a context that never does, and we stop the statement.
	stopped := make(chan struct{})
	unwatch := context.AfterFunc(ctx, func() {
		defer close(stopped)
		m.stop()
	})
	err := m.query(context.WithoutCancel(ctx), st, a)
	var ours *problem
	switch {
	case !unwatch():
		<-stopped
		m.dead = true
	case m.sock.over:
		err = a.tooLarge()
		fallthrough
	case errors.As(err, &ours) && (ours.partial || ours.Code == codeLeft): // it was still sending rows
		m.stop()
		m.dead = true
	}
	return err
}

func (m *mySession) query(ctx context.Context, st statement, a *answer) error {
	m.sock.left = a.left() + slack
	ps, err := m.c.(driver.ConnPrepareContext).PrepareContext(ctx, st.Query)
	if err != nil {
		return err
	}
	defer func() { _ = ps.Close() }()
	if n := ps.NumInput(); n != len(st.Params) {
		return &problem{Status: http.StatusUnprocessableEntity, Code: "sql_failed", Title: "The number of parameters is wrong",
			Detail: fmt.Sprintf("The statement has %d ? and params has %d values. Give one value for each ?.", n, len(st.Params))}
	}
	args := make([]driver.NamedValue, len(st.Params))
	for i, v := range st.Params {
		args[i] = driver.NamedValue{Ordinal: i + 1, Value: v.mysql()}
	}
	rows, err := ps.(driver.StmtQueryContext).QueryContext(ctx, args)
	if err != nil {
		return err
	}
	names := rows.Columns()
	if len(names) == 0 { // it returns no rows, and the driver does not say how many it changed
		if err := rows.Close(); err != nil {
			return err
		}
		n, err := m.ask(ctx, "SELECT ROW_COUNT()", 1)
		if err != nil {
			return err
		}
		changed, _ := strconv.ParseInt(n[0], 10, 64)
		return a.done(st.verb, max(changed, 0))
	}
	cols, row := make([]column, len(names)), make([]driver.Value, len(names))
	for i, n := range names {
		cols[i] = column{n, mysqlType(rows.(driver.RowsColumnTypeDatabaseTypeName).ColumnTypeDatabaseTypeName(i))}
	}
	if err := a.columns(cols); err != nil {
		return err
	}
	for {
		err := rows.Next(row)
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		size := 0
		for _, v := range row {
			switch v := v.(type) {
			case []byte:
				size += len(v)
			case string:
				size += len(v)
			}
		}
		if err := a.row(size, len(row), func(i int) { a.mysql(cols[i].Type, row[i]) }); err != nil {
			return err // without rows.Close, which reads all that is left
		}
		m.sock.left = a.left() + slack
	}
	if err := rows.Close(); err != nil {
		return err
	}
	return a.done(st.verb, 0)
}

// stop ends the connection in the server, with the statement it runs and the
// transaction. A user may end its own; the administrator does it when that
// fails, for example because the user has all the connections it may.
func (m *mySession) stop() {
	_ = m.sock.SetDeadline(time.Now().Add(m.t.grace)) // whatever happens, nobody waits longer for it
	ctx, cancel := context.WithTimeout(context.Background(), m.t.grace)
	defer cancel()
	if q := "KILL CONNECTION " + m.id; myDo(ctx, m.t, m.t.role, m.t.password, q) != nil {
		_ = myAdmin(ctx, m.t, q)
	}
}

func (m *mySession) rest() bool {
	if m.open && !m.dead {
		_ = m.sock.SetDeadline(time.Now().Add(m.t.grace))
		_ = m.exec(context.Background(), "ROLLBACK") // sooner than the server notices that we left
	}
	m.close()
	return false
}

func (m *mySession) close() { _ = m.c.Close() }
