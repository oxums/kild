package caddy

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/netx"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

func freeTCPPort(t *testing.T) uint32 {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return uint32(l.Addr().(*net.TCPAddr).Port) //nolint:gosec // a port fits
}

// upstream accepts connections and hands each to f.
func upstream(t *testing.T, f func(net.Conn)) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go f(c)
		}
	}()
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func tcpRoute(port uint32, proxy bool, addrs ...string) []*ingressv1.L4Route {
	rt := &ingressv1.L4Route{Id: "t", Protocol: "tcp", Port: port, ProxyProtocol: proxy}
	for _, a := range addrs {
		rt.Endpoints = append(rt.Endpoints, &ingressv1.Endpoint{Address: a, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, DeploymentId: "d", Replica: "0"})
	}
	return []*ingressv1.L4Route{rt}
}

// TestTCPFailoverStatusAndLogs: a refusing endpoint is skipped for the next
// one, the refusal is recorded (status) and written once to the service's
// logs; a good connection is recorded too.
func TestTCPFailoverStatusAndLogs(t *testing.T) {
	good := upstream(t, func(c net.Conn) { _, _ = io.Copy(c, c); _ = c.Close() })
	dead := upstream(t, func(net.Conn) {})
	deadAddr := dead.Addr().String()
	_ = dead.Close() // refuses from now on
	port := freeTCPPort(t)
	var mu sync.Mutex
	var lines []*ingressv1.AccessLogEntry
	o := testOpts("127.0.0.1")
	o.logMs = 60_000
	o.log = func(e *ingressv1.AccessLogEntry) { mu.Lock(); lines = append(lines, e); mu.Unlock() }
	s := newL4Set()
	defer s.close()
	s.apply(o, tcpRoute(port, false, deadAddr, good.Addr().String()))
	for i := range 4 { // round robin starts on each endpoint in turn: every connection still reaches the good one
		c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		msg := []byte("ping" + strconv.Itoa(i))
		_, _ = c.Write(msg)
		buf := make([]byte, len(msg))
		if _, err := io.ReadFull(c, buf); err != nil || !bytes.Equal(buf, msg) {
			t.Fatalf("connection %d: %q %v", i, buf, err)
		}
		_ = c.Close()
	}
	msg, l4 := s.status("t")
	if msg != "" || l4 == nil || !l4.Listening || l4.Endpoints != 2 || l4.Connections != 4 || l4.DialFailures == 0 || l4.LastDialOkMs == 0 || l4.LastDialErrorEndpoint != deadAddr {
		t.Fatalf("status %q %v", msg, l4)
	}
	mu.Lock()
	n := len(lines)
	mu.Unlock()
	if n != 1 || lines[0].DeploymentId != "d" || lines[0].Status != 502 {
		t.Fatalf("want one failure line for the deployment within logMs, got %d: %v", n, lines)
	}
	st := (&router{l4: s, udp: newUDPSet()}).l4Status(tcpRoute(port, false, deadAddr, good.Addr().String())[0], &Config{})
	if st.State != ingressv1.RouteState_ROUTE_STATE_READY || st.L4 == nil || st.PublicUrls[0] != "tcp://localhost:"+strconv.Itoa(int(port)) {
		t.Fatalf("route status %v", st)
	}
}

// TestTCPProbeIsSilent: the router's own checks of an app that does not listen
// yet change the port's state and write nothing; a visitor's failed connection
// is still logged, and the port is good again without one.
func TestTCPProbeIsSilent(t *testing.T) {
	app := upstream(t, func(net.Conn) {})
	addr := app.Addr().String()
	_ = app.Close()
	port := freeTCPPort(t)
	var mu sync.Mutex
	var lines []*ingressv1.AccessLogEntry
	o := testOpts("127.0.0.1")
	o.probeMs, o.logMs = 20, 0
	o.log = func(e *ingressv1.AccessLogEntry) { mu.Lock(); lines = append(lines, e); mu.Unlock() }
	s := newL4Set()
	defer s.close()
	s.apply(o, tcpRoute(port, false, addr))
	until := func(what string, ok func(*ingressv1.L4Status) bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, l4 := s.status("t"); ok(l4) {
				return
			} else if time.Now().After(end) {
				t.Fatalf("%s: %v", what, l4)
			}
		}
	}
	logged := func() int { mu.Lock(); defer mu.Unlock(); return len(lines) }
	until("a probe that fails is reported", func(l4 *ingressv1.L4Status) bool { return l4.LastDialErrorMs > 0 })
	first := func() int64 { _, l4 := s.status("t"); return l4.LastDialErrorMs }()
	until("it is tried again", func(l4 *ingressv1.L4Status) bool { return l4.LastDialErrorMs > first })
	if _, l4 := s.status("t"); logged() != 0 || l4.DialFailures != 0 {
		t.Errorf("probes wrote %d lines and count as %d failed connections", logged(), l4.DialFailures)
	}
	c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.ReadAll(c)
	_ = c.Close()
	until("a visitor's counts", func(l4 *ingressv1.L4Status) bool { return l4.DialFailures == 1 })
	if mu.Lock(); len(lines) != 1 || !strings.Contains(lines[0].Path, c.LocalAddr().String()) || lines[0].RemoteAddr == "" {
		t.Errorf("the visitor's failed connection: %v", lines)
	}
	mu.Unlock()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	until("it listens now", func(l4 *ingressv1.L4Status) bool { return l4.LastDialOkMs > 0 })
}

// TestTCPProxyProtocolAndClose: with proxy_protocol the app reads a PROXY v2
// header carrying the client's address first; closing the proxy closes
// spliced connections too.
func TestTCPProxyProtocolAndClose(t *testing.T) {
	got := make(chan []byte, 1)
	app := upstream(t, func(c net.Conn) {
		hdr := make([]byte, 16+12)
		if _, err := io.ReadFull(c, hdr); err == nil {
			got <- hdr
		}
		_, _ = io.Copy(io.Discard, c) // hold the connection open until the proxy closes it
		_ = c.Close()
	})
	port := freeTCPPort(t)
	s := newL4Set()
	s.apply(testOpts("127.0.0.1"), tcpRoute(port, true, app.Addr().String()))
	c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	var hdr []byte
	select {
	case hdr = <-got:
	case <-time.After(3 * time.Second):
		t.Fatal("no PROXY header reached the app")
	}
	client := c.LocalAddr().(*net.TCPAddr)
	if !bytes.Equal(hdr[:12], []byte("\r\n\r\n\x00\r\nQUIT\n")) || hdr[12] != 0x21 || hdr[13] != 0x11 || binary.BigEndian.Uint16(hdr[14:16]) != 12 ||
		!net.IP(hdr[16:20]).Equal(client.IP) || int(binary.BigEndian.Uint16(hdr[24:26])) != client.Port || int(binary.BigEndian.Uint16(hdr[26:28])) != int(port) {
		t.Fatalf("PROXY v2 header % x for client %v", hdr, client)
	}
	done := make(chan struct{})
	go func() { s.close(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("closing the proxy waited for an open spliced connection")
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("the client's connection stayed open after the proxy closed")
	}
}

func TestProxyHeaderIPv6AndLocal(t *testing.T) {
	src := &net.TCPAddr{IP: net.ParseIP("2001:db8::1"), Port: 50000}
	dst := &net.TCPAddr{IP: net.ParseIP("::"), Port: 25565}
	h := netx.ProxyHeader(src, dst)
	if h[13] != 0x21 || binary.BigEndian.Uint16(h[14:16]) != 36 || len(h) != 16+36 || !net.IP(h[16:32]).Equal(src.IP) {
		t.Fatalf("IPv6 header % x", h)
	}
	if h := netx.ProxyHeader(nil, dst); h[12] != 0x20 || len(h) != 16 {
		t.Fatalf("LOCAL header % x", h)
	}
}

// TestHoldersFirst: of two routes on one public port, the one serving it now
// keeps it whatever the ids' order; the newcomer is the one left out.
func TestHoldersFirst(t *testing.T) {
	cur := &ingressv1.RouteSnapshot{L4Routes: []*ingressv1.L4Route{{Id: "z:tcp:23456", Protocol: "tcp", Port: 23456}}}
	next := &ingressv1.RouteSnapshot{L4Routes: []*ingressv1.L4Route{{Id: "a:tcp:23456", Protocol: "tcp", Port: 23456}, {Id: "z:tcp:23456", Protocol: "tcp", Port: 23456}}}
	r := &router{}
	kept, why := r.prune(holdersFirst(next, cur))
	if len(kept.L4Routes) != 1 || kept.L4Routes[0].Id != "z:tcp:23456" || why["a:tcp:23456"] == "" {
		t.Fatalf("kept %v, left out %v", kept.L4Routes, why)
	}
	// Names on the HTTPS port are apart from each other, whatever their case.
	sni := func(id, host string) *ingressv1.L4Route {
		return &ingressv1.L4Route{Id: id, Protocol: "tcp", ServerName: host, TlsTerminate: true}
	}
	cur = &ingressv1.RouteSnapshot{L4Routes: []*ingressv1.L4Route{sni("z", "a.example.com"), sni("y", "b.example.com")}}
	next = &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{{Id: "web", Hosts: []string{"shop.example.com"}}},
		L4Routes: []*ingressv1.L4Route{sni("a", "A.example.com"), sni("s", "SHOP.example.com"), sni("y", "b.example.com"), sni("z", "a.example.com")}}
	kept, why = r.prune(holdersFirst(next, cur))
	if len(kept.L4Routes) != 2 || len(kept.HttpRoutes) != 1 || why["a"] == "" || why["s"] == "" {
		t.Fatalf("names: kept %v, left out %v", kept.L4Routes, why)
	}
}

// TestPortsOnlyRouter (D436, F52): a machine that only carries ports has a table
// without web routes. Its router takes neither the HTTP nor the HTTPS port, so
// it runs beside a web server that has both, and a port that opens or closes
// leaves the open connections of the others alone. A service may have those two as
// well, once that web server is gone.
func TestPortsOnlyRouter(t *testing.T) {
	cfg, httpPort, httpsPort := testConfig(t, map[string]any{"portsOnly": true})
	var web []net.Listener // the machine's own web server
	for _, p := range []int{httpPort, httpsPort} {
		l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		web = append(web, l)
	}
	r := startRouter(t, cfg)

	// Both apps answer with who asked, so a connection that was made again shows.
	app := upstream(t, func(c net.Conn) {
		buf := make([]byte, 16)
		for {
			if _, err := c.Read(buf); err != nil {
				_ = c.Close()
				return
			}
			_, _ = io.WriteString(c, c.RemoteAddr().String())
		}
	})
	udpApp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udpApp.Close() }()
	go func() {
		buf := make([]byte, 16)
		for {
			_, from, err := udpApp.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = udpApp.WriteTo([]byte(from.String()), from)
		}
	}()

	route := func(proto string, port uint32, addr string) *ingressv1.L4Route {
		return &ingressv1.L4Route{Id: proto + ":" + strconv.Itoa(int(port)), Protocol: proto, Port: port,
			Endpoints: []*ingressv1.Endpoint{{Address: addr, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, DeploymentId: "d", Replica: "0"}}}
	}
	gen := uint64(0)
	apply := func(routes ...*ingressv1.L4Route) {
		t.Helper()
		gen++
		res, err := r.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{
			Snapshot: &ingressv1.RouteSnapshot{Generation: gen, ChallengeUpstream: "127.0.0.1:1", L4Routes: routes}}))
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range res.Msg.Statuses {
			if st.State == ingressv1.RouteState_ROUTE_STATE_ERROR || !st.GetL4().GetListening() {
				t.Fatalf("%s: %v", st.RouteId, st)
			}
		}
	}
	dial := func(proto string, port uint32) net.Conn {
		t.Helper()
		c, err := net.Dial(proto, net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	// ask is who the app sees at the other end, "" once the connection is over.
	ask := func(c net.Conn) string {
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = c.Write([]byte("?"))
		buf := make([]byte, 64)
		n, _ := c.Read(buf)
		return string(buf[:n])
	}

	first := route("tcp", freeTCPPort(t), app.Addr().String())
	voice := route("udp", freeTCPPort(t), udpApp.LocalAddr().String())
	second := route("tcp", freeTCPPort(t), app.Addr().String())
	apply(first, voice)
	a, b := dial("tcp", first.Port), dial("udp", voice.Port)
	seenA, seenB := ask(a), ask(b)
	if seenA == "" || seenB == "" {
		t.Fatalf("the ports do not answer: tcp %q, udp %q", seenA, seenB)
	}
	apply(first, voice, second) // one more port opens
	c := dial("tcp", second.Port)
	seenC := ask(c)
	if got := ask(a); got != seenA || seenC == "" {
		t.Fatalf("a port that opened: %q became %q, the new one says %q", seenA, got, seenC)
	}
	if got := ask(b); got != seenB {
		t.Fatalf("a port that opened ended a UDP session: %q became %q", seenB, got)
	}
	apply(voice, second) // and one closes
	if got := ask(a); got != "" {
		t.Fatalf("a closed port still carries its connection: %q", got)
	}
	if got := ask(b); got != seenB {
		t.Fatalf("a port that closed ended a UDP session of another: %q became %q", seenB, got)
	}
	if got := ask(c); got != seenC {
		t.Fatalf("a port that closed ended a connection of another: %q became %q", seenC, got)
	}
	apply()
	if c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(second.Port))), time.Second); err == nil {
		_ = c.Close()
		t.Fatal("the last port is still open without a route")
	}
	for _, l := range web {
		_ = l.Close()
	}
	apply(route("tcp", uint32(httpPort), app.Addr().String()), route("tcp", uint32(httpsPort), app.Addr().String()))
	if ask(dial("tcp", uint32(httpPort))) == "" || ask(dial("tcp", uint32(httpsPort))) == "" {
		t.Fatal("a service does not get the ports that no website needs here")
	}
}
