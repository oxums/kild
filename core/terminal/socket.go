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

	// exit, detached
	Code   *int32 `json:"code,omitempty"`
	Reason string `json:"reason,omitempty"`

	// error
	ErrCode string `json:"errorCode,omitempty"`
	Title   string `json:"title,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// ClientMsg is a control message from the client.
type ClientMsg struct {
	Type string `json:"type"` // resize, ping, close
	Cols uint32 `json:"cols,omitempty"`
	Rows uint32 `json:"rows,omitempty"`
}

// SocketParams come from the request.
type SocketParams struct {
	Session string // resume this session
	Offset  int64  // output the client already has
	Cols    uint32
	Rows    uint32
	Replica int // -1: any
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
	conn.SetReadLimit(int64(setReadLimit.Get(m.cfg, config.Instance)))
	ctx := r.Context()
	fail := func(err error) {
		var pr *Problem
		if !errors.As(err, &pr) {
			pr = problem(500, "internal", "Shell failed", err.Error())
		}
		writeJSON(ctx, conn, m, ServerMsg{Type: "error", ErrCode: pr.Code, Title: pr.Title, Detail: pr.Detail})
		_ = conn.Close(websocket.StatusPolicyViolation, pr.Code)
	}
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
	if resumed && p.Cols > 0 && p.Rows > 0 {
		_ = s.Resize(p.Cols, p.Rows) // the new window may differ
	}
	a := s.attach()
	defer s.detach(a)
	_, start, truncated, _ := s.Read(p.Offset, 0)
	replica := s.Replica
	if !writeJSON(ctx, conn, m, ServerMsg{Type: "session", ID: s.ID, Replica: &replica, Shell: s.Shell, Resumed: resumed,
		Offset: start, Truncated: truncated, StartedMs: s.Started.UnixMilli()}) {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go m.readLoop(ctx, cancel, conn, s)
	offset := start
	frame := setFrame.Get(m.cfg, config.Instance)
	for {
		data, next, trunc, more := s.Read(offset, frame)
		if trunc {
			writeJSON(ctx, conn, m, ServerMsg{Type: "session", ID: s.ID, Replica: &replica, Shell: s.Shell, Resumed: true, Offset: next - int64(len(data)), Truncated: true})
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
			writeJSON(ctx, conn, m, ServerMsg{Type: "detached", ID: s.ID, Reason: why})
			_ = conn.Close(websocket.StatusNormalClosure, "detached")
			return
		case <-ctx.Done():
			_ = conn.CloseNow()
			return
		}
		select {
		case <-s.Done():
			if d, n, _, _ := s.Read(offset, frame); len(d) > 0 { // flush what the shell printed last
				offset = n
				_ = conn.Write(ctx, websocket.MessageBinary, d)
				continue
			}
			code, reason := s.Exit()
			writeJSON(ctx, conn, m, ServerMsg{Type: "exit", ID: s.ID, Code: &code, Reason: reason, Offset: offset})
			_ = conn.Close(websocket.StatusNormalClosure, "session ended")
			return
		default:
		}
	}
}

func (m *Manager) readLoop(ctx context.Context, cancel context.CancelFunc, conn *websocket.Conn, s *Session) {
	defer cancel()
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return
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
