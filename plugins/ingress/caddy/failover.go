package caddy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	caddyv2 "github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp/reverseproxy"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Failover between machines (HttpRoute.failover, D356). A machine that loses
// power says nothing: no RST, no FIN, packets just vanish. Caddy's own
// reverse_proxy covers a part of that; these modules add the rest, so that
// such a death costs only the requests in flight:
//
//   - the transport bounds how long sent data may stay unacknowledged
//     (TCP_USER_TIMEOUT, https://blog.cloudflare.com/when-tcp-sockets-refuse-to-die/),
//     also on idle connections, through keepalive probes;
//   - a request that must not be sent twice always gets a new connection, so it
//     never leaves on one whose other end is gone: the dial fails and it goes to
//     another endpoint, whatever its method;
//   - only a failed dial or a connection whose machine stopped answering leaves
//     an endpoint out. Caddy's passive health check counts every error, so a
//     visitor who breaks off an upload could take an endpoint down; it also
//     forgets on each config reload, and answers 503 while all are out. Here,
//     with every endpoint out, all of them are tried (Envoy's panic threshold).

func init() {
	caddyv2.RegisterModule(new(failoverTransport))
	caddyv2.RegisterModule(new(failoverSelection))
}

// failoverVar holds the request's *attempts: which endpoints it tried, and
// whether it may go to another (retry_match reads that as a string).
const (
	failoverVar = "kild_failover"
	repeatWord  = "repeat"
)

type attempts struct {
	tried  []string
	repeat bool // the last error may be followed by another try
}

func (a *attempts) String() string {
	if a.repeat {
		return repeatWord
	}
	return ""
}

func attemptsOf(ctx context.Context) *attempts {
	a, _ := caddyhttp.GetVar(ctx, failoverVar).(*attempts)
	return a
}

// failover turns a reverse_proxy to n endpoints into one that survives the
// death of a machine. weights: set when they are not all the same.
func (c *Config) failover(rp obj, f *ingressv1.Failover, n int, weights []int, sticky bool) {
	t := rp["transport"].(obj)
	t["protocol"] = "kild_failover"
	if f.DialTimeoutMs > 0 {
		t["dial_timeout"] = dur(int(f.DialTimeoutMs))
	}
	t["unacked_timeout"], t["down"] = dur(int(f.UnackedTimeoutMs)), dur(int(f.DownMs))
	lb := rp["load_balancing"].(obj)
	sel := obj{"policy": "kild_failover", "inner": lb["selection_policy"], "down": dur(int(f.DownMs))}
	if sticky {
		sel["cookie"] = stickyCookie
	} else if weights != nil {
		sel["weights"] = weights
	}
	lb["selection_policy"] = sel
	if n < 2 {
		return // nowhere else to go, and retries of 0 with a try_duration would mean no limit
	}
	lb["retries"] = n - 1 // each endpoint once, so an app that refuses everywhere is answered at once
	lb["try_interval"] = "1ms"
	if f.TryMs > 0 {
		lb["try_duration"] = dur(int(f.TryMs))
	}
	lb["retry_match"] = []any{obj{"vars": obj{failoverVar: []string{repeatWord}}}}
}

// ---- which endpoints are out ----

// lostSet are the upstream addresses that did not answer. It outlives config
// reloads, which come with every deploy.
type lostSet struct {
	n  atomic.Int32 // len(at), so the usual request takes no lock
	mu sync.Mutex
	at map[string]lostAddr
}

type lostAddr struct{ since, until time.Time }

var lost = &lostSet{at: map[string]lostAddr{}}

func (l *lostSet) mark(addr string, down time.Duration) {
	if down <= 0 {
		return
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for a, x := range l.at { // addresses of deployments long gone
		if now.Sub(x.until) > time.Hour {
			delete(l.at, a)
		}
	}
	l.at[addr] = lostAddr{since: now, until: now.Add(down)}
	l.n.Store(int32(len(l.at))) //nolint:gosec // a handful
}

func (l *lostSet) clear(addr string) {
	if l.n.Load() == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.at, addr)
	l.n.Store(int32(len(l.at))) //nolint:gosec // a handful
}

// out reports whether addr is left out now.
func (l *lostSet) out(addr string) bool {
	if l.n.Load() == 0 {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	x, ok := l.at[addr]
	return ok && time.Now().Before(x.until)
}

// claim lets one request try an address whose time is over; the others keep
// away from it until that one has an answer, or down has passed again.
func (l *lostSet) claim(addr string, down time.Duration) bool {
	if l.n.Load() == 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	x, ok := l.at[addr]
	if !ok {
		return true
	}
	now := time.Now()
	if now.Before(x.until) {
		return false
	}
	x.until = now.Add(down)
	l.at[addr] = x
	return true
}

// after reports whether addr was found gone after t.
func (l *lostSet) after(addr string, t time.Time) bool {
	if l.n.Load() == 0 {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	x, ok := l.at[addr]
	return ok && x.since.After(t)
}

// ---- choosing an endpoint ----

// failoverSelection is http.reverse_proxy.selection_policies.kild_failover: the
// inner policy over the endpoints that answer and that this request has not
// tried yet.
type failoverSelection struct {
	InnerRaw json.RawMessage  `json:"inner" caddy:"namespace=http.reverse_proxy.selection_policies inline_key=policy"`
	Weights  []int            `json:"weights,omitempty"` // weighted_round_robin counts by position, so it cannot take a part of the pool
	Cookie   string           `json:"cookie,omitempty"`  // the sticky cookie the inner policy sets
	Down     caddyv2.Duration `json:"down,omitempty"`

	inner reverseproxy.Selector
}

func (*failoverSelection) CaddyModule() caddyv2.ModuleInfo {
	return caddyv2.ModuleInfo{ID: "http.reverse_proxy.selection_policies.kild_failover", New: func() caddyv2.Module { return new(failoverSelection) }}
}

func (s *failoverSelection) Provision(ctx caddyv2.Context) error {
	m, err := ctx.LoadModule(s, "InnerRaw")
	if err != nil {
		return fmt.Errorf("load the inner selection policy: %w", err)
	}
	s.inner = m.(reverseproxy.Selector)
	return nil
}

func (s *failoverSelection) Select(pool reverseproxy.UpstreamPool, r *http.Request, w http.ResponseWriter) *reverseproxy.Upstream {
	a := attemptsOf(r.Context())
	if a == nil {
		a = &attempts{}
		caddyhttp.SetVar(r.Context(), failoverVar, a)
	}
	var left []int // positions in pool this request has not tried
	for i, u := range pool {
		if !slices.Contains(a.tried, u.Dial) {
			left = append(left, i)
		}
	}
	if len(left) == 0 {
		return nil
	}
	for first := len(a.tried) == 0; ; first = false {
		up := make([]int, 0, len(left))
		for _, i := range left {
			if !lost.out(pool[i].Dial) {
				up = append(up, i)
			}
		}
		none := len(up) == 0
		if none {
			up = left // better an endpoint that is likely gone than no answer at all
		}
		if s.Cookie != "" && !first {
			dropCookie(w.Header(), s.Cookie) // it names the endpoint of the try before
		}
		u := s.pick(pool, up, r, w)
		if u == nil || none || lost.claim(u.Dial, time.Duration(s.Down)) {
			if u != nil {
				a.tried = append(a.tried, u.Dial)
			}
			return u
		}
	}
}

func (s *failoverSelection) pick(pool reverseproxy.UpstreamPool, up []int, r *http.Request, w http.ResponseWriter) *reverseproxy.Upstream {
	if len(up) == len(pool) {
		return s.inner.Select(pool, r, w)
	}
	if len(s.Weights) == len(pool) {
		sum := 0
		for _, i := range up {
			sum += s.Weights[i]
		}
		n := rand.IntN(max(sum, 1)) //nolint:gosec // a traffic draw, not a secret
		for _, i := range up {
			if n -= s.Weights[i]; n < 0 {
				return pool[i]
			}
		}
		return pool[up[0]]
	}
	part := make(reverseproxy.UpstreamPool, len(up))
	for j, i := range up {
		part[j] = pool[i]
	}
	return s.inner.Select(part, r, w)
}

func dropCookie(h http.Header, name string) {
	left := slices.DeleteFunc(h["Set-Cookie"], func(v string) bool { return strings.HasPrefix(v, name+"=") })
	if len(left) == 0 {
		delete(h, "Set-Cookie")
		return
	}
	h["Set-Cookie"] = left
}

// ---- the connections ----

// failoverTransport is http.reverse_proxy.transport.kild_failover: Caddy's
// http transport whose connections end when their machine stops answering.
type failoverTransport struct {
	reverseproxy.HTTPTransport
	Unacked caddyv2.Duration `json:"unacked_timeout,omitempty"`
	Down    caddyv2.Duration `json:"down,omitempty"`

	fresh *http.Transport // a new connection for each request
}

func (*failoverTransport) CaddyModule() caddyv2.ModuleInfo {
	return caddyv2.ModuleInfo{ID: "http.reverse_proxy.transport.kild_failover", New: func() caddyv2.Module { return new(failoverTransport) }}
}

func (t *failoverTransport) Provision(ctx caddyv2.Context) error {
	if err := t.HTTPTransport.Provision(ctx); err != nil {
		return err
	}
	t.wrap()
	return nil
}

func (t *failoverTransport) wrap() {
	dial := t.Transport.DialContext
	t.Transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		up := upstreamOf(ctx, addr)
		// net/http repeats a GET by itself when a kept connection turns out dead.
		// Its machine was found gone a moment ago, so do not wait for it again.
		if began, ok := ctx.Value(attemptKey{}).(time.Time); ok && lost.after(up, began) {
			return nil, reverseproxy.NewDialError(fmt.Errorf("dial %s: its machine stopped answering a moment ago", up))
		}
		c, err := dial(ctx, network, addr)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				lost.mark(up, time.Duration(t.Down))
			}
			return nil, err
		}
		boundSilence(c, time.Duration(t.Unacked))
		return &watchedConn{Conn: c, gone: func() {
			lost.mark(up, time.Duration(t.Down))
			t.Transport.CloseIdleConnections() // the others to that machine are as dead
		}}, nil
	}
	t.fresh = t.Transport.Clone()
	t.fresh.DisableKeepAlives = true
}

type attemptKey struct{} // when this try of the request began

// upstreamOf is the endpoint a dial is for. addr names it too, except where the
// route's address needs a port or a network.
func upstreamOf(ctx context.Context, addr string) string {
	if di, ok := reverseproxy.GetDialInfo(ctx); ok && di.Upstream != nil {
		return di.Upstream.Dial
	}
	return addr
}

func (t *failoverTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.SetScheme(req)
	again := repeatable(req)
	rt := t.fresh
	if again {
		rt = t.Transport
	}
	out := req.WithContext(context.WithValue(req.Context(), attemptKey{}, time.Now()))
	if req.ContentLength > 0 && len(req.Trailer) == 0 {
		// net/http reads once more after the last byte, while Caddy may already be logging how many it counted.
		out.Body = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(req.Body, req.ContentLength), req.Body}
	}
	res, err := rt.RoundTrip(out)
	if a := attemptsOf(req.Context()); a != nil {
		// An app that is slow to answer is alive: its route's timeout is the answer.
		a.repeat = err != nil && again && !slowAnswer(err)
	}
	if err != nil {
		return nil, err
	}
	lost.clear(upstreamOf(req.Context(), req.URL.Host))
	return res, nil
}

// repeatable reports whether a request that may have reached the app can be
// sent once more: the methods that change nothing (RFC 9110, 9.2.1), without a
// body, since a body is gone once it was sent.
func repeatable(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0
	}
	return false
}

// slowAnswer tells the response header timeout from a dead connection.
func slowAnswer(err error) bool {
	var dial reverseproxy.DialError
	var ne net.Error
	return !errors.As(err, &dial) && !machineGone(err) && errors.As(err, &ne) && ne.Timeout()
}

// machineGone reports whether a connection broke because nobody answered, not
// because the app closed it.
func machineGone(err error) bool {
	for _, e := range []error{syscall.ETIMEDOUT, syscall.EHOSTUNREACH, syscall.EHOSTDOWN, syscall.ENETUNREACH} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// watchedConn reports the end of its machine before anyone can use the error.
type watchedConn struct {
	net.Conn
	gone func()
	once sync.Once
}

func (c *watchedConn) note(err error) {
	if err != nil && machineGone(err) {
		c.once.Do(c.gone)
	}
}

func (c *watchedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.note(err)
	return n, err
}

func (c *watchedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.note(err)
	return n, err
}

// CloseWrite passes on a WebSocket's half-close (Caddy's tunnel asks for it).
func (c *watchedConn) CloseWrite() error {
	if w, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return w.CloseWrite()
	}
	return errors.ErrUnsupported
}

// boundSilence ends a connection whose other end acknowledged nothing for d.
// Probes keep something on its way while it is idle; from TCP_USER_TIMEOUT on
// their count no longer matters. The options are best effort: a kernel without
// them leaves the connection as it was.
func boundSilence(c net.Conn, d time.Duration) {
	tc, ok := c.(*net.TCPConn)
	if !ok || d <= 0 {
		return
	}
	secs := func(d time.Duration) time.Duration { return max(d.Truncate(time.Second), time.Second) } // the kernel counts these in seconds
	_ = tc.SetKeepAliveConfig(net.KeepAliveConfig{Enable: true, Idle: secs(d / 2), Interval: secs(d / 4), Count: 2})
	_ = setUserTimeout(tc, d)
}

var (
	_ caddyv2.Provisioner   = (*failoverTransport)(nil)
	_ caddyv2.CleanerUpper  = (*failoverTransport)(nil)
	_ http.RoundTripper     = (*failoverTransport)(nil)
	_ caddyv2.Provisioner   = (*failoverSelection)(nil)
	_ reverseproxy.Selector = (*failoverSelection)(nil)
)
