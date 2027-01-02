package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/store"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	networkv1 "github.com/oxums/kild/gen/kild/network/v1"
	"github.com/oxums/kild/gen/kild/network/v1/networkv1connect"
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
	}{{containerv1.Health_HEALTH_UNHEALTHY, []string{"1.web"}}, {containerv1.Health_HEALTH_HEALTHY, []string{"web", "all.web", "1.web"}}} {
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

// found is what each replica is found under, whether its machine or the server sets it.
type found struct {
	aliasNet
	names map[string][]string
}

func (f *found) Network(string) (networkv1connect.NetworkServiceClient, error) { return f, nil }

func (f *found) Attach(ctx context.Context, r *connect.Request[networkv1.AttachRequest]) (*connect.Response[networkv1.AttachResponse], error) {
	f.names[r.Msg.WorkloadId] = r.Msg.Aliases
	return f.aliasNet.Attach(ctx, r)
}

type foundOn struct {
	Machines
	*found
}

func (f foundOn) List() []placement.Node                      { return nil }
func (f foundOn) Health([]string) map[string]placement.Health { return nil }

func (f foundOn) Names(_ context.Context, _, wid string, aliases []string) {
	f.calls++
	f.names[wid] = aliases
}

type noPlaces struct{ placement.Ops }

func (noPlaces) Placements(context.Context) ([]store.Placement, error)     { return nil, nil }
func (noPlaces) VolumeLeases(context.Context) ([]store.VolumeLease, error) { return nil, nil }

// Machines lose their connection to the server, because the proxy in between restarts for example. What runs there goes on,
// and the other machines still reach it: the service's name goes away only while another replica has it.
func TestLastReplicaKeepsTheName(t *testing.T) {
	for name, passes := range map[string][]string{ // each replica: + is ready, - is not, ? does not answer. Then those that have the name
		"one":                              {"+ 1", "? 1", "+ 1", "? 1", "- ", "+ 1"},
		"one after the other":              {"++ 12", "?+ 2", "?? 12", "?+ 2", "++ 12"},
		"both at once":                     {"++ 12", "?? 12", "+? 1", "++ 12"},
		"the first one back is not ready":  {"++ 12", "?? 12", "-? 2", "-+ 2", "++ 12"},
		"the other one was not ready then": {"+- 1", "?- 1", "-- ", "-+ 2", "?+ 2"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &found{names: map[string][]string{}}
			book := placement.NewBook(noPlaces{})
			if err := book.Load(t.Context()); err != nil {
				t.Fatal(err)
			}
			e := &Engine{log: slog.New(slog.DiscardHandler), cfg: config.NewResolver(config.NewMemStore(), nil), comps: f, fleet: &Fleet{Book: book, Machines: foundOn{found: f}}, logs: func(string, string, string, ...string) {}}
			e.routes.kick = make(chan struct{}, 1)
			d := &domain.Deployment{ID: "dep_1", ResourceID: "res_1", EnvironmentID: "env_1"}
			snap := &Snapshot{Resource: &domain.Resource{}, Hostname: "web", Bindings: map[string]string{KindNetwork: "net"}}
			for i, p := range passes {
				states, want, _ := strings.Cut(p, " ")
				by := map[string]*containerv1.Workload{}
				for r, s := range states {
					w := &containerv1.Workload{WorkloadId: workloadID(d.ID, r), Handle: at(fmt.Sprint("node", r), "x")}
					if s != '?' {
						w.State = containerv1.WorkloadState_WORKLOAD_STATE_RUNNING
					}
					if s == '-' {
						w.Health = containerv1.Health_HEALTH_UNHEALTHY
					}
					if by[w.WorkloadId] = w; i == 0 { // as its start sets them
						f.names[w.WorkloadId] = aliasesFor(snap, r, true)
					}
				}
				snap.Resource.Spec = json.RawMessage(fmt.Sprintf(`{"config":{"replicas":%d}}`, len(states)))
				e.trackReady(t.Context(), d, snap, by)
				got := ""
				for r := range states {
					if slices.Contains(f.names[workloadID(d.ID, r)], "web") {
						got += fmt.Sprint(r + 1)
					}
				}
				if got != want {
					t.Fatalf("pass %d, %s: %q have the name, want %q", i+1, states, got, want)
				}
				before := f.calls
				if e.trackReady(t.Context(), d, snap, by); f.calls != before {
					t.Fatalf("pass %d, %s: set again with nothing to change", i+1, states)
				}
			}
		})
	}
}
