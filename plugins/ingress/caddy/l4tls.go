package caddy

import (
	"context"
	"crypto/tls"
	"net"
	"strings"
	"sync"
	"time"

	caddyv2 "github.com/caddyserver/caddy/v2"

	rules "github.com/lu2000luk/kild/core/router"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// L4 routes with tls_terminate (D317): TCP services such as a KV's Redis
// connection string share the HTTPS port by server name, the way Envoy's and
// HAProxy's SNI routing do it. While the table has one, a Caddy listener
// wrapper sits after Caddy's TLS listener: it finishes each handshake, keeps
// the connections whose server name belongs to such a route and splices them
// to an endpoint, and hands every other connection to Caddy unchanged.
// Certificates are Caddy's own (automatic HTTPS), as for an HTTP host. Spliced
// connections are the router's, so a Caddy reload leaves them open.

func init() { caddyv2.RegisterModule(sniWrapper{}) }

type sniWrapper struct {
	HandshakeMillis int `json:"handshake_ms,omitempty"`
}

func (sniWrapper) CaddyModule() caddyv2.ModuleInfo {
	return caddyv2.ModuleInfo{ID: "caddy.listeners.kild_sni", New: func() caddyv2.Module { return new(sniWrapper) }}
}

// sniOpen are the open listeners by address. Caddy opens the next one before
// it closes the last, which passes on the connections it still has in hand.
var sniOpen = struct {
	sync.Mutex
	at map[string]*sniListener
}{at: map[string]*sniListener{}}

func (w sniWrapper) WrapListener(ln net.Listener) net.Listener {
	l := &sniListener{Listener: ln, handshake: time.Duration(max(w.HandshakeMillis, 100)) * time.Millisecond, out: make(chan accepted), done: make(chan struct{})}
	sniOpen.Lock()
	sniOpen.at[ln.Addr().String()] = l
	sniOpen.Unlock()
	go l.serve()
	return l
}

type accepted struct {
	c   net.Conn
	err error
}

type sniListener struct {
	net.Listener
	handshake time.Duration
	out       chan accepted
	done      chan struct{}
	once      sync.Once
}

// serve accepts in the background, so a slow handshake holds up nobody else.
func (l *sniListener) serve() {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			if !l.send(accepted{err: err}) {
				return
			}
			continue
		}
		go l.route(c)
	}
}

func (l *sniListener) send(a accepted) bool {
	select {
	case l.out <- a:
		return true
	case <-l.done:
	}
	if a.c != nil {
		sniOpen.Lock()
		next := sniOpen.at[l.Addr().String()]
		sniOpen.Unlock()
		if next != nil && next != l {
			return next.send(a)
		}
		_ = a.c.Close() // no TCP route is left, or Caddy stops
	}
	return false
}

func (l *sniListener) route(c net.Conn) {
	t, ok := c.(*tls.Conn)
	if ok {
		ctx, cancel := context.WithTimeout(context.Background(), l.handshake)
		err := t.HandshakeContext(ctx)
		cancel()
		// A failed handshake goes on to net/http, which reports it as without this wrapper.
		if r := active.Load(); err == nil && r != nil && r.l4.take(t) {
			return
		}
	}
	l.send(accepted{c: c})
}

func (l *sniListener) Accept() (net.Conn, error) {
	select {
	case a := <-l.out:
		return a.c, a.err
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *sniListener) Close() error {
	l.once.Do(func() {
		sniOpen.Lock()
		if a := l.Addr().String(); sniOpen.at[a] == l {
			delete(sniOpen.at, a)
		}
		sniOpen.Unlock()
		close(l.done)
	})
	return l.Listener.Close()
}

// take splices a handshaken connection when its server name has a route.
func (s *l4Set) take(c *tls.Conn) bool {
	s.mu.Lock()
	p := s.tls[strings.ToLower(c.ConnectionState().ServerName)]
	if p != nil {
		p.wg.Add(1)
	}
	s.mu.Unlock()
	if p == nil {
		return false
	}
	go p.splice(c)
	return true
}

// applyTLS opens, updates and closes the server names. Callers hold s.mu.
func (s *l4Set) applyTLS(o *l4Opts, want map[string]*ingressv1.L4Route) {
	for host, p := range s.tls {
		if want[host] == nil {
			p.close()
			delete(s.tls, host)
		}
	}
	for host, rt := range want {
		p := s.tls[host]
		if p == nil {
			p = &l4Proxy{done: make(chan struct{}), conns: map[net.Conn]struct{}{}}
			p.route.Store(rt)
			p.opts.Store(o)
			s.tls[host] = p
			p.wg.Add(1)
			go p.probe()
		}
		p.opts.Store(o)
		p.route.Store(rt)
		p.st.keep(rt.Endpoints)
	}
}

// sniHosts adds the server names of the table's TLS-terminated L4 routes to
// the certificates Caddy manages: those from the local CA and those from the
// ACME CA (a DNS-01 wildcard may already cover one). any: the table has some.
func (c *Config) sniHosts(snap *ingressv1.RouteSnapshot, seen map[string]bool, wildcards []string) (internal, public []string, any bool) {
	for _, rt := range snap.GetL4Routes() {
		if !rt.TlsTerminate {
			continue
		}
		any = true
		h := strings.ToLower(rt.ServerName)
		switch {
		case seen[h] || rules.Covers(wildcards, h):
		case c.internalHost(h):
			internal = append(internal, h)
		default:
			public = append(public, h)
		}
		seen[h] = true
	}
	return internal, public, any
}
