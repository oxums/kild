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
