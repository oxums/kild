package link

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Two carriers on lines of every kind, in a world with a clock of its own
// (testing/synctest): what a line does to them is exact, on any machine, and an
// hour takes a moment.

// line is one end of a connection with a rate, a delay and endless buffers:
// nothing on it is lost, only late, as TCP and the proxies in between make it.
type line struct {
	net.Conn
	rate, delay atomic.Int64 // bytes a second; ns one way
	stall       atomic.Int64 // ns it stands still, once
	swallow     atomic.Bool

	mu     sync.Mutex
	free   time.Time // when what was written before is out
	queued chan sent
	most   time.Duration // the longest something waited to be sent
	last   time.Time     // when something was written
	quiet  time.Duration // the longest nothing was
}

type sent struct {
	b  []byte
	at time.Time
}

func newLine(ctx context.Context, wg *sync.WaitGroup, rate int64, delay time.Duration) (*line, *line) {
	a, b := net.Pipe()
	ends := [2]*line{}
	for i, c := range []net.Conn{a, b} {
		l := &line{Conn: c, queued: make(chan sent, 1<<16)}
		l.rate.Store(rate)
		l.delay.Store(int64(delay))
		wg.Go(func() {
			for {
				select {
				case s := <-l.queued:
					time.Sleep(time.Until(s.at))
					if _, err := l.Conn.Write(s.b); err != nil {
						return
					}
				case <-ctx.Done():
					return
				}
			}
		})
		ends[i] = l
	}
	return ends[0], ends[1]
}

func (l *line) SetWriteDeadline(time.Time) error { return nil } // it never blocks

func (l *line) Write(b []byte) (int, error) {
	if l.swallow.Load() {
		return len(b), nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if !l.last.IsZero() {
		l.quiet = max(l.quiet, now.Sub(l.last))
	}
	l.last = now
	if l.free.Before(now) {
		l.free = now
	}
	l.free = l.free.Add(time.Duration(l.stall.Swap(0)))
	if rate := l.rate.Load(); rate > 0 {
		l.free = l.free.Add(time.Duration(int64(len(b)) * int64(time.Second) / rate))
	}
	l.most = max(l.most, l.free.Sub(now))
	l.queued <- sent{bytes.Clone(b), l.free.Add(time.Duration(l.delay.Load()))}
	return len(b), nil
}

// waited is the longest something waited since it was last asked.
func (l *line) waited() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	d := l.most
	l.most = 0
	return d
}

// wireguard is a machine's kernel and the socket of its carrier in one.
type wireguard struct {
	port uint16
	in   chan []byte // to the carrier, as many as a kernel keeps for a socket
	out  chan []byte // from it
	gone chan struct{}
}

func newWireguard(port uint16) *wireguard {
	return &wireguard{port: port, in: make(chan []byte, 256), out: make(chan []byte, 1<<16), gone: make(chan struct{})}
}

func (w *wireguard) at() netip.AddrPort {
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), w.port)
}
func (w *wireguard) LocalAddr() net.Addr { return net.UDPAddrFromAddrPort(w.at()) }
func (w *wireguard) Close() error        { close(w.gone); return nil }
func (w *wireguard) ReadFromUDPAddrPort(b []byte) (int, netip.AddrPort, error) {
	select {
	case p := <-w.in:
		return copy(b, p), w.at(), nil
	case <-w.gone:
		return 0, netip.AddrPort{}, net.ErrClosed
	}
}
func (w *wireguard) WriteToUDPAddrPort(b []byte, _ netip.AddrPort) (int, error) {
	w.out <- bytes.Clone(b)
	return len(b), nil
}

func (w *wireguard) send(p []byte) {
	select {
	case w.in <- p:
	default: // its buffer is full
	}
}

// world is a server and a node on one line, inside a bubble of synctest.
type world struct {
	t            *testing.T
	server, node *wireguard
	sc, nc       *Carrier
	a, b         *line // the server's end and the node's
	ended        chan error
}

// onLine runs do with both carriers connected and quiet.
func onLine(t *testing.T, rate int64, delay, silence time.Duration, do func(*world)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		w := &world{t: t, server: newWireguard(1), node: newWireguard(2), ended: make(chan error, 2)}
		w.sc, w.nc = newCarrier(options(false), w.server), newCarrier(options(true), w.node)
		w.sc.SetPort(1)
		w.sc.SetFarPort(2)
		var wg sync.WaitGroup
		w.a, w.b = newLine(ctx, &wg, rate, delay)
		wg.Go(func() { w.ended <- w.sc.Run(ctx, w.a, silence) })
		wg.Go(func() { w.ended <- w.nc.Run(ctx, w.b, silence) })
		time.Sleep(4*delay + 10*time.Millisecond)
		do(w)
		cancel()
		wg.Wait()
		w.sc.Close()
		w.nc.Close()
	})
}

// flood sends packets of that size to the node for d, at rate, and gives back how
// many bytes arrived in that time and how long the slowest of them took.
func (w *world) flood(size, rate int, d time.Duration) (arrived int, slowest time.Duration) {
	stop := time.Now().Add(d)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case p := <-w.node.out:
				if !time.Now().After(stop) {
					arrived += len(p)
				}
				slowest = max(slowest, time.Since(time.Unix(0, int64(binary.BigEndian.Uint64(p))))) //nolint:gosec // a time
			case <-time.After(5 * time.Second):
				return
			}
		}
	}()
	for time.Now().Before(stop) {
		p := make([]byte, size)
		binary.BigEndian.PutUint64(p, uint64(time.Now().UnixNano())) //nolint:gosec // after 1970
		w.server.send(p)
		time.Sleep(time.Duration(size) * time.Second / time.Duration(rate))
	}
	<-done
	return arrived, slowest
}

// Lines far slower than what is sent: the rest is dropped at the door. Neither
// the delay nor the memory grows with it, and the line is still well used.
func TestSlowLineKeepsMemorySmall(t *testing.T) {
	for _, x := range []struct {
		name       string
		rate       int64
		delay      time.Duration
		used, late float64 // of the line; the slowest packet, in ms
	}{
		{"home upload, 16 Mbit/s", 2 << 20, 10 * time.Millisecond, 0.8, 200},
		{"mobile, 4 Mbit/s", 512 << 10, 40 * time.Millisecond, 0.8, 260},
		{"very slow, 1 Mbit/s", 128 << 10, 30 * time.Millisecond, 0.7, 330},
		{"other end of the world, 80 Mbit/s", 10 << 20, 150 * time.Millisecond, 0.6, 450},
	} {
		t.Run(x.name, func(t *testing.T) {
			onLine(t, x.rate, x.delay, 60*time.Second, func(w *world) {
				offered := int(min(16*x.rate, 20<<20))
				w.flood(1400, offered, 5*time.Second) // finds out how much the line takes
				w.a.waited()
				const d = 10 * time.Second
				arrived, slowest := w.flood(1400, offered, d)
				used := float64(arrived) / (float64(x.rate) * d.Seconds())
				late := float64(slowest.Milliseconds())
				t.Logf("%.0f %% of the line used, the slowest packet took %.0f ms, at most %s waited", 100*used, late, w.a.waited())
				if used < x.used {
					t.Errorf("only %.0f %% of the line is used", 100*used)
				}
				if late > x.late {
					t.Errorf("a packet was %.0f ms on its way", late)
				}
				w.sc.mu.Lock()
				f := w.sc.flow
				w.sc.mu.Unlock()
				f.mu.Lock()
				defer f.mu.Unlock()
				if held := cap(f.waiting) + f.window; held > 6<<20 {
					t.Errorf("it holds up to %d KiB", held>>10)
				}
			})
		})
	}
}

// A line with room: more is under way until it is used, although the way is long.
func TestLongLineIsFilled(t *testing.T) {
	onLine(t, 40<<20, 20*time.Millisecond, 60*time.Second, func(w *world) {
		w.flood(1400, 20<<20, time.Second)
		arrived, slowest := w.flood(1400, 20<<20, time.Second)
		t.Logf("%d MiB/s of 20, the slowest packet took %s", arrived>>20, slowest)
		if arrived < 18<<20 { // with what it starts with, 64 KiB, 1.6 MiB would arrive
			t.Errorf("%d MiB in a second", arrived>>20)
		}
	})
}

// TCP stands still for a moment when it lost something, or the line gets slower
// for a while. After it all is as before.
func TestStallPasses(t *testing.T) {
	onLine(t, 8<<20, 5*time.Millisecond, 60*time.Second, func(w *world) {
		w.flood(1400, 7<<20, 2*time.Second)
		w.a.stall.Store(int64(400 * time.Millisecond))
		w.flood(1400, 7<<20, 3*time.Second)
		after := func(what string) {
			if arrived, slowest := w.flood(1400, 7<<20, 2*time.Second); arrived < 12<<20 || slowest > 150*time.Millisecond {
				t.Errorf("after %s: %d MiB of 14, the slowest took %s", what, arrived>>20, slowest)
			}
		}
		after("it stood still")
		w.a.rate.Store(256 << 10)
		w.a.delay.Store(int64(80 * time.Millisecond))
		if _, slowest := w.flood(1400, 7<<20, 10*time.Second); slowest > 5*time.Second {
			t.Errorf("a packet took %s on the line that got slower", slowest)
		}
		w.a.waited()
		if _, slowest := w.flood(1400, 7<<20, 10*time.Second); slowest > 400*time.Millisecond {
			t.Errorf("a packet took %s on a slow line", slowest)
		}
		w.a.rate.Store(8 << 20)
		w.a.delay.Store(int64(5 * time.Millisecond))
		w.flood(1400, 7<<20, 3*time.Second)
		after("it was slow")
	})
}

// A connection that swallows everything looks open. It is given up, so that
// another one is made.
func TestSwallowingConnectionIsGivenUp(t *testing.T) {
	onLine(t, 0, time.Millisecond, 9*time.Second, func(w *world) {
		w.a.swallow.Store(true)
		w.b.swallow.Store(true)
		w.server.send([]byte("lost"))
		began := time.Now()
		for range 2 {
			if err := <-w.ended; err == nil {
				t.Error("given up without a reason")
			}
		}
		if took := time.Since(began); took > 9*time.Second {
			t.Errorf("noticed after %s", took)
		}
	})
}

// Without a packet both sides still say something, more often than the silence
// that ends a connection, and than any proxy waits (quietest).
func TestIdleConnectionStays(t *testing.T) {
	onLine(t, 0, time.Millisecond, 10*time.Minute, func(w *world) {
		select {
		case err := <-w.ended:
			t.Fatalf("an idle connection ended: %v", err)
		case <-time.After(24 * time.Hour):
		}
		w.a.mu.Lock()
		quiet := max(w.a.quiet, time.Since(w.a.last))
		w.a.mu.Unlock()
		if quiet == 0 || quiet > 30*time.Second {
			t.Errorf("nothing for %s, and nginx cuts after 60 s", quiet)
		}
		w.server.send([]byte("still there"))
		if got := <-w.node.out; string(got) != "still there" {
			t.Errorf("%q", got)
		}
	})
}
