package isolate

// WebSocket sessions (the Socket RPC). The runner is a WebSocket client of
// the function's runtime process: it replays the caller's handshake on the
// loopback port (so Deno.upgradeWebSocket and workerd's WebSocketPair work
// in unmodified code), then relays whole messages between the process and
// the core's stream until either side closes. Sessions take no concurrency
// slot (limits.concurrency bounds calls, not open sockets) and the call
// timeout covers only the handshake.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// sock is one open session.
type sock struct {
	conn  *websocket.Conn
	grace time.Duration
	done  chan struct{} // closed when the session ends
	mu    sync.Mutex
	local *functionv1.SocketClose // set when the runner itself closed it (a redeploy)
}

// Socket runs one session: open is the handshake; recv and send are the core's stream.
func (a *Adapter) Socket(ctx context.Context, open *functionv1.SocketOpen, recv func() (*functionv1.SocketRequest, error), send func(*functionv1.SocketResponse) error) error {
	inv := open.GetInvoke()
	f, cfg, err := a.ready(ctx, inv.GetFunctionId())
	if err != nil {
		return err
	}
	hr := inv.GetRequest()
	p := hr.GetPath()
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	u := "ws://" + addr(f.port) + p
	if hr.GetQuery() != "" {
		u += "?" + hr.GetQuery()
	}
	h, host := http.Header{}, ""
	for _, x := range hr.GetHeaders() {
		if strings.EqualFold(x.Name, "host") { // the name the function was called at, not the runtime's local address
			host = x.Value
		}
		if k := http.CanonicalHeaderKey(x.Name); !strings.HasPrefix(k, "Sec-Websocket-") && k != "Connection" && k != "Upgrade" && k != "Host" {
			h.Add(k, x.Value) // the dial writes its own handshake headers
		}
	}
	if inv.Traceparent != "" {
		h.Set("traceparent", inv.Traceparent)
	}
	from := f.logs.seq()
	timeout := timeoutOf(inv, f, cfg)
	hctx, cancel := context.WithTimeout(ctx, timeout)
	conn, res, err := websocket.Dial(hctx, u, &websocket.DialOptions{HTTPHeader: h, Host: host, Subprotocols: open.Protocols, CompressionMode: websocket.CompressionDisabled})
	cancel()
	if err != nil {
		out := &functionv1.InvokeResponse{Status: http.StatusBadGateway}
		switch {
		case res != nil && res.StatusCode != http.StatusSwitchingProtocols:
			// It answered HTTP instead of accepting: its own answer (the dial keeps the body's first KiB).
			out.Status = uint32(res.StatusCode) //nolint:gosec // HTTP status codes fit
			for k, vs := range res.Header {
				for _, v := range vs {
					out.Headers = append(out.Headers, &functionv1.Header{Name: strings.ToLower(k), Value: v})
				}
			}
			if res.Body != nil {
				out.Body, _ = io.ReadAll(res.Body)
			}
		case errors.Is(hctx.Err(), context.DeadlineExceeded):
			out.Status, out.Error = http.StatusGatewayTimeout, fmt.Sprintf("the function did not answer the WebSocket handshake within %s: make its fetch handler return Deno.upgradeWebSocket(req).response (Deno) or new Response(null, { status: 101, webSocket: client }) (workerd) sooner, or raise its timeout (limits.timeoutMs)", timeout)
		default:
			out.Error = fmt.Sprintf("the WebSocket handshake with the runtime process failed: %v. Its last output: %s", err, f.logs.tail(5))
		}
		time.Sleep(5 * time.Millisecond) // let lines printed just before the answer reach the pipe readers
		out.Logs = f.logs.since(from, 200)
		return send(&functionv1.SocketResponse{Msg: &functionv1.SocketResponse_Refused{Refused: out}})
	}
	limit := int64(open.MaxMessageBytes) //nolint:gosec // config range
	if limit <= 0 {
		limit = int64(cfg.MaxResponseBytes)
	}
	conn.SetReadLimit(limit)
	acc := &functionv1.SocketAccepted{Protocol: conn.Subprotocol()}
	for k, vs := range res.Header {
		for _, v := range vs {
			acc.Headers = append(acc.Headers, &functionv1.Header{Name: strings.ToLower(k), Value: v})
		}
	}
	// tracked before the core hears "accepted", so a drain right after it still sees this session
	s := &sock{conn: conn, grace: time.Duration(open.DrainGraceMs) * time.Millisecond, done: make(chan struct{})}
	f.addSock(s)
	defer f.dropSock(s)
	if err := send(&functionv1.SocketResponse{Msg: &functionv1.SocketResponse_Accepted{Accepted: acc}}); err != nil {
		_ = conn.CloseNow()
		return err
	}

	read := make(chan struct{})
	go func() { // the function → the core
		defer close(read)
		for {
			typ, data, err := conn.Read(context.Background())
			if err != nil {
				_ = send(&functionv1.SocketResponse{Msg: &functionv1.SocketResponse_Close{Close: s.closeOf(err, limit, f)}})
				return
			}
			if send(&functionv1.SocketResponse{Msg: &functionv1.SocketResponse_Frame{Frame: &functionv1.SocketFrame{Binary: typ == websocket.MessageBinary, Data: data}}}) != nil {
				_ = conn.CloseNow()
				return
			}
		}
	}()
	for { // the core → the function
		m, err := recv()
		if err != nil { // the core went away without a close: drop the connection (the function sees 1006)
			_ = conn.CloseNow()
			break
		}
		if fr := m.GetFrame(); fr != nil {
			typ := websocket.MessageText
			if fr.Binary {
				typ = websocket.MessageBinary
			}
			_ = conn.Write(ctx, typ, fr.Data) // a failed write ends the read loop too
		} else if c := m.GetClose(); c != nil {
			closeConn(conn, c)
			break
		}
	}
	<-read
	return nil
}

// closeOf is the close to report when reading from the function failed.
func (s *sock) closeOf(err error, limit int64, f *fn) *functionv1.SocketClose {
	s.mu.Lock()
	local := s.local
	s.mu.Unlock()
	var ce websocket.CloseError
	switch {
	case local != nil:
		return local
	case errors.As(err, &ce):
		return &functionv1.SocketClose{Code: uint32(ce.Code), Reason: ce.Reason} //nolint:gosec // close codes fit
	case errors.Is(err, websocket.ErrMessageTooBig):
		return &functionv1.SocketClose{Code: uint32(websocket.StatusMessageTooBig),
			Reason: fmt.Sprintf("the function sent a message over %d bytes (functions.websocket.max_message_bytes)", limit)}
	}
	return &functionv1.SocketClose{Code: uint32(websocket.StatusAbnormalClosure), //nolint:gosec // constant
		Reason: fmt.Sprintf("the function's runtime process dropped the connection (%v). Its last output: %s", err, f.logs.tail(3))}
}

// closeConn sends c to the function: 1005 as a close frame without a code,
// codes that cannot be sent (1006: the client dropped) as a dropped connection.
func closeConn(conn *websocket.Conn, c *functionv1.SocketClose) {
	code := websocket.StatusCode(c.Code) //nolint:gosec // close codes fit
	if !Sendable(code) {
		_ = conn.CloseNow()
		return
	}
	_ = conn.Close(code, c.Reason)
}

// Sendable reports a close code a close frame may carry (RFC 6455 §7.4), or 1005 (a frame with none).
func Sendable(code websocket.StatusCode) bool {
	return code >= 1000 && code <= 1003 || code >= 1007 && code <= 1014 || code >= 3000 && code <= 4999 || code == websocket.StatusNoStatusRcvd
}

func (f *fn) addSock(s *sock) {
	f.smu.Lock()
	defer f.smu.Unlock()
	if f.socks == nil {
		f.socks = map[*sock]struct{}{}
	}
	f.socks[s] = struct{}{}
}

func (f *fn) dropSock(s *sock) {
	f.smu.Lock()
	delete(f.socks, s)
	f.smu.Unlock()
	close(s.done)
}

func (f *fn) sockets() int {
	f.smu.Lock()
	defer f.smu.Unlock()
	return len(f.socks)
}

// drain lets each open session run for its grace, then closes it with 1012
// (service restart) so its client reconnects to the new version; it returns
// once every session has ended.
func (f *fn) drain() {
	f.smu.Lock()
	list := make([]*sock, 0, len(f.socks))
	for s := range f.socks {
		list = append(list, s)
	}
	f.smu.Unlock()
	var wg sync.WaitGroup
	for _, s := range list {
		wg.Go(func() {
			select {
			case <-s.done:
				return
			case <-time.After(s.grace):
			}
			c := &functionv1.SocketClose{Code: uint32(websocket.StatusServiceRestart), Reason: "a new version of the function was deployed: reconnect"} //nolint:gosec // constant
			s.mu.Lock()
			s.local = c
			s.mu.Unlock()
			_ = s.conn.Close(websocket.StatusServiceRestart, c.Reason)
			select {
			case <-s.done:
			case <-time.After(15 * time.Second): // the process stops anyway
			}
		})
	}
	wg.Wait()
}
