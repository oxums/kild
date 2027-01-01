//go:build linux

package container

import (
	"net"
	"slices"
	"testing"
	"time"
)

// The kernel's own answer for each state busy and waiting tell apart. No root:
// this process has a network namespace too.
func TestDumpSockets(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	port := uint16(l.Addr().(*net.TCPAddr).Port) //nolint:gosec // a port
	u, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 here: ", err)
	}
	defer func() { _ = u.Close() }()
	udpPort := uint16(u.LocalAddr().(*net.UDPAddr).Port) //nolint:gosec // a port

	mine := func() (out []sock) {
		t.Helper()
		all, err := dumpSockets()
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range all {
			if s.port == port && !s.udp || s.port == udpPort && s.udp {
				out = append(out, s)
			}
		}
		return out
	}
	// until asks again until it is so: loopback delivers a moment later.
	until := func(what string, ok func([]sock) bool) {
		t.Helper()
		var s []sock
		for range 100 {
			if s = mine(); ok(s) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("%s: %+v, busy %q", what, s, busy(s, 0))
	}
	atRest := func(s []sock) bool { return busy(s, 0) == "" && !anyWaiting(s) }
	wanted := func(s []sock) bool { return busy(s, 0) != "" && anyWaiting(s) }

	until("only listening", func(s []sock) bool { return len(s) == 2 && atRest(s) })
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	until("a connection nobody accepted", wanted)
	srv, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()
	until("accepted, nothing said", atRest)
	buf := make([]byte, 16)
	_, _ = c.Write([]byte("hello"))
	until("a request nobody read", wanted)
	if _, err := srv.Read(buf); err != nil {
		t.Fatal(err)
	}
	until("a request with no answer yet", func(s []sock) bool { return busy(s, 0) != "" && !anyWaiting(s) })
	time.Sleep(50 * time.Millisecond)
	_, _ = srv.Write([]byte("bye"))
	if _, err := c.Read(buf); err != nil {
		t.Fatal(err)
	}
	until("answered", atRest)
	if why := busy(mine(), time.Hour); why == "" {
		t.Error("it was used within the hour")
	}
	_ = c.Close()
	until("the far end hung up", atRest)
	c, err = net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	mute, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mute.Close() }()
	_ = c.Close()
	until("one that hung up without a word", func(s []sock) bool {
		return atRest(s) && slices.ContainsFunc(s, func(x sock) bool { return x.hungUp && x.received == 0 })
	})

	p, err := net.Dial("udp6", u.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	_, _ = p.Write([]byte("ping"))
	until("a packet on a UDP port", wanted)
}
