package base

import (
	"context"
	"testing"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

type idle struct{}

func (idle) Capabilities() *ingressv1.Capabilities                   { return nil }
func (idle) Check(*ingressv1.RouteSnapshot) *componentv1.Diagnostics { return nil }
func (idle) Apply(context.Context, *ingressv1.RouteSnapshot) error   { return nil }
func (idle) Status(*ingressv1.HttpRoute) *ingressv1.RouteStatus      { return nil }

// A port sent to an exposure cannot be served there; the bare name of one that
// the router serves is no route, and nothing is wrong with it.
func TestStatusOfPortNames(t *testing.T) {
	b, err := New(&sdk.Env{}, idle{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	b.snapshot = &ingressv1.RouteSnapshot{L4Routes: []*ingressv1.L4Route{{Id: "name:tcp.example.com", ServerName: "tcp.example.com"}, {Id: "r:tcp:1", ResourceId: "r", Port: 1}}}
	if got := b.statuses(); len(got) != 1 || got[0].RouteId != "r:tcp:1" || got[0].State != ingressv1.RouteState_ROUTE_STATE_ERROR {
		t.Errorf("%v", got)
	}
}

func TestRecordTraces(t *testing.T) {
	b, err := New(&sdk.Env{}, idle{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	b.snapshot = &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{{Id: "on", Tracing: &ingressv1.Tracing{SampleRatio: 1}}, {Id: "off"}}}
	b.setTracing()
	const id = "4bf92f3577b34da6a3ce929d0e0e4736"
	on := &ingressv1.AccessLogEntry{RouteId: "on", TraceId: id, TimeMs: 5, DurationMs: 2}
	odd := &ingressv1.AccessLogEntry{RouteId: "on", TraceId: "nonsense"}
	off := &ingressv1.AccessLogEntry{RouteId: "off", TraceId: id}
	for _, e := range []*ingressv1.AccessLogEntry{on, odd, off} {
		b.Record(e)
	}
	if on.TraceId != id || len(on.SpanId) != 16 || on.ParentSpanId != "" || on.StartUs != 5000 || on.DurationUs != 2000 || len(odd.TraceId) != 32 || off.SpanId != "" {
		t.Errorf("on %v\nodd %v\noff %v", on, odd, off)
	}
}
