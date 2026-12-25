package bridge

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// The resolver follows the design Podman's aardvark-dns uses: one listener on
// each network's gateway address, so the network (and with it the
// environment) is known from the address a query arrived on, and the same name
// answers differently per environment. `<alias>.internal` is answered from the
// network's attachments (A and AAAA, shuffled, short TTL); every other name is
// forwarded upstream unchanged. No search domains are set in workloads, which
// keeps musl-based images happy (docs/06-networking.md, "DNS").

// lookupFunc returns the addresses of an alias in one network.
type lookupFunc func(alias string) answer

// answer is what a name leads to.
type answer struct {
	v4, v6 []netip.Addr
	found  bool   // some workload or service has the name, even when none of its addresses is of the asked kind
	ttl    uint32 // the most a client may keep it, when shorter than the resolver's own; 0: that one
}

func (a *answer) add(ip netip.Addr) {
	if ip.Is4() {
		a.v4 = append(a.v4, ip)
	} else {
		a.v6 = append(a.v6, ip)
	}
}

type resolver struct {
	gw        netip.Addr // the gateway it answers for
	lookup    lookupFunc
	upstreams func() []string
	ttl       uint32
	timeout   time.Duration
	log       *slog.Logger
	// learn sees every forwarded answer before the client does, so egress
	// allow-lists by name (D89) can open the answered addresses first.
	learn func(client netip.Addr, resp []byte)

	udp       net.PacketConn
	tcp       net.Listener
	wg        sync.WaitGroup
	done      chan struct{}
	closeOnce sync.Once
}

// startResolver listens on addr ("10.89.0.1:53") over UDP and TCP.
func startResolver(addr string, lookup lookupFunc, upstreams func() []string, ttl uint32, timeout time.Duration, log *slog.Logger, learn func(netip.Addr, []byte)) (*resolver, error) {
	// An instance restarted in-process after a crash finds its predecessor's
	// resolver still bound (a crash runs no Close): take the address over.
	running.Lock()
	defer running.Unlock()
	if old := running.byAddr[addr]; old != nil {
		old.closeOnce.Do(old.shutdown) // not close(): it takes the lock we hold
		delete(running.byAddr, addr)
	}
	udp, tcp, err := listenBoth(addr)
	if err != nil {
		return nil, err
	}
	r := &resolver{lookup: lookup, upstreams: upstreams, ttl: ttl, timeout: timeout, log: log, learn: learn, udp: udp, tcp: tcp, done: make(chan struct{})}
	r.wg.Add(2)
	go r.serveUDP()
	go r.serveTCP()
	if !strings.HasSuffix(addr, ":0") {
		running.byAddr[addr] = r
	}
	return r, nil
}

// running holds this process's resolvers by listen address.
var running = struct {
	sync.Mutex
	byAddr map[string]*resolver
}{byAddr: map[string]*resolver{}}

// listenBoth opens UDP and TCP on one port. With port 0 (tests) the UDP side
// may find the port taken, so a few others are tried, at random: Windows hands
// out ports in sequence, and reserves runs of a hundred for one of the two.
func listenBoth(addr string) (net.PacketConn, net.Listener, error) {
	host, anyPort := strings.CutSuffix(addr, ":0")
	for try := 0; ; try++ {
		if try > 0 {
			addr = fmt.Sprintf("%s:%d", host, 20000+rand.IntN(12000))
		}
		tcp, err := net.Listen("tcp", addr)
		if err != nil {
			if anyPort && try > 0 && try < 20 {
				continue
			}
			return nil, nil, err
		}
		udp, err := net.ListenPacket("udp", tcp.Addr().String())
		if err == nil {
			return udp, tcp, nil
		}
		_ = tcp.Close()
		if !anyPort || try == 20 {
			return nil, nil, err
		}
	}
}

func (r *resolver) addr() string { return r.udp.LocalAddr().String() }

func (r *resolver) close() {
	r.closeOnce.Do(r.shutdown)
	running.Lock()
	for k, v := range running.byAddr {
		if v == r {
			delete(running.byAddr, k)
		}
	}
	running.Unlock()
}

func (r *resolver) shutdown() {
	close(r.done)
	_ = r.udp.Close()
	_ = r.tcp.Close()
	r.wg.Wait()
}

func (r *resolver) serveUDP() {
	defer r.wg.Done()
	buf := make([]byte, 65535)
	for {
		n, from, err := r.udp.ReadFrom(buf)
		if err != nil {
			select {
			case <-r.done:
				return
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		q := append([]byte(nil), buf[:n]...)
		client := addrOf(from)
		go func() {
			if resp := r.handle(q, "udp", client); resp != nil {
				_, _ = r.udp.WriteTo(resp, from)
			}
		}()
	}
}

func (r *resolver) serveTCP() {
	defer r.wg.Done()
	for {
		c, err := r.tcp.Accept()
		if err != nil {
			return
		}
		client := addrOf(c.RemoteAddr())
		go func() {
			defer func() { _ = c.Close() }()
			for {
				_ = c.SetDeadline(time.Now().Add(r.timeout * 4))
				q, err := readFrame(c)
				if err != nil {
					return
				}
				resp := r.handle(q, "tcp", client)
				if resp == nil {
					return
				}
				if err := writeFrame(c, resp); err != nil {
					return
				}
			}
		}()
	}
}

func readFrame(c io.Reader) ([]byte, error) {
	var l [2]byte
	if _, err := io.ReadFull(c, l[:]); err != nil {
		return nil, err
	}
	b := make([]byte, binary.BigEndian.Uint16(l[:]))
	_, err := io.ReadFull(c, b)
	return b, err
}

func writeFrame(c io.Writer, b []byte) error {
	out := make([]byte, 2+len(b))
	binary.BigEndian.PutUint16(out, uint16(len(b)))
	copy(out[2:], b)
	_, err := c.Write(out)
	return err
}

// addrOf is a socket address's IP, unmapped.
func addrOf(a net.Addr) netip.Addr {
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return netip.Addr{}
	}
	return ap.Addr().Unmap()
}

// handle answers .internal names and forwards the rest. nil means no answer.
func (r *resolver) handle(q []byte, proto string, client netip.Addr) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(q)
	if err != nil || h.Response {
		return nil
	}
	question, err := p.Question()
	if err != nil {
		return nil
	}
	name := strings.ToLower(question.Name.String())
	if name == "internal." || strings.HasSuffix(name, ".internal.") {
		return r.answer(h, question, strings.TrimSuffix(strings.TrimSuffix(name, "internal."), "."))
	}
	resp := r.forward(q, proto)
	if r.learn != nil && resp != nil {
		r.learn(client, resp)
	}
	return resp
}

func (r *resolver) answer(h dnsmessage.Header, q dnsmessage.Question, alias string) []byte {
	got := r.lookup(alias)
	ttl := r.ttl
	if got.ttl > 0 {
		ttl = min(ttl, got.ttl)
	}
	rh := dnsmessage.Header{ID: h.ID, Response: true, Authoritative: true, RecursionDesired: h.RecursionDesired, RecursionAvailable: true}
	if !got.found {
		rh.RCode = dnsmessage.RCodeNameError
	}
	b := dnsmessage.NewBuilder(make([]byte, 0, 512), rh)
	b.EnableCompression()
	_ = b.StartQuestions()
	_ = b.Question(q)
	_ = b.StartAnswers()
	res := dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET, TTL: ttl}
	switch q.Type {
	case dnsmessage.TypeA:
		rand.Shuffle(len(got.v4), func(i, j int) { got.v4[i], got.v4[j] = got.v4[j], got.v4[i] })
		for _, a := range got.v4 {
			_ = b.AResource(res, dnsmessage.AResource{A: a.As4()})
		}
	case dnsmessage.TypeAAAA:
		rand.Shuffle(len(got.v6), func(i, j int) { got.v6[i], got.v6[j] = got.v6[j], got.v6[i] })
		for _, a := range got.v6 {
			_ = b.AAAAResource(res, dnsmessage.AAAAResource{AAAA: a.As16()})
		}
	}
	// shortcut: no SRV records for ports yet (docs/06 lists them); add when the core passes ports in Attach.
	out, err := b.Finish()
	if err != nil {
		return nil
	}
	return out
}

// forward relays the raw query to the first upstream that answers.
func (r *resolver) forward(q []byte, proto string) []byte {
	for _, up := range r.upstreams() {
		ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
		resp, err := exchange(ctx, proto, up, q)
		cancel()
		if err == nil {
			return resp
		}
		r.log.Debug("upstream DNS failed", "upstream", up, "err", err)
	}
	return servfail(q)
}

func exchange(ctx context.Context, proto, addr string, q []byte) ([]byte, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, proto, addr)
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	if proto == "tcp" {
		if err := writeFrame(c, q); err != nil {
			return nil, err
		}
		return readFrame(c)
	}
	if _, err := c.Write(q); err != nil {
		return nil, err
	}
	buf := make([]byte, 65535)
	n, err := c.Read(buf)
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}

// servfail turns a query into a SERVFAIL answer, so clients fail at once
// instead of waiting for their own timeout.
func servfail(q []byte) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(q)
	if err != nil {
		return nil
	}
	question, err := p.Question()
	if err != nil {
		return nil
	}
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: h.ID, Response: true, RecursionDesired: h.RecursionDesired, RecursionAvailable: true, RCode: dnsmessage.RCodeServerFailure})
	_ = b.StartQuestions()
	_ = b.Question(question)
	out, _ := b.Finish()
	return out
}

// systemUpstreams reads the nameservers of a resolv.conf, as host:port.
func systemUpstreams(data string) []string {
	var out []string
	for _, line := range strings.Split(data, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == "nameserver" {
			if a, err := netip.ParseAddr(f[1]); err == nil {
				out = append(out, netip.AddrPortFrom(a.WithZone(""), 53).String())
			}
		}
	}
	return out
}
