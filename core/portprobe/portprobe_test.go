package portprobe

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/netx"
)

func ask(proto string, port int) (Ask, []byte) {
	q, a := New()
	return Ask{Proto: proto, Port: port, Low: 1024, High: 65535, Question: q, Answer: a, Peek: 200 * time.Millisecond, Wait: time.Second}, a
}

// other is an address of this machine that is not its loopback: what Dial may
// go to, as another machine would.
func other(t *testing.T) netip.Addr {
	t.Helper()
	as, _ := net.InterfaceAddrs()
	for _, a := range as {
		if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Is4() && !p.Addr().IsLoopback() && !p.Addr().IsLinkLocalUnicast() {
			return p.Addr()
		}
	}
	t.Skip("this machine has no address but its loopback")
	return netip.Addr{}
}

func dial(t *testing.T, proto string, port int, question []byte) (string, []byte) {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	met, answer, err := Dial(ctx, proto, netip.AddrPortFrom(other(t), uint16(port)), question)
	if err != nil {
		t.Fatal(err)
	}
	return met, answer
}

// TestQuestion: only the machine that was given the answer has it, and it says
// where the question came from. A port nobody opened gives no answer.
func TestQuestion(t *testing.T) {
	for _, proto := range []string{"tcp", "udp"} {
		t.Run(proto, func(t *testing.T) {
			a, want := ask(proto, 0)
			o, err := Open(a)
			if err != nil {
				t.Fatal(err)
			}
			defer o.Close()
			if o.Held || o.Port == 0 {
				t.Fatalf("a free port was opened for the question: %+v", o)
			}
			met, got := dial(t, proto, o.Port, a.Question)
			if from, ok := Right(got, want); met != Answered || !ok || from != other(t) {
				t.Errorf("the right question: %s, %q from %s", met, got, from)
			}
			if len(got) >= len(a.Question) {
				t.Errorf("an answer of %d bytes to a question of %d: the port would multiply traffic", len(got), len(a.Question))
			}
			wrong, _ := New()
			if _, got := dial(t, proto, o.Port, wrong); len(got) != 0 {
				t.Errorf("a stranger's question was answered: %q", got)
			}
			o.Close()
			o.Close() // twice is fine
			if met, _ := dial(t, proto, o.Port, a.Question); met == Answered {
				t.Error("the port answers after it was closed")
			}
		})
	}
}

// TestProbeWrongAnswer: a port that takes connections for somebody else (a
// router's own page, a carrier's machine) is not this server's (edge 3).
func TestProbeWrongAnswer(t *testing.T) {
	ln, err := net.Listen("tcp", net.JoinHostPort(other(t).String(), "0"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = io.ReadFull(c, make([]byte, questionBytes))
			_, _ = c.Write(bytes.Repeat([]byte("Welcome to your router. "), 4))
			_ = c.Close()
		}
	}()
	q, a := New()
	met, got := dial(t, "tcp", ln.Addr().(*net.TCPAddr).Port, q)
	if _, ok := Right(got, a); met != Answered || ok {
		t.Errorf("a stranger's page counted as an answer: %s %q", met, got)
	}
	if _, ok := Right(nil, nil); ok {
		t.Error("no answer to no question counted as right")
	}
}

// TestTaken: a port of another program is not opened, and one that the router
// has open answers through the router, while clients of the service go through (edge 2).
func TestTaken(t *testing.T) {
	ln, err := netx.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	_, p, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(p)
	a, _ := ask("tcp", port)
	if _, err := Open(a); !errors.Is(err, ErrTaken) {
		t.Fatalf("another program has the port: %v", err)
	}

	release, err := Hold("tcp", port, func() error { return nil }) // ln is the router's
	if err != nil {
		t.Fatal(err)
	}
	if At("tcp", port) != nil {
		t.Error("a door waits before anybody asks")
	}
	o, err := Open(a)
	if err != nil || !o.Held {
		t.Fatalf("the router's port: %+v %v", o, err)
	}
	d := At("tcp", port)
	if d == nil {
		t.Fatal("no door at the router's port")
	}
	for _, c := range []struct {
		says     []byte
		answered bool
	}{{a.Question, true}, {[]byte("GET / HTTP/1.1\r\n\r\n"), false}, {nil, false}, {a.Question[:40], false}} {
		client, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = client.Write(c.says)
		server, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		answered, read := d.Meet(server)
		if answered != c.answered || !answered && !bytes.Equal(read, c.says) {
			t.Errorf("a client that says %.20q: answered %v, passed on %.20q", c.says, answered, read)
		}
		if took := time.Since(start); took > time.Second {
			t.Errorf("a client was held up for %s", took)
		}
		_ = client.Close()
		_ = server.Close()
	}
	o.Close()
	if At("tcp", port) != nil {
		t.Error("the door still waits after the question")
	}
	release()
	if _, err := Open(a); !errors.Is(err, ErrTaken) {
		t.Errorf("the router let go of the port, another program has it: %v", err)
	}
}

// TestHoldMakesRoom: a service's port opens at once while a question has it (edge 13).
func TestHoldMakesRoom(t *testing.T) {
	a, _ := ask("tcp", 0)
	o, err := Open(a)
	if err != nil {
		t.Fatal(err)
	}
	var ln net.Listener
	release, err := Hold("tcp", o.Port, func() (err error) {
		ln, err = net.Listen("tcp", ":"+strconv.Itoa(o.Port))
		return err
	})
	if err != nil {
		t.Fatalf("the router could not open the port a question had: %v", err)
	}
	defer release()
	defer func() { _ = ln.Close() }()
	o.Close() // the caller of the question ends later: it closes nothing of the router's
	if got, err := Open(Ask{Proto: "tcp", Port: o.Port, Question: a.Question, Answer: a.Answer}); err != nil || !got.Held {
		t.Errorf("the port is the router's now: %+v %v", got, err)
	} else {
		got.Close()
	}
}

// TestDialStaysOutside: a question never goes to a service that listens on one
// machine alone, nor to many machines at once.
func TestDialStaysOutside(t *testing.T) {
	q, _ := New()
	for _, to := range []string{"127.0.0.1:22", "[::1]:22", "0.0.0.0:22", "169.254.169.254:80", "[fe80::1]:22", "224.0.0.1:9", "255.255.255.255:9", "[::ffff:127.0.0.1]:22"} {
		if _, _, err := Dial(t.Context(), "tcp", netip.MustParseAddrPort(to), q); err == nil {
			t.Errorf("%s was dialed", to)
		}
	}
}
