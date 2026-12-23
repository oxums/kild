package pitr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Kild talks to the database from inside its own container: the container
// contract's PortForward dials 127.0.0.1 there. The official image's
// pg_hba.conf opens the network with "host all all all", and "all" does not
// include replication, while initdb's own lines allow it from the loopback.

// Dial opens a connection to a port on the loopback of a running container.
func Dial(ctx context.Context, w *backup.Workload, port uint32) (net.Conn, error) {
	sctx, cancel := context.WithCancel(context.WithoutCancel(ctx)) // outlives the dial's own deadline
	st := w.Client.PortForward(sctx)
	// Cancelling is not enough: net/http looks at the context of a running
	// HTTP/2 request only once its body ended, and Postgres keeps the slot of a
	// connection that is still open. CloseResponse resets the stream.
	reset := func() { cancel(); _ = st.CloseResponse() }
	stop := context.AfterFunc(ctx, reset)
	err := st.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_Start{Start: &containerv1.PortForwardStart{Handle: w.Handle, Port: port}}})
	if err == nil || errors.Is(err, io.EOF) { // on EOF Receive says why
		var first *containerv1.PortForwardResponse
		if first, err = st.Receive(); err == nil && !first.GetConnected() {
			err = errors.New("the container backend did not connect")
		}
	}
	if !stop() || err != nil {
		reset()
		if err == nil {
			err = context.Cause(ctx)
		}
		return nil, fmt.Errorf("connect to port %d inside the container: %w", port, err)
	}
	ours, theirs := net.Pipe() // in memory, with the deadlines pgconn needs
	go func() {                // to the container
		defer func() { _ = st.CloseRequest() }() // the container's side closes its connection, then the stream
		buf := make([]byte, 32<<10)
		for {
			n, err := theirs.Read(buf)
			if n > 0 && st.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_Data{Data: append([]byte(nil), buf[:n]...)}}) != nil {
				return
			}
			if err != nil {
				return
			}
		}
	}()
	go func() { // from the container
		defer cancel()
		defer func() { _ = theirs.Close() }()
		for {
			m, err := st.Receive()
			if err != nil {
				return
			}
			if _, err := theirs.Write(m.GetData()); err != nil {
				return
			}
		}
	}()
	return &tunnel{Conn: ours, reset: reset}, nil
}

type tunnel struct {
	net.Conn
	reset func()
	once  sync.Once
}

// Close lets what was written arrive, and resets a stream the other side does not end.
func (t *tunnel) Close() error {
	t.once.Do(func() { time.AfterFunc(5*time.Second, t.reset) })
	return t.Conn.Close()
}

// login builds the connection settings from the variables the database's
// container was started with. Replication connections name no database.
func login(env map[string]string, app string, replication bool) (*pgconn.Config, uint32, error) {
	get := func(def string, keys ...string) string {
		for _, k := range keys {
			if v := env[k]; v != "" {
				return v
			}
		}
		return def
	}
	user := get("postgres", "POSTGRES_USER", "PGUSER")
	port, err := strconv.ParseUint(get("5432", "PGPORT"), 10, 16)
	if err != nil {
		return nil, 0, fmt.Errorf("the PGPORT variable %q is not a port", env["PGPORT"])
	}
	u := url.URL{Scheme: "postgresql", User: url.UserPassword(user, get("", "POSTGRES_PASSWORD", "PGPASSWORD")), Host: "127.0.0.1:" + strconv.FormatUint(port, 10),
		Path: "/" + get(user, "POSTGRES_DB", "PGDATABASE"), RawQuery: "sslmode=disable"}
	cfg, err := pgconn.ParseConfig(u.String())
	if err != nil {
		return nil, 0, errors.New("the database's user, password or name variables do not make a valid connection") // the parse error could echo the password
	}
	cfg.RuntimeParams = map[string]string{"application_name": app}
	if replication {
		cfg.RuntimeParams["replication"] = "true"
		cfg.RuntimeParams["options"] = "-c wal_sender_timeout=60000" // the user's own may be shorter than our keepalive
	} else {
		cfg.RuntimeParams["options"] = "-c synchronous_commit=local -c default_transaction_read_only=off"
	}
	return cfg, uint32(port), nil
}

// connect logs in to a running database, for SQL or for replication.
func (m *Manager) connect(ctx context.Context, l *backup.Live, app string, replication bool) (*pgconn.PgConn, error) {
	ctx, cancel := context.WithTimeout(ctx, setConnect.Get(m.cfg, config.Instance))
	defer cancel()
	w, err := l.Workload(ctx)
	if err != nil {
		return nil, err
	}
	env, err := l.Vars(ctx)
	if err != nil {
		return nil, err
	}
	cfg, port, err := login(env, app, replication)
	if err != nil {
		return nil, err
	}
	cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return Dial(ctx, w, port) }
	pc, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, loginProblem(l, cfg.User, replication, err)
	}
	if !replication {
		// Timeouts the user configured must not end this session (idle_session_timeout is new in 14).
		if _, err := m.rows(ctx, pc, `SELECT set_config(name, '0', false) FROM pg_settings WHERE name IN ('statement_timeout','lock_timeout','idle_session_timeout','transaction_timeout')`); err != nil {
			_ = pc.Close(ctx)
			return nil, err
		}
	}
	return pc, nil
}

func loginProblem(l *backup.Live, user string, replication bool, err error) error {
	code := pgCode(err)
	switch {
	case replication && code == "28000" && strings.Contains(err.Error(), "pg_hba.conf"):
		return backup.NewProblem("replication_refused", l.Name+" refuses replication connections", "Its pg_hba.conf has no line that lets "+user+" replicate from the container's own loopback. "+pgMessage(err),
			fmt.Sprintf("Add this line to its pg_hba.conf, then run SELECT pg_reload_conf(); in it: host replication %s 127.0.0.1/32 scram-sha-256 (md5 in place of scram-sha-256 if SHOW password_encryption; says md5). SHOW hba_file; names the file.", user), err)
	case replication && code == "42501", replication && code == "28000":
		return backup.NewProblem("no_replication_right", user+" may not replicate", "Reading the log needs the REPLICATION right. "+pgMessage(err),
			fmt.Sprintf(`Run this in %s as a superuser: ALTER ROLE "%s" WITH REPLICATION;`, l.Name, strings.ReplaceAll(user, `"`, `""`)), err)
	case replication && code == "53300":
		return backup.NewProblem("no_wal_senders", l.Name+" has no free replication connection", "All max_wal_senders are in use. "+pgMessage(err),
			"Raise it (ALTER SYSTEM SET max_wal_senders = 10;) and restart the database, or stop a replica nobody needs.", err)
	case code == "28P01" || code == "28000":
		return backup.NewProblem("login_failed", "Kild can't log in to "+l.Name, "It uses the user and password from the database's own variables, and Postgres refused them. "+pgMessage(err),
			"Set POSTGRES_PASSWORD back to the real password, or change the password in the database to match, then redeploy.", err)
	}
	return err
}

func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

func pgMessage(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return "Postgres says: " + pe.Message + "."
	}
	return ""
}

// rows runs one or more statements and returns the last result as text.
func (m *Manager) rows(ctx context.Context, pc *pgconn.PgConn, sql string) ([][]string, error) {
	ctx, cancel := context.WithTimeout(ctx, setConnect.Get(m.cfg, config.Instance))
	defer cancel()
	res, err := pc.Exec(ctx, sql).ReadAll()
	if err != nil || len(res) == 0 {
		return nil, err
	}
	last := res[len(res)-1]
	out := make([][]string, len(last.Rows))
	for i, r := range last.Rows {
		out[i] = make([]string, len(r))
		for j, v := range r {
			out[i][j] = string(v)
		}
	}
	return out, nil
}

// asker runs one statement and returns its rows.
type asker func(ctx context.Context, sql string) ([][]string, error)

func (m *Manager) asks(pc *pgconn.PgConn) asker {
	return func(ctx context.Context, sql string) ([][]string, error) { return m.rows(ctx, pc, sql) }
}

const scriptLocal = `unset PGHOST PGHOSTADDR PGPASSWORD PGOPTIONS; exec psql -X -qAt -w -F '|' -v ON_ERROR_STOP=1 -p "${PGPORT:-5432}" -U "${POSTGRES_USER:-${PGUSER:-postgres}}" -d template1 -c "$KILD_SQL"`

// asksLocally goes through psql and the container's own socket, which the
// official images trust. It is for one case: the password Kild knows is wrong,
// and a slot nobody reads must not fill the disk.
func (m *Manager) asksLocally(l *backup.Live) asker {
	return func(ctx context.Context, sql string) ([][]string, error) {
		ctx, cancel := context.WithTimeout(ctx, setConnect.Get(m.cfg, config.Instance))
		defer cancel()
		w, err := l.Workload(ctx)
		if err != nil {
			return nil, err
		}
		out, code, stderr, err := w.Output(ctx, scriptLocal, map[string]string{"KILD_SQL": sql})
		if err == nil && code != 0 {
			err = errors.New(tail(stderr, 3))
		}
		if err != nil || out == "" {
			return nil, err
		}
		var rows [][]string
		for _, line := range strings.Split(out, "\n") {
			rows = append(rows, strings.Split(line, "|"))
		}
		return rows, nil
	}
}

// row is rows for a question with exactly one answer of n columns.
func (m *Manager) row(ctx context.Context, pc *pgconn.PgConn, sql string, n int) ([]string, error) {
	rs, err := m.rows(ctx, pc, sql)
	if err != nil {
		return nil, err
	}
	if len(rs) != 1 || len(rs[0]) != n {
		return nil, fmt.Errorf("the database answered %d rows to a question with one answer", len(rs))
	}
	return rs[0], nil
}

func quoteLit(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// clockSQL reads the end of the log, the clock and the end of the log again, in
// that order. A commit is in the log before anyone is told of it, so every
// commit acknowledged before the clock lies before the second position, also
// with synchronous_commit = off: the archive only claims the moment once it has
// the log up to there. And every byte before the first position was written
// before the clock, which is how a restore finds a clock that jumped.
const clockSQL = `SELECT pg_current_wal_insert_lsn()::text, (extract(epoch FROM clock_timestamp()) * 1000000)::bigint::text, pg_current_wal_insert_lsn()::text`

type probe struct {
	before, pos LSN       // the log's end just before and just after clock
	clock       time.Time // the database's
	asked, at   time.Time // ours, when we asked and when the answer came
}

// skew is how far our clock is ahead of the database's, at least.
func (p probe) skew() time.Duration { return p.asked.Sub(p.clock) }

// steppedBack is by how much the database's clock went back since an earlier
// probe, at least, and jumpedAhead by how much it went forward. Our side is
// measured with the monotonic clock. No two clocks run at the same speed: a
// thousandth is forgiven, ten times what a bad one is off by.
func (p probe) steppedBack(earlier probe) time.Duration {
	if earlier.at.IsZero() {
		return 0
	}
	passed := p.asked.Sub(earlier.at)
	return passed - passed/1000 - p.clock.Sub(earlier.clock)
}

func (p probe) jumpedAhead(earlier probe) time.Duration {
	if earlier.at.IsZero() {
		return 0
	}
	passed := p.at.Sub(earlier.asked)
	return p.clock.Sub(earlier.clock) - passed - passed/1000
}

func (m *Manager) probe(ctx context.Context, pc *pgconn.PgConn, page, seg int64) (probe, error) {
	asked := time.Now()
	r, err := m.row(ctx, pc, clockSQL, 3)
	if err != nil {
		return probe{}, err
	}
	before, err1 := parseLSN(r[0])
	us, err2 := strconv.ParseInt(r[1], 10, 64)
	pos, err3 := parseLSN(r[2])
	return probe{before: before.recordEnd(page, seg), clock: time.UnixMicro(us).UTC(), pos: pos.recordEnd(page, seg), asked: asked, at: time.Now()}, errors.Join(err1, err2, err3)
}
