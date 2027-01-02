package tcphttp

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/oxums/kild/core/deploy"
)

// The kild-udp.v1 protocol (docs/31-tcp-over-http-plan.md): one WebSocket
// carries the datagrams of one program's socket, one whole datagram a message,
// as RFC 9298 does with a stream per client and RFC 9297 with a length per
// datagram. A WebSocket delivers everything in order, and UDP's programs want
// the newest now, not everything late. So each sender keeps datagrams in a
// queue that drops the oldest, and hands over only what the line carries in
// time: a pong proves that all before its ping arrived, which also measures
// what waits in the buffers of proxies and systems on the way.
const (
	SubprotocolUDP = "kild-udp.v1"

	// maxDatagram is the longest UDP payload there is (RFC 9298 §5).
	maxDatagram = 65527

	// datagramCost is what one in the queue takes beside its bytes, so that a
	// flood of empty ones is bounded too.
	datagramCost = 64

	// leastWindow and firstWindow are how many bytes may be on their way
	// unproven at least, and before the line was measured.
	leastWindow = 16 << 10
	firstWindow = 256 << 10

	// longerAfter: when every round trip took too long for this time, however
	// little was on its way, the line itself has become longer. Not sooner:
	// what the other side sends holds up pongs too, and two full directions
	// would take each other for a longer line until seconds wait in both.
	longerAfter = 3 * time.Second

	// refusedFor: a datagram sent this long after the last refusal that
	// brought no new one reached somebody, even if nobody answers it.
	refusedFor = 10 * time.Second

	// refusedOld: nobody sent anything since, so nobody knows any more.
	refusedOld = time.Minute
)

// queue holds datagrams on their way out, oldest first.
type queue struct {
	mu      sync.Mutex
	list    []datagram
	size    int
	room    int           // bytes
	late    time.Duration // how long one may wait
	dropped *atomic.Int64
	more    chan struct{} // of one
}

type datagram struct {
	m  []byte // the message
	at time.Time
}

func newQueue(room int, late time.Duration, dropped *atomic.Int64) *queue {
	return &queue{room: room, late: late, dropped: dropped, more: make(chan struct{}, 1)}
}

func (q *queue) put(m []byte, now time.Time) {
	q.mu.Lock()
	q.list = append(q.list, datagram{m, now})
	q.size += len(m) + datagramCost
	for q.size > q.room && len(q.list) > 1 {
		q.pop()
		q.dropped.Add(1)
	}
	q.mu.Unlock()
	select {
	case q.more <- struct{}{}:
	default:
	}
}

// take is the oldest that is still fresh, nil when there is none.
func (q *queue) take(now time.Time) []byte {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.list) > 0 {
		d := q.pop()
		if now.Sub(d.at) <= q.late {
			return d.m
		}
		q.dropped.Add(1)
	}
	return nil
}

func (q *queue) pop() datagram {
	d := q.list[0]
	q.list[0] = datagram{}
	q.list = q.list[1:]
	q.size -= len(d.m) + datagramCost
	return d
}

// pace says whether the line can take more now. At most one ping is unanswered.
type pace struct {
	mu      sync.Mutex
	late    time.Duration
	sent    int64 // bytes so far
	proven  int64 // of them, known to have arrived
	mark    int64 // sent when the last ping went out
	asked   time.Time
	waiting bool
	low     time.Duration // the shortest round trip; 0: no pong yet, so nothing is held back
	window  int64
	since   time.Time     // the first of the round trips that took too long in a row; zero: the last did not
	least   time.Duration // the shortest of them
	full    bool          // the window held something back
	back    chan struct{} // of one: a pong came
}

func newPace(late time.Duration) *pace {
	return &pace{late: late, window: firstWindow, back: make(chan struct{}, 1)}
}

func (p *pace) ready(now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	way := p.sent - p.proven
	switch {
	case p.low == 0 || way == 0:
		return true
	case p.waiting && now.Sub(p.asked) > p.low+p.late:
		return false
	case way >= p.window:
		p.full = true
		return false
	}
	return true
}

func (p *pace) wrote(n int) {
	p.mu.Lock()
	p.sent += int64(n)
	p.mu.Unlock()
}

// ask takes the turn for a ping, when none is unanswered and the last one was
// at least every ago.
func (p *pace) ask(now time.Time, every time.Duration) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.waiting || now.Sub(p.asked) < every {
		return false
	}
	p.waiting, p.asked, p.mark = true, now, p.sent
	return true
}

func (p *pace) pong(now time.Time) {
	p.mu.Lock()
	took := max(now.Sub(p.asked), time.Microsecond)
	if p.low == 0 || took < p.low {
		p.low = took
	}
	switch {
	case took <= p.low+p.late/2:
		p.since = time.Time{}
	case p.since.IsZero():
		p.since, p.least = now, took
	default:
		p.least = min(p.least, took)
		if now.Sub(p.since) >= longerAfter {
			p.low, p.since = p.least, time.Time{}
		}
	}
	switch may := p.low + p.late/2; {
	case took > may: // what was on its way took too long: only as much as arrives in time
		p.window = max(leastWindow, int64(float64(p.mark-p.proven)*float64(may)/float64(took)))
	case p.full:
		p.window = min(2*p.window, 1<<30)
	}
	p.full, p.waiting, p.proven = false, false, p.mark
	p.mu.Unlock()
	select {
	case p.back <- struct{}{}:
	default:
	}
}

// silent is how long a ping has been unanswered.
func (p *pace) silent(now time.Time) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.waiting {
		return 0
	}
	return now.Sub(p.asked)
}

// flow carries one WebSocket's datagrams to and from one socket that is
// connected to the service's port and hears from nobody else.
type flow struct {
	ws   *websocket.Conn
	up   net.Conn
	c    *counters
	t    *target
	idle time.Duration // 0: never
	ping time.Duration
	q    *queue
	p    *pace
}

func (f *flow) run(ctx context.Context) *stop {
	if b, ok := f.up.(interface{ SetReadBuffer(bytes int) error }); ok {
		_ = b.SetReadBuffer(f.q.room) // a burst waits here while the line is busy; the system may allow less
	}
	if b, ok := f.up.(interface{ SetWriteBuffer(bytes int) error }); ok {
		_ = b.SetWriteBuffer(2 * maxDatagram) // macOS sends no datagram longer than it, 9216 bytes at first
	}
	return relay(ctx, f.ws, f.up, f.c, 1+maxDatagram, f.fromService, f.fromClient, f.watch)
}

func (f *flow) fromService(ctx context.Context) error {
	go f.listen(ctx)
	f.ask(ctx, 0)
	for {
		now := time.Now()
		if !f.p.ready(now) {
			f.ask(ctx, 0)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-f.p.back:
			}
			continue
		}
		m := f.q.take(now)
		if m == nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-f.q.more:
			}
			continue
		}
		if err := f.ws.Write(ctx, websocket.MessageBinary, m); err != nil {
			return err
		}
		f.p.wrote(len(m))
		f.ask(ctx, f.q.late/8)
		f.c.out.Add(int64(len(m) - 1))
		f.c.last.Store(time.Now().UnixNano())
	}
}

// listen fills the queue with what the service sends. That nobody listens on
// its port (an app that restarts) ends nothing: it may be back in a moment.
func (f *flow) listen(ctx context.Context) {
	buf := make([]byte, maxDatagram+1)
	for {
		n, err := f.up.Read(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			f.failed(err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
			continue
		}
		f.t.refused.Store(0)
		m := make([]byte, 1+n)
		m[0] = msgData
		copy(m[1:], buf[:n])
		f.q.put(m, time.Now())
	}
}

func (f *flow) failed(err error) {
	if deploy.ConnRefused(err) {
		f.t.refused.Store(time.Now().UnixNano())
	}
}

func (f *flow) fromClient(ctx context.Context, _ func()) error {
	for {
		typ, m, err := f.ws.Read(ctx)
		if err != nil {
			return err
		}
		t, p, err := decode(m)
		if typ != websocket.MessageBinary || err != nil || t != msgData {
			return &stop{websocket.StatusProtocolError, "not a kild-udp.v1 message; update kild-tcp"}
		}
		if at := f.t.refused.Load(); at != 0 && time.Since(time.Unix(0, at)) > refusedFor {
			f.t.refused.CompareAndSwap(at, 0)
		}
		if _, err = f.up.Write(p); err != nil && !errors.Is(err, net.ErrClosed) {
			f.failed(err)
			_, err = f.up.Write(p) // the error was an earlier datagram's, and this one did not go out
		}
		if errors.Is(err, net.ErrClosed) {
			return err
		}
		if err != nil { // longer than IPv4 takes, or still no way there
			f.c.dropped.Add(1)
			continue
		}
		f.c.in.Add(int64(len(p)))
		f.c.last.Store(time.Now().UnixNano())
	}
}

func (f *flow) ask(ctx context.Context, every time.Duration) {
	if !f.p.ask(time.Now(), every) {
		return
	}
	go func() {
		err := f.ws.Ping(ctx) // returns on the pong, or when the connection closes
		for errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			err = f.ws.Ping(ctx) // a long write kept it out, and without a pong nothing more would go
		}
		if err == nil {
			f.p.pong(time.Now())
		}
	}()
}

// watch ends a flow that is idle, or whose client is gone: unlike one that
// carries TCP, it always reads, so a missing pong means a dead line.
func (f *flow) watch(ctx context.Context, cancel context.CancelCauseFunc) {
	t := time.NewTicker(f.ping)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := time.Now()
		if quiet := now.Sub(time.Unix(0, f.c.last.Load())); f.idle > 0 && quiet >= f.idle {
			cancel(&stop{CloseIdle, "No datagram for " + f.idle.String() + " (tcp_http.udp_idle_timeout). The next one connects again."})
			return
		}
		if f.p.silent(now) >= f.ping/2 {
			cancel(&stop{CloseDone, ""})
			return
		}
		f.ask(context.WithoutCancel(ctx), 0)
	}
}
