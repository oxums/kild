package caddy

import (
	"errors"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/core/netx"
	"github.com/lu2000luk/kild/core/portprobe"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// UDP proxies (L4 routes with protocol "udp"): one socket per public port and
// address family (an empty bind host opens 0.0.0.0 and [::]). Each client
// address gets a session: its own upstream socket to one endpoint (picked
// round robin when the session starts, so a client stays on one replica, as
// caddy-l4's, nginx's and Envoy's UDP proxies do); replies leave through the
// socket the client came in on.
//
// A session ends when it is idle for udpIdleTimeoutMillis, when its upstream
// socket reports an error (an ICMP port unreachable while the app restarts:
// the client's next datagram starts a new session, on the next endpoint if
// that one is gone), and when its endpoint leaves the route (a redeploy).
// At most udpMaxSessions per port exist; datagrams from further new clients
// are dropped and counted, so a flood of spoofed sources costs at most that
// many sockets and buffers of udpMaxDatagramBytes.

type udpProxy struct {
	pcs   []net.PacketConn
	free  func() // tells core/portprobe that the port is closed
	addrs []string
	route atomic.Pointer[ingressv1.L4Route]
	opts  atomic.Pointer[l4Opts]
	next  atomic.Uint64
	st    l4Stats
	mu    sync.Mutex
	sess  map[string]*udpSession
	done  chan struct{}
	wg    sync.WaitGroup
}

type udpSession struct {
	key  string
	pc   net.PacketConn // the public socket the client came in on
	from net.Addr
	ep   *ingressv1.Endpoint
	up   *net.UDPConn
	seen atomic.Int64 // unix ms of the last datagram either way
}

type udpSet struct {
	mu      sync.Mutex
	bind    string
	proxies map[uint32]*udpProxy
	byID    map[string]uint32
	errs    map[string]string
}

func newUDPSet() *udpSet {
	return &udpSet{proxies: map[uint32]*udpProxy{}, byID: map[string]uint32{}, errs: map[string]string{}}
}

func (s *udpSet) apply(o l4Opts, routes []*ingressv1.L4Route) {
	s.mu.Lock()
	defer s.mu.Unlock()
	want := map[uint32]*ingressv1.L4Route{}
	for _, rt := range routes {
		want[rt.Port] = rt
	}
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
			var pcs []net.PacketConn
			free, err := portprobe.Hold("udp", int(port), func() (err error) {
				pcs, err = netx.ListenPacket("udp", net.JoinHostPort(o.bind, strconv.Itoa(int(port))))
				return err
			})
			if err != nil {
				s.errs[rt.Id] = listenHint("udp", port, err)
				continue
			}
			p = &udpProxy{pcs: pcs, free: free, sess: map[string]*udpSession{}, done: make(chan struct{})}
			for _, pc := range pcs {
				p.addrs = append(p.addrs, pc.LocalAddr().String())
			}
			p.route.Store(rt)
			p.opts.Store(&o)
			s.proxies[port] = p
			p.wg.Add(len(pcs) + 1)
			for _, pc := range pcs {
				go p.serve(pc)
			}
			go p.reap()
		}
		p.opts.Store(&o)
		p.route.Store(rt)
		p.st.keep(rt.Endpoints)
		p.dropGone(liveEndpoints(rt.Endpoints))
	}
}

func (s *udpSet) status(id string) (string, *ingressv1.L4Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if msg := s.errs[id]; msg != "" {
		return msg, &ingressv1.L4Status{}
	}
	p := s.proxies[s.byID[id]]
	if p == nil {
		return "", nil
	}
	return "", p.st.status(p.addrs, len(liveEndpoints(p.route.Load().Endpoints)))
}

func (s *udpSet) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for port, p := range s.proxies {
		p.close()
		delete(s.proxies, port)
	}
}

func (p *udpProxy) close() {
	close(p.done)
	for _, pc := range p.pcs {
		_ = pc.Close()
	}
	p.free()
	p.mu.Lock()
	for k, s := range p.sess {
		_ = s.up.Close()
		delete(p.sess, k)
	}
	p.st.active.Store(0)
	p.mu.Unlock()
	p.wg.Wait()
}

// dropGone ends sessions pinned to an endpoint that left the route, so a
// client's next datagram goes to a live replica instead of a removed one.
func (p *udpProxy) dropGone(live []*ingressv1.Endpoint) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, s := range p.sess {
		if !hasAddress(live, s.ep.Address) {
			_ = s.up.Close()
			delete(p.sess, k)
		}
	}
	p.st.active.Store(int64(len(p.sess)))
}

// end removes s if it is still the client's session.
func (p *udpProxy) end(s *udpSession) {
	p.mu.Lock()
	if p.sess[s.key] == s {
		delete(p.sess, s.key)
		p.st.active.Store(int64(len(p.sess)))
	}
	p.mu.Unlock()
	_ = s.up.Close()
}

func (p *udpProxy) serve(pc net.PacketConn) {
	defer p.wg.Done()
	buf := make([]byte, 64<<10) // one per public socket: a client's datagram is never cut
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			select { // a transient read error (ICMP feedback on Windows): keep the port
			case <-p.done:
				return
			case <-time.After(5 * time.Millisecond):
			}
			continue
		}
		if d := portprobe.At("udp", int(p.route.Load().Port)); d != nil {
			if out := d.Packet(buf[:n], from); out != nil { // Kild asked whether people get here (D437)
				_, _ = pc.WriteTo(out, from)
				continue
			}
		}
		s := p.session(pc, from)
		if s == nil {
			continue // no running deployment, the session limit, or the endpoint can't be reached: dropped, as UDP does
		}
		s.seen.Store(time.Now().UnixMilli())
		if _, err := s.up.Write(buf[:n]); err != nil {
			p.st.dialed(p.route.Load(), s.ep, from, err, p.opts.Load())
			p.end(s)
		}
	}
}

// session returns the client's session, starting one on its first datagram.
func (p *udpProxy) session(pc net.PacketConn, from net.Addr) *udpSession {
	key := from.String()
	p.mu.Lock()
	defer p.mu.Unlock()
	if s := p.sess[key]; s != nil {
		return s
	}
	rt, o := p.route.Load(), p.opts.Load()
	eps := liveEndpoints(rt.Endpoints)
	if len(eps) == 0 {
		p.st.refused.Add(1)
		return nil
	}
	if len(p.sess) >= max(o.udpMax, 1) {
		p.st.refused.Add(1)
		p.st.limited(rt, eps[0], o)
		return nil
	}
	ep := eps[p.next.Add(1)%uint64(len(eps))]
	raddr, err := net.ResolveUDPAddr("udp", ep.Address)
	var up *net.UDPConn
	if err == nil {
		up, err = net.DialUDP("udp", nil, raddr)
	}
	if err != nil {
		p.st.dialed(rt, ep, from, err, o)
		return nil
	}
	p.st.conns.Add(1)
	s := &udpSession{key: key, pc: pc, from: from, ep: ep, up: up}
	s.seen.Store(time.Now().UnixMilli())
	p.sess[key] = s
	p.st.active.Store(int64(len(p.sess)))
	p.wg.Add(1)
	go p.replies(s, max(o.udpBuf, 512))
	return s
}

// replies relays upstream → client until the session ends. Any read error
// but closing ends the session; ECONNREFUSED (the app is down or restarting)
// is recorded as a failed connect.
func (p *udpProxy) replies(s *udpSession, size int) {
	defer p.wg.Done()
	buf := make([]byte, size)
	answered := false
	for {
		n, err := s.up.Read(buf)
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				p.st.dialed(p.route.Load(), s.ep, s.from, err, p.opts.Load())
				p.end(s)
			}
			return
		}
		s.seen.Store(time.Now().UnixMilli())
		if !answered { // the app answers: a good connect, once per session
			answered = true
			p.st.dialed(p.route.Load(), s.ep, nil, nil, p.opts.Load())
		}
		_, _ = s.pc.WriteTo(buf[:n], s.from)
	}
}

// reap closes sessions idle longer than the timeout.
func (p *udpProxy) reap() {
	defer p.wg.Done()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-p.done:
			return
		case <-t.C:
		}
		cut := time.Now().UnixMilli() - int64(p.opts.Load().udpIdleMs)
		p.mu.Lock()
		for k, s := range p.sess {
			if s.seen.Load() < cut {
				_ = s.up.Close()
				delete(p.sess, k)
			}
		}
		p.st.active.Store(int64(len(p.sess)))
		p.mu.Unlock()
	}
}
