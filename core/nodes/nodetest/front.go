package nodetest

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Front is what stands between a node and the dashboard's address: a reverse
// proxy that ends the outer TLS and passes WebSocket messages on, as Cloudflare
// Tunnel, Caddy or nginx do, and that does to them whatever a test asks.
type Front struct {
	URL   string
	Trust *tls.Config // for whoever dials it; nil when it speaks http

	Answer atomic.Pointer[http.HandlerFunc]       // answers in Kild's place
	Change atomic.Pointer[func(Message) [][]byte] // what is passed on instead of a message
	From   atomic.Pointer[string]                 // X-Forwarded-For; nil: what the caller wrote there, else 198.51.100.7
	Rate   atomic.Int64                           // bytes a second and connection each way, 0: as fast as it can

	Opened atomic.Int64 // WebSockets so far
	Quiet  atomic.Int64 // the longest time an open one carried nothing, in ns

	mu   sync.Mutex
	open map[*websocket.Conn]struct{}
}

// Message is one WebSocket message on its way through.
type Message struct {
	Conn   int64 // the number of its WebSocket, from 1
	ToKild bool
	Data   []byte
}

// NewFront starts one. serve is the API's route: it gets who the proxy says sent
// a request, and what it returns is a problem to answer with; status 0: none.
func NewFront(t testing.TB, secure bool, serve func(w http.ResponseWriter, r *http.Request, from netip.Addr) (status int, code, detail string)) *Front {
	t.Helper()
	f := &Front{open: map[*websocket.Conn]struct{}{}}
	inner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		from, _ := netip.ParseAddr(r.Header.Get("X-Forwarded-For"))
		if status, code, detail := serve(w, r, from); status != 0 {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "detail": detail})
		}
	}))
	outer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { f.pass(w, r, inner.URL) }))
	if secure {
		outer.StartTLS()
		f.Trust = outer.Client().Transport.(*http.Transport).TLSClientConfig
	} else {
		outer.Start()
	}
	f.URL = outer.URL
	t.Cleanup(func() { f.Cut(); outer.Close(); inner.Close() })
	return f
}

// Cut ends every connection, as a proxy that restarts.
func (f *Front) Cut() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for c := range f.open {
		go func() { _ = c.CloseNow() }()
	}
}

// Open is how many WebSockets there are.
func (f *Front) Open() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.open)
}

func (f *Front) keep(c *websocket.Conn) (drop func()) {
	c.SetReadLimit(-1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.open[c] = struct{}{}
	return func() {
		_ = c.CloseNow()
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.open, c)
	}
}

func (f *Front) pass(w http.ResponseWriter, r *http.Request, kild string) {
	if a := f.Answer.Load(); a != nil {
		(*a)(w, r)
		return
	}
	from := cmp.Or(r.Header.Get("X-Forwarded-For"), "198.51.100.7")
	if p := f.From.Load(); p != nil {
		from = *p
	}
	h := r.Header.Clone()
	h.Set("X-Forwarded-For", from)
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, kild+r.URL.Path, nil)
		req.Header = h
		res, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		copyAnswer(w, res)
		return
	}
	for _, k := range []string{"Connection", "Upgrade", "Sec-Websocket-Key", "Sec-Websocket-Version", "Sec-Websocket-Extensions", "Sec-Websocket-Protocol"} {
		h.Del(k) // the next hop has its own
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	defer cancel()
	in, res, err := websocket.Dial(ctx, kild+r.URL.Path, &websocket.DialOptions{HTTPHeader: h, Subprotocols: r.Header.Values("Sec-Websocket-Protocol"), CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		if res == nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		copyAnswer(w, res)
		return
	}
	defer f.keep(in)()
	out, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{in.Subprotocol()}, InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer f.keep(out)()
	number := f.Opened.Add(1)
	last := atomic.Int64{}
	last.Store(time.Now().UnixNano())
	copyAll := func(to, from *websocket.Conn, toKild bool) {
		defer cancel()
		for {
			kind, b, err := from.Read(ctx)
			if err != nil {
				return
			}
			now := time.Now().UnixNano()
			for quiet := now - last.Swap(now); ; {
				if was := f.Quiet.Load(); was >= quiet || f.Quiet.CompareAndSwap(was, quiet) {
					break
				}
			}
			parts := [][]byte{b}
			if c := f.Change.Load(); c != nil {
				parts = (*c)(Message{number, toKild, b})
			}
			for _, p := range parts {
				if rate := f.Rate.Load(); rate > 0 {
					time.Sleep(time.Duration(int64(len(p)) * int64(time.Second) / rate))
				}
				if to.Write(ctx, kind, p) != nil {
					return
				}
			}
		}
	}
	go copyAll(in, out, true)
	copyAll(out, in, false)
}

func copyAnswer(w http.ResponseWriter, res *http.Response) {
	defer func() { _ = res.Body.Close() }()
	b := make([]byte, 4<<10)
	n, _ := res.Body.Read(b)
	w.Header().Set("Content-Type", res.Header.Get("Content-Type"))
	w.WriteHeader(res.StatusCode)
	_, _ = w.Write(b[:n])
}
