// Command knock is the app behind the public ports of scripts/two-nodes.sh --ports, and its visitors: a program of
// its own, as no tool that is everywhere keeps hundreds of UDP clients apart and says what became of a big datagram.
//
//	knock serve TCP UDP                     sends back what comes, on these two ports (":7000 :7001")
//	knock tcp HOST:PORT [SECONDS]           one visitor over TCP, who waits that long for an answer (5)
//	knock told HOST:PORT SECONDS            the same, of an app that gets a PROXY protocol header: it has to have this visitor's address
//	knock udp HOST:PORT VISITORS BYTES...   that many visitors at once over UDP, each with a datagram of every size
//
// It ends with 1 when a visitor does not get back what it sent, or gets what another one sent.
package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/netx"
)

const (
	tries  = 5           // UDP may lose a datagram: a game sends it again too
	answer = time.Second // to wait for it each time
)

func main() {
	err := errors.New("usage: knock serve TCP UDP | tcp HOST:PORT [SECONDS] | told HOST:PORT SECONDS | udp HOST:PORT VISITORS BYTES")
	switch a := os.Args[1:]; {
	case len(a) == 3 && a[0] == "serve":
		err = serve(a[1], a[2])
	case len(a) == 2 && a[0] == "tcp":
		err = tcp(a[1], "5", false)
	case len(a) == 3 && (a[0] == "tcp" || a[0] == "told"):
		err = tcp(a[1], a[2], a[0] == "told")
	case len(a) > 3 && a[0] == "udp":
		err = udp(a[1], a[2:])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "knock:", err)
		os.Exit(1)
	}
}

func serve(tcp, udp string) error {
	pc, err := net.ListenPacket("udp", udp)
	if err != nil {
		return err
	}
	go func() {
		buf := make([]byte, 64<<10)
		for {
			if n, from, err := pc.ReadFrom(buf); err == nil {
				_, _ = pc.WriteTo(buf[:n], from)
			}
		}
	}()
	ln, err := net.Listen("tcp", tcp)
	if err != nil {
		return err
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer func() { _ = c.Close() }()
			_, _ = io.Copy(c, c)
		}()
	}
}

func tcp(to, seconds string, header bool) error {
	wait, err := time.ParseDuration(seconds + "s")
	if err != nil {
		return err
	}
	c, err := net.DialTimeout("tcp", to, 3*time.Second)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(wait))
	said := fmt.Sprintf("knock %d\n", rand.Uint64()) //nolint:gosec // another one each time is enough
	if _, err := io.WriteString(c, said); err != nil {
		return err
	}
	r := bufio.NewReader(c)
	if header { // the app sends back what it got, and that comes first
		who, at, err := netx.ReadProxyHeader(r)
		if err != nil || who.String() != c.LocalAddr().String() || at.String() != to {
			return fmt.Errorf("the app was told %s came to %s (%v), and it was %s to %s", who, at, err, c.LocalAddr(), to)
		}
	}
	if got, err := r.ReadString('\n'); got != said {
		return fmt.Errorf("said %q and got %q (%v)", said, got, err)
	}
	fmt.Println("a TCP visitor got through")
	return nil
}

func udp(to string, args []string) error {
	n := make([]int, len(args))
	for i, a := range args {
		var err error
		if n[i], err = strconv.Atoi(a); err != nil || n[i] < 8 && i > 0 || n[i] < 1 {
			return fmt.Errorf("%q is no number of visitors, or of bytes from 8 up", a)
		}
	}
	visitors, sizes := n[0], n[1:]
	var mu sync.Mutex
	var wg sync.WaitGroup
	var again, lost int
	var slowest time.Duration
	var wrong error
	for who := range visitors {
		wg.Go(func() {
			a, l, slow, err := visit(to, who, sizes)
			mu.Lock()
			defer mu.Unlock()
			again, lost, slowest, wrong = again+a, lost+l, max(slowest, slow), errors.Join(wrong, err)
		})
	}
	wg.Wait()
	fmt.Printf("%d UDP visitors at once, %d datagrams of %s bytes: %d lost, %d sent again, the slowest answer after %d ms\n",
		visitors, visitors*len(sizes), strings.Join(args[1:], ", "), lost, again, slowest.Milliseconds())
	if wrong == nil && lost > 0 {
		wrong = fmt.Errorf("%d datagrams never came back", lost)
	}
	return wrong
}

// visit sends one datagram of every size from a socket of its own, and waits for each to come back whole.
func visit(to string, who int, sizes []int) (again, lost int, slowest time.Duration, err error) {
	c, err := net.Dial("udp", to)
	if err != nil {
		return 0, 0, 0, err
	}
	defer func() { _ = c.Close() }()
	buf := make([]byte, 64<<10)
	for i, size := range sizes {
		msg := make([]byte, size)
		for j := range msg {
			msg[j] = byte(j * (who + 1)) //nolint:gosec // any bytes
		}
		binary.BigEndian.PutUint32(msg, uint32(who))   //nolint:gosec // a small number
		binary.BigEndian.PutUint32(msg[4:], uint32(i)) //nolint:gosec // a small number
		back := false
		for try := range tries {
			if try > 0 {
				again++
			}
			began := time.Now()
			_, _ = c.Write(msg)
			_ = c.SetReadDeadline(began.Add(answer))
			for !back {
				n, err := c.Read(buf)
				if err != nil { // nothing in time, or nobody is there
					break
				}
				if n < 8 || binary.BigEndian.Uint32(buf) != uint32(who) { //nolint:gosec // a small number
					return again, lost, slowest, fmt.Errorf("visitor %d got what another one sent", who)
				}
				back = bytes.Equal(buf[:n], msg) // else a copy of an earlier one that came late, or one that was cut
			}
			if back {
				slowest = max(slowest, time.Since(began))
				break
			}
		}
		if !back {
			lost++
		}
	}
	return again, lost, slowest, nil
}
