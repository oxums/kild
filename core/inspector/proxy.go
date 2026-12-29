package inspector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/workflows"
)

// CaptureTarget is the rule target id of the recording listener in a route's
// RuleTargets: the managed rules route matching paths to it.
const CaptureTarget = "kild-capture"

// HeaderReplay carries the hop count of a replay or forward ("1", "2"…).
const HeaderReplay = "X-Kild-Replay"

// RouterRules are the managed rules of a service's capture rules, put before its own.
func RouterRules(rs []CaptureRule) []router.Rule {
	out := make([]router.Rule, 0, len(rs))
	for i, r := range rs {
		cond := router.Cond{Field: "path", Op: "equals", Value: r.Path}
		if strings.Contains(r.Path, "*") {
			cond = router.Cond{Field: "path", Op: "glob", Value: r.Path}
		}
		out = append(out, router.Rule{ID: fmt.Sprintf("capture-%d", i+1), Name: "Record " + r.Path, When: &cond,
			Then: router.Action{Type: "route", Service: CaptureTarget}})
	}
	return out
}

// Target is what one route's listener records for and forwards to.
type Target struct {
	Project, Env, Service, Name string
	Rules                       []CaptureRule
	Endpoints                   []string // the route's live endpoint addresses
	matchers                    []*regexp.Regexp
}

type listener struct {
	ln  net.Listener
	srv *http.Server
	t   atomic.Pointer[Target]
	rr  atomic.Uint64
	rp  *httputil.ReverseProxy
}

type stateKey struct{}

// proxyState is what the reverse proxy learns about one request.
type proxyState struct {
	mu       sync.Mutex
	err      error
	streamed bool
}

var transport = &http.Transport{
	Proxy:                 nil, // the service's private address, never a proxy from the environment
	DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	MaxIdleConnsPerHost:   32,
	IdleConnTimeout:       90 * time.Second,
	ExpectContinueTimeout: time.Second,
}

// Route makes sure a route's recording listener runs, points it at t and
// answers its address. bind is the host to listen on ("" = 127.0.0.1).
func (s *Service) Route(routeID, bind string, t Target) (string, error) {
	for _, r := range t.Rules {
		t.matchers = append(t.matchers, regexp.MustCompile(router.GlobRE(r.Path)))
	}
	s.lmu.Lock()
	defer s.lmu.Unlock()
	if l := s.lis[routeID]; l != nil {
		l.t.Store(&t)
		return l.ln.Addr().String(), nil
	}
	if bind == "" {
		bind = "127.0.0.1"
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(bind, "0"))
	if err != nil {
		return "", fmt.Errorf("inspector: listen on %s (deploy.sleep.activator_bind, shared with the activator): %w; free a port or change the setting", bind, err)
	}
	l := &listener{ln: ln}
	l.t.Store(&t)
	l.rp = s.reverseProxy(l)
	l.srv = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.serve(l, w, r) }), ReadHeaderTimeout: 30 * time.Second}
	go func() { _ = l.srv.Serve(ln) }()
	s.lis[routeID] = l
	return ln.Addr().String(), nil
}

// Drop closes a route's listener (its capture rules are gone). Requests in flight finish.
func (s *Service) Drop(routeID string) {
	s.lmu.Lock()
	l := s.lis[routeID]
	delete(s.lis, routeID)
	s.lmu.Unlock()
	if l != nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = l.srv.Shutdown(ctx)
		}()
	}
}

// Listening reports a route's listener address ("" when none).
func (s *Service) Listening(routeID string) string {
	s.lmu.Lock()
	defer s.lmu.Unlock()
	if l := s.lis[routeID]; l != nil {
		return l.ln.Addr().String()
	}
	return ""
}

func (s *Service) closeAll() {
	s.lmu.Lock()
	ls := s.lis
	s.lis = map[string]*listener{}
	s.lmu.Unlock()
	for _, l := range ls {
		_ = l.srv.Close()
	}
}

func (s *Service) reverseProxy(l *listener) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			t := l.t.Load()
			ep := t.Endpoints[int(l.rr.Add(1)%uint64(len(t.Endpoints)))]
			pr.Out.URL.Scheme, pr.Out.URL.Host = "http", ep
			pr.Out.Host = pr.In.Host // untouched: the service sees the request the router sent
			for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "Forwarded"} {
				if v, ok := pr.In.Header[h]; ok {
					pr.Out.Header[h] = v
				}
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			if st, _ := resp.Request.Context().Value(stateKey{}).(*proxyState); st != nil && streaming(resp.Header.Get("Content-Type")) {
				st.mu.Lock()
				st.streamed = true
				st.mu.Unlock()
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if st, _ := r.Context().Value(stateKey{}).(*proxyState); st != nil {
				st.mu.Lock()
				st.err = err
				st.mu.Unlock()
			}
			t := l.t.Load()
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = fmt.Fprintf(w, "Kild: %s did not answer (%v). Open its logs in Kild to see why; the request was recorded on its Webhooks tab.\n", t.Name, err)
		},
	}
}

// streaming reports whether a content type is a stream whose body is not kept.
func streaming(ct string) bool {
	mt, _, _ := mime.ParseMediaType(ct)
	return mt == "text/event-stream" || strings.HasPrefix(mt, "application/grpc") || mt == "application/x-ndjson"
}

func upgrade(r *http.Request) bool {
	return r.Header.Get("Upgrade") != "" && strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade")
}

// Hops reads X-Kild-Replay (0 when absent or not a number).
func Hops(h http.Header) int {
	n, _ := strconv.Atoi(strings.TrimSpace(h.Get(HeaderReplay)))
	return max(n, 0)
}

func (t *Target) rule(path string) CaptureRule {
	for i, m := range t.matchers {
		if m.MatchString(path) {
			return t.Rules[i]
		}
	}
	if len(t.Rules) > 0 {
		return t.Rules[0] // the router matched it; keep it with the first rule
	}
	return CaptureRule{Path: "/*"}
}

func (s *Service) serve(l *listener, w http.ResponseWriter, r *http.Request) {
	if workflows.IsPath(r.URL.Path) { // only Kild asks there, and capture rules come before the one that says so (D380)
		http.NotFound(w, r)
		return
	}
	t := l.t.Load()
	// Upgrades (WebSocket) and request streams pass through, never recorded.
	if upgrade(r) || (r.ContentLength < 0 && streaming(r.Header.Get("Content-Type"))) || !Flag.OnFor(s.o.Config, t.Project) {
		if len(t.Endpoints) == 0 {
			notRunning(w, t)
			return
		}
		l.rp.ServeHTTP(w, r)
		return
	}
	ch := s.chain(t.Project, t.Env)
	rule := t.rule(r.URL.Path)
	now := s.o.Now()
	rec := &Record{ID: newRowID(now), Project: t.Project, Env: t.Env, Service: t.Service, Source: RuleSource(t.Service, rule.Path),
		At: now, Method: r.Method, Path: r.URL.EscapedPath(), ContentType: r.Header.Get("Content-Type"), Hops: Hops(r.Header)}
	rec.KeepCount, rec.KeepUntil = keep(s.o.Config, ch, rule.KeepCount, rule.KeepAge, now)
	rec.Parts = Parts{Query: r.URL.RawQuery, Host: r.Host, Remote: remote(r), ReqHeader: r.Header.Clone()}

	if maxHops := SetMaxHops.Get(s.o.Config, config.Instance); rec.Hops >= maxHops {
		msg := fmt.Sprintf("Kild: this request already went through %d replays or forwards (%s), the limit is %d (inspector.replay.max_hops), so it was stopped to break a loop. Point the replay or the capture URL's target somewhere that does not come back here.", rec.Hops, HeaderReplay, maxHops)
		http.Error(w, msg, http.StatusLoopDetected)
		rec.Status, rec.Flags, rec.Error = http.StatusLoopDetected, FlagLoop, "stopped at the replay hop limit"
		s.enqueue(rec)
		return
	}
	limit := SetBodyMax.Get(s.o.Config, ch)
	body := newTee(r.Body, limit)
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = body
	}
	cw := &capWriter{ResponseWriter: w, max: limit}
	st := &proxyState{}
	if len(t.Endpoints) == 0 {
		notRunning(cw, t)
		st.err = errors.New("the service has no running deployment")
	} else {
		cw.st = st
		l.rp.ServeHTTP(cw, r.WithContext(context.WithValue(r.Context(), stateKey{}, st)))
	}
	rec.Duration = s.o.Now().Sub(now)
	body.finish(rec)
	cw.finish(rec)
	st.mu.Lock()
	if st.err != nil {
		rec.Error = st.err.Error()
		if !rec.Has(FlagIncomplete) {
			rec.Flags |= FlagFailed
		}
	}
	st.mu.Unlock()
	s.enqueue(rec)
}

func notRunning(w http.ResponseWriter, t *Target) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Retry-After", "5")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = fmt.Fprintf(w, "Kild: %s has no running deployment right now. Deploy it, or open its logs in Kild to see why it stopped.\n", t.Name)
}

// keep is a recording's count and deadline: the rule's, else the settings'.
func keep(cfg *config.Resolver, ch config.Chain, count int, ageMs int64, now time.Time) (int, time.Time) {
	if count <= 0 {
		count = SetKeepCount.Get(cfg, ch)
	}
	age := time.Duration(ageMs) * time.Millisecond
	if age <= 0 {
		age = SetKeepAge.Get(cfg, ch)
	}
	return count, now.Add(age)
}

// remote is the client address the router saw (the first X-Forwarded-For entry), else the peer.
func remote(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		first, _, _ := strings.Cut(xff, ",")
		return strings.TrimSpace(first)
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}

// tee keeps the first max bytes of a body it passes on, its full length and SHA-256.
type tee struct {
	mu  sync.Mutex // the transport may still read while the handler records
	r   io.ReadCloser
	max int
	buf bytes.Buffer
	n   int64
	h   hash.Hash
	eof bool
	err error
}

func newTee(r io.ReadCloser, max int) *tee { return &tee{r: r, max: max, h: sha256.New()} }

func (t *tee) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	t.mu.Lock()
	defer t.mu.Unlock()
	if n > 0 {
		t.n += int64(n)
		t.h.Write(p[:n])
		if room := t.max - t.buf.Len(); room > 0 {
			t.buf.Write(p[:min(n, room)])
		}
	}
	switch {
	case err == io.EOF:
		t.eof = true
	case err != nil && t.err == nil:
		t.err = err
	}
	return n, err
}

func (t *tee) Close() error { return t.r.Close() }

// finish copies what was read into rec. A body the client did not finish
// sending is marked incomplete; one longer than max, truncated.
func (t *tee) finish(rec *Record) {
	if t.r == nil || t.r == http.NoBody {
		rec.ReqSHA256 = hex.EncodeToString(sha256.New().Sum(nil))
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	rec.ReqBytes = t.n
	rec.Parts.ReqBody = bytes.Clone(t.buf.Bytes())
	if t.n > int64(t.buf.Len()) {
		rec.Flags |= FlagTruncated
	}
	if t.err != nil && !errors.Is(t.err, http.ErrBodyReadAfterClose) {
		rec.Flags |= FlagIncomplete
		rec.Error = "the client left before sending the whole body: " + t.err.Error()
	}
	if t.eof {
		rec.ReqSHA256 = hex.EncodeToString(t.h.Sum(nil))
	}
}

// capWriter passes the answer on and keeps its status, headers and first max bytes.
type capWriter struct {
	http.ResponseWriter
	max    int
	st     *proxyState
	status int
	buf    bytes.Buffer
	n      int64
}

func (c *capWriter) WriteHeader(code int) {
	if c.status == 0 && code >= 200 {
		c.status = code
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *capWriter) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	n, err := c.ResponseWriter.Write(p)
	c.n += int64(n)
	if room := c.max - c.buf.Len(); room > 0 && !c.streamed() {
		c.buf.Write(p[:min(n, room)])
	}
	return n, err
}

func (c *capWriter) streamed() bool {
	if c.st == nil {
		return false
	}
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	return c.st.streamed
}

func (c *capWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the connection.
func (c *capWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *capWriter) finish(rec *Record) {
	rec.Status, rec.RespBytes = c.status, c.n
	rec.Parts.RespHeader = c.Header().Clone()
	if c.streamed() {
		rec.Flags |= FlagStreamed
		return
	}
	rec.Parts.RespBody = bytes.Clone(c.buf.Bytes())
	if c.n > int64(c.buf.Len()) {
		rec.Flags |= FlagRespTruncated
	}
}
