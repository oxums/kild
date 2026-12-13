package caddy

import (
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// UDP proxies (L4 routes with protocol "udp"): one socket per public port.
// Each client address gets a session: its own upstream socket to one
// endpoint (picked round robin when the session starts, so a client stays
// on one replica, as caddy-l4's and nginx's UDP proxies do), replies are
// relayed back from the public socket, and a session idle for
// udpIdleTimeoutMillis is closed. Endpoint changes apply to new sessions.

type udpProxy struct {
	pc     net.PacketConn
	eps    atomic.Pointer[[]string]
	next   atomic.Uint64
	idleMs atomic.Int64
	mu     sync.Mutex
	sess   map[string]*udpSession
	done   chan struct{}
	wg     sync.WaitGroup
}

type udpSession struct {
	up   *net.UDPConn
	seen atomic.Int64 // unix ms of the last packet either way
}

type udpSet struct {
	mu      sync.Mutex
	proxies map[uint32]*udpProxy
	errs    map[string]string
}

func newUDPSet() *udpSet { return &udpSet{proxies: map[uint32]*udpProxy{}, errs: map[string]string{}} }

func (s *udpSet) apply(bind string, routes []*ingressv1.L4Route, idleMs int) {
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
			pc, err := net.ListenPacket("udp", net.JoinHostPort(bind, strconv.Itoa(int(port))))
			if err != nil {
				s.errs[rt.Id] = listenHint(port, err)
				continue
			}
			p = &udpProxy{pc: pc, sess: map[string]*udpSession{}, done: make(chan struct{})}
			s.proxies[port] = p
			p.eps.Store(&addrs)
			p.idleMs.Store(int64(idleMs))
			p.wg.Add(2)
			go p.serve()
			go p.reap()
		}
		p.idleMs.Store(int64(idleMs))
		p.eps.Store(&addrs)
	}
}

func (s *udpSet) status(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.errs[id]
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
	_ = p.pc.Close()
	p.mu.Lock()
	for k, s := range p.sess {
		_ = s.up.Close()
		delete(p.sess, k)
	}
	p.mu.Unlock()
	p.wg.Wait()
}

func (p *udpProxy) serve() {
	defer p.wg.Done()
	buf := make([]byte, 64<<10)
	for {
		n, from, err := p.pc.ReadFrom(buf)
		if err != nil {
			return
		}
		s := p.session(from)
		if s == nil {
			continue // no running deployment, or the endpoint cannot be reached: dropped, as UDP does
		}
		s.seen.Store(time.Now().UnixMilli())
		_, _ = s.up.Write(buf[:n])
	}
}

// session returns the client's session, starting one on its first packet.
func (p *udpProxy) session(from net.Addr) *udpSession {
	key := from.String()
	p.mu.Lock()
	defer p.mu.Unlock()
	if s := p.sess[key]; s != nil {
		return s
	}
	eps := *p.eps.Load()
	if len(eps) == 0 {
		return nil
	}
	raddr, err := net.ResolveUDPAddr("udp", eps[p.next.Add(1)%uint64(len(eps))])
	if err != nil {
		return nil
	}
	up, err := net.DialUDP("udp", nil, raddr)
	if err != nil {
		return nil
	}
	s := &udpSession{up: up}
	s.seen.Store(time.Now().UnixMilli())
	p.sess[key] = s
	p.wg.Add(1)
	go func() { // replies: upstream → client
		defer p.wg.Done()
		buf := make([]byte, 64<<10)
		for {
			n, err := up.Read(buf)
			if err != nil {
				return
			}
			s.seen.Store(time.Now().UnixMilli())
			_, _ = p.pc.WriteTo(buf[:n], from)
		}
	}()
	return s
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
		cut := time.Now().UnixMilli() - p.idleMs.Load()
		p.mu.Lock()
		for k, s := range p.sess {
			if s.seen.Load() < cut {
				_ = s.up.Close()
				delete(p.sess, k)
			}
		}
		p.mu.Unlock()
	}
}
