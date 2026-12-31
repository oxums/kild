package deploy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"
)

// TestRouterUnreachable: when neither ApplyRoutes nor GetStatus answers,
// every route of the router is an ERROR saying so, never silently fine.
func TestRouterUnreachable(t *testing.T) {
	tbl := &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{{Id: "r1:8080"}}, L4Routes: []*ingressv1.L4Route{{Id: "r1:tcp:28221", Protocol: "tcp", Port: 28221}}}
	down := errors.New("connection refused")
	st := routerStatuses(context.Background(), "n_caddy", tbl, nil, down, func(context.Context) (*connect.Response[ingressv1.GetStatusResponse], error) {
		return nil, down
	})
	if len(st) != 2 {
		t.Fatalf("want a status per route, got %v", st)
	}
	for _, s := range st {
		if s.State != ingressv1.RouteState_ROUTE_STATE_ERROR || !strings.Contains(s.Message, "can't reach the router n_caddy") || !strings.Contains(s.Message, "journalctl -u kild") {
			t.Fatalf("unreachable router status %v", s)
		}
	}
}

// portRouter is a node's router whose port another program has while taken is true.
type portRouter struct {
	Components
	ingressv1connect.IngressServiceClient
	taken, open bool
	gen         uint64
	tables      int
}

func (r *portRouter) Ingress(string) (ingressv1connect.IngressServiceClient, error) { return r, nil }

func (r *portRouter) statuses() []*ingressv1.RouteStatus {
	st := &ingressv1.RouteStatus{RouteId: "r1:tcp:25565", State: ingressv1.RouteState_ROUTE_STATE_READY, L4: &ingressv1.L4Status{Listening: true}}
	if !r.open {
		st.State, st.L4 = ingressv1.RouteState_ROUTE_STATE_ERROR, &ingressv1.L4Status{}
	}
	return []*ingressv1.RouteStatus{st}
}

func (r *portRouter) ApplyRoutes(_ context.Context, q *connect.Request[ingressv1.ApplyRoutesRequest]) (*connect.Response[ingressv1.ApplyRoutesResponse], error) {
	r.gen, r.open, r.tables = q.Msg.Snapshot.Generation, !r.taken, r.tables+1
	return connect.NewResponse(&ingressv1.ApplyRoutesResponse{AppliedGeneration: r.gen, Statuses: r.statuses()}), nil
}

func (r *portRouter) GetStatus(context.Context, *connect.Request[ingressv1.GetStatusRequest]) (*connect.Response[ingressv1.GetStatusResponse], error) {
	return connect.NewResponse(&ingressv1.GetStatusResponse{AppliedGeneration: r.gen, Statuses: r.statuses()}), nil
}

// TestPortThatWasTaken: a node's router gets a table once, as long as it stays the same. But while a port of it is
// taken by another program it gets the table again with every sync, so the port opens when that program is gone.
func TestPortThatWasTaken(t *testing.T) {
	r := &portRouter{taken: true}
	e := &Engine{comps: r}
	var held sentTable
	port := &ingressv1.L4Route{Id: "r1:tcp:25565", Protocol: "tcp", Port: 25565}
	sync := func(tables int, state ingressv1.RouteState, carries ...*ingressv1.L4Route) {
		t.Helper()
		now, st, err := e.applyOn(t.Context(), "nd_1", &ingressv1.RouteSnapshot{L4Routes: []*ingressv1.L4Route{port}}, held, carries)
		if held = now; err != nil || r.tables != tables || len(st) != 1 || st[0].State != state {
			t.Fatalf("%d tables sent, want %d; the port is %v, want %v; %v", r.tables, tables, st, state, err)
		}
	}
	sync(1, ingressv1.RouteState_ROUTE_STATE_ERROR, port)
	sync(2, ingressv1.RouteState_ROUTE_STATE_ERROR, port)
	sync(2, ingressv1.RouteState_ROUTE_STATE_ERROR) // one of everybody's ports on a machine with websites: no new table with every certificate each time
	r.taken = false
	sync(3, ingressv1.RouteState_ROUTE_STATE_READY, port)
	sync(3, ingressv1.RouteState_ROUTE_STATE_READY, port)
}

// TestPortCommand: people paste the command that a port's message ends with, so the service's name is one word of it
// whatever is in it.
func TestPortCommand(t *testing.T) {
	for name, want := range map[string]string{"web": "web", "my web": "'my web'", "web;id": "'web;id'", "a'$(id)": `'a'\''$(id)'`} {
		if got := (routeInfo{name: name, kind: "udp", port: 9987}).openedBy(); got != "kild ports via "+want+" 9987/udp" {
			t.Errorf("%q: %s", name, got)
		}
	}
}

// TestPortStates: the router's L4 status becomes the port's state and the
// message that explains it.
func TestPortStates(t *testing.T) {
	now := time.Now()
	in := routeInfo{resID: "r1", kind: "tcp", port: 28221, router: "n_caddy", upstreams: []string{"10.89.0.2:25565"}}
	ms := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	cases := []struct {
		name string
		in   routeInfo
		st   *ingressv1.RouteStatus
		want string
	}{
		{"error", in, &ingressv1.RouteStatus{State: ingressv1.RouteState_ROUTE_STATE_ERROR, Message: "port in use"}, PortError},
		{"no replica", in, &ingressv1.RouteStatus{State: ingressv1.RouteState_ROUTE_STATE_READY, L4: &ingressv1.L4Status{Listening: true}}, PortNoReplica},
		{"asleep", routeInfo{kind: "udp", port: 1, asleep: true}, &ingressv1.RouteStatus{State: ingressv1.RouteState_ROUTE_STATE_READY, L4: &ingressv1.L4Status{Listening: true}}, PortAsleep},
		{"refusing", in, &ingressv1.RouteStatus{State: ingressv1.RouteState_ROUTE_STATE_READY, UpstreamHealthy: false,
			L4: &ingressv1.L4Status{Listening: true, Endpoints: 1, LastDialError: "connection refused", LastDialErrorMs: ms(-time.Second), LastDialOkMs: ms(-time.Minute)}}, PortRefusing},
		{"listening", in, &ingressv1.RouteStatus{State: ingressv1.RouteState_ROUTE_STATE_READY, UpstreamHealthy: true,
			L4: &ingressv1.L4Status{Listening: true, Endpoints: 1, ListenAddresses: []string{"0.0.0.0:28221", "[::]:28221"}, LastDialErrorMs: ms(-time.Minute), LastDialOkMs: ms(-time.Second)}}, PortListening},
		{"other router, no L4", in, &ingressv1.RouteStatus{State: ingressv1.RouteState_ROUTE_STATE_READY, UpstreamHealthy: true}, PortListening},
	}
	for _, c := range cases {
		p := portOf(c.in, c.st, now, phaseUnknown, time.Time{})
		if p.State != c.want || p.Message == "" {
			t.Errorf("%s: state %q (%s), want %q", c.name, p.State, p.Message, c.want)
		}
	}
	if p := portOf(in, cases[4].st, now, phaseUnknown, time.Time{}); !strings.Contains(p.Message, "[::]:28221") || len(p.Upstreams()) != 1 {
		t.Errorf("listening message %q, upstreams %v", p.Message, p.Upstreams())
	}
}
