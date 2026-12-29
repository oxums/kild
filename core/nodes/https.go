package nodes

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/nodes/link"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// The way in through the dashboard's own address (D425). The API hands every
// request on link.Path to ServeHTTPS; what comes out of the WebSocket goes to
// the same TLS and the same handler as a connection to the node port, with the
// same limits, on a budget of its own.
//
// Whoever carries it is trusted with nothing: who a node is comes from its
// certificate inside. The address a proxy names is used to count failures and to
// be shown, and for nothing else, as anybody could write it.

// handed is a listener whose connections come from somewhere else.
type handed struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *handed) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *handed) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *handed) Addr() net.Addr { return &net.TCPAddr{} }

// Expects: a node or an open join command exists, so somebody may call.
func (s *Service) Expects() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.members) > 0 || s.expected()
}

// ServeHTTPS takes a node in through the dashboard's address. from is who the
// proxies in front say sent the request. A returned problem is for the caller to answer with.
func (s *Service) ServeHTTPS(w http.ResponseWriter, r *http.Request, from netip.Addr) *Problem {
	asks, dropped := link.Upgrades(r)
	switch {
	case r.Header.Get("Origin") != "": // only browsers send it, and no page has any business here
		return problem(403, link.CodeBrowser, "Not for browsers", "Only Kild on another machine connects here. Add one in Settings, Nodes")
	case !link.SetHTTPS.Get(s.cfg, config.Instance):
		return problem(404, link.CodeOff, "Nodes do not come in here", "cluster.https.enabled is off, so nodes connect over TCP only. Turn it on: kild config set cluster.https.enabled true")
	case !s.Expects():
		return problem(404, link.CodeClosed, "No machine is expected", "This Kild has no node and no join command that still works. Make one in Settings, Nodes, Add a node (kild nodes add)")
	case !asks:
		p := problem(426, link.CodeUpgrade, "A WebSocket is needed", "Kild on another machine connects here")
		if dropped {
			p.Detail += ". It asked for a WebSocket, and a proxy on the way dropped the headers Upgrade and Connection"
		}
		return p
	}
	conn, err := link.AcceptHTTPS(w, r, net.TCPAddrFromAddrPort(netip.AddrPortFrom(from, 0)), dur(s.cfg, link.SetDialTimeout))
	if err != nil {
		return nil // answered already
	}
	select {
	case s.https.conns <- conn:
	case <-s.https.done:
		_ = conn.Close()
	}
	return nil
}

// ---- what else a node may ask for, with its certificate ----

type nodeKey struct{}

// NodeOf is the node that sent a request given to a handler of Handle.
func NodeOf(ctx context.Context) string { id, _ := ctx.Value(nodeKey{}).(string); return id }

// Handle lets nodes call h at pattern over their own connections to this server
// (D428): for what a machine has to fetch or send by itself and that is too long
// for a call the server makes, such as the layers of an image. h asks NodeOf who
// calls. The certificate proved that, nothing in the request needs to. Requests
// may take as long as they move: each write and read has cluster.heartbeat.timeout.
// They end when the node is removed or another machine takes its place.
//
// Call it before Start.
func (s *Service) Handle(pattern string, h http.Handler) { s.extra[pattern] = h }

func (s *Service) fromNode(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m, cert, ref := s.machineOf(r)
		if ref != nil {
			link.WriteRefusal(w, http.StatusForbidden, ref)
			return
		}
		// Each is a connection here, and one machine must not take them from all others.
		most := link.SetMaxStreams.Get(s.cfg, config.Instance)
		s.mu.Lock()
		full := len(m.held) >= most
		s.mu.Unlock()
		if full {
			link.WriteRefusal(w, http.StatusTooManyRequests, s.refusal("too_many", fmt.Sprintf("this machine has %d requests open, the most it may (cluster.tunnel.max_streams)", most), "It can ask again once some of them are done"))
			return
		}
		ctx, cancel := context.WithTimeout(context.WithValue(r.Context(), nodeKey{}, m.id), cert.NotAfter.Sub(s.now()))
		defer cancel()
		c, _ := r.Context().Value(connKey{}).(net.Conn)
		end := func() {
			cancel()
			if c != nil {
				_ = c.Close() // a write that is under way does not look at ctx
			}
		}
		release := s.hold(m, cert, end)
		defer release()
		p := &patient{ResponseWriter: w, c: http.NewResponseController(w), limit: dur(s.cfg, link.SetHeartbeatTimeout), end: end}
		_ = p.c.SetReadDeadline(time.Time{})
		_ = p.c.SetWriteDeadline(time.Time{})
		r = r.WithContext(ctx)
		r.Body = &patientBody{r.Body, p}
		h.ServeHTTP(p, r)
	})
}

// patient gives every read and every 64 KiB written its own time instead of one
// for the whole request.
type patient struct {
	http.ResponseWriter
	c     *http.ResponseController
	limit time.Duration
	end   func()
}

func (p *patient) Write(b []byte) (n int, err error) {
	for {
		_ = p.c.SetWriteDeadline(time.Now().Add(p.limit))
		some, err := p.ResponseWriter.Write(b[n:min(n+64<<10, len(b))])
		n += some
		if err != nil {
			p.end() // now: TLS would say goodbye in the middle of a record, and the node read that as damage
			return n, err
		}
		if n == len(b) {
			return n, nil
		}
	}
}
func (p *patient) Unwrap() http.ResponseWriter { return p.ResponseWriter }

type patientBody struct {
	io.ReadCloser
	p *patient
}

func (b *patientBody) Read(d []byte) (int, error) {
	_ = b.p.c.SetReadDeadline(time.Now().Add(b.p.limit))
	defer func() { _ = b.p.c.SetReadDeadline(time.Time{}) }() // one that passes later would end the request
	return b.ReadCloser.Read(d)
}

// machineOf is the node behind a request beside its tunnel. It has to be the run
// of the agent that holds the tunnel: a copy of the disk has the certificate too.
func (s *Service) machineOf(r *http.Request) (*member, *x509.Certificate, *nodev1.Refusal) {
	_, m, cert, ref := s.authenticate(r.Context(), callerOf(r.Context()), 0)
	if ref != nil {
		return nil, nil, ref
	}
	if c, ok := r.Context().Value(connKey{}).(*slot); ok {
		c.proven()
	}
	s.mu.Lock()
	same := m.boot != "" && m.boot == Clean(r.Header.Get(link.BootHeader), 64)
	s.mu.Unlock()
	if !same {
		return nil, nil, s.refusal("not_connected", "this machine is not connected as node "+s.Name(m.id)+" right now", "The agent does this once it is connected again")
	}
	return m, cert, nil
}

// held is something of a node that has to end with it.
type held struct{ end func() }

// hold has end called when the node is removed or replaced, or the server stops,
// unless release came first.
func (s *Service) hold(m *member, cert *x509.Certificate, end func()) (release func()) {
	h := &held{end}
	s.mu.Lock()
	gone := s.members[m.id] != m || cert.SerialNumber.Cmp(m.rec.serial()) < 0
	if !gone {
		if m.held == nil {
			m.held = map[*held]struct{}{}
		}
		m.held[h] = struct{}{}
	}
	s.mu.Unlock()
	if gone {
		end()
	}
	return func() {
		s.mu.Lock()
		delete(m.held, h)
		s.mu.Unlock()
	}
}

// ---- WireGuard's packets (D427) ----

// servePackets keeps a node's packets going for as long as its connection lasts.
func (s *Service) servePackets(w http.ResponseWriter, r *http.Request) {
	port, err := link.ReadPackets(r)
	if err != nil {
		link.WriteRefusal(w, http.StatusBadRequest, s.refusal("invalid", err.Error(), "Nodes connect here with: kild agent join <token> --server <address>"))
		return
	}
	m, cert, ref := s.machineOf(r)
	if ref != nil {
		link.WriteRefusal(w, http.StatusForbidden, ref)
		return
	}
	if !link.SetPackets.Get(s.cfg, config.Instance) {
		link.WriteRefusal(w, http.StatusConflict, s.refusal("packets_off", "mesh.carry.enabled is off on the server, so its network between nodes uses UDP only", "Turn it on there: kild config set mesh.carry.enabled true"))
		return
	}
	s.mu.Lock()
	c, base := m.carrier, s.ctx
	s.mu.Unlock()
	if c == nil {
		if c, err = link.NewCarrier(link.CarrierOptionsFrom(s.cfg, false)); err != nil {
			s.log.Error("carrying a node's packets", "node", m.id, "err", err)
			link.WriteRefusal(w, http.StatusServiceUnavailable, s.refusal("invalid", err.Error(), "Look at the server's log: journalctl -u kild -n 50"))
			return
		}
	}
	s.mu.Lock()
	if s.members[m.id] != m || m.carrier != nil && m.carrier != c { // removed, or another connection made one meanwhile
		s.mu.Unlock()
		c.Close()
		link.WriteRefusal(w, http.StatusConflict, s.refusal("not_connected", "another connection of this machine was faster", "The agent tries again by itself"))
		return
	}
	news := m.carrier == nil || m.socket != port
	m.carrier, m.socket = c, port
	s.mu.Unlock()
	conn, err := link.AcceptPackets(w, dur(s.cfg, link.SetDialTimeout))
	if err != nil {
		return // it went away
	}
	ctx, cancel := context.WithTimeout(base, cert.NotAfter.Sub(s.now()))
	defer cancel()
	release := s.hold(m, cert, func() { cancel(); _ = conn.Close() })
	defer release()
	if news {
		s.changed(m.id) // the network between nodes has to hear of it
	}
	err = c.Run(ctx, conn, dur(s.cfg, link.SetHeartbeatTimeout))
	s.log.Debug("a node's connection for packets ended", "node", m.id, "err", err)
}

// Carry has the packets of the network between nodes go between the server's
// WireGuard, on UDP port own, and the node's, on its. It answers what stands in
// for the other machine on each side: here for the server's WireGuard, there for
// the node's. Both are invalid for a node that never asked for it.
func (s *Service) Carry(node string, own, its uint16) (here, there netip.AddrPort) {
	s.mu.Lock()
	var c *link.Carrier
	var socket uint16
	if m := s.members[node]; m != nil {
		c, socket = m.carrier, m.socket
	}
	s.mu.Unlock()
	if c == nil || !link.SetPackets.Get(s.cfg, config.Instance) {
		return netip.AddrPort{}, netip.AddrPort{}
	}
	c.SetPort(own)
	c.SetFarPort(its)
	return c.Addr(), netip.AddrPortFrom(c.Addr().Addr(), socket)
}

// ---- does the address let nodes through ----

// front is what was last found out about an address of the dashboard as a node's way in.
type front struct {
	at      time.Time
	looking bool
	stands  string // what stands in front and turns machines away; "" when nothing does, or nobody can tell
}

// look dials addr as a node would, once in cluster.https.check_interval or when
// now is set, without holding anybody up. A login page or a firewall in front is
// then known before the command fails on another machine. That the server cannot
// reach its own public address says nothing: many routers do not let it.
func (s *Service) look(addr string, now bool) {
	every := dur(s.cfg, link.SetHTTPSCheck)
	s.mu.Lock()
	w, a, base := s.fronts[addr], s.authority, s.ctx
	due := now || w == nil || s.now().Sub(w.at) >= every
	if addr == "" || every == 0 || a == nil || w != nil && w.looking || !due {
		s.mu.Unlock()
		return
	}
	if w == nil {
		if len(s.fronts) >= 16 { // names come from requests of admins, so they are few
			clear(s.fronts)
		}
		w = &front{}
		s.fronts[addr] = w
	}
	w.at, w.looking = s.now(), true
	s.mu.Unlock()
	go func() {
		d := &link.Dialer{RootHash: link.Hash(a.root.Raw), Timeout: dur(s.cfg, link.SetDialTimeout), Now: s.o.Now, Outer: s.o.Outer}
		conn, err := d.Dial(base, []string{addr})
		if err == nil {
			_ = conn.Close()
		}
		stands, e := "", (*link.DialError)(nil)
		if errors.As(err, &e) && e.InFront() {
			stands = e.Error()
		}
		s.mu.Lock()
		news := w.stands != stands
		w.stands, w.looking = stands, false
		s.mu.Unlock()
		if news {
			s.changed("")
		}
	}()
}

// standsInFront is what look found out about addr.
func (s *Service) standsInFront(addr string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.fronts[addr]; w != nil {
		return w.stands
	}
	return ""
}
