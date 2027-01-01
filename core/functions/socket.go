package functions

// WebSockets (D-see docs/01-decisions.md, "function WebSockets"): a function
// accepts them the way its runtime does (Deno.upgradeWebSocket, workerd's
// WebSocketPair). ServeTrigger hands an upgrade to ServeSocket, so the
// function's domains (the gateway), /fn/ and the invoke path all take them,
// behind the same host and auth checks as HTTP. OpenSocket replays the
// handshake on the function's runner (the Socket RPC, a bidirectional
// stream); only once the function accepted does Kild accept the client, with
// the subprotocol the function picked, and anything else it answers goes back
// as the plain HTTP response it is. Relay then carries whole messages both
// ways under functions.websocket.* and records the session as one invocation
// (status 101) when it closes.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

var (
	SetSocketIdle = config.NewDuration("functions.websocket.idle_timeout", 10*time.Minute, config.UnitOf("ms"), config.Range(0, 24*3_600_000), scoped, config.GroupOf("Functions"),
		config.Desc("WebSocket idle timeout", "A function's WebSocket session with no message either way for this long is closed with 1001 (going away). Pings don't count: send a heartbeat message to keep a quiet session open. 0: never."))
	SetSocketMax = config.NewDuration("functions.websocket.max_duration", 2*time.Hour, config.UnitOf("ms"), config.Range(0, 7*24*3_600_000), scoped, config.GroupOf("Functions"),
		config.Desc("Longest WebSocket session", "A function's WebSocket session open this long is closed with 1001 (going away), so its client reconnects. 0: no limit."))
	SetSocketMaxMessage = config.NewInt("functions.websocket.max_message_bytes", 1<<20, config.UnitOf("B"), config.Range(1024, 64<<20), scoped, config.GroupOf("Functions"),
		config.Desc("WebSocket message limit", "The largest message a client or the function may send on a WebSocket; a larger one closes the session with 1009 (message too big)."))
	SetSocketDrain = config.NewDuration("functions.websocket.drain_grace", 30*time.Second, config.UnitOf("ms"), config.Range(0, 3_600_000), scoped, config.GroupOf("Functions"),
		config.Desc("WebSocket drain on deploy", "When a new version of a function deploys, WebSocket sessions with the old one stay open this long, then close with 1012 (service restart) so clients reconnect to the new version."))
)

// SocketStats is a WebSocket session's summary, kept with its invocation.
type SocketStats struct {
	Protocol    string `json:"protocol,omitempty" doc:"The subprotocol the function picked."`
	MessagesIn  int64  `json:"messagesIn" doc:"Messages the client sent the function."`
	MessagesOut int64  `json:"messagesOut" doc:"Messages the function sent the client."`
	BytesIn     int64  `json:"bytesIn"`
	BytesOut    int64  `json:"bytesOut"`
	CloseCode   int    `json:"closeCode" doc:"RFC 6455 close code: 1000 normal, 1001 going away, 1005 none given, 1006 the connection dropped, 1009 message too big, 1011 internal error, 1012 restart."`
	CloseReason string `json:"closeReason,omitempty"`
	ClosedBy    string `json:"closedBy" enum:"client,function,kild" doc:"Who closed it; kild: a limit (functions.websocket.*) or the server stopping."`
}

// Frame is one WebSocket message.
type Frame struct {
	Binary bool
	Data   []byte
}

// Close is a close in either direction; Peer.Read returns it as the error.
type Close struct {
	Code   int
	Reason string
}

func (c *Close) Error() string { return fmt.Sprintf("closed with %d %s", c.Code, c.Reason) }

// Peer is one side of a session.
type Peer interface {
	Read(ctx context.Context) (Frame, error) // a *Close once it closed
	Write(ctx context.Context, f Frame) error
	Close(c Close)
}

// IsWebSocket reports a WebSocket handshake (RFC 6455 §4.1).
func IsWebSocket(r *http.Request) bool {
	return r.Method == http.MethodGet && hasToken(r.Header, "Connection", "upgrade") && hasToken(r.Header, "Upgrade", "websocket")
}

func hasToken(h http.Header, key, token string) bool {
	for _, v := range h.Values(key) {
		for t := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// Subprotocols are the subprotocols a handshake asks for, in its order.
func Subprotocols(h http.Header) []string {
	var out []string
	for _, v := range h.Values("Sec-WebSocket-Protocol") {
		for t := range strings.SplitSeq(v, ",") {
			if t = strings.TrimSpace(t); t != "" {
				out = append(out, t)
			}
		}
	}
	return out
}

// ServeSocket is a WebSocket trigger once the caller is allowed (ServeTrigger's upgrade half).
func (s *Service) ServeSocket(w http.ResponseWriter, r *http.Request, envID, id string, c HTTPCall) {
	h := triggerHeader(r, c)
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "sec-websocket-") {
			delete(h, k) // the runner makes its own handshake; the subprotocols travel on their own
		}
	}
	req := Request{Trigger: TriggerHTTP, Method: r.Method, Path: c.path(), Query: r.URL.RawQuery, Header: h}
	sock, res, err := s.OpenSocket(r.Context(), envID, id, req, Subprotocols(r.Header))
	if err != nil {
		WriteProblem(w, http.StatusServiceUnavailable, "not_deployed", "Not deployed", err.Error())
		return
	}
	if res != nil {
		writeResponse(w, r, res, c, -1)
		return
	}
	copyHeader(w.Header(), sock.Header, c)
	opts := &websocket.AcceptOptions{InsecureSkipVerify: c.Origins == nil, OriginPatterns: c.Origins}
	if sock.Protocol != "" {
		opts.Subprotocols = []string{sock.Protocol}
	}
	conn, err := websocket.Accept(w, r, opts)
	if err != nil { // Accept answered (an Origin that may not use the caller's session, most likely)
		sock.Abort(r.Context(), http.StatusForbidden, "Kild refused the client's handshake after the function accepted it: "+err.Error()+
			". A browser on another site may not use a Kild session: call the invoke path from Kild's own origin, with an API token, or at the function's own domain")
		return
	}
	conn.SetReadLimit(int64(SetSocketMaxMessage.Get(s.Config, sock.chain)))
	s.Relay(r.Context(), sock, WSPeer{conn})
}

// Socket is an open session with a function: Relay's function side.
type Socket struct {
	Protocol string      // the subprotocol the function picked
	Header   http.Header // its 101 response's headers

	s      *Service
	st     *connect.BidiStreamForClient[functionv1.SocketRequest, functionv1.SocketResponse]
	cancel context.CancelFunc
	mu     sync.Mutex // Send is not safe for concurrent use
	envID  string
	chain  config.Chain
	inv    Invocation
	start  time.Time
}

// OpenSocket does a WebSocket handshake with the function: an open sock when
// it accepted, else res, what it answered instead (recorded). The error is
// for the caller's own trouble (not deployed).
func (s *Service) OpenSocket(ctx context.Context, envID, resID string, req Request, protocols []string) (sock *Socket, res *Response, err error) {
	d, snap, err := s.Serving(ctx, envID, resID)
	if err != nil {
		return nil, nil, err
	}
	sp := Of(snap.Resource)
	chain := s.chain(snap.ProjectID, envID)
	if req.Header == nil {
		req.Header = http.Header{}
	}
	if req.Method == "" {
		req.Method = http.MethodGet
	}
	start := time.Now()
	inv := Invocation{ID: domain.NewID("inv"), FunctionID: resID, DeploymentID: d.ID, Trigger: req.Trigger, Method: req.Method, Path: req.Path, Detail: req.Detail, At: start.UTC()}
	refuse := func(r *Response) (*Socket, *Response, error) {
		r.ID, r.FunctionID, r.DeploymentID, r.Trigger, r.Method, r.Path, r.Detail, r.At = inv.ID, inv.FunctionID, inv.DeploymentID, inv.Trigger, inv.Method, inv.Path, inv.Detail, inv.At
		if r.DurationMs == 0 {
			r.DurationMs = time.Since(start).Milliseconds()
		}
		if r.Error == "" && r.Status != http.StatusSwitchingProtocols {
			r.Error = refusal(r.Status)
		}
		s.finish(context.WithoutCancel(ctx), envID, &r.Invocation)
		return nil, r, nil
	}
	if sp.Tier != TierIsolate {
		return refuse(&Response{Invocation: Invocation{Status: http.StatusNotImplemented,
			Error: "WebSockets reach isolate functions (f/deno, f/workerd) through Kild; a process function's container takes them at its own domain, where the router passes them straight to it"}})
	}
	runner, err := s.Runner(ctx, nil, nil, snap.Resource)
	if err != nil {
		return refuse(&Response{Invocation: Invocation{Status: http.StatusServiceUnavailable, Error: err.Error()}})
	}
	c, err := s.Client(runner)
	if err != nil {
		return refuse(&Response{Invocation: Invocation{Status: http.StatusServiceUnavailable, Error: err.Error()}})
	}
	timeout := s.callTimeout(req, sp, chain)
	hr := &functionv1.HttpRequest{Method: req.Method, Path: req.Path, Query: req.Query, Headers: runnerHeaders(req.Header, snap.Resource)}
	open := &functionv1.SocketOpen{
		Invoke: &functionv1.InvokeRequest{FunctionId: d.ResourceID, InvocationId: inv.ID, Trigger: functionv1.Trigger_TRIGGER_HTTP, Request: hr,
			TimeoutMs: uint32(timeout.Milliseconds()), Traceparent: req.Header.Get("traceparent")}, //nolint:gosec // bounded by max_timeout
		Protocols:       protocols,
		MaxMessageBytes: uint64(SetSocketMaxMessage.Get(s.Config, chain)),           //nolint:gosec // config range
		DrainGraceMs:    uint32(SetSocketDrain.Get(s.Config, chain).Milliseconds()), //nolint:gosec // config range
	}
	dial := func() (*connect.BidiStreamForClient[functionv1.SocketRequest, functionv1.SocketResponse], context.CancelFunc, *functionv1.SocketResponse, error) {
		sctx, cancel := context.WithCancel(ctx)
		st := c.Socket(sctx)
		_ = st.Send(&functionv1.SocketRequest{Msg: &functionv1.SocketRequest_Open{Open: open}}) // a failure shows in Receive
		hctx, stop := context.WithTimeout(ctx, timeout+5*time.Second)                           // the runner enforces timeout; this is the backstop
		defer stop()
		got := make(chan struct{})
		var first *functionv1.SocketResponse
		var rerr error
		go func() { first, rerr = st.Receive(); close(got) }()
		select {
		case <-got:
		case <-hctx.Done():
			cancel()
			<-got
			rerr = connect.NewError(connect.CodeDeadlineExceeded, hctx.Err())
		}
		if rerr != nil {
			cancel()
		}
		return st, cancel, first, rerr
	}
	st, cancel, first, err := dial()
	if connect.CodeOf(err) == connect.CodeNotFound { // the runner lost it: put the serving deployment back, once
		s.Logs(d.ResourceID, d.ID, "system", "The runner "+runner+" did not have this deployment: deploying it there again")
		if rerr := s.Redeploy(ctx, d); rerr != nil {
			return refuse(&Response{Invocation: Invocation{Status: http.StatusServiceUnavailable,
				Error: fmt.Sprintf("the runner %s lost this function and deploying it again failed: %v. Redeploy it from its editor", runner, rerr)}})
		}
		st, cancel, first, err = dial()
	}
	if err != nil {
		switch connect.CodeOf(err) {
		case connect.CodeUnimplemented:
			return refuse(&Response{Invocation: Invocation{Status: http.StatusNotImplemented,
				Error: fmt.Sprintf("the runner %s cannot open WebSockets (it has no Socket call): update it, or run the function on f/deno or f/workerd", runner)}})
		case connect.CodeDeadlineExceeded:
			return refuse(&Response{Invocation: Invocation{Status: http.StatusGatewayTimeout,
				Error: fmt.Sprintf("the WebSocket handshake timed out after %s: make the function accept sooner, or raise its timeout (limits.timeoutMs)", timeout)}})
		}
		return refuse(&Response{Invocation: Invocation{Status: http.StatusBadGateway, Error: fmt.Sprintf("the runner %s could not open the session: %v", runner, err)}})
	}
	if rf := first.GetRefused(); rf != nil {
		cancel()
		r := &Response{Invocation: Invocation{Status: int(rf.Status), DurationMs: int64(rf.DurationMs), Error: rf.Error}, Header: http.Header{}, Body: rf.Body}
		for _, h := range rf.Headers {
			r.Header.Add(h.Name, h.Value)
		}
		r.addLogs(rf.Logs)
		return refuse(r)
	}
	acc := first.GetAccepted()
	if acc == nil {
		cancel()
		return refuse(&Response{Invocation: Invocation{Status: http.StatusBadGateway, Error: fmt.Sprintf("the runner %s answered the handshake with something other than accepted or refused: update it", runner)}})
	}
	sock = &Socket{Protocol: acc.Protocol, Header: http.Header{}, s: s, st: st, cancel: cancel, envID: envID, chain: chain, inv: inv, start: start}
	for _, h := range acc.Headers {
		sock.Header.Add(h.Name, h.Value)
	}
	sock.inv.Status = http.StatusSwitchingProtocols
	return sock, nil, nil
}

// refusal explains a handshake the function answered with status instead of 101.
func refusal(status int) string {
	switch {
	case status >= 500:
		return fmt.Sprintf("The function answered %d %s to the WebSocket handshake; its logs say why", status, http.StatusText(status))
	case status == http.StatusNotFound || status == http.StatusMethodNotAllowed || status < 300:
		return fmt.Sprintf("The function answered %d %s instead of accepting the WebSocket. In its fetch handler, when the request has Upgrade: websocket, "+
			"return Deno.upgradeWebSocket(req).response (f/deno) or new Response(null, { status: 101, webSocket: client }) from a new WebSocketPair() (f/workerd)", status, http.StatusText(status))
	}
	return fmt.Sprintf("The function refused the WebSocket with %d %s", status, http.StatusText(status))
}

// Read is the function's next message.
func (k *Socket) Read(context.Context) (Frame, error) {
	for {
		m, err := k.st.Receive()
		if errors.Is(err, io.EOF) {
			return Frame{}, &Close{Code: int(websocket.StatusAbnormalClosure), Reason: "the runner ended the session without a close"}
		}
		if err != nil {
			return Frame{}, &Close{Code: int(websocket.StatusAbnormalClosure), Reason: "lost the connection to the function's runner: " + err.Error()}
		}
		if f := m.GetFrame(); f != nil {
			return Frame{Binary: f.Binary, Data: f.Data}, nil
		}
		if c := m.GetClose(); c != nil {
			return Frame{}, &Close{Code: int(c.Code), Reason: c.Reason}
		}
	}
}

// Write sends the function a message.
func (k *Socket) Write(_ context.Context, f Frame) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.st.Send(&functionv1.SocketRequest{Msg: &functionv1.SocketRequest_Frame{Frame: &functionv1.SocketFrame{Binary: f.Binary, Data: f.Data}}})
}

// Close tells the function the session closed.
func (k *Socket) Close(c Close) {
	k.mu.Lock()
	defer k.mu.Unlock()
	_ = k.st.Send(&functionv1.SocketRequest{Msg: &functionv1.SocketRequest_Close{Close: &functionv1.SocketClose{Code: uint32(c.Code), Reason: c.Reason}}}) //nolint:gosec // close codes fit
	_ = k.st.CloseRequest()
}

// Abort drops a session the client never joined and records it with status and why.
func (k *Socket) Abort(ctx context.Context, status int, why string) {
	k.Close(Close{Code: int(websocket.StatusAbnormalClosure)})
	k.cancel()
	inv := k.inv
	inv.Status, inv.Error, inv.DurationMs = status, why, time.Since(k.start).Milliseconds()
	k.s.finish(context.WithoutCancel(ctx), k.envID, &inv)
}

// MaxMessage is the session's message limit (functions.websocket.max_message_bytes).
func (k *Socket) MaxMessage() int { return SetSocketMaxMessage.Get(k.s.Config, k.chain) }

// Relay carries messages between client and the function until either side
// closes, a limit ends the session or ctx ends; then it records the session
// as one invocation and returns it.
func (s *Service) Relay(ctx context.Context, sock *Socket, client Peer) *Invocation {
	defer sock.cancel()
	idle := SetSocketIdle.Get(s.Config, sock.chain)
	var maxC <-chan time.Time
	if d := SetSocketMax.Get(s.Config, sock.chain); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		maxC = t.C
	}
	var idleC <-chan time.Time
	var idleT *time.Timer
	if idle > 0 {
		idleT = time.NewTimer(idle)
		defer idleT.Stop()
		idleC = idleT.C
	}
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	var in, out, bin, bout atomic.Int64
	type end struct {
		by string
		c  Close
	}
	ended := make(chan end, 2)
	fnDone := make(chan struct{})
	pump := func(from, to Peer, by string, n, b *atomic.Int64, done chan struct{}) {
		if done != nil {
			defer close(done)
		}
		for {
			f, err := from.Read(ctx)
			if err != nil {
				ended <- end{by, closeOf(err)}
				return
			}
			n.Add(1)
			b.Add(int64(len(f.Data)))
			last.Store(time.Now().UnixNano())
			_ = to.Write(ctx, f) // a side that went away reports its own close
		}
	}
	go pump(client, sock, "client", &in, &bin, nil)
	go pump(sock, client, "function", &out, &bout, fnDone)

	var e end
wait:
	for {
		select {
		case e = <-ended:
			break wait
		case <-idleC:
			if left := idle - time.Since(time.Unix(0, last.Load())); left > 0 {
				idleT.Reset(left)
				continue
			}
			e = end{"kild", Close{Code: int(websocket.StatusGoingAway), Reason: fmt.Sprintf("idle for %s (functions.websocket.idle_timeout)", idle)}}
			break wait
		case <-maxC:
			e = end{"kild", Close{Code: int(websocket.StatusGoingAway), Reason: "open for functions.websocket.max_duration: reconnect"}}
			break wait
		case <-ctx.Done():
			e = end{"kild", Close{Code: int(websocket.StatusGoingAway), Reason: "the server is stopping"}}
			break wait
		}
	}
	told := make(chan struct{})
	switch e.by {
	case "client":
		sock.Close(e.c)
	case "function":
		client.Close(e.c)
	default:
		sock.Close(e.c)
		go func() { defer close(told); client.Close(e.c) }()
	}
	if e.by != "function" { // let the close reach the runner before the stream goes, and the client before its connection does
		limit, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		select {
		case <-fnDone:
		case <-limit.Done():
		}
		if e.by == "kild" {
			select {
			case <-told:
			case <-limit.Done():
			}
		}
	}
	inv := sock.inv
	inv.DurationMs = time.Since(sock.start).Milliseconds()
	inv.WebSocket = &SocketStats{Protocol: sock.Protocol, MessagesIn: in.Load(), MessagesOut: out.Load(), BytesIn: bin.Load(), BytesOut: bout.Load(),
		CloseCode: e.c.Code, CloseReason: e.c.Reason, ClosedBy: e.by}
	inv.Detail = fmt.Sprintf("WebSocket: %d in, %d out, closed %d by %s", in.Load(), out.Load(), e.c.Code, e.by)
	switch {
	case e.by == "function" && e.c.Code == int(websocket.StatusAbnormalClosure):
		inv.Error = "The connection to the function dropped: " + e.c.Reason
	case e.by == "function" && e.c.Code == int(websocket.StatusInternalError):
		inv.Error = "The function closed the WebSocket with 1011 (internal error); its logs say why"
	case e.c.Code == int(websocket.StatusMessageTooBig):
		inv.Error = "A message was too big (" + e.c.Reason + "): send smaller messages, or raise functions.websocket.max_message_bytes"
	}
	s.finish(context.WithoutCancel(ctx), sock.envID, &inv)
	return &inv
}

func closeOf(err error) Close {
	var c *Close
	if errors.As(err, &c) {
		return *c
	}
	return Close{Code: int(websocket.StatusAbnormalClosure), Reason: err.Error()}
}

// WSPeer is a client's WebSocket connection as a Peer: messages one to one.
type WSPeer struct{ Conn *websocket.Conn }

func (p WSPeer) Read(ctx context.Context) (Frame, error) {
	typ, data, err := p.Conn.Read(ctx)
	if err == nil {
		return Frame{Binary: typ == websocket.MessageBinary, Data: data}, nil
	}
	var ce websocket.CloseError
	switch {
	case errors.As(err, &ce):
		return Frame{}, &Close{Code: int(ce.Code), Reason: ce.Reason}
	case errors.Is(err, websocket.ErrMessageTooBig):
		return Frame{}, &Close{Code: int(websocket.StatusMessageTooBig), Reason: "the client sent a message over functions.websocket.max_message_bytes"}
	}
	return Frame{}, &Close{Code: int(websocket.StatusAbnormalClosure), Reason: "the client's connection dropped"}
}

func (p WSPeer) Write(ctx context.Context, f Frame) error {
	typ := websocket.MessageText
	if f.Binary {
		typ = websocket.MessageBinary
	}
	return p.Conn.Write(ctx, typ, f.Data)
}

// Close relays c: 1005 as a close frame without a code, codes a frame cannot carry (1006) as a dropped connection.
func (p WSPeer) Close(c Close) {
	if !Sendable(c.Code) {
		_ = p.Conn.CloseNow()
		return
	}
	_ = p.Conn.Close(websocket.StatusCode(c.Code), c.Reason)
}

// Sendable reports a close code a close frame may carry (RFC 6455 §7.4.1), or 1005 (a frame with none).
func Sendable(code int) bool {
	return code >= 1000 && code <= 1003 || code >= 1007 && code <= 1014 || code >= 3000 && code <= 4999 || code == int(websocket.StatusNoStatusRcvd)
}
