// Package netx holds the listen helpers every Kild listener uses.
//
// Listen and ListenPacket open an address with no host (":7680") as two
// sockets, 0.0.0.0 and [::] (IPV6_V6ONLY, which Go sets for "tcp6"/"udp6"),
// instead of Go's single dual-stack [::] socket. Relays that mirror a
// listening socket elsewhere follow its family: WSL 2's NAT-mode localhost
// forwarding (wslrelay) mirrors a dual-stack [::] socket on Windows' ::1 only,
// so a client that resolves localhost to 127.0.0.1 first (Java, so Minecraft)
// is refused. Two sockets are mirrored on both. A host without IPv6 (disabled
// in the kernel, no [::]) gets the IPv4 socket alone.
//
// On Windows a program that has the port with one dual-stack socket, as most
// do, stops neither of the two, whatever options they have, and each connection
// then goes to one program or the other. So there both helpers first ask with a
// socket of that kind.
package netx

import (
	"errors"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"syscall"
)

// InUse reports whether err is "address already in use" (Linux, macOS, Windows).
func InUse(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return errors.Is(err, syscall.EADDRINUSE) || strings.Contains(s, "address already in use") || strings.Contains(s, "Only one usage of each socket address")
}

// Denied reports whether err is a missing privilege (a port below 1024 without root).
func Denied(err error) bool {
	return err != nil && (errors.Is(err, syscall.EACCES) || strings.Contains(err.Error(), "permission denied") || strings.Contains(err.Error(), "access permissions"))
}

// wildcard reports whether addr has no host, so both stacks should be opened.
func wildcard(addr string) (port string, ok bool) {
	host, port, err := net.SplitHostPort(addr)
	return port, err == nil && host == ""
}

// held is why a port cannot be had when another program has it with one
// dual-stack socket, which open opens too.
func held(open func() (io.Closer, error)) error {
	if runtime.GOOS != "windows" {
		return nil // there the two sockets are refused themselves
	}
	c, err := open()
	if err == nil {
		return c.Close()
	}
	if InUse(err) {
		return err
	}
	return nil
}

// Listen is net.Listen, except that "tcp" on an address with no host opens
// 0.0.0.0 and [::] as two sockets behind one net.Listener.
func Listen(network, addr string) (net.Listener, error) {
	port, ok := wildcard(addr)
	if network != "tcp" || !ok {
		return net.Listen(network, addr)
	}
	if err := held(func() (io.Closer, error) { return net.Listen(network, addr) }); err != nil {
		return nil, err
	}
	for try := 0; ; try++ {
		v4, err := net.Listen("tcp4", net.JoinHostPort("0.0.0.0", port))
		if err != nil {
			if InUse(err) || Denied(err) {
				return nil, err
			}
			return net.Listen("tcp6", net.JoinHostPort("::", port)) // an IPv6-only host
		}
		_, got, _ := net.SplitHostPort(v4.Addr().String()) // port 0: the IPv6 socket takes the port the IPv4 one got
		v6, err := net.Listen("tcp6", net.JoinHostPort("::", got))
		switch {
		case err == nil:
			return newMulti(v4, v6), nil
		case InUse(err) && port == "0" && try < 8: // another program has that port on IPv6 only: pick again
			_ = v4.Close()
			continue
		case InUse(err) || Denied(err):
			_ = v4.Close()
			return nil, err
		}
		return v4, nil // no IPv6 on this host
	}
}

// ListenPacket opens a UDP address. "udp" on an address with no host gives
// two sockets, 0.0.0.0 and [::]; a reply must leave through the socket its
// request came in on (the client's address family). Anything else gives one.
func ListenPacket(network, addr string) ([]net.PacketConn, error) {
	port, ok := wildcard(addr)
	if network != "udp" || !ok {
		pc, err := net.ListenPacket(network, addr)
		if err != nil {
			return nil, err
		}
		return []net.PacketConn{pc}, nil
	}
	if err := held(func() (io.Closer, error) { return net.ListenPacket(network, addr) }); err != nil {
		return nil, err
	}
	for try := 0; ; try++ {
		v4, err := net.ListenPacket("udp4", net.JoinHostPort("0.0.0.0", port))
		if err != nil {
			if InUse(err) || Denied(err) {
				return nil, err
			}
			v6, err := net.ListenPacket("udp6", net.JoinHostPort("::", port))
			if err != nil {
				return nil, err
			}
			return []net.PacketConn{v6}, nil
		}
		_, got, _ := net.SplitHostPort(v4.LocalAddr().String())
		v6, err := net.ListenPacket("udp6", net.JoinHostPort("::", got))
		switch {
		case err == nil:
			return []net.PacketConn{v4, v6}, nil
		case InUse(err) && port == "0" && try < 8:
			_ = v4.Close()
			continue
		case InUse(err) || Denied(err):
			_ = v4.Close()
			return nil, err
		}
		return []net.PacketConn{v4}, nil
	}
}

// multi is several listeners behind one: Accept returns whichever has a
// connection, Close closes them all. Errors other than closing (EMFILE) are
// handed to the caller, whose accept loop backs off as it would for one.
type multi struct {
	lns  []net.Listener
	ch   chan accepted
	done chan struct{}
	once sync.Once
}

type accepted struct {
	c   net.Conn
	err error
}

func newMulti(lns ...net.Listener) *multi {
	m := &multi{lns: lns, ch: make(chan accepted), done: make(chan struct{})}
	for _, l := range lns {
		go func() {
			for {
				c, err := l.Accept()
				if errors.Is(err, net.ErrClosed) {
					return
				}
				select {
				case m.ch <- accepted{c, err}:
				case <-m.done:
					if c != nil {
						_ = c.Close()
					}
					return
				}
			}
		}()
	}
	return m
}

func (m *multi) Accept() (net.Conn, error) {
	select {
	case a := <-m.ch:
		return a.c, a.err
	case <-m.done:
		return nil, &net.OpError{Op: "accept", Net: "tcp", Addr: m.Addr(), Err: net.ErrClosed}
	}
}

func (m *multi) Close() error {
	var errs []error
	m.once.Do(func() {
		close(m.done)
		for _, l := range m.lns {
			errs = append(errs, l.Close())
		}
	})
	return errors.Join(errs...)
}

// Addr is the IPv4 socket's address (the port is the same on both).
func (m *multi) Addr() net.Addr { return m.lns[0].Addr() }

// Addrs lists the sockets behind a listener from Listen ("0.0.0.0:p", "[::]:p").
func Addrs(l net.Listener) []string {
	var out []string
	if m, ok := l.(*multi); ok {
		for _, x := range m.lns {
			out = append(out, x.Addr().String())
		}
		return out
	}
	return []string{l.Addr().String()}
}

// HasIPv6 reports whether this host can open an IPv6 socket (checked once).
var HasIPv6 = sync.OnceValue(func() bool {
	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
})
