package api

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/telemetry"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// Real wire traffic: workload pairs become resource pairs, rates feed the
// bubble, cumulative bytes become deltas and a counter reset counts from zero.
func TestCollectedTraffic(t *testing.T) {
	s := &Server{cfg: config.NewResolver(config.NewMemStore(), nil), traffic: newTrafficRecorder(nil),
		obs: &obs{deps: map[string]map[string]string{
			"depA": {telemetry.LabelResource: "resA"},
			"depB": {telemetry.LabelResource: "resB"},
		}, wires: map[string]map[[2]string]wireRate{}, wireLast: map[string][2]uint64{}}}
	t0 := time.Now()
	sample := func(t time.Time, ab, ba uint64) {
		// B is reported first, so the pair must be swapped into resource order.
		s.collectedTraffic("env", t, []*networkv1.WireSample{{A: "depB-0", B: "depA-1", AToBBps: 7, BToABps: 3, AToBBytes: ab, BToABytes: ba}})
	}
	pending := func() (ab, ba uint64) {
		w := s.traffic.pending[pairKey{"env", "resA", "resB"}]
		if w == nil {
			return 0, 0
		}
		return w.BytesAToB, w.BytesBToA
	}

	sample(t0, 100, 40)
	if ab, ba := pending(); ab != 40 || ba != 100 {
		t.Fatalf("first sample: got A→B %d, B→A %d, want 40, 100", ab, ba)
	}
	sample(t0.Add(time.Second), 150, 50)
	if ab, ba := pending(); ab != 50 || ba != 150 {
		t.Fatalf("delta: got A→B %d, B→A %d, want 50, 150", ab, ba)
	}
	sample(t0.Add(2*time.Second), 10, 60) // B→A counter reset to 10
	if ab, ba := pending(); ab != 60 || ba != 160 {
		t.Fatalf("reset: got A→B %d, B→A %d, want 60, 160", ab, ba)
	}

	if ab, ba, ok := s.wireSample("env", "resA", "resB", t0.Add(2*time.Second)); !ok || ab != 3 || ba != 7 {
		t.Fatalf("rates: got %d, %d, %v, want 3, 7, true", ab, ba, ok)
	}
	if ab, ba, ok := s.wireSample("env", "resB", "resA", t0.Add(2*time.Second)); !ok || ab != 7 || ba != 3 {
		t.Fatalf("reversed rates: got %d, %d, %v", ab, ba, ok)
	}
	if _, _, ok := s.wireSample("env", "resA", "resB", t0.Add(time.Hour)); ok {
		t.Fatal("stale rates should not be used")
	}
	if got := s.workloadResource(t.Context(), deploy.VMWorkload("resC")); got != "resC" {
		t.Errorf("a virtual machine's traffic is given to %q", got)
	}
}

// listAgent is an agent whose component list answers list, or fails with err.
type listAgent struct {
	list []*agentv1.ComponentInstance
	err  error
}

func (a *listAgent) Conn(string) component.Conn { return component.Conn{} }
func (a *listAgent) Components(context.Context) ([]*agentv1.ComponentInstance, error) {
	return a.list, a.err
}
func (a *listAgent) PutComponent(context.Context, string, string, []byte) (*agentv1.ComponentInstance, error) {
	return nil, errors.ErrUnsupported
}
func (a *listAgent) DeleteComponent(context.Context, string) error { return errors.ErrUnsupported }

// The collector follows every container backend and network the agent runs
// (agent:gvisor's sandboxes report stats), keeps the last list while the agent
// is down, and falls back to the agent's defaults when it never answered.
func TestCollectorHostListsAgentInstances(t *testing.T) {
	ids := func(snaps []component.Snapshot) []string {
		var out []string
		for _, sn := range snaps {
			out = append(out, sn.ID+"="+sn.Kind+"/"+string(sn.State))
		}
		slices.Sort(out)
		return out
	}
	cfg := config.NewResolver(config.NewMemStore(), nil)
	a := &listAgent{list: []*agentv1.ComponentInstance{
		{Name: "container", Component: "c/container", Kind: "c", State: "serving"},
		{Name: "gvisor", Component: "c/gvisor", Kind: "c", State: "serving"},
		{Name: "gvisor-2", Component: "c/gvisor", Kind: "c", State: "failed"},
		{Name: "bridge", Component: "net/bridge", Kind: "net", State: "healthy"},
		{Name: "dir", Component: "v/dir", Kind: "v", State: "serving"},
	}}
	h := &collectorHost{HostComponents: &deploy.HostComponents{Agent: a}, cfg: cfg}
	want := []string{"agent:bridge=network/healthy", "agent:container=container/serving", "agent:gvisor-2=container/failed", "agent:gvisor=container/serving"}
	if got := ids(h.List()); !slices.Equal(got, want) {
		t.Fatalf("listed %v, want %v", got, want)
	}
	a.err = errors.New("agent down")
	if got := ids(h.List()); !slices.Equal(got, want) {
		t.Fatalf("agent down: listed %v, want the last answer %v", got, want)
	}
	down := &collectorHost{HostComponents: &deploy.HostComponents{Agent: &listAgent{err: errors.New("agent down")}}, cfg: cfg}
	if got, def := ids(down.List()), []string{"agent:bridge=network/serving", "agent:container=container/serving"}; !slices.Equal(got, def) {
		t.Fatalf("never answered: listed %v, want the defaults %v", got, def)
	}
	none := &collectorHost{HostComponents: &deploy.HostComponents{}, cfg: cfg}
	if got := none.List(); len(got) != 0 {
		t.Fatalf("no agent: listed %v", got)
	}
}

// A sandbox without stats says why by its state; a running one names its
// backend and, on the agent, the commands to check it.
func TestNoStatsReason(t *testing.T) {
	for _, c := range []struct {
		state, backend string
		want           []string
	}{
		{sandbox.StatePaused, "agent:gvisor", []string{"paused", "Resume"}},
		{sandbox.StateStopped, "agent:gvisor", []string{"has stopped", "Create another"}},
		{sandbox.StateFailed, "agent:gvisor", []string{"has failed"}},
		{sandbox.StateCreating, "agent:gvisor", []string{"starting"}},
		{sandbox.StateRunning, "agent:gvisor", []string{"running on agent:gvisor", "`sudo kild agent status`", "`sudo journalctl -u kild-agent -n 200`"}},
		{sandbox.StateRunning, "c-gvisor", []string{"running on c-gvisor", "Settings → Components", "`sudo journalctl -u kild -n 200`"}},
	} {
		got := noStatsReason(&sandbox.Sandbox{State: c.state, Backend: c.backend})
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s on %s: %q lacks %q", c.state, c.backend, got, w)
			}
		}
		if c.backend == "c-gvisor" && strings.Contains(got, "kild-agent") {
			t.Errorf("not on the agent, yet points at it: %q", got)
		}
	}
}
