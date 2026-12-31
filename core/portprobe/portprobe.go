// Package portprobe finds out whether people outside get to a TCP or UDP port
// of a machine (D437). That machine answers one question, which only this Kild
// knows, and another machine asks it at its public address. The right answer
// proves that the way is open, and whose machine is at its end: a router or a
// proxy that takes every connection does not know it. The answer also says which
// address the question came from, so the server can tell a visitor from outside
// from a neighbour behind the same router.
//
// The shape is AutoNAT v2's dial back with a nonce, turned round: the machine
// that is asked about listens, and nobody who is not part of this Kild is ever
// dialed (https://github.com/libp2p/specs/blob/master/autonat/autonat-v2.md).
// An answer is shorter than its question, so the port multiplies nobody's
// traffic, and what is not the question gets no answer at all.
//
// A port that the router of this process has open is asked too: the router lets
// a waiting door look at new connections first (At), and passes on what is no
// question. The app behind the port never sees a probe. It would write a line
// about each one, a sleeping one would wake, and MySQL locks an address out
// after 100 connections that say nothing (max_connect_errors).
package portprobe

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lu2000luk/kild/core/netx"
)

const (
	questionBytes = 96
	answerBytes   = 32
	maxAnswer     = answerBytes + 45 // and the longest IPv6 address: shorter than the question
	portTries     = 20               // to find a free port of a range
	udpSends      = 3                // a datagram may get lost
)

// New makes a question and its answer.
func New() (question, answer []byte) {
	b := make([]byte, questionBytes+answerBytes)
	_, _ = rand.Read(b)
	return b[:questionBytes:questionBytes], b[questionBytes:]
}

// Door answers one question on one port.
type Door struct {
	question, answer []byte
	peek             time.Duration
}

func (d *Door) reply(from net.Addr) []byte {
	ip, _ := netip.ParseAddrPort(from.String())
	return append(bytes.Clone(d.answer), ip.Addr().Unmap().WithZone("").String()...)
}

// Meet looks whether a new connection asks the question, and answers it. If not,
// read is what the client sent already, for whoever serves the port. A client
// that waits for the app to speak first is held up for the door's peek time.
func (d *Door) Meet(c net.Conn) (answered bool, read []byte) {
	_ = c.SetReadDeadline(time.Now().Add(d.peek))
	defer func() { _ = c.SetReadDeadline(time.Time{}) }()
	buf := make([]byte, len(d.question))
	n := 0
	for n < len(buf) {
		m, err := c.Read(buf[n:])
		n += m
		if subtle.ConstantTimeCompare(buf[:n], d.question[:n]) != 1 || err != nil && n < len(buf) {
			return false, buf[:n]
		}
	}
	_ = c.SetWriteDeadline(time.Now().Add(d.peek))
	_, _ = c.Write(d.reply(c.RemoteAddr()))
	_ = c.SetWriteDeadline(time.Time{})
	return true, nil
}

// Packet is the answer to a datagram, nil when it is not the question.
func (d *Door) Packet(b []byte, from net.Addr) []byte {
	if len(b) != len(d.question) || subtle.ConstantTimeCompare(b, d.question) != 1 {
		return nil
	}
	return d.reply(from)
}

type spot struct {
	proto string
	port  int
}

// Ports that a router of this process has open, the doors that wait at them,
// and the ports that are open for a question alone.
var (
	mu      sync.Mutex
	held    = map[spot]int{}
	doors   = map[spot]*Door{}
	asked   = map[spot]*Opened{}
	waiting atomic.Int32 // doors: nothing to look up for the connections of every day
)

// Hold is for the router of this process: it opens a port with listen, and calls
// release when it closes it. A question that has the port only for itself makes room.
func Hold(proto string, port int, listen func() error) (release func(), err error) {
	s := spot{proto, port}
	mu.Lock()
	o := asked[s]
	mu.Unlock()
	if o != nil {
		o.Close()
	}
	if err := listen(); err != nil {
		return nil, err
	}
	mu.Lock()
	held[s]++
	mu.Unlock()
	return func() {
		mu.Lock()
		defer mu.Unlock()
		if held[s]--; held[s] <= 0 {
			delete(held, s)
		}
	}, nil
}

// At is the door that waits at a port the router has open, nil nearly always.
func At(proto string, port int) *Door {
	if waiting.Load() == 0 {
		return nil
	}
	mu.Lock()
	defer mu.Unlock()
	return doors[spot{proto, port}]
}

// Ask is one question a machine is to answer.
type Ask struct {
	Proto            string // tcp or udp
	Port             int    // 0: any free one from Low to High
	Low, High        int
	Question, Answer []byte
	// Peek is how long a client of an open port may be held up while it is not
	// clear whether it asks the question; Wait how long one of a port that was
	// opened for this may take to ask it.
	Peek, Wait time.Duration
}

func (a Ask) check() error {
	switch {
	case a.Proto != "tcp" && a.Proto != "udp":
		return fmt.Errorf("protocol %q is neither tcp nor udp", a.Proto)
	case len(a.Question) != questionBytes || len(a.Answer) != answerBytes:
		return errors.New("the question or its answer has the wrong length")
	case a.Port < 0 || a.Port > 65535 || a.Port == 0 && (a.Low < 1 || a.High > 65535 || a.Low > a.High):
		return fmt.Errorf("there is no port %d, or none from %d to %d", a.Port, a.Low, a.High)
	}
	return nil
}

// ErrTaken: another program on this machine has the port.
var ErrTaken = errors.New("another program has the port")

// Opened answers the question until it is closed.
type Opened struct {
	Port int
	Held bool // the router of this process has the port open, for a service
	stop func()
	once sync.Once
}

// Close frees the port.
func (o *Opened) Close() { o.once.Do(o.stop) }

// Open answers a.Question on a port of this machine until it is closed.
func Open(a Ask) (*Opened, error) {
	if err := a.check(); err != nil {
		return nil, err
	}
	if a.Port > 0 {
		if o := atHeld(a); o != nil {
			return o, nil
		}
		return alone(a, a.Port)
	}
	err := ErrTaken
	for range portTries {
		o, lerr := alone(a, a.Low+mrand.IntN(a.High-a.Low+1)) //nolint:gosec // any free one
		if lerr == nil {
			return o, nil
		}
		err = lerr
	}
	return nil, err
}

// alone opens a port for the question and nothing else.
func alone(a Ask, port int) (*Opened, error) {
	o, err := listen(a, port)
	if err != nil {
		return nil, err
	}
	s, stop := spot{a.Proto, port}, o.stop
	o.stop = func() {
		stop()
		mu.Lock()
		defer mu.Unlock()
		if asked[s] == o {
			delete(asked, s)
		}
	}
	mu.Lock()
	asked[s] = o
	mu.Unlock()
	return o, nil
}

func atHeld(a Ask) *Opened {
	s, d := spot{a.Proto, a.Port}, &Door{a.Question, a.Answer, a.Peek}
	mu.Lock()
	defer mu.Unlock()
	if held[s] == 0 {
		return nil
	}
	if doors[s] == nil {
		waiting.Add(1)
	}
	doors[s] = d
	return &Opened{Port: a.Port, Held: true, stop: func() {
		mu.Lock()
		defer mu.Unlock()
		if doors[s] == d { // not one that asked after this
			delete(doors, s)
			waiting.Add(-1)
		}
	}}
}

func listen(a Ask, port int) (*Opened, error) {
	addr, d := net.JoinHostPort("", strconv.Itoa(port)), &Door{a.Question, a.Answer, a.Wait}
	if a.Proto == "udp" {
		pcs, err := netx.ListenPacket("udp", addr)
		if err != nil {
			return nil, listenErr(err)
		}
		for _, pc := range pcs {
			go func() {
				buf := make([]byte, 2*questionBytes)
				for {
					n, from, err := pc.ReadFrom(buf)
					switch {
					case errors.Is(err, net.ErrClosed):
						return
					case err != nil: // too long for a question, or word of an earlier answer that found nobody
						time.Sleep(5 * time.Millisecond)
						continue
					}
					if out := d.Packet(buf[:n], from); out != nil {
						_, _ = pc.WriteTo(out, from)
					}
				}
			}()
		}
		return &Opened{Port: port, stop: func() {
			for _, pc := range pcs {
				_ = pc.Close()
			}
		}}, nil
	}
	ln, err := netx.Listen("tcp", addr)
	if err != nil {
		return nil, listenErr(err)
	}
	room := make(chan struct{}, 16) // whoever else finds the port meanwhile
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			select {
			case room <- struct{}{}:
				go func() {
					d.Meet(c)
					_ = c.Close()
					<-room
				}()
			default:
				_ = c.Close()
			}
		}
	}()
	return &Opened{Port: port, stop: func() { _ = ln.Close() }}, nil
}

func listenErr(err error) error {
	if netx.InUse(err) {
		return ErrTaken
	}
	return err
}

// What a machine met at the other end.
const (
	Answered = "answered" // something came back: Right says whether it was the answer
	Refused  = "refused"  // the connection was turned away at once
	Silent   = "silent"   // no answer in time
	NoRoute  = "no_route" // this machine has no way to that kind of address, which says nothing about the other one
)

// Dial asks the question at an address and says what came back.
func Dial(ctx context.Context, proto string, to netip.AddrPort, question []byte) (met string, answer []byte, err error) {
	if err := mayDial(to.Addr()); err != nil {
		return "", nil, err
	}
	if proto != "tcp" && proto != "udp" || len(question) != questionBytes {
		return "", nil, errors.New("no such question")
	}
	c, err := (&net.Dialer{}).DialContext(ctx, proto, to.String())
	if err != nil {
		return meaning(err), nil, nil
	}
	defer func() { _ = c.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Now()) })
	defer stop()
	buf := make([]byte, maxAnswer)
	if proto == "tcp" {
		if _, err := c.Write(question); err != nil {
			return Answered, nil, nil // somebody took the connection and hung up
		}
		n, _ := io.ReadFull(c, buf) // until it is closed, or the time is over
		return Answered, buf[:n], nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second) // a caller that set no time of its own
	defer cancel()
	end, _ := ctx.Deadline()
	every := max(time.Until(end)/udpSends, 100*time.Millisecond)
	for ctx.Err() == nil {
		if _, err := c.Write(question); err != nil {
			return meaning(err), nil, nil
		}
		_ = c.SetReadDeadline(time.Now().Add(every))
		n, err := c.Read(buf)
		if err == nil {
			return Answered, buf[:n], nil
		}
		if meaning(err) == Refused {
			return Refused, nil, nil
		}
	}
	return Silent, nil, nil
}

// mayDial keeps the question on the way to other machines: never to a service
// that listens on this one alone, and never to many at once.
func mayDial(ip netip.Addr) error {
	if ip = ip.Unmap(); !ip.IsGlobalUnicast() {
		return fmt.Errorf("%s is no address of another machine", ip)
	}
	return nil
}

func meaning(err error) string {
	switch {
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EADDRNOTAVAIL), errors.Is(err, syscall.EAFNOSUPPORT):
		return NoRoute
	case errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ECONNRESET), // firewalld answers "host prohibited"
		strings.Contains(err.Error(), "actively refused"), strings.Contains(err.Error(), "forcibly closed"): // Windows
		return Refused
	}
	return Silent
}

// Right reports whether what came back is the answer, and which address the question came from.
func Right(got, answer []byte) (from netip.Addr, ok bool) {
	if len(answer) != answerBytes || len(got) < answerBytes || subtle.ConstantTimeCompare(got[:answerBytes], answer) != 1 {
		return netip.Addr{}, false
	}
	from, _ = netip.ParseAddr(string(got[answerBytes:]))
	return from.Unmap(), true
}
