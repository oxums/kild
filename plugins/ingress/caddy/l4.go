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
	"time"

	"github.com/lu2000luk/kild/core/netx"
	"github.com/lu2000luk/kild/core/portprobe"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// TCP proxies (L4 routes) are plain listeners that splice each connection to
// an endpoint, round robin, trying the next endpoint when one refuses.
// Caddy's own L4 app is a separate plugin (mholt/caddy-l4); a TCP splice is a
// few lines and keeps the build lean. Endpoint changes swap the route in
// place: no listener is reopened. An empty bind host opens 0.0.0.0 and [::]
// as two sockets (core/netx: WSL's relay mirrors a dual-stack socket on ::1 only).
//
// Each port keeps what it saw (l4Stats): connections, the last failed and
// the last good connect to an endpoint, reported in RouteStatus.l4. Active
// endpoints whose last connect failed, or that no connection has tried yet,
// are probed with a bare connect every l4ProbeMillis (Envoy's and HAProxy's
// TCP connect check); endpoints known good are not, so an app that logs every
// connection (PostgreSQL's "incomplete startup packet") is not spammed, and
// the activator is never probed (that would wake the service). A probe that
// fails is nobody's connection: it changes the port's state only. No line in
// the service's logs, so no failed request in its metrics either; the engine
// logs a change of that state once (core/deploy/listen.go).

// l4Opts are the router settings the proxies follow.
type l4Opts struct {
	bind      string
	dialMs    int
	probeMs   int
	logMs     int
	udpIdleMs int
	udpMax    int
	udpBuf    int
	// log writes a line to the service's logs (as an access-log entry).
	log func(*ingressv1.AccessLogEntry)
}

// l4Stats is what a public port saw, for its status.
type l4Stats struct {
	conns, failures, refused atomic.Uint64
	active                   atomic.Int64

	mu            sync.Mutex
	errMsg, errEp string
	errMs, okMs   int64
	good          map[string]bool // endpoint → its last connect succeeded
	logMs         int64           // the last failure line written
	quiet         int             // failures not written since
}

// dialed records a connect to ep and, at most once per logMs, writes why a
// client's failed to the service's logs. client nil: a probe, or a reply.
func (st *l4Stats) dialed(rt *ingressv1.L4Route, ep *ingressv1.Endpoint, client net.Addr, err error, o *l4Opts) {
	now := time.Now().UnixMilli()
	st.mu.Lock()
	if st.good == nil {
		st.good = map[string]bool{}
	}
	if err == nil {
		st.okMs, st.good[ep.Address] = now, true
		st.mu.Unlock()
		return
	}
	st.errMsg, st.errEp, st.errMs, st.good[ep.Address] = err.Error(), ep.Address, now, false
	st.mu.Unlock()
	if client == nil {
		return
	}
	st.failures.Add(1)
	quiet, ok := st.throttle(now, o)
	if !ok {
		return
	}
	msg := fmt.Sprintf(" from %s → %s: %v. Is the app listening on port %s on 0.0.0.0 (not 127.0.0.1)?", client, ep.Address, err, portOf(ep.Address))
	if quiet > 0 {
		msg += fmt.Sprintf(" (%d more failures since the last line)", quiet)
	}
	o.log(&ingressv1.AccessLogEntry{TimeMs: now, RouteId: rt.Id, DeploymentId: ep.DeploymentId, Replica: ep.Replica,
		Method: "TCP", Host: rt.Protocol + "/" + strconv.Itoa(int(rt.Port)), Path: msg, Status: 502, RemoteAddr: addrString(client)})
}

// throttle allows one line per logMs: ok, and how many were held back since.
func (st *l4Stats) throttle(now int64, o *l4Opts) (int, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if o.log == nil || now-st.logMs < int64(max(o.logMs, 0)) {
		st.quiet++
		return 0, false
	}
	quiet := st.quiet
	st.logMs, st.quiet = now, 0
	return quiet, true
}

// limited writes, at most once per logMs, that a new UDP client was turned
// away at the session limit (to the service's logs, through one of its endpoints).
func (st *l4Stats) limited(rt *ingressv1.L4Route, ep *ingressv1.Endpoint, o *l4Opts) {
	now := time.Now().UnixMilli()
	if _, ok := st.throttle(now, o); !ok {
		return
	}
	o.log(&ingressv1.AccessLogEntry{TimeMs: now, RouteId: rt.Id, DeploymentId: ep.DeploymentId, Replica: ep.Replica, Method: "UDP",
		Host: "udp/" + strconv.Itoa(int(rt.Port)), Status: 503,
		Path: fmt.Sprintf(" new client dropped: this port has %d UDP sessions, the limit. If these are real players, raise udpMaxSessions in the Caddy router's settings (Settings › Components › n/caddy)", o.udpMax)})
}

func (st *l4Stats) status(addrs []string, endpoints int) *ingressv1.L4Status {
	st.mu.Lock()
	defer st.mu.Unlock()
	return &ingressv1.L4Status{Listening: len(addrs) > 0, ListenAddresses: addrs, Endpoints: uint32(endpoints),
		LastDialError: st.errMsg, LastDialErrorMs: st.errMs, LastDialErrorEndpoint: st.errEp, LastDialOkMs: st.okMs,
		Connections: st.conns.Load(), DialFailures: st.failures.Load(), Active: uint32(max(st.active.Load(), 0)), Refused: st.refused.Load()}
}

// keep forgets endpoints that left the route.
func (st *l4Stats) keep(eps []*ingressv1.Endpoint) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for a := range st.good {
		if !hasAddress(eps, a) {
			delete(st.good, a)
		}
	}
}

func (st *l4Stats) isGood(addr string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.good[addr]
}

func hasAddress(eps []*ingressv1.Endpoint, a string) bool {
	for _, e := range eps {
		if e.Address == a {
			return true
		}
	}
	return false
}

func portOf(addr string) string {
	_, p, _ := net.SplitHostPort(addr)
	return p
}

func addrString(a net.Addr) string {
	if a == nil {
		return ""
	}
	return a.String()
}

type l4Proxy struct {
	ln    net.Listener
	free  func() // tells core/portprobe that the port is closed
	addrs []string
	route atomic.Pointer[ingressv1.L4Route]
	opts  atomic.Pointer[l4Opts]
	next  atomic.Uint64
	st    l4Stats
	done  chan struct{}
	wg    sync.WaitGroup

	mu     sync.Mutex
	conns  map[net.Conn]struct{} // client and upstream sides, closed with the proxy
	closed bool
}

type l4Set struct {
	mu      sync.Mutex
	bind    string
	proxies map[uint32]*l4Proxy
	tls     map[string]*l4Proxy // server name → proxy on the HTTPS port (l4tls.go)
	byID    map[string]uint32   // route id → port
	errs    map[string]string   // route id → why it is not listening
}

func newL4Set() *l4Set {
	return &l4Set{proxies: map[uint32]*l4Proxy{}, tls: map[string]*l4Proxy{}, byID: map[string]uint32{}, errs: map[string]string{}}
}

// apply opens, updates and closes listeners to match routes. A new bind host
// reopens every listener.
func (s *l4Set) apply(o l4Opts, routes []*ingressv1.L4Route) {
	s.mu.Lock()
	defer s.mu.Unlock()
	want := map[uint32]*ingressv1.L4Route{}
	names := map[string]*ingressv1.L4Route{}
	for _, rt := range routes {
		if rt.TlsTerminate {
			names[strings.ToLower(rt.ServerName)] = rt
			continue
		}
		want[rt.Port] = rt
	}
	s.applyTLS(&o, names)
	for port, p := range s.proxies {
		if want[port] == nil || o.bind != s.bind {
			p.close()
			delete(s.proxies, port)
		}
	}
	s.bind = o.bind
	s.errs, s.byID = map[string]string{}, map[string]uint32{}
	for port, rt := range want {
		s.byID[rt.Id] = port
		p := s.proxies[port]
		if p == nil {
			var ln net.Listener
			free, err := portprobe.Hold("tcp", int(port), func() (err error) {
				ln, err = netx.Listen("tcp", net.JoinHostPort(o.bind, strconv.Itoa(int(port))))
				return err
			})
			if err != nil {
				s.errs[rt.Id] = listenHint("tcp", port, err)
				continue
			}
			p = &l4Proxy{ln: ln, free: free, addrs: netx.Addrs(ln), done: make(chan struct{}), conns: map[net.Conn]struct{}{}}
			p.route.Store(rt)
			p.opts.Store(&o)
			s.proxies[port] = p
			p.wg.Add(2)
			go p.serve()
			go p.probe()
		}
		p.opts.Store(&o)
		p.route.Store(rt)
		p.st.keep(rt.Endpoints)
	}
}

// status is why the route isn't listening ("" when it is) and what its port saw.
func (s *l4Set) status(id string) (string, *ingressv1.L4Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if msg := s.errs[id]; msg != "" {
		return msg, &ingressv1.L4Status{}
	}
	p := s.proxies[s.byID[id]]
	for _, t := range s.tls {
		if t.route.Load().Id == id {
			p = t
		}
	}
	if p == nil {
		return "", nil
	}
	return "", p.st.status(p.addrs, len(liveEndpoints(p.route.Load().Endpoints)))
}

func (s *l4Set) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for port, p := range s.proxies {
		p.close()
		delete(s.proxies, port)
	}
	for host, p := range s.tls {
		p.close()
		delete(s.tls, host)
	}
}

// close stops accepting, closes every spliced connection and waits for them.
func (p *l4Proxy) close() {
	close(p.done)
	if p.ln != nil { // nil: a server name on the HTTPS port
		_ = p.ln.Close()
		p.free()
	}
	p.mu.Lock()
	p.closed = true
	for c := range p.conns {
		_ = c.Close()
	}
	p.mu.Unlock()
	p.wg.Wait()
}

// track registers c to be closed with the proxy; false once it is closing.
func (p *l4Proxy) track(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.conns[c] = struct{}{}
	return true
}

func (p *l4Proxy) untrack(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
	_ = c.Close()
}

// serve accepts until the listener closes. Other accept errors (EMFILE when
// the process runs out of file descriptors) back off and retry, as net/http
// does, so the port never silently stops answering.
func (p *l4Proxy) serve() {
	defer p.wg.Done()
	var delay time.Duration
	for {
		c, err := p.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			delay = min(max(2*delay, 5*time.Millisecond), time.Second)
			select {
			case <-p.done:
				return
			case <-time.After(delay):
			}
			continue
		}
		delay = 0
		p.wg.Add(1)
		go p.splice(c)
	}
}

func (p *l4Proxy) splice(c net.Conn) {
	defer p.wg.Done()
	if !p.track(c) {
		_ = c.Close()
		return
	}
	defer p.untrack(c)
	rt, o := p.route.Load(), p.opts.Load()
	var head []byte // what the client said before it was clear that it is one
	if d := portprobe.At("tcp", int(rt.Port)); d != nil {
		answered, read := d.Meet(c)
		if answered {
			return // Kild asked whether people get here (D437): nothing for the app
		}
		head = read
	}
	p.st.conns.Add(1)
	p.st.active.Add(1)
	defer p.st.active.Add(-1)
	eps := liveEndpoints(rt.Endpoints)
	if len(eps) == 0 {
		p.st.refused.Add(1)
		return // no running deployment: refuse by closing
	}
	var up net.Conn
	start := p.next.Add(1)
	for i := range eps { // the next endpoint when one refuses or times out
		ep := eps[(start+uint64(i))%uint64(len(eps))]
		var err error
		up, err = net.DialTimeout("tcp", ep.Address, time.Duration(o.dialMs)*time.Millisecond)
		p.st.dialed(rt, ep, c.RemoteAddr(), err, o)
		if err == nil {
			break
		}
	}
	if up == nil || !p.track(up) {
		if up != nil {
			_ = up.Close()
		}
		return
	}
	defer p.untrack(up)
	if rt.ProxyProtocol && rt.Protocol != "udp" {
		if _, err := up.Write(netx.ProxyHeader(c.RemoteAddr(), c.LocalAddr())); err != nil {
			return
		}
	}
	if len(head) > 0 {
		if _, err := up.Write(head); err != nil {
			return
		}
	}
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if t, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = t.CloseWrite() // pass the half-close on, so request/response protocols finish cleanly
		}
		done <- struct{}{}
	}
	go cp(up, c)
	go cp(c, up)
	<-done
	<-done
}

// probe connects to active endpoints not known good, every probeMs.
func (p *l4Proxy) probe() {
	defer p.wg.Done()
	for {
		ms := p.opts.Load().probeMs
		if ms <= 0 {
			ms = 60_000 // probing off: look at the setting again later
		}
		select {
		case <-p.done:
			return
		case <-time.After(time.Duration(ms) * time.Millisecond):
		}
		rt, o := p.route.Load(), p.opts.Load()
		if o.probeMs <= 0 {
			continue
		}
		for _, ep := range rt.Endpoints {
			if ep.State != ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE || p.st.isGood(ep.Address) {
				continue
			}
			c, err := net.DialTimeout("tcp", ep.Address, time.Duration(o.dialMs)*time.Millisecond)
			if err == nil {
				_ = c.Close()
			}
			p.st.dialed(rt, ep, nil, err, o)
		}
	}
}

// listenHint explains a failed listen with the fix.
func listenHint(proto string, port uint32, err error) string {
	flag := map[string]string{"tcp": "-ltnp", "udp": "-lunp"}[proto]
	switch {
	case netx.InUse(err):
		return fmt.Sprintf("%s port %d is already in use on this host, so the proxy can't listen there. Find the program with `sudo ss %s 'sport = :%d'` and stop it, "+
			"or give the proxy another port: in the service's Settings › Networking, delete it and add it again (Kild picks a free port)", proto, port, flag, port)
	case netx.Denied(err):
		return fmt.Sprintf("port %d needs privileges: run Kild as root, or give it the right with `sudo setcap cap_net_bind_service=+ep $(command -v kild)`, or use a port above 1023", port)
	}
	return fmt.Sprintf("cannot listen on %s port %d: %v", proto, port, err)
}
