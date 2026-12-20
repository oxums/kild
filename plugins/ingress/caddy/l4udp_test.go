package caddy

import (
	"net"
	"runtime"
	"strconv"
	"testing"
	"time"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// TestUDPProxy: datagrams reach an endpoint and replies come back to the
// client; a client keeps its endpoint (session) while two upstreams share
// new clients round robin.
func TestUDPProxy(t *testing.T) {
	echo := func(tag string) *net.UDPConn {
		c, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			buf := make([]byte, 1500)
			for {
				n, from, err := c.ReadFrom(buf)
				if err != nil {
					return
				}
				_, _ = c.WriteTo(append([]byte(tag+":"), buf[:n]...), from)
			}
		}()
		return c
	}
	a, b := echo("a"), echo("b")
	defer func() { _ = a.Close(); _ = b.Close() }()
	// Find a free port for the proxy.
	probe, _ := net.ListenPacket("udp", "127.0.0.1:0")
	port := uint32(probe.LocalAddr().(*net.UDPAddr).Port)
	_ = probe.Close()
	s := newUDPSet()
	defer s.close()
	s.apply(testOpts("127.0.0.1"), []*ingressv1.L4Route{{Id: "r", Protocol: "udp", Port: port, Endpoints: []*ingressv1.Endpoint{
		{Address: a.LocalAddr().String(), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE},
		{Address: b.LocalAddr().String(), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE},
	}}})
	if msg, _ := s.status("r"); msg != "" {
		t.Fatal(msg)
	}
	ask := func(c net.Conn, msg string) string {
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := c.Write([]byte(msg)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 1500)
		n, err := c.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		return string(buf[:n])
	}
	seen := map[byte]bool{}
	for range 2 {
		c, err := net.Dial("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
		if err != nil {
			t.Fatal(err)
		}
		first := ask(c, "hi")
		if second := ask(c, "again"); second[0] != first[0] || second[2:] != "again" {
			t.Fatalf("session moved: %q then %q", first, second)
		}
		seen[first[0]] = true
		_ = c.Close()
	}
	if !seen['a'] || !seen['b'] {
		t.Fatalf("new clients were not spread over both endpoints: %v", seen)
	}
}

func testOpts(bind string) l4Opts {
	return l4Opts{bind: bind, dialMs: 2000, probeMs: 0, logMs: 0, udpIdleMs: 5000, udpMax: 100, udpBuf: 2048}
}

// TestUDPSessionLife: a session whose upstream errors (ICMP port unreachable
// while the app restarts) ends, so the client's next datagram starts a new
// one; a session pinned to an endpoint that left the route ends at apply;
// new clients past udpMax are dropped and counted.
func TestUDPSessionLife(t *testing.T) {
	echo, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = echo.Close() }()
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := echo.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = echo.WriteTo(buf[:n], from)
		}
	}()
	// A port nothing listens on: datagrams to it come back as ICMP port unreachable.
	dead, _ := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	deadAddr := dead.LocalAddr().String()
	_ = dead.Close()
	probe, _ := net.ListenPacket("udp", "127.0.0.1:0")
	port := uint32(probe.LocalAddr().(*net.UDPAddr).Port)
	_ = probe.Close()

	s := newUDPSet()
	defer s.close()
	route := func(addrs ...string) []*ingressv1.L4Route {
		rt := &ingressv1.L4Route{Id: "r", Protocol: "udp", Port: port}
		for _, a := range addrs {
			rt.Endpoints = append(rt.Endpoints, &ingressv1.Endpoint{Address: a, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE})
		}
		return []*ingressv1.L4Route{rt}
	}
	o := testOpts("127.0.0.1")
	o.udpMax = 1
	s.apply(o, route(deadAddr))
	p := s.proxies[port]
	c, err := net.Dial("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	count := func() int {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.sess)
	}
	_, _ = c.Write([]byte("x"))
	deadline := time.Now().Add(3 * time.Second)
	if runtime.GOOS == "linux" { // Linux reports the ICMP error on the connected socket; Go turns that off on Windows (SIO_UDP_CONNRESET)
		// Wait for the refusal itself: before "x" is read there is no session either.
		refused := func() bool { _, l4 := s.status("r"); return l4 != nil && l4.DialFailures > 0 }
		for (!refused() || count() != 0) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if n := count(); n != 0 {
			t.Fatalf("a session whose upstream refused is still open (%d)", n)
		}
		if _, l4 := s.status("r"); l4 == nil || l4.LastDialError == "" || l4.DialFailures == 0 {
			t.Fatalf("the refusal was not recorded: %v", l4)
		}
	} else { // no ICMP feedback: wait until "x" opened its session, so it can't reach the app applied next
		for count() != 1 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
	}

	// The app is back on another address: apply, and the client's next datagram gets a reply.
	s.apply(o, route(echo.LocalAddr().String()))
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = c.Write([]byte("hi"))
	buf := make([]byte, 64)
	if n, err := c.Read(buf); err != nil || string(buf[:n]) != "hi" {
		t.Fatalf("no reply after the app came back: %q %v", buf[:n], err)
	}
	if count() != 1 {
		t.Fatalf("want one session, got %d", count())
	}
	// A second client is over udpMax (1): dropped and counted.
	c2, _ := net.Dial("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
	defer func() { _ = c2.Close() }()
	_, _ = c2.Write([]byte("hi"))
	deadline = time.Now().Add(2 * time.Second)
	for p.st.refused.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if p.st.refused.Load() == 0 || count() != 1 {
		t.Fatalf("a client over the session limit was not refused: refused %d, sessions %d", p.st.refused.Load(), count())
	}
	// The endpoint leaves the route: its sessions end at once.
	s.apply(o, route())
	if count() != 0 {
		t.Fatalf("a session pinned to a removed endpoint survived the apply")
	}
}
