package caddy

import (
	"net"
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
	s.apply("127.0.0.1", []*ingressv1.L4Route{{Id: "r", Protocol: "udp", Port: port, Endpoints: []*ingressv1.Endpoint{
		{Address: a.LocalAddr().String(), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE},
		{Address: b.LocalAddr().String(), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE},
	}}}, 5000)
	if msg := s.status("r"); msg != "" {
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
