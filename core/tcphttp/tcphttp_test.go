package tcphttp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/lu2000luk/kild/core/access"
	"github.com/lu2000luk/kild/core/challenge"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/edge"
	"github.com/lu2000luk/kild/core/router/gate"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

const (
	rid        = "res_pg"
	publicPort = 15432
	token      = "gate-token"
)

type fixture struct {
	t      *testing.T
	ctx    context.Context
	st     store.Store
	cfg    *config.Resolver
	svc    *Service
	acc    *access.Service
	ch     *challenge.Service
	pid    string
	env    string
	srv    *httptest.Server // answers /tcp/<id> as Kild does, everything else as a router's request
	up     net.Listener
	l4     *ingressv1.L4Route
	used   chan int
	dns    atomic.Bool // the wildcard resolves
	member atomic.Bool
	unread atomic.Bool // the policy can't be read
	rules  atomic.Pointer[[]router.Rule]
	state  atomic.Pointer[string] // how the service is
	silent atomic.Int64           // the port that Refused was told of
	xff    atomic.Pointer[string]
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx, dir := context.Background(), t.TempDir()
	master, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	keys, err := secrets.New(master)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.NewResolver(config.NewMemStore(), nil)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Config: cfg, Secrets: keys})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ws := &domain.Workspace{Name: "Team"}
	if err := st.CreateWorkspace(ctx, ws, ""); err != nil {
		t.Fatal(err)
	}
	pr := &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	if err := st.CreateProject(ctx, pr); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, ctx: ctx, st: st, cfg: cfg, pid: pr.ID, used: make(chan int, 64)}
	f.member.Store(true)
	e := &domain.Environment{ProjectID: pr.ID, Name: "production"}
	if err := st.CreateEnvironment(ctx, e, f.doc(nil, publicPort)); err != nil {
		t.Fatal(err)
	}
	f.env = e.ID

	log := slog.New(slog.DiscardHandler)
	f.ch = challenge.New(st, cfg, nil, log)
	f.acc = access.New(st, cfg, log, nil, f.ch.Keys, nil)
	challenge.AccessPages = f.acc.ServeVisit(func(context.Context, string) (string, error) { return f.env, nil })
	f.svc = New(st, cfg, log, Deps{
		Access: func(ctx context.Context, m deploy.RouteMeta, res *domain.Resource) (json.RawMessage, bool) {
			if f.unread.Load() {
				return nil, false
			}
			return f.acc.TCPCheck(ctx, m, res)
		},
		Member: func(context.Context, string, string, string) (bool, error) { return f.member.Load(), nil },
		Keys:   f.ch.Keys,
		Rules: func(context.Context, string, deploy.RouteMeta, *domain.Resource) ([]router.Rule, string) {
			if rs := f.rules.Load(); rs != nil {
				return *rs, `{"v":1,"resource":"` + rid + `"}`
			}
			return nil, ""
		},
		State: func(_ context.Context, m deploy.RouteMeta, port int) string {
			if s := f.state.Load(); s != nil && m.ResourceID == rid && port == publicPort {
				return *s
			}
			return ""
		},
		Refused:  func(_ string, port int) { f.silent.Store(int64(port)) },
		Pages:    f.ch.ServeVisit,
		Core:     func() (string, string) { return "127.0.0.1:9", token },
		Reserved: func() string { return "/.kild" },
		Chain: func(_ context.Context, pid, env string) config.Chain {
			return edge.ChainEnv(ws.ID, pid, env)
		},
		Used: func(_ *Address, _ string, _ Conn, _ time.Duration, code int, _ string) { f.used <- code },
		Lookup: func(context.Context, string) ([]string, error) {
			if f.dns.Load() {
				return []string{"203.0.113.1"}, nil
			}
			return nil, errors.New("no such host")
		},
	})
	f.up = listen(t, func(c net.Conn) { // echoes until the client ends its side, then says bye
		_, _ = io.Copy(c, c)
		_, _ = c.Write([]byte("bye"))
	})
	f.l4 = &ingressv1.L4Route{Id: rid + ":tcp:15432", Protocol: "tcp", Port: publicPort, ResourceId: rid,
		Endpoints: []*ingressv1.Endpoint{{Address: f.up.Addr().String(), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, DeploymentId: "dep_1"}}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rest, ok := strings.CutPrefix(r.URL.Path, PathPrefix); ok {
			id, _, _ := strings.Cut(rest, "/")
			f.svc.Serve(w, r, Visit{ID: id, Base: PathPrefix + id, Path: strings.TrimPrefix(r.URL.Path, PathPrefix+id), ClientIP: "198.51.100.7"})
			return
		}
		r.Header.Set(gate.HeaderTCPAddress, r.Header.Get("X-Test-Id"))
		xff := "198.51.100.7"
		if p := f.xff.Load(); p != nil {
			xff = *p
		}
		r.Header.Set("X-Forwarded-For", xff)
		f.svc.ServeRouter(w, r)
	}))
	t.Cleanup(f.srv.Close)
	f.sync()
	return f
}

func (f *fixture) doc(p *access.Policy, port int) *domain.Document {
	cfg := map[string]any{"domains": []map[string]any{{"kind": "tcp", "port": 5432, "publicPort": port}}}
	if p != nil {
		cfg["access"] = p
	}
	spec, _ := json.Marshal(map[string]any{"source": map[string]string{"image": "postgres:17"}, "config": cfg})
	return &domain.Document{SchemaVersion: 1, Resources: map[string]*domain.Resource{rid: {Kind: domain.KindService, Name: "Postgres", Spec: spec}}}
}

func (f *fixture) commit(doc *domain.Document) {
	f.t.Helper()
	head, err := f.st.GetRevision(f.ctx, f.env, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.st.AppendRevision(f.ctx, f.env, head.Number, doc, "test"); err != nil {
		f.t.Fatal(err)
	}
	f.acc.Invalidate()
}

func (f *fixture) policy(p *access.Policy) { f.commit(f.doc(p, publicPort)) }

func (f *fixture) set(key string, v any) {
	f.t.Helper()
	if err := f.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""); err != nil {
		f.t.Fatal(err)
	}
}

// sync is a route table being built and given to the routers.
func (f *fixture) sync() map[string]*ingressv1.RouteSnapshot {
	tables := map[string]*ingressv1.RouteSnapshot{"n-caddy": {}}
	if f.l4 != nil {
		tables["n-caddy"].L4Routes = []*ingressv1.L4Route{f.l4}
	}
	meta := map[string]deploy.RouteMeta{rid: {ProjectID: f.pid, EnvironmentID: f.env, ResourceID: rid}}
	f.svc.Routes(f.ctx, tables, meta)
	f.svc.Synced(f.ctx, tables, meta)
	return tables
}

func (f *fixture) input() CreateInput {
	rev, err := f.st.GetRevision(f.ctx, f.env, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	return CreateInput{ProjectID: f.pid, EnvironmentID: f.env, ResourceID: rid, Name: "Postgres", Resource: rev.Document.Resources[rid], PublicPort: publicPort,
		Router: "n-caddy", Base: "apps.example.com", Actor: "usr_1", Chain: config.Instance}
}

func (f *fixture) create() *Address {
	f.t.Helper()
	a, err := f.svc.Create(f.ctx, f.input())
	if err != nil {
		f.t.Fatal(err)
	}
	return a
}

func (f *fixture) dial(path string, h http.Header) (*websocket.Conn, *http.Response, error) {
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	c, res, err := websocket.Dial(ctx, f.srv.URL+path, &websocket.DialOptions{HTTPHeader: h, Subprotocols: []string{Subprotocol}})
	if err == nil {
		c.SetReadLimit(maxMessage)
		f.t.Cleanup(func() { _ = c.CloseNow() })
	}
	return c, res, err
}

func (f *fixture) open(a *Address, h http.Header) *websocket.Conn {
	f.t.Helper()
	c, res, err := f.dial("/tcp/"+a.ID, h)
	if err != nil {
		body := ""
		if res != nil && res.Body != nil {
			b, _ := io.ReadAll(res.Body)
			body = string(b)
		}
		f.t.Fatalf("open: %v %s", err, body)
	}
	return c
}

// refused dials and returns the problem document.
func (f *fixture) refused(path string, h http.Header) (int, string, string) {
	f.t.Helper()
	_, res, err := f.dial(path, h)
	if err == nil {
		f.t.Fatal("the connection was let in")
	}
	if res == nil {
		f.t.Fatal(err)
	}
	var p struct{ Code, Title, Detail string }
	b, _ := io.ReadAll(res.Body)
	if json.Unmarshal(b, &p) != nil || p.Title == "" || p.Detail == "" {
		f.t.Fatalf("not a problem document: %s", b)
	}
	return res.StatusCode, p.Code, p.Detail
}

func bearer(tok string) http.Header { return http.Header{"Authorization": {"Bearer " + tok}} }

func listen(t *testing.T, h func(net.Conn)) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				h(c)
			}()
		}
	}()
	return l
}

func send(t *testing.T, c *websocket.Conn, m []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageBinary, m); err != nil {
		t.Fatal(err)
	}
}

// drain reads until the close: the payload bytes, whether an end marker
// came, the close code and its reason.
func drain(t *testing.T, c *websocket.Conn) ([]byte, bool, websocket.StatusCode, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var out []byte
	end := false
	for {
		_, m, err := c.Read(ctx)
		if err != nil {
			var ce websocket.CloseError
			if !errors.As(err, &ce) {
				t.Fatalf("closed without a close frame: %v", err)
			}
			return out, end, ce.Code, ce.Reason
		}
		typ, p, err := decode(m)
		if err != nil {
			t.Fatalf("message %x: %v", m, err)
		}
		if typ == msgEnd {
			end = true
		} else {
			out = append(out, p...)
		}
	}
}

func readOne(t *testing.T, c *websocket.Conn) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, m, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, p, err := decode(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(p)
}

func wantClose(t *testing.T, c *websocket.Conn, want websocket.StatusCode) string {
	t.Helper()
	_, _, code, reason := drain(t, c)
	if code != want {
		t.Fatalf("closed with %d %q, want %d", code, reason, want)
	}
	return reason
}

// ---- the wire ----

func TestProtocolFixtures(t *testing.T) {
	raw, err := os.ReadFile("../../tools/kild-tcp/testdata/protocol.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Subprotocol string
		MaxMessage  int
		Messages    []struct{ Name, Hex, Type, Payload string }
		Invalid     []struct{ Name, Hex string }
		CloseCodes  map[string]int
		Refusals    map[string]int
	}
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	if fx.Subprotocol != Subprotocol || fx.MaxMessage != maxMessage {
		t.Errorf("subprotocol %s, max message %d", fx.Subprotocol, fx.MaxMessage)
	}
	for _, m := range fx.Messages {
		b, _ := hex.DecodeString(m.Hex)
		typ, p, err := decode(b)
		if err != nil || (typ == msgEnd) != (m.Type == "end") || hex.EncodeToString(p) != m.Payload {
			t.Errorf("%s: %x %x %v", m.Name, typ, p, err)
		}
	}
	for _, m := range fx.Invalid {
		b, _ := hex.DecodeString(m.Hex)
		if _, _, err := decode(b); err == nil {
			t.Errorf("%s was accepted", m.Name)
		}
	}
	for name, code := range map[string]websocket.StatusCode{"done": CloseDone, "restarting": CloseRestarting, "access_denied": CloseAccess, "target_down": CloseTarget, "address_disabled": CloseDisabled, "idle_timeout": CloseIdle} {
		if fx.CloseCodes[name] != int(code) {
			t.Errorf("close code %s: %d, fixture %d", name, code, fx.CloseCodes[name])
		}
	}
	if len(fx.CloseCodes) != 6 {
		t.Errorf("the fixture has %d close codes", len(fx.CloseCodes))
	}
	for name, status := range map[string]int{codeSignIn: 401, codeDenied: 403, codeBrowser: 403, codeNotFound: 404, codeDisabled: 410, codeUpgrade: 426, codeTooMany: 429, codeTarget: 503} {
		if fx.Refusals[name] != status {
			t.Errorf("refusal %s: %d, fixture %d", name, status, fx.Refusals[name])
		}
	}
	if got := closeReason(strings.Repeat("é", 80)); len(got) > 123 || strings.ContainsRune(got, '\uFFFD') {
		t.Errorf("close reason cut inside a letter: %q", got)
	}
}

func TestCarriesBothWaysAndHalfCloses(t *testing.T) {
	f := newFixture(t)
	a := f.create()
	c := f.open(a, nil)
	big := make([]byte, 3<<20)
	_, _ = rand.Read(big)
	go func() { // its own goroutine: the echo fills the way back meanwhile
		for off := 0; off < len(big); off += 32 << 10 {
			_ = c.Write(context.Background(), websocket.MessageBinary, append([]byte{msgData}, big[off:off+32<<10]...))
		}
		_ = c.Write(context.Background(), websocket.MessageBinary, []byte{msgEnd})
	}()
	got, end, code, _ := drain(t, c)
	if !end || code != CloseDone || !bytes.Equal(got, append(bytes.Clone(big), "bye"...)) {
		t.Fatalf("got %d bytes, end %v, code %d", len(got), end, code)
	}
	if code := <-f.used; code != int(CloseDone) {
		t.Errorf("logged as %d", code)
	}
	now, _ := f.svc.Get(f.ctx, a.ID)
	if now.BytesIn != int64(len(big)) || now.BytesOut != int64(len(big)+3) || now.Connections != 1 || now.LastUsedBy != "198.51.100.7" || now.LastUsedAt == nil {
		t.Errorf("usage before it is written: %+v", now)
	}
	f.svc.flush(f.ctx)
	stored, err := get(f.ctx, f.st, a.ID)
	if err != nil || stored.BytesIn != int64(len(big)) || stored.Connections != 1 {
		t.Errorf("usage in the store: %+v %v", stored, err)
	}
	if again, _ := f.svc.Get(f.ctx, a.ID); again.BytesIn != stored.BytesIn {
		t.Errorf("counted twice: %+v", again)
	}
}

func TestUsageOfAnOpenConnectionIsCountedOnce(t *testing.T) {
	f := newFixture(t)
	a := f.create()
	c := f.open(a, nil)
	send(t, c, []byte("\x00hello"))
	if readOne(t, c) != "hello" {
		t.Fatal("no echo")
	}
	f.svc.flush(f.ctx)
	send(t, c, []byte("\x00again"))
	if readOne(t, c) != "again" {
		t.Fatal("no echo")
	}
	// What came in is counted once it is passed on, and the echo can be quicker.
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if o := f.svc.Open(a.ID); len(o) == 1 && o[0].BytesIn == 10 {
			break
		}
	}
	if now, _ := f.svc.Get(f.ctx, a.ID); now.BytesIn != 10 || now.Connections != 1 {
		t.Errorf("half written: %+v", now)
	}
	if o := f.svc.Open(a.ID); len(o) != 1 || o[0].BytesIn != 10 || o[0].IP != "198.51.100.7" {
		t.Errorf("open: %+v", o)
	}
	send(t, c, []byte{msgEnd})
	wantClose(t, c, CloseDone)
	<-f.used
	f.svc.flush(f.ctx)
	if now, _ := f.svc.Get(f.ctx, a.ID); now.BytesIn != 10 || now.BytesOut != 13 || now.Connections != 1 {
		t.Errorf("after: %+v", now)
	}
}

func TestManyConnectionsAreOneLiveUpdate(t *testing.T) {
	f := newFixture(t)
	a := f.create()
	f.set("tcp_http.live_interval", 300)
	told := make(chan string, 64)
	f.svc.d.Changed = func(_, id string) { told <- id }
	var open []*websocket.Conn
	for range 5 {
		open = append(open, f.open(a, nil))
	}
	if id := <-told; id != a.ID || len(f.svc.Open(a.ID)) != 5 {
		t.Errorf("told of %q with %d open", id, len(f.svc.Open(a.ID)))
	}
	for _, c := range open {
		send(t, c, []byte{msgEnd})
		wantClose(t, c, CloseDone)
	}
	<-told
	for len(f.svc.Open(a.ID)) > 0 { // the last one may be leaving still
		<-told
	}
	if n := len(told); n > 1 {
		t.Errorf("%d more updates", n)
	}
}

func TestBadMessagesEndTheConnection(t *testing.T) {
	f := newFixture(t)
	a := f.create()
	for name, m := range map[string][]byte{"unknown type": {0x02, 1}, "end with a payload": {0x01, 0}, "empty": {}} {
		c := f.open(a, nil)
		send(t, c, m)
		if _, _, code, _ := drain(t, c); code != websocket.StatusProtocolError {
			t.Errorf("%s: %d", name, code)
		}
	}
	c := f.open(a, nil)
	_ = c.Write(f.ctx, websocket.MessageText, []byte("\x00hi"))
	wantClose(t, c, websocket.StatusProtocolError)
	c = f.open(a, nil)
	send(t, c, []byte{msgEnd})
	send(t, c, []byte("\x00late"))
	if _, _, code, _ := drain(t, c); code != websocket.StatusProtocolError && code != CloseDone { // the echo's bye may win
		t.Errorf("data after the end: %d", code)
	}
}

func TestIdleConnectionsClose(t *testing.T) {
	f := newFixture(t)
	f.set("tcp_http.idle_timeout", 300)
	f.set("tcp_http.ping_interval", 1000)
	c := f.open(f.create(), nil)
	if r := wantClose(t, c, CloseIdle); !strings.Contains(r, "tcp_http.idle_timeout") {
		t.Errorf("reason %q", r)
	}
}

func TestRestartClosesWithCode(t *testing.T) {
	f := newFixture(t)
	a := f.create()
	c := f.open(a, nil)
	send(t, c, []byte("\x00hello"))
	readOne(t, c)
	ctx, stop := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { f.svc.Run(ctx); close(done) }()
	stop()
	wantClose(t, c, CloseRestarting)
	<-done
	if s, _ := get(f.ctx, f.st, a.ID); s.BytesIn != 5 {
		t.Errorf("usage lost on shutdown: %+v", s)
	}
	if st, code, _ := f.refused("/tcp/"+a.ID, nil); st != 503 || code != codeTarget {
		t.Errorf("while stopping: %d %s", st, code)
	}
}

// ---- how the service is ----

// TestServiceStates: the info document says how the service is and what helps,
// to who may connect only, in the states the Rust client knows; a refused
// connection says it too, and older clients get what they always got.
func TestServiceStates(t *testing.T) {
	raw, err := os.ReadFile("../../tools/kild-tcp/testdata/protocol.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct{ States map[string]bool }
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	ours := []string{StateRunning, StateStarting, StateNotListening, StateAsleep, StateWaking, StateDeploying, StateNoReplica, StatePaused, StateFailed, StateCrashed, StateStopped}
	if len(ours) != len(fx.States) {
		t.Errorf("%d states here, %d in the fixtures", len(ours), len(fx.States))
	}
	f := newFixture(t)
	a := f.create()
	read := func(h http.Header) (out Info) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, f.srv.URL+"/tcp/"+a.ID, nil)
		if h != nil {
			req.Header = h.Clone()
		}
		req.Header.Set("Accept", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if in := read(nil); in.State != "" || in.Title != "" {
		t.Errorf("nobody can say, and it says %+v", in)
	}
	for _, s := range ours {
		f.state.Store(&s)
		up, known := fx.States[s]
		in := read(nil)
		if !known || in.State != s || (in.Title == "") != up || (in.Detail == "") != up || in.Port != 5432 {
			t.Errorf("%s: %+v, takes connections: %v (in the fixtures: %v)", s, in, up, known)
		}
	}

	// Nothing is behind the port: refused before the upgrade, with the reason.
	eps := f.l4.Endpoints
	f.l4.Endpoints = nil
	f.sync()
	crashed := StateCrashed
	f.state.Store(&crashed)
	if st, code, detail := f.refused("/tcp/"+a.ID, nil); st != 503 || code != codeTarget || !strings.Contains(detail, "ended by itself") {
		t.Errorf("crashed: %d %s %s", st, code, detail)
	}
	f.state.Store(nil)
	if st, code, detail := f.refused("/tcp/"+a.ID, nil); st != 503 || code != codeTarget || !strings.Contains(detail, "15432") {
		t.Errorf("unknown: %d %s %s", st, code, detail)
	}

	// Its process runs and nothing listens: the engine hears of it, the client why.
	gone := listen(t, func(net.Conn) {})
	_, port, _ := net.SplitHostPort(gone.Addr().String())
	_ = gone.Close()
	f.l4.Endpoints = []*ingressv1.Endpoint{{Address: "127.0.0.1:" + port, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, DeploymentId: "dep_1"}}
	f.sync()
	starting := StateStarting
	f.state.Store(&starting)
	if r := wantClose(t, f.open(a, nil), CloseTarget); !strings.Contains(r, "is starting") || strings.Contains(r, "…") {
		t.Errorf("reason %q", r)
	}
	if got := strconv.FormatInt(f.silent.Load(), 10); got != port {
		t.Errorf("the engine was told of port %s, want %s", got, port)
	}
	f.l4.Endpoints = eps
	f.sync()

	// Nor is it said to a client that the service's rules keep out; and a look counts against no rate limit.
	f.rules.Store(&[]router.Rule{{ID: "r1", Then: router.Action{Type: "block"}}})
	if in := read(nil); in.State != "" || in.Title != "" || in.Port != 5432 {
		t.Errorf("a blocked client learns %+v", in)
	}
	f.rules.Store(&[]router.Rule{{ID: "r1", Then: router.Action{Type: "rate_limit", Rate: 1, Per: "hour", Burst: 1}}})
	for range 3 {
		if in := read(nil); in.State != StateStarting {
			t.Errorf("a look was counted: %+v", in)
		}
	}
	f.rules.Store(nil)

	// Behind a sign-in it is said to nobody who is not let in.
	f.policy(&access.Policy{Protected: true, Methods: access.Methods{Tokens: true}})
	if in := read(bearer("kat_wrong")); !in.SignIn || in.State != "" || in.Title != "" {
		t.Errorf("a stranger learns %+v", in)
	}
	_, tok, err := f.acc.CreateToken(f.ctx, f.st, f.pid, rid, "ci", "usr_1", config.Instance)
	if err != nil {
		t.Fatal(err)
	}
	if in := read(bearer(tok)); !in.SignIn || in.State != StateStarting || in.Detail == "" {
		t.Errorf("who may connect learns %+v", in)
	}
}

// ---- the service's side ----

func TestServiceSide(t *testing.T) {
	f := newFixture(t)
	a := f.create()
	dead := "127.0.0.1:1"

	f.l4.Endpoints = []*ingressv1.Endpoint{{Address: dead, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE}}
	f.set("tcp_http.dial_timeout", 3000)
	f.sync()
	if r := wantClose(t, f.open(a, nil), CloseTarget); !strings.Contains(r, "does not answer") {
		t.Errorf("reason %q", r)
	}

	// A replica that is down is passed over, a draining one never picked.
	f.l4.Endpoints = []*ingressv1.Endpoint{{Address: dead, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE}, {Address: dead, State: ingressv1.EndpointState_ENDPOINT_STATE_DRAINING},
		{Address: f.up.Addr().String(), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE}}
	f.sync()
	for range 2 {
		c := f.open(a, nil)
		send(t, c, []byte("\x00x"))
		if readOne(t, c) != "x" {
			t.Fatal("no echo")
		}
	}

	// A sleeping service whose wake-up failed: the activator closes at once.
	asleep := listen(t, func(net.Conn) {})
	f.l4.Endpoints = []*ingressv1.Endpoint{{Address: asleep.Addr().String(), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR}}
	f.sync()
	if r := wantClose(t, f.open(a, nil), CloseTarget); !strings.Contains(r, "asleep") {
		t.Errorf("reason %q", r)
	}

	// proxy_protocol: the service learns the client's address.
	head := make(chan []byte, 1)
	pp := listen(t, func(c net.Conn) {
		b := make([]byte, 28)
		_, _ = io.ReadFull(c, b)
		head <- b
	})
	f.l4.Endpoints, f.l4.ProxyProtocol = []*ingressv1.Endpoint{{Address: pp.Addr().String(), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE}}, true
	f.sync()
	f.open(a, nil)
	if b := <-head; !bytes.Equal(b[:14], []byte("\r\n\r\n\x00\r\nQUIT\n\x21\x11")) || !net.IP(b[16:20]).Equal(net.ParseIP("198.51.100.7")) {
		t.Errorf("PROXY header %x", b)
	}

	// Nothing deployed: refused before the upgrade.
	f.l4 = nil
	f.sync()
	if st, code, _ := f.refused("/tcp/"+a.ID, nil); st != 503 || code != codeTarget {
		t.Errorf("no deployment: %d %s", st, code)
	}
}

func TestStartingIsNotTheServicesFault(t *testing.T) {
	f := newFixture(t)
	a := f.create()
	f.svc.built, f.svc.targets = false, map[portKey]*target{}
	if st, code, detail := f.refused("/tcp/"+a.ID, nil); st != 503 || code != codeTarget || !strings.Contains(detail, "few seconds") {
		t.Errorf("%d %s %s", st, code, detail)
	}
}

// ---- refusals ----

func TestRefusals(t *testing.T) {
	f := newFixture(t)
	a := f.create()
	at := "/tcp/" + a.ID
	check := func(name, path string, h http.Header, status int, code string) {
		t.Helper()
		if st, got, _ := f.refused(path, h); st != status || got != code {
			t.Errorf("%s: %d %s, want %d %s", name, st, got, status, code)
		}
	}
	check("a web page", at, http.Header{"Origin": {f.srv.URL}}, 403, codeBrowser)
	check("unknown", "/tcp/nope-12345678", nil, 404, codeNotFound)
	check("a path under it", at+"/x", nil, 404, codeNotFound)
	check("unknown on a host", "/", http.Header{"X-Test-Id": {"nope"}}, 404, codeNotFound)

	f.rules.Store(&[]router.Rule{{ID: "r1", When: &router.Cond{Field: "ip", Op: "cidr", Values: []string{"198.51.100.0/24"}}, Then: router.Action{Type: "block"}}})
	check("a blocked address", at, nil, 403, codeDenied)
	f.rules.Store(&[]router.Rule{{ID: "r1", Then: router.Action{Type: "challenge"}}})
	check("a challenge", at, nil, 403, codeDenied)
	f.rules.Store(&[]router.Rule{{ID: "r1", Then: router.Action{Type: "rate_limit", Rate: 1, Per: "hour", Burst: 1}}})
	f.open(a, nil)
	check("over the rate limit", at, nil, 429, codeTooMany)
	c, _, err := f.dial("/", http.Header{"X-Test-Id": {a.ID}}) // the router ran its rules already
	if err != nil {
		t.Errorf("through the router: %v", err)
	} else {
		_ = c.CloseNow()
	}
	f.rules.Store(nil)

	f.set("tcp_http.enabled", false)
	check("switched off for the environment", at, nil, 410, codeDisabled)
	f.set("tcp_http.enabled", true)
	off := true
	if _, _, err := f.svc.Update(f.ctx, a.ID, Change{Disabled: &off}); err != nil {
		t.Fatal(err)
	}
	check("switched off", at, nil, 410, codeDisabled)

	b := f.create()
	f.set("tcp_http.max_connections", 1)
	first := f.open(b, nil)
	check("too many", "/tcp/"+b.ID, nil, 429, codeTooMany)
	_ = first.CloseNow()
	<-f.used
	for len(f.svc.Open(b.ID)) > 0 { // the slot is free once the splice noticed
		time.Sleep(10 * time.Millisecond)
	}
	f.open(b, nil)

	// Without an upgrade.
	get := func(accept, ua, proto string) (*http.Response, string) {
		r, _ := http.NewRequest(http.MethodGet, f.srv.URL+"/tcp/"+b.ID, nil)
		r.Header.Set("Accept", accept)
		r.Header.Set("User-Agent", ua)
		if proto != "" {
			r.Header.Set("Sec-WebSocket-Protocol", proto)
		}
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		body, _ := io.ReadAll(res.Body)
		return res, string(body)
	}
	if res, body := get("*/*", "kild-tcp/1", Subprotocol); res.StatusCode != 426 || !strings.Contains(body, codeUpgrade) || !strings.Contains(body, "proxy") {
		t.Errorf("a stripped Upgrade: %d %s", res.StatusCode, body)
	}
	if res, body := get("text/html", "Mozilla/5.0 Firefox/140", ""); res.StatusCode != 200 || !strings.Contains(body, "kild-tcp "+f.srv.URL+"/tcp/"+b.ID) || res.Header.Get("X-Frame-Options") != "DENY" {
		t.Errorf("a browser: %d, a page of %d bytes", res.StatusCode, len(body))
	}
	if res, body := get("application/json", "kild-tcp/1", ""); res.StatusCode != 200 || !strings.Contains(body, `"port":5432`) || !strings.Contains(body, `"signIn":false`) || !strings.Contains(body, `"name":"Postgres"`) {
		t.Errorf("info: %d %s", res.StatusCode, body)
	}
}

// ---- access ----

func TestAccessPolicy(t *testing.T) {
	f := newFixture(t)
	a := f.create()
	// Paths, hosts and bypass are about web pages: a protected service's TCP
	// address is protected whole.
	pol := &access.Policy{Protected: true, Hosts: []string{"app.example.com"}, Paths: []string{"/admin"}, Bypass: []string{"/*"}, Methods: access.Methods{Tokens: true, Addresses: []string{"203.0.113.0/24"}}}
	f.policy(pol)
	at := "/tcp/" + a.ID
	if st, code, _ := f.refused(at, nil); st != 401 || code != codeSignIn {
		t.Errorf("nobody: %d %s", st, code)
	}
	if st, _, d := f.refused(at, bearer("kat_wrong")); st != 401 || !strings.Contains(d, "machine token") {
		t.Errorf("a wrong token: %d %s", st, d)
	}
	entry, tok, err := f.acc.CreateToken(f.ctx, f.st, f.pid, rid, "ci", "usr_1", config.Instance)
	if err != nil {
		t.Fatal(err)
	}
	c := f.open(a, bearer(tok))
	if o := f.svc.Open(a.ID); len(o) != 1 || o[0].Who != "ci" {
		t.Errorf("who: %+v", o)
	}
	f.sync()
	send(t, c, []byte("\x00still"))
	if readOne(t, c) != "still" {
		t.Fatal("a route table closed a connection that may stay")
	}

	// What can't be read closes nothing, and lets nobody in.
	f.unread.Store(true)
	f.sync()
	send(t, c, []byte("\x00still"))
	readOne(t, c)
	if st, code, _ := f.refused(at, bearer(tok)); st != 503 || code != "unavailable" {
		t.Errorf("policy unread: %d %s", st, code)
	}
	f.unread.Store(false)

	if _, err := f.acc.DeleteToken(f.ctx, f.st, f.pid, rid, entry.ID); err != nil {
		t.Fatal(err)
	}
	f.sync()
	wantClose(t, c, CloseAccess)

	// A client can write the first X-Forwarded-For entries, not the last.
	h := http.Header{"X-Test-Id": {a.ID}}
	spoof := "203.0.113.5, 198.51.100.7"
	f.xff.Store(&spoof)
	if st, _, _ := f.refused("/", h); st != 401 {
		t.Errorf("a forged address got in: %d", st)
	}
	office := "1.2.3.4, 203.0.113.5"
	f.xff.Store(&office)
	c, _, err = f.dial("/", h)
	if err != nil {
		t.Fatalf("an allowed network: %v", err)
	}
	// The policy is dropped to no way in: the connection ends.
	f.policy(&access.Policy{Protected: true})
	f.sync()
	wantClose(t, c, CloseAccess)
}

// browser signs in to a protected service with its password and answers the
// device page.
func (f *fixture) browser(t *testing.T, page, password, answer string) string {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar}
	hidden := func(body, name string) string {
		m := regexp.MustCompile(`name="` + name + `" value="([^"]*)"`).FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("no field %s in the page", name)
		}
		return strings.ReplaceAll(m[1], "&amp;", "&")
	}
	do := func(res *http.Response, err error) (string, string) {
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		return string(b), res.Request.URL.Path
	}
	body, at := do(hc.Get(page))
	if !strings.HasSuffix(at, "/access/login") {
		t.Fatalf("a stranger got %s", at)
	}
	body, at = do(hc.PostForm(f.srv.URL+strings.TrimSuffix(at, "login")+"password", url.Values{"form": {hidden(body, "form")}, "rd": {hidden(body, "rd")}, "password": {password}}))
	if !strings.HasSuffix(at, "/access/tcp/authorize") || !strings.Contains(body, "laptop") || !strings.Contains(body, "Allow") {
		t.Fatalf("after signing in: %s, a page of %d bytes", at, len(body))
	}
	body, _ = do(hc.PostForm(page, url.Values{"form": {hidden(body, "form")}, "code": {hidden(body, "code")}, "answer": {answer}}))
	return body
}

func (f *fixture) form(t *testing.T, path string, v url.Values) (int, map[string]any) {
	t.Helper()
	res, err := http.PostForm(f.srv.URL+path, v)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out map[string]any
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, out
}

func TestDeviceSignIn(t *testing.T) {
	f := newFixture(t)
	a := f.create()
	base := "/tcp/" + a.ID + "/.kild/access/tcp/"
	if _, out := f.form(t, base+"device", url.Values{}); out["error"] != "not_needed" {
		t.Errorf("a public service: %v", out)
	}
	f.policy(&access.Policy{Protected: true, Methods: access.Methods{Tokens: true}})
	if _, out := f.form(t, base+"device", url.Values{}); out["error"] != "unauthorized_client" {
		t.Errorf("only machine tokens: %v", out)
	}
	f.policy(&access.Policy{Protected: true, Methods: access.Methods{Password: true}})
	if err := f.acc.SetPassword(f.ctx, f.st, f.pid, rid, "correct horse"); err != nil {
		t.Fatal(err)
	}
	f.acc.Invalidate()

	start := func() (string, string) {
		st, out := f.form(t, base+"device", url.Values{"client_id": {"kild-tcp"}, "name": {"laptop"}, "os": {"linux"}})
		if st != 200 || !regexp.MustCompile(`^[B-Z]{4}-[B-Z]{4}$`).MatchString(out["user_code"].(string)) {
			t.Fatalf("start: %d %v", st, out)
		}
		return out["device_code"].(string), out["verification_uri_complete"].(string)
	}
	ask := func(code string) (int, map[string]any) {
		return f.form(t, base+"token", url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "device_code": {code}})
	}
	now := time.Now()
	f.acc.SetNow(func() time.Time { return now })
	code, page := start()
	if st, out := ask(code); st != 400 || out["error"] != "slow_down" {
		t.Errorf("asked at once: %d %v", st, out)
	}
	now = now.Add(20 * time.Second)
	if st, out := ask(code); st != 400 || out["error"] != "authorization_pending" {
		t.Errorf("waiting: %d %v", st, out)
	}
	if body := f.browser(t, page, "correct horse", "allow"); !strings.Contains(body, "close this tab") {
		t.Fatal("allowed, but the page says something else")
	}
	now = now.Add(20 * time.Second)
	st, out := ask(code)
	tok, _ := out["access_token"].(string)
	if st != 200 || tok == "" || out["token_type"] != "Bearer" {
		t.Fatalf("token: %d %v", st, out)
	}
	if _, again := ask(code); again["error"] != "expired_token" {
		t.Errorf("used twice: %v", again)
	}
	c := f.open(a, bearer(tok))
	// The session opens TCP addresses, not the website.
	if s, why := gate.SessionOf(mustKeys(t, f), &gate.AccessConfig{Scope: rid}, http.Header{"Cookie": {gate.AccessCookie + "=" + tok}}, now); why == "" {
		t.Errorf("the token opens the website: %+v", s)
	}
	// A run-out session ends no open connection, and opens no new one.
	f.svc.Now = func() time.Time { return time.Now().Add(48 * time.Hour) }
	f.sync()
	send(t, c, []byte("\x00on"))
	if readOne(t, c) != "on" {
		t.Fatal("cut off by its session's age")
	}
	if st, _, _ := f.refused("/tcp/"+a.ID, bearer(tok)); st != 401 {
		t.Errorf("an old session: %d", st)
	}
	f.svc.Now = time.Now
	if err := f.acc.SignOutAll(f.ctx, f.st, f.pid, rid); err != nil {
		t.Fatal(err)
	}
	f.sync()
	wantClose(t, c, CloseAccess)

	now = now.Add(2 * time.Second) // signing everyone out covers its own second
	code, page = start()
	if body := f.browser(t, page, "correct horse", "deny"); !strings.Contains(body, "Denied") {
		t.Error("denied, but the page says something else")
	}
	if _, out := ask(code); out["error"] != "access_denied" {
		t.Errorf("after Deny: %v", out)
	}
	code, _ = start()
	now = now.Add(time.Hour)
	if _, out := ask(code); out["error"] != "expired_token" {
		t.Errorf("an hour later: %v", out)
	}
}

func mustKeys(t *testing.T, f *fixture) []gate.Key {
	t.Helper()
	keys, err := f.ch.Keys(f.ctx, []string{f.pid})
	if err != nil {
		t.Fatal(err)
	}
	return keys[f.pid]
}

func TestLeavingTheProjectEndsConnections(t *testing.T) {
	f := newFixture(t)
	a := f.create()
	pol := &access.Policy{Protected: true, Methods: access.Methods{Kild: &access.AllowMethod{}}}
	f.policy(pol)
	now := time.Now()
	sess := gate.Session{Scope: access.TCPScope(rid), Policy: pol.Hash(0), Subject: "usr_ana", Email: "ana@example.com", Method: "kild", Issued: now.Unix()}
	h := bearer(gate.Sign(mustKeys(t, f)[0], sess.String(), now.Add(time.Hour)))
	c := f.open(a, h)
	if o := f.svc.Open(a.ID); len(o) != 1 || o[0].Who != "ana@example.com" {
		t.Errorf("who: %+v", o)
	}
	// Someone else joined: nobody is signed out.
	if err := f.acc.MembersChanged(f.ctx, f.pid); err != nil {
		t.Fatal(err)
	}
	f.sync()
	send(t, c, []byte("\x00on"))
	readOne(t, c)
	f.member.Store(false)
	f.sync()
	wantClose(t, c, CloseAccess)
	if st, code, _ := f.refused("/tcp/"+a.ID, h); st != 403 || code != codeDenied {
		t.Errorf("after leaving: %d %s", st, code)
	}
}

func TestSwitchingOffAndRevokingCloseAtOnce(t *testing.T) {
	f := newFixture(t)
	a := f.create()
	c := f.open(a, nil)
	off, on, note := true, false, " for Ana "
	before, after, err := f.svc.Update(f.ctx, a.ID, Change{Disabled: &off, Note: &note})
	if err != nil || before.Disabled || !after.Disabled || after.Note != "for Ana" {
		t.Fatalf("%+v %+v %v", before, after, err)
	}
	wantClose(t, c, CloseDisabled)
	if _, _, err := f.svc.Update(f.ctx, a.ID, Change{Disabled: &on}); err != nil {
		t.Fatal(err)
	}
	c = f.open(a, nil)
	if _, err := f.svc.Revoke(f.ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	wantClose(t, c, CloseDisabled)
	<-f.used
	<-f.used
	f.svc.flush(f.ctx) // must not bring it back
	if _, err := get(f.ctx, f.st, a.ID); err == nil {
		t.Error("the revoked address is stored again")
	}

	// Without tcphttp's Update, a route table notices (another process, a restore).
	b := f.create()
	c = f.open(b, nil)
	_ = f.st.DeleteRecord(f.ctx, Kind, b.ID)
	f.sync()
	wantClose(t, c, CloseDisabled)
	b = f.create()
	c = f.open(b, nil)
	f.commit(f.doc(nil, 16000)) // the port was changed
	f.l4 = nil
	f.sync()
	wantClose(t, c, CloseTarget)
}

// ---- records ----

func TestCreate(t *testing.T) {
	f := newFixture(t)
	code := func(in CreateInput) string {
		t.Helper()
		_, err := f.svc.Create(f.ctx, in)
		var p *Problem
		if !errors.As(err, &p) || p.Detail == "" {
			t.Fatalf("want a problem, got %v", err)
		}
		return p.Code
	}
	in := f.input()
	in.PublicPort = 1
	if c := code(in); c != "no_such_port" {
		t.Error(c)
	}
	in = f.input()
	in.Note = strings.Repeat("x", 201)
	if c := code(in); c != "invalid" {
		t.Error(c)
	}
	in = f.input()
	in.Form = FormHost
	in.Base = ""
	if c := code(in); c != "no_host" {
		t.Error(c)
	}

	a := f.create() // no wildcard
	if a.Form != FormPath || a.Host != "" || !strings.Contains(a.Why, "wildcard") || a.Port != 5432 || !regexp.MustCompile(`^postgres-[a-z2-7]{8}$`).MatchString(a.ID) {
		t.Errorf("path form: %+v", a)
	}
	if u := a.URL("https://kild.example.com/"); u != "https://kild.example.com/tcp/"+a.ID {
		t.Error(u)
	}
	f.dns.Store(true)
	for base, form := range map[string]string{"apps.example.com": FormHost, "localhost": FormPath, "x.localhost": FormPath, "": FormPath} {
		in := f.input()
		in.Base = base
		if a, err := f.svc.Create(f.ctx, in); err != nil || a.Form != form {
			t.Errorf("base %q: %+v %v", base, a, err)
		}
	}
	in = f.input()
	in.Router = ""
	if a, err := f.svc.Create(f.ctx, in); err != nil || a.Form != FormPath || !strings.Contains(a.Why, "router") {
		t.Errorf("no router: %+v %v", a, err)
	}
	tries := 0
	in = f.input()
	in.Taken = func(context.Context, string) (bool, error) { tries++; return tries < 3, nil }
	if a, err := f.svc.Create(f.ctx, in); err != nil || tries != 3 || a.URL("") != "https://"+a.ID+".apps.example.com" {
		t.Errorf("a taken host: %+v %v after %d", a, err, tries)
	}
	in.Taken = func(context.Context, string) (bool, error) { return true, nil }
	if c := code(in); c != "host_taken" {
		t.Error(c)
	}
	f.set("tcp_http.host_pattern", "_{slug}")
	if c := code(f.input()); c != "invalid_pattern" {
		t.Error(c)
	}
	f.set("tcp_http.max_per_service", 7)
	f.set("tcp_http.form", FormPath)
	if c := code(f.input()); c != "limit" {
		t.Error(c)
	}
	f.set("tcp_http.enabled", false)
	if c := code(f.input()); c != "tcp_http_disabled" {
		t.Error(c)
	}
	list, err := f.svc.List(f.ctx, f.env)
	if err != nil || len(list) != 7 {
		t.Errorf("%d addresses, %v", len(list), err)
	}
	for name, want := range map[string]string{"": "tcp-", "Ünï Çode!!": "n-ode-", "--": "tcp-", strings.Repeat("long", 20): strings.Repeat("long", 6) + "-"} {
		if got := slug(name, 8); !strings.HasPrefix(got, want) || !validHost(got+".example.com") {
			t.Errorf("slug(%q) = %q", name, got)
		}
	}
}

func TestLimitHoldsUnderConcurrentCreates(t *testing.T) {
	f := newFixture(t)
	f.set("tcp_http.max_per_service", 3)
	var wg sync.WaitGroup
	var made atomic.Int32
	for range 8 {
		wg.Go(func() {
			if _, err := f.svc.Create(f.ctx, f.input()); err == nil {
				made.Add(1)
			}
		})
	}
	wg.Wait()
	if made.Load() != 3 {
		t.Errorf("%d made", made.Load())
	}
}

func TestRoutes(t *testing.T) {
	f := newFixture(t)
	f.dns.Store(true)
	a := f.create()
	in := f.input()
	in.Form = FormPath
	if _, err := f.svc.Create(f.ctx, in); err != nil {
		t.Fatal(err)
	}
	rs := f.sync()["n-caddy"].HttpRoutes
	if len(rs) != 1 {
		t.Fatalf("%d routes", len(rs))
	}
	r := rs[0]
	if r.Id != "tcp:"+a.ID || r.Hosts[0] != a.Host || !r.CoreStream || !r.Websockets || r.Endpoints[0].Address != "127.0.0.1:9" ||
		r.RequestHeaders[gate.HeaderToken] != token || r.RequestHeaders[gate.HeaderTCPAddress] != a.ID || r.RequestHeaders[gate.HeaderClientIP] != gate.RouteIP {
		t.Errorf("%+v", r)
	}
	if !f.svc.Hosts(f.ctx, f.env, rid, strings.ToUpper(a.Host)) || f.svc.Hosts(f.ctx, f.env, rid, "evil.example") || f.svc.Hosts(f.ctx, f.env, "res_other", a.Host) {
		t.Error("Hosts")
	}
	// Not deployed: the route stays, so the client hears why from Kild.
	f.l4 = nil
	if rs := f.sync()["n-caddy"].HttpRoutes; len(rs) != 1 {
		t.Errorf("%d routes while nothing is deployed", len(rs))
	}
	// Another service never gets the host, with the sign-ins sent to it.
	taken := func() []*ingressv1.HttpRoute {
		tables := map[string]*ingressv1.RouteSnapshot{"n-caddy": {HttpRoutes: []*ingressv1.HttpRoute{
			{Id: "x", Hosts: []string{strings.ToUpper(a.Host)}}, {Id: "y", Hosts: []string{a.Host, "other.example.com"}}, {Id: "z"}}}}
		f.svc.Routes(f.ctx, tables, nil)
		return tables["n-caddy"].HttpRoutes
	}
	check := func(when string) {
		t.Helper()
		if rs := taken(); len(rs) != 3 || rs[0].Id != "y" || len(rs[0].Hosts) != 1 || rs[1].Id != "z" || rs[2].Id != "tcp:"+a.ID {
			t.Errorf("%s: %v", when, rs)
		}
	}
	check("a taken host")
	// A failed read keeps the routes there were.
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	alive := f.ctx
	f.ctx = ctx
	check("addresses unread")
	f.ctx = alive
}

func TestDeletedEnvironmentsLeaveNoAddresses(t *testing.T) {
	f := newFixture(t)
	a := f.create()
	gone := *a
	gone.ID, gone.EnvironmentID = "gone-1", "env_gone"
	if err := f.svc.put(f.ctx, f.st, &gone); err != nil {
		t.Fatal(err)
	}
	f.svc.clean(f.ctx)
	if _, err := get(f.ctx, f.st, "gone-1"); err == nil {
		t.Error("still there")
	}
	if _, err := get(f.ctx, f.st, a.ID); err != nil {
		t.Error(err)
	}
}

// Tables are also built just to be looked at (the share host check, the
// inspector), which must not disturb what is served.
func TestLookingAtRoutesChangesNothing(t *testing.T) {
	f := newFixture(t)
	a := f.create()
	c := f.open(a, nil)
	f.svc.Routes(f.ctx, map[string]*ingressv1.RouteSnapshot{"n-caddy": {}}, nil)
	send(t, c, []byte("\x00still"))
	if readOne(t, c) != "still" {
		t.Error("closed")
	}
	_ = f.open(a, nil)
}

func TestDeletedServices(t *testing.T) {
	f := newFixture(t)
	a := f.create()
	f.policy(&access.Policy{Protected: true, Methods: access.Methods{Tokens: true}})
	f.commit(&domain.Document{SchemaVersion: 1, Resources: map[string]*domain.Resource{}})
	// Still draining: its policy is gone, which does not make it public.
	if st, code, _ := f.refused("/tcp/"+a.ID, nil); st != 503 || code != codeTarget {
		t.Errorf("%d %s", st, code)
	}
	f.svc.clean(f.ctx)
	if _, err := get(f.ctx, f.st, a.ID); err != nil {
		t.Error("deleted while it still has endpoints:", err)
	}
	f.l4 = nil
	f.sync()
	held := true
	f.svc.d.Held = func(_ context.Context, env, id string) bool {
		return held && env == a.EnvironmentID && id == a.ResourceID
	}
	f.svc.clean(f.ctx)
	if _, err := get(f.ctx, f.st, a.ID); err != nil {
		t.Error("deleted although an undo brings the service back:", err)
	}
	held = false
	f.svc.clean(f.ctx)
	if _, err := get(f.ctx, f.st, a.ID); err == nil {
		t.Error("the address of a deleted service is still there")
	}
}

// A policy that arrives after a client was checked, and before its connection
// can be found and ended, still applies to it.
func TestPolicyChangeWhileOpening(t *testing.T) {
	f := newFixture(t)
	a := f.create()
	check, n := f.svc.d.Access, 0
	f.svc.d.Access = func(ctx context.Context, m deploy.RouteMeta, res *domain.Resource) (json.RawMessage, bool) {
		raw, ok := check(ctx, m, res)
		if n++; n == 1 {
			f.policy(&access.Policy{Protected: true, Methods: access.Methods{Tokens: true}})
		}
		return raw, ok
	}
	if st, code, _ := f.refused("/tcp/"+a.ID, nil); st != 401 || code != codeSignIn {
		t.Errorf("%d %s", st, code)
	}
	if o := f.svc.Open(a.ID); len(o) != 0 {
		t.Errorf("left behind: %+v", o)
	}
}

// Kild's own origin serves the sign-in pages and nothing else from there: a
// challenge page runs a widget of someone else's.
func TestOnlySignInPagesOnKildsOrigin(t *testing.T) {
	f := newFixture(t)
	a := f.create()
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for p, want := range map[string]int{"/challenge": 404, "/challenge/verify": 404, "/other": 404, "/access": 404, "/access/../challenge": 303} {
		req, _ := http.NewRequest(http.MethodGet, f.srv.URL, nil)
		req.URL.Path = "/tcp/" + a.ID + "/.kild" + p
		res, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("%s: %d", p, res.StatusCode)
		}
	}
	// With nowhere to go back to, people end up on the address's page, not on
	// the dashboard above it.
	res, err := hc.Get(f.srv.URL + "/tcp/" + a.ID + "/.kild/access/login?rd=/")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if at := res.Header.Get("Location"); at != "/tcp/"+a.ID+"/" {
		t.Errorf("sent to %q (%d)", at, res.StatusCode)
	}
}

// One pass over many connections asks for the policy, the keys and each
// person once.
func TestRecheckAsksOnce(t *testing.T) {
	f := newFixture(t)
	a := f.create()
	pol := &access.Policy{Protected: true, Methods: access.Methods{Kild: &access.AllowMethod{}}}
	f.policy(pol)
	now := time.Now()
	sess := gate.Session{Scope: access.TCPScope(rid), Policy: pol.Hash(0), Subject: "usr_ana", Email: "ana@example.com", Method: "kild", Issued: now.Unix()}
	h := bearer(gate.Sign(mustKeys(t, f)[0], sess.String(), now.Add(time.Hour)))
	for range 5 {
		f.open(a, h)
	}
	var policies, keys, members atomic.Int32
	d := f.svc.d
	f.svc.d.Access = func(ctx context.Context, m deploy.RouteMeta, res *domain.Resource) (json.RawMessage, bool) {
		policies.Add(1)
		return d.Access(ctx, m, res)
	}
	f.svc.d.Keys = func(ctx context.Context, ids []string) (map[string][]gate.Key, error) {
		keys.Add(1)
		return d.Keys(ctx, ids)
	}
	f.svc.d.Member = func(ctx context.Context, env, user, method string) (bool, error) {
		members.Add(1)
		return d.Member(ctx, env, user, method)
	}
	f.sync()
	if len(f.svc.Open(a.ID)) != 5 || policies.Load() != 1 || keys.Load() != 1 || members.Load() != 1 {
		t.Errorf("%d open; asked for the policy %d, keys %d, member %d times", len(f.svc.Open(a.ID)), policies.Load(), keys.Load(), members.Load())
	}
}
