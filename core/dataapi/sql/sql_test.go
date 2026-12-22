package sqlapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/domain"
)

// rig is the data API with this package on it, as the function runner sees it.
type rig struct {
	t    *testing.T
	srv  *Server
	http *httptest.Server
	cfg  *config.Resolver
	key  dataapi.Key
	log  *syncBuffer
	open func(ctx context.Context, res dataapi.Resource) (Database, error)
	edge atomic.Bool
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(b)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newRig(t *testing.T, db Database) *rig {
	t.Helper()
	r := &rig{t: t, cfg: config.NewResolver(config.NewMemStore(), nil), key: dataapi.Key{ID: "r1", Secret: []byte("0123456789abcdef0123456789abcdef")}, log: &syncBuffer{}}
	r.edge.Store(true)
	r.open = func(context.Context, dataapi.Resource) (Database, error) { return db, nil }
	r.set(SetEnabled.Key, true)
	res := map[string]dataapi.Resource{
		"fn_a":   {ID: "fn_a", Env: "env_1", Project: "prj_1", Kind: domain.KindFunction, Name: "hello"},
		"fn_b":   {ID: "fn_b", Env: "env_1", Project: "prj_1", Kind: domain.KindFunction, Name: "other"},
		"res_db": {ID: "res_db", Env: "env_1", Project: "prj_1", Kind: domain.KindService, Name: "main"},
	}
	d := dataapi.New(dataapi.Options{Config: r.cfg, Recheck: func() time.Duration { return 20 * time.Millisecond },
		Lookup: func(_ context.Context, id string) (dataapi.Resource, error) {
			if x, ok := res[id]; ok {
				return x, nil
			}
			return dataapi.Resource{}, dataapi.ErrUnknown
		},
		Keys: func(context.Context, string) ([]dataapi.Key, error) { return []dataapi.Key{r.key}, nil },
		Grant: func(context.Context, dataapi.Resource, string) (dataapi.Resource, []string, error) {
			if !r.edge.Load() {
				return dataapi.Resource{}, nil, dataapi.ErrNoEdge
			}
			return res["res_db"], []string{dataapi.VerbRead, dataapi.VerbWrite}, nil
		},
	})
	r.srv = New(Options{Config: r.cfg, Log: slog.New(slog.NewTextHandler(r.log, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Open:   func(ctx context.Context, res dataapi.Resource) (Database, error) { return r.open(ctx, res) },
		Secret: func(env string) ([]byte, error) { return []byte("the secret of " + env), nil }})
	r.srv.Register(d)
	r.http = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) { // each token comes from its own function
		t, _ := dataapi.Parse(strings.TrimPrefix(q.Header.Get("Authorization"), "Bearer "))
		d.ServeHTTP(w, q.WithContext(dataapi.FromFunction(q.Context(), t.Resource)))
	}))
	t.Cleanup(func() {
		r.http.CloseClientConnections()
		r.srv.Close()
		r.http.Close()
	})
	return r
}

func (r *rig) set(key string, v any) {
	r.t.Helper()
	if err := r.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, "test"); err != nil {
		r.t.Fatal(err)
	}
}

type reply struct {
	status int
	header http.Header
	body   string
	problem
	Rows      [][]any
	Truncated bool
}

func (r *rig) send(ctx context.Context, fn, path, accept string, body any) (reply, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return reply{}, err
	}
	if s, ok := body.(string); ok {
		b = []byte(s)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.http.URL+"/v1/data/sql/main"+path, bytes.NewReader(b))
	if err != nil {
		return reply{}, err
	}
	req.Header.Set("Authorization", "Bearer "+dataapi.MintFunction(r.key, fn, time.Now().Add(time.Hour)))
	req.Header.Set("Accept", accept)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	out := reply{status: res.StatusCode, header: res.Header, body: string(raw)}
	_ = json.Unmarshal(raw, &out) // a stream is several documents
	return out, err
}

type m map[string]any

// q runs one statement as fn_a.
func (r *rig) q(query string, params ...any) reply {
	r.t.Helper()
	return r.as("fn_a", "", m{"query": query, "params": append([]any{}, params...)})
}

func (r *rig) batch(queries ...string) reply {
	r.t.Helper()
	var list []m
	for _, q := range queries {
		list = append(list, m{"query": q})
	}
	return r.as("fn_a", "/batch", m{"queries": list})
}

func (r *rig) as(fn, path string, body any) reply {
	r.t.Helper()
	out, err := r.send(context.Background(), fn, path, "application/json", body)
	if err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (o reply) want(t *testing.T, status int, code string) reply {
	t.Helper()
	if o.status != status || o.Code != code {
		t.Fatalf("got %d %q, want %d %q: %s", o.status, o.Code, status, code, o.body)
	}
	return o
}

// fake is an engine whose sessions do what the test says, by the statement's text.
type fake struct {
	mu       sync.Mutex
	did      []string
	run      func(ctx context.Context, q string, a *answer) error
	ensure   func(n int) error
	connect  func(n int) error
	ensured  int
	sessions int
}

func (f *fake) note(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.did = append(f.did, s)
}

func (f *fake) log() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.did, ", ")
}

func (f *fake) engine() engine {
	return engine{
		ensure: func(context.Context, target) (string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.ensured++
			if f.ensure != nil {
				return "", f.ensure(f.ensured)
			}
			return "", nil
		},
		connect: func(_ context.Context, t target) (session, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.sessions++
			if f.connect != nil {
				if err := f.connect(f.sessions); err != nil {
					return nil, err
				}
			}
			return &fakeSession{f: f, role: t.role}, nil
		},
		revoke: func(_ context.Context, t target) error { f.note("revoke " + t.role); return nil },
	}
}

type fakeSession struct {
	f    *fake
	role string
}

func (s *fakeSession) begin(context.Context, bool) error { s.f.note("begin"); return nil }
func (s *fakeSession) commit(context.Context) error      { s.f.note("commit"); return nil }
func (s *fakeSession) rest() bool                        { s.f.note("rest"); return true }
func (s *fakeSession) close()                            { s.f.note("close") }
func (s *fakeSession) run(ctx context.Context, st statement, a *answer) error {
	s.f.note(st.Query)
	if s.f.run == nil {
		return a.done("SELECT", 0)
	}
	return s.f.run(ctx, st.Query, a)
}

func newFake(t *testing.T) (*rig, *fake) {
	t.Helper()
	r, f := newRig(t, Database{Engine: "fake", Name: "app"}), &fake{}
	r.srv.engines = map[string]engine{"fake": f.engine()}
	return r, f
}

// rows gives n rows of one column.
func rows(a *answer, n int, value string) error {
	if err := a.columns([]column{{"v", "text"}}); err != nil {
		return err
	}
	for range n {
		if err := a.row(len(value), 1, func(int) { a.text(value) }); err != nil {
			return err
		}
	}
	return a.done("SELECT", int64(n))
}

// TestSqlOff (edge 12): off is the default, and the answer names the setting.
// A token that is not a function's gets nothing either.
func TestSqlOff(t *testing.T) {
	r, f := newFake(t)
	if SetEnabled.Default != false || !SetEnabled.Dangerous || SetEnabled.Allows(config.ScopeProject) {
		t.Errorf("dataapi.sql.enabled has to be off by default, dangerous, and the instance's alone: %+v", SetEnabled.Def)
	}
	if err := r.cfg.Reset(config.Ref{Scope: config.ScopeInstance}, SetEnabled.Key); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", "/batch"} {
		no := r.as("fn_a", path, m{"query": "select 1"}).want(t, 403, "sql_off")
		if !strings.Contains(no.Detail, "dataapi.sql.enabled") {
			t.Errorf("the answer does not name the setting: %s", no.body)
		}
	}
	if f.log() != "" || f.sessions != 0 {
		t.Errorf("the database was used while off: %s", f.log())
	}

	w := httptest.NewRecorder()
	r.srv.handle(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"query":"select 1"}`)), dataapi.Resource{}, false)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "only_functions") {
		t.Errorf("without a function: %d %s", w.Code, w.Body)
	}
}

// TestSqlRequest: what is sent is checked before the database hears of it.
func TestSqlRequest(t *testing.T) {
	r, f := newFake(t)
	r.set(SetMaxStatements.Key, 2)
	for _, c := range []struct {
		path, body string
		status     int
		code, says string
	}{
		{"", ``, 400, "invalid", "empty"},
		{"", `{}`, 400, "invalid", "query"},
		{"", `[]`, 400, "invalid", "query"},
		{"", `{"sql":"select 1"}`, 400, "invalid", "unknown field"},
		{"", `{"query":"select 1","readonyl":true}`, 400, "invalid", "unknown field"},
		{"", `{"query":"select 1"} {"query":"select 2"}`, 400, "invalid", "follows"},
		{"", `{"query":"select 1","params":[{"base64":"%%"}]}`, 400, "invalid", "base64"},
		{"", `{"query":"select 1","params":[` + strings.Repeat("1,", 65535) + `1]}`, 400, "invalid", "65535"},
		{"", `{"query":"` + strings.Repeat("x", 1<<20) + `"}`, 413, "too_large", "dataapi.body.max_bytes"},
		{"/batch", `{"queries":[]}`, 400, "invalid", "empty"},
		{"/batch", `{"queries":[{"query":"select 1"},{"query":"select 1"},{"query":"select 1"}]}`, 400, "sql_too_many_statements", "dataapi.sql.max_statements"},
		{"/batch", `{"queries":[{"query":"select 1"},{"query":"commit"}]}`, 403, "sql_not_allowed", "COMMIT"},
	} {
		if no := r.as("fn_a", c.path, c.body).want(t, c.status, c.code); !strings.Contains(no.Title+no.Detail, c.says) {
			t.Errorf("%.60s: %s, want %q in it", c.body, no.body, c.says)
		}
	}
	if f.log() != "" {
		t.Errorf("the database heard of it: %s", f.log())
	}
	if no := r.batch("select 1", "commit"); no.Statement != 2 {
		t.Errorf("the statement is not named: %s", no.body)
	}
	f.run = func(_ context.Context, _ string, a *answer) error { return rows(a, 2, "<x>") }
	if got := r.q("select v"); got.body != `{"columns":[{"name":"v","type":"text"}],"rows":[["<x>"],["<x>"]],"rowCount":2,"command":"SELECT"}` {
		t.Errorf("the answer is %s", got.body)
	}
	if got := r.batch("select v", "select v"); !strings.HasPrefix(got.body, `{"results":[{"columns":`) || !json.Valid([]byte(got.body)) {
		t.Errorf("the batch's answer is %s", got.body)
	}
}

// TestSqlWakes (edge 8): the time a sleeping database needs is not the
// statement's, and what Open refuses is answered in its words.
func TestSqlWakes(t *testing.T) {
	r, f := newFake(t)
	r.set(SetTimeout.Key, 100)
	open := r.open
	r.open = func(ctx context.Context, res dataapi.Resource) (Database, error) {
		select {
		case <-time.After(300 * time.Millisecond):
		case <-ctx.Done():
			return Database{}, ctx.Err()
		}
		return open(ctx, res)
	}
	r.q("select 1").want(t, 200, "")

	r.open = func(context.Context, dataapi.Resource) (Database, error) {
		return Database{}, &dataapi.Refusal{Status: 503, Code: "wake_failed", Title: "Did not wake", Detail: "It has no memory."}
	}
	r.q("select 1").want(t, 503, "wake_failed")
	r.open = func(context.Context, dataapi.Resource) (Database, error) {
		return Database{}, errors.New("dial 10.0.0.7 as postgres")
	}
	if no := r.q("select 1").want(t, 503, "sql_unavailable"); strings.Contains(no.body, "10.0.0.7") || no.header.Get("Retry-After") == "" {
		t.Errorf("the answer: %v %s", no.header, no.body)
	}
	if !strings.Contains(r.log.String(), "10.0.0.7") {
		t.Error("Kild's own log does not say why")
	}
	r.open = func(context.Context, dataapi.Resource) (Database, error) { return Database{Engine: "redis"}, nil }
	r.q("select 1").want(t, 404, "not_a_database")
	if f.sessions != 1 {
		t.Errorf("%d connections, want the one", f.sessions)
	}
}

// TestSqlPool: connections are a function's own, are used again, and are left
// behind when the database moved. Over the limit a request waits for its turn.
func TestSqlPool(t *testing.T) {
	r, f := newFake(t)
	roles := map[string]string{}
	settle := func() { // the connection is put away after the answer
		t.Helper()
		for i := 0; len(r.srv.pools) > 0; i++ {
			busy := 0
			r.srv.mu.Lock()
			for _, p := range r.srv.pools {
				busy += len(p.slots)
			}
			r.srv.mu.Unlock()
			if busy == 0 {
				return
			}
			if i > 500 {
				t.Fatal("a connection was never put away")
			}
			time.Sleep(time.Millisecond)
		}
	}
	for range 3 {
		r.q("select 1").want(t, 200, "")
		settle()
	}
	if f.sessions != 1 || f.ensured != 1 {
		t.Errorf("three requests: %d connections, role made %d times, want 1 and 1", f.sessions, f.ensured)
	}
	r.as("fn_b", "", m{"query": "select 1"}).want(t, 200, "")
	settle()
	if f.sessions != 2 || f.ensured != 2 {
		t.Errorf("another function: %d connections, %d roles, want its own", f.sessions, f.ensured)
	}
	for k, p := range r.srv.pools {
		roles[p.t.role] = k[1]
	}
	if len(roles) != 2 {
		t.Errorf("the functions share a role: %v", roles)
	}
	r.open = func(context.Context, dataapi.Resource) (Database, error) {
		return Database{Engine: "fake", Host: "10.0.0.9", Name: "app"}, nil
	}
	r.q("select 1").want(t, 200, "")
	settle()
	if f.sessions != 3 || f.ensured != 3 {
		t.Errorf("a moved database: %d connections, %d roles, want new ones", f.sessions, f.ensured)
	}

	r.set(SetConnections.Key, 1)
	hold := make(chan struct{})
	f.run = func(_ context.Context, q string, a *answer) error {
		if q == "select hold" {
			<-hold
		}
		return a.done("SELECT", 0)
	}
	both := make(chan error, 2)
	send := func(q string) {
		got, err := r.send(context.Background(), "fn_a", "", "", m{"query": q})
		if err == nil && got.status != 200 {
			err = errors.New(got.body)
		}
		both <- err
	}
	go send("select hold")
	for !strings.Contains(f.log(), "select hold") {
		time.Sleep(time.Millisecond)
	}
	go send("select waits")
	time.Sleep(50 * time.Millisecond)
	if strings.Contains(f.log(), "select waits") {
		t.Error("two statements ran at once with dataapi.sql.connections = 1")
	}
	close(hold)
	for range 2 {
		if err := <-both; err != nil {
			t.Error(err)
		}
	}

	settle()
	if err := r.srv.Revoke(context.Background(), dataapi.Resource{ID: "res_db"}, "fn_a"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.log(), "revoke "+roleName("fn_a", "res_db")) || len(r.srv.pools) != 1 {
		t.Errorf("Revoke left the pool (%d) or the role: %s", len(r.srv.pools), f.log())
	}
	r.srv.Close()
	r.q("select 1").want(t, 503, "sql_unavailable")
}

// TestSqlBusy: with every connection in use the answer is 429, not an error of
// the database, and what waits for one has not been read: its body, up to
// dataapi.body.max_bytes, is still the client's.
func TestSqlBusy(t *testing.T) {
	r, _ := newFake(t)
	r.set(SetTimeout.Key, 100)
	r.set(SetConnections.Key, 1)
	r.q("select 1").want(t, 200, "")
	p := r.srv.pools[[2]string{"res_db", "fn_a"}]
	p.slots <- struct{}{}
	no := r.q("select 1").want(t, 429, "sql_busy")
	<-p.slots
	if no.header.Get("Retry-After") == "" || !strings.Contains(no.Detail, "dataapi.sql.connections") {
		t.Errorf("%v %s", no.header, no.body)
	}

	leave, ok := r.srv.enter(context.Background(), dataapi.Resource{ID: "res_db"}, "fn_a", 1, time.Second)
	if !ok {
		t.Fatal("nobody is inside, and it is full")
	}
	body := &countedReader{r: strings.NewReader(`{"query":"select 1"}`)}
	req, _ := http.NewRequest(http.MethodPost, r.http.URL+"/v1/data/sql/main", body)
	req.Header.Set("Authorization", "Bearer "+dataapi.MintFunction(r.key, "fn_a", time.Now().Add(time.Hour)))
	req.Header.Set("Expect", "100-continue") // the server asks for the body when it reads it
	client := &http.Client{Transport: &http.Transport{ExpectContinueTimeout: time.Minute}}
	defer client.CloseIdleConnections()
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 429 || body.n.Load() != 0 {
		t.Errorf("%d, and %d bytes of a request that waited were read", res.StatusCode, body.n.Load())
	}
	r.as("fn_b", "", m{"query": "select 1"}).want(t, 200, "") // another function has places of its own
	leave()
	r.q("select 1").want(t, 200, "")
}

type countedReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countedReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n.Add(int64(n))
	return n, err
}

// unread is a client that never reads: a write to it waits until its deadline.
// Not a socket, because Windows takes an answer of any size into the kernel.
type unread struct {
	*httptest.ResponseRecorder
	once    sync.Once
	writing chan struct{}
	until   time.Time
}

func (u *unread) SetWriteDeadline(t time.Time) error { u.until = t; return nil }

func (u *unread) Write([]byte) (int, error) {
	u.once.Do(func() { close(u.writing) })
	if u.until.IsZero() {
		return 0, errors.New("the write has no end")
	}
	time.Sleep(time.Until(u.until))
	return 0, os.ErrDeadlineExceeded
}

// TestSqlUnread: an answer that nobody reads keeps its place, so they do not
// add up in Kild's memory, and only for a while.
func TestSqlUnread(t *testing.T) {
	r, _ := newFake(t)
	r.set(SetConnections.Key, 1)
	r.set(SetTimeout.Key, 300)
	r.set(SetGrace.Key, 1000)
	u := &unread{ResponseRecorder: httptest.NewRecorder(), writing: make(chan struct{})}
	req := httptest.NewRequest(http.MethodPost, "/v1/data/sql/main", strings.NewReader(`{"query":"select 1"}`))
	req.Header.Set("Authorization", "Bearer "+dataapi.MintFunction(r.key, "fn_a", time.Now().Add(time.Hour)))
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.http.Config.Handler.ServeHTTP(u, req)
	}()
	<-u.writing
	r.q("select 1").want(t, 429, "sql_busy")
	select {
	case <-done: // given up after timeout and grace
	case <-time.After(20 * time.Second):
		t.Fatal("an answer that nobody reads is never given up")
	}
	if !u.until.IsZero() {
		t.Error("the connection's next request would have this one's deadline")
	}
	r.q("select 1").want(t, 200, "")
}

// TestSqlRoleAgain: a role is put right every dataapi.sql.grant_interval, also
// for a function that never pauses.
func TestSqlRoleAgain(t *testing.T) {
	r, f := newFake(t)
	r.q("select 1").want(t, 200, "")
	r.srv.work.Wait() // the connection was put away
	p := r.srv.pools[[2]string{"res_db", "fn_a"}]
	if len(p.resting) != 1 {
		t.Fatalf("%d connections rest", len(p.resting))
	}
	p.at, p.resting[0].born = time.Time{}, time.Time{}
	r.q("select 1").want(t, 200, "")
	r.srv.work.Wait()
	if f.ensured != 2 || f.sessions != 2 {
		t.Errorf("the role was put right %d times and there were %d connections, want 2 and 2", f.ensured, f.sessions)
	}
}

// TestSqlRole: a name both engines take, another one for every pair, and a
// password that needs no storage. The role is put right when the login fails
// and when a right is missing, the latter once a while.
func TestSqlRole(t *testing.T) {
	a, b, c := roleName("fn_a", "res_1"), roleName("fn_b", "res_1"), roleName("fn_a", "res_2")
	if len(a) != 32 || a == b || a == c || !account.MatchString("'"+a+"'@'10.0.0.1'") {
		t.Errorf("roles %s %s %s", a, b, c)
	}
	if p := rolePassword([]byte("s"), a); p != rolePassword([]byte("s"), a) || p == rolePassword([]byte("s"), b) || p == rolePassword([]byte("z"), a) || strings.Contains(p, "'") {
		t.Errorf("password %s", p)
	}

	r, f := newFake(t)
	f.connect = func(n int) error {
		if n == 1 {
			return &pgconn.PgError{Severity: "FATAL", Code: "28P01", Message: "password authentication failed"}
		}
		return nil
	}
	r.q("select 1").want(t, 200, "")
	if f.ensured != 2 {
		t.Errorf("after a refused login the role was put right %d times, want 2 with the first", f.ensured)
	}
	f.run = func(_ context.Context, q string, a *answer) error {
		if q == "select never" || f.ensured < 3 {
			return &pgconn.PgError{Severity: "ERROR", Code: "42501", Message: "permission denied for table new"}
		}
		return a.done("SELECT", 0)
	}
	r.q("select new").want(t, 200, "")
	if f.ensured != 3 {
		t.Errorf("a missing right: put right %d times, want 3", f.ensured)
	}
	no := r.q("select never").want(t, 403, "sql_permission")
	if f.ensured != 3 {
		t.Errorf("asked again within dataapi.sql.grant_interval: %d", f.ensured)
	}
	if !strings.Contains(no.Detail, "dataapi.sql.schemas") || !strings.Contains(no.Detail, "GRANT SELECT") {
		t.Errorf("no way out in %s", no.body)
	}

	broken := errors.New("no route to 10.0.0.7")
	f.ensure = func(int) error { return broken }
	r.as("fn_b", "", m{"query": "select 1"}).want(t, 503, "sql_unavailable")
}

func TestSchemas(t *testing.T) {
	for v, ok := range map[string]bool{"public": true, "public, app": true, `My Schema`: true, "": false, "a,,b": false, `a"b`: false, "pg_catalog": false, "public, information_schema": false} {
		if err := checkSchemas(v); (err == nil) != ok {
			t.Errorf("%q: %v", v, err)
		}
	}
	if got := schemaList(" a , b c "); !slices.Equal(got, []string{"a", "b c"}) {
		t.Errorf("%q", got)
	}
}

// TestSqlErrors: the database's message arrives, with what to do. Other rows'
// data, addresses, the administrator and the statement do not, and Kild's log
// has neither statements nor values.
func TestSqlErrors(t *testing.T) {
	r, f := newFake(t)
	var err error
	f.run = func(context.Context, string, *answer) error { return err }
	for _, c := range []struct {
		err    error
		status int
		code   string
		says   string
	}{
		{&pgconn.PgError{Severity: "ERROR", Code: "23505", Message: `duplicate key value violates unique constraint "u"`, Detail: "Key (email)=(leak@x.y) already exists.", Where: "leak", InternalQuery: "leak"}, 422, "sql_failed", `constraint "u"`},
		{&pgconn.PgError{Severity: "ERROR", Code: "42P01", Message: `relation "x" does not exist`, Position: 15}, 422, "sql_failed", "character 15"},
		{&pgconn.PgError{Severity: "ERROR", Code: "42883", Message: "no function", Hint: "Add casts"}, 422, "sql_failed", "Add casts."},
		{&pgconn.PgError{Severity: "ERROR", Code: "40P01", Message: "deadlock detected", Detail: "leak"}, 409, "sql_retry", "again"},
		{&pgconn.PgError{Severity: "ERROR", Code: "40001", Message: "could not serialize"}, 409, "sql_retry", "again"},
		{&pgconn.PgError{Severity: "ERROR", Code: "55P03", Message: "could not obtain lock on row"}, 409, "sql_retry", "again"},
		{&pgconn.PgError{Severity: "ERROR", Code: "53100", Message: "could not extend file"}, 503, "sql_unavailable", "disk"},
		{&pgconn.PgError{Severity: "ERROR", Code: "XX000", Message: "cache lookup failed"}, 503, "sql_unavailable", "log"},
		{&pgconn.PgError{Severity: "ERROR", Code: "57014", Message: "canceling statement"}, 504, "sql_timeout", "EXPLAIN"},
		{&pgconn.PgError{Severity: "FATAL", Code: "57P01", Message: "terminating connection"}, 503, "sql_unavailable", "Retry"},
		{&pgconn.PgError{Severity: "ERROR", Code: "25006", Message: "cannot execute INSERT in a read-only transaction"}, 422, "sql_failed", "readOnly"},
		{&mysql.MySQLError{Number: 1142, SQLState: [5]byte{'4', '2', '0', '0', '0'}, Message: "SELECT command denied to user '" + roleName("fn_a", "res_db") + "'@'10.9.8.7' for table 'user'"}, 403, "sql_permission", "the function's role for table 'user'"},
		{&mysql.MySQLError{Number: 1213, Message: "Deadlock found"}, 409, "sql_retry", "again"},
		{&mysql.MySQLError{Number: 3572, Message: "Statement aborted because lock(s) could not be acquired"}, 409, "sql_retry", "again"},
		{&mysql.MySQLError{Number: 1114, Message: "The table 'x' is full"}, 503, "sql_unavailable", "disk"},
		{&mysql.MySQLError{Number: 1146, Message: "Table 'app.x' doesn't exist"}, 422, "sql_failed", "app.x"},
		{&mysql.MySQLError{Number: 3024, Message: "Query execution was interrupted"}, 504, "sql_timeout", "EXPLAIN"},
		{&mysql.MySQLError{Number: 1040, Message: "Too many connections"}, 503, "sql_unavailable", "Retry"},
		{errors.New("read tcp 10.9.8.7:5432: leak"), 503, "sql_unavailable", "Retry"},
	} {
		err = c.err
		no := r.q("select 'my secret statement'", "my secret value").want(t, c.status, c.code)
		if !strings.Contains(no.Detail, c.says) || strings.Contains(no.body, "leak") || strings.Contains(no.body, "10.9.8.7") {
			t.Errorf("%v: %s", c.err, no.body)
		}
		if no.header.Get("Content-Type") != "application/problem+json" {
			t.Errorf("content type %s", no.header.Get("Content-Type"))
		}
	}
	log := r.log.String()
	if strings.Contains(log, "my secret") {
		t.Errorf("the log has the statement or a value: %s", log)
	}
	if !strings.Contains(log, "function=fn_a database=res_db code=sql_retry took=") {
		t.Errorf("the log has no line for a request: %s", log)
	}
}

// TestSqlBatchRollback (edge 7): the first failure ends the batch, nothing is
// committed, and the statement is named.
func TestSqlBatchRollback(t *testing.T) {
	r, f := newFake(t)
	f.run = func(_ context.Context, q string, a *answer) error {
		if q == "delete bad" {
			return &pgconn.PgError{Severity: "ERROR", Code: "23503", Message: "still referenced"}
		}
		return a.done("DELETE", 3)
	}
	no := r.batch("delete one", "delete bad", "delete three").want(t, 422, "sql_batch_failed")
	if no.Statement != 2 || no.Reason != "sql_failed" || no.SQLState != "23503" {
		t.Errorf("%s", no.body)
	}
	if log := f.log(); strings.Contains(log, "commit") || strings.Contains(log, "three") {
		t.Errorf("it went on: %s", log)
	}
	if got := r.batch("delete one", "delete two"); got.status != 200 || strings.Count(got.body, `"rowCount":3,"command":"DELETE"`) != 2 {
		t.Errorf("%s", got.body)
	}
	if !strings.Contains(f.log(), "delete one, delete two, commit") {
		t.Errorf("not in one transaction: %s", f.log())
	}
	onEngines(t, func(t *testing.T, r *rig, e *real) {
		no := r.batch("insert into items (id, name) values (1, 'a')", "insert into items (id, name) values (1, 'b')", "insert into items (id, name) values (2, 'c')").want(t, 422, "sql_batch_failed")
		if no.Statement != 2 || e.ask("select count(*) from items") != "0" {
			t.Errorf("%s, and %s rows were kept", no.body, e.ask("select count(*) from items"))
		}
		if got := r.batch("insert into items (id, name) values (1, 'a')", "update items set name = 'z' where id = 1", "select name from items"); got.status != 200 || !strings.Contains(got.body, `[["z"]]`) {
			t.Errorf("%s", got.body)
		}
		ro := r.as("fn_a", "", m{"query": "insert into items (id, name) values (9, 'x')", "readOnly": true})
		if ro.status != 422 || !strings.Contains(ro.Detail, "readOnly") {
			t.Errorf("readOnly: %s", ro.body)
		}
	})
}

// TestSqlResultLimit (edge 5): over a limit the status is an error, the rows so
// far are there and marked, and nothing is committed.
func TestSqlResultLimit(t *testing.T) {
	r, f := newFake(t)
	r.set(SetMaxRows.Key, 3)
	r.set(SetMaxBytes.Key, 1024)
	f.run = func(_ context.Context, q string, a *answer) error {
		n := map[string]int{"select 3": 3, "select 2": 2, "select 1000": 1000, "select wide": 2}[q]
		if q == "select wide" {
			return rows(a, n, strings.Repeat("x", 600))
		}
		return rows(a, n, "x")
	}
	if got := r.q("select 3").want(t, 200, ""); len(got.Rows) != 3 || got.Truncated {
		t.Errorf("exactly the limit: %s", got.body)
	}
	for q, code := range map[string]string{"select 1000": "sql_too_many_rows", "select wide": "sql_too_large"} {
		no := r.q(q).want(t, 413, code)
		if want := map[string]int{"sql_too_many_rows": 3, "sql_too_large": 1}[code]; len(no.Rows) != want || !no.Truncated || !strings.Contains(no.body, `"columns":[{`) || !strings.Contains(no.Detail, "dataapi.sql.max_") {
			t.Errorf("%s: %.300s", q, no.body)
		}
	}
	if no := r.batch("select 2", "select 2").want(t, 413, "sql_too_many_rows"); no.Statement != 2 || len(no.Rows) != 1 { // of all statements together
		t.Errorf("%s", no.body)
	}
	if n := strings.Count(f.log(), "commit"); n != 1 {
		t.Errorf("%d commits, want the one of the request within the limit", n)
	}

	stream := func(q string) []string {
		t.Helper()
		got, err := r.send(context.Background(), "fn_a", "", "application/x-ndjson", m{"query": q})
		if err != nil || got.status != 200 || got.header.Get("Content-Type") != "application/x-ndjson" {
			t.Fatalf("%v %d %v", err, got.status, got.header)
		}
		return strings.Split(strings.TrimSuffix(got.body, "\n"), "\n")
	}
	if got := stream("select 2"); !slices.Equal(got, []string{`{"columns":[{"name":"v","type":"text"}]}`, `["x"]`, `["x"]`, `{"done":true,"rowCount":2,"command":"SELECT"}`}) {
		t.Errorf("stream: %q", got)
	}
	got := stream("select 1000")
	if last := got[len(got)-1]; len(got) != 5 || !strings.Contains(last, `"error":{`) || !strings.Contains(last, "sql_too_many_rows") || !strings.HasSuffix(last, `"truncated":true}`) {
		t.Errorf("a stream over the limit: %q", got)
	}

	onEngines(t, func(t *testing.T, r *rig, e *real) {
		r.set(SetMaxRows.Key, 10)
		r.set(SetMaxBytes.Key, 64<<10)
		if no := r.q("select a.n from numbers a, numbers b, numbers c").want(t, 413, "sql_too_many_rows"); len(no.Rows) != 10 || !no.Truncated {
			t.Errorf("%s", no.body)
		}
		r.q("select repeat('x', 5000000)").want(t, 413, "sql_too_large")
		r.q("select repeat('x', 100000)").want(t, 413, "sql_too_large")
		if e.name != "mysql" { // it has no RETURNING
			r.q("insert into items (id, name) select n, 'x' from numbers returning id").want(t, 413, "sql_too_many_rows")
			if n := e.ask("select count(*) from items"); n != "0" {
				t.Errorf("%s rows of a cut INSERT were kept", n)
			}
		}
		r.q("select 1").want(t, 200, "")
		e.quiet(t)
	})
}

// TestSqlCancel (edge 6): when the client leaves, the time is over or the edge
// is gone, the statement ends, and a function that is still there hears why.
func TestSqlCancel(t *testing.T) {
	r, f := newFake(t)
	ended := make(chan struct{}, 10)
	f.run = func(ctx context.Context, _ string, _ *answer) error {
		<-ctx.Done()
		ended <- struct{}{}
		return &pgconn.PgError{Severity: "ERROR", Code: "57014", Message: "canceling statement due to user request"}
	}
	wait := func() {
		t.Helper()
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Fatal("the statement was not ended")
		}
	}
	ctx, leave := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer leave()
	if _, err := r.send(ctx, "fn_a", "", "", m{"query": "select 1"}); err == nil {
		t.Error("the client left and got an answer")
	}
	wait()

	time.AfterFunc(100*time.Millisecond, func() { r.edge.Store(false) })
	if no := r.q("select 1").want(t, 403, "not_connected"); !strings.Contains(no.Detail, "canvas") {
		t.Errorf("%s", no.body)
	}
	wait()
	r.edge.Store(true)

	r.set(SetTimeout.Key, 100)
	if no := r.batch("select 1", "select 2").want(t, 504, "sql_timeout"); no.Statement != 1 || !strings.Contains(no.Detail, "dataapi.sql.timeout") {
		t.Errorf("%s", no.body)
	}
	wait()
	if strings.Contains(f.log(), "commit") {
		t.Errorf("it was committed: %s", f.log())
	}

	onEngines(t, func(t *testing.T, r *rig, e *real) {
		sleep := map[string]string{"postgres": "select pg_sleep(60)"}[e.name]
		if sleep == "" {
			sleep = "select sleep(60)"
		}
		e.admin("insert into items (id, name) values (1, 'a')")
		ctx, leave := context.WithTimeout(context.Background(), time.Second)
		defer leave()
		if _, err := r.send(ctx, "fn_a", "", "", m{"query": sleep}); err == nil {
			t.Error("the client left and got an answer")
		}
		e.quiet(t)

		// A lock is held as long as the request may take, and not longer.
		r.set(SetTimeout.Key, 1000)
		off := []string{"select 1"}
		if e.name == "postgres" {
			off = []string{"select set_config('statement_timeout', '0', false)", "select set_config('idle_in_transaction_session_timeout', '0', false)"}
		}
		start := time.Now()
		r.batch(append(off, "update items set name = 'locked' where id = 1", sleep)...).want(t, 504, "sql_timeout")
		if took := time.Since(start); took > 4*time.Second {
			t.Errorf("it took %s", took)
		}
		e.quiet(t)
		e.admin("update items set name = 'free' where id = 1") // waits for the lock when there is one
		if took := time.Since(start); took > 10*time.Second {
			t.Errorf("the lock was free after %s", took)
		}
	})
}

// TestSqlUnknownOutcome: a connection that breaks in COMMIT is not reported as a failure to change.
func TestSqlUnknownOutcome(t *testing.T) {
	for _, c := range []struct {
		err  error
		sure bool
	}{
		{errors.New("unexpected EOF"), false},
		{context.DeadlineExceeded, false},
		{&pgconn.PgError{Severity: "FATAL", Code: "57P01"}, false},
		{&pgconn.PgError{Severity: "ERROR", Code: "23503"}, true},
		{mysql.ErrInvalidConn, false},
		{&mysql.MySQLError{Number: 1317}, false},
		{&mysql.MySQLError{Number: 1213}, true},
	} {
		if answered(c.err) != c.sure {
			t.Errorf("%v: %v", c.err, !c.sure)
		}
	}
}

// TestSqlTypes (edge 9) pins the table in the package comment.
func TestSqlTypes(t *testing.T) {
	pg := func(oid uint32, v string) func(*answer) {
		return func(a *answer) { a.postgres(oid, []byte(v)) }
	}
	my := func(typ string, v any) func(*answer) {
		return func(a *answer) { a.mysql(mysqlType(typ), v) }
	}
	for i, c := range []struct {
		write func(*answer)
		want  string
	}{
		{func(a *answer) { a.postgres(pgtype.TextOID, nil) }, `null`},
		{pg(pgtype.TextOID, ""), `""`},
		{pg(pgtype.TextOID, "a\"b\n<é>\xff"), `"a\"b\n<é>\ufffd"`},
		{pg(pgtype.BoolOID, "t"), `true`},
		{pg(pgtype.BoolOID, "f"), `false`},
		{pg(pgtype.Int2OID, "-7"), `-7`},
		{pg(pgtype.Int4OID, "2147483647"), `2147483647`},
		{pg(pgtype.Int8OID, "9007199254740993"), `"9007199254740993"`},
		{pg(pgtype.NumericOID, "0.10"), `"0.10"`},
		{pg(pgtype.NumericOID, "NaN"), `"NaN"`},
		{pg(pgtype.Float8OID, "1e+300"), `1e+300`},
		{pg(pgtype.Float4OID, "0.1"), `0.1`},
		{pg(pgtype.Float8OID, "NaN"), `"NaN"`},
		{pg(pgtype.Float8OID, "-Infinity"), `"-Infinity"`},
		{pg(pgtype.ByteaOID, `\x00ff10`), `"AP8Q"`},
		{pg(pgtype.ByteaOID, `\x`), `""`},
		{pg(pgtype.TimestamptzOID, "2026-01-02 03:04:05.678+00"), `"2026-01-02T03:04:05.678+00:00"`},
		{pg(pgtype.TimestamptzOID, "2026-01-02 03:04:05-05:30"), `"2026-01-02T03:04:05-05:30"`},
		{pg(pgtype.TimestampOID, "2026-01-02 03:04:05"), `"2026-01-02T03:04:05"`},
		{pg(pgtype.TimestampOID, "infinity"), `"infinity"`},
		{pg(pgtype.TimestampOID, "0044-03-15 00:00:00 BC"), `"0044-03-15 00:00:00 BC"`},
		{pg(pgtype.DateOID, "2026-01-02"), `"2026-01-02"`},
		{pg(pgtype.TimeOID, "03:04:05"), `"03:04:05"`},
		{pg(pgtype.JSONOID, "{ \"a\":\n 1.0 }"), `{"a":1.0}`},
		{pg(pgtype.JSONBOID, `null`), `null`},
		{pg(pgtype.UUIDOID, "00000000-0000-0000-0000-000000000001"), `"00000000-0000-0000-0000-000000000001"`},
		{pg(pgtype.Int4ArrayOID, "{1,2}"), `"{1,2}"`},
		{my("INT", nil), `null`},
		{my("VARCHAR", []byte("")), `""`},
		{my("TINYINT", int64(1)), `1`},
		{my("UNSIGNED INT", int64(4294967295)), `4294967295`},
		{my("BIGINT", int64(-9007199254740993)), `"-9007199254740993"`},
		{my("UNSIGNED BIGINT", int64(5)), `"5"`},
		{my("UNSIGNED BIGINT", []byte("18446744073709551615")), `"18446744073709551615"`},
		{my("DECIMAL", []byte("0.10")), `"0.10"`},
		{my("FLOAT", float32(0.1)), `0.1`},
		{my("DOUBLE", 1e300), `1e+300`},
		{my("BLOB", []byte{0, 255, 16}), `"AP8Q"`},
		{my("BINARY", []byte("a")), `"YQ=="`},
		{my("BIT", []byte{1}), `"AQ=="`},
		{my("TEXT", []byte("a")), `"a"`},
		{my("DATETIME", []byte("2026-01-02 03:04:05.678")), `"2026-01-02T03:04:05.678"`},
		{my("DATETIME", "0000-00-00 00:00:00"), `"0000-00-00T00:00:00"`},
		{my("DATE", "0000-00-00"), `"0000-00-00"`},
		{my("TIME", []byte("-838:59:59")), `"-838:59:59"`},
		{my("YEAR", int64(2026)), `2026`},
		{my("JSON", []byte(`{"a": 1}`)), `{"a":1}`},
	} {
		a := newAnswer(false)
		c.write(a)
		if got := a.line.String(); got != c.want || !json.Valid([]byte(got)) {
			t.Errorf("%d: %s, want %s", i, got, c.want)
		}
	}
	for oid, want := range map[uint32]string{pgtype.Int4OID: "int4", pgtype.TimestamptzOID: "timestamptz", pgtype.TextArrayOID: "text[]", 99999: "oid:99999"} {
		if got := postgresType(oid); got != want {
			t.Errorf("type %d is %s, want %s", oid, got, want)
		}
	}
	if got := mysqlType("UNSIGNED BIGINT"); got != "bigint unsigned" {
		t.Error(got)
	}

	var ps []param
	if err := json.Unmarshal([]byte(`[null, true, 9007199254740993, 1.10, "x", "", {"base64":"AP8="}, {"a": 1}, [1,2], {"base64":"AP8=","b":1}, 18446744073709551615, {"base64":""}, "7"]`), &ps); err != nil {
		t.Fatal(err)
	}
	var asPostgres, asMySQL []string
	for _, p := range ps {
		v, format := p.postgres()
		if v == nil {
			asPostgres = append(asPostgres, "NULL")
		} else {
			asPostgres = append(asPostgres, fmt.Sprintf("%d:%s", format, v))
		}
		asMySQL = append(asMySQL, fmt.Sprintf("%T:%v", p.mysql(), p.mysql()))
	}
	if want := []string{"NULL", "0:true", "0:9007199254740993", "0:1.10", "0:x", "0:", "1:\x00\xff", `0:{"a": 1}`, "0:[1,2]", `0:{"base64":"AP8=","b":1}`, "0:18446744073709551615", "1:", "0:7"}; !slices.Equal(asPostgres, want) {
		t.Errorf("for Postgres: %q", asPostgres)
	}
	if want := []string{"<nil>:<nil>", "bool:true", "int64:9007199254740993", "string:1.10", "string:x", "string:", "[]uint8:[0 255]", `string:{"a": 1}`, "string:[1,2]", `string:{"base64":"AP8=","b":1}`, "uint64:18446744073709551615", "[]uint8:[]", "string:7"}; !slices.Equal(asMySQL, want) {
		t.Errorf("for MySQL: %q", asMySQL)
	}
	onEngines(t, realTypes)
}

// TestSqlOneStatement (edge 4): two statements in one text never run, and the
// database would refuse them too.
func TestSqlOneStatement(t *testing.T) {
	r, f := newFake(t)
	r.q("select 1; drop table t").want(t, 400, "sql_one_statement")
	r.q("select ';' /* ; */ -- ;\n ;").want(t, 200, "")
	if n := f.sessions; n != 1 {
		t.Errorf("%d connections, want none for the refused one", n)
	}
	onEngines(t, func(t *testing.T, r *rig, e *real) {
		r.q("select 1; drop table items").want(t, 400, "sql_one_statement")
		for _, q := range []string{"select 1; select 2", "select 1; commit", "insert into items (id, name) values (1, 'a'); drop table items"} {
			if err := e.raw(q); err == nil {
				t.Errorf("the database took %q", q)
			}
		}
		if n := e.ask("select count(*) from items"); n != "0" {
			t.Errorf("%s rows", n)
		}
	})
}
