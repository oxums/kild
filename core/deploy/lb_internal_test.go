package deploy

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
)

type aliasNet struct {
	networkv1connect.NetworkServiceClient
	Components
	fail    error
	calls   int
	aliases []string
}

func (n *aliasNet) Network(string) (networkv1connect.NetworkServiceClient, error) { return n, nil }

func (n *aliasNet) EnsureNetwork(context.Context, *connect.Request[networkv1.EnsureNetworkRequest]) (*connect.Response[networkv1.EnsureNetworkResponse], error) {
	return connect.NewResponse(&networkv1.EnsureNetworkResponse{Network: &networkv1.Network{}}), nil
}

func (n *aliasNet) Attach(_ context.Context, r *connect.Request[networkv1.AttachRequest]) (*connect.Response[networkv1.AttachResponse], error) {
	n.calls++
	if n.fail != nil {
		return nil, n.fail
	}
	n.aliases = r.Msg.Aliases
	return connect.NewResponse(&networkv1.AttachResponse{Attachment: &networkv1.Attachment{}}), nil
}

// A replica that is back while its network does not take calls yet (a node that just
// reconnected) gets the service's name once it does.
func TestNamesAreSetOnceTheNetworkAnswers(t *testing.T) {
	n := &aliasNet{}
	e := &Engine{log: slog.New(slog.DiscardHandler), cfg: config.NewResolver(config.NewMemStore(), nil), comps: n, logs: func(string, string, string, ...string) {}}
	e.routes.kick = make(chan struct{}, 1)
	d := &domain.Deployment{ID: "dep_1", ResourceID: "res_1", EnvironmentID: "env_1"}
	snap := &Snapshot{Resource: &domain.Resource{}, Hostname: "web", Bindings: map[string]string{KindNetwork: "net"}}
	wid := workloadID(d.ID, 0)
	pass := func(h containerv1.Health) {
		e.trackReady(t.Context(), d, snap, map[string]*containerv1.Workload{wid: {WorkloadId: wid, State: containerv1.WorkloadState_WORKLOAD_STATE_RUNNING, Health: h}})
	}
	for _, c := range []struct {
		health containerv1.Health
		names  []string
	}{{containerv1.Health_HEALTH_UNHEALTHY, []string{"1.web"}}, {containerv1.Health_HEALTH_HEALTHY, []string{"web", "1.web"}}} {
		n.fail = errors.New("not serving yet")
		pass(c.health)
		if out := c.health == containerv1.Health_HEALTH_UNHEALTHY; e.lb.isOut(wid) != out {
			t.Fatalf("%s: out of rotation is %v", c.health, !out)
		}
		n.fail = nil
		pass(c.health)
		if !slices.Equal(n.aliases, c.names) {
			t.Fatalf("%s: names %v, want %v", c.health, n.aliases, c.names)
		}
		before := n.calls
		if pass(c.health); n.calls != before {
			t.Fatal("set again with nothing to change")
		}
	}
}
