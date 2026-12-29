package link

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"
)

// kernel is a machine's WireGuard as its carrier sees it: a UDP socket on loopback.
type kernel struct {
	t *testing.T
	*net.UDPConn
}

func newKernel(t *testing.T) *kernel {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadBuffer(4 << 20)
	t.Cleanup(func() { _ = c.Close() })
	return &kernel{t, c}
}

func (k *kernel) port() uint16 { return k.LocalAddr().(*net.UDPAddr).AddrPort().Port() }

func (k *kernel) send(to netip.AddrPort, b []byte) {
	k.t.Helper()
	if _, err := k.WriteToUDPAddrPort(b, to); err != nil {
		k.t.Fatal(err)
	}
}

// next is the packet that arrives within d, nil for none.
func (k *kernel) next(d time.Duration) ([]byte, netip.AddrPort) {
	b := make([]byte, 1<<16)
	_ = k.SetReadDeadline(time.Now().Add(d))
	n, from, err := k.ReadFromUDPAddrPort(b)
	if err != nil {
		return nil, from
	}
	return b[:n], from
}

func options(told bool) CarrierOptions {
	return CarrierOptions{Told: told, Delay: func() time.Duration { return 100 * time.Millisecond }, Window: func() int { return 4 << 20 }}
}

// sides are the server's half and a node's, each with its WireGuard.
type sides struct {
	server, node *Carrier
	sk, nk       *kernel
}

func newSides(t *testing.T) *sides {
	t.Helper()
	s := &sides{sk: newKernel(t), nk: newKernel(t)}
	for told, c := range map[bool]**Carrier{false: &s.server, true: &s.node} {
		got, err := NewCarrier(options(told))
		if err != nil {
			t.Fatal(err)
		}
		*c = got
		t.Cleanup(got.Close)
	}
	s.server.SetPort(s.sk.port())
	s.server.SetFarPort(s.nk.port())
	return s
}

// join runs both over a line and answers how each ended.
func (s *sides) join(t *testing.T, silence time.Duration, a, b net.Conn) chan error {
	ended := make(chan error, 2)
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { ended <- s.server.Run(ctx, a, silence) })
	wg.Go(func() { ended <- s.node.Run(ctx, b, silence) })
	t.Cleanup(func() { cancel(); wg.Wait() })
	return ended
}

// answers waits until a packet of the node's comes out at the server.
func (s *sides) answers(t *testing.T) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
		s.nk.send(s.node.Addr(), []byte("hello"))
		if b, _ := s.sk.next(20 * time.Millisecond); b != nil {
			for b != nil {
				b, _ = s.sk.next(20 * time.Millisecond)
			}
			return
		}
	}
	t.Fatal("nothing comes through")
}

// Packets of every size come out as they went in, from the address the other
// kernel knows the peer by.
func TestCarrierMovesPackets(t *testing.T) {
	s := newSides(t)
	patient := func() time.Duration { return time.Minute } // on a busy machine the window would shrink below the largest one
	s.server.o.Delay, s.node.o.Delay = patient, patient
	a, b := net.Pipe()
	s.join(t, 5*time.Second, a, b)
	s.answers(t)
	// One is dropped while too much before it is not acknowledged yet, and WireGuard's TCP sends it again.
	carry := func(from *kernel, to netip.AddrPort, at *kernel, p []byte) (got []byte, by netip.AddrPort) {
		for range 5 {
			from.send(to, p)
			if got, by = at.next(time.Second); got != nil {
				break
			}
		}
		return got, by
	}
	for _, n := range []int{1, 32, 148, 1280 + 32, 1420 + 32, 9000 + 32, 65000} { // up to what mesh.mtu allows and beyond
		p := bytes.Repeat([]byte{byte(n), 0, 7}, n/3+1)[:n]
		if got, from := carry(s.nk, s.node.Addr(), s.sk, p); !bytes.Equal(got, p) || from != s.server.Addr() {
			t.Fatalf("%d bytes to the server: %d came, from %s", n, len(got), from)
		}
		if got, from := carry(s.sk, s.server.Addr(), s.nk, p); !bytes.Equal(got, p) || from != s.node.Addr() {
			t.Fatalf("%d bytes to the node: %d came, from %s", n, len(got), from)
		}
	}
}

// Only the server says where the other side's WireGuard listens. A node that
// could would reach every program that listens on the server's own loopback. And
// no other program on a machine gets a packet carried.
func TestCarrierReachesOnlyWireGuard(t *testing.T) {
	s := newSides(t)
	secret, stranger := newKernel(t), newKernel(t)
	a, b := net.Pipe()
	go func(server *Carrier, a net.Conn) { _ = server.Run(t.Context(), a, 5*time.Second) }(s.server, a)
	packet := func(p string) []byte { return append(binary.BigEndian.AppendUint16(nil, uint16(len(p))), p...) }
	for _, m := range [][]byte{control(kindPort, uint64(secret.port())), packet("GET / HTTP/1.1"), {0, 0, 99, 0, 0, 0, 0, 0, 0, 0, 0}, control(kindPort, 1<<40), packet("again")} {
		if _, err := b.Write(m); err != nil {
			t.Fatal(err)
		}
	}
	go func(b net.Conn) { _, _ = io.Copy(io.Discard, b) }(b)
	for _, want := range []string{"GET / HTTP/1.1", "again"} {
		if got, _ := s.sk.next(5 * time.Second); string(got) != want {
			t.Fatalf("WireGuard got %q, want %q", got, want)
		}
	}
	if got, _ := secret.next(100 * time.Millisecond); got != nil {
		t.Fatalf("a node reached another program of the server: %q", got)
	}

	s = newSides(t)
	a, b = net.Pipe()
	s.join(t, 5*time.Second, a, b)
	s.answers(t)
	stranger.send(s.node.Addr(), []byte("not from WireGuard"))
	if got, _ := s.sk.next(100 * time.Millisecond); got != nil {
		t.Fatalf("a packet of another program was carried: %q", got)
	}
}

// The next connection takes over before the old one ends, and WireGuard is told
// no new address. In between nothing is waited for: it is lost, as on a cut cable.
func TestNextConnectionTakesOver(t *testing.T) {
	s := newSides(t)
	here, there := s.server.Addr(), s.node.Addr()
	a1, b1 := net.Pipe()
	first := s.join(t, 5*time.Second, a1, b1)
	s.answers(t)
	a2, b2 := net.Pipe()
	s.join(t, 5*time.Second, a2, b2)
	for range 2 {
		select {
		case err := <-first:
			if err == nil {
				t.Error("the connection before ended without a reason")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the connection before stays")
		}
	}
	s.answers(t)
	_ = a2.Close()
	time.Sleep(50 * time.Millisecond)
	s.nk.send(there, []byte("nobody carries this"))
	a3, b3 := net.Pipe()
	s.join(t, 5*time.Second, a3, b3)
	s.answers(t)
	if s.server.Addr() != here || s.node.Addr() != there {
		t.Error("the address changed with the connection")
	}
}
