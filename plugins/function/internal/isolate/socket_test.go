package isolate

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/coder/websocket"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// fakeIsolate stands in for a runtime process on loopback: /chat accepts
// (echoes, closes with 4000 on "bye"), anything else answers 404.
func fakeIsolate(t *testing.T) (*Adapter, *fn) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat" {
			http.Error(w, "no route", http.StatusNotFound)
			return
		}
		if r.Host != "chat.example.com" {
			http.Error(w, "called at "+r.Host, http.StatusBadRequest)
			return
		}
		if r.Header.Get("X-Test") != "1" {
			http.Error(w, "header missing", http.StatusBadRequest)
			return
		}
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"chat"}})
		if err != nil {
			return
		}
		for {
			typ, b, err := c.Read(context.Background())
			if err != nil {
				return
			}
			if string(b) == "bye" {
				_ = c.Close(4000, "see you")
				return
			}
			_ = c.Write(context.Background(), typ, b)
		}
	}))
	t.Cleanup(srv.Close)
	_, p, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, _ := strconv.Atoi(p)
	a := New(&Runtime{Name: "fake"}, "", slog.New(slog.NewTextHandler(io.Discard, nil)), func() *Config { return &Config{} })
	f := &fn{m: &functionv1.Manifest{FunctionId: "fn1"}, port: port, state: "running", done: make(chan struct{}), logs: newRing(10)}
	a.fns["fn1"] = f
	return a, f
}

type pipe struct {
	in  chan *functionv1.SocketRequest
	out chan *functionv1.SocketResponse
	err chan error
}

func run(a *Adapter, path string, grace time.Duration) *pipe {
	p := &pipe{in: make(chan *functionv1.SocketRequest, 8), out: make(chan *functionv1.SocketResponse, 8), err: make(chan error, 1)}
	open := &functionv1.SocketOpen{
		Invoke:       &functionv1.InvokeRequest{FunctionId: "fn1", Request: &functionv1.HttpRequest{Method: "GET", Path: path, Headers: []*functionv1.Header{{Name: "Host", Value: "chat.example.com"}, {Name: "X-Test", Value: "1"}, {Name: "Sec-WebSocket-Key", Value: "forged"}}}},
		Protocols:    []string{"other", "chat"},
		DrainGraceMs: uint32(grace.Milliseconds()),
	}
	go func() {
		recv := func() (*functionv1.SocketRequest, error) {
			m, ok := <-p.in
			if !ok {
				return nil, io.EOF
			}
			return m, nil
		}
		send := func(m *functionv1.SocketResponse) error { p.out <- m; return nil }
		p.err <- a.Socket(context.Background(), open, recv, send)
	}()
	return p
}

func next(t *testing.T, p *pipe) *functionv1.SocketResponse {
	t.Helper()
	select {
	case m := <-p.out:
		return m
	case <-time.After(10 * time.Second):
		t.Fatal("no message from the runner")
		return nil
	}
}

// TestSocketDrain: a redeploy lets the old version's sessions run for their
// grace, then closes them with 1012.
func TestSocketDrain(t *testing.T) {
	a, f := fakeIsolate(t)
	p := run(a, "/chat", 50*time.Millisecond)
	if next(t, p).GetAccepted() == nil {
		t.Fatal("not accepted")
	}
	if f.sockets() != 1 {
		t.Fatalf("%d sockets tracked: want 1", f.sockets())
	}
	start := time.Now()
	go f.drain()
	c := next(t, p).GetClose()
	if c == nil || c.Code != uint32(websocket.StatusServiceRestart) {
		t.Fatalf("close %v: want 1012", c)
	}
	if time.Since(start) < 50*time.Millisecond {
		t.Error("closed before its grace")
	}
	close(p.in)
	if err := <-p.err; err != nil {
		t.Logf("relay ended: %v", err)
	}
	if f.sockets() != 0 {
		t.Errorf("%d sockets left", f.sockets())
	}
}
