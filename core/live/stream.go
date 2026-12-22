package live

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/config"
	livev1 "github.com/lu2000luk/kild/gen/kild/live/v1"
)

// Content types of the HTTP streams.
const (
	ContentTypeProtobuf = "application/x-protobuf"
	ContentTypeSSE      = "text/event-stream"
)

// ServeStream serves GET /v1/live/stream: the live data as an HTTP stream.
func (h *Hub) ServeStream(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	var topics []string
	for _, v := range q["topic"] {
		for t := range strings.SplitSeq(v, ",") {
			if t = strings.TrimSpace(t); t != "" {
				topics = append(topics, t)
			}
		}
	}
	if len(topics) == 0 {
		writeProblem(w, http.StatusBadRequest, "Name at least one topic, e.g. ?topic=env.<id>&topic=user.", nil)
		return
	}
	var fromSeq uint64
	if v := q.Get("fromSeq"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			writeProblem(w, http.StatusBadRequest, "fromSeq must be a non-negative integer.", nil)
			return
		}
		fromSeq = n
	}
	// A reconnecting EventSource repeats the original URL; Last-Event-ID is the newer position.
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		if n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64); err == nil {
			fromSeq = max(fromSeq, n)
		}
	}

	rc := http.NewResponseController(w)
	var t transport
	ctype := ContentTypeSSE
	if wantsProtobuf(r) {
		ctype = ContentTypeProtobuf
		t = &pbTransport{w: w, rc: rc}
	} else {
		t = &sseTransport{w: w, rc: rc, retry: setSSERetry.Get(h.cfg, config.Instance)}
	}
	s := newSession(h, caller, true, t)
	allowed, denied := s.authorize(topics)
	if len(allowed) == 0 {
		s.cancel()
		writeProblem(w, http.StatusForbidden, "None of the requested topics may be read, or they are malformed.", map[string]any{"denied": denied})
		return
	}
	if !h.register(s) {
		s.cancel()
		writeProblem(w, http.StatusServiceUnavailable, "The server is shutting down; reconnect shortly.", nil)
		return
	}
	hd := w.Header()
	hd.Set("Content-Type", ctype)
	hd.Set("Cache-Control", "no-cache")
	hd.Set("X-Accel-Buffering", "no")
	hd.Set("X-Kild-Connection-Id", s.id)
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()

	stop := context.AfterFunc(r.Context(), func() { s.end(nil, "client closed") })
	defer stop()
	s.start()
	s.subscribe(0, allowed, denied, fromSeq, true, s.hello()) // whoever read the hello gets every event from then on
	s.finish()
}

func wantsProtobuf(r *http.Request) bool {
	switch r.URL.Query().Get("format") {
	case "protobuf", "proto", "pb":
		return true
	case "sse":
		return false
	}
	return strings.Contains(r.Header.Get("Accept"), ContentTypeProtobuf)
}

// setDeadline bounds the next write by ctx's deadline (live.write.timeout).
func setDeadline(ctx context.Context, rc *http.ResponseController) {
	if d, ok := ctx.Deadline(); ok {
		_ = rc.SetWriteDeadline(d) // not every ResponseWriter supports it
	}
}

// pbTransport writes ServerFrames, each prefixed by a 4-byte big-endian length.
type pbTransport struct {
	w   http.ResponseWriter
	rc  *http.ResponseController
	buf []byte
}

func (t *pbTransport) write(ctx context.Context, f *livev1.ServerFrame) error {
	b, err := proto.MarshalOptions{}.MarshalAppend(append(t.buf[:0], 0, 0, 0, 0), f)
	if err != nil {
		return err
	}
	binary.BigEndian.PutUint32(b, uint32(len(b)-4))
	t.buf = b
	setDeadline(ctx, t.rc)
	if _, err := t.w.Write(b); err != nil {
		return err
	}
	return t.rc.Flush()
}

func (t *pbTransport) keepalive(ctx context.Context) error {
	return t.write(ctx, &livev1.ServerFrame{Msg: &livev1.ServerFrame_Batch{Batch: &livev1.Batch{}}})
}

func (*pbTransport) close(string, bool) {} // the handler returns and net/http ends the response

// sseTransport writes Server-Sent Events with protojson data (JSON payloads embedded as objects).
type sseTransport struct {
	w     http.ResponseWriter
	rc    *http.ResponseController
	retry time.Duration
	buf   bytes.Buffer
}

var sseJSON = protojson.MarshalOptions{} // camelCase, unpopulated fields omitted

func (t *sseTransport) event(name, id string, m proto.Message) error {
	b, err := sseMarshal(m)
	if err != nil {
		return err
	}
	if id != "" {
		fmt.Fprintf(&t.buf, "id: %s\n", id)
	}
	if name != "" && !strings.ContainsAny(name, "\r\n") {
		fmt.Fprintf(&t.buf, "event: %s\n", name)
	}
	t.buf.WriteString("data: ")
	t.buf.Write(b)
	t.buf.WriteString("\n\n")
	return nil
}

// sseMarshal is protojson, except that an Event's JSON payload (bytes, which
// protojson would base64) is embedded as plain JSON: "payload": {...} for json,
// "patch": {...} for a merge patch.
func sseMarshal(m proto.Message) ([]byte, error) {
	e, ok := m.(*livev1.Event)
	if !ok {
		return sseJSON.Marshal(m)
	}
	field, raw := "", []byte(nil)
	switch p := e.Payload.(type) {
	case *livev1.Event_Json:
		field, raw = "payload", p.Json
	case *livev1.Event_Patch:
		field, raw = "patch", p.Patch.GetPatch()
	default:
		return sseJSON.Marshal(m)
	}
	var compact bytes.Buffer
	if json.Compact(&compact, raw) != nil { // not JSON (or has newlines that would break the data: line): keep base64
		return sseJSON.Marshal(m)
	}
	head := &livev1.Event{Seq: e.Seq, Topic: e.Topic, Kind: e.Kind, Id: e.Id, TimeMs: e.TimeMs}
	b, err := sseJSON.Marshal(head)
	if err != nil {
		return nil, err
	}
	b = bytes.TrimRight(b, " \n") // protojson may add whitespace; the object still ends in '}'
	b = b[:len(b)-1]
	if len(bytes.TrimSpace(b)) > 1 {
		b = append(b, ',')
	}
	b = append(b, '"')
	b = append(b, field...)
	b = append(b, '"', ':')
	b = append(b, compact.Bytes()...)
	return append(b, '}'), nil
}

func (t *sseTransport) write(ctx context.Context, f *livev1.ServerFrame) error {
	t.buf.Reset()
	var err error
	switch m := f.Msg.(type) {
	case *livev1.ServerFrame_Hello:
		fmt.Fprintf(&t.buf, "retry: %d\n", t.retry.Milliseconds())
		err = t.event("hello", "", m.Hello)
	case *livev1.ServerFrame_Ack:
		err = t.event("ack", "", m.Ack)
	case *livev1.ServerFrame_Resync:
		err = t.event("resync", "", m.Resync)
	case *livev1.ServerFrame_Goodbye:
		err = t.event("goodbye", "", m.Goodbye)
	case *livev1.ServerFrame_Batch:
		for _, e := range m.Batch.Events {
			id := ""
			if e.Seq > 0 {
				id = strconv.FormatUint(e.Seq, 10)
			}
			if err = t.event(e.Kind, id, e); err != nil {
				break
			}
		}
	}
	if err != nil || t.buf.Len() == 0 {
		return err
	}
	return t.flush(ctx)
}

func (t *sseTransport) keepalive(ctx context.Context) error {
	t.buf.Reset()
	t.buf.WriteString(": ping\n\n")
	return t.flush(ctx)
}

func (t *sseTransport) flush(ctx context.Context) error {
	setDeadline(ctx, t.rc)
	if _, err := t.w.Write(t.buf.Bytes()); err != nil {
		return err
	}
	return t.rc.Flush()
}

func (*sseTransport) close(string, bool) {}
