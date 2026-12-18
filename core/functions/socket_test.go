package functions

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
)

// sockStore serves one function deployment and keeps recorded invocations.
type sockStore struct {
	store.Store
	d    *domain.Deployment
	mu   sync.Mutex
	recs []Invocation
}

func (s *sockStore) ServingDeployments(context.Context, string) (map[string]*domain.Deployment, error) {
	return map[string]*domain.Deployment{s.d.ResourceID: s.d}, nil
}

func (s *sockStore) PutRecord(_ context.Context, r *store.Record) error {
	var inv Invocation
	_ = json.Unmarshal(r.Data, &inv)
	s.mu.Lock()
	s.recs = append(s.recs, inv)
	s.mu.Unlock()
	return nil
}

func (s *sockStore) last(t *testing.T) Invocation {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		n := len(s.recs)
		var inv Invocation
		if n > 0 {
			inv = s.recs[n-1]
		}
		s.mu.Unlock()
		if n > 0 {
			return inv
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no invocation recorded")
	return Invocation{}
}

// echoRunner is a runner's Socket: /chat accepts with the first subprotocol
// and echoes ("bye" closes with 4000); /nope answers 404.
type echoRunner struct {
	functionv1connect.UnimplementedFunctionServiceHandler
	open chan *functionv1.SocketOpen
	got  chan *functionv1.SocketClose
}

func (e *echoRunner) Socket(_ context.Context, st *connect.BidiStream[functionv1.SocketRequest, functionv1.SocketResponse]) error {
	m, err := st.Receive()
	if err != nil {
		return err
	}
	open := m.GetOpen()
	e.open <- open
	if open.GetInvoke().GetRequest().GetPath() == "/nope" {
		return st.Send(&functionv1.SocketResponse{Msg: &functionv1.SocketResponse_Refused{Refused: &functionv1.InvokeResponse{Status: 404, Body: []byte("no route")}}})
	}
	proto := ""
	if len(open.Protocols) > 0 {
		proto = open.Protocols[0]
	}
	if err := st.Send(&functionv1.SocketResponse{Msg: &functionv1.SocketResponse_Accepted{Accepted: &functionv1.SocketAccepted{Protocol: proto}}}); err != nil {
		return err
	}
	for {
		m, err := st.Receive()
		if err != nil {
			return nil
		}
		if c := m.GetClose(); c != nil {
			e.got <- c
			return nil
		}
		f := m.GetFrame()
		if string(f.Data) == "bye" {
			return st.Send(&functionv1.SocketResponse{Msg: &functionv1.SocketResponse_Close{Close: &functionv1.SocketClose{Code: 4000, Reason: "see you"}}})
		}
		if err := st.Send(&functionv1.SocketResponse{Msg: &functionv1.SocketResponse_Frame{Frame: f}}); err != nil {
			return err
		}
	}
}

func socketService(t *testing.T, file map[string]any) (*Service, *sockStore, *echoRunner, string) {
	t.Helper()
	runner := &echoRunner{open: make(chan *functionv1.SocketOpen, 4), got: make(chan *functionv1.SocketClose, 4)}
	mux := http.NewServeMux()
	mux.Handle(functionv1connect.NewFunctionServiceHandler(runner))
	rs := httptest.NewUnstartedServer(mux)
	rs.EnableHTTP2 = true // bidirectional streams, as over the component socket (h2c)
	rs.StartTLS()
	t.Cleanup(rs.Close)

	spec, _ := json.Marshal(map[string]any{"function": Spec{Tier: TierIsolate}})
	snap, _ := json.Marshal(deploy.Snapshot{ProjectID: "prj_1", Resource: &domain.Resource{Kind: domain.KindFunction, Name: "hello", Spec: spec, Bindings: map[string]string{Aspect: "f/test"}}})
	st := &sockStore{d: &domain.Deployment{ID: "dep_1", EnvironmentID: "env_1", ResourceID: "res_fn", Snapshot: snap}}
	s := &Service{Config: config.NewResolver(nil, file), Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Logs: func(string, string, string, ...string) {}, Publish: func(domain.Event) {},
		conns: map[string]functionv1connect.FunctionServiceClient{"f/test": functionv1connect.NewFunctionServiceClient(rs.Client(), rs.URL)},
		rate:  map[string]*window{}, counts: map[string]*Count{}}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.ServeTrigger(w, r, "env_1", "res_fn", HTTPCall{Path: r.URL.Path, OwnOrigin: true})
	}))
	t.Cleanup(front.Close)
	return s, st, runner, "ws" + strings.TrimPrefix(front.URL, "http")
}

// TestSocketEndToEnd: an upgrade through ServeTrigger reaches the runner with
// the caller's headers (no handshake ones) and subprotocols, Kild accepts with
// the subprotocol the function picked, messages flow both ways, the
// function's close code reaches the client, and the session is one
// invocation (101) with its counts.
func TestSocketEndToEnd(t *testing.T) {
	_, st, runner, base := socketService(t, nil)
	ctx := context.Background()
	c, _, err := websocket.Dial(ctx, base+"/chat?room=1", &websocket.DialOptions{Subprotocols: []string{"chat", "json"}, HTTPHeader: http.Header{"X-App": {"1"}, "X-Kild-Trigger": {"schedule"}}})
	if err != nil {
		t.Fatal(err)
	}
	open := <-runner.open
	hr := open.GetInvoke().GetRequest()
	hdr := map[string]string{}
	for _, h := range hr.Headers {
		hdr[strings.ToLower(h.Name)] = h.Value
	}
	if hr.Path != "/chat" || hr.Query != "room=1" || hdr["x-app"] != "1" || hdr["x-kild-trigger"] != "" || hdr["sec-websocket-key"] != "" || hdr["upgrade"] != "" {
		t.Errorf("handshake reached the runner as %s ?%s %v", hr.Path, hr.Query, hdr)
	}
	if strings.Join(open.Protocols, ",") != "chat,json" || open.MaxMessageBytes != 1<<20 || open.DrainGraceMs != 30_000 {
		t.Errorf("open %v", open)
	}
	if c.Subprotocol() != "chat" {
		t.Errorf("subprotocol %q: want the function's pick, chat", c.Subprotocol())
	}
	if err := c.Write(ctx, websocket.MessageText, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if typ, b, err := c.Read(ctx); err != nil || typ != websocket.MessageText || string(b) != "hello" {
		t.Fatalf("echo %v %q %v", typ, b, err)
	}
	_ = c.Write(ctx, websocket.MessageText, []byte("bye"))
	_, _, err = c.Read(ctx)
	var ce websocket.CloseError
	if !errors.As(err, &ce) || ce.Code != 4000 || ce.Reason != "see you" {
		t.Fatalf("close %v: want the function's 4000 see you", err)
	}
	inv := st.last(t)
	ws := inv.WebSocket
	if inv.Status != 101 || ws == nil || ws.MessagesIn != 2 || ws.MessagesOut != 1 || ws.CloseCode != 4000 || ws.ClosedBy != "function" || ws.Protocol != "chat" {
		t.Fatalf("recorded %+v %+v", inv, ws)
	}
}

// TestSocketRefusedAndIdle: a handshake the function refuses comes back as
// its HTTP answer (recorded, explained); an idle session is closed by Kild
// with 1001 and the runner is told.
func TestSocketRefusedAndIdle(t *testing.T) {
	_, st, runner, base := socketService(t, map[string]any{"functions.websocket.idle_timeout": float64(150)})
	ctx := context.Background()
	_, res, err := websocket.Dial(ctx, base+"/nope", nil)
	if err == nil || res == nil || res.StatusCode != http.StatusNotFound {
		t.Fatalf("dial %v %v: want the function's 404", res, err)
	}
	<-runner.open
	if inv := st.last(t); inv.Status != 404 || !strings.Contains(inv.Error, "instead of accepting the WebSocket") {
		t.Errorf("refusal recorded as %+v", inv)
	}

	c, _, err := websocket.Dial(ctx, base+"/chat", nil)
	if err != nil {
		t.Fatal(err)
	}
	<-runner.open
	_, _, err = c.Read(ctx)
	var ce websocket.CloseError
	if !errors.As(err, &ce) || ce.Code != websocket.StatusGoingAway || !strings.Contains(ce.Reason, "idle") {
		t.Fatalf("close %v: want 1001 idle", err)
	}
	select {
	case got := <-runner.got:
		if got.Code != uint32(websocket.StatusGoingAway) {
			t.Errorf("runner told %v", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the runner was not told the session closed")
	}
}

func TestIsWebSocket(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Connection", "keep-alive, Upgrade")
	r.Header.Set("Upgrade", "WebSocket")
	if !IsWebSocket(r) {
		t.Error("a handshake with token lists was missed")
	}
	r.Header.Set("Upgrade", "h2c")
	if IsWebSocket(r) {
		t.Error("an h2c upgrade is not a WebSocket")
	}
	if got := Subprotocols(http.Header{"Sec-Websocket-Protocol": {"a, b", "c"}}); strings.Join(got, ",") != "a,b,c" {
		t.Errorf("subprotocols %v", got)
	}
}
