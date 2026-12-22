package live

import (
	"context"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/config"
	livev1 "github.com/lu2000luk/kild/gen/kild/live/v1"
)

var compressionModes = map[string]websocket.CompressionMode{
	"disabled":            websocket.CompressionDisabled,
	"context_takeover":    websocket.CompressionContextTakeover,
	"no_context_takeover": websocket.CompressionNoContextTakeover,
}

// ServeWS serves GET /v1/live: the live WebSocket.
func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	var origins []string
	if h.o.OriginPatterns != nil {
		origins = h.o.OriginPatterns()
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns:  origins,
		CompressionMode: compressionModes[setCompression.Get(h.cfg, config.Instance)],
	})
	if err != nil {
		return // Accept has answered
	}
	conn.SetReadLimit(int64(setReadLimit.Get(h.cfg, config.Instance)))
	s := newSession(h, caller, false, wsTransport{conn})
	if !h.register(s) {
		s.cancel()
		ctx, cancel := context.WithTimeout(context.Background(), s.writeTimeout)
		_ = wsTransport{conn}.write(ctx, &livev1.ServerFrame{Msg: &livev1.ServerFrame_Goodbye{Goodbye: h.goodbye(ReasonShutdown, setShutdownRetry)}})
		cancel()
		_ = conn.Close(websocket.StatusNormalClosure, ReasonShutdown) // refused connection, best effort
		return
	}
	s.out <- s.hello() // the first frame; out is empty and has room for it
	s.start()
	s.read(conn)
	s.finish()
}

// read handles client frames until the connection closes.
func (s *session) read(conn *websocket.Conn) {
	for {
		typ, data, err := conn.Read(s.ctx)
		if err != nil {
			s.end(nil, "closed")
			return
		}
		s.lastRead.Store(time.Now().UnixNano()) // any frame counts as a heartbeat
		if typ != websocket.MessageBinary {
			s.postFrame(ackFrame(&livev1.Ack{Error: "frames must be binary protobuf ClientFrame messages"}))
			continue
		}
		var f livev1.ClientFrame
		if err := proto.Unmarshal(data, &f); err != nil {
			s.postFrame(ackFrame(&livev1.Ack{Error: "malformed ClientFrame: " + err.Error()}))
			continue
		}
		s.handle(&f)
	}
}

func (s *session) handle(f *livev1.ClientFrame) {
	switch m := f.Msg.(type) {
	case *livev1.ClientFrame_Subscribe:
		if len(m.Subscribe.GetTopics()) == 0 {
			s.ack(f.Ref, "subscribe needs at least one topic")
			return
		}
		allowed, denied := s.authorize(m.Subscribe.Topics)
		s.subscribe(f.Ref, allowed, denied, m.Subscribe.FromSeq, false)
	case *livev1.ClientFrame_Unsubscribe:
		s.unsubscribe(m.Unsubscribe.GetTopics())
		s.ack(f.Ref, "")
	case *livev1.ClientFrame_Ping:
		s.postFrame(&livev1.ServerFrame{Msg: &livev1.ServerFrame_Pong{Pong: &livev1.Pong{
			ClientTimeMs: m.Ping.GetClientTimeMs(), ServerTimeMs: time.Now().UnixMilli(),
		}}})
		s.ack(f.Ref, "")
	default:
		s.ack(f.Ref, "empty ClientFrame: send subscribe, unsubscribe or ping")
	}
}

// ack answers a frame with ref != 0; errMsg != "" means the frame was malformed.
func (s *session) ack(ref uint32, errMsg string) {
	if ref != 0 {
		s.postFrame(ackFrame(&livev1.Ack{Ref: ref, Ok: errMsg == "", Error: errMsg}))
	}
}

type wsTransport struct{ c *websocket.Conn }

func (t wsTransport) write(ctx context.Context, f *livev1.ServerFrame) error {
	b, err := proto.Marshal(f)
	if err != nil {
		return err
	}
	return t.c.Write(ctx, websocket.MessageBinary, b)
}

func (wsTransport) keepalive(context.Context) error { return nil } // the client pings; Pong answers

func (t wsTransport) close(reason string, clean bool) {
	if clean {
		_ = t.c.Close(websocket.StatusNormalClosure, reason)
	} else {
		_ = t.c.CloseNow()
	}
}
