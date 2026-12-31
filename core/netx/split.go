package netx

import (
	"io"
	"net"
	"sync"
	"time"
)

// SplitProxied makes one port serve two kinds of callers. Whoever begins with a
// PROXY protocol header goes to proxied, which reads the header (ReadProxyHeader,
// within what is left of wait) and closes the connection; everybody else is
// accepted from the listener it returns.
//
// The specification forbids a receiver to guess whether the header is there,
// because untrusted callers could then make up an address. That is about one service.
// Here the two are different ones: what is behind proxied cannot be had without the
// header, and what is behind the listener never hears of an address in one.
func SplitProxied(ln net.Listener, wait func() time.Duration, proxied func(net.Conn)) net.Listener {
	l := &splitListener{Listener: ln, conns: make(chan net.Conn), errs: make(chan error), done: make(chan struct{})}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				select { // whoever accepts decides whether to go on, and how soon
				case l.errs <- err:
					continue
				case <-l.done:
					return
				}
			}
			go l.sort(c, wait(), proxied)
		}
	}()
	return l
}

type splitListener struct {
	net.Listener
	conns chan net.Conn
	errs  chan error
	once  sync.Once
	done  chan struct{}
}

func (l *splitListener) sort(c net.Conn, wait time.Duration, proxied func(net.Conn)) {
	_ = c.SetReadDeadline(time.Now().Add(wait))
	first := make([]byte, 1)
	if _, err := io.ReadFull(c, first); err != nil {
		_ = c.Close()
		return
	}
	if t, ok := c.(*net.TCPConn); ok {
		c = &tcpPeeked{TCPConn: t, first: first}
	} else {
		c = &peeked{Conn: c, first: first}
	}
	if first[0] == ProxySignature[0] { // no HTTP request starts with it
		proxied(c)
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	select {
	case l.conns <- c:
	case <-l.done:
		_ = c.Close()
	}
}

func (l *splitListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case err := <-l.errs:
		return nil, err
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *splitListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}

// peeked gives back the byte that was read first.
type peeked struct {
	net.Conn
	first []byte
}

func (c *peeked) Read(b []byte) (int, error) { return readFirst(&c.first, c.Conn, b) }

// tcpPeeked keeps what the kernel can copy by itself: files to it, and other
// connections once its first byte was read.
type tcpPeeked struct {
	*net.TCPConn
	first []byte
}

func (c *tcpPeeked) Read(b []byte) (int, error) { return readFirst(&c.first, c.TCPConn, b) }

func (c *tcpPeeked) WriteTo(w io.Writer) (int64, error) {
	if len(c.first) > 0 {
		return io.Copy(w, struct{ io.Reader }{c})
	}
	return c.TCPConn.WriteTo(w)
}

func readFirst(first *[]byte, r io.Reader, b []byte) (int, error) {
	if len(*first) == 0 {
		return r.Read(b)
	}
	n := copy(b, *first)
	*first = (*first)[n:]
	return n, nil
}
