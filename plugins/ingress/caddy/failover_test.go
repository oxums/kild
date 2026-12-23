package caddy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	caddyv2 "github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp/reverseproxy"
	"github.com/coder/websocket"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// The lab's times are far apart, so that a busy machine does not blur which of
// them a request waited for.
const (
	labDial    = time.Second     // Failover.dial_timeout_ms
	labSilence = 3 * time.Second // Failover.unacked_timeout_ms
	labQuick   = 900 * time.Millisecond
)

// machine runs one app and can lose power: what is sent to it from then on is
// swallowed, nothing comes back, and its connections end only once the kernel
// gives them up (TCP_USER_TIMEOUT). Dropping packets takes root, so the dial of
// the route's real transport is replaced; Caddy, the rendered configuration and
// net/http are the real ones.
type machine struct {
	name, addr string
	app        *httptest.Server
	refuses    atomic.Bool
	hung       chan struct{} // a request to /hang arrived
	dials      atomic.Int32
	gets       atomic.Int32
	posts      atomic.Int32
	posted     atomic.Int64 // bytes of the last POST's body

	mu    sync.Mutex
	dead  bool
	given chan struct{} // closed when the kernel gives its connections up
	wires []*wire
}

func (m *machine) isDead() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.dead }

func (m *machine) die() {
	m.mu.Lock()
	defer m.mu.Unlock()
	given := make(chan struct{})
	m.dead, m.given = true, given
	wires := m.wires
	time.AfterFunc(labSilence, func() {
		close(given)
		for _, w := range wires {
			_ = w.SetReadDeadline(time.Unix(1, 0))
		}
	})
}

func (m *machine) revive() { m.mu.Lock(); defer m.mu.Unlock(); m.dead, m.wires = false, nil }

type wire struct {
	net.Conn
	m *machine
}

func (w *wire) Write(p []byte) (int, error) {
	if w.m.isDead() {
		return len(p), nil
	}
	return w.Conn.Write(p)
}

func (w *wire) Read(p []byte) (int, error) {
	n, err := w.Conn.Read(p)
	w.m.mu.Lock()
	dead, given := w.m.dead, w.m.given
	w.m.mu.Unlock()
	if dead {
		<-given
		return 0, &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ETIMEDOUT)}
	}
	return n, err
}

type lab map[string]*machine // by address

func (l lab) dial(ctx context.Context, _, addr string) (net.Conn, error) {
	m := l[upstreamOf(ctx, addr)]
	m.dials.Add(1)
	switch {
	case m.refuses.Load():
		return nil, reverseproxy.NewDialError(&net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)})
	case m.isDead():
		select {
		case <-ctx.Done():
			return nil, reverseproxy.NewDialError(ctx.Err())
		case <-time.After(labDial):
			return nil, reverseproxy.NewDialError(&net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded})
		}
	}
	c, err := net.Dial("tcp", m.app.Listener.Addr().String())
	if err != nil {
		return nil, reverseproxy.NewDialError(err)
	}
	w := &wire{c, m}
	m.mu.Lock()
	m.wires = append(m.wires, w)
	m.mu.Unlock()
	return w, nil
}

// serve is the app: it answers with the machine's name. /hang never answers on
// a machine called a, and /ws echoes.
func (m *machine) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Machine", m.name)
	if r.Method == http.MethodPost {
		n, _ := io.Copy(io.Discard, r.Body)
		m.posts.Add(1)
		m.posted.Store(n)
	} else {
		m.gets.Add(1)
	}
	switch {
	case r.URL.Path == "/hang" && m.name == "a":
		m.hung <- struct{}{}
		<-r.Context().Done()
	case r.URL.Path == "/ws":
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.CloseNow() }()
		for {
			typ, b, err := ws.Read(context.Background())
			if err != nil || ws.Write(context.Background(), typ, append([]byte(m.name+" "), b...)) != nil {
				return
			}
		}
	default:
		_, _ = io.WriteString(w, m.name)
	}
}

// labTransports are the failover transports of the running configuration.
func labTransports(t *testing.T) []*failoverTransport {
	t.Helper()
	app, err := caddyv2.ActiveContext().AppIfConfigured("http")
	if err != nil {
		t.Fatal(err)
	}
	var out []*failoverTransport
	var walk func(caddyhttp.RouteList)
	walk = func(rs caddyhttp.RouteList) {
		for _, rt := range rs {
			for _, h := range rt.Handlers {
				switch h := h.(type) {
				case *caddyhttp.Subroute:
					walk(h.Routes)
				case *reverseproxy.Handler:
					if ft, ok := h.Transport.(*failoverTransport); ok {
						out = append(out, ft)
					}
				}
			}
		}
	}
	for _, s := range app.(*caddyhttp.App).Servers {
		walk(s.Routes)
	}
	return out
}

func active1(addr string, weight uint32) *ingressv1.Endpoint {
	return &ingressv1.Endpoint{Address: addr, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: weight}
}

var plainHTTP = &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF}

// TestFailover is a table of routes over two machines each, and what a visitor
// sees when one of the two loses power.
func TestFailover(t *testing.T) {
	// The client's own connections must not be what is measured, nor its limit.
	client := localClient(nil)
	client.Timeout = 30 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	raw, port, _ := testConfig(t, nil)

	type site struct {
		host string
		a, b *machine
	}
	type reply struct {
		status  int
		from    string
		took    time.Duration
		err     error
		cookies []string
	}
	send := func(s site, method, path, cookie string, body []byte) reply {
		req, _ := http.NewRequest(method, "http://"+s.host+":"+itoa(port)+path, bytes.NewReader(body))
		if cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
		start := time.Now()
		res, err := client.Do(req)
		if err != nil {
			return reply{err: err, took: time.Since(start)}
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		return reply{status: res.StatusCode, from: res.Header.Get("X-Machine"), took: time.Since(start), cookies: res.Header.Values("Set-Cookie")}
	}
	get := func(s site) reply { return send(s, http.MethodGet, "/", "", nil) }
	// warm leaves an idle connection to both machines.
	warm := func(t *testing.T, s site) {
		t.Helper()
		for range 4 {
			if r := get(s); r.status != 200 {
				t.Fatalf("before anything happened: %+v", r)
			}
		}
		if s.a.gets.Load() == 0 || s.b.gets.Load() == 0 {
			t.Fatalf("round robin: a %d, b %d", s.a.gets.Load(), s.b.gets.Load())
		}
	}
	// hang sends requests to /hang until one hangs on a.
	hang := func(t *testing.T, s site, method string, body []byte) chan reply {
		t.Helper()
		for range 10 {
			c := make(chan reply, 1)
			go func() { c <- send(s, method, "/hang", "", body) }()
			select {
			case <-s.a.hung:
				return c
			case r := <-c:
				if r.status != 200 {
					t.Fatalf("%+v", r)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("nothing arrived")
			}
		}
		t.Fatal("no request reached a")
		return nil
	}
	// all sends n requests: each is answered by b, at most one of them waits, and for no longer than most.
	all := func(t *testing.T, s site, n int, method string, body []byte, most time.Duration) {
		t.Helper()
		slow := 0
		for i := range n {
			r := send(s, method, "/", "", body)
			if r.err != nil || r.status != 200 || r.from != "b" {
				t.Fatalf("request %d: %+v", i, r)
			}
			if r.took > labQuick {
				slow++
				if r.took > most+labQuick {
					t.Errorf("request %d took %v, want %v at most", i, r.took, most)
				}
			}
		}
		if slow > 1 {
			t.Errorf("%d of %d requests waited for the dead machine, want one at most", slow, n)
		}
	}
	upload := bytes.Repeat([]byte("kild"), 50_000)

	cases := []struct {
		name string
		opt  func(*ingressv1.HttpRoute)
		run  func(*testing.T, site)
	}{
		{"idle connections", nil, func(t *testing.T, s site) {
			warm(t, s)
			s.a.die()
			all(t, s, 6, http.MethodGet, nil, labSilence)
		}},
		{"a request that must not be sent twice", nil, func(t *testing.T, s site) {
			warm(t, s)
			s.a.die()
			before := s.a.posts.Load()
			all(t, s, 4, http.MethodPost, upload, labDial)
			if s.a.posts.Load() != before || s.b.posts.Load() != 4 || s.b.posted.Load() != int64(len(upload)) {
				t.Errorf("a got %d, b %d uploads, the last of %d bytes", s.a.posts.Load()-before, s.b.posts.Load(), s.b.posted.Load())
			}
		}},
		{"a GET under way", nil, func(t *testing.T, s site) {
			c := hang(t, s, http.MethodGet, nil)
			s.a.die()
			if r := <-c; r.status != 200 || r.from != "b" || r.took > labSilence+labQuick {
				t.Errorf("%+v", r)
			}
		}},
		{"a POST under way", nil, func(t *testing.T, s site) {
			c := hang(t, s, http.MethodPost, upload)
			before := s.b.posts.Load()
			s.a.die()
			if r := <-c; r.status != 502 && r.status != 504 || r.took > labSilence+labQuick {
				t.Errorf("%+v", r)
			}
			if n := s.b.posts.Load(); n != before {
				t.Error("the app may have worked on it, and it was sent again")
			}
			all(t, s, 4, http.MethodPost, upload, 0) // and the next ones know
		}},
		{"a POST the endpoint refuses", nil, func(t *testing.T, s site) {
			s.a.refuses.Store(true)
			all(t, s, 4, http.MethodPost, upload, 0)
			if s.a.dials.Load() != 1 || s.b.posted.Load() != int64(len(upload)) {
				t.Errorf("a was dialed %d times, b got %d bytes", s.a.dials.Load(), s.b.posted.Load())
			}
		}},
		{"websocket", func(rt *ingressv1.HttpRoute) { rt.Websockets = true }, func(t *testing.T, s site) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			// Caddy 2.11.9 counts a tunnel's bytes without a lock, so stopping it while one still copies
			// is a data race (hijackedConn). Runs after the sockets below are closed.
			t.Cleanup(func() { time.Sleep(300 * time.Millisecond) })
			open := func() (*websocket.Conn, string) {
				t.Helper()
				hc := localClient(nil)
				hc.Timeout = 0
				ws, _, err := websocket.Dial(ctx, "ws://"+s.host+":"+itoa(port)+"/ws", &websocket.DialOptions{HTTPClient: hc})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = ws.CloseNow() })
				if err := ws.Write(ctx, websocket.MessageText, []byte("hello")); err != nil {
					t.Fatal(err)
				}
				_, b, err := ws.Read(ctx)
				if err != nil {
					t.Fatal(err)
				}
				from, _, _ := strings.Cut(string(b), " ")
				return ws, from
			}
			ws, from := open()
			if from != "a" {
				ws, from = open()
			}
			if from != "a" {
				t.Fatal("round robin did not reach a")
			}
			s.a.die()
			start := time.Now()
			if _, _, err := ws.Read(ctx); err == nil || ctx.Err() != nil {
				t.Errorf("the socket to a dead machine stayed open: %v", err)
			}
			if took := time.Since(start); took > labSilence+labQuick {
				t.Errorf("it ended after %v", took)
			}
			start = time.Now()
			if _, from := open(); from != "b" || time.Since(start) > labQuick {
				t.Errorf("the next one went to %s in %v", from, time.Since(start))
			}
		}},
		{"sticky", func(rt *ingressv1.HttpRoute) { rt.Sticky = true }, func(t *testing.T, s site) {
			first := get(s)
			if len(first.cookies) != 1 {
				t.Fatalf("%+v", first)
			}
			cookie, _, _ := strings.Cut(first.cookies[0], ";")
			gone, other := s.a, "b"
			if first.from == "b" {
				gone, other = s.b, "a"
			}
			gone.die()
			r := send(s, http.MethodGet, "/", cookie, nil)
			if r.status != 200 || r.from != other || len(r.cookies) != 1 || strings.HasPrefix(r.cookies[0], cookie+";") || r.took > labSilence+labQuick {
				t.Fatalf("its endpoint is gone: %+v (had %s)", r, cookie)
			}
			moved, _, _ := strings.Cut(r.cookies[0], ";")
			gone.revive()
			if r := send(s, http.MethodGet, "/", moved, nil); r.status != 200 || r.from != other || r.took > labQuick {
				t.Errorf("moved visitors stay where they are: %+v", r)
			}
		}},
		{"sticky, first visit", func(rt *ingressv1.HttpRoute) { rt.Sticky = true }, func(t *testing.T, s site) {
			s.a.die()
			for range 60 { // the first choice is random
				r := get(s)
				if r.status != 200 || r.from != "b" || len(r.cookies) != 1 {
					t.Fatalf("one cookie, for the endpoint that answered: %+v", r)
				}
				if s.a.dials.Load() > 0 {
					return
				}
			}
			t.Error("a was never chosen")
		}},
		{"both", nil, func(t *testing.T, s site) {
			s.a.die()
			s.b.die()
			for _, body := range [][]byte{nil, upload} {
				method := http.MethodGet
				if body != nil {
					method = http.MethodPost
				}
				if r := send(s, method, "/", "", body); r.status != 502 && r.status != 504 || r.took > 2*labDial+labQuick {
					t.Errorf("%s with no machine left: %+v", method, r)
				}
			}
			s.b.revive() // it is still left out, but so is everything else
			all(t, s, 4, http.MethodPost, upload, labDial)
		}},
		{"a slow app is not a dead machine", func(rt *ingressv1.HttpRoute) { rt.TimeoutMs = 500 }, func(t *testing.T, s site) {
			c := hang(t, s, http.MethodGet, nil)
			before := s.b.gets.Load()
			if r := <-c; r.status != 504 {
				t.Errorf("%+v", r)
			}
			if lost.out(s.a.addr) || s.b.gets.Load() != before {
				t.Error("it was left out, or its request sent to another one")
			}
		}},
		{"back again", func(rt *ingressv1.HttpRoute) { rt.Failover.DownMs = 1500 }, func(t *testing.T, s site) {
			s.a.die()
			all(t, s, 3, http.MethodGet, nil, labDial)
			s.a.revive()
			for end := time.Now().Add(15 * time.Second); s.a.gets.Load() == 0; time.Sleep(50 * time.Millisecond) {
				if r := get(s); r.status != 200 {
					t.Fatalf("%+v", r)
				}
				if time.Now().After(end) {
					t.Fatal("a gets no requests any more")
				}
			}
		}},
	}

	r := startRouter(t, raw)
	l := lab{}
	var routes []*ingressv1.HttpRoute
	sites := map[string]site{}
	for i, c := range cases {
		s := site{host: fmt.Sprintf("case%d.localhost", i)}
		for j, m := range []**machine{&s.a, &s.b} {
			*m = &machine{name: string(rune('a' + j)), addr: fmt.Sprintf("10.66.%d.%d:80", i, j+1), hung: make(chan struct{}, 8)}
			(*m).app = httptest.NewServer(http.HandlerFunc((*m).serve))
			t.Cleanup((*m).app.CloseClientConnections) // not Close: it waits for what hangs
			l[(*m).addr] = *m
			t.Cleanup(func() { lost.clear(fmt.Sprintf("10.66.%d.%d:80", i, j+1)) })
		}
		rt := &ingressv1.HttpRoute{Id: c.name, Hosts: []string{s.host}, Tls: plainHTTP, Endpoints: []*ingressv1.Endpoint{active1(s.a.addr, 1), active1(s.b.addr, 1)},
			Failover: &ingressv1.Failover{DialTimeoutMs: uint32(labDial.Milliseconds()), UnackedTimeoutMs: uint32(labSilence.Milliseconds()), DownMs: 60_000, TryMs: 10_000}}
		if c.opt != nil {
			c.opt(rt)
		}
		routes, sites[c.name] = append(routes, rt), s
	}
	if _, err := r.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: &ingressv1.RouteSnapshot{Generation: 1, HttpRoutes: routes}})); err != nil {
		t.Fatal(err)
	}
	fts := labTransports(t)
	if len(fts) != len(cases) {
		t.Fatalf("%d failover transports for %d routes", len(fts), len(cases))
	}
	for _, ft := range fts {
		ft.Transport.DialContext = l.dial
		ft.wrap()
	}
	t.Run("cases", func(t *testing.T) {
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) { t.Parallel(); c.run(t, sites[c.name]) })
		}
	})
}

// TestFailoverOnRealSockets: nothing is replaced here. An address nobody
// answers at (TEST-NET-1, RFC 5737), a closed port, and an app that goes away
// after some requests; what is known of an endpoint outlives a reload.
func TestFailoverOnRealSockets(t *testing.T) {
	var mu sync.Mutex
	bodies := map[string]int{}
	app := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n, _ := io.Copy(io.Discard, r.Body)
			mu.Lock()
			bodies[name+" "+itoa(int(n))]++
			mu.Unlock()
			_, _ = io.WriteString(w, name)
		}))
	}
	stays, goes := app("stays"), app("goes")
	defer stays.Close()
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	addr := func(s *httptest.Server) string { return strings.TrimPrefix(s.URL, "http://") }
	fo := &ingressv1.Failover{DialTimeoutMs: 700, UnackedTimeoutMs: 5000, DownMs: 60_000, TryMs: 15_000}
	raw, port, _ := testConfig(t, nil)
	r := startRouter(t, raw)
	routes := []*ingressv1.HttpRoute{
		{Id: "dead", Hosts: []string{"dead.localhost"}, Tls: plainHTTP, Failover: fo, Endpoints: []*ingressv1.Endpoint{
			active1("192.0.2.1:9", 1), active1(closed.Addr().String(), 1), active1(addr(stays), 1)}},
		{Id: "going", Hosts: []string{"going.localhost"}, Tls: plainHTTP, Failover: fo, Endpoints: []*ingressv1.Endpoint{active1(addr(goes), 3), active1(addr(stays), 1)}},
	}
	apply := func(gen uint64) {
		t.Helper()
		if _, err := r.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: &ingressv1.RouteSnapshot{Generation: gen, HttpRoutes: routes}})); err != nil {
			t.Fatal(err)
		}
	}
	apply(1)
	defer lost.clear("192.0.2.1:9")
	c := localClient(nil)
	c.Timeout = 20 * time.Second
	do := func(method, host string, body []byte) (string, time.Duration) {
		t.Helper()
		req, _ := http.NewRequest(method, "http://"+host+":"+itoa(port)+"/", bytes.NewReader(body))
		start := time.Now()
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("%s %s: %d %s", method, host, res.StatusCode, b)
		}
		return string(b), time.Since(start)
	}
	body := bytes.Repeat([]byte("x"), 300_000)
	sent := 0
	for ; sent < 20 && (sent < 3 || !lost.out("192.0.2.1:9") || !lost.out(closed.Addr().String())); sent++ {
		do(http.MethodPost, "dead.localhost", body)
	}
	mu.Lock()
	if bodies["stays 300000"] != sent || len(bodies) != 1 {
		t.Errorf("%d uploads arrived as %v", sent, bodies)
	}
	mu.Unlock()
	if sent == 20 {
		t.Fatal("an endpoint nobody answers at is not left out")
	}
	routes = append(routes, &ingressv1.HttpRoute{Id: "new", Hosts: []string{"new.localhost"}, Tls: plainHTTP})
	apply(2)
	for range 6 {
		if _, took := do(http.MethodGet, "dead.localhost", nil); took > 600*time.Millisecond {
			t.Errorf("after a reload a request waited %v for an endpoint known to be gone", took)
		}
	}

	seen := map[string]bool{}
	for range 8 {
		from, _ := do(http.MethodGet, "going.localhost", nil)
		seen[from] = true
	}
	if !seen["goes"] || !seen["stays"] {
		t.Fatalf("answered by %v", seen)
	}
	goes.Close()
	for i := range 8 {
		method, b := http.MethodGet, []byte(nil)
		if i%2 == 0 {
			method, b = http.MethodPost, body
		}
		if from, _ := do(method, "going.localhost", b); from != "stays" {
			t.Errorf("answered by %s", from)
		}
	}
}

func TestFailoverRendering(t *testing.T) {
	c := &Config{HTTPPort: 80, HTTPSPort: 443, PublicIssuer: "acme", DialTimeoutMillis: 5000, LogLevel: "INFO"}
	rt := &ingressv1.HttpRoute{Id: "a", Hosts: []string{"a.example.com"}, Tls: plainHTTP, Endpoints: []*ingressv1.Endpoint{active1("10.0.0.2:80", 1), active1("10.0.0.3:80", 3)},
		Failover: &ingressv1.Failover{DialTimeoutMs: 1000, UnackedTimeoutMs: 5000, DownMs: 10_000, TryMs: 8000}}
	render := func() string {
		out, err := c.caddyJSON(&ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{rt}}, "/data/caddy")
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	want := func(s string, parts ...string) {
		t.Helper()
		for _, w := range parts {
			if !strings.Contains(s, w) {
				t.Errorf("config lacks %s:\n%s", w, s)
			}
		}
	}
	want(render(), `"dial_timeout":"1000ms"`, `"unacked_timeout":"5000ms"`, `"protocol":"kild_failover"`, `"retries":1`, `"try_duration":"8000ms"`, `"weights":[1,3]`, `"policy":"weighted_round_robin"`)
	rt.Sticky = true
	want(render(), `"cookie":"kild_sticky"`, `"inner":{"name":"kild_sticky","policy":"cookie"}`)
	rt.Endpoints = rt.Endpoints[:1] // one endpoint: bounded waits, and no other to try
	if s := render(); strings.Contains(s, "try_duration") || strings.Contains(s, `"retries"`) {
		t.Errorf("retries with a single endpoint:\n%s", s)
	}
}

// What is left of the weights holds while an endpoint is out.
func TestFailoverWeights(t *testing.T) {
	pool := reverseproxy.UpstreamPool{{Dial: "10.77.0.1:80"}, {Dial: "10.77.0.2:80"}, {Dial: "10.77.0.3:80"}}
	lost.mark(pool[2].Dial, time.Minute)
	defer lost.clear(pool[2].Dial)
	s := &failoverSelection{Weights: []int{1, 4, 5}, Down: caddyv2.Duration(time.Minute)}
	got := map[string]int{}
	for range 5000 {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r = r.WithContext(context.WithValue(r.Context(), caddyhttp.VarsCtxKey, map[string]any{}))
		got[s.Select(pool, r, httptest.NewRecorder()).Dial]++
	}
	if n := got[pool[0].Dial]; got[pool[2].Dial] != 0 || n < 800 || n > 1200 {
		t.Errorf("of 5000 requests with weights 1 and 4: %v", got)
	}
}

// One request at a time finds out whether an endpoint is back.
func TestLostEndpointIsClaimedOnce(t *testing.T) {
	l := &lostSet{at: map[string]lostAddr{}}
	if l.out("x") || !l.claim("x", time.Minute) {
		t.Fatal("an endpoint nothing is known of")
	}
	start := time.Now()
	l.mark("x", 500*time.Millisecond)
	if !l.out("x") || l.claim("x", time.Minute) || !l.after("x", start.Add(-time.Second)) || l.after("x", time.Now().Add(time.Second)) {
		t.Error("just found gone")
	}
	time.Sleep(600 * time.Millisecond)
	if l.out("x") || !l.claim("x", time.Minute) || l.claim("x", time.Minute) {
		t.Error("its time is over: the first one tries it, the others wait for that one")
	}
	l.clear("x")
	if l.out("x") || l.n.Load() != 0 {
		t.Error("it answered")
	}
	l.mark("y", 0) // down_ms 0: never left out
	if l.out("y") {
		t.Error("left out with down_ms 0")
	}
}
