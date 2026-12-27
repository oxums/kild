package deploy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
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
		if s.State != ingressv1.RouteState_ROUTE_STATE_ERROR || !strings.Contains(s.Message, "can't reach the router n_caddy") || !strings.Contains(s.Message, "kild logs component n_caddy") {
			t.Fatalf("unreachable router status %v", s)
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
