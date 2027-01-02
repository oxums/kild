package tcphttp

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// The kild-tcp.v1 protocol, written down in docs/31-tcp-over-http-plan.md and
// pinned by the byte fixtures in tools/kild-tcp/testdata/protocol.json, which
// the Rust client tests too. One WebSocket carries one TCP connection. Every
// message is binary: a type byte, then the payload.
const (
	Subprotocol = "kild-tcp.v1"

	msgData byte = 0x00 // the payload is the stream's next bytes
	msgEnd  byte = 0x01 // no more bytes this way (TCP half-close); no payload

	// maxMessage is the largest message either side must accept. Senders stay
	// far under it (tcp_http.max_frame); it bounds what a peer can make us hold.
	maxMessage = 1<<20 + 1
)

// Close codes (4000 to 4999 are an application's own, RFC 6455 §7.4.2).
const (
	CloseDone       = websocket.StatusNormalClosure  // both directions ended
	CloseRestarting = websocket.StatusServiceRestart // Kild is stopping: connect again
	CloseAccess     = websocket.StatusCode(4001)     // the access policy no longer lets this client in
	CloseTarget     = websocket.StatusCode(4002)     // the service does not answer
	CloseDisabled   = websocket.StatusCode(4003)     // the address was switched off or revoked
	CloseIdle       = websocket.StatusCode(4004)     // nothing moved for tcp_http.idle_timeout
)

var errMessage = errors.New("not a kild-tcp.v1 message")

// decode splits a message into its type and payload.
func decode(m []byte) (byte, []byte, error) {
	switch {
	case len(m) > 0 && m[0] == msgData:
		return msgData, m[1:], nil
	case len(m) == 1 && m[0] == msgEnd:
		return msgEnd, nil, nil
	}
	return 0, nil, errMessage
}

// stop ends a splice with a close code and a reason (at most 123 bytes).
type stop struct {
	code   websocket.StatusCode
	reason string
}

func (s *stop) Error() string { return s.reason }

// closeReason cuts a reason to what a close frame holds, on a rune boundary.
func closeReason(s string) string {
	const limit = 123
	if len(s) <= limit {
		return s
	}
	n := limit
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

// counters are one connection's byte counts and the last time a byte moved.
type counters struct {
	in, out atomic.Int64 // client to service, service to client
	last    atomic.Int64 // unix nanoseconds
	dropped atomic.Int64 // UDP: datagrams not carried
}

type splice struct {
	ws       *websocket.Conn
	up       net.Conn
	c        *counters
	maxFrame int
	idle     time.Duration // 0: never
	ping     time.Duration
	empty    string // set for the wake-up proxy: what to say when it ends the connection without a byte, since the wake-up failed
}

// run copies both ways until both directions ended, one failed, nothing moved
// for the idle timeout, or ctx is cancelled with a *stop as its cause. It
// closes the WebSocket with the code that says which, and the service's side.
func (s *splice) run(ctx context.Context) *stop {
	return relay(ctx, s.ws, s.up, s.c, maxMessage, s.fromService, s.fromClient, s.watch)
}

// relay is run for what from, to and watch carry and look at.
func relay(ctx context.Context, ws *websocket.Conn, up net.Conn, c *counters, limit int64,
	from func(context.Context) error, to func(context.Context, func()) error, watch func(context.Context, context.CancelCauseFunc)) *stop {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	defer func() { _ = up.Close() }()
	c.last.Store(time.Now().UnixNano())
	ws.SetReadLimit(limit)

	// The two copies use wctx: a library call whose context ends drops the
	// connection without a close frame, so on a stop the frame goes first.
	wctx, drop := context.WithCancel(context.WithoutCancel(ctx))
	defer drop()

	ends := make(chan error, 3) // one per direction, and the client reader's last word
	var copies sync.WaitGroup
	copies.Go(func() { ends <- from(wctx) })
	copies.Go(func() { ends <- to(wctx, func() { ends <- nil }) })
	go watch(ctx, cancel)

	var out *stop
	for done := 0; done < 2 && out == nil; {
		select {
		case err := <-ends:
			done++
			if err != nil { // the client went away, or the service reset the connection: nothing left to carry
				out = &stop{CloseDone, ""}
				var st *stop
				if errors.As(err, &st) {
					out = st
				}
			}
		case <-ctx.Done():
			out = &stop{CloseRestarting, "Kild is restarting. Connect again."}
			var st *stop
			if errors.As(context.Cause(ctx), &st) {
				out = st
			}
		}
	}
	if out == nil {
		out = &stop{CloseDone, ""}
	}
	_ = up.Close()
	_ = ws.Close(out.code, closeReason(out.reason))
	drop()
	copies.Wait() // what they carried last is counted
	return out
}

func (s *splice) fromService(ctx context.Context) error {
	buf := make([]byte, 1+s.maxFrame)
	buf[0] = msgData
	for {
		n, err := s.up.Read(buf[1:])
		if n > 0 {
			if werr := s.ws.Write(ctx, websocket.MessageBinary, buf[:1+n]); werr != nil {
				return werr
			}
			s.c.out.Add(int64(n))
			s.c.last.Store(time.Now().UnixNano())
		}
		if err != nil && s.empty != "" && s.c.out.Load() == 0 {
			return &stop{CloseTarget, s.empty}
		}
		if errors.Is(err, io.EOF) {
			return s.ws.Write(ctx, websocket.MessageBinary, []byte{msgEnd})
		}
		if err != nil {
			return err
		}
	}
}

// fromClient calls end once when the client's direction ended, and reads on
// (pongs, the client's close) until the connection closes, which is an error.
func (s *splice) fromClient(ctx context.Context, end func()) error {
	for ended := false; ; {
		typ, m, err := s.ws.Read(ctx)
		if err != nil {
			return err
		}
		t, p, err := decode(m)
		if typ != websocket.MessageBinary || err != nil || ended {
			return &stop{websocket.StatusProtocolError, "not a kild-tcp.v1 message; update kild-tcp"}
		}
		if t == msgEnd {
			ended = true
			if c, ok := s.up.(interface{ CloseWrite() error }); ok {
				_ = c.CloseWrite()
			}
			end()
			continue
		}
		if len(p) == 0 {
			continue
		}
		if _, err := s.up.Write(p); err != nil {
			return err
		}
		s.c.in.Add(int64(len(p)))
		s.c.last.Store(time.Now().UnixNano())
	}
}

// watch pings, so proxies keep the connection open, and ends it when idle. A
// missing pong ends nothing: a client whose app reads slowly (a paused pager)
// stops reading the WebSocket, and TCP itself finds dead peers.
func (s *splice) watch(ctx context.Context, cancel context.CancelCauseFunc) {
	t := time.NewTicker(s.ping)
	defer t.Stop()
	var waiting atomic.Bool // at most one unanswered ping
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if quiet := time.Since(time.Unix(0, s.c.last.Load())); s.idle > 0 && quiet >= s.idle {
			cancel(&stop{CloseIdle, "No data for " + s.idle.String() + " (tcp_http.idle_timeout). Connect again."})
			return
		}
		if waiting.CompareAndSwap(false, true) {
			go func() {
				defer waiting.Store(false)
				_ = s.ws.Ping(context.WithoutCancel(ctx)) // returns on the pong, or when the connection closes
			}()
		}
	}
}
