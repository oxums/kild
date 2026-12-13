package live

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	livev1 "github.com/lu2000luk/kild/gen/kild/live/v1"
)

type sseEvent struct{ id, name, data string }

type sseReader struct {
	t     *testing.T
	r     *bufio.Reader
	retry string
}

// openStream opens /v1/live/stream?query with the given extra header pairs.
func (e *env) openStream(t *testing.T, query string, accept string, hdr ...string) (*http.Response, *sseReader) {
	t.Helper()
	req, _ := http.NewRequest("GET", e.srv.URL+"/v1/live/stream?"+query, nil)
	req.Header.Set("X-User", "u1")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp, &sseReader{t: t, r: bufio.NewReader(resp.Body)}
}

// next returns the next SSE event; comments come back as name ":".
func (s *sseReader) next() sseEvent {
	s.t.Helper()
	var ev sseEvent
	done := make(chan error, 1)
	go func() {
		for {
			line, err := s.r.ReadString('\n')
			if err != nil {
				done <- err
				return
			}
			line = strings.TrimRight(line, "\r\n")
			switch {
			case line == "":
				if ev != (sseEvent{}) {
					done <- nil
					return
				}
			case strings.HasPrefix(line, ":"):
				ev.name = ":"
			case strings.HasPrefix(line, "id: "):
				ev.id = line[4:]
			case strings.HasPrefix(line, "event: "):
				ev.name = line[7:]
			case strings.HasPrefix(line, "data: "):
				ev.data = line[6:]
			case strings.HasPrefix(line, "retry: "):
				s.retry = line[7:]
			}
		}
	}()
	select {
	case err := <-done:
		if err != nil {
			s.t.Fatal(err)
		}
	case <-time.After(wait):
		s.t.Fatal("timed out reading SSE")
	}
	return ev
}

func TestSSEStreamAndResume(t *testing.T) {
	e := setup(t, map[string]any{"live.sse.retry": 2500}, nil)
	resp, r := e.openStream(t, "topic=env.a,env.secret", "")
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != ContentTypeSSE ||
		resp.Header.Get("Cache-Control") != "no-cache" || resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("headers %d %v", resp.StatusCode, resp.Header)
	}
	if ev := r.next(); ev.name != "hello" || !strings.Contains(ev.data, `"serverVersion":"test-1"`) || r.retry != "2500" {
		t.Fatalf("hello %+v retry %q", ev, r.retry)
	}
	if ev := r.next(); ev.name != "ack" || !strings.Contains(ev.data, `"denied":["env.secret"]`) {
		t.Fatalf("ack %+v", ev)
	}
	first := e.publish("env.a", map[string]int{"n": 1})
	second := e.publish("env.a", map[string]int{"n": 2})
	ev := r.next()
	var got struct {
		Seq, Topic, Kind, ID string
		Payload              json.RawMessage
	}
	if err := json.Unmarshal([]byte(ev.data), &got); err != nil {
		t.Fatal(err)
	}
	// The JSON payload is embedded as an object, not base64 bytes.
	if ev.id != strconv.FormatUint(first, 10) || ev.name != "test.n" || got.Seq != ev.id || got.Topic != "env.a" ||
		string(got.Payload) != `{"n":1}` || strings.Contains(ev.data, `"json"`) {
		t.Fatalf("event %+v → %+v", ev, got)
	}
	_ = resp.Body.Close()
	eventually(t, "stream gone", func() bool { return e.hub.Stats().Streams == 0 })

	// EventSource reconnects with Last-Event-ID: only the missed event comes.
	resp, r = e.openStream(t, "topic=env.a", ContentTypeSSE, "Last-Event-ID", strconv.FormatUint(first, 10))
	defer func() { _ = resp.Body.Close() }()
	r.next() // hello
	if ev := r.next(); ev.id != strconv.FormatUint(second, 10) {
		t.Fatalf("resumed with %+v", ev)
	}
}

func TestSSEMarshal(t *testing.T) {
	for _, c := range []struct {
		ev   *livev1.Event
		want string
	}{
		{&livev1.Event{Seq: 3, Topic: "env.a", Payload: &livev1.Event_Json{Json: []byte("{\n \"a\": [1, 2]\n}")}}, `{"seq":"3","topic":"env.a","payload":{"a":[1,2]}}`},
		{&livev1.Event{Payload: &livev1.Event_Json{Json: []byte(`"x"`)}}, `{"payload":"x"}`},
		{&livev1.Event{Topic: "t", Payload: &livev1.Event_Patch{Patch: &livev1.JsonMergePatch{Patch: []byte(`{"b":null}`)}}}, `{"topic":"t","patch":{"b":null}}`},
		{&livev1.Event{Topic: "t", Payload: &livev1.Event_Json{Json: []byte("not json")}}, `{"topic":"t","json":"bm90IGpzb24="}`},
	} {
		b, err := sseMarshal(c.ev)
		if err != nil {
			t.Fatal(err)
		}
		var got, want any
		if json.Unmarshal(b, &got) != nil || json.Unmarshal([]byte(c.want), &want) != nil || !reflect.DeepEqual(got, want) || bytes.ContainsAny(b, "\r\n") {
			t.Fatalf("%s, want %s", b, c.want)
		}
	}
}

func TestSSEKeepalive(t *testing.T) {
	e := setup(t, map[string]any{"live.heartbeat.interval": 500}, nil)
	resp, r := e.openStream(t, "topic=env.a&format=sse", ContentTypeProtobuf) // ?format wins over Accept
	defer func() { _ = resp.Body.Close() }()
	r.next() // hello
	if ev := r.next(); ev.name != ":" {
		t.Fatalf("want a ping comment, got %+v", ev)
	}
}

func TestStreamErrors(t *testing.T) {
	e := setup(t, nil, nil)
	for _, c := range []struct {
		query, user string
		status      int
	}{
		{"topic=env.a", "", 401},
		{"", "u1", 400},
		{"topic=env.a&fromSeq=x", "u1", 400},
		{"topic=env.secret&topic=nope", "u1", 403},
	} {
		req, _ := http.NewRequest("GET", e.srv.URL+"/v1/live/stream?"+c.query, nil)
		if c.user != "" {
			req.Header.Set("X-User", c.user)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var p map[string]any
		_ = json.NewDecoder(res.Body).Decode(&p)
		_ = res.Body.Close()
		if res.StatusCode != c.status || res.Header.Get("Content-Type") != "application/problem+json" ||
			p["status"] != float64(c.status) || p["title"] == "" || p["detail"] == "" {
			t.Fatalf("%q: %d %v", c.query, res.StatusCode, p)
		}
		if c.status == 403 && len(p["denied"].([]any)) != 2 {
			t.Fatalf("denied %v", p["denied"])
		}
	}
}

func readFrame(t *testing.T, r io.Reader) *livev1.ServerFrame {
	t.Helper()
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, binary.BigEndian.Uint32(hdr[:]))
	if _, err := io.ReadFull(r, b); err != nil {
		t.Fatal(err)
	}
	var f livev1.ServerFrame
	if err := proto.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	return &f
}

func TestProtobufStream(t *testing.T) {
	e := setup(t, map[string]any{"live.heartbeat.interval": 500}, nil)
	before := e.publish("env.a", 0)
	seq := e.publish("env.a", "x")
	resp, _ := e.openStream(t, "topic=env.a&topic=env.secret&fromSeq="+strconv.FormatUint(before, 10), ContentTypeProtobuf)
	defer func() { _ = resp.Body.Close() }()
	if resp.Header.Get("Content-Type") != ContentTypeProtobuf {
		t.Fatalf("content type %q", resp.Header.Get("Content-Type"))
	}
	body := bufio.NewReader(resp.Body)
	if h := readFrame(t, body).GetHello(); h == nil || h.HeadSeq != seq {
		t.Fatalf("hello %+v", h)
	}
	if a := readFrame(t, body).GetAck(); a == nil || !slices.Equal(a.Denied, []string{"env.secret"}) {
		t.Fatalf("ack %+v", a)
	}
	if b := readFrame(t, body).GetBatch(); len(b.GetEvents()) != 1 || b.Events[0].Seq != seq {
		t.Fatalf("replayed batch %+v", b)
	}
	if b := readFrame(t, body).GetBatch(); b == nil || len(b.Events) != 0 {
		t.Fatalf("want an empty keepalive batch, got %+v", b)
	}
}

// After everything closes, no goroutine of the hub is left behind.
func TestNoGoroutineLeaks(t *testing.T) {
	base := runtime.NumGoroutine()
	t.Run("work", func(t *testing.T) {
		p := &countingProducer{}
		e := setup(t, nil, func(o *Options) { o.Producers = []Producer{p} })
		w := e.dial("u1")
		w.sub(1, 0, "env.a", "env.a.metrics", "user")
		e.publish("env.a", 1)
		w.events(1)
		resp, r := e.openStream(t, "topic=env.a", "")
		r.next()
		_ = resp.Body.Close()
		_ = e.dial("u2").c.CloseNow()
	})
	deadline := time.Now().Add(wait)
	for runtime.NumGoroutine() > base {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			t.Fatalf("%d goroutines, started with %d:\n%s", runtime.NumGoroutine(), base, buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(10 * time.Millisecond)
	}
}
