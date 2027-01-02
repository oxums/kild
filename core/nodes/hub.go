package nodes

import (
	"context"
	"crypto/tls"
	"errors"
	"math"
	"math/big"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/nodematch"
	"github.com/oxums/kild/core/nodes/link"
	"github.com/oxums/kild/core/router/gate"
	nodev1 "github.com/oxums/kild/gen/kild/node/v1"
	"github.com/oxums/kild/gen/kild/node/v1/nodev1connect"
)

// tunnel is one open connection to a node.
type tunnel struct {
	node    string
	cc      *http.ClientConn
	index   int
	boot    string
	addr    string
	both    bool      // it knows both ways (D426)
	serial  *big.Int  // of the certificate it was opened with
	expires time.Time // that one's end
	pulse   nodev1connect.NodeAgentServiceClient

	once sync.Once
	gone chan struct{}
}

func (t *tunnel) close() {
	t.once.Do(func() { close(t.gone); _ = t.cc.Close() })
}

func (t *tunnel) live() bool { return t.cc.Err() == nil }

// Do makes a tunnel the HTTP client of its own heartbeat.
func (t *tunnel) Do(r *http.Request) (*http.Response, error) { return t.cc.RoundTrip(r) }

// maxIndex bounds the connections one node may hold (the largest cluster.tunnel.connections).
const maxIndex = 8

// serveTunnel lets a node in, or tells it why not.
func (s *Service) serveTunnel(w http.ResponseWriter, r *http.Request) {
	ctx, who := r.Context(), callerOf(r.Context())
	hello, err := link.ReadHello(r)
	if err != nil {
		link.WriteRefusal(w, http.StatusBadRequest, s.refusal("invalid", err.Error(), "Nodes connect here with: kild agent join <token> --server <address>"))
		return
	}
	_, mem, cert, ref := s.authenticate(ctx, who, 0)
	if ref != nil {
		s.log.Debug("refused a node's connection", "address", who.addr, "reason", ref.Code)
		link.WriteRefusal(w, http.StatusForbidden, ref)
		return
	}
	boot := Clean(hello.BootId, 64)
	if boot == "" || hello.Index >= maxIndex {
		link.WriteRefusal(w, http.StatusBadRequest, s.refusal("invalid", "the node's hello is incomplete", "Update Kild on that machine to "+s.o.Version))
		return
	}
	if hello.Trial {
		s.serveTrial(w, mem, boot)
		return
	}
	mem.admit.Lock()
	defer mem.admit.Unlock()
	s.mu.Lock()
	newest := cert.SerialNumber.Cmp(mem.rec.serial())
	// Made for the machine that was connected then, and not used yet: this is that machine.
	proven := newest > 0 && mem.rec.Proven && cert.SerialNumber.Cmp(number(mem.rec.Issued)) == 0
	s.mu.Unlock()
	if newest < 0 { // it waited while the newer one was let in
		link.WriteRefusal(w, http.StatusForbidden, s.replaced(mem.id))
		return
	}
	addr := who.addr.Unmap().String()
	if ref := s.oneMachine(ctx, mem, boot, addr, proven); ref != nil {
		link.WriteRefusal(w, http.StatusConflict, ref)
		return
	}
	facts := FactsOf(hello.Facts)
	now, newer, moved := s.now(), false, false
	err = s.update(ctx, mem.id, func(rec *record) error {
		switch cert.SerialNumber.Cmp(rec.serial()) {
		case -1: // another machine took the place while this one waited
			return errReplaced
		case 1: // newer than the one known: from now on the older one is refused
			rec.Serial, rec.Expires, rec.Refused = cert.SerialNumber.Text(16), cert.NotAfter, nil
			newer = true
		}
		if rec.ConnectedAt.IsZero() {
			rec.ConnectedAt = now.UTC()
		}
		moved = rec.HTTPS != who.https
		rec.Facts, rec.Address, rec.At, rec.HTTPS, rec.LastSeen = facts, addr, who.at, who.https, now.UTC()
		return nil
	})
	if errors.Is(err, errReplaced) || errors.Is(err, errNoNode) {
		link.WriteRefusal(w, http.StatusForbidden, s.replaced(mem.id))
		return
	}
	if err != nil {
		s.log.Error("letting a node in", "node", mem.id, "err", err)
		http.Error(w, "the server could not save the connection", http.StatusInternalServerError)
		return
	}
	silence := dur(s.cfg, link.SetHeartbeatTimeout)
	if tc, ok := r.Context().Value(connKey{}).(*slot); ok {
		tc.proven() // it no longer counts against the unproven ones
	}
	s.mu.Lock()
	rec := mem.rec
	s.mu.Unlock()
	conn, err := link.AcceptTunnel(w, &nodev1.TunnelWelcome{
		NodeName: s.Name(mem.id), ServerVersion: s.o.Version, ServerAddresses: s.told(&rec, hello.Https),
		Connections:        uint32(link.SetConnections.Get(s.cfg, config.Instance)), //nolint:gosec // 1 to 8
		HeartbeatTimeoutMs: silence.Milliseconds(), MaxBackoffMs: dur(s.cfg, link.SetMaxBackoff).Milliseconds(),
		RenewAt: link.SetRenewAt.Get(s.cfg, config.Instance), MaxStreams: uint32(link.SetMaxStreams.Get(s.cfg, config.Instance)), //nolint:gosec // 10 to 100000
	}, dur(s.cfg, link.SetDialTimeout))
	if err != nil {
		return // it went away
	}
	s.mu.Lock()
	base := s.ctx
	s.mu.Unlock()
	cctx, cancel := context.WithTimeout(base, dur(s.cfg, link.SetDialTimeout))
	defer cancel()
	cc, err := link.NewClient(cctx, conn, silence)
	if err != nil {
		s.log.Warn("starting a node's connection", "node", mem.id, "err", err)
		return
	}
	t := &tunnel{node: mem.id, cc: cc, index: int(hello.Index), boot: boot, addr: addr, both: hello.Https, serial: cert.SerialNumber, expires: cert.NotAfter, gone: make(chan struct{})}
	t.pulse = nodev1connect.NewNodeAgentServiceClient(t, base0, connect.WithReadMaxBytes(1<<20))
	s.mu.Lock()
	if s.members[mem.id] != mem || cert.SerialNumber.Cmp(mem.rec.serial()) < 0 { // removed or replaced while it was connecting
		s.mu.Unlock()
		t.close()
		return
	}
	first := mem.boot != boot || len(mem.conns) == 0
	if mem.boot != boot || mem.meter == nil {
		mem.meter = &nodematch.Meter{} // its counters begin at zero again
	}
	var old []*tunnel
	mem.conns = slices.DeleteFunc(mem.conns, func(o *tunnel) bool {
		if o.index == t.index {
			old = append(old, o)
			return true
		}
		return false
	})
	mem.conns = append(mem.conns, t)
	slices.SortFunc(mem.conns, func(a, b *tunnel) int { return a.index - b.index })
	mem.retiring = append(mem.retiring, old...)
	mem.boot, mem.lastSeen, mem.updating = boot, now, time.Time{}
	if w := mem.wish; w != nil && !w.named && w.via == mem.rec.via() {
		mem.wish = nil // that is how it came
	}
	wish := mem.wish
	mem.skew, mem.blocked = 0, nil
	if moved {
		mem.stays, mem.breaks = "", nil
	}
	if newer { // a copy has the older certificate, which is worth nothing now
		mem.rotate = false
	}
	if cert.SerialNumber.Cmp(number(mem.rec.Issued)) < 0 { // a newer one was made: its answer got lost, or a copy asked for it
		mem.rotate = true
	}
	if hello.TimeMs > 0 {
		mem.skew = time.UnixMilli(hello.TimeMs).Sub(now)
	}
	s.mu.Unlock()
	for _, o := range old { // renewed: running calls end on the old connection
		go s.retire(base, mem, o)
	}
	go s.beat(base, mem, t)
	if first {
		s.log.Info("node connected", "node", mem.id, "address", addr, "version", facts.Version)
	}
	if first || newer || moved { // a renewed one needs its new registry login
		s.changed(mem.id)
	}
	if first {
		go s.keepChecking(base, mem)
	}
	if wish != nil {
		go s.honour(base, mem, t, wish)
	}
}

// oneMachine keeps two machines from being one node (a cloned disk). Each run of
// an agent has its own boot id: when another one is connected and still answers,
// the newcomer is refused; when it is silent, it was the same machine before a
// restart and makes room. The connected one is then asked to renew, after which
// the certificate on the copied disk is refused for good, also after a restart.
// proven: the newcomer shows the certificate that was made for that renewal, so
// it is the first machine, and whoever is connected now is the copy.
func (s *Service) oneMachine(ctx context.Context, m *member, boot, addr string, proven bool) *nodev1.Refusal {
	s.mu.Lock()
	var others []*tunnel
	for _, t := range m.conns {
		if t.boot != boot {
			others = append(others, t)
		}
	}
	known := slices.Contains(m.rec.Refused, boot)
	name := m.rec.Name
	base := s.ctx
	s.mu.Unlock()
	if proven {
		for _, t := range others {
			t.close()
			if t.addr != addr { // from the same address it can be this machine's last run
				s.copySeen(ctx, m, addr, t.addr, t.boot)
			}
		}
		return nil
	}
	there := ""
	// Not the newcomer's context: one that hangs up at once would make every
	// answer look missing. Half of what the newcomer waits for its own answer.
	cctx, cancel := context.WithTimeout(base, dur(s.cfg, link.SetDialTimeout)/2)
	defer cancel()
	answers := make(chan string, len(others))
	for _, t := range others {
		go func() {
			if _, err := t.pulse.Heartbeat(cctx, connect.NewRequest(s.heartbeat(m, t))); err != nil {
				answers <- ""
				return
			}
			answers <- t.addr
		}()
	}
	for range others {
		if there = <-answers; there != "" {
			break
		}
	}
	// A copy that was refused once must not slip in while the first machine restarts.
	if there == "" && !known {
		for _, t := range others {
			t.close()
		}
		return nil
	}
	if there != "" {
		s.mu.Lock()
		m.rotate = true
		s.mu.Unlock()
	}
	s.copySeen(ctx, m, there, addr, boot)
	return s.duplicate(name, there)
}

// copySeen warns about a copy at addr of the machine at real ("" when that one
// is away), and remembers the copy's boot id, also over a restart of the server.
func (s *Service) copySeen(ctx context.Context, m *member, real, addr, boot string) {
	s.mu.Lock()
	m.twin, m.twinAt = twins(real, addr), s.now()
	name, known := m.rec.Name, slices.Contains(m.rec.Refused, boot)
	s.mu.Unlock()
	if known {
		return
	}
	ctx = context.WithoutCancel(ctx)
	if err := s.update(ctx, m.id, func(rec *record) error {
		rec.Refused = append(slices.Clone(rec.Refused[max(0, len(rec.Refused)-15):]), boot)
		return nil
	}); err != nil {
		s.log.Error("remembering a copy of a node", "node", m.id, "err", err)
	}
	// A copy that restarts for ever has a new boot id each time.
	if v := s.fails.Take(gate.KeyOf("duplicate "+m.id), time.Hour/20, 20, s.now(), 0); v.Allowed {
		s.audit(ctx, "node.duplicate", m.id, name, map[string]string{"connected": real, "refused": addr})
	}
	s.changed(m.id)
}

func twins(real, addr string) string {
	if real == addr { // both came through one proxy
		return "Two machines have this node's identity, and both connect from " + addr + ". One is probably a copy of the other's disk, and was refused. On the copy, run: sudo kild agent leave, then join it with a new command"
	}
	if real == "" {
		real = "another machine"
	} else {
		real = "the one at " + real
	}
	return "Two machines have this node's identity: " + real + " is this node, and " + addr + " was refused. One is probably a copy of the other's disk. On the copy, run: sudo kild agent leave, then join it with a new command"
}

func (s *Service) duplicate(name, there string) *nodev1.Refusal {
	why := "another machine is connected as node " + name + ", so this one is probably a copy of its disk"
	if there == "" {
		why = "this machine was refused as a copy of node " + name + "'s disk before, and still shows the same certificate"
	}
	return s.refusal("duplicate", why,
		"On this machine run: sudo kild agent leave, then join it as its own node with a new command. If this is the real one, run on the server: kild nodes add --replace "+name)
}

// retire closes a replaced connection once its last call has ended.
func (s *Service) retire(ctx context.Context, m *member, t *tunnel) {
	defer func() {
		t.close()
		s.mu.Lock()
		m.retiring = slices.DeleteFunc(m.retiring, func(o *tunnel) bool { return o == t })
		s.mu.Unlock()
	}()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for t.live() && t.cc.InFlight() > 0 && time.Now().Before(t.expires) {
		select {
		case <-ctx.Done():
			return
		case <-t.gone:
			return
		case <-tick.C:
		}
	}
}

func (s *Service) heartbeat(m *member, t *tunnel) *nodev1.HeartbeatRequest {
	s.mu.Lock()
	renew, rec, builds := m.rotate, m.rec, Builds(m.rec.role())
	s.mu.Unlock()
	return &nodev1.HeartbeatRequest{ServerVersion: s.o.Version, ServerAddresses: s.told(&rec, t.both), NodeName: s.Name(m.id), Renew: renew, NoBuilds: !builds}
}

// beat asks a node for a sign of life until the connection ends. A machine whose
// cable was pulled sends nothing, not even a goodbye: silence is the only sign.
func (s *Service) beat(ctx context.Context, m *member, t *tunnel) {
	defer s.dropped(m, t)
	last := time.Now()
	wait := time.Duration(0) // the first at once: the page wants the machine's size
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.gone:
			return
		case <-time.After(wait):
		}
		wait = dur(s.cfg, link.SetHeartbeat)
		if !s.now().Before(t.expires) {
			s.log.Warn("closing a node's connection: its certificate ran out without being renewed", "node", m.id)
			return
		}
		silence := dur(s.cfg, link.SetHeartbeatTimeout)
		cctx, cancel := context.WithDeadline(ctx, last.Add(silence))
		res, err := t.pulse.Heartbeat(cctx, connect.NewRequest(s.heartbeat(m, t)))
		cancel()
		if err == nil {
			last = time.Now()
			s.alive(m, t, res.Msg)
			continue
		}
		if !t.live() || time.Since(last) >= silence {
			return
		}
		wait = min(wait, silence/10)
	}
}

func (s *Service) alive(m *member, t *tunnel, h *nodev1.HeartbeatResponse) {
	u := UsageOf(h)
	sample := SampleOf(h, s.now())
	window := s.Window()
	s.mu.Lock()
	if !slices.Contains(m.conns, t) { // replaced: it may be another machine's by now
		s.mu.Unlock()
		return
	}
	first, was := m.usage == nil, m.builds
	m.meter.Add(sample, window)
	m.lastSeen, m.usage, m.builds, m.updateErr = s.now(), u, buildingOf(h.Builds), Clean(h.UpdateError, 400)
	news := (was == nil) != (m.builds == nil) || was != nil && was.code != m.builds.code
	s.mu.Unlock()
	if first || news {
		s.changed(m.id)
	}
}

// UsageOf is a heartbeat's numbers, made sane.
func UsageOf(h *nodev1.HeartbeatResponse) *Usage {
	const most = math.MaxInt64 // readers count bytes in signed numbers
	m := link.ReadingOf(h.Memory)
	return &Usage{SwapTotal: m.SwapTotalBytes, SwapFree: m.SwapFreeBytes, CPUCores: finite(h.CpuCores), Load: finite(h.Load), MemoryTotal: min(h.MemoryTotal, most), MemoryAvailable: min(h.MemoryAvailable, h.MemoryTotal, most),
		DiskTotal: min(h.DiskTotal, most), DiskFree: min(h.DiskFree, h.DiskTotal, most)}
}

// SampleOf is a heartbeat's numbers for comparing machines (core/nodematch).
func SampleOf(h *nodev1.HeartbeatResponse, at time.Time) nodematch.Sample {
	u, c := UsageOf(h), h.Counters
	return nodematch.Sample{At: at, RAMFree: float64(u.MemoryAvailable), RAMTotal: float64(u.MemoryTotal), SwapFree: float64(u.SwapFree), SwapTotal: float64(u.SwapTotal),
		DiskFree: float64(u.DiskFree), DiskTotal: float64(u.DiskTotal), Cores: u.CPUCores, Load: u.Load, DiskKind: c.GetDiskKind(), Counters: link.ReadCounters(c)}.Clean()
}

func finite(f float64) float64 {
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return 0
	}
	return f
}

func (s *Service) dropped(m *member, t *tunnel) {
	t.close()
	s.mu.Lock()
	m.conns = slices.DeleteFunc(m.conns, func(o *tunnel) bool { return o == t })
	none := len(m.conns) == 0
	s.mu.Unlock()
	if none {
		s.log.Info("node disconnected", "node", m.id)
		s.changed(m.id)
	}
}

// pick returns the connection for a call: short ones take the first, streams the
// last, so a big image pull never delays a health check.
func (s *Service) pick(node string, stream bool, not *tunnel) *tunnel {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.members[node]
	if m == nil {
		return nil
	}
	var best *tunnel
	for _, t := range m.conns {
		if t != not && t.live() && (best == nil || stream) {
			best = t
		}
	}
	return best
}

// ---- the listener ----

type connKey struct{}

// Listener is how other machines connect to this Kild.
type Listener struct {
	Open    bool         `json:"open" doc:"Machines can connect now, the way new commands use."`
	Address string       `json:"address" doc:"What it listens on for TCP, or would."`
	Via     string       `json:"via" enum:"tcp,http,tailscale" doc:"The way a new command uses unless you pick another: tailscale where machines of the tailnet could become nodes, http where Kild is reached through a tunnel or proxy, tcp otherwise."`
	Servers []string     `json:"servers" nullable:"false" doc:"What machines dial that way."`
	Ways    []Way        `json:"ways" nullable:"false" doc:"The ways as they are now. tailscale only while this server is on a tailnet, or a node uses it."`
	Own     []OwnAddress `json:"own" nullable:"false" doc:"This server's own addresses, as suggestions for TCP."`
	Error   string       `json:"error,omitempty" doc:"Why the address for TCP and Tailscale is not open, and the fix."`
	Warning string       `json:"warning,omitempty" doc:"Why other machines probably cannot connect that way."`

	Tailscale Tailnet `json:"tailscale" doc:"This server's own Tailscale, and the machines there that could become nodes."`
}

// listener is one address the port is open at.
type listener struct {
	addr string
	port string
	srv  *http.Server
	ln   net.Listener
}

func (l *listener) close() { _ = l.srv.Close(); _ = l.ln.Close() }

// slots bounds the connections that have not proven anything yet, in all, per
// address and in time, so strangers cannot use up the server's file descriptors.
// When an address has its share, its own oldest makes room; when all are taken, the
// oldest of the address that holds the most does. A node proves itself in a moment,
// so holding connections open does not keep it out, not even from its own machine:
// what runs on a node shares its address.
type slots struct {
	net.Listener
	max   func() int
	life  func() time.Duration
	https bool // all may come from one proxy, whose address then has no share but the whole

	mu   sync.Mutex
	open []*slot // oldest first
	each map[gate.BucketKey]int
}

type slot struct {
	net.Conn
	l     *slots
	from  gate.BucketKey
	timer *time.Timer
}

// leave stops counting c; false: it was not counted any more. Callers hold l.mu.
func (l *slots) leave(c *slot) bool {
	i := slices.Index(l.open, c)
	if i < 0 {
		return false
	}
	c.timer.Stop()
	l.open = slices.Delete(l.open, i, i+1)
	if l.each[c.from]--; l.each[c.from] <= 0 {
		delete(l.each, c.from)
	}
	return true
}

func (c *slot) proven() {
	c.l.mu.Lock()
	defer c.l.mu.Unlock()
	c.l.leave(c)
}

func (c *slot) Close() error { c.proven(); return c.Conn.Close() }

// Write ends the connection when it fails: net/http closes it then, TLS would say
// goodbye in the middle of a record, and the node read that as damage.
func (c *slot) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if err != nil {
		_ = c.Close()
	}
	return n, err
}

func (l *slots) Accept() (net.Conn, error) {
	raw, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	who := caller{addr: addrOf(raw.RemoteAddr().String()), https: l.https}
	from := who.key()
	most := l.max()
	share := max(2*maxIndex, most/4)
	if who.shared() {
		share = most
	}
	c := &slot{Conn: raw, l: l, from: from}
	l.mu.Lock()
	var oldest *slot
	if l.each[from] >= share {
		oldest = l.open[slices.IndexFunc(l.open, func(o *slot) bool { return o.from == from })]
		l.leave(oldest)
	} else if len(l.open) >= most {
		crowd := 0
		for _, n := range l.each {
			crowd = max(crowd, n)
		}
		oldest = l.open[slices.IndexFunc(l.open, func(o *slot) bool { return l.each[o.from] == crowd })]
		l.leave(oldest)
	}
	c.timer = time.AfterFunc(l.life(), func() {
		l.mu.Lock()
		late := l.leave(c)
		l.mu.Unlock()
		if late {
			_ = raw.Close()
		}
	})
	l.open = append(l.open, c)
	l.each[from]++
	l.mu.Unlock()
	if oldest != nil {
		_ = oldest.Conn.Close()
	}
	return c, nil
}

// wanted are the addresses the port should be open at, none for closed: cluster.listen
// when set, else the default while somebody may use TCP. With nodes on HTTP alone
// no port is open.
func (s *Service) wanted() []string {
	switch a := link.SetListen.Get(s.cfg, config.Instance); {
	case a == link.ListenOff:
		return nil
	case a == link.ListenTailscale:
		return s.tailnetListen()
	case a != "":
		return []string{a}
	case s.needsPort():
		return []string{link.SetListenDefault.Get(s.cfg, config.Instance)}
	}
	return nil
}

// port is where nodes dial.
func (s *Service) port() string {
	s.mu.Lock()
	open := s.lis
	s.mu.Unlock()
	if len(open) > 0 {
		return open[0].port
	}
	a := link.SetListen.Get(s.cfg, config.Instance)
	if a == "" || a == link.ListenOff || a == link.ListenTailscale {
		a = link.SetListenDefault.Get(s.cfg, config.Instance)
	}
	if _, p, err := net.SplitHostPort(a); err == nil && p != "" {
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			return p
		}
	}
	return link.DefaultPort
}

func (s *Service) tlsConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		NextProtos: []string{"http/1.1"}, // a tunnel takes the connection over, which HTTP/2 cannot give away
		// Asked for, and checked by authenticate: a joining machine has none, one
		// that was off for long has an expired one, and both deserve a readable answer.
		ClientAuth:             tls.RequestClientCert,
		SessionTicketsDisabled: true, // every connection proves the key again
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			s.mu.Lock()
			a := s.authority
			s.mu.Unlock()
			if a == nil {
				return nil, errNoAuthority
			}
			return a.serverCertificate(s.now(), dur(s.cfg, link.SetCertLifetime))
		},
	}
}
