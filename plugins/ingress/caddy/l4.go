package caddy

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// TCP proxies (L4 routes) are plain listeners that splice each connection to
// an endpoint, round robin. Caddy's own L4 app is a separate plugin
// (mholt/caddy-l4); a TCP splice is a few lines and keeps the build lean.
// Endpoint changes swap the list in place: no listener is reopened.

type l4Proxy struct {
	ln     net.Listener
	eps    atomic.Pointer[[]string]
	next   atomic.Uint64
	dialMs atomic.Int64
	wg     sync.WaitGroup
}

type l4Set struct {
	mu      sync.Mutex
	proxies map[uint32]*l4Proxy
	errs    map[string]string // route id → why it is not listening
}

func newL4Set() *l4Set { return &l4Set{proxies: map[uint32]*l4Proxy{}, errs: map[string]string{}} }

// apply opens, updates and closes listeners to match routes.
func (s *l4Set) apply(bind string, routes []*ingressv1.L4Route, dialMs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	want := map[uint32]*ingressv1.L4Route{}
	for _, rt := range routes {
		want[rt.Port] = rt
	}
	for port, p := range s.proxies {
		if want[port] == nil {
			p.close()
			delete(s.proxies, port)
		}
	}
	s.errs = map[string]string{}
	for port, rt := range want {
		var addrs []string
		for _, e := range liveEndpoints(rt.Endpoints) {
			addrs = append(addrs, e.Address)
		}
		p := s.proxies[port]
		if p == nil {
			ln, err := net.Listen("tcp", net.JoinHostPort(bind, strconv.Itoa(int(port))))
			if err != nil {
				s.errs[rt.Id] = listenHint(port, err)
				continue
			}
			p = &l4Proxy{ln: ln}
			p.eps.Store(&addrs)
			p.dialMs.Store(int64(dialMs))
			s.proxies[port] = p
			p.wg.Add(1)
			go p.serve()
		}
		p.dialMs.Store(int64(dialMs))
		p.eps.Store(&addrs)
	}
}

func (s *l4Set) status(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.errs[id]
}

func (s *l4Set) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for port, p := range s.proxies {
		p.close()
		delete(s.proxies, port)
	}
}

func (p *l4Proxy) close() {
	_ = p.ln.Close()
	p.wg.Wait()
}

func (p *l4Proxy) serve() {
	defer p.wg.Done()
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		go p.splice(c)
	}
}

func (p *l4Proxy) splice(c net.Conn) {
	defer func() { _ = c.Close() }()
	eps := *p.eps.Load()
	if len(eps) == 0 {
		return // no running deployment: refuse by closing
	}
	up, err := net.DialTimeout("tcp", eps[p.next.Add(1)%uint64(len(eps))], time.Duration(p.dialMs.Load())*time.Millisecond)
	if err != nil {
		return
	}
	defer func() { _ = up.Close() }()
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if t, ok := dst.(*net.TCPConn); ok {
			_ = t.CloseWrite() // pass the half-close on, so request/response protocols finish cleanly
		}
		done <- struct{}{}
	}
	go cp(up, c)
	go cp(c, up)
	<-done
	<-done
}

// listenHint explains a failed listen with the fix.
func listenHint(port uint32, err error) string {
	switch {
	case errors.Is(err, syscall.EADDRINUSE) || strings.Contains(err.Error(), "Only one usage of each socket address"): // Linux, Windows
		return fmt.Sprintf("port %d is already in use on this host, so the proxy can't listen there. Find the program with `ss -ltnp 'sport = :%d'` and stop it, "+
			"or give the proxy another port: in the service's Settings › Networking, delete it and add it again (Kild picks a free port)", port, port)
	case errors.Is(err, syscall.EACCES):
		return fmt.Sprintf("port %d needs privileges: run Kild as root, or give it the right with `setcap cap_net_bind_service=+ep $(command -v kild)`, or use a port above 1023", port)
	}
	return fmt.Sprintf("cannot listen on port %d: %v", port, err)
}
