package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/coder/websocket"

	"github.com/lu2000luk/kild/core/config"
)

var (
	setReadLimit = config.NewInt("terminal.socket.read_limit", 1<<20,
		config.Desc("Terminal message limit", "Largest message a terminal client may send (a paste). Bigger ones close the socket."),
		config.UnitOf("bytes"), config.Range(1<<10, 64<<20), config.IsAdvanced())
	setFrame = config.NewInt("terminal.socket.frame_bytes", 64<<10,
		config.Desc("Terminal frame size", "Largest output frame sent to a terminal client."), config.UnitOf("bytes"), config.Range(1<<10, 4<<20), config.IsAdvanced())
	setWriteTimeout = config.NewDuration("terminal.socket.write_timeout", 15*time.Second,
		config.Desc("Terminal write timeout", "A client that takes longer than this to accept output is disconnected (its session stays, for reconnect_grace)."), config.IsAdvanced())
)

// ServerMsg is a control message from the server (a text frame).
type ServerMsg struct {
	Type string `json:"type"` // session, exit, error, detached, pong

	// session
	ID        string    `json:"id,omitempty"`
	Replica   *int      `json:"replica,omitempty"`
	Replicas  []Replica `json:"replicas,omitempty"`
	Shell     string    `json:"shell,omitempty"`
	Resumed   bool      `json:"resumed,omitempty"`
	Offset    int64     `json:"offset,omitempty"`    // where the output that follows starts
	Truncated bool      `json:"truncated,omitempty"` // older output was dropped from the replay buffer
	StartedMs int64     `json:"startedMs,omitempty"`
	EndsMs    int64     `json:"endsMs,omitempty"` // guests: the session ends then
	WarnMs    int64     `json:"warnMs,omitempty"` // guests: warn this long before

	// exit, detached (guests also get title and detail)
	Code   *int32 `json:"code,omitempty"`
	Reason string `json:"reason,omitempty"`
	By     string `json:"by,omitempty"` // who ended it or took it over

	// error
	ErrCode string `json:"errorCode,omitempty"`
	Title   string `json:"title,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// ClientMsg is a control message from the client.
type ClientMsg struct {
	Type string `json:"type"` // resize, ping, close; auth (a guest's first message)
	Cols uint32 `json:"cols,omitempty"`
	Rows uint32 `json:"rows,omitempty"`

	// auth
	Token  string `json:"token,omitempty"`
	Offset int64  `json:"offset,omitempty"`
}

// SocketParams come from the request.
type SocketParams struct {
	Session string // resume this session
	Offset  int64  // output the client already has
	Cols    uint32
	Rows    uint32
	Replica int    // -1: any
	Owner   string // who attaches; must own the session at that moment
}

// ParseSocket reads the query of a terminal socket request.
func ParseSocket(r *http.Request) SocketParams {
	q := r.URL.Query()
	p := SocketParams{Session: q.Get("session"), Replica: -1}
	p.Offset, _ = strconv.ParseInt(q.Get("offset"), 10, 64)
	if v, err := strconv.ParseUint(q.Get("cols"), 10, 16); err == nil {
		p.Cols = uint32(v)
	}
	if v, err := strconv.ParseUint(q.Get("rows"), 10, 16); err == nil {
		p.Rows = uint32(v)
	}
	if v, err := strconv.Atoi(q.Get("replica")); err == nil && v >= 0 {
		p.Replica = v
	}
	return p
}

// Serve upgrades the request and runs the terminal protocol. open is called
// for a new session (after the upgrade, so its errors reach the client as
// an "error" message); resume finds an existing one.
func (m *Manager) Serve(w http.ResponseWriter, r *http.Request, origins []string, p SocketParams,
	resume func(id string) (*Session, error), open func(ctx context.Context) (*Session, error)) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: origins})
	if err != nil {
		return // Accept answered
	}
	m.run(r.Context(), conn, p, resume, open)
}

// guestAuthMax bounds a guest's first message: a token and three numbers.
const guestAuthMax = 1 << 10

// ServeGuest is Serve for a guest: the token of the session is the client's first
// message ({"type":"auth","token",...}), so that no address, log or proxy ever
// holds it. find answers the session and who attaches.
func (m *Manager) ServeGuest(w http.ResponseWriter, r *http.Request, origins []string, wait time.Duration, find func(token string) (*Session, string, error)) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: origins})
	if err != nil {
		return
	}
	conn.SetReadLimit(guestAuthMax)
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	_, data, err := conn.Read(ctx)
	cancel()
	if err != nil {
		_ = conn.CloseNow()
		return
	}
	var msg ClientMsg
	_ = json.Unmarshal(data, &msg)
	if msg.Type != "auth" {
		msg.Token = ""
	}
	s, owner, err := find(msg.Token)
	m.run(r.Context(), conn, SocketParams{Session: "guest", Offset: msg.Offset, Cols: msg.Cols, Rows: msg.Rows, Owner: owner},
		func(string) (*Session, error) { return s, err }, nil)
}

func (m *Manager) run(ctx context.Context, conn *websocket.Conn, p SocketParams,
	resume func(id string) (*Session, error), open func(ctx context.Context) (*Session, error)) {
	conn.SetReadLimit(int64(setReadLimit.Get(m.cfg, config.Instance)))
	fail := func(err error) {
		var pr *Problem
		if !errors.As(err, &pr) {
			pr = problem(500, "internal", "Shell failed", err.Error())
		}
		writeJSON(ctx, conn, m, ServerMsg{Type: "error", ErrCode: pr.Code, Title: pr.Title, Detail: pr.Detail})
		_ = conn.Close(websocket.StatusPolicyViolation, pr.Code)
	}
	var err error
	var s *Session
	resumed := false
	if p.Session != "" {
		s, err = resume(p.Session)
		resumed = true
	} else {
		s, err = open(ctx)
		p.Offset = 0
	}
	if err != nil {
		fail(err)
		return
	}
	a, err := s.attach(p.Owner)
	if err != nil {
		fail(err)
		return
	}
	defer s.detach(a)
	if resumed && p.Cols > 0 && p.Rows > 0 {
		_ = s.Resize(p.Cols, p.Rows) // the new window may differ
	}
	_, start, truncated, _ := s.Read(p.Offset, 0)
	replica := s.Replica
	hello := ServerMsg{Type: "session", ID: s.ID, Replica: &replica, Shell: s.Shell, Resumed: resumed,
		Offset: start, Truncated: truncated, StartedMs: s.Started.UnixMilli()}
	s.mu.Lock()
	if s.hooks != nil {
		hello.ID = "" // the shell's own id is its owner's business
		if !s.until.IsZero() {
			hello.EndsMs, hello.WarnMs = s.until.UnixMilli(), s.hooks.Warn.Milliseconds()
		}
	}
	s.mu.Unlock()
	if !writeJSON(ctx, conn, m, hello) {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go m.readLoop(ctx, cancel, conn, s, a)
	offset := start
	frame := setFrame.Get(m.cfg, config.Instance)
	bye := func(why kicked) {
		writeJSON(ctx, conn, m, ServerMsg{Type: "detached", ID: hello.ID, Reason: why.reason, By: why.by, Title: why.title, Detail: why.detail})
		_ = conn.Close(websocket.StatusNormalClosure, "detached")
	}
	for {
		data, next, trunc, more, ok := s.readFor(a, offset, frame)
		if !ok {
			bye(<-a.kick)
			return
		}
		if trunc {
			writeJSON(ctx, conn, m, ServerMsg{Type: "session", ID: hello.ID, Replica: &replica, Shell: s.Shell, Resumed: true, Offset: next - int64(len(data)), Truncated: true,
				EndsMs: hello.EndsMs, WarnMs: hello.WarnMs})
		}
		if len(data) > 0 {
			wctx, wcancel := context.WithTimeout(ctx, setWriteTimeout.Get(m.cfg, config.Instance))
			err := conn.Write(wctx, websocket.MessageBinary, data)
			wcancel()
			if err != nil {
				return
			}
			offset = next
			continue
		}
		select {
		case <-more:
		case <-s.Done(): // finish swaps in a fresh notify, so a Read after it gets one that never fires
		case why := <-a.kick:
			bye(why)
			return
		case <-ctx.Done():
			_ = conn.CloseNow()
			return
		}
		select {
		case <-s.Done():
			d, n, _, _, ok := s.readFor(a, offset, frame)
			if !ok {
				continue // it changed hands first; the top of the loop says so
			}
			if len(d) > 0 { // flush what the shell printed last
				offset = n
				_ = conn.Write(ctx, websocket.MessageBinary, d)
				continue
			}
			code, reason := s.Exit()
			end := ServerMsg{Type: "exit", ID: hello.ID, Code: &code, Reason: reason, Offset: offset}
			s.mu.Lock()
			if s.hooks != nil {
				end.By = s.by
				end.Title, end.Detail = s.hooks.Describe(reason, s.by)
			}
			s.mu.Unlock()
			writeJSON(ctx, conn, m, end)
			_ = conn.Close(websocket.StatusNormalClosure, "session ended")
			return
		default:
		}
	}
}

func (m *Manager) readLoop(ctx context.Context, cancel context.CancelFunc, conn *websocket.Conn, s *Session, a *attachment) {
	defer cancel()
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if !s.holds(a) {
			return // kicked: nothing it still sends reaches the shell
		}
		if typ == websocket.MessageBinary {
			if err := s.Input(data); err != nil {
				return
			}
			continue
		}
		var msg ClientMsg
		if json.Unmarshal(data, &msg) != nil {
			continue // unknown control messages are ignored, so clients can be newer than servers
		}
		switch msg.Type {
		case "resize":
			_ = s.Resize(msg.Cols, msg.Rows)
		case "ping":
			writeJSON(ctx, conn, m, ServerMsg{Type: "pong"})
		case "close":
			s.End("closed")
		}
	}
}

func writeJSON(ctx context.Context, conn *websocket.Conn, m *Manager, msg ServerMsg) bool {
	b, _ := json.Marshal(msg)
	ctx, cancel := context.WithTimeout(ctx, setWriteTimeout.Get(m.cfg, config.Instance))
	defer cancel()
	return conn.Write(ctx, websocket.MessageText, b) == nil
}
