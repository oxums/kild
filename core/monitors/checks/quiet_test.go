package checks

import (
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// TestQuietNamesNoAddressOfOurs: another instance has its own server cut the connection. Go's error
// then names both ends, and ours is an address of this network.
func TestQuietNamesNoAddressOfOurs(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	ours := make(chan string, 8)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			ours <- c.RemoteAddr().String()
			_, _ = io.ReadFull(c, make([]byte, 1))
			_ = c.(*net.TCPConn).SetLinger(0) // a reset, not an end
			_ = c.Close()
		}
	}()
	addr := l.Addr().(*net.TCPAddr)
	for _, sp := range []Spec{{Type: HTTP, URL: "http://" + addr.String()}, {Type: Cert, Host: "127.0.0.1", Port: addr.Port}} {
		if err := Normalize(&sp); err != nil {
			t.Fatal(err)
		}
		r := Run(t.Context(), sp, Options{Refuse: func(net.IP) error { return nil }, Timeout: 5 * time.Second})
		if us := <-ours; r.Up || strings.Contains(r.Message, us) || strings.Contains(r.Message, "->") {
			t.Errorf("%s from %s: %+v", sp.Type, us, r)
		}
	}
}
