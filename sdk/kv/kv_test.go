package kv

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type rec struct {
	Method, Path, RawPath, Query string
	Header                       http.Header
	Body                         []byte
}

type fake struct {
	mu    sync.Mutex
	calls []rec
	srv   *httptest.Server
}

const base = "/v1/data/kv/s1"

func newFake(t *testing.T, h func(w http.ResponseWriter, r *http.Request, body []byte), opts ...Option) (*fake, *Client) {
	f := &fake{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.calls = append(f.calls, rec{r.Method, strings.TrimPrefix(r.URL.Path, base), r.URL.EscapedPath(), r.URL.RawQuery, r.Header.Clone(), b})
		f.mu.Unlock()
		h(w, r, b)
	}))
	t.Cleanup(f.srv.Close)
	c, err := New(f.srv.URL+base+"/", "kdt_test", append([]Option{WithBackoff(time.Millisecond, 2*time.Millisecond)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return f, c
}

func (f *fake) all() []rec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]rec(nil), f.calls...)
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func problem(w http.ResponseWriter, status int, code string, extra map[string]any) {
	m := map[string]any{"status": status, "code": code, "title": "t " + code, "detail": "d " + code}
	for k, v := range extra {
		m[k] = v
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(m)
}

// drop closes the connection without an answer, after the request was read in full.
func drop(w http.ResponseWriter) {
	conn, _, _ := w.(http.Hijacker).Hijack()
	_ = conn.Close()
}

var ctx = context.Background()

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
		if c.Kind != "kv" {
			continue
		}
		n++
		if u, tk := EnvNames(c.Name); u != c.URL || tk != c.Token {
			t.Errorf("EnvNames(%q) = %s, %s; want %s, %s", c.Name, u, tk, c.URL, c.Token)
		}
	}
	if n == 0 {
		t.Fatal("no kv cases in sdk/envnames.json")
	}
}

func TestFromEnv(t *testing.T) {
	_, err := FromEnv("sessions")
	if err == nil || !strings.Contains(err.Error(), "SESSIONS_KV_URL") || !strings.Contains(err.Error(), "redeploy") {
		t.Fatalf("%v", err)
	}
	t.Setenv("SESSIONS_KV_URL", "http://x/kv/")
	if _, err = FromEnv("sessions"); err == nil || !strings.Contains(err.Error(), "SESSIONS_KV_TOKEN") {
		t.Fatalf("%v", err)
	}
	t.Setenv("SESSIONS_KV_TOKEN", "kdt_a")
	c, err := FromEnv("sessions_kv")
	if err != nil || c.url != "http://x/kv" {
		t.Fatal(c, err)
	}
}

func TestPutGet(t *testing.T) {
	f, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		switch r.Method {
		case http.MethodPut:
			reply(w, 200, map[string]any{"version": 9, "expiresAt": 5000})
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"9"`)
			w.Header().Set("Kild-Version", "9")
			w.Header().Set("Kild-Expires-At", "5000")
			_, _ = w.Write([]byte(`{"n":1}`))
		}
	})
	res, err := c.Put(ctx, "k", map[string]int{"n": 1}, PutOptions{TTL: 1500 * time.Millisecond, IfVersion: 3, KeepTTL: true})
	if err != nil || res.Version != 9 || res.ExpiresAt.UnixMilli() != 5000 {
		t.Fatal(res, err)
	}
	p := f.all()[0]
	if p.Path != "/keys/k" || p.Query != "ttl=2" || string(p.Body) != `{"n":1}` || p.Header.Get("Authorization") != "Bearer kdt_test" {
		t.Fatalf("%+v", p)
	}
	for k, v := range map[string]string{"Content-Type": "application/json", "If-Match": `"3"`, "Kild-Keep-Ttl": "1", "If-None-Match": ""} {
		if p.Header.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, p.Header.Get(k), v)
		}
	}
	if _, err := c.Put(ctx, "k", []byte{0, 1}, PutOptions{IfAbsent: true}); err != nil {
		t.Fatal(err)
	}
	if h := f.all()[1].Header; h.Get("If-None-Match") != "*" || h.Get("Content-Type") != "application/octet-stream" || f.all()[1].Query != "" {
		t.Errorf("%v %q", h, f.all()[1].Query)
	}
	var v struct{ N int }
	e, err := c.GetJSON(ctx, "k", &v)
	if err != nil || v.N != 1 || e.Version != 9 || e.ExpiresAt.UnixMilli() != 5000 || e.ContentType != "application/json" {
		t.Fatal(e, v, err)
	}
	if _, err := c.Put(ctx, "k", "x", PutOptions{IfAbsent: true, IfVersion: 1}); err == nil {
		t.Error("IfAbsent with IfVersion must fail")
	}
	if _, err := c.Put(ctx, "k", "x", PutOptions{TTL: -time.Second}); err == nil {
		t.Error("negative ttl must fail")
	}
}

func TestNotFound(t *testing.T) {
	_, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) { problem(w, 404, "not_found", nil) })
	_, err := c.Get(ctx, "gone")
	var e *Error
	if !errors.Is(err, ErrNotFound) || !errors.As(err, &e) || e.Detail != "d not_found" {
		t.Fatal(err)
	}
	if _, err := c.Expire(ctx, "gone", 0); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestNotFoundNeedsTheCode(t *testing.T) {
	_, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) { http.Error(w, "no such page", 404) })
	if _, err := c.Get(ctx, "k"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("a plain 404 (wrong url) must not look like a missing key: %v", err)
	}
}

// Edge: a key with spaces, %, #, ?, unicode and slashes reaches the server intact, "/" stays literal.
func TestKeyEncodingRoundTrip(t *testing.T) {
	f, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) { _, _ = w.Write(nil) })
	keys := []string{"a b", "100%", "x#y", "q?z=1&b", "ünï/cødé ✓", "dir/sub key/+plus", "semi;colon"}
	for _, k := range keys {
		if _, err := c.Get(ctx, k); err != nil {
			t.Fatal(k, err)
		}
	}
	for i, got := range f.all() {
		if got.Path != "/keys/"+keys[i] {
			t.Errorf("key %q arrived as %q", keys[i], got.Path)
		}
		if strings.Count(got.RawPath, "/") != strings.Count(base+"/keys/"+keys[i], "/") || got.Query != "" {
			t.Errorf("key %q: raw path %q query %q", keys[i], got.RawPath, got.Query)
		}
	}
}

func TestVersionMismatch(t *testing.T) {
	f, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		problem(w, 412, "version_mismatch", map[string]any{"currentVersion": 7})
	})
	_, err := c.Put(ctx, "k", "v", PutOptions{IfVersion: 3})
	var e *Error
	if !errors.As(err, &e) || e.Code != "version_mismatch" || e.CurrentVersion != 7 || e.Index != -1 || !errors.Is(err, ErrVersionMismatch) {
		t.Fatal(err)
	}
	if _, err := c.Delete(ctx, "k", DeleteOptions{IfVersion: 3}); !errors.Is(err, ErrVersionMismatch) || f.all()[1].Header.Get("If-Match") != `"3"` {
		t.Fatal(err)
	}
	if len(f.all()) != 2 {
		t.Fatalf("412 must not be retried: %d calls", len(f.all()))
	}
}

func TestDeleteNamespace(t *testing.T) {
	f, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) { reply(w, 200, map[string]any{"deleted": true}) })
	ok, err := c.Namespace("tenant 1").Delete(ctx, "k", DeleteOptions{})
	if err != nil || !ok || f.all()[0].Method != http.MethodDelete || f.all()[0].Query != "ns=tenant+1" {
		t.Fatal(ok, err, f.all())
	}
	if c.ns != "" {
		t.Error("Namespace must not change the parent client")
	}
}

func TestRetries(t *testing.T) {
	var n atomic.Int32
	f, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		switch n.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "0")
			problem(w, 429, "rate_limited", nil)
		case 2:
			problem(w, 503, "store_unavailable", nil)
		case 3:
			drop(w)
		default:
			_, _ = w.Write([]byte("v"))
		}
	})
	e, err := c.Get(ctx, "k")
	if err != nil || e.Text() != "v" || len(f.all()) < 4 {
		t.Fatal(e, err, len(f.all()))
	}
	_, c0 := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) { problem(w, 503, "store_unavailable", nil) }, WithRetries(0))
	if _, err := c0.Get(ctx, "k"); err == nil {
		t.Fatal("want the 503")
	}
}

// Edge: Incr is never repeated once the server may have applied it; only a 429 or an unsent request retries.
func TestIncrRetriesOnlyWhenSafe(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first func(w http.ResponseWriter)
		calls int
		ok    bool
	}{
		{"429 retried", func(w http.ResponseWriter) { problem(w, 429, "rate_limited", nil) }, 2, true},
		{"503 not retried", func(w http.ResponseWriter) { problem(w, 503, "store_unavailable", nil) }, 1, false},
		{"dropped after send not retried", drop, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var n atomic.Int32
			f, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
				if n.Add(1) == 1 {
					tc.first(w)
					return
				}
				reply(w, 200, map[string]any{"value": 5, "version": 2})
			})
			r, err := c.Incr(ctx, "hits", 5, IncrOptions{TTL: time.Minute})
			if (err == nil) != tc.ok || len(f.all()) != tc.calls {
				t.Fatalf("err=%v calls=%d", err, len(f.all()))
			}
			if tc.ok && (r.Value != 5 || r.Version != 2 || string(f.all()[0].Body) != `{"delta":5,"ttl":60}`) {
				t.Fatalf("%+v %s", r, f.all()[0].Body)
			}
		})
	}
}

type countRT struct{ n atomic.Int32 }

func (c *countRT) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return http.DefaultTransport.RoundTrip(r)
}

// Edge: a request that never left (connection refused) is safe to retry, even for Incr and Bulk.
func TestUnsentIsRetried(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	u := srv.URL
	srv.Close()
	rt := &countRT{}
	c, _ := New(u, "kdt", WithHTTPClient(&http.Client{Transport: rt}), WithRetries(2), WithBackoff(time.Millisecond, time.Millisecond))
	_, err := c.Incr(ctx, "k", 1, IncrOptions{})
	if err == nil || rt.n.Load() != 3 || !strings.Contains(err.Error(), "before it was sent") {
		t.Fatalf("err=%v attempts=%d", err, rt.n.Load())
	}
}

func TestIncrNotANumber(t *testing.T) {
	_, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) { problem(w, 409, "not_a_number", nil) })
	_, err := c.Incr(ctx, "k", 1, IncrOptions{})
	var e *Error
	if !errors.As(err, &e) || e.Status != 409 || e.Code != "not_a_number" {
		t.Fatal(err)
	}
}

func TestListAndKeys(t *testing.T) {
	f, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		switch r.URL.Query().Get("cursor") {
		case "":
			reply(w, 200, map[string]any{"keys": []map[string]any{
				{"key": "a", "version": 1, "size": 7, "contentType": "application/json", "value": map[string]int{"n": 1}},
				{"key": "b", "version": 2, "expiresAt": 9000, "contentType": "text/plain", "text": "hi"},
			}, "cursor": "c1"})
		case "c1":
			reply(w, 200, map[string]any{"keys": []map[string]any{
				{"key": "c", "version": 3, "contentType": "application/octet-stream", "data": base64.StdEncoding.EncodeToString([]byte{0xff})},
			}})
		}
	})
	var got []string
	for k, err := range c.Keys(ctx, ListOptions{Prefix: "a%_", Limit: 2, Values: true}) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%s=%s@%d", k.Key, k.Value, k.Version))
		if k.Key == "b" && k.ExpiresAt.UnixMilli() != 9000 {
			t.Error(k)
		}
	}
	if strings.Join(got, ",") != `a={"n":1}@1,b=hi@2,c=`+"\xff"+`@3` {
		t.Fatal(got)
	}
	if q := f.all()[0].Query; q != "limit=2&prefix=a%25_&values=1" {
		t.Errorf("query %q", q)
	}
	if len(f.all()) != 2 {
		t.Errorf("the iterator must stop on an empty cursor: %d calls", len(f.all()))
	}
}

func TestKeysStopsOnRepeatedCursor(t *testing.T) {
	_, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		reply(w, 200, map[string]any{"keys": []map[string]any{}, "cursor": "same"})
	})
	var last error
	n := 0
	for _, err := range c.Keys(ctx, ListOptions{}) {
		last = err
		if n++; n > 5 {
			t.Fatal("looping")
		}
	}
	if last == nil || !strings.Contains(last.Error(), "same cursor") {
		t.Fatal(last)
	}
}

func TestBulkGet(t *testing.T) {
	f, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		reply(w, 200, map[string]any{"entries": []map[string]any{
			{"key": "a", "found": true, "version": 4, "contentType": "text/plain", "text": "x"},
			{"key": "b", "found": false},
		}})
	})
	es, err := c.BulkGet(ctx, "a", "b")
	if err != nil || len(es) != 2 || es[0].Text() != "x" || es[0].Version != 4 || es[1] != nil {
		t.Fatal(es, err)
	}
	if got := f.all()[0]; got.Path != "/bulk/get" || string(got.Body) != `{"keys":["a","b"]}` {
		t.Fatal(got)
	}
}

func TestBulk(t *testing.T) {
	var n atomic.Int32
	f, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		if n.Add(1) == 1 {
			reply(w, 200, map[string]any{"versions": []int{5, 6, 7}})
			return
		}
		problem(w, 412, "version_mismatch", map[string]any{"index": 1, "currentVersion": 4})
	})
	vs, err := c.Bulk(ctx,
		PutOp("a", map[string]int{"n": 1}, PutOptions{TTL: 10 * time.Second, IfAbsent: true}),
		PutOp("b", []byte{1}, PutOptions{IfVersion: 2}),
		DeleteOp("c", 0),
	)
	if err != nil || len(vs) != 3 || vs[2] != 7 {
		t.Fatal(vs, err)
	}
	var req struct{ Ops []map[string]any }
	_ = json.Unmarshal(f.all()[0].Body, &req)
	want := []string{
		`{"contentType":"application/json","ifAbsent":true,"key":"a","op":"put","ttl":10,"value":{"n":1}}`,
		`{"contentType":"application/octet-stream","data":"AQ==","ifVersion":2,"key":"b","op":"put"}`,
		`{"key":"c","op":"delete"}`,
	}
	for i, op := range req.Ops {
		if b, _ := json.Marshal(op); string(b) != want[i] {
			t.Errorf("op %d = %s, want %s", i, b, want[i])
		}
	}
	_, err = c.Bulk(ctx, DeleteOp("a", 3), DeleteOp("b", 3))
	var e *Error
	if !errors.As(err, &e) || e.Index != 1 || e.CurrentVersion != 4 || !errors.Is(err, ErrVersionMismatch) {
		t.Fatal(err)
	}
	if _, err := c.Bulk(ctx, PutOp("x", "y", PutOptions{KeepTTL: true})); err == nil {
		t.Error("KeepTTL in a bulk must fail")
	}
}

func TestExpireStats(t *testing.T) {
	f, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		if r.URL.Path == base {
			reply(w, 200, map[string]any{"keys": 3, "sizeBytes": 40, "version": 12})
			return
		}
		reply(w, 200, map[string]any{"version": 8, "expiresAt": 0})
	})
	r, err := c.Expire(ctx, "k", 0)
	if err != nil || r.Version != 8 || !r.ExpiresAt.IsZero() || string(f.all()[0].Body) != `{"ttl":0}` || f.all()[0].Path != "/expire/k" {
		t.Fatal(r, err, f.all())
	}
	s, err := c.Stats(ctx)
	if err != nil || s != (Stats{Keys: 3, SizeBytes: 40, Version: 12}) {
		t.Fatal(s, err)
	}
}

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// sse writes an event-stream answer and flushes it.
func sse(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, body)
	w.(http.Flusher).Flush()
}

// Edge: a reconnect resumes from the last delivered event; an event cut before its blank line is not
// counted as delivered, so it comes again.
func TestWatchResumes(t *testing.T) {
	var n atomic.Int32
	f, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		switch n.Add(1) {
		case 1:
			sse(w, ": ping\r\n\r\nid: 5\r\nevent: put\r\ndata: {\"key\":\"a\",\"ns\":\"\",\r\ndata: \"version\":5,\"expiresAt\":7000}\r\n\r\nid: 6\nevent: delete\ndata: {\"key\":\"b\",\"version\":6}\n")
		case 2:
			sse(w, "retry: 1\nid: 6\nevent: delete\ndata: {\"key\":\"b\",\"version\":6}\n\nid: 7\revent: resync\rdata: {}\r\r")
		default:
			t.Error("no connection after a resync")
		}
	})
	var got []string
	var errs []error
	for ev, err := range c.Watch(ctx, WatchOptions{Prefix: "p/", Since: 4, OnError: func(e error) { errs = append(errs, e) }}) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%s %s %d %d", ev.Type, ev.Key, ev.Version, ms(ev.ExpiresAt)))
	}
	if strings.Join(got, "|") != "put a 5 7000|delete b 6 0|resync  7 0" {
		t.Fatal(got)
	}
	calls := f.all()
	if calls[0].Query != "prefix=p%2F&since=4" || calls[0].Header.Get("Last-Event-ID") != "" || calls[0].Header.Get("Accept") != "text/event-stream" {
		t.Errorf("first %+v", calls[0])
	}
	if calls[1].Query != "prefix=p%2F" || calls[1].Header.Get("Last-Event-ID") != "5" {
		t.Errorf("resume %+v", calls[1])
	}
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "after version 5") {
		t.Errorf("%v", errs)
	}
}

// Edge: a silent connection (no ping) is dropped after the idle time and resumed.
func TestWatchIdleReconnects(t *testing.T) {
	var n atomic.Int32
	_, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		if n.Add(1) == 1 {
			sse(w, "")
			<-r.Context().Done()
			return
		}
		sse(w, "id: 3\nevent: resync\n\n")
	}, WithWatchIdle(50*time.Millisecond))
	var errs []error
	var got []Event
	for ev, err := range c.Watch(ctx, WatchOptions{Since: 2, OnError: func(e error) { errs = append(errs, e) }}) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, ev)
	}
	if len(got) != 1 || got[0].Type != EventResync || got[0].Version != 3 || len(errs) != 1 || !strings.Contains(errs[0].Error(), "no data for") {
		t.Fatal(got, errs)
	}
}

func TestWatchTooOldAndStart(t *testing.T) {
	f, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		if r.URL.Path == base {
			reply(w, 200, map[string]any{"keys": 0, "sizeBytes": 0, "version": 41})
			return
		}
		problem(w, 410, "too_old", nil)
	})
	var last error
	n := 0
	for _, err := range c.Namespace("t").Watch(ctx, WatchOptions{}) {
		last, n = err, n+1
	}
	if n != 1 || !errors.Is(last, ErrTooOld) {
		t.Fatal(n, last)
	}
	if q := f.all()[1].Query; q != "ns=t&since=41" {
		t.Errorf("a watch from now must start at the store version: %q", q)
	}
}

func TestWatchRetriesUnavailable(t *testing.T) {
	var n atomic.Int32
	_, c := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		if n.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			problem(w, 503, "store_unavailable", nil)
			return
		}
		sse(w, "id: 9\nevent: clear\ndata: {\"ns\":\"\",\"version\":9}\n\n")
	})
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for ev, err := range c.Watch(ctx, WatchOptions{Since: 1}) {
		if err != nil || ev.Type != EventClear || ev.Version != 9 {
			t.Fatal(ev, err)
		}
		break
	}
	_, c2 := newFake(t, func(w http.ResponseWriter, r *http.Request, b []byte) { problem(w, 501, "no_watch", nil) })
	for _, err := range c2.Watch(ctx, WatchOptions{Since: 1}) {
		var e *Error
		if !errors.As(err, &e) || e.Code != "no_watch" {
			t.Fatal(err)
		}
	}
}
