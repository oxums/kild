package netx

import (
	"errors"
	"fmt"
	"net"
	"testing"
	"time"
)

func hasIPv6() bool {
	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

// TestListenBothStacks: an address with no host answers on 127.0.0.1 and on
// ::1, from two sockets (the WSL relay mirrors each family it sees), and
// Close stops both.
func TestListenBothStacks(t *testing.T) {
	ln, err := Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("ok"))
			_ = c.Close()
		}
	}()
	hosts := []string{"127.0.0.1"}
	if hasIPv6() {
		hosts = append(hosts, "::1")
		if _, ok := ln.(*multi); !ok {
			t.Fatalf("want two sockets on a host with IPv6, got %T", ln)
		}
	}
	for _, h := range hosts {
		c, err := net.DialTimeout("tcp", net.JoinHostPort(h, port), 2*time.Second)
		if err != nil {
			t.Fatalf("%s: %v", h, err)
		}
		buf := make([]byte, 2)
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := c.Read(buf); err != nil || string(buf) != "ok" {
			t.Fatalf("%s: read %q, %v", h, buf, err)
		}
		_ = c.Close()
	}
	// The port is taken on both families: a second listener fails as in use.
	if _, err := Listen("tcp", ":"+port); !InUse(err) {
		t.Fatalf("second listen on %s: want in use, got %v", port, err)
	}
	_ = ln.Close()
	if _, err := ln.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("accept after close: %v", err)
	}
	if _, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), time.Second); err == nil {
		t.Fatal("still listening after close")
	}
}

// TestHeldByOneSocket: a port that another program has with one socket for both
// families, as most do, is in use. Windows would let us open it beside that one.
func TestHeldByOneSocket(t *testing.T) {
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	if _, err := Listen("tcp", fmt.Sprintf(":%d", ln.Addr().(*net.TCPAddr).Port)); !InUse(err) {
		t.Errorf("tcp: want in use, got %v", err)
	}
	pc, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pc.Close() }()
	if _, err := ListenPacket("udp", fmt.Sprintf(":%d", pc.LocalAddr().(*net.UDPAddr).Port)); !InUse(err) {
		t.Errorf("udp: want in use, got %v", err)
	}
}

func TestListenPacketBothStacks(t *testing.T) {
	pcs, err := ListenPacket("udp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, pc := range pcs {
			_ = pc.Close()
		}
	}()
	if want := map[bool]int{true: 2, false: 1}[hasIPv6()]; len(pcs) != want {
		t.Fatalf("want %d sockets, got %d", want, len(pcs))
	}
	_, port, _ := net.SplitHostPort(pcs[0].LocalAddr().String())
	if _, err := ListenPacket("udp", ":"+port); !InUse(err) {
		t.Fatalf("second listen on udp %s: want in use, got %v", port, err)
	}
	// A host is passed through: one socket.
	one, err := ListenPacket("udp", "127.0.0.1:0")
	if err != nil || len(one) != 1 {
		t.Fatalf("127.0.0.1:0: %v, %d sockets", err, len(one))
	}
	_ = one[0].Close()
}
