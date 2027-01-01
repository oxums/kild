package deploy

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"
)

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
