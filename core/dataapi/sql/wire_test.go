package sqlapi

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
)

// wire is a server that speaks as much of Postgres's protocol as Kild uses, so
// that how a statement is sent, stopped and cleaned up after is tested without
// a database. What the rights hold back needs a real one (real_test.go).
type wire struct {
	ln net.Listener

	mu      sync.Mutex
	heard   []string
	cancels map[uint32]chan struct{} // by connection
}

func (w *wire) hear(s string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.heard = append(w.heard, s)
}

func (w *wire) log() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Join(w.heard, "\n")
}

// saw waits for what Kild does after it has answered.
func (w *wire) saw(t *testing.T, s string) {
	t.Helper()
	for range 500 {
		if strings.Contains(w.log(), s) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the server never heard %q, only:\n%s", s, w.log())
}

func (w *wire) serve(c net.Conn, pid uint32) {
	defer func() { _ = c.Close() }()
	b := pgproto3.NewBackend(c, c)
	user := ""
	for user == "" {
		first, err := b.ReceiveStartupMessage()
		if err != nil {
			return
		}
		switch first := first.(type) {
		case *pgproto3.SSLRequest:
			_, _ = c.Write([]byte("N"))
		case *pgproto3.CancelRequest:
			w.hear("cancel")
			w.mu.Lock()
			close(w.cancels[first.ProcessID])
			w.cancels[first.ProcessID] = make(chan struct{})
			w.mu.Unlock()
			return
		case *pgproto3.StartupMessage:
			user = first.Parameters["user"]
			w.hear("login " + strings.TrimRight(user, "0123456789abcdef") + " search_path=" + first.Parameters["search_path"])
		}
	}
	w.mu.Lock()
	cancel := make(chan struct{})
	w.cancels[pid] = cancel
	w.mu.Unlock()
	b.Send(&pgproto3.AuthenticationOk{})
	b.Send(&pgproto3.BackendKeyData{ProcessID: pid, SecretKey: []byte("key!")})
	status, query, values := byte('I'), "", []string(nil)
	b.Send(&pgproto3.ReadyForQuery{TxStatus: status})
	fail := func(code string) {
		b.Send(&pgproto3.ErrorResponse{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: code, Message: "no", Detail: "secret detail"})
		if status == 'T' {
			status = 'E'
		}
	}
	for b.Flush() == nil {
		got, err := b.Receive()
		if err != nil {
			w.hear("gone")
			return
		}
		switch got := got.(type) {
		case *pgproto3.Terminate:
			w.hear("bye")
			return
		case *pgproto3.Query:
			w.hear("simple " + got.String)
			word, _, _ := strings.Cut(got.String, " ")
			status = map[string]byte{"BEGIN": 'T', "COMMIT": 'I', "ROLLBACK": 'I', "DISCARD": status}[word]
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte(word)})
			b.Send(&pgproto3.ReadyForQuery{TxStatus: status})
		case *pgproto3.Parse:
			query = got.Query
			b.Send(&pgproto3.ParseComplete{})
		case *pgproto3.Bind:
			values = nil
			for _, v := range got.Parameters {
				values = append(values, string(v))
			}
			w.hear("bound " + query + " with " + strings.Join(values, "|"))
			b.Send(&pgproto3.BindComplete{})
		case *pgproto3.Sync:
			w.mu.Lock()
			cancel := w.cancels[pid]
			w.mu.Unlock()
			row := func(v string) {
				b.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(v)}})
			}
			if strings.HasPrefix(query, "select") {
				b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("v"), DataTypeOID: pgtype.TextOID}}})
			}
			switch query {
			case "select sleep":
				_ = b.Flush()
				<-cancel
				fail("57014")
			case "select deaf": // to the request to stop; it ends with its connection
				_ = b.Flush()
				<-cancel
				_, _ = b.Receive()
				w.hear("gone")
				return
			case "select many":
				for stopped := false; !stopped; {
					select {
					case <-cancel:
						stopped = true
					default:
						row(strings.Repeat("x", 1000))
						if b.Flush() != nil {
							return
						}
					}
				}
				fail("57014")
			case "select big":
				row(strings.Repeat("x", 3*slack))
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
			case "delete bad":
				fail("23503")
			case "select ends":
				status = 'I'
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
			default:
				for _, v := range values {
					row(v)
				}
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
			}
			b.Send(&pgproto3.ReadyForQuery{TxStatus: status})
		}
	}
}

func newWire(t *testing.T) (*rig, *wire) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	w := &wire{ln: ln, cancels: map[uint32]chan struct{}{}}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for pid := uint32(1); ; pid++ {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go w.serve(c, pid)
		}
	}()
	r := newRig(t, Database{Engine: "postgres", Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "admin", Password: "admin's", Name: "app"})
	e := postgres
	e.ensure = func(context.Context, target) (string, error) { return "", nil }
	r.srv.engines = map[string]engine{"postgres": e}
	r.set(SetGrace.Key, 500)
	return r, w
}

// TestPostgresWire: values are bound, a connection is cleaned before its next
// request, and one whose statement was stopped is never used again.
func TestPostgresWire(t *testing.T) {
	r, w := newWire(t)
	r.set(SetSchemas.Key, `public, My App`)
	r.set(SetConnections.Key, 1) // each request waits until the one before has left its connection clean
	for range 2 {
		if got := r.q("select $1", "'; drop table t; --").want(t, 200, ""); !strings.Contains(got.body, `[["'; drop table t; --"]]`) {
			t.Errorf("%s", got.body)
		}
	}
	r.batch("delete one", "delete bad", "delete three").want(t, 422, "sql_batch_failed")
	r.as("fn_a", "", m{"query": "select $1", "params": []any{nil}, "readOnly": true}).want(t, 200, "")
	r.srv.work.Wait() // the connection was put away
	once := "bound select $1 with '; drop table t; --\nsimple COMMIT\nsimple DISCARD ALL\n"
	want := `login kild_fn_ search_path="public", "My App"` + "\nsimple BEGIN\n" + once + "simple BEGIN\n" + once +
		"simple BEGIN\nbound delete one with \nbound delete bad with \nsimple ROLLBACK\nsimple DISCARD ALL\n" +
		"simple BEGIN READ ONLY\nbound select $1 with \nsimple COMMIT\nsimple DISCARD ALL"
	if got := w.log(); got != want {
		t.Errorf("the server heard\n%s\nwant\n%s", got, want)
	}

	if no := r.batch("select ends", "delete one").want(t, 409, "sql_transaction_ended"); no.Statement != 1 {
		t.Errorf("%s", no.body)
	}
	w.saw(t, "bye")
}

func TestPostgresWireStops(t *testing.T) {
	for _, c := range []struct {
		name, query string
		status      int
		code, saw   string
	}{
		{"timeout", "select sleep", 504, "sql_timeout", "cancel"},
		{"deaf", "select deaf", 504, "sql_timeout", "pg_terminate_backend"},
		{"rows", "select many", 413, "sql_too_many_rows", "cancel"},
		{"value", "select big", 413, "sql_too_large", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, w := newWire(t)
			r.set(SetMaxRows.Key, 5)
			r.set(SetMaxBytes.Key, 10_000)
			r.set(SetTimeout.Key, 5000)
			if c.status == 504 {
				r.set(SetTimeout.Key, 200)
			}
			start := time.Now()
			no := r.q(c.query).want(t, c.status, c.code)
			if took := time.Since(start); took > 3*time.Second {
				t.Errorf("it took %s", took)
			}
			if c.code == "sql_too_many_rows" && len(no.Rows) != 5 {
				t.Errorf("%d rows", len(no.Rows))
			}
			w.saw(t, c.saw)
			if c.name == "deaf" {
				w.saw(t, "login admin search_path=pg_catalog")
			}
			r.q("select $1", "x").want(t, 200, "")
			if n := strings.Count(w.log(), "login kild_fn_"); n != 2 {
				t.Errorf("%d logins, want a new connection after the stopped one:\n%s", n, w.log())
			}
			if strings.Count(w.log(), "COMMIT") != 1 {
				t.Errorf("the stopped statement was committed:\n%s", w.log())
			}
		})
	}
	t.Run("client leaves", func(t *testing.T) {
		r, w := newWire(t)
		ctx, leave := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer leave()
		if _, err := r.send(ctx, "fn_a", "", "", m{"query": "select sleep"}); err == nil {
			t.Error("the client left and got an answer")
		}
		w.saw(t, "cancel")
	})
	t.Run("server is gone", func(t *testing.T) {
		r, w := newWire(t)
		_ = w.ln.Close()
		if no := r.q("select 1").want(t, 503, "sql_unavailable"); strings.Contains(no.body, "127.0.0.1") || strings.Contains(no.body, "admin") {
			t.Errorf("%s", no.body)
		}
	})
}
