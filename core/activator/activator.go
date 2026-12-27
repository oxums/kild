// Package activator holds traffic for workloads that sleep (scale to zero)
// and replays it once they are awake, so the first request after a sleep
// gets a slow answer instead of an error (docs/06 "Wake on request").
//
// Design, after Knative's activator (knative.dev/docs/serving/architecture:
// a sleeping revision's endpoints point at the activator, which buffers
// requests, asks for scale-up and proxies to the pod once ready) and Fly.io's
// autostop/autostart (fly-proxy starts the machine on a request, holds the
// connection meanwhile): while a deployment sleeps, its route endpoints are
// this package's listeners, one per (deployment, port, protocol). That makes
// the activator work behind any router with no header contract: whatever
// connects to a listener is traffic for that target.
//
//   - HTTP: the request is held (not read) in a bounded set, the wake is
//     started once for all waiters, and when the workload is ready the
//     request is proxied to it unchanged (WebSocket upgrades included).
//     A wake that takes longer than the max wait answers 503 with
//     Retry-After and the reason.
//   - HTTP, a browser loading a page (D373): held for some seconds only, then
//     it gets a page that says what the wake waits for and loads again by
//     itself until the service answers (page.go).
//   - TCP: the connection is accepted and held the same way, then spliced.
//
// The router gets the real endpoints right after the wake; the listener stays
// until it has them and is then closed gracefully (held requests finish).
package activator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/core/router"
)

// Key names one target: a deployment's port in one protocol ("http", "tcp").
type Key struct {
	Deployment string
	Port       int
	Proto      string
}

func (k Key) String() string { return k.Deployment + ":" + k.Proto + ":" + strconv.Itoa(k.Port) }

// WakeFunc wakes a target (once for every caller waiting on it) and returns
// the address ("ip:port") to forward to. It honours ctx's deadline.
type WakeFunc func(ctx context.Context, k Key) (string, error)

// Options tune an Activator; the funcs are read on every use so config
// changes apply at once.
type Options struct {
	Bind    func() string        // listen host; "" = 127.0.0.1
	MaxWait func() time.Duration // longest a request is held
	MaxHeld func() int           // requests held at once per target; past it: 503
	Label   func(Key) string     // the service's name, for messages
	Log     *slog.Logger
	// Traffic, when set, is called for every request or connection a
	// listener takes (the engine counts it as activity).
	Traffic func(Key)
	// Status is what the wake of a target does now. nil: the page shows no steps.
	Status func(Key) Status
	// Page is the page for a browser and the seconds until it loads again. nil or
	// "": everybody gets the plain answer.
	Page func(Key, Page) (html string, retry int)
	// PageAfter is how long after the start of a wake a page load gets its page.
	PageAfter func(Key) time.Duration
	// Link is where the person who sent r reads why a wake failed; "" for strangers.
	Link func(r *http.Request, k Key) string
	// ServerTiming says whether a woken target's answer carries Server-Timing
	// kild-wake (D168, net.server_timing); nil: it does.
	ServerTiming func(Key) bool
}

// Activator owns the listeners.
type Activator struct {
	wake WakeFunc
	o    Options
	mu   sync.Mutex
	lis  map[Key]*listener
}

type listener struct {
	key  Key
	ln   net.Listener
	srv  *http.Server // http targets
	held atomic.Int64
	wg   sync.WaitGroup
}

// New returns an Activator.
func New(wake WakeFunc, o Options) *Activator {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Label == nil {
		o.Label = func(Key) string { return "the service" }
	}
	return &Activator{wake: wake, o: o, lis: map[Key]*listener{}}
}

// Endpoint returns the address routers should send k's traffic to,
// opening its listener on first use.
func (a *Activator) Endpoint(k Key) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if l := a.lis[k]; l != nil {
		return l.ln.Addr().String(), nil
	}
	host := "127.0.0.1"
	if a.o.Bind != nil && a.o.Bind() != "" {
		host = a.o.Bind()
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		return "", fmt.Errorf("activator: listen on %s (deploy.sleep.activator_bind): %w", host, err)
	}
	l := &listener{key: k, ln: ln}
	a.lis[k] = l
	if k.Proto == "tcp" {
		l.wg.Add(1)
		go a.serveTCP(l)
	} else {
		l.srv = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { a.serveHTTP(l, w, r) }),
			ReadHeaderTimeout: 30 * time.Second}
		go func() { _ = l.srv.Serve(ln) }()
	}
	a.o.Log.Debug("activator listening", "target", k.String(), "addr", ln.Addr().String())
	return ln.Addr().String(), nil
}

// Retain closes every listener whose key is not in keep (gracefully: held
// requests are forwarded first).
func (a *Activator) Retain(keep map[Key]bool) {
	a.mu.Lock()
	var closing []*listener
	for k, l := range a.lis {
		if !keep[k] {
			closing = append(closing, l)
			delete(a.lis, k)
		}
	}
	a.mu.Unlock()
	for _, l := range closing {
		go l.close(a.maxWait() + 5*time.Second)
	}
}

// Held reports how many requests wait for a deployment now (all its targets).
func (a *Activator) Held(depID string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for k, l := range a.lis {
		if k.Deployment == depID {
			n += int(l.held.Load())
		}
	}
	return n
}

// Close stops every listener at once.
func (a *Activator) Close() {
	a.Retain(nil)
}

func (l *listener) close(grace time.Duration) {
	if l.srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), grace)
		defer cancel()
		_ = l.srv.Shutdown(ctx)
		return
	}
	_ = l.ln.Close()
	l.wg.Wait()
}

func (a *Activator) maxWait() time.Duration {
	if a.o.MaxWait != nil {
		if d := a.o.MaxWait(); d > 0 {
			return d
		}
	}
	return time.Minute
}

func (a *Activator) maxHeld() int64 {
	if a.o.MaxHeld != nil {
		if n := a.o.MaxHeld(); n > 0 {
			return int64(n)
		}
	}
	return 1000
}

// hold admits one waiter or reports that the target is full.
func (a *Activator) hold(l *listener) bool {
	if l.held.Add(1) > a.maxHeld() {
		l.held.Add(-1)
		return false
	}
	if a.o.Traffic != nil {
		a.o.Traffic(l.key)
	}
	return true
}

// ErrFull is returned when a target holds as many requests as it may.
var ErrFull = errors.New("too many requests are waiting for this service to wake")

func (a *Activator) await(ctx context.Context, l *listener) (string, time.Duration, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, a.maxWait())
	defer cancel()
	addr, err := a.wake(ctx, l.key)
	return addr, time.Since(start), err
}

func (a *Activator) serveHTTP(l *listener, w http.ResponseWriter, r *http.Request) {
	name := a.o.Label(l.key)
	load := a.o.Page != nil && pageLoad(r)
	if !a.hold(l) {
		if load && a.page(l, w, r, PageWaking, nil) { // it need not be held to wait
			return
		}
		unavailable(w, fmt.Sprintf("%s is waking up and already holds %d requests (deploy.sleep.max_held). Retry in a few seconds.", name, a.maxHeld()), 2)
		return
	}
	defer l.held.Add(-1)
	var addr string
	var took time.Duration
	var err error
	if load {
		var waits bool
		if addr, took, waits, err = a.awaitPage(r.Context(), l); waits {
			if a.page(l, w, r, PageWaking, nil) {
				return
			}
			addr, took, err = a.await(r.Context(), l)
		}
	} else {
		addr, took, err = a.await(r.Context(), l)
	}
	if err != nil {
		if r.Context().Err() != nil {
			return // the client gave up
		}
		a.o.Log.Warn("wake failed", "target", l.key.String(), "err", err)
		if load && a.page(l, w, r, PageFailed, err) || formPost(r) && a.page(l, w, r, PageNotSent, err) {
			return
		}
		if f := (*Failure)(nil); errors.As(err, &f) { // whoever asks may be a stranger
			msg := name + " was asleep and could not be started. " + f.Visitor
			if f.Reason != "schedule" {
				msg += " Its owner can open its deploy logs in Kild to see why."
			}
			unavailable(w, msg, max(5, int((f.Again+time.Second-1)/time.Second)))
			return
		}
		unavailable(w, fmt.Sprintf("%s was asleep and did not wake in time: %v. Open its deploy logs in Kild to see why; "+
			"raise deploy.sleep.wake_timeout if it needs longer to start, or turn off Sleep when idle in Settings → Resources.", name, err), 5)
		return
	}
	w.Header().Set(HeaderWake, took.Round(time.Millisecond).String())
	if a.o.ServerTiming == nil || a.o.ServerTiming(l.key) { // before the target's own headers, which the proxy adds after it
		w.Header().Add(router.ServerTimingHeader, router.ServerTiming("kild-wake", took))
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = "http", addr
			pr.Out.Host = pr.In.Host // keep the public host, as the router would
			pr.Out.Header["X-Forwarded-For"] = pr.In.Header["X-Forwarded-For"]
			pr.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if load && a.page(l, w, r, PageWaking, nil) {
				return
			}
			unavailable(w, fmt.Sprintf("%s woke up but did not answer (%v). It may still be starting; retry, or check its logs.", name, err), 2)
		},
	}
	rp.ServeHTTP(w, r)
}

func unavailable(w http.ResponseWriter, msg string, retry int) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", strconv.Itoa(retry))
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = io.WriteString(w, "Kild: "+msg+"\n")
}

func (a *Activator) serveTCP(l *listener) {
	defer l.wg.Done()
	for {
		c, err := l.ln.Accept()
		if err != nil {
			return
		}
		l.wg.Add(1)
		go func() {
			defer l.wg.Done()
			a.spliceTCP(l, c)
		}()
	}
}

func (a *Activator) spliceTCP(l *listener, c net.Conn) {
	defer func() { _ = c.Close() }()
	if !a.hold(l) {
		return
	}
	addr, _, err := a.await(context.Background(), l)
	l.held.Add(-1)
	if err != nil {
		a.o.Log.Warn("wake failed (tcp)", "target", l.key.String(), "err", err)
		return
	}
	up, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		return
	}
	defer func() { _ = up.Close() }()
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if t, ok := dst.(*net.TCPConn); ok {
			_ = t.CloseWrite()
		}
		done <- struct{}{}
	}
	go cp(up, c)
	go cp(c, up)
	<-done
	<-done
}
