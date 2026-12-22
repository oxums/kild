package functions

// Streamed HTTP triggers (stream.go), against an HTTP/2 endpoint that checks
// signatures as f/wasm does. What is pinned:
//
//   - the answer's start reaches the client while the function runs, and request bytes the function while the client still sends
//   - path, query, Host and headers arrive; Kild's cookies, credentials and x-kild-* do not; the runner's own headers do not leave
//   - on Kild's origin the answer is sandboxed; Content-Length, HEAD and 204 pass
//   - the runner restarted (another key, or not listening), or lost the function: sent again once, the body whole, run once
//   - a body too long to keep: 503, and never half a body to the function
//   - too long for HTTP/2: refused before it is sent, since the runner would reset the stream
//   - refused, timed out, trapped: a problem that says why, one invocation, its log lines
//   - an answer that breaks off: the client sees a broken connection, not a short answer
//   - the client leaves: the function's call ends, and it is no failure
//   - a body over the limit, said up front or found out later: 413
//   - switched off, or a runner that cannot: whole messages through Invoke

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/sdk/go/fnstream"
)

func (r *compRunner) GetStreamEndpoint(context.Context, *connect.Request[functionv1.GetStreamEndpointRequest]) (*connect.Response[functionv1.GetStreamEndpointResponse], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked++
	return connect.NewResponse(&functionv1.GetStreamEndpointResponse{Endpoint: r.ep}), nil
}

func (r *compRunner) Logs(_ context.Context, req *connect.Request[functionv1.LogsRequest]) (*connect.Response[functionv1.LogsResponse], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return connect.NewResponse(&functionv1.LogsResponse{Lines: r.logs[req.Msg.InvocationId]}), nil
}

func (r *compRunner) Invoke(ctx context.Context, req *connect.Request[functionv1.InvokeRequest]) (*connect.Response[functionv1.InvokeResponse], error) {
	r.mu.Lock()
	r.invokes++
	how := r.invoke
	r.mu.Unlock()
	if how != nil {
		res, err := how(ctx, req.Msg)
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(res), nil
	}
	return connect.NewResponse(&functionv1.InvokeResponse{Status: 200, Body: []byte("whole")}), nil
}

// result writes how the call ended, as the trailer (or header) f/wasm sends.
func result(w http.ResponseWriter, how *functionv1.InvokeResponse) {
	raw, _ := proto.Marshal(how)
	w.Header().Set(http.TrailerPrefix+"X-Kild-Fn-Result", base64.StdEncoding.EncodeToString(raw))
}

// resultHead answers without a body, so without trailers: the result is a header.
func resultHead(w http.ResponseWriter, status int) {
	raw, _ := proto.Marshal(&functionv1.InvokeResponse{Status: uint32(status)})
	w.Header().Set("X-Kild-Fn-Result", base64.StdEncoding.EncodeToString(raw))
	w.WriteHeader(status)
}

func refuse(w http.ResponseWriter, status int, word, why string) {
	raw, _ := proto.Marshal(&functionv1.InvokeResponse{Status: uint32(status), Error: why})
	w.Header().Set("X-Kild-Fn-Error", word)
	w.Header().Set("X-Kild-Fn-Result", base64.StdEncoding.EncodeToString(raw))
	w.WriteHeader(status)
}

type stream struct {
	*world
	fn    http.HandlerFunc
	ran   atomic.Int32
	front *httptest.Server
	call  HTTPCall
	srv   *http.Server
	last  string // the last invocation id that ran
}

// start serves fn at a new address with a new key, as a runner that restarted.
func (s *stream) start() {
	s.Helper()
	if s.srv != nil {
		_ = s.srv.Close()
	}
	key := []byte(domain.NewID("key"))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		s.Fatal(err)
	}
	s.srv = h2cServer(func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Get
		if h("X-Kild-Fn-Signature") != fnstream.Sign(key, h("X-Kild-Fn-Id"), h("X-Kild-Fn-Invocation"), h("X-Kild-Fn-Trigger"), h("X-Kild-Fn-Timeout"), h("X-Kild-Fn-Time"), r.Method, r.RequestURI, h("Traceparent")) {
			refuse(w, 401, fnstream.Unauthorized, "not signed with this key")
			return
		}
		if s.r.has(h("X-Kild-Fn-Id")) == nil {
			refuse(w, 404, fnstream.NotFound, "no such function")
			return
		}
		s.ran.Add(1)
		s.r.mu.Lock()
		s.last = h("X-Kild-Fn-Invocation")
		s.r.mu.Unlock()
		s.fn(w, r)
	})
	go func() { _ = s.srv.Serve(ln) }()
	s.r.mu.Lock()
	s.r.ep = &functionv1.StreamEndpoint{Network: "tcp", Address: ln.Addr().String(), Key: key, MaxAgeMs: 30_000}
	s.r.mu.Unlock()
}

func h2cServer(h http.HandlerFunc) *http.Server {
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	return &http.Server{Handler: h, Protocols: &protocols, ReadHeaderTimeout: 5 * time.Second}
}

func newStream(t *testing.T, fn http.HandlerFunc) *stream {
	t.Helper()
	s := &stream{world: newWorld(t), fn: fn, call: HTTPCall{OwnOrigin: true}}
	d := s.deployment(function(&Spec{Artifact: s.upload(fnID, "a"), Limits: Limits{TimeoutMs: 20_000}}), domain.DeployActive)
	s.put(d)
	s.start()
	t.Cleanup(func() { _ = s.srv.Close() })
	s.front = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := s.call
		c.Path = r.URL.Path
		s.s.ServeTrigger(w, r, s.env.ID, fnID, c)
	}))
	t.Cleanup(s.front.Close)
	return s
}

func (s *stream) do(method, path string, body io.Reader, head ...string) (*http.Response, string) {
	s.Helper()
	req, err := http.NewRequest(method, s.front.URL+path, body)
	if err != nil {
		s.Fatal(err)
	}
	for i := 0; i < len(head); i += 2 {
		req.Header.Set(head[i], head[i+1])
	}
	res, err := s.front.Client().Do(req)
	if err != nil {
		s.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res, string(b)
}

// invocations are the recorded ones, newest first, once there are n.
func (s *stream) invocations(n int) []*Invocation {
	s.Helper()
	var got []*Invocation
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		l, err := s.s.Invocations(s.ctx, fnID, store.Page{Limit: 50})
		if err != nil {
			s.Fatal(err)
		}
		if got = l.Items; len(got) >= n {
			break
		}
	}
	if len(got) != n {
		s.Fatalf("%d invocations recorded, want %d", len(got), n)
	}
	return got
}

// TestStreamBothWays: a function that answers each line it gets, while the
// client waits for that answer before it sends the next.
func TestStreamBothWays(t *testing.T) {
	s := newStream(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		in := bufio.NewScanner(r.Body)
		for in.Scan() {
			_, _ = fmt.Fprintf(w, "got %s\n", in.Text())
			_ = http.NewResponseController(w).Flush()
		}
		result(w, &functionv1.InvokeResponse{Status: 200})
	})
	pr, pw := io.Pipe()
	req, _ := http.NewRequest("POST", s.front.URL+"/chat", pr)
	go func() { _, _ = io.WriteString(pw, "one\n") }()
	res, err := s.front.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	out := bufio.NewScanner(res.Body)
	for _, word := range []string{"one", "two", "three"} {
		if word != "one" {
			_, _ = io.WriteString(pw, word+"\n")
		}
		if !out.Scan() || out.Text() != "got "+word {
			t.Fatalf("%q (%v), want the answer to %s before the next line is sent", out.Text(), out.Err(), word)
		}
	}
	_ = pw.Close()
	if out.Scan() || out.Err() != nil {
		t.Errorf("after the end: %q %v", out.Text(), out.Err())
	}
	if inv := s.invocations(1)[0]; inv.Status != 200 || inv.Error != "" || inv.Trigger != TriggerHTTP || inv.DeploymentID == "" {
		t.Errorf("recorded %+v", inv)
	}
}

func TestStreamHeaders(t *testing.T) {
	var got *http.Request
	s := newStream(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		w.Header().Set("Set-Cookie", "a=b")
		w.Header().Set("X-App", "yes")
		w.Header().Set("Content-Length", "5")
		if r.Method == http.MethodHead {
			resultHead(w, 201)
			return
		}
		w.WriteHeader(201)
		_, _ = io.WriteString(w, "hello")
		result(w, &functionv1.InvokeResponse{Status: 201})
	})
	res, body := s.do("GET", "/a%2Fb?x=1&y", nil, "Cookie", "sid=1", "X-Kild-Trigger", "queue", "X-Kild-Fn-Id", "other", "X-Mine", "1", "Authorization", "Bearer t")
	if res.StatusCode != 201 || body != "hello" || res.ContentLength != 5 || res.Header.Get("X-App") != "yes" || res.Header.Get("Set-Cookie") != "a=b" || res.Header.Get("Content-Security-Policy") != "" {
		t.Errorf("%d %q %v", res.StatusCode, body, res.Header)
	}
	for k := range res.Header {
		if strings.HasPrefix(k, "X-Kild-") {
			t.Errorf("%s reached the client", k)
		}
	}
	if got.RequestURI != "/a%2Fb?x=1&y" || got.Header.Get("Cookie") != "sid=1" || got.Header.Get("X-Mine") != "1" || got.Header.Get("X-Kild-Trigger") != "" ||
		got.Header.Get("X-Kild-Fn-Id") != fnID || got.Header.Get("Authorization") != "Bearer t" || "http://"+got.Host != s.front.URL || got.Header.Get("X-Forwarded-Host") != got.Host {
		t.Errorf("the function got %s %s %v", got.Host, got.RequestURI, got.Header)
	}

	s.call = HTTPCall{StripAuth: true, ClientIP: "198.51.100.7"} // Kild's own origin
	res, _ = s.do("GET", "/x", nil, "Cookie", "kild_session=1", "Authorization", "Bearer kild_pat_x")
	if got.Header.Get("Cookie")+got.Header.Get("Authorization") != "" || got.Header.Get("X-Forwarded-For") != "198.51.100.7" {
		t.Errorf("the function got the caller's Kild credentials: %v", got.Header)
	}
	if !strings.HasPrefix(res.Header.Get("Content-Security-Policy"), "sandbox") || res.Header.Get("Set-Cookie") != "" || res.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("an answer on Kild's origin is not sandboxed: %v", res.Header)
	}

	if res, body := s.do("HEAD", "/", nil); res.StatusCode != 201 || res.ContentLength != 5 || body != "" {
		t.Errorf("HEAD: %d, length %d", res.StatusCode, res.ContentLength)
	}
	s.fn = func(w http.ResponseWriter, _ *http.Request) { resultHead(w, 204) }
	if res, _ := s.do("DELETE", "/", nil); res.StatusCode != 204 || res.Header.Get("X-Kild-Fn-Result") != "" {
		t.Errorf("204: %d %v", res.StatusCode, res.Header)
	}
	if inv := s.invocations(4)[0]; inv.Error != "" {
		t.Errorf("204 was recorded as %q", inv.Error)
	}
}

// echo answers what it got.
func echo(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	_, _ = w.Write(b)
	result(w, &functionv1.InvokeResponse{Status: 200})
}

// The client has the whole answer and uses its connection again before the
// core knows how the call ended.
func TestStreamEndsBadlyAfterAWholeAnswer(t *testing.T) {
	stop := make(chan struct{})
	s := newStream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			echo(w, r)
			return
		}
		w.Header().Set("Content-Length", "5")
		_, _ = io.WriteString(w, "hello")
		_ = http.NewResponseController(w).Flush()
		<-stop
		panic(http.ErrAbortHandler)
	})
	if res, body := s.do("GET", "/", nil); res.StatusCode != 200 || body != "hello" {
		t.Fatalf("%d %q", res.StatusCode, body)
	}
	time.AfterFunc(200*time.Millisecond, func() { close(stop) })
	if res, body := s.do("POST", "/", strings.NewReader("again")); res.StatusCode != 200 || body != "again" {
		t.Errorf("the next request on the connection: %d %q", res.StatusCode, body)
	}
	if inv := s.invocations(2)[1]; !strings.Contains(inv.Error, "stopped while the function answered") {
		t.Errorf("recorded %q", inv.Error)
	}
}

func TestStreamSentAgain(t *testing.T) {
	s := newStream(t, echo)
	mustSet(t, s.cfg, setStreamReplay.Key, 1024)
	small, big := strings.Repeat("s", 1000), strings.Repeat("b", 4000)
	if _, body := s.do("POST", "/", strings.NewReader(big)); body != big {
		t.Fatalf("%d bytes back", len(body))
	}
	// A call on a connection that breaks at that moment is not sent again, as
	// the function may have run: here the connection is known to be gone.
	s.invocations(1)
	old, _ := s.s.streams.Load("f/test")
	old.(*fnstream.Client).Close()
	s.start() // the old one is closed: nothing listens there
	if res, body := s.do("POST", "/", strings.NewReader(small)); body != small || s.ran.Load() != 2 {
		t.Errorf("after a restart: %d, %d bytes back, ran %d times", res.StatusCode, len(body), s.ran.Load())
	}

	// It restarted at the same address: the connection works and the key does not.
	rekey := func() {
		s.r.mu.Lock()
		good := s.r.ep
		s.r.mu.Unlock()
		v, _ := s.s.streams.Load("f/test")
		v.(*fnstream.Client).Close()
		s.s.streams.Store("f/test", fnstream.New(&functionv1.StreamEndpoint{Network: good.Network, Address: good.Address, Key: []byte("the old one")}))
	}
	rekey()
	if res, body := s.do("POST", "/", strings.NewReader(small)); body != small || s.ran.Load() != 3 {
		t.Errorf("after another key: %d %q, ran %d times", res.StatusCode, body[:min(len(body), 200)], s.ran.Load())
	}
	rekey()
	res, body := s.do("POST", "/", strings.NewReader(big))
	if res.StatusCode == 200 && body != big || res.StatusCode != 200 && (res.StatusCode != 503 || !strings.Contains(body, "functions.stream.replay_bytes") && !strings.Contains(body, "try again")) {
		t.Errorf("a body too long to keep: %d %q", res.StatusCode, body[:min(len(body), 300)])
	}

	ran := s.ran.Load()
	s.r.mu.Lock()
	clear(s.r.fns) // the runner lost the function
	s.r.mu.Unlock()
	if res, body := s.do("POST", "/", strings.NewReader(small)); body != small || s.ran.Load() != ran+1 || s.r.sent() != 2 {
		t.Errorf("after it lost the function: %d %q, ran %d times, %d deploys", res.StatusCode, body[:min(len(body), 200)], s.ran.Load()-ran, s.r.sent())
	}

	_ = s.srv.Close() // gone for good
	if res, body := s.do("GET", "/", nil); res.StatusCode != 503 || !strings.Contains(body, "f/test") {
		t.Errorf("no runner: %d %s", res.StatusCode, body)
	}
}

func TestStreamFailures(t *testing.T) {
	s := newStream(t, nil)
	logs := func() {
		s.r.mu.Lock()
		s.r.logs[s.last] = []*functionv1.LogLine{{Text: "about to fail", Level: "info"}}
		s.r.mu.Unlock()
	}
	for i, c := range []struct {
		fn     http.HandlerFunc
		status int
		body   string
	}{
		{func(w http.ResponseWriter, _ *http.Request) { refuse(w, 429, fnstream.Busy, "all 2 calls are running") }, 429, "ll 2 calls are running"},
		{func(w http.ResponseWriter, _ *http.Request) {
			refuse(w, 504, fnstream.Timeout, "no answer within 1 s (limits.timeoutMs)")
		}, 504, "limits.timeoutMs"},
		{func(w http.ResponseWriter, _ *http.Request) {
			refuse(w, 502, fnstream.Failed, "unreachable code was reached")
		}, 502, "nreachable code was reached"},
	} {
		s.fn = c.fn
		res, body := s.do("GET", "/", nil)
		inv := s.invocations(i + 1)[0]
		if res.StatusCode != c.status || res.Header.Get("Content-Type") != "application/problem+json" || !strings.Contains(body, c.body) || inv.Status != c.status || !strings.Contains(inv.Error, c.body) {
			t.Errorf("%d %s, recorded %d %q; want %d %q", res.StatusCode, body, inv.Status, inv.Error, c.status, c.body)
		}
	}

	// What HTTP/2 would break the connection over is refused before it is sent.
	s.fn = func(http.ResponseWriter, *http.Request) { t.Error("it was sent") }
	if res, body := s.do("GET", "/?q="+strings.Repeat("x", 70_000), nil); res.StatusCode != 414 || !strings.Contains(body, "The function cannot take this request") || !strings.Contains(body, "in the body") {
		t.Errorf("a long address: %d %s", res.StatusCode, body)
	}
	if inv := s.invocations(4)[0]; inv.Status != 414 || inv.Error == "" {
		t.Errorf("recorded %+v", inv)
	}

	// It fails after it began to answer.
	s.fn = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "half of ")
		_ = http.NewResponseController(w).Flush()
		logs()
		result(w, &functionv1.InvokeResponse{Status: 200, Error: "out of memory: raise limits.memoryMb", Usage: &functionv1.Usage{LogLines: 1}})
	}
	res, err := s.front.Client().Get(s.front.URL)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if string(b) != "half of " || err == nil {
		t.Errorf("read %q, %v: the client must see that the answer is not whole", b, err)
	}
	if inv := s.invocations(5)[0]; !strings.Contains(inv.Error, "limits.memoryMb") || len(inv.Logs) != 1 || inv.Logs[0] != "about to fail" {
		t.Errorf("recorded %+v", inv)
	}

	// A function that answers 500 has answered: without a length too, the client gets all of it.
	s.fn = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(500)
		_, _ = io.WriteString(w, "sorry, ")
		_ = http.NewResponseController(w).Flush()
		_, _ = io.WriteString(w, "no")
		result(w, &functionv1.InvokeResponse{Status: 500})
	}
	if res, body := s.do("GET", "/", nil); res.StatusCode != 500 || body != "sorry, no" {
		t.Errorf("a whole 500: %d %q", res.StatusCode, body)
	}
	if inv := s.invocations(6)[0]; inv.Status != 500 || inv.Error == "" {
		t.Errorf("recorded %+v", inv)
	}

	// The runner dies in the middle of an answer.
	s.fn = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "half")
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}
	if res, err = s.front.Client().Get(s.front.URL); err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(res.Body)
	_ = res.Body.Close()
	if inv := s.invocations(7)[0]; err == nil || inv.Error == "" {
		t.Errorf("%v, recorded %q", err, inv.Error)
	}
}

func TestStreamClientLeaves(t *testing.T) {
	stopped := make(chan struct{})
	s := newStream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "tick\n")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
		close(stopped)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", s.front.URL, nil)
	res, err := s.front.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(res.Body, make([]byte, 5)); err != nil {
		t.Fatal(err)
	}
	cancel()
	_ = res.Body.Close()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the function runs on for nobody")
	}
	if inv := s.invocations(1)[0]; inv.Error != "" || inv.Status != 200 || !strings.Contains(inv.Detail, "client left") {
		t.Errorf("recorded %+v: leaving is not a failure of the function", inv)
	}
}

func TestStreamBodyLimit(t *testing.T) {
	s := newStream(t, echo)
	mustSet(t, s.cfg, SetStreamMaxBody.Key, 2048)
	if res, body := s.do("POST", "/", strings.NewReader(strings.Repeat("x", 3000))); res.StatusCode != 413 || !strings.Contains(body, "functions.stream.max_body") || s.ran.Load() != 0 {
		t.Errorf("a length over the limit: %d %s, ran %d", res.StatusCode, body, s.ran.Load())
	}
	res, body := s.do("POST", "/", io.MultiReader(strings.NewReader(strings.Repeat("x", 3000)))) // no length
	if res.StatusCode != 413 || !strings.Contains(body, "functions.stream.max_body") {
		t.Errorf("found out on the way: %d %s", res.StatusCode, body)
	}
	if inv := s.invocations(1)[0]; inv.Status != 413 {
		t.Errorf("recorded %+v", inv)
	}
	if res, body := s.do("POST", "/", strings.NewReader(strings.Repeat("x", 2048))); res.StatusCode != 200 || len(body) != 2048 {
		t.Errorf("exactly the limit: %d", res.StatusCode)
	}
	s.fn = func(w http.ResponseWriter, _ *http.Request) { // answers without reading
		w.WriteHeader(403)
		result(w, &functionv1.InvokeResponse{Status: 403})
	}
	if res, _ := s.do("POST", "/", strings.NewReader(strings.Repeat("x", 2048))); res.StatusCode != 403 {
		t.Errorf("a function that does not read the body: %d", res.StatusCode)
	}
}

func TestStreamOrInvoke(t *testing.T) {
	s := newStream(t, echo)
	mustSet(t, s.cfg, SetStream.Key, false)
	if _, body := s.do("GET", "/", nil); body != "whole" {
		t.Errorf("functions.stream.enabled off: %q", body)
	}
	mustSet(t, s.cfg, SetStream.Key, true)
	s.r.caps.HttpStream = false
	s.reconcile() // asks again
	if _, body := s.do("GET", "/", nil); body != "whole" {
		t.Errorf("a runner that cannot stream: %q", body)
	}
	s.r.caps.HttpStream = true
	s.reconcile()
	for range 5 {
		s.do("GET", "/", nil)
	}
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	if s.r.invokes != 2 || s.ran.Load() != 5 || s.r.asked != 1 {
		t.Errorf("%d whole and %d streamed calls, the endpoint asked for %d times", s.r.invokes, s.ran.Load(), s.r.asked)
	}
}

func TestStreamPausedAndPublic(t *testing.T) {
	s := newStream(t, echo)
	d, _, err := s.s.Serving(s.ctx, s.env.ID, fnID)
	if err != nil {
		t.Fatal(err)
	}
	s.finish(d)
	s.s.srv.clear()
	if res, body := s.do("GET", "/", nil); res.StatusCode != 503 || !strings.Contains(body, "not_deployed") {
		t.Errorf("nothing serves: %d %s", res.StatusCode, body)
	}
}

// TestReplayBody: what an older try still reads is not lost to the next one,
// and once it is more than is kept the next one fails instead of sending half.
func TestReplayBody(t *testing.T) {
	src := strings.Repeat("0123456789", 100)
	b := &replayBody{src: strings.NewReader(src), keep: 500}
	one, _ := b.attempt()
	buf := make([]byte, 300)
	_, _ = io.ReadFull(one, buf)
	b.done()
	if _, err := one.Read(buf); err == nil {
		t.Error("an ended try reads on")
	}
	two, ok := b.attempt()
	if !ok {
		t.Fatal("300 of 500 bytes were read: it can be sent again")
	}
	if got, err := io.ReadAll(two); err != nil || string(got) != src {
		t.Errorf("the second try sent %d bytes, %v", len(got), err)
	}
	if _, ok := b.attempt(); ok {
		t.Error("more than is kept was read, and it would be sent again")
	}

	reading, arrive, read := make(chan struct{}), make(chan struct{}), make(chan struct{})
	b = &replayBody{keep: 5, src: readerFunc(func(p []byte) (int, error) {
		close(reading)
		<-arrive
		return copy(p, "0123456789"), nil
	})}
	one, _ = b.attempt()
	go func() { _, _ = one.Read(make([]byte, 10)); close(read) }()
	<-reading
	b.done()
	two, _ = b.attempt()
	close(arrive) // the first try's pending read takes it
	<-read
	if n, err := two.Read(make([]byte, 10)); n != 0 || err == nil {
		t.Errorf("read %d, %v: the start of the body is gone", n, err)
	}
	var none *replayBody
	if r, ok := none.attempt(); !ok || r != http.NoBody || none.over() {
		t.Error("no body is nothing to send again")
	}
}

type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
