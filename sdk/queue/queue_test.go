package queue

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type call struct {
	Method, Path string
	Header       http.Header
	Body         []byte
}

type fake struct {
	mu    sync.Mutex
	calls []call
	srv   *httptest.Server
	h     func(w http.ResponseWriter, r *http.Request, body []byte)
}

func newFake(t *testing.T, h func(w http.ResponseWriter, r *http.Request, body []byte)) (*fake, *Client) {
	f := &fake{h: h}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.calls = append(f.calls, call{r.Method, r.URL.Path, r.Header.Clone(), b})
		f.mu.Unlock()
		f.h(w, r, b)
	}))
	t.Cleanup(f.srv.Close)
	c, err := New(f.srv.URL+"/v1/data/queues/q1/", "kdt_test")
	if err != nil {
		t.Fatal(err)
	}
	return f, c
}

func (f *fake) all() []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]call(nil), f.calls...)
}

func (f *fake) count(path string) int {
	n := 0
	for _, c := range f.all() {
		if strings.HasSuffix(c.Path, path) {
			n++
		}
	}
	return n
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func problem(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "code": code, "title": "t " + code, "detail": "d " + code})
}

func TestPublishHeaders(t *testing.T) {
	f, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		reply(w, 201, map[string]any{"id": "msg_1", "duplicate": r.Header.Get("Kild-Dedup-Id") == "d"})
	})
	ctx := context.Background()
	res, err := c.Publish(ctx, []byte{0, 1, 2}, PublishOptions{Group: "g", DedupID: "d", Delay: 1500 * time.Millisecond, MaxAttempts: 3})
	if err != nil || res.ID != "msg_1" || !res.Duplicate {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	got := f.all()[0]
	if got.Path != "/v1/data/queues/q1/messages" || got.Header.Get("Authorization") != "Bearer kdt_test" {
		t.Fatalf("path/auth %s %v", got.Path, got.Header)
	}
	for k, v := range map[string]string{"Content-Type": "application/octet-stream", "Kild-Group": "g", "Kild-Dedup-Id": "d", "Kild-Delay": "1500", "Kild-Max-Attempts": "3"} {
		if got.Header.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, got.Header.Get(k), v)
		}
	}
	if string(got.Body) != "\x00\x01\x02" {
		t.Errorf("body %q", got.Body)
	}
	if _, err := c.Publish(ctx, map[string]int{"a": 1}, PublishOptions{}); err != nil {
		t.Fatal(err)
	}
	j := f.all()[1]
	if j.Header.Get("Content-Type") != "application/json" || string(j.Body) != `{"a":1}` || j.Header.Get("Kild-Group") != "" {
		t.Errorf("json publish: %v %q", j.Header, j.Body)
	}
}

func TestPublishBatch(t *testing.T) {
	f, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		reply(w, 201, map[string]any{"ids": []string{"a", "b", "c"}, "duplicate": []bool{false, true, false}})
	})
	res, err := c.PublishBatch(context.Background(), []Outgoing{
		{Body: map[string]int{"n": 1}, PublishOptions: PublishOptions{Group: "g"}},
		{Body: []byte("raw"), PublishOptions: PublishOptions{Delay: time.Second}},
		{Body: "hi"},
	})
	if err != nil || len(res) != 3 || !res[1].Duplicate || res[2].ID != "c" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	var req struct{ Messages []map[string]any }
	_ = json.Unmarshal(f.all()[0].Body, &req)
	if req.Messages[0]["body"].(map[string]any)["n"] != float64(1) || req.Messages[0]["group"] != "g" {
		t.Errorf("m0 %v", req.Messages[0])
	}
	if req.Messages[1]["data"] != base64.StdEncoding.EncodeToString([]byte("raw")) || req.Messages[1]["delayMs"] != float64(1000) {
		t.Errorf("m1 %v", req.Messages[1])
	}
	if req.Messages[2]["contentType"] != "text/plain; charset=utf-8" {
		t.Errorf("m2 %v", req.Messages[2])
	}
}

func TestPullDecode(t *testing.T) {
	f, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		reply(w, 200, map[string]any{"messages": []map[string]any{
			{"id": "m1", "receipt": "r1", "body": map[string]int{"x": 1}, "contentType": "application/json", "attempts": 1, "maxAttempts": 5, "createdAt": 1000, "visibleUntil": 31000},
			{"id": "m2", "receipt": "r2", "data": base64.StdEncoding.EncodeToString([]byte{0xff, 0, 1}), "contentType": "application/octet-stream", "group": "g"},
		}})
	})
	msgs, err := c.Pull(context.Background(), PullOptions{Max: 2, Visibility: 30 * time.Second, Wait: 5 * time.Second})
	if err != nil || len(msgs) != 2 {
		t.Fatal(msgs, err)
	}
	var v struct{ X int }
	if err := msgs[0].JSON(&v); err != nil || v.X != 1 || msgs[0].Receipt != "r1" || msgs[0].Attempts != 1 || msgs[0].VisibleUntil.UnixMilli() != 31000 {
		t.Errorf("m0 %+v %v", msgs[0], v)
	}
	if string(msgs[1].Data) != "\xff\x00\x01" || msgs[1].Group != "g" {
		t.Errorf("m1 %+v", msgs[1])
	}
	var req map[string]float64
	_ = json.Unmarshal(f.all()[0].Body, &req)
	if req["max"] != 2 || req["visibilityMs"] != 30000 || req["waitMs"] != 5000 {
		t.Errorf("req %v", req)
	}
}

func TestAckStaleIsNotAnError(t *testing.T) {
	_, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(409)
		_, _ = w.Write([]byte(`{"status":409,"code":"stale_receipt","title":"t","detail":"d","results":["acked","gone","stale"]}`))
	})
	res, err := c.Ack(context.Background(), "a", "b", "c")
	if err != nil || len(res) != 3 || res[2] != AckStale || !res[1].Done() || res[2].Done() {
		t.Fatalf("res=%v err=%v", res, err)
	}
}

func TestNackExtendConflictThrown(t *testing.T) {
	_, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		w.Header().Set("Retry-After", "2")
		problem(w, 409, "stale_receipt")
	})
	_, err := c.Nack(context.Background(), "r", NackOptions{Error: "x"})
	var e *Error
	if !errors.As(err, &e) || e.Status != 409 || e.Code != "stale_receipt" || e.Title != "t stale_receipt" || e.Detail != "d stale_receipt" || e.RetryAfter != 2*time.Second || !IsStale(err) {
		t.Fatalf("nack err=%#v", err)
	}
	if _, err := c.Extend(context.Background(), "r", time.Second); !IsStale(err) {
		t.Fatalf("extend err=%v", err)
	}
}

func TestNackExtendStats(t *testing.T) {
	f, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/nack"):
			reply(w, 200, map[string]bool{"dead": true, "gone": false})
		case strings.HasSuffix(r.URL.Path, "/extend"):
			reply(w, 200, map[string]int64{"visibleUntil": 5000})
		default:
			reply(w, 200, map[string]int{"ready": 3, "inflight": 2, "dead": 1, "delayed": 4, "oldestReadyMs": 99})
		}
	})
	ctx := context.Background()
	d := 3 * time.Second
	n, err := c.Nack(ctx, "r", NackOptions{Delay: &d, Error: "boom"})
	if err != nil || !n.Dead {
		t.Fatal(n, err)
	}
	if !strings.Contains(string(f.all()[0].Body), `"delayMs":3000`) {
		t.Errorf("nack body %s", f.all()[0].Body)
	}
	if u, err := c.Extend(ctx, "r", time.Minute); err != nil || u.UnixMilli() != 5000 {
		t.Fatal(u, err)
	}
	s, err := c.Stats(ctx)
	if err != nil || s.Ready != 3 || s.OldestReadyMs != 99 || f.all()[2].Method != "GET" || f.all()[2].Path != "/v1/data/queues/q1" {
		t.Fatalf("%+v %v %v", s, err, f.all()[2])
	}
}

func TestNonJSONError(t *testing.T) {
	_, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		w.WriteHeader(502)
		_, _ = w.Write([]byte("bad gateway"))
	})
	_, err := c.Stats(context.Background())
	var e *Error
	if !errors.As(err, &e) || e.Status != 502 || e.Detail != "bad gateway" {
		t.Fatalf("%v", err)
	}
}

// TestEnvNamesShared checks the rule against the vectors the web app and every SDK share (D272).
func TestEnvNamesShared(t *testing.T) {
	raw, err := os.ReadFile("../envnames.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Cases []struct{ Kind, Name, URL, Token string }
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, c := range v.Cases {
		if c.Kind != "queue" {
			continue
		}
		n++
		if u, tk := EnvNames(c.Name); u != c.URL || tk != c.Token {
			t.Errorf("EnvNames(%q) = %s, %s; want %s, %s", c.Name, u, tk, c.URL, c.Token)
		}
	}
	if n == 0 {
		t.Fatal("no queue cases in sdk/envnames.json")
	}
}

func TestFromEnv(t *testing.T) {
	if u, tk := EnvNames("my-orders.v2"); u != "MY_ORDERS_V2_QUEUE_URL" || tk != "MY_ORDERS_V2_QUEUE_TOKEN" {
		t.Fatal(u, tk)
	}
	_, err := FromEnv("orders")
	if err == nil || !strings.Contains(err.Error(), "ORDERS_QUEUE_URL") || !strings.Contains(err.Error(), "redeploy") {
		t.Fatalf("%v", err)
	}
	t.Setenv("ORDERS_QUEUE_URL", "http://x/q/")
	if _, err = FromEnv("orders"); err == nil || !strings.Contains(err.Error(), "ORDERS_QUEUE_TOKEN") {
		t.Fatalf("%v", err)
	}
	t.Setenv("ORDERS_QUEUE_TOKEN", "kdt_a")
	c, err := FromEnv("orders")
	if err != nil || c.url != "http://x/q" {
		t.Fatal(c, err)
	}
	if _, err = FromEnv(""); err == nil || !strings.Contains(err.Error(), "QUEUE_URL is not set") {
		t.Fatalf("%v", err)
	}
}

// consumeServer hands out the given messages once, then empty pulls (after a short pause, like a long poll).
func consumeServer(t *testing.T, msgs []map[string]any, first func(w http.ResponseWriter) bool) (*fake, *Client) {
	var once sync.Once
	return newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/pull"):
			if first != nil && first(w) {
				return
			}
			given := false
			once.Do(func() { given = true })
			if given {
				reply(w, 200, map[string]any{"messages": msgs})
				return
			}
			time.Sleep(20 * time.Millisecond)
			reply(w, 200, map[string]any{"messages": []any{}})
		case strings.HasSuffix(r.URL.Path, "/ack"):
			reply(w, 200, map[string]any{"results": []string{"acked"}})
		default:
			reply(w, 200, map[string]any{"dead": false, "gone": false})
		}
	})
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting")
}

func TestConsumeAcksAndNacks(t *testing.T) {
	f, c := consumeServer(t, []map[string]any{
		{"id": "m1", "receipt": "r1", "body": 1, "contentType": "application/json"},
		{"id": "m2", "receipt": "r2", "body": 2, "contentType": "application/json"},
	}, nil)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- c.Consume(ctx, func(ctx context.Context, m *Message) error {
			if m.ID == "m2" {
				return errors.New("boom")
			}
			return nil
		}, ConsumeOptions{Concurrency: 2, Wait: 50 * time.Millisecond})
	}()
	waitFor(t, func() bool { return f.count("/ack") == 1 && f.count("/nack") == 1 })
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, cl := range f.all() {
		switch {
		case strings.HasSuffix(cl.Path, "/ack") && !strings.Contains(string(cl.Body), `"r1"`):
			t.Errorf("ack body %s", cl.Body)
		case strings.HasSuffix(cl.Path, "/nack") && (!strings.Contains(string(cl.Body), `"r2"`) || !strings.Contains(string(cl.Body), `"error":"boom"`)):
			t.Errorf("nack body %s", cl.Body)
		case strings.HasSuffix(cl.Path, "/pull"):
			if !strings.Contains(string(cl.Body), `"visibilityMs":30000`) {
				t.Errorf("pull body %s", cl.Body)
			}
		}
	}
}

func TestConsumeRetryAfter(t *testing.T) {
	var times []time.Time
	var mu sync.Mutex
	f, c := consumeServer(t, nil, func(w http.ResponseWriter) bool {
		mu.Lock()
		defer mu.Unlock()
		times = append(times, time.Now())
		if len(times) == 1 {
			w.Header().Set("Retry-After", "1")
			problem(w, 429, "rate_limited")
			return true
		}
		return false
	})
	ctx, stop := context.WithCancel(context.Background())
	var errs []error
	var emu sync.Mutex
	done := make(chan error, 1)
	go func() {
		done <- c.Consume(ctx, func(context.Context, *Message) error { return nil },
			ConsumeOptions{Wait: 10 * time.Millisecond, OnError: func(e error) { emu.Lock(); errs = append(errs, e); emu.Unlock() }})
	}()
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(times) >= 2 })
	stop()
	if err := <-done; err != nil {
		t.Errorf("consume after stop: %v", err)
	}
	mu.Lock() // a pull still in flight at stop may append
	gap := times[1].Sub(times[0])
	mu.Unlock()
	if gap < 950*time.Millisecond {
		t.Errorf("second pull came after %s, Retry-After was 1s", gap)
	}
	emu.Lock()
	if len(errs) != 1 {
		t.Errorf("errs %v", errs)
	}
	emu.Unlock()
	_ = f
}

func TestConsumeFatalOnBadToken(t *testing.T) {
	_, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) { problem(w, 401, "token_invalid") })
	err := c.Consume(context.Background(), func(context.Context, *Message) error { return nil }, ConsumeOptions{})
	if err == nil || !strings.Contains(err.Error(), "token_invalid") {
		t.Fatalf("%v", err)
	}
}

func TestConsumeExtendsLease(t *testing.T) {
	f, c := consumeServer(t, []map[string]any{{"id": "m1", "receipt": "r1", "body": 1, "contentType": "application/json"}}, nil)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- c.Consume(ctx, func(ctx context.Context, m *Message) error {
			time.Sleep(250 * time.Millisecond)
			return nil
		}, ConsumeOptions{Wait: 20 * time.Millisecond, Visibility: 100 * time.Millisecond, ExtendInterval: 50 * time.Millisecond})
	}()
	waitFor(t, func() bool { return f.count("/ack") == 1 })
	stop()
	if err := <-done; err != nil {
		t.Errorf("consume after stop: %v", err)
	}
	if n := f.count("/extend"); n < 2 {
		t.Errorf("extend calls = %d", n)
	}
}
