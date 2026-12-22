package caddy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// A core_stream route (a TCP address, Kild's own host; D325) keeps its open
// WebSockets when the configuration is reloaded for another route, which
// closes them on any other route, and tells the core the client's address in
// place of what the client wrote.
func TestCoreStreamSurvivesReload(t *testing.T) {
	seen := make(chan http.Header, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"kild-tcp.v1"}})
		if err != nil {
			return
		}
		defer func() { _ = ws.CloseNow() }()
		for {
			typ, m, err := ws.Read(context.Background())
			if err != nil || ws.Write(context.Background(), typ, m) != nil {
				return
			}
		}
	}))
	defer backend.Close()
	raw, httpPort, _ := testConfig(t, map[string]any{"plainHttpSuffixes": []string{".localhost"}})
	r := startRouter(t, raw)
	ep := []*ingressv1.Endpoint{{Address: strings.TrimPrefix(backend.URL, "http://"), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}}
	routes := []*ingressv1.HttpRoute{{Id: "tcp:pg-1", Hosts: []string{"pg-1.localhost"}, Endpoints: ep, Websockets: true, CoreStream: true,
		RequestHeaders: map[string]string{"X-Kild-Client-Ip": "route"}}}
	apply := func(gen uint64) {
		t.Helper()
		if _, err := r.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: &ingressv1.RouteSnapshot{Generation: gen, HttpRoutes: routes}})); err != nil {
			t.Fatal(err)
		}
	}
	apply(1)
	waitReady(t, r, "tcp:pg-1", 30*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	hc := localClient(nil)
	hc.Timeout = 0
	ws, _, err := websocket.Dial(ctx, "ws://pg-1.localhost:"+itoa(httpPort)+"/", &websocket.DialOptions{HTTPClient: hc, Subprotocols: []string{"kild-tcp.v1"},
		HTTPHeader: http.Header{"X-Forwarded-For": {"203.0.113.9"}, "X-Kild-Client-Ip": {"203.0.113.9"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.CloseNow() }()
	if h := <-seen; h.Get("X-Forwarded-For") != "127.0.0.1" || h.Get("X-Kild-Client-Ip") != "route" {
		t.Errorf("the core was told %q and %q", h.Get("X-Forwarded-For"), h.Get("X-Kild-Client-Ip"))
	}
	echo := func(when string) {
		t.Helper()
		if err := ws.Write(ctx, websocket.MessageBinary, []byte(when)); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if _, m, err := ws.Read(ctx); err != nil || string(m) != when {
			t.Fatalf("%s: %q %v", when, m, err)
		}
	}
	echo("before")
	routes = append(routes, &ingressv1.HttpRoute{Id: "other", Hosts: []string{"other.localhost"}, Endpoints: ep})
	apply(2)
	waitReady(t, r, "other", 30*time.Second)
	echo("after another route came")
	routes = routes[1:]
	apply(3)
	echo("after its own route went") // the core closes it, not the router
}
